/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2b

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
)

// CreateVolume creates a new persistent volume for the user.
// Implementation: Creates a PVC and waits for it to bind to a PV.
// Returns the volumeID (PV name) once binding is complete.
func (sc *Controller) CreateVolume(r *http.Request) (web.ApiResponse[*models.Volume], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)

	// Get authenticated user & determine namespace
	user := GetUserFromContext(ctx)
	if user == nil {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: missingUserMessage,
		}
	}
	namespace := sc.getNamespaceOfUser(user)
	if namespace == "" {
		namespace = sc.mgrOpts.SystemNamespace
	}

	// Parse request body and headers
	req, parseErr := sc.parseCreateVolumeRequest(ctx, r)
	if parseErr != nil {
		if errors.Is(parseErr, errStorageClassBackend) {
			log.Error(parseErr, "Failed to resolve storage class")
			return web.ApiResponse[*models.Volume]{}, &web.ApiError{
				Code:    http.StatusInternalServerError,
				Message: "Failed to resolve storage class",
			}
		}
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: parseErr.Error(),
		}
	}
	log.Info("create volume request received", "request", req)

	// Call infra layer to create volume
	volumeInfo, err := sc.manager.CreateVolume(ctx, sandboxmanager.CreateVolumeOptions{
		Namespace:        namespace,
		Name:             req.Name,
		UserID:           user.ID.String(),
		StorageSize:      req.Extensions.StorageSize,
		StorageClass:     req.Extensions.StorageClass,
		AccessMode:       req.Extensions.AccessMode,
		WaitBoundTimeout: req.Extensions.WaitBoundSeconds,
	})
	if err != nil {
		log.Error(err, "Failed to create volume", "name", req.Name, "namespace", namespace)
		if managererrors.GetErrCode(err) == managererrors.ErrorNotAllowed {
			return web.ApiResponse[*models.Volume]{}, &web.ApiError{
				Code:    http.StatusForbidden,
				Message: "Permission denied",
			}
		}
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: fmt.Sprintf("Failed to create volume: %v", err),
		}
	}
	log.Info("Volume created", "name", volumeInfo.Name, "namespace", namespace, "size", req.Extensions.StorageSize)
	return web.ApiResponse[*models.Volume]{
		Code: http.StatusCreated,
		Body: &models.Volume{
			Name:     volumeInfo.Name,
			VolumeID: volumeInfo.VolumeID,
			Token:    "",
		},
	}, nil
}

func (sc *Controller) parseCreateVolumeRequest(ctx context.Context, r *http.Request) (models.NewVolumeRequest, error) {
	var request models.NewVolumeRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		return request, fmt.Errorf("invalid request body: %w", err)
	}

	if err := request.ParseExtensions(r.Header); err != nil {
		return request, fmt.Errorf("bad extension param: %w", err)
	}

	if err := sc.validateVolumeRequest(ctx, &request); err != nil {
		return request, err
	}
	return request, nil
}

func (sc *Controller) validateVolumeRequest(ctx context.Context, request *models.NewVolumeRequest) error {
	// Validate volume name conforms to DNS-1123 label format
	if errs := utilvalidation.IsDNS1123Label(request.Name); len(errs) > 0 {
		return fmt.Errorf("invalid volume name %q: %s", request.Name, strings.Join(errs, ", "))
	}
	// Resolve the storage class first: its annotations supply defaults for
	// an omitted size or access mode. An empty class resolves the cluster default.
	storageClass, err := sc.getStorageClass(ctx, request.Extensions.StorageClass)
	if err != nil {
		return fmt.Errorf("invalid storage class: %w", err)
	}
	request.Extensions.StorageClass = storageClass.Name
	if storageClass.VolumeBindingMode != nil && *storageClass.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer {
		return fmt.Errorf("invalid storage class: storage class %q uses WaitForFirstConsumer binding mode, which is not supported. Please use a StorageClass with Immediate binding mode", storageClass.Name)
	}
	if err := applyStorageClassDefaults(request, storageClass); err != nil {
		return err
	}
	// Validate AccessMode
	if err := validateAccessMode(request.Extensions.AccessMode); err != nil {
		return err
	}
	if request.Extensions.StorageSize.IsZero() || request.Extensions.StorageSize.Cmp(resource.Quantity{}) < 0 {
		return fmt.Errorf("invalid storage size: must be a positive value")
	}
	// Set default WaitBoundSeconds if not specified
	if request.Extensions.WaitBoundSeconds <= 0 {
		request.Extensions.WaitBoundSeconds = consts.DefaultWaitBoundPVCTimeout
	}
	return nil
}

// validateAccessMode checks if the access mode is valid.
func validateAccessMode(accessMode string) error {
	switch accessMode {
	case "":
		return fmt.Errorf("access mode is required")
	case string(corev1.ReadWriteOnce), string(corev1.ReadOnlyMany), string(corev1.ReadWriteMany), string(corev1.ReadWriteOncePod):
		return nil
	default:
		return fmt.Errorf("unsupported access mode %q, must be one of: ReadWriteOnce, ReadOnlyMany, ReadWriteMany, ReadWriteOncePod", accessMode)
	}
}

// errStorageClassBackend marks storage-class resolution failures caused by
// backend reads, which must surface as 500 rather than 400.
var errStorageClassBackend = errors.New("storage class backend failure")

// getStorageClass resolves the effective storage class: an empty name resolves
// the cluster's default class, otherwise the named class is read through the
// manager. Validation of the resolved class belongs to validateVolumeRequest.
func (sc *Controller) getStorageClass(ctx context.Context, storageClassName string) (*storagev1.StorageClass, error) {
	if storageClassName == "" {
		return sc.defaultStorageClass(ctx)
	}
	// StorageClass is a cluster-scoped resource, no namespace needed
	class, err := sc.manager.GetStorageClass(ctx, storageClassName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("storage class %q not found", storageClassName)
		}
		return nil, fmt.Errorf("%w: failed to get storage class %q: %w", errStorageClassBackend, storageClassName, err)
	}
	return class, nil
}

// applyStorageClassDefaults fills an omitted size or access mode from the
// StorageClass default annotations. Explicit header values always win; an
// explicit zero or negative size is already rejected at header parsing. The
// filled values are validated by validateVolumeRequest.
func applyStorageClassDefaults(request *models.NewVolumeRequest, class *storagev1.StorageClass) error {
	if request.Extensions.StorageSize.IsZero() {
		if raw := class.Annotations[models.AnnotationVolumeDefaultSize]; raw != "" {
			size, err := resource.ParseQuantity(raw)
			if err != nil {
				return fmt.Errorf("invalid %s annotation on storage class %q: %q", models.AnnotationVolumeDefaultSize, class.Name, raw)
			}
			request.Extensions.StorageSize = size
		}
	}
	if request.Extensions.AccessMode == "" {
		request.Extensions.AccessMode = class.Annotations[models.AnnotationVolumeDefaultAccessMode]
	}
	return nil
}

// defaultStorageClass returns the StorageClass marked with the
// e2b.agents.kruise.io/default-storage-class annotation. When several classes
// are marked, the most recently created one wins.
func (sc *Controller) defaultStorageClass(ctx context.Context) (*storagev1.StorageClass, error) {
	list, err := sc.manager.ListStorageClasses(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to list storage classes: %w", errStorageClassBackend, err)
	}
	var latest *storagev1.StorageClass
	for i := range list.Items {
		class := &list.Items[i]
		if class.Annotations[models.AnnotationDefaultStorageClass] != "true" {
			continue
		}
		if latest == nil || class.CreationTimestamp.After(latest.CreationTimestamp.Time) {
			latest = class
		}
	}
	if latest == nil {
		return nil, fmt.Errorf("storage class is required: no default StorageClass (%s=\"true\") found", models.AnnotationDefaultStorageClass)
	}
	return latest, nil
}

// ListVolumes lists all volumes for the authenticated user
func (sc *Controller) ListVolumes(r *http.Request) (web.ApiResponse[[]*models.Volume], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)

	user := GetUserFromContext(ctx)
	if user == nil {
		return web.ApiResponse[[]*models.Volume]{}, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: missingUserMessage,
		}
	}
	namespace := sc.getNamespaceOfUser(user)
	if namespace == "" {
		namespace = sc.mgrOpts.SystemNamespace
	}

	volumes, err := sc.manager.ListVolumes(ctx, namespace, user.ID.String())
	if err != nil {
		log.Error(err, "Failed to list volumes", "namespace", namespace, "user", user.ID)
		return web.ApiResponse[[]*models.Volume]{}, &web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: "Failed to list volumes",
		}
	}

	result := make([]*models.Volume, 0, len(volumes))
	for _, v := range volumes {
		result = append(result, &models.Volume{
			Name:     v.Name,
			VolumeID: v.VolumeID,
		})
	}

	return web.ApiResponse[[]*models.Volume]{
		Code: http.StatusOK,
		Body: result,
	}, nil
}

// GetVolume retrieves a volume by volumeID
func (sc *Controller) GetVolume(r *http.Request) (web.ApiResponse[*models.Volume], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)

	user := GetUserFromContext(ctx)
	if user == nil {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: missingUserMessage,
		}
	}
	namespace := sc.getNamespaceOfUser(user)
	if namespace == "" {
		namespace = sc.mgrOpts.SystemNamespace
	}

	volumeID := r.PathValue("volumeID")
	if volumeID == "" {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "volumeID is required",
		}
	}

	volumeInfo, err := sc.manager.GetVolume(ctx, namespace, volumeID, user.ID.String())
	if err != nil {
		log.Error(err, "Failed to get volume", "volumeID", volumeID, "namespace", namespace)
		if managererrors.GetErrCode(err) == managererrors.ErrorNotFound {
			return web.ApiResponse[*models.Volume]{}, &web.ApiError{
				Code:    http.StatusNotFound,
				Message: "Volume not found",
			}
		}
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: "Failed to get volume",
		}
	}
	// Infra.GetVolume enforces ownership: a foreign-owned volume yields a nil
	// result, indistinguishable from missing so callers cannot probe volume IDs.
	if volumeInfo == nil {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusNotFound,
			Message: "Volume not found",
		}
	}

	return web.ApiResponse[*models.Volume]{
		Code: http.StatusOK,
		Body: &models.Volume{
			Name:     volumeInfo.Name,
			VolumeID: volumeInfo.VolumeID,
		},
	}, nil
}

// ConnectVolume resolves a PVC-created volume by its PV name into an E2B
// volume reference through Infra.GetVolume. It is a pure lookup: no resource
// is created or modified. The volume ID is the PV name; the name is the bound
// PVC name. Ownership is enforced by GetVolume itself: foreign-owned volumes
// return the same not-found response as missing ones, so connect discloses
// nothing about them.
func (sc *Controller) ConnectVolume(r *http.Request) (web.ApiResponse[*models.Volume], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)

	user := GetUserFromContext(ctx)
	if user == nil {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: missingUserMessage,
		}
	}

	var request models.ConnectVolumeRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("invalid request body: %v", err),
		}
	}
	if errs := utilvalidation.IsDNS1123Subdomain(request.Name); len(errs) > 0 {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("invalid volume name %q: %s", request.Name, strings.Join(errs, ", ")),
		}
	}

	namespace := sc.getNamespaceOfUser(user)
	if namespace == "" {
		namespace = sc.mgrOpts.SystemNamespace
	}

	volumeInfo, err := sc.manager.GetVolume(ctx, namespace, request.Name, user.ID.String())
	if err != nil {
		if managererrors.GetErrCode(err) == managererrors.ErrorNotFound {
			return web.ApiResponse[*models.Volume]{}, &web.ApiError{
				Code:    http.StatusNotFound,
				Message: "Volume not found",
			}
		}
		log.Error(err, "Failed to get volume", "name", request.Name)
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: "Failed to get volume",
		}
	}

	// A nil result means the volume is owned by someone else; Infra already
	// logged the denial. Report it exactly like a missing volume.
	if volumeInfo == nil {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusNotFound,
			Message: "Volume not found",
		}
	}

	log.Info("Volume connected", "name", volumeInfo.Name, "volumeID", volumeInfo.VolumeID, "user", user.ID)
	return web.ApiResponse[*models.Volume]{
		Code: http.StatusOK,
		Body: &models.Volume{
			Name:     volumeInfo.Name,
			VolumeID: volumeInfo.VolumeID,
		},
	}, nil
}

// DeleteVolume deletes a volume by volumeID
func (sc *Controller) DeleteVolume(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)

	user := GetUserFromContext(ctx)
	if user == nil {
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: missingUserMessage,
		}
	}
	namespace := sc.getNamespaceOfUser(user)
	if namespace == "" {
		namespace = sc.mgrOpts.SystemNamespace
	}

	volumeID := r.PathValue("volumeID")
	if volumeID == "" {
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "volumeID is required",
		}
	}

	if err := sc.manager.DeleteVolume(ctx, namespace, volumeID, user.ID.String()); err != nil {
		log.Error(err, "Failed to delete volume", "volumeID", volumeID, "namespace", namespace)
		switch managererrors.GetErrCode(err) {
		case managererrors.ErrorNotFound, managererrors.ErrorNotAllowed:
			// Foreign-owned volumes answer like missing ones so deletion
			// cannot probe other users' volumes.
			return web.ApiResponse[struct{}]{}, &web.ApiError{
				Code:    http.StatusNotFound,
				Message: "Volume not found",
			}
		}
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: "Failed to delete volume",
		}
	}

	return web.ApiResponse[struct{}]{
		Code: http.StatusNoContent,
	}, nil
}

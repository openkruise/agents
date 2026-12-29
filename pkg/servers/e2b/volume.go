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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
)

// volumeNamespaceOfUser resolves the caller's team namespace for volume
// operations. The cluster-scoped admin team falls back to the system namespace.
func (sc *Controller) volumeNamespaceOfUser(user *models.CreatedTeamAPIKey) string {
	namespace := sc.getNamespaceOfUser(user)
	if namespace == "" {
		namespace = sc.mgrOpts.SystemNamespace
	}
	return namespace
}

// volumeNamespace resolves the caller's team namespace for volume operations.
// The cluster-scoped admin team falls back to the system namespace.
func (sc *Controller) volumeNamespace(r *http.Request) (string, *models.CreatedTeamAPIKey, *web.ApiError) {
	user := GetUserFromContext(r.Context())
	if user == nil {
		return "", nil, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: "User is empty",
		}
	}
	return sc.volumeNamespaceOfUser(user), user, nil
}

// CreateVolume creates a new persistent volume for the user.
func (sc *Controller) CreateVolume(r *http.Request) (web.ApiResponse[*models.Volume], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)

	namespace, _, apiErr := sc.volumeNamespace(r)
	if apiErr != nil {
		return web.ApiResponse[*models.Volume]{}, apiErr
	}

	// Parse request body and headers
	req, parseErr := parseCreateVolumeRequest(r)
	if parseErr != nil {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: parseErr.Error(),
		}
	}
	log.Info("create volume request received", "request", req)

	volumeInfo, err := sc.manager.CreateVolume(ctx, sandboxmanager.CreateVolumeOptions{
		Namespace: namespace,
		Name:      req.Name,
		ByteSize:  req.Extensions.ByteSize,
		OpenKruise: sandboxmanager.OpenKruiseCreateVolumeOptions{
			StorageClass:     req.Extensions.StorageClass,
			AccessMode:       req.Extensions.AccessMode,
			WaitBoundTimeout: req.Extensions.WaitBoundSeconds,
		},
	})
	if err != nil {
		log.Error(err, "Failed to create volume", "name", req.Name, "namespace", namespace)
		if errors.Is(err, managererrors.ErrVolumeConfigLookup) {
			return web.ApiResponse[*models.Volume]{}, &web.ApiError{
				Code:    http.StatusInternalServerError,
				Message: "Failed to resolve storage class",
			}
		}
		var domainErr *managererrors.Error
		if errors.As(err, &domainErr) {
			switch domainErr.Code {
			case managererrors.ErrorBadRequest:
				return web.ApiResponse[*models.Volume]{}, &web.ApiError{
					Code:    http.StatusBadRequest,
					Message: domainErr.Message,
				}
			case managererrors.ErrorConflict:
				return web.ApiResponse[*models.Volume]{}, &web.ApiError{
					Code:    http.StatusConflict,
					Message: domainErr.Message,
				}
			}
		}
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: fmt.Sprintf("Failed to create volume: %v", err),
		}
	}
	log.Info("Volume created", "name", volumeInfo.Name, "namespace", namespace)
	return web.ApiResponse[*models.Volume]{
		Code: http.StatusCreated,
		Body: &models.Volume{
			Name:     volumeInfo.Name,
			VolumeID: volumeInfo.VolumeID,
			Token:    "",
		},
	}, nil
}

func parseCreateVolumeRequest(r *http.Request) (models.NewVolumeRequest, error) {
	var request models.NewVolumeRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		return request, fmt.Errorf("invalid request body: %w", err)
	}

	if err := request.ParseExtensions(r.Header); err != nil {
		return request, fmt.Errorf("bad extension param: %w", err)
	}

	if errs := utilvalidation.IsDNS1123Label(request.Name); len(errs) > 0 {
		return request, fmt.Errorf("invalid volume name %q: %s", request.Name, strings.Join(errs, ", "))
	}
	return request, nil
}

// ListVolumes lists all volumes for the authenticated user
func (sc *Controller) ListVolumes(r *http.Request) (web.ApiResponse[[]*models.Volume], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)

	namespace, user, apiErr := sc.volumeNamespace(r)
	if apiErr != nil {
		return web.ApiResponse[[]*models.Volume]{}, apiErr
	}

	volumes, err := sc.manager.ListVolumes(ctx, namespace)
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

	namespace, _, apiErr := sc.volumeNamespace(r)
	if apiErr != nil {
		return web.ApiResponse[*models.Volume]{}, apiErr
	}

	volumeID := r.PathValue("volumeID")
	if volumeID == "" {
		return web.ApiResponse[*models.Volume]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "volumeID is required",
		}
	}

	volumeInfo, err := sc.manager.GetVolume(ctx, namespace, volumeID)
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

	namespace, _, apiErr := sc.volumeNamespace(r)
	if apiErr != nil {
		return web.ApiResponse[struct{}]{}, apiErr
	}

	volumeID := r.PathValue("volumeID")
	if volumeID == "" {
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "volumeID is required",
		}
	}

	if err := sc.manager.DeleteVolume(ctx, namespace, volumeID); err != nil {
		log.Error(err, "Failed to delete volume", "volumeID", volumeID, "namespace", namespace)
		if managererrors.GetErrCode(err) == managererrors.ErrorNotFound {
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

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

package sandboxcr

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/volumesize"
)

// CreateVolume creates a new PersistentVolumeClaim for the user
func (i *Infra) CreateVolume(ctx context.Context, opts infra.CreateVolumeOptions) (*infra.VolumeInfo, error) {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("create volume options", "options", opts)

	if err := i.resolveVolumeOptions(ctx, &opts); err != nil {
		return nil, err
	}

	// Create PVC
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      opts.Name,
			Namespace: opts.Namespace,
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: opts.UserID,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.PersistentVolumeAccessMode(opts.OpenKruise.AccessMode)},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: *resource.NewQuantity(opts.ByteSize, resource.BinarySI),
				},
			},
			StorageClassName: &opts.OpenKruise.StorageClass,
		},
	}

	err := i.Cache.GetClient().Create(ctx, pvc)
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			// PVC already exists — check ownership for idempotent handling
			existingPVC := &corev1.PersistentVolumeClaim{}
			if getErr := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: opts.Name}, existingPVC); getErr != nil {
				log.Error(getErr, "Failed to get existing PVC", "name", opts.Name, "namespace", opts.Namespace)
				return nil, fmt.Errorf("failed to get existing PVC: %w", getErr)
			}
			if owner := existingPVC.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; owner != opts.UserID {
				log.Error(err, "PVC exists but belongs to another user", "name", opts.Name, "namespace", opts.Namespace, "owner", owner)
				return nil, managererrors.NewError(managererrors.ErrorNotAllowed, "volume %s is owned by another user", opts.Name)
			}
			// Same user — if already bound, return idempotent response immediately
			if existingPVC.Spec.VolumeName != "" && existingPVC.Status.Phase == corev1.ClaimBound {
				log.Info("PVC already exists and bound, returning existing volume", "name", opts.Name, "namespace", opts.Namespace)
				return &infra.VolumeInfo{
					Name:     existingPVC.Name,
					VolumeID: existingPVC.Spec.VolumeName,
				}, nil
			}
			// PVC exists but not yet bound — fall through to wait logic
			pvc = existingPVC
			log.Info("PVC already exists but not bound, waiting for binding", "name", opts.Name, "namespace", opts.Namespace)
		} else {
			log.Error(err, "Failed to create PVC", "name", opts.Name, "namespace", opts.Namespace)
			return nil, fmt.Errorf("failed to create PVC: %w", err)
		}
	}

	log.Info("PVC created, waiting", "name", pvc.Name, "namespace", opts.Namespace)

	// Wait for PVC to be bound using cache-backed wait task
	task := i.Cache.NewPVCTask(ctx, pvc)
	if err := task.Wait(opts.OpenKruise.WaitBoundTimeout); err != nil {
		log.Error(err, "Failed to wait for PVC", "name", opts.Name, "namespace", opts.Namespace)
		var waitErr *cacheutils.WaitNotSatisfiedError
		if errors.As(err, &waitErr) {
			return nil, managererrors.WrapError(managererrors.ErrorInternal, err, "volume %s/%s was not bound within %s. Check its binding status before retrying", opts.Namespace, opts.Name, waitErr.Timeout)
		}
		return nil, fmt.Errorf("failed to wait for PVC %s/%s: %w", opts.Namespace, opts.Name, err)
	}

	// Get the bound PVC from cache
	boundPVC := &corev1.PersistentVolumeClaim{}
	if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: opts.Name}, boundPVC); err != nil {
		log.Error(err, "Failed to get bound PVC", "name", opts.Name, "namespace", opts.Namespace)
		return nil, fmt.Errorf("failed to get bound PVC: %w", err)
	}
	// The PVC may have been replaced or re-owned after the wait completed.
	if boundPVC.UID != pvc.UID {
		return nil, fmt.Errorf("PVC %s/%s was replaced while waiting for binding", opts.Namespace, opts.Name)
	}
	if owner := boundPVC.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; owner != opts.UserID {
		return nil, managererrors.NewError(managererrors.ErrorNotAllowed, "volume %s is owned by another user", opts.Name)
	}

	log.Info("Volume created and bound", "name", boundPVC.Name, "namespace", opts.Namespace, "volumeID", boundPVC.Spec.VolumeName)

	return &infra.VolumeInfo{
		Name:     boundPVC.Name,
		VolumeID: boundPVC.Spec.VolumeName,
	}, nil
}

// ListVolumes lists all volumes for a user in a namespace
func (i *Infra) ListVolumes(ctx context.Context, opts infra.ListVolumesOptions) ([]infra.VolumeInfo, error) {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("list volumes", "userId", opts.UserID, "namespace", opts.Namespace)

	// List PVCs using User index for efficient filtering
	pvcList := &corev1.PersistentVolumeClaimList{}
	err := i.Cache.GetClient().List(ctx, pvcList,
		client.InNamespace(opts.Namespace),
		client.MatchingFields{cache.IndexUser: opts.UserID},
	)
	if err != nil {
		log.Error(err, "Failed to list PVCs", "namespace", opts.Namespace, "userId", opts.UserID)
		return nil, fmt.Errorf("failed to list PVCs: %w", err)
	}

	volumes := make([]infra.VolumeInfo, 0, len(pvcList.Items))
	for _, pvc := range pvcList.Items {
		volumes = append(volumes, infra.VolumeInfo{
			Name:     pvc.Name,
			VolumeID: pvc.Spec.VolumeName,
		})
	}

	return volumes, nil
}

// getVolumePVC resolves the PVC bound to the PV named volumeID within the
// caller's namespace through the PVC volume-name index. Volumes are
// PVC-created; a PV without a bound PVC in the namespace is not a volume and
// yields an ErrorNotFound domain error. Multiple bound PVCs naming the same PV
// are ambiguous and yield an error instead of an order-dependent pick.
func (i *Infra) getVolumePVC(ctx context.Context, namespace, volumeID string) (*corev1.PersistentVolumeClaim, error) {
	pvcList := &corev1.PersistentVolumeClaimList{}
	if err := i.Cache.GetClient().List(ctx, pvcList,
		client.InNamespace(namespace),
		client.MatchingFields{cache.IndexVolumeName: volumeID},
	); err != nil {
		return nil, fmt.Errorf("failed to list PVCs by volume name %s: %w", volumeID, err)
	}
	if len(pvcList.Items) == 0 {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "volume not found: %s", volumeID)
	}
	if len(pvcList.Items) > 1 {
		return nil, managererrors.NewError(managererrors.ErrorInternal, "volume %s is claimed by multiple bound PVCs; binding is ambiguous", volumeID)
	}
	return &pvcList.Items[0], nil
}

// GetVolume retrieves a volume by volumeID (PV Name) through the PVC
// volume-name index in the caller's namespace. The volume name is the PVC
// name. opts.UserID is the caller: a volume owned by someone else yields a
// nil result with no error, indistinguishable from missing to the caller,
// and the denial is logged. A PVC without an owner annotation is unowned and
// accessible to any caller.
func (i *Infra) GetVolume(ctx context.Context, opts infra.GetVolumeOptions) (*infra.VolumeInfo, error) {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("get volume", "volumeID", opts.VolumeID, "namespace", opts.Namespace, "userId", opts.UserID)

	pvc, err := i.getVolumePVC(ctx, opts.Namespace, opts.VolumeID)
	if err != nil {
		if managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
			log.Error(err, "Failed to get volume", "volumeID", opts.VolumeID)
		}
		return nil, err
	}
	if owner := pvc.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; owner != "" && owner != opts.UserID {
		log.Info("volume access denied: owner mismatch", "volumeID", opts.VolumeID, "namespace", opts.Namespace, "owner", owner, "user", opts.UserID)
		return nil, nil
	}
	return &infra.VolumeInfo{
		Name:     pvc.Name,
		VolumeID: pvc.Spec.VolumeName,
	}, nil
}

// DeleteVolume deletes a volume by volumeID (PV Name), resolving the PVC
// through the same volume-name index lookup as GetVolume within the caller's
// namespace. Deletion requires an explicit owner match on the resolved PVC —
// an unowned claim is not deletable through the API — and carries
// UID/resourceVersion preconditions, so a claim replaced or re-owned after the
// caller's authorization snapshot is never deleted.
func (i *Infra) DeleteVolume(ctx context.Context, opts infra.DeleteVolumeOptions) error {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("delete volume", "volumeID", opts.VolumeID, "namespace", opts.Namespace, "userId", opts.UserID)

	pvc, err := i.getVolumePVC(ctx, opts.Namespace, opts.VolumeID)
	if err != nil {
		if managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
			log.Error(err, "Failed to resolve volume for deletion", "volumeID", opts.VolumeID, "namespace", opts.Namespace)
		}
		return err
	}

	// An explicit owner is required: deleting a pre-existing unowned PVC could
	// destroy the backing volume and its data under a Delete reclaim policy.
	if owner := pvc.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; owner == "" || owner != opts.UserID {
		log.Info("volume delete denied: owner mismatch", "volumeID", opts.VolumeID, "namespace", opts.Namespace, "owner", owner, "user", opts.UserID)
		return managererrors.NewError(managererrors.ErrorNotAllowed, "volume %s is not owned by the caller", opts.VolumeID)
	}

	// Delete the resolved PVC with preconditions so a replacement or concurrent
	// update since the lookup aborts the delete; ignore NotFound for races where
	// the PVC is already gone.
	uid, resourceVersion := pvc.UID, pvc.ResourceVersion
	err = i.Cache.GetClient().Delete(ctx, pvc, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion})
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Failed to delete PVC", "name", pvc.Name, "namespace", opts.Namespace)
		return fmt.Errorf("failed to delete PVC: %w", err)
	}

	log.Info("Volume deleted", "name", pvc.Name, "namespace", opts.Namespace, "volumeID", opts.VolumeID)
	return nil
}

const (
	annotationDefaultStorageClass     = agentsv1alpha1.E2BPrefix + "default-storage-class"
	annotationVolumeDefaultSize       = agentsv1alpha1.E2BPrefix + "default-volume-size"
	annotationVolumeDefaultAccessMode = agentsv1alpha1.E2BPrefix + "default-volume-access-mode"
)

func (i *Infra) resolveVolumeOptions(ctx context.Context, opts *infra.CreateVolumeOptions) error {
	settings := &opts.OpenKruise
	class, err := i.resolveStorageClass(ctx, settings.StorageClass)
	if err != nil {
		return err
	}
	settings.StorageClass = class.Name
	if class.VolumeBindingMode != nil && *class.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer {
		return managererrors.NewError(managererrors.ErrorBadRequest, "invalid storage class: storage class %q uses WaitForFirstConsumer binding mode, which is not supported. Please use a StorageClass with Immediate binding mode", class.Name)
	}
	if raw := class.Annotations[annotationVolumeDefaultSize]; opts.ByteSize == 0 && raw != "" {
		opts.ByteSize, err = volumesize.Parse(raw)
		if err != nil {
			return managererrors.WrapError(managererrors.ErrorBadRequest, err, "invalid %s annotation on storage class %q: %v", annotationVolumeDefaultSize, class.Name, err)
		}
	}
	if settings.AccessMode == "" {
		settings.AccessMode = class.Annotations[annotationVolumeDefaultAccessMode]
	}
	switch corev1.PersistentVolumeAccessMode(settings.AccessMode) {
	case "":
		return managererrors.NewError(managererrors.ErrorBadRequest, "access mode is required")
	case corev1.ReadWriteOnce, corev1.ReadOnlyMany, corev1.ReadWriteMany, corev1.ReadWriteOncePod:
	default:
		return managererrors.NewError(managererrors.ErrorBadRequest, "unsupported access mode %q, must be one of: ReadWriteOnce, ReadOnlyMany, ReadWriteMany, ReadWriteOncePod", settings.AccessMode)
	}
	if opts.ByteSize <= 0 {
		return managererrors.NewError(managererrors.ErrorBadRequest, "invalid storage size: must be a positive value")
	}
	if settings.WaitBoundTimeout <= 0 {
		settings.WaitBoundTimeout = consts.DefaultWaitBoundPVCTimeout
	}
	return nil
}

// resolveStorageClass reads the named class or the most recently created
// class marked as the volume default. The cluster PVC default is independent.
func (i *Infra) resolveStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	var class *storagev1.StorageClass
	if name != "" {
		class = &storagev1.StorageClass{}
		if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, managererrors.NewError(managererrors.ErrorBadRequest, "invalid storage class: storage class %q not found", name)
			}
			return nil, fmt.Errorf("%w: get %q: %w", managererrors.ErrVolumeConfigLookup, name, err)
		}
	} else {
		var classes storagev1.StorageClassList
		if err := i.Cache.GetClient().List(ctx, &classes); err != nil {
			return nil, fmt.Errorf("%w: list: %w", managererrors.ErrVolumeConfigLookup, err)
		}
		for idx := range classes.Items {
			candidate := &classes.Items[idx]
			if candidate.Annotations[annotationDefaultStorageClass] != "true" {
				continue
			}
			if class == nil || candidate.CreationTimestamp.After(class.CreationTimestamp.Time) {
				class = candidate
			}
		}
		if class == nil {
			return nil, managererrors.NewError(managererrors.ErrorBadRequest, "invalid storage class: storage class is required: no default StorageClass (%s=\"true\") found", annotationDefaultStorageClass)
		}
	}
	return class, nil
}

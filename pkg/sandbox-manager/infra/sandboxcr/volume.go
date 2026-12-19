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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// CreateVolume creates a new PersistentVolumeClaim for the user
func (i *Infra) CreateVolume(ctx context.Context, opts infra.CreateVolumeOptions) (*infra.VolumeInfo, error) {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("create volume options", "options", opts)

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
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.PersistentVolumeAccessMode(opts.AccessMode)},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: opts.StorageSize,
				},
			},
			StorageClassName: &opts.StorageClass,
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
					Owner:    existingPVC.GetAnnotations()[agentsv1alpha1.AnnotationOwner],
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
	if err := task.Wait(opts.WaitBoundTimeout); err != nil {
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

	log.Info("Volume created and bound", "name", boundPVC.Name, "namespace", opts.Namespace, "volumeID", boundPVC.Spec.VolumeName)

	return &infra.VolumeInfo{
		Name:     boundPVC.Name,
		VolumeID: boundPVC.Spec.VolumeName,
		Owner:    boundPVC.GetAnnotations()[agentsv1alpha1.AnnotationOwner],
	}, nil
}

// ListVolumes lists all volumes for a user in a namespace
func (i *Infra) ListVolumes(ctx context.Context, opts infra.ListVolumesOptions) ([]*infra.VolumeInfo, error) {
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

	volumes := make([]*infra.VolumeInfo, 0, len(pvcList.Items))
	for _, pvc := range pvcList.Items {
		owner := pvc.GetAnnotations()[agentsv1alpha1.AnnotationOwner]
		if owner != opts.UserID {
			continue
		}
		volumes = append(volumes, &infra.VolumeInfo{
			Name:     pvc.Name,
			VolumeID: pvc.Spec.VolumeName,
			Owner:    owner,
		})
	}

	return volumes, nil
}

// Unresolved bindings must remain visible so validation can run before binding checks.
func (i *Infra) getVolumePVC(ctx context.Context, namespace, volumeID, userID string) (*corev1.PersistentVolumeClaim, *corev1.ObjectReference, error) {
	pvcList := &corev1.PersistentVolumeClaimList{}
	if err := i.Cache.GetClient().List(ctx, pvcList,
		client.InNamespace(namespace),
		client.MatchingFields{cache.IndexVolumeName: volumeID},
	); err != nil {
		return nil, nil, fmt.Errorf("failed to list PVCs by volume name %s: %w", volumeID, err)
	}
	if len(pvcList.Items) > 1 {
		for idx := range pvcList.Items {
			if err := validateVolumeOwner(ctx, &pvcList.Items[idx], volumeID, userID); err == nil {
				return nil, nil, managererrors.NewError(managererrors.ErrorInternal, "volume %s is claimed by multiple bound PVCs; binding is ambiguous", volumeID)
			}
		}
		return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "volume not found: %s", volumeID)
	}
	if len(pvcList.Items) == 1 {
		return &pvcList.Items[0], nil, nil
	}
	notFound := managererrors.NewError(managererrors.ErrorNotFound, "volume not found: %s", volumeID)
	pv := &corev1.PersistentVolume{}
	if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Name: volumeID}, pv); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, notFound
		}
		return nil, nil, fmt.Errorf("failed to get persistent volume %s: %w", volumeID, err)
	}
	ref := pv.Spec.ClaimRef
	if ref == nil || (namespace != "" && ref.Namespace != namespace) {
		return nil, nil, notFound
	}
	pvc := &corev1.PersistentVolumeClaim{}
	// The index miss can mean namespace or label filters hid the claim.
	if err := i.APIReader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, notFound
		}
		return nil, nil, fmt.Errorf("failed to get volume claim: %w", err)
	}
	return pvc, ref, nil
}

func validateVolumeOwner(ctx context.Context, pvc *corev1.PersistentVolumeClaim, volumeID, userID string) error {
	if owner := pvc.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; owner != "" && owner != userID {
		klog.FromContext(ctx).Info("Volume owner mismatch", "volumeID", volumeID, "owner", owner, "user", userID)
		return managererrors.NewError(managererrors.ErrorNotFound, "volume not found: %s", volumeID)
	}
	return nil
}

func validateVolumeBinding(pvc *corev1.PersistentVolumeClaim, ref *corev1.ObjectReference, volumeID string) error {
	if pvc.Spec.VolumeName != volumeID || pvc.Status.Phase != corev1.ClaimBound {
		return managererrors.NewError(managererrors.ErrorNotFound, "volume not found: %s", volumeID)
	}
	if ref != nil && ref.UID != "" && ref.UID != pvc.UID {
		return managererrors.NewError(managererrors.ErrorInternal, "volume %s has an inconsistent claim binding", volumeID)
	}
	return nil
}

func (i *Infra) GetVolume(ctx context.Context, opts infra.GetVolumeOptions) (*infra.VolumeInfo, error) {
	pvc, ref, err := i.getVolumePVC(ctx, opts.Namespace, opts.VolumeID, opts.UserID)
	if err != nil {
		return nil, err
	}
	if err := validateVolumeOwner(ctx, pvc, opts.VolumeID, opts.UserID); err != nil {
		return nil, err
	}
	volume := &infra.VolumeInfo{
		Name:     pvc.Name,
		VolumeID: opts.VolumeID,
		Owner:    pvc.GetAnnotations()[agentsv1alpha1.AnnotationOwner],
	}
	return volume, validateVolumeBinding(pvc, ref, opts.VolumeID)
}

func (i *Infra) DeleteVolume(ctx context.Context, opts infra.DeleteVolumeOptions) error {
	log := klog.FromContext(ctx)
	pvc, ref, err := i.getVolumePVC(ctx, opts.Namespace, opts.VolumeID, opts.UserID)
	if err != nil {
		return err
	}
	if err := validateVolumeOwner(ctx, pvc, opts.VolumeID, opts.UserID); err != nil {
		return err
	}
	if err := validateVolumeBinding(pvc, ref, opts.VolumeID); err != nil {
		return err
	}

	// Preconditions prevent deleting a claim replaced or changed after this read.
	uid, resourceVersion := pvc.UID, pvc.ResourceVersion
	err = i.Cache.GetClient().Delete(ctx, pvc, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion})
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Failed to delete PVC", "name", pvc.Name, "namespace", opts.Namespace)
		return fmt.Errorf("failed to delete PVC: %w", err)
	}
	log.Info("Volume deleted", "name", pvc.Name, "namespace", opts.Namespace, "volumeID", opts.VolumeID)
	return nil
}

// GetStorageClass reads a cluster StorageClass by name through the informer
// cache. Kubernetes API errors are returned unwrapped for caller classification.
func (i *Infra) GetStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	class := &storagev1.StorageClass{}
	if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		return nil, err
	}
	return class, nil
}

// ListStorageClasses lists cluster StorageClasses through the informer cache.
func (i *Infra) ListStorageClasses(ctx context.Context) (*storagev1.StorageClassList, error) {
	list := &storagev1.StorageClassList{}
	if err := i.Cache.GetClient().List(ctx, list); err != nil {
		return nil, err
	}
	return list, nil
}

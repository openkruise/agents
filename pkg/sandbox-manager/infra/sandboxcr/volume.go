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
	"slices"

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

// CreateVolume creates a new PersistentVolumeClaim for the team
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
			// A same-name PVC in the team namespace belongs to the team, so
			// handle it idempotently.
			existingPVC := &corev1.PersistentVolumeClaim{}
			if getErr := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: opts.Name}, existingPVC); getErr != nil {
				log.Error(getErr, "Failed to get existing PVC", "name", opts.Name, "namespace", opts.Namespace)
				return nil, fmt.Errorf("failed to get existing PVC: %w", getErr)
			}
			// A controller-owned claim (e.g. a Sandbox data claim) is not a user
			// volume; reusing it would expose its binding through the create
			// response or wait on a claim the caller does not own.
			if metav1.GetControllerOfNoCopy(existingPVC) != nil {
				return nil, managererrors.NewError(managererrors.ErrorConflict, "volume name %s is used by a controller-owned claim", opts.Name)
			}
			// Reuse is idempotent only for a matching specification; the claim
			// may predate the API or have been created outside it. An access-mode
			// superset satisfies the request: the claim supports the requested mode.
			existingSize := existingPVC.Spec.Resources.Requests[corev1.ResourceStorage]
			existingClass := ""
			if existingPVC.Spec.StorageClassName != nil {
				existingClass = *existingPVC.Spec.StorageClassName
			}
			if existingSize.Value() != opts.ByteSize || existingClass != opts.OpenKruise.StorageClass ||
				!slices.Contains(existingPVC.Spec.AccessModes, corev1.PersistentVolumeAccessMode(opts.OpenKruise.AccessMode)) {
				return nil, managererrors.NewError(managererrors.ErrorConflict, "volume name %s already exists with a different size, storage class, or access mode", opts.Name)
			}
			// If already bound, return idempotent response immediately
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

	log.Info("Volume created and bound", "name", boundPVC.Name, "namespace", opts.Namespace, "volumeID", boundPVC.Spec.VolumeName)

	return &infra.VolumeInfo{
		Name:     boundPVC.Name,
		VolumeID: boundPVC.Spec.VolumeName,
	}, nil
}

// ListVolumes lists the team's bound volumes in a namespace. PVCs controlled by
// another object (e.g. a Sandbox's data claims) are not user volumes and are
// excluded so they cannot be listed or deleted through the volume API.
func (i *Infra) ListVolumes(ctx context.Context, opts infra.ListVolumesOptions) ([]infra.VolumeInfo, error) {
	log := klog.FromContext(ctx)
	log.V(logs.DebugLogLevel).Info("list volumes", "namespace", opts.Namespace)

	// An empty namespace must not widen visibility across teams.
	if opts.Namespace == "" {
		return []infra.VolumeInfo{}, nil
	}

	pvcList := &corev1.PersistentVolumeClaimList{}
	err := i.Cache.GetClient().List(ctx, pvcList, client.InNamespace(opts.Namespace))
	if err != nil {
		log.Error(err, "Failed to list PVCs", "namespace", opts.Namespace)
		return nil, fmt.Errorf("failed to list PVCs: %w", err)
	}

	volumes := make([]infra.VolumeInfo, 0, len(pvcList.Items))
	for idx := range pvcList.Items {
		pvc := &pvcList.Items[idx]
		if !isUserVolume(pvc) {
			continue
		}
		volumes = append(volumes, infra.VolumeInfo{
			Name:     pvc.Name,
			VolumeID: pvc.Spec.VolumeName,
		})
	}

	return volumes, nil
}

// isUserVolume reports whether a PVC is a standalone bound volume rather than a
// pending claim or a PVC owned by another controller (e.g. a Sandbox).
func isUserVolume(pvc *corev1.PersistentVolumeClaim) bool {
	return pvc.Status.Phase == corev1.ClaimBound &&
		pvc.Spec.VolumeName != "" &&
		metav1.GetControllerOfNoCopy(pvc) == nil
}

// getVolumePVC resolves the team's user PVC bound to volumeID: first through
// the volume-name index in the team namespace, then through the PV's ClaimRef
// when the index misses. A returned PVC is always Bound, not controller-owned,
// and bound to exactly volumeID. A raw PV (no claim), an inaccessible claim,
// or an empty namespace is not a team volume and answers not found. The
// returned PV is the cached PV observed during the ClaimRef fallback, or nil
// when the fallback did not read one; callers may reuse it to avoid a second
// read.
func (i *Infra) getVolumePVC(ctx context.Context, namespace, volumeID string) (*corev1.PersistentVolumeClaim, *corev1.PersistentVolume, error) {
	notFound := managererrors.NewError(managererrors.ErrorNotFound, "volume not found: %s", volumeID)
	// An empty namespace must not widen visibility across teams.
	if namespace == "" {
		return nil, nil, notFound
	}
	pvcList := &corev1.PersistentVolumeClaimList{}
	if err := i.Cache.GetClient().List(ctx, pvcList,
		client.InNamespace(namespace),
		client.MatchingFields{cache.IndexVolumeName: volumeID},
	); err != nil {
		return nil, nil, fmt.Errorf("failed to list PVCs by volume name %s: %w", volumeID, err)
	}
	var candidates []*corev1.PersistentVolumeClaim
	for idx := range pvcList.Items {
		if isUserVolume(&pvcList.Items[idx]) {
			candidates = append(candidates, &pvcList.Items[idx])
		}
	}
	if len(candidates) > 1 {
		return nil, nil, managererrors.NewError(managererrors.ErrorInternal, "volume %s is claimed by multiple bound PVCs; binding is ambiguous", volumeID)
	}
	if len(candidates) == 1 {
		return candidates[0], nil, nil
	}
	pv := &corev1.PersistentVolume{}
	if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Name: volumeID}, pv); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, notFound
		}
		return nil, nil, fmt.Errorf("failed to get persistent volume %s: %w", volumeID, err)
	}
	ref := pv.Spec.ClaimRef
	if ref == nil || ref.Namespace != namespace {
		return nil, pv, notFound
	}
	pvc := &corev1.PersistentVolumeClaim{}
	// The index miss can mean namespace or label filters hid the claim.
	if err := i.APIReader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, pv, notFound
		}
		return nil, pv, fmt.Errorf("failed to get volume claim: %w", err)
	}
	// A ClaimRef can name a claim rebound to another PV; only a claim bound
	// to exactly this volume resolves.
	if !isUserVolume(pvc) || pvc.Spec.VolumeName != volumeID {
		return nil, pv, notFound
	}
	// The live Bound PVC is authoritative: the cached PV's ClaimRef UID can
	// lag a rebinding, so it must not veto the claim. Delete safety comes
	// from the UID/resourceVersion preconditions on the claim itself.
	return pvc, pv, nil
}

func (i *Infra) GetVolume(ctx context.Context, opts infra.GetVolumeOptions) (*infra.VolumeInfo, error) {
	pvc, _, err := i.getVolumePVC(ctx, opts.Namespace, opts.VolumeID)
	if err != nil {
		return nil, err
	}
	return &infra.VolumeInfo{
		Name:     pvc.Name,
		VolumeID: opts.VolumeID,
	}, nil
}

// authorizeMountVolumes checks each distinct volume ID against the caller's
// team namespace as part of mount preparation. A team PVC bound to the ID or
// a raw cluster PV (a shared volume) passes; anything else is a bad request
// indistinguishable from a missing volume. Shared-volume classification
// stays inside this implementation and never reaches the neutral contract.
func (i *Infra) authorizeMountVolumes(ctx context.Context, callerNamespace string, volumeIDs []string) error {
	seen := make(map[string]struct{}, len(volumeIDs))
	for _, volumeID := range volumeIDs {
		if _, ok := seen[volumeID]; ok {
			continue
		}
		seen[volumeID] = struct{}{}
		if err := i.authorizeMountVolume(ctx, callerNamespace, volumeID); err != nil {
			return err
		}
	}
	return nil
}

func (i *Infra) authorizeMountVolume(ctx context.Context, callerNamespace, volumeID string) error {
	log := klog.FromContext(ctx)
	if callerNamespace == "" {
		return managererrors.NewError(managererrors.ErrorBadRequest, "volume %q not found", volumeID)
	}
	_, pv, err := i.getVolumePVC(ctx, callerNamespace, volumeID)
	if err == nil {
		return nil
	}
	if managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
		log.Error(err, "Failed to validate CSI volume ownership", "volumeID", volumeID)
		return managererrors.WrapError(managererrors.ErrorInternal, err, "Failed to validate CSI volume ownership")
	}
	// Not-found with no observed PV means the resolver already looked and the
	// PV is absent; no second read. An observed PV with no claim is a shared
	// volume any team may mount; an observed PV whose claim is inaccessible is
	// rejected. A conflicting binding is internal above, never shared.
	if pv == nil {
		return managererrors.NewError(managererrors.ErrorBadRequest, "volume %q not found", volumeID)
	}
	if pv.Spec.ClaimRef == nil {
		return nil
	}
	return managererrors.NewError(managererrors.ErrorBadRequest, "volume %q not found", volumeID)
}

func (i *Infra) DeleteVolume(ctx context.Context, opts infra.DeleteVolumeOptions) error {
	log := klog.FromContext(ctx)
	pvc, _, err := i.getVolumePVC(ctx, opts.Namespace, opts.VolumeID)
	if err != nil {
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

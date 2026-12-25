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

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	"github.com/openkruise/agents/pkg/utils/pathutils"
)

const (
	// EventReasonOndemandVolumeMountRejected is emitted when an on-demand volume
	// mount request carried by spec.ondemandVolumesMount cannot be applied.
	EventReasonOndemandVolumeMountRejected = "OndemandVolumeMountRejected"

	ondemandRemountRequestedValue = "true"

	// Size bounds for externally supplied mount configuration that is persisted
	// into annotations and forwarded to CSI NodePublishVolume. Lacking a CRD
	// maxLength schema, these are rejected explicitly instead of relying on the
	// overall Kubernetes object size limit.
	maxOndemandMountPathLen            = 4096 // Linux PATH_MAX
	maxOndemandMountPathComponentLen   = 255  // Linux NAME_MAX
	maxOndemandMountSubPathLen         = 4096
	maxOndemandMountPvNameLen          = 253 // Kubernetes DNS subdomain limit
	maxOndemandMountIDLen              = 256
	maxOndemandMountAttributes         = 32
	maxOndemandMountAttributeKeyLen    = 256
	maxOndemandMountAttributeValueLen  = 4096
	maxSandboxAnnotationsBytes         = 256 * 1024 // Kubernetes metadata annotations limit
	ondemandMountAgentIdentityAuthType = "agent-identity"
)

// MergeOndemandVolumesMount merges spec.ondemandVolumesMount entries into the
// persisted csi-volume-config list.
//
// Merge semantics:
//   - Entries already in existing that are not mentioned in incoming are kept.
//   - An incoming entry whose mountPath is absent from existing is appended.
//   - An incoming entry whose mountPath exists with an identical configuration
//     is skipped, so replaying the same spec is idempotent.
//   - An incoming entry whose mountPath exists with a different configuration is
//     rejected: replacing a live mount in place is not supported.
//
// Every incoming mount is validated before it can be persisted: the mountPath
// must be a normalized absolute non-root path outside the runtime's protected
// roots, no two merged mountPaths may overlap as ancestor/descendant, pvName and
// mountID must be within bounds, and path/attribute sizes stay within explicit
// limits. Rejecting bad input here keeps it out of the append-only
// csi-volume-config annotation, so a bad request can always be corrected by
// editing spec again instead of locking the sandbox in failed initialization.
//
// changed reports whether merged differs from existing.
func MergeOndemandVolumesMount(existing, incoming []agentsv1alpha1.CSIMountConfig) ([]agentsv1alpha1.CSIMountConfig, bool, error) {
	if len(incoming) == 0 {
		return existing, false, nil
	}
	protectedPaths := mountpath.ProtectedDirs()
	byPath := make(map[string]agentsv1alpha1.CSIMountConfig, len(existing))
	for _, m := range existing {
		byPath[m.MountPath] = m
	}
	merged := make([]agentsv1alpha1.CSIMountConfig, len(existing), len(existing)+len(incoming))
	copy(merged, existing)
	seen := make(map[string]struct{}, len(incoming))
	changed := false
	for i := range incoming {
		m := &incoming[i]
		if m.MountPath == "" {
			return nil, false, fmt.Errorf("ondemand volume mount has an empty mountPath")
		}
		if len(m.MountPath) > maxOndemandMountPathLen {
			return nil, false, fmt.Errorf("mountPath is too long: %d bytes exceeds the limit of %d", len(m.MountPath), maxOndemandMountPathLen)
		}
		if len(m.SubPath) > maxOndemandMountSubPathLen {
			return nil, false, fmt.Errorf("subPath for mountPath %q is too long: %d bytes exceeds the limit of %d", m.MountPath, len(m.SubPath), maxOndemandMountSubPathLen)
		}
		if len(m.MountID) > maxOndemandMountIDLen {
			return nil, false, fmt.Errorf("mountID for mountPath %q is too long: %d bytes exceeds the limit of %d", m.MountPath, len(m.MountID), maxOndemandMountIDLen)
		}
		if _, dup := seen[m.MountPath]; dup {
			return nil, false, fmt.Errorf("ondemand volume mount declares mountPath %q more than once", m.MountPath)
		}
		seen[m.MountPath] = struct{}{}
		cleanPath, pathErr := pathutils.NormalizeAbsoluteNonRootPath(m.MountPath)
		if pathErr != nil {
			return nil, false, fmt.Errorf("invalid mountPath %q: %w", m.MountPath, pathErr)
		}
		if cleanPath != m.MountPath {
			return nil, false, fmt.Errorf("mountPath %q is not normalized; use %q", m.MountPath, cleanPath)
		}
		for _, component := range strings.Split(strings.TrimPrefix(cleanPath, "/"), "/") {
			if len(component) > maxOndemandMountPathComponentLen {
				return nil, false, fmt.Errorf("mountPath %q has a path component too long: %d bytes exceeds the limit of %d", m.MountPath, len(component), maxOndemandMountPathComponentLen)
			}
		}
		if protected := mountpath.ProtectedPathConflict(cleanPath, protectedPaths); protected != "" {
			return nil, false, fmt.Errorf("mountPath %q conflicts with protected path %q", m.MountPath, protected)
		}
		if m.PvName == "" {
			return nil, false, fmt.Errorf("ondemand volume mount for mountPath %q has an empty pvName", m.MountPath)
		}
		if len(m.PvName) > maxOndemandMountPvNameLen {
			return nil, false, fmt.Errorf("pvName for mountPath %q is too long: %d bytes exceeds the limit of %d", m.MountPath, len(m.PvName), maxOndemandMountPvNameLen)
		}
		if len(m.Attributes) > maxOndemandMountAttributes {
			return nil, false, fmt.Errorf("mountPath %q declares %d attributes; the limit is %d", m.MountPath, len(m.Attributes), maxOndemandMountAttributes)
		}
		for key, value := range m.Attributes {
			if key == "" || len(key) > maxOndemandMountAttributeKeyLen {
				return nil, false, fmt.Errorf("mountPath %q has an attribute key of invalid length: key must be 1..%d bytes", m.MountPath, maxOndemandMountAttributeKeyLen)
			}
			if len(value) > maxOndemandMountAttributeValueLen {
				return nil, false, fmt.Errorf("mountPath %q has an attribute value too long: %d bytes exceeds the limit of %d", m.MountPath, len(value), maxOndemandMountAttributeValueLen)
			}
		}
		current, exists := byPath[m.MountPath]
		if !exists {
			added := *m.DeepCopy()
			merged = append(merged, added)
			byPath[m.MountPath] = added
			changed = true
			continue
		}
		if !apiequality.Semantic.DeepEqual(current, *m) {
			return nil, false, fmt.Errorf("mountPath %q is already configured with a different volume; changing an existing mountPath at runtime is not supported (existing pvName=%q subPath=%q readOnly=%t, requested pvName=%q subPath=%q readOnly=%t)",
				m.MountPath, current.PvName, current.SubPath, current.ReadOnly, m.PvName, m.SubPath, m.ReadOnly)
		}
	}
	if !changed {
		return existing, false, nil
	}
	for i := 0; i < len(merged); i++ {
		for j := i + 1; j < len(merged); j++ {
			if ondemandMountPathsOverlap(merged[i].MountPath, merged[j].MountPath) {
				return nil, false, fmt.Errorf("mountPath %q overlaps with mountPath %q; ancestor/descendant mount paths cannot both be mounted", merged[i].MountPath, merged[j].MountPath)
			}
		}
	}
	return merged, true, nil
}

// ondemandMountPathsOverlap reports whether one normalized mountPath is an
// ancestor of the other, which would let the deeper concurrent attach land
// inside the shallower volume.
func ondemandMountPathsOverlap(first, second string) bool {
	if first == second {
		return false
	}
	return strings.HasPrefix(second, first+"/") || strings.HasPrefix(first, second+"/")
}

func parseCSIVolumeConfigAnnotation(box *agentsv1alpha1.Sandbox) ([]agentsv1alpha1.CSIMountConfig, error) {
	raw := box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig]
	if raw == "" {
		return nil, nil
	}
	var mounts []agentsv1alpha1.CSIMountConfig
	if err := json.Unmarshal([]byte(raw), &mounts); err != nil {
		return nil, fmt.Errorf("failed to decode %s annotation: %w", agentsv1alpha1.AnnotationCSIVolumeConfig, err)
	}
	return mounts, nil
}

// ReconcileOndemandVolumesMount converts spec.ondemandVolumesMount changes into
// the persisted csi-volume-config annotation and arms a remount marker on the
// Sandbox. It returns the possibly patched Sandbox.
//
// Rejections (conflicting mountPath, invalid PV/attributes, invalid storage
// auth) are surfaced as an error log and a Warning event without mutating the
// Sandbox, so one bad request cannot wedge unrelated reconciliation. Transient
// validation failures (a just-created PV or secret not visible yet, API
// timeouts) and patch failures return an error so the reconcile retries.
func ReconcileOndemandVolumesMount(
	ctx context.Context,
	cli client.Client,
	apiReader client.Reader,
	recorder record.EventRecorder,
	box *agentsv1alpha1.Sandbox,
	registry storages.VolumeMountProviderRegistry,
) (*agentsv1alpha1.Sandbox, error) {
	if box == nil || len(box.Spec.OndemandVolumesMount) == 0 {
		return box, nil
	}
	logger := logf.FromContext(ctx)

	existing, err := parseCSIVolumeConfigAnnotation(box)
	if err != nil {
		recordOndemandMountRejected(ctx, recorder, box, err)
		return box, nil
	}
	merged, changed, err := MergeOndemandVolumesMount(existing, box.Spec.OndemandVolumesMount)
	if err != nil {
		recordOndemandMountRejected(ctx, recorder, box, err)
		return box, nil
	}
	if !changed {
		return box, nil
	}
	if len(merged) > claim.CSIMountCountLimit {
		recordOndemandMountRejected(ctx, recorder, box,
			fmt.Errorf("at most %d CSI mounts are allowed, got %d", claim.CSIMountCountLimit, len(merged)))
		return box, nil
	}
	if err := validateNewOndemandMounts(ctx, cli, apiReader, registry, existing, merged); err != nil {
		if isRetryableOndemandValidationError(err) {
			logger.Error(err, "ondemand volume mount validation deferred for retry", "sandbox", klog.KObj(box))
			return nil, err
		}
		recordOndemandMountRejected(ctx, recorder, box, err)
		return box, nil
	}
	mergedRaw, err := json.Marshal(merged)
	if err != nil {
		recordOndemandMountRejected(ctx, recorder, box, fmt.Errorf("failed to encode csi volume config: %w", err))
		return box, nil
	}

	// Rebuild storage-auth from the full merged list so agent-identity mounts
	// carry their credential metadata. A failure must not leave csi-volume-config
	// updated without its matching auth annotation.
	var storageAuthKey, storageAuthValue string
	if csiutils.BuildStorageAuthAnnotation != nil {
		storageAuthKey, storageAuthValue, err = csiutils.BuildStorageAuthAnnotation(ctx, cli, merged)
		if err != nil {
			if isRetryableOndemandValidationError(err) {
				logger.Error(err, "ondemand volume mount storage-auth deferred for retry", "sandbox", klog.KObj(box))
				return nil, err
			}
			recordOndemandMountRejected(ctx, recorder, box, fmt.Errorf("failed to build storage auth annotation: %w", err))
			return box, nil
		}
	}

	origin := box.DeepCopy()
	patch := client.MergeFrom(box)
	if origin.Annotations == nil {
		origin.Annotations = make(map[string]string)
	}
	origin.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig] = string(mergedRaw)
	if storageAuthKey != "" && storageAuthValue != "" {
		origin.Annotations[storageAuthKey] = storageAuthValue
	} else if csiutils.BuildStorageAuthAnnotation != nil {
		delete(origin.Annotations, agentsv1alpha1.AnnotationStorageAuth)
	}
	origin.Annotations[agentsv1alpha1.AnnotationCSIVolumeRemountRequested] = ondemandRemountRequestedValue
	if size := annotationsByteSize(origin.Annotations); size > maxSandboxAnnotationsBytes {
		recordOndemandMountRejected(ctx, recorder, box, fmt.Errorf(
			"sandbox annotations would grow to %d bytes, exceeding the limit of %d", size, maxSandboxAnnotationsBytes))
		return box, nil
	}

	patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchSandbox)
	err = cli.Patch(patchCtx, origin, patch)
	tracing.EndSpan(patchCtx, span, err)
	if err != nil {
		return nil, fmt.Errorf("failed to patch sandbox %s for ondemand volume mount: %w", klog.KObj(box), err)
	}
	logger.Info("patched ondemand volume mounts and armed remount", "sandbox", klog.KObj(box), "mountCount", len(merged))
	return origin, nil
}

// isRetryableOndemandValidationError reports whether a validation failure came
// from a transient Kubernetes read error (e.g. a just-created PV or secret is
// not visible in the informer cache yet) that a later reconcile can recover
// from, as opposed to a terminal configuration error.
func isRetryableOndemandValidationError(err error) bool {
	return apierrors.IsNotFound(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsInternalError(err) ||
		apierrors.IsServiceUnavailable(err)
}

// validateNewOndemandMounts validates only the merged entries that are new
// relative to the persisted annotation, so an unrelated stale existing entry
// cannot block appending a valid mount.
//
// PV and publish-secret reads go through the informer-backed client used by the
// shared generator (APIReader is only the existing GetFromInformerOrApiServer
// fallback for secrets). Returning those reads wrapped lets the caller classify
// transient cache misses as retryable before terminal generator rejections
// (unsupported driver, invalid attributes, bad subPath).
func validateNewOndemandMounts(
	ctx context.Context,
	cli client.Client,
	apiReader client.Reader,
	registry storages.VolumeMountProviderRegistry,
	existing, merged []agentsv1alpha1.CSIMountConfig,
) error {
	existingByPath := make(map[string]agentsv1alpha1.CSIMountConfig, len(existing))
	for _, m := range existing {
		existingByPath[m.MountPath] = m
	}
	if registry == nil {
		registry = storages.NewStorageProvider()
	}
	if apiReader == nil {
		apiReader = cli
	}
	handler := csiutils.NewCSIMountHandler(cli, apiReader, registry, utils.DefaultSandboxDeployNamespace)
	for _, m := range merged {
		if current, ok := existingByPath[m.MountPath]; ok && apiequality.Semantic.DeepEqual(current, m) {
			continue
		}
		if err := validateOndemandMountDependencies(ctx, cli, apiReader, m); err != nil {
			return fmt.Errorf("invalid ondemand volume mount for mountPath %q (pvName=%q): %w", m.MountPath, m.PvName, err)
		}
		if _, _, err := handler.GenerateNodePublishVolumeRequest(ctx, m); err != nil {
			return fmt.Errorf("invalid ondemand volume mount for mountPath %q (pvName=%q): %w", m.MountPath, m.PvName, err)
		}
	}
	return nil
}

// validateOndemandMountDependencies pre-reads the PV and its publish secret so
// transient cache or API failures surface as retryable errors instead of being
// wrapped into an opaque generator error.
func validateOndemandMountDependencies(
	ctx context.Context,
	cli client.Client,
	apiReader client.Reader,
	m agentsv1alpha1.CSIMountConfig,
) error {
	pv := &corev1.PersistentVolume{}
	if err := cli.Get(ctx, client.ObjectKey{Name: m.PvName}, pv); err != nil {
		return fmt.Errorf("failed to get persistent volume %q: %w", m.PvName, err)
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.VolumeAttributes["authType"] == ondemandMountAgentIdentityAuthType {
		return nil
	}
	ref := pv.Spec.CSI.NodePublishSecretRef
	if ref == nil {
		return nil
	}
	namespace := ref.Namespace
	if namespace == "" {
		namespace = utils.DefaultSandboxDeployNamespace
	}
	if namespace != utils.DefaultSandboxDeployNamespace {
		// Let the shared generator reject an invalid secret namespace terminally.
		return nil
	}
	secret := &corev1.Secret{}
	if err := utils.GetFromInformerOrApiServer(ctx, secret, client.ObjectKey{Namespace: namespace, Name: ref.Name}, cli, apiReader); err != nil {
		return fmt.Errorf("failed to get publish secret %s/%s: %w", namespace, ref.Name, err)
	}
	return nil
}

// annotationsByteSize returns the total key+value byte size used for the
// Kubernetes metadata.annotations budget check.
func annotationsByteSize(annotations map[string]string) int {
	total := 0
	for key, value := range annotations {
		total += len(key) + len(value)
	}
	return total
}

func recordOndemandMountRejected(ctx context.Context, recorder record.EventRecorder, box *agentsv1alpha1.Sandbox, err error) {
	logf.FromContext(ctx).Error(err, "reject ondemand volumes mount request", "sandbox", klog.KObj(box))
	if recorder == nil {
		return
	}
	recorder.Eventf(box, corev1.EventTypeWarning, EventReasonOndemandVolumeMountRejected, "%s", utils.TruncateConditionMessage(err.Error()))
}

// clearCSIVolumeRemountRequested removes the remount marker once Initialize has
// re-initialized the runtime and re-mounted the CSI volumes.
func clearCSIVolumeRemountRequested(ctx context.Context, cli client.Client, box *agentsv1alpha1.Sandbox) error {
	if box == nil || box.Annotations[agentsv1alpha1.AnnotationCSIVolumeRemountRequested] == "" {
		return nil
	}
	origin := box.DeepCopy()
	patch := client.MergeFrom(box)
	delete(origin.Annotations, agentsv1alpha1.AnnotationCSIVolumeRemountRequested)
	patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchSandbox)
	err := cli.Patch(patchCtx, origin, patch)
	tracing.EndSpan(patchCtx, span, err)
	if err != nil {
		return fmt.Errorf("failed to clear %s annotation: %w", agentsv1alpha1.AnnotationCSIVolumeRemountRequested, err)
	}
	delete(box.Annotations, agentsv1alpha1.AnnotationCSIVolumeRemountRequested)
	return nil
}

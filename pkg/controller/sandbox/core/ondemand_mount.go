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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/mountpath"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	"github.com/openkruise/agents/pkg/utils/pathutils"
)

const (
	// EventReasonOndemandVolumesMountRejected is emitted when an on-demand volume
	// mount request carried by spec.ondemandVolumesMount cannot be applied.
	EventReasonOndemandVolumesMountRejected = "OndemandVolumesMountRejected"
	legacyOndemandConditionHashPrefix       = "config="

	ondemandMountConditionPendingMessage   = "Waiting for on-demand volume mount initialization"
	ondemandMountConditionSucceededMessage = "On-demand volumes mounted successfully"
	ondemandMountConditionRejectedMessage  = "On-demand volume mount rejected"
	ondemandMountConditionFailedMessage    = "On-demand volume mount failed"

	ondemandMountValidationAttempts   = 3
	ondemandMountValidationRetryDelay = 100 * time.Millisecond

	// legacyOndemandRemountAnnotation is the retired metadata marker written by
	// earlier controller builds. It is only read for one-time state migration
	// and removed from existing objects; new writes never create it.
	legacyOndemandRemountAnnotation = "e2b." + agentsv1alpha1.InternalPrefix + "csi-volume-remount-requested"
	legacyRemountStatePending       = "pending"
	legacyRemountStateApplied       = "applied"
	legacyRemountStateRejected      = "rejected"
	legacyRemountPresenceValue      = "true"

	// Size bounds for externally supplied mount configuration that is forwarded
	// to CSI NodePublishVolume. Lacking a CRD maxLength schema, these are rejected
	// explicitly instead of relying on the overall Kubernetes object size limit.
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

// protectedOndemandMountPathsFn returns the protected roots used for preflight
// validation. Enterprise builds may replace it with the runtime's full union.
var protectedOndemandMountPathsFn = mountpath.ProtectedDirs

// ValidateOndemandVolumesMount validates the complete desired mount list carried
// by spec.ondemandVolumesMount. The list is authoritative when present; it is
// never merged with the legacy csi-volume-config annotation.
//
// Validation rejects bad input before it can reach the runtime: duplicate or
// ancestor/descendant overlapping mountPaths, non-normalized/relative/protected
// paths, pvName or mountID outside bounds, and oversized attributes.
func ValidateOndemandVolumesMount(mounts []agentsv1alpha1.CSIMountConfig) error {
	if len(mounts) == 0 {
		return nil
	}
	protectedPaths := protectedOndemandMountPathsFn()
	seen := make(map[string]struct{}, len(mounts))
	for i := range mounts {
		m := &mounts[i]
		if m.MountPath == "" {
			return fmt.Errorf("ondemand volume mount has an empty mountPath")
		}
		if len(m.MountPath) > maxOndemandMountPathLen {
			return fmt.Errorf("mountPath is too long: %d bytes exceeds the limit of %d", len(m.MountPath), maxOndemandMountPathLen)
		}
		if len(m.SubPath) > maxOndemandMountSubPathLen {
			return fmt.Errorf("subPath for mountPath %q is too long: %d bytes exceeds the limit of %d", m.MountPath, len(m.SubPath), maxOndemandMountSubPathLen)
		}
		if len(m.MountID) > maxOndemandMountIDLen {
			return fmt.Errorf("mountID for mountPath %q is too long: %d bytes exceeds the limit of %d", m.MountPath, len(m.MountID), maxOndemandMountIDLen)
		}
		if _, dup := seen[m.MountPath]; dup {
			return fmt.Errorf("ondemand volume mount declares mountPath %q more than once", m.MountPath)
		}
		seen[m.MountPath] = struct{}{}
		cleanPath, pathErr := pathutils.NormalizeAbsoluteNonRootPath(m.MountPath)
		if pathErr != nil {
			return fmt.Errorf("invalid mountPath %q: %w", m.MountPath, pathErr)
		}
		if cleanPath != m.MountPath {
			return fmt.Errorf("mountPath %q is not normalized; use %q", m.MountPath, cleanPath)
		}
		for _, component := range strings.Split(strings.TrimPrefix(cleanPath, "/"), "/") {
			if len(component) > maxOndemandMountPathComponentLen {
				return fmt.Errorf("mountPath %q has a path component too long: %d bytes exceeds the limit of %d", m.MountPath, len(component), maxOndemandMountPathComponentLen)
			}
		}
		if protected := mountpath.ProtectedPathConflict(cleanPath, protectedPaths); protected != "" {
			return fmt.Errorf("mountPath %q conflicts with protected path %q", m.MountPath, protected)
		}
		if m.PvName == "" {
			return fmt.Errorf("ondemand volume mount for mountPath %q has an empty pvName", m.MountPath)
		}
		if len(m.PvName) > maxOndemandMountPvNameLen {
			return fmt.Errorf("pvName for mountPath %q is too long: %d bytes exceeds the limit of %d", m.MountPath, len(m.PvName), maxOndemandMountPvNameLen)
		}
		if len(m.Attributes) > maxOndemandMountAttributes {
			return fmt.Errorf("mountPath %q declares %d attributes; the limit is %d", m.MountPath, len(m.Attributes), maxOndemandMountAttributes)
		}
		for key, value := range m.Attributes {
			if key == "" || len(key) > maxOndemandMountAttributeKeyLen {
				return fmt.Errorf("mountPath %q has an attribute key of invalid length: key must be 1..%d bytes", m.MountPath, maxOndemandMountAttributeKeyLen)
			}
			if len(value) > maxOndemandMountAttributeValueLen {
				return fmt.Errorf("mountPath %q has an attribute value too long: %d bytes exceeds the limit of %d", m.MountPath, len(value), maxOndemandMountAttributeValueLen)
			}
		}
	}
	for i := 0; i < len(mounts); i++ {
		for j := i + 1; j < len(mounts); j++ {
			if ondemandMountPathsOverlap(mounts[i].MountPath, mounts[j].MountPath) {
				return fmt.Errorf("mountPath %q overlaps with mountPath %q; ancestor/descendant mount paths cannot both be mounted", mounts[i].MountPath, mounts[j].MountPath)
			}
		}
	}
	return nil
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

// OndemandMountConfigHash returns a stable fingerprint of the desired mount
// list, independent of entry order.
func OndemandMountConfigHash(mounts []agentsv1alpha1.CSIMountConfig) (string, error) {
	normalized := make([]agentsv1alpha1.CSIMountConfig, len(mounts))
	for i := range mounts {
		mounts[i].DeepCopyInto(&normalized[i])
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].MountPath < normalized[j].MountPath })
	raw, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("failed to encode ondemand volume mount config: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), nil
}

func ondemandMountRejectedMessage(detail string) string {
	if detail == "" {
		return ondemandMountConditionRejectedMessage
	}
	return utils.TruncateConditionMessage(ondemandMountConditionRejectedMessage + ": " + detail)
}

func ondemandMountFailedMessage(detail string) string {
	if detail == "" {
		return ondemandMountConditionFailedMessage
	}
	return utils.TruncateConditionMessage(ondemandMountConditionFailedMessage + ": " + detail)
}

func ondemandInitialMountSucceeded(status *agentsv1alpha1.SandboxStatus) bool {
	cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	return cond != nil && cond.Status == metav1.ConditionTrue &&
		cond.Reason == agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded
}

func ondemandMountConditionType(status *agentsv1alpha1.SandboxStatus) string {
	if ondemandInitialMountSucceeded(status) {
		return string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend)
	}
	return string(agentsv1alpha1.SandboxConditionOndemandVolumesMount)
}

func ondemandMountResultConditionType(status *agentsv1alpha1.SandboxStatus, liveRemount bool) string {
	if liveRemount && ondemandInitialMountSucceeded(status) {
		return string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend)
	}
	return string(agentsv1alpha1.SandboxConditionOndemandVolumesMount)
}

func setOndemandMountCondition(status *agentsv1alpha1.SandboxStatus, condType string, condStatus metav1.ConditionStatus, reason, message string) bool {
	if status == nil {
		return false
	}
	truncated := utils.TruncateConditionMessage(message)
	current := sandboxobservation.Condition(status, condType)
	changed := current == nil || current.Status != condStatus || current.Reason != reason || current.Message != truncated
	utils.SetSandboxCondition(status, metav1.Condition{
		Type:               condType,
		Status:             condStatus,
		Reason:             reason,
		Message:            truncated,
		LastTransitionTime: metav1.Now(),
	})
	return changed
}

// markOndemandMountResult records the outcome of Initialize for the desired
// spec.ondemandVolumesMount config on the selected status condition. The first
// mount uses OndemandVolumesMount; later append mounts use
// OndemandVolumesMountAppend.
func markOndemandMountResult(status *agentsv1alpha1.SandboxStatus, mounts []agentsv1alpha1.CSIMountConfig, condType string, err error) {
	if status == nil || len(mounts) == 0 {
		return
	}
	if err == nil {
		setOndemandMountCondition(status, condType, metav1.ConditionTrue,
			agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded, ondemandMountConditionSucceededMessage)
		return
	}
	setOndemandMountCondition(status, condType, metav1.ConditionFalse,
		agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed, ondemandMountFailedMessage(err.Error()))
}

// ResetOndemandMountForRemount opens the RuntimeInitialized gate when the desired
// spec.ondemandVolumesMount config has not yet settled. The settled state is
// carried on the OndemandVolumesMount/OndemandVolumesMountAppend status
// conditions, while the config hash lives on the
// AnnotationCSIMountConfigHash metadata annotation.
func ResetOndemandMountForRemount(box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) bool {
	if box == nil || newStatus == nil || len(box.Spec.OndemandVolumesMount) == 0 {
		return false
	}
	desiredHash, err := OndemandMountConfigHash(box.Spec.OndemandVolumesMount)
	if err != nil {
		return false
	}
	if box.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash] == desiredHash &&
		isOndemandDesiredHashSettled(newStatus) {
		return false
	}
	condType := ondemandMountConditionType(newStatus)
	setOndemandMountCondition(newStatus, condType, metav1.ConditionFalse,
		agentsv1alpha1.SandboxOndemandVolumesMountReasonPending, ondemandMountConditionPendingMessage)
	initCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
	serving := initCond == nil || initCond.Status == metav1.ConditionTrue
	if serving || (initCond.Status == metav1.ConditionFalse && initCond.Reason == agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected) {
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type:               string(agentsv1alpha1.RuntimeInitialized),
			Status:             metav1.ConditionFalse,
			Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
			Message:            ondemandMountConditionPendingMessage,
			LastTransitionTime: metav1.Now(),
		})
		return serving
	}
	return false
}

func isOndemandMountConditionSettled(cond *metav1.Condition) bool {
	return cond != nil &&
		(cond.Reason == agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded ||
			cond.Reason == agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected ||
			cond.Reason == agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed)
}

func isOndemandDesiredHashSettled(status *agentsv1alpha1.SandboxStatus) bool {
	initial := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	if !isOndemandMountConditionSettled(initial) {
		return false
	}
	if initial.Reason != agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded {
		return true
	}
	appendCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend))
	return appendCond == nil || isOndemandMountConditionSettled(appendCond)
}

func resetOndemandMountRejectedInit(status *agentsv1alpha1.SandboxStatus) {
	if status == nil {
		return
	}
	cond := sandboxobservation.Condition(status, string(agentsv1alpha1.RuntimeInitialized))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected {
		return
	}
	utils.SetSandboxCondition(status, metav1.Condition{
		Type:               string(agentsv1alpha1.RuntimeInitialized),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
		Message:            "Waiting for initialization after on-demand mount configuration changed",
		LastTransitionTime: metav1.Now(),
	})
}

// parseLegacyOndemandConditionHash reads the retired "config=<hash>[: detail]"
// condition message format so existing objects can migrate the hash into the
// AnnotationCSIMountConfigHash annotation and switch to human-readable messages.
func parseLegacyOndemandConditionHash(cond *metav1.Condition) (hash, detail string, ok bool) {
	if cond == nil {
		return "", "", false
	}
	raw, found := strings.CutPrefix(cond.Message, legacyOndemandConditionHashPrefix)
	if !found {
		return "", "", false
	}
	hash, detail, _ = strings.Cut(raw, ":")
	detail = strings.TrimSpace(detail)
	return hash, detail, hash != ""
}

func normalizeLegacyOndemandCondition(status *agentsv1alpha1.SandboxStatus, cond *metav1.Condition, detail string) {
	if status == nil || cond == nil {
		return
	}
	condType := string(agentsv1alpha1.SandboxConditionOndemandVolumesMount)
	switch cond.Reason {
	case agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded:
		setOndemandMountCondition(status, condType, metav1.ConditionTrue,
			agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded, ondemandMountConditionSucceededMessage)
	case agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected:
		setOndemandMountCondition(status, condType, metav1.ConditionFalse,
			agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, ondemandMountRejectedMessage(detail))
	default:
		setOndemandMountCondition(status, condType, metav1.ConditionFalse,
			agentsv1alpha1.SandboxOndemandVolumesMountReasonPending, ondemandMountConditionPendingMessage)
	}
}

func parseLegacyOndemandRemountAnnotation(annotations map[string]string) (state, hash string) {
	raw := annotations[legacyOndemandRemountAnnotation]
	if raw == "" {
		return "", ""
	}
	if raw == legacyRemountPresenceValue {
		return legacyRemountStatePending, ""
	}
	parsedState, parsedHash, ok := strings.Cut(raw, ":")
	if !ok || parsedHash == "" {
		return legacyRemountStatePending, ""
	}
	switch parsedState {
	case legacyRemountStatePending, legacyRemountStateApplied, legacyRemountStateRejected:
		return parsedState, parsedHash
	default:
		return legacyRemountStatePending, ""
	}
}

func deleteLegacyOndemandRemountAnnotation(annotations map[string]string) bool {
	if _, exists := annotations[legacyOndemandRemountAnnotation]; !exists {
		return false
	}
	delete(annotations, legacyOndemandRemountAnnotation)
	return true
}

// patchSandboxMeta centralizes the controller's metadata patch boilerplate
// (DeepCopy, change detection, tracing span, optimistic merge patch).
func patchSandboxMeta(ctx context.Context, cli client.Client, box *agentsv1alpha1.Sandbox, mutate func(*agentsv1alpha1.Sandbox) bool) (*agentsv1alpha1.Sandbox, error) {
	if cli == nil || box == nil || mutate == nil {
		return box, nil
	}
	origin := box.DeepCopy()
	if !mutate(origin) {
		return box, nil
	}
	patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchSandbox)
	err := cli.Patch(patchCtx, origin, client.MergeFrom(box))
	tracing.EndSpan(patchCtx, span, err)
	if err != nil {
		return nil, fmt.Errorf("failed to patch sandbox %s: %w", klog.KObj(box), err)
	}
	return origin, nil
}

func setOndemandVolumeHashAnnotation(box *agentsv1alpha1.Sandbox, hash string) bool {
	if box == nil || hash == "" {
		return false
	}
	if box.Annotations == nil {
		box.Annotations = make(map[string]string)
	}
	if box.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash] == hash {
		return false
	}
	box.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash] = hash
	return true
}

// patchOndemandAnnotationState persists the settled/armed hash and removes the
// retired remount marker. An empty hash only removes the retired marker: the
// last csi-mount-config-hash annotation is kept after spec is cleared because the
// runtime mounts are not unmounted, and recycle uses it to decide that the CSI
// reset signal must still be written.
func patchOndemandAnnotationState(ctx context.Context, cli client.Client, box *agentsv1alpha1.Sandbox, hash string) (*agentsv1alpha1.Sandbox, error) {
	return patchSandboxMeta(ctx, cli, box, func(origin *agentsv1alpha1.Sandbox) bool {
		changed := deleteLegacyOndemandRemountAnnotation(origin.Annotations)
		if hash != "" && setOndemandVolumeHashAnnotation(origin, hash) {
			changed = true
		}
		return changed
	})
}

// effectiveOndemandMountCount bounds the mounts that can coexist inside the
// runtime: the spec mounts plus any still-mounted legacy csi-volume-config
// entries, de-duplicated by mountPath because spec entries supersede legacy
// entries on the same target.
func legacyOndemandMountConfigs(box *agentsv1alpha1.Sandbox) []agentsv1alpha1.CSIMountConfig {
	rawLegacy := box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig]
	if rawLegacy == "" {
		return nil
	}
	var legacy []agentsv1alpha1.CSIMountConfig
	if err := json.Unmarshal([]byte(rawLegacy), &legacy); err != nil || len(legacy) == 0 {
		return nil
	}
	return legacy
}

func effectiveOndemandMountCount(box *agentsv1alpha1.Sandbox) int {
	legacy := legacyOndemandMountConfigs(box)
	seen := make(map[string]struct{}, len(box.Spec.OndemandVolumesMount)+len(legacy))
	for i := range box.Spec.OndemandVolumesMount {
		seen[box.Spec.OndemandVolumesMount[i].MountPath] = struct{}{}
	}
	for i := range legacy {
		seen[legacy[i].MountPath] = struct{}{}
	}
	return len(seen)
}

func reconcileLegacyOndemandState(
	ctx context.Context,
	cli client.Client,
	box *agentsv1alpha1.Sandbox,
	statusRef *agentsv1alpha1.SandboxStatus,
	desiredHash string,
) (bool, *agentsv1alpha1.Sandbox, error) {
	cond := sandboxobservation.Condition(statusRef, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	legacyCondHash, legacyCondDetail, hasLegacyCond := parseLegacyOndemandConditionHash(cond)
	currentHash := box.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash]
	if currentHash == "" && hasLegacyCond && legacyCondHash == desiredHash {
		normalizeLegacyOndemandCondition(statusRef, cond, legacyCondDetail)
		origin, err := patchOndemandAnnotationState(ctx, cli, box, desiredHash)
		return true, origin, err
	}
	if currentHash == desiredHash && isOndemandDesiredHashSettled(statusRef) {
		if hasLegacyCond && legacyCondHash == desiredHash {
			normalizeLegacyOndemandCondition(statusRef, cond, legacyCondDetail)
		}
		origin, err := patchOndemandAnnotationState(ctx, cli, box, desiredHash)
		return true, origin, err
	}

	legacyState, legacyHash := parseLegacyOndemandRemountAnnotation(box.Annotations)
	_, hasLegacy := box.Annotations[legacyOndemandRemountAnnotation]
	if (cond != nil && !hasLegacyCond) || !hasLegacy || legacyHash != desiredHash {
		return false, box, nil
	}
	condType := string(agentsv1alpha1.SandboxConditionOndemandVolumesMount)
	switch legacyState {
	case legacyRemountStateApplied:
		setOndemandMountCondition(statusRef, condType, metav1.ConditionTrue,
			agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded, ondemandMountConditionSucceededMessage)
	case legacyRemountStateRejected:
		setOndemandMountCondition(statusRef, condType, metav1.ConditionFalse,
			agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, ondemandMountRejectedMessage(""))
	default:
		return false, box, nil
	}
	origin, err := patchOndemandAnnotationState(ctx, cli, box, desiredHash)
	return true, origin, err
}

func podExistingMountPaths(box *agentsv1alpha1.Sandbox) []string {
	if box == nil || box.Spec.Template == nil {
		return nil
	}
	var paths []string
	appendMounts := func(containers []corev1.Container) {
		for i := range containers {
			for j := range containers[i].VolumeMounts {
				if containers[i].VolumeMounts[j].MountPath != "" {
					paths = append(paths, containers[i].VolumeMounts[j].MountPath)
				}
			}
		}
	}
	appendMounts(box.Spec.Template.Spec.Containers)
	appendMounts(box.Spec.Template.Spec.InitContainers)
	return paths
}

func validateOndemandAgainstExistingPaths(box *agentsv1alpha1.Sandbox) error {
	specPaths := make(map[string]struct{}, len(box.Spec.OndemandVolumesMount))
	for i := range box.Spec.OndemandVolumesMount {
		specPaths[box.Spec.OndemandVolumesMount[i].MountPath] = struct{}{}
	}
	legacy := legacyOndemandMountConfigs(box)
	missing := make([]string, 0)
	for i := range legacy {
		legacyPath := legacy[i].MountPath
		if legacyPath == "" {
			continue
		}
		if _, covered := specPaths[legacyPath]; !covered {
			missing = append(missing, legacyPath)
			continue
		}
		for j := range box.Spec.OndemandVolumesMount {
			if box.Spec.OndemandVolumesMount[j].MountPath != legacyPath &&
				ondemandMountPathsOverlap(box.Spec.OndemandVolumesMount[j].MountPath, legacyPath) {
				return fmt.Errorf("mountPath %q overlaps with still-mounted legacy mountPath %q", box.Spec.OndemandVolumesMount[j].MountPath, legacyPath)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("spec.ondemandVolumesMount must include still-mounted legacy paths: %s", strings.Join(missing, ", "))
	}
	for _, existing := range podExistingMountPaths(box) {
		for i := range box.Spec.OndemandVolumesMount {
			desired := box.Spec.OndemandVolumesMount[i].MountPath
			if desired == existing || ondemandMountPathsOverlap(desired, existing) {
				return fmt.Errorf("mountPath %q conflicts with existing pod volumeMount %q", desired, existing)
			}
		}
	}
	return nil
}

func validateOndemandSpec(
	ctx context.Context,
	cli client.Client,
	registry storages.VolumeMountProviderRegistry,
	box *agentsv1alpha1.Sandbox,
) error {
	if err := ValidateOndemandVolumesMount(box.Spec.OndemandVolumesMount); err != nil {
		return err
	}
	if err := validateOndemandAgainstExistingPaths(box); err != nil {
		return err
	}
	if mountCount := effectiveOndemandMountCount(box); mountCount > claim.CSIMountCountLimit {
		return fmt.Errorf("at most %d CSI mounts are allowed, got %d", claim.CSIMountCountLimit, mountCount)
	}
	return retryOndemandValidation(ctx, func() error {
		return validateOndemandMounts(ctx, cli, registry, box.Spec.OndemandVolumesMount)
	})
}

func prepareOndemandMetadata(
	ctx context.Context,
	cli client.Client,
	box *agentsv1alpha1.Sandbox,
) (*agentsv1alpha1.Sandbox, bool, error) {
	origin := box.DeepCopy()
	changed := deleteLegacyOndemandRemountAnnotation(origin.Annotations)
	if csiutils.BuildStorageAuthAnnotation != nil {
		storageAuthKey, storageAuthValue, buildErr := csiutils.BuildStorageAuthAnnotation(ctx, cli, box.Spec.OndemandVolumesMount)
		if buildErr != nil {
			return nil, false, fmt.Errorf("failed to build storage auth annotation: %w", buildErr)
		}
		if origin.Annotations == nil {
			origin.Annotations = make(map[string]string)
		}
		if storageAuthKey != "" && storageAuthValue != "" {
			if origin.Annotations[storageAuthKey] != storageAuthValue {
				origin.Annotations[storageAuthKey] = storageAuthValue
				changed = true
			}
		} else if _, exists := origin.Annotations[agentsv1alpha1.AnnotationStorageAuth]; exists {
			delete(origin.Annotations, agentsv1alpha1.AnnotationStorageAuth)
			changed = true
		}
	}
	if changed {
		if size := annotationsByteSize(origin.Annotations); size > maxSandboxAnnotationsBytes {
			return nil, true, fmt.Errorf(
				"sandbox annotations would grow to %d bytes, exceeding the limit of %d", size, maxSandboxAnnotationsBytes)
		}
	}
	return origin, changed, nil
}

func rejectOndemandVolumesMount(
	ctx context.Context,
	cli client.Client,
	recorder record.EventRecorder,
	box *agentsv1alpha1.Sandbox,
	statusRef *agentsv1alpha1.SandboxStatus,
	desiredHash string,
	reason error,
) (*agentsv1alpha1.Sandbox, error) {
	changed := setOndemandMountCondition(statusRef, ondemandMountConditionType(statusRef), metav1.ConditionFalse,
		agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, ondemandMountRejectedMessage(reason.Error()))
	if changed {
		recordOndemandMountRejected(ctx, recorder, box, reason)
	}
	return patchOndemandAnnotationState(ctx, cli, box, desiredHash)
}

func webhookTerminalInitReason(status *agentsv1alpha1.SandboxStatus) (string, bool) {
	if status == nil {
		return "", false
	}
	cond := sandboxobservation.Condition(status, string(agentsv1alpha1.RuntimeInitialized))
	if cond == nil || cond.Status != metav1.ConditionFalse {
		return "", false
	}
	switch cond.Reason {
	case agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
		agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata:
		return cond.Reason, true
	default:
		return "", false
	}
}

// ReconcileOndemandVolumesMount validates spec.ondemandVolumesMount, refreshes
// the derived annotations, and clears stale on-demand state when the spec is
// empty. It never writes the legacy csi-volume-config annotation: when
// spec.ondemandVolumesMount is set it is the authoritative source for the
// effective mount configuration.
//
// AnnotationCSIMountConfigHash records the settled config hash; the
// OndemandVolumesMount (first mount) and OndemandVolumesMountAppend (append
// mounts) status conditions carry only human-readable states.
// Legacy remount markers and legacy "config=<hash>" condition messages are
// migrated once and cleaned up. Rejections (invalid mount config, invalid
// PV/attributes, invalid storage auth) are surfaced as an error log, a Warning
// event, and a Rejected status condition without mutating the Sandbox spec.
// Dependency reads only use the informer cache and are retried a bounded number
// of times within one reconcile before settling as Rejected.
func ReconcileOndemandVolumesMount(
	ctx context.Context,
	cli client.Client,
	recorder record.EventRecorder,
	box *agentsv1alpha1.Sandbox,
	status *agentsv1alpha1.SandboxStatus,
	registry storages.VolumeMountProviderRegistry,
) (*agentsv1alpha1.Sandbox, error) {
	if box == nil {
		return box, nil
	}
	logger := logf.FromContext(ctx)
	statusRef := status
	if statusRef == nil {
		statusRef = &box.Status
	}
	if len(box.Spec.OndemandVolumesMount) == 0 {
		// Clearing the spec is state-only: existing runtime mounts are kept, and
		// storage-auth plus csi-mount-config-hash stay until recycle so the reset
		// signal still covers those mounts.
		utils.RemoveSandboxCondition(statusRef, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
		utils.RemoveSandboxCondition(statusRef, string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend))
		resetOndemandMountRejectedInit(statusRef)
		return patchOndemandAnnotationState(ctx, cli, box, "")
	}

	desiredHash, err := OndemandMountConfigHash(box.Spec.OndemandVolumesMount)
	if err != nil {
		recordOndemandMountRejected(ctx, recorder, box, err)
		return box, nil
	}
	if handled, updated, migrateErr := reconcileLegacyOndemandState(ctx, cli, box, statusRef, desiredHash); handled || migrateErr != nil {
		return updated, migrateErr
	}
	if initReason, terminal := webhookTerminalInitReason(statusRef); terminal {
		reason := fmt.Errorf(
			"runtime initialization was terminally rejected by the external webhook (%s); clear the RuntimeInitialized outcome before adding on-demand mounts",
			initReason)
		if setOndemandMountCondition(statusRef, ondemandMountConditionType(statusRef), metav1.ConditionFalse,
			agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, ondemandMountRejectedMessage(reason.Error())) {
			recordOndemandMountRejected(ctx, recorder, box, reason)
		}
		return box, nil
	}
	if err := validateOndemandSpec(ctx, cli, registry, box); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return rejectOndemandVolumesMount(ctx, cli, recorder, box, statusRef, desiredHash, err)
	}

	var origin *agentsv1alpha1.Sandbox
	var changed bool
	prepareErr := retryOndemandValidation(ctx, func() error {
		var err error
		origin, changed, err = prepareOndemandMetadata(ctx, cli, box)
		return err
	})
	if prepareErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return rejectOndemandVolumesMount(ctx, cli, recorder, box, statusRef, desiredHash, prepareErr)
	}
	if changed {
		patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchSandbox)
		err = cli.Patch(patchCtx, origin, client.MergeFrom(box))
		tracing.EndSpan(patchCtx, span, err)
		if err != nil {
			return nil, fmt.Errorf("failed to patch sandbox %s for ondemand volume mount: %w", klog.KObj(box), err)
		}
	}
	setOndemandMountCondition(statusRef, ondemandMountConditionType(statusRef), metav1.ConditionFalse,
		agentsv1alpha1.SandboxOndemandVolumesMountReasonPending, ondemandMountConditionPendingMessage)
	if box.Status.Phase != agentsv1alpha1.SandboxRunning {
		resetOndemandMountRejectedInit(statusRef)
	}
	if changed {
		logger.Info("refreshed ondemand volume mount annotations", "sandbox", klog.KObj(box), "mountCount", len(box.Spec.OndemandVolumesMount))
		return origin, nil
	}
	return box, nil
}

// isRetryableOndemandValidationError reports whether a validation failure came
// from a transient informer-cache read error (e.g. a just-created PV or secret
// is not visible yet) that can recover within the same reconcile.
func isRetryableOndemandValidationError(err error) bool {
	return apierrors.IsNotFound(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsInternalError(err) ||
		apierrors.IsServiceUnavailable(err)
}

// retryOndemandValidation retries transient dependency read failures a bounded
// number of times within one reconcile. Non-retryable and final failures are
// returned to the caller and settled as terminal rejections.
func retryOndemandValidation(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 1; attempt <= ondemandMountValidationAttempts; attempt++ {
		if err = fn(); err == nil || !isRetryableOndemandValidationError(err) {
			return err
		}
		if attempt == ondemandMountValidationAttempts {
			break
		}
		timer := time.NewTimer(ondemandMountValidationRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
	return err
}

// validateOndemandMounts validates the effective mount list through the same
// CSIMountHandler the runtime mount path uses.
func validateOndemandMounts(
	ctx context.Context,
	cli client.Client,
	registry storages.VolumeMountProviderRegistry,
	mounts []agentsv1alpha1.CSIMountConfig,
) error {
	if registry == nil {
		registry = storages.NewStorageProvider()
	}
	handler := csiutils.NewCSIMountHandler(cli, cli, registry, utils.DefaultSandboxDeployNamespace)
	for _, m := range mounts {
		if err := validateOndemandMountDependencies(ctx, cli, m); err != nil {
			return fmt.Errorf("invalid ondemand volume mount for mountPath %q (pvName=%q): %w", m.MountPath, m.PvName, err)
		}
		if _, _, err := handler.GenerateNodePublishVolumeRequest(ctx, m); err != nil {
			return fmt.Errorf("invalid ondemand volume mount for mountPath %q (pvName=%q): %w", m.MountPath, m.PvName, err)
		}
	}
	return nil
}

// validateOndemandMountDependencies pre-reads the PV and its publish secret from
// the informer cache so transient cache misses surface as retryable errors
// instead of being wrapped into an opaque generator error.
func validateOndemandMountDependencies(
	ctx context.Context,
	cli client.Client,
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
	if err := cli.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, secret); err != nil {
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
	recorder.Eventf(box, corev1.EventTypeWarning, EventReasonOndemandVolumesMountRejected, "%s", utils.TruncateConditionMessage(err.Error()))
}

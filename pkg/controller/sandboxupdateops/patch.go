/*
Copyright 2025.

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

package sandboxupdateops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	v1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	sandboxcore "github.com/openkruise/agents/pkg/controller/sandbox/core"
)

// sanitizeTemplatePatch strips explicit nulls for fields a pod template can
// never drop, so they cannot act as strategic-merge-patch delete directives.
// Marshaling a PodTemplateSpec whose PodSpec is empty emits
// "spec":{"containers":null} because PodSpec.Containers has no omitempty tag;
// without this cleanup an annotation-only patch would delete the required
// containers of the sandbox template. The raw bytes are returned unchanged
// when the patch does not carry such nulls or cannot be parsed (parse errors
// are left to the strategic merge patch call, which reports them).
// Numbers are decoded with UseNumber so the round trip keeps int64 values
// (e.g. activeDeadlineSeconds, runAsUser) beyond float64 precision intact.
func sanitizeTemplatePatch(raw []byte) []byte {
	var obj map[string]interface{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return raw
	}
	spec, ok := obj["spec"].(map[string]interface{})
	if !ok {
		return raw
	}
	// containers is required in a pod spec, so a null value can never be a
	// legitimate delete request; it only appears when an empty PodSpec is
	// marshaled into the patch.
	containers, exists := spec["containers"]
	if !exists || containers != nil {
		return raw
	}
	delete(spec, "containers")
	if len(spec) == 0 {
		delete(obj, "spec")
	}
	sanitized, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return sanitized
}

// isPauseResumeOnly reports whether the ops configures only pause/resume
// hooks: no template patch, no upgrade hooks, and no installer. Such an ops
// never enters the upgrade flow — its hooks merge into the sandbox spec directly.
func isPauseResumeOnly(ops *agentsv1alpha1.SandboxUpdateOps) bool {
	return !isInstallerUpdateOps(ops) && len(ops.Spec.Patch.Raw) == 0 && ops.Spec.Lifecycle != nil &&
		(ops.Spec.Lifecycle.PrePause != nil || ops.Spec.Lifecycle.PostResume != nil) &&
		ops.Spec.Lifecycle.PreUpgrade == nil && ops.Spec.Lifecycle.PostUpgrade == nil
}

// mergeTemplateWithPatch applies the ops patch (Strategic Merge Patch) to the
// sandbox's current template and returns the merged result. Raw JSON bytes are
// used directly to preserve $patch directives (e.g. "$patch": "delete") that
// would be lost if unmarshalled into a typed Go struct first.
func mergeTemplateWithPatch(sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) (*v1.PodTemplateSpec, error) {
	originalBytes, err := json.Marshal(sbx.Spec.Template)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal original template: %w", err)
	}
	mergedBytes, err := strategicpatch.StrategicMergePatch(originalBytes, sanitizeTemplatePatch(ops.Spec.Patch.Raw), &v1.PodTemplateSpec{})
	if err != nil {
		return nil, fmt.Errorf("failed to apply strategic merge patch: %w", err)
	}
	merged := &v1.PodTemplateSpec{}
	if err := json.Unmarshal(mergedBytes, merged); err != nil {
		return nil, fmt.Errorf("failed to unmarshal merged template: %w", err)
	}
	return merged, nil
}

// isSandboxTemplateMatchPatch checks whether the sandbox template already matches
// the patch target. If applying the SMP produces no change, the sandbox is already
// up-to-date and should be skipped entirely (no patch, no counting).
func isSandboxTemplateMatchPatch(sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) bool {
	if len(ops.Spec.Patch.Raw) == 0 {
		return true
	}
	if sbx.Spec.Template == nil {
		return false
	}
	merged, err := mergePodTemplate(sbx.Spec.Template, ops.Spec.Patch.Raw)
	if err != nil {
		klog.ErrorS(err, "Failed to merge template for match check", "sandbox", klog.KObj(sbx))
		return false
	}
	return reflect.DeepEqual(sbx.Spec.Template, merged)
}

// isInstallerUpdateOps reports whether the ops uses the InstallerUpdate strategy.
func isInstallerUpdateOps(ops *agentsv1alpha1.SandboxUpdateOps) bool {
	return ops.Spec.UpdateStrategy.Type == agentsv1alpha1.SandboxUpdateOpsStrategyInstallerUpdate
}

// isSandboxOpsApplied reports whether the ops target and all declared hooks match the sandbox.
// InstallerUpdate also requires this ops's patch version to be installed.
func isSandboxOpsApplied(sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) bool {
	if isInstallerUpdateOps(ops) {
		if sbx.Status.InstalledPatchVersion != ops.Spec.UpdateStrategy.PatchVersion {
			return false
		}
	}
	if len(ops.Spec.Patch.Raw) == 0 {
		// Legacy empty-patch ops require upgrade-state tracking rather than spec equality.
		if !isInstallerUpdateOps(ops) && !isPauseResumeOnly(ops) {
			return false
		}
	} else if !isSandboxTemplateMatchPatch(sbx, ops) {
		return false
	}
	if ops.Spec.Lifecycle == nil {
		return true
	}
	lifecycle := sbx.Spec.Lifecycle
	declared := ops.Spec.Lifecycle
	if declared.PrePause != nil &&
		(lifecycle == nil || !reflect.DeepEqual(lifecycle.PrePause, declared.PrePause)) {
		return false
	}
	if declared.PostResume != nil &&
		(lifecycle == nil || !reflect.DeepEqual(lifecycle.PostResume, declared.PostResume)) {
		return false
	}
	if declared.PreUpgrade != nil &&
		(lifecycle == nil || !reflect.DeepEqual(lifecycle.PreUpgrade, declared.PreUpgrade)) {
		return false
	}
	if declared.PostUpgrade != nil &&
		(lifecycle == nil || !reflect.DeepEqual(lifecycle.PostUpgrade, declared.PostUpgrade)) {
		return false
	}
	return true
}

// mergeTemplate applies the ops strategic merge patch onto the sandbox template
// in-place. It uses raw JSON bytes directly to preserve $patch directives
// (e.g. "$patch": "delete") that would be lost if unmarshalled into a typed
// Go struct first.
func mergeTemplate(modified *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) error {
	if isInstallerUpdateOps(ops) && len(ops.Spec.Patch.Raw) > 0 && modified.Spec.Template == nil {
		return fmt.Errorf("InstallerUpdate template patch requires an inline template")
	}
	merged, err := mergePodTemplate(modified.Spec.Template, ops.Spec.Patch.Raw)
	if err != nil {
		return err
	}
	modified.Spec.Template = merged
	return nil
}

func mergePodTemplate(template *v1.PodTemplateSpec, raw []byte) (*v1.PodTemplateSpec, error) {
	if template == nil || len(raw) == 0 {
		return template, nil
	}
	original, err := json.Marshal(template)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal original template: %w", err)
	}
	data, err := strategicpatch.StrategicMergePatch(original, sanitizeTemplatePatch(raw), &v1.PodTemplateSpec{})
	if err != nil {
		return nil, fmt.Errorf("failed to apply strategic merge patch: %w", err)
	}
	merged := new(v1.PodTemplateSpec)
	if err := json.Unmarshal(data, merged); err != nil {
		return nil, fmt.Errorf("failed to unmarshal merged template: %w", err)
	}
	return merged, nil
}

// patchAndExpect computes a merge patch from sbx to modified, applies it,
// logs the operation, and records a resource-version expectation.
func (r *Reconciler) patchAndExpect(ctx context.Context, sbx, modified *agentsv1alpha1.Sandbox, phase string) error {
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbx), "phase", phase)
	patch := client.MergeFrom(sbx)
	data, err := patch.Data(modified)
	if err != nil {
		return fmt.Errorf("failed to compute sandbox patch: %w", err)
	}
	logger.Info("Applying sandbox patch", "patch", string(data))
	if err := r.Patch(ctx, modified, client.RawPatch(patch.Type(), data)); err != nil {
		logger.Error(err, "Failed to patch sandbox")
		return err
	}
	ResourceVersionExpectations.Expect(modified)
	logger.Info("Successfully patched sandbox")
	return nil
}

// validateInplaceUpdateFeasible checks, before patching, whether applying the ops
// patch to the sandbox template keeps the hash-immutable-part unchanged, i.e. the
// patch only modifies container images, resources, and template metadata. It
// mirrors the sandbox controller's own check (annotation vs. new template hash) so
// an infeasible patch is caught before the sandbox is ever patched. Returns a
// non-empty message describing the violation.
func validateInplaceUpdateFeasible(sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) string {
	// Without an inline template or a patch, nothing can change the immutable part.
	if sbx.Spec.Template == nil || len(ops.Spec.Patch.Raw) == 0 {
		return ""
	}
	merged, err := mergePodTemplate(sbx.Spec.Template, ops.Spec.Patch.Raw)
	if err != nil {
		return err.Error()
	}
	// SUO 执行器只更新普通容器；不改变公共 hash 与 Claim 的兼容合同。
	if !apiequality.Semantic.DeepEqual(sbx.Spec.Template.Spec.InitContainers, merged.Spec.InitContainers) {
		return "InplaceUpdate does not support init container changes"
	}
	// No hash annotation means the sandbox controller has not recorded a baseline
	// yet; skip the check, consistent with the controller's own short-circuit.
	annotationHash := sbx.Annotations[agentsv1alpha1.SandboxHashImmutablePart]
	if annotationHash == "" {
		return ""
	}
	mergedBox := sbx.DeepCopy()
	mergedBox.Spec.Template = merged
	if _, immutableHash := sandboxcore.HashSandbox(mergedBox); immutableHash != annotationHash {
		return "patch modifies fields other than container images, resources, and metadata, which the in-place update path does not support"
	}
	return ""
}

// applySandboxPatch applies the ops configuration to the sandbox. The returned
// unclaimedConfig reports a successful write that neither started an upgrade
// nor claimed the sandbox for pause/resume hooks; the caller must requeue to
// re-observe such a configuration, because no sandbox event will enqueue the
// ops for it.
func (r *Reconciler) applySandboxPatch(ctx context.Context, sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) (bool, error) {
	if isInstallerUpdateOps(ops) && len(ops.Spec.Patch.Raw) > 0 && sbx.Spec.Template == nil {
		return false, fmt.Errorf("InstallerUpdate template patch requires an inline template")
	}
	modified := sbx.DeepCopy()
	pauseResumeOnly := isPauseResumeOnly(ops)
	upgrade := !pauseResumeOnly && (isInstallerUpdateOps(ops) || len(ops.Spec.Patch.Raw) == 0 ||
		sbx.Status.Phase == agentsv1alpha1.SandboxUpgrading ||
		sbx.Labels[agentsv1alpha1.LabelSandboxUpdateOps] == ops.Name || !isSandboxTemplateMatchPatch(sbx, ops))

	if upgrade {
		modified.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{
			Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
		}
		switch ops.Spec.UpdateStrategy.Type {
		case agentsv1alpha1.SandboxUpdateOpsStrategyCheckpointRestore:
			modified.Spec.UpgradePolicy.Type = agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore
		case agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate:
			modified.Spec.UpgradePolicy.Type = agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate
		case agentsv1alpha1.SandboxUpdateOpsStrategyInstallerUpdate:
			modified.Spec.UpgradePolicy.Type = agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate
			modified.Spec.UpgradePolicy.PatchVersion = ops.Spec.UpdateStrategy.PatchVersion
			modified.Spec.UpgradePolicy.Installer = ops.Spec.UpdateStrategy.Installer.DeepCopy()
		}
	}

	// Only upgrade operations may replace hooks that an unfinished upgrade still needs.
	lifecycle := modified.Spec.Lifecycle
	if lifecycle == nil {
		lifecycle = &agentsv1alpha1.SandboxLifecycle{}
	}
	if ops.Spec.Lifecycle != nil {
		if ops.Spec.Lifecycle.PrePause != nil {
			lifecycle.PrePause = ops.Spec.Lifecycle.PrePause.DeepCopy()
		}
		if ops.Spec.Lifecycle.PostResume != nil {
			lifecycle.PostResume = ops.Spec.Lifecycle.PostResume.DeepCopy()
		}
	}
	if !pauseResumeOnly {
		lifecycle.PreUpgrade = nil
		lifecycle.PostUpgrade = nil
		if ops.Spec.Lifecycle != nil {
			lifecycle.PreUpgrade = ops.Spec.Lifecycle.PreUpgrade.DeepCopy()
			lifecycle.PostUpgrade = ops.Spec.Lifecycle.PostUpgrade.DeepCopy()
		}
	}
	if lifecycle.PrePause == nil && lifecycle.PostResume == nil && lifecycle.PreUpgrade == nil && lifecycle.PostUpgrade == nil {
		modified.Spec.Lifecycle = nil
	} else {
		modified.Spec.Lifecycle = lifecycle
	}

	// Matching-template configuration does not claim ownership of an independent upgrade.
	if upgrade || pauseResumeOnly {
		if modified.Labels == nil {
			modified.Labels = map[string]string{}
		}
		modified.Labels[agentsv1alpha1.LabelSandboxUpdateOps] = ops.Name
	}
	if upgrade {
		delete(modified.Labels, agentsv1alpha1.LabelSandboxUpgradeFailed)
	}

	// For paused sandboxes, use two-phase upgrade:
	// Phase 1: set the resume trigger annotation without patching the
	// template. The lifecycle hooks above are already in this patch — they
	// are spec-level fields and do not affect the pod-template hash, so the
	// sandbox still resumes with the OLD template. The sandbox controller
	// transitions to ResumeSucceed; SandboxUpdateOps patches the template in
	// phase 2.
	// Nonempty patches that already match do not wake a sandbox just to update hooks.
	if sbx.Status.Phase == agentsv1alpha1.SandboxPaused && upgrade {
		if modified.Annotations == nil {
			modified.Annotations = map[string]string{}
		}
		modified.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] = agentsv1alpha1.True
		return false, r.patchAndExpect(ctx, sbx, modified, "resume-trigger")
	}

	if err := mergeTemplate(modified, ops); err != nil {
		return false, err
	}
	if err := r.patchAndExpect(ctx, sbx, modified, "update"); err != nil {
		return false, err
	}
	return !upgrade && !pauseResumeOnly, nil
}

// applyTemplatePatch is phase 2 of the two-phase upgrade for paused sandboxes.
// It patches the sandbox template and removes the resume trigger annotation.
// The sandbox already has UpgradePolicy, Lifecycle, and tracking label from
// phase 1; this method only applies the template merge and annotation cleanup.
func (r *Reconciler) applyTemplatePatch(ctx context.Context, sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) error {
	modified := sbx.DeepCopy()

	if err := mergeTemplate(modified, ops); err != nil {
		return err
	}

	// Remove the resume trigger annotation (phase 2 cleanup)
	delete(modified.Annotations, agentsv1alpha1.AnnotationUpgradeResumeTrigger)

	return r.patchAndExpect(ctx, sbx, modified, "template")
}

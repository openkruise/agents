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

package sandboxtemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	jsonpatch "github.com/evanphx/json-patch/v5"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/defaults"
)

var ErrCheckpointNotRestorable = errors.New("checkpoint cannot be restored independently")

// SandboxTemplateDelta stores Sandbox configuration differences only in status.sandboxTemplateDelta.
// Pod patches are stored separately in status.podTemplateDelta.
type SandboxTemplateDelta struct {
	// TemplatePatch stores the JSON Merge Patch from the baseline template to the source Sandbox's effective spec.template, excluding actual Pod injection differences.
	TemplatePatch json.RawMessage `json:"templatePatch"`
	// ConfigurationPatch stores differences in runtimes, probes, pauseStrategy, lifecycle,
	// and volumeClaimTemplates from the baseline template for replay when a Claim creates a new Sandbox.
	ConfigurationPatch json.RawMessage `json:"configurationPatch"`
}

func ValidateTemplate(tpl *agentsv1alpha1.SandboxTemplate, uid types.UID) error {
	if tpl == nil || tpl.Spec.Template == nil {
		return fmt.Errorf("sandbox template has no pod template")
	}
	if !tpl.DeletionTimestamp.IsZero() {
		return fmt.Errorf("sandbox template %s/%s is being deleted", tpl.Namespace, tpl.Name)
	}
	if uid != "" && tpl.UID != uid {
		return fmt.Errorf("sandbox template %s/%s UID mismatch: expected %s, got %s", tpl.Namespace, tpl.Name, uid, tpl.UID)
	}
	if IsBuildVersion(tpl) && !IsStaticReady(tpl) {
		return fmt.Errorf("sandbox template %s/%s is not a Ready static Version", tpl.Namespace, tpl.Name)
	}
	return nil
}

// DecodeSandboxTemplateDelta parses only Sandbox configuration differences, without recognizing or migrating Pod patches.
// An empty field or object means that the fixed template is inherited in full.
func DecodeSandboxTemplateDelta(raw runtime.RawExtension) (*SandboxTemplateDelta, error) {
	if len(raw.Raw) == 0 {
		return nil, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw.Raw, &object); err != nil {
		return nil, fmt.Errorf("decode sandbox template delta: %w", err)
	}
	if object == nil {
		return nil, fmt.Errorf("sandbox template delta must be an object")
	}
	if len(object) == 0 {
		return nil, nil
	}
	var delta SandboxTemplateDelta
	if err := json.Unmarshal(raw.Raw, &delta); err != nil {
		return nil, fmt.Errorf("decode sandbox template delta: %w", err)
	}
	for _, patch := range []json.RawMessage{delta.TemplatePatch, delta.ConfigurationPatch} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(patch, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("sandbox template delta contains an invalid configuration patch")
		}
	}
	return &delta, nil
}

func mergeDelta(before, after any) (json.RawMessage, error) {
	a, err := json.Marshal(before)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(after)
	if err != nil {
		return nil, err
	}
	patch, err := jsonpatch.CreateMergePatch(a, b)
	if err != nil {
		return nil, fmt.Errorf("build configuration delta: %w", err)
	}
	return patch, nil
}

// BuildSandboxTemplateDelta stores Sandbox configuration differences without building Pod patches.
// Array replacement in JSON Merge Patch preserves list item deletions and order.
func BuildSandboxTemplateDelta(tpl *agentsv1alpha1.SandboxTemplate, box *agentsv1alpha1.Sandbox) (runtime.RawExtension, error) {
	if err := ValidateTemplate(tpl, ""); err != nil {
		return runtime.RawExtension{}, err
	}
	if box.Spec.Template == nil {
		return runtime.RawExtension{}, fmt.Errorf("sandbox %s/%s has no effective pod template", box.Namespace, box.Name)
	}
	baselineTemplate := tpl.Spec.Template.DeepCopy()
	sourceTemplate := box.Spec.Template.DeepCopy()
	defaults.SetDefaultPodSpec(&baselineTemplate.Spec)
	defaults.SetDefaultPodSpec(&sourceTemplate.Spec)
	for _, key := range []string{agentsv1alpha1.AnnotationOwner, agentsv1alpha1.LabelSandboxPool, agentsv1alpha1.LabelSandboxTemplate} {
		delete(baselineTemplate.Labels, key)
		delete(sourceTemplate.Labels, key)
	}
	templatePatch, err := mergeDelta(baselineTemplate, sourceTemplate)
	if err != nil {
		return runtime.RawExtension{}, err
	}
	// Compare only the five configuration fields supported by the proposal; inherit all others from the fixed template.
	baselineConfiguration := &agentsv1alpha1.SandboxTemplateSpec{
		VolumeClaimTemplates: tpl.Spec.VolumeClaimTemplates,
		Runtimes:             tpl.Spec.Runtimes, Probes: tpl.Spec.Probes,
		PauseStrategy: tpl.Spec.PauseStrategy, Lifecycle: tpl.Spec.Lifecycle,
	}
	sourceConfiguration := &agentsv1alpha1.SandboxTemplateSpec{
		VolumeClaimTemplates: box.Spec.VolumeClaimTemplates,
		Runtimes:             box.Spec.Runtimes, Probes: box.Spec.Probes,
		PauseStrategy: box.Spec.PauseStrategy, Lifecycle: box.Spec.Lifecycle,
	}
	delta := SandboxTemplateDelta{TemplatePatch: templatePatch}
	delta.ConfigurationPatch, err = mergeDelta(baselineConfiguration, sourceConfiguration)
	if err != nil {
		return runtime.RawExtension{}, err
	}
	data, err := json.Marshal(delta)
	if err != nil {
		return runtime.RawExtension{}, err
	}
	return runtime.RawExtension{Raw: data}, nil
}

func applyMergePatch(before any, patch json.RawMessage, after any) error {
	data, err := json.Marshal(before)
	if err != nil {
		return err
	}
	data, err = jsonpatch.MergePatch(data, patch)
	if err != nil {
		return fmt.Errorf("apply configuration delta: %w", err)
	}
	if err := json.Unmarshal(data, after); err != nil {
		return fmt.Errorf("decode restored configuration: %w", err)
	}
	return nil
}

// BuildSandboxSpecFromCheckpoint returns a complete SandboxSpec from the fixed baseline template and configuration differences, without reading the source Sandbox or SandboxSet.
func BuildSandboxSpecFromCheckpoint(ctx context.Context, c client.Reader, cp *agentsv1alpha1.Checkpoint) (*agentsv1alpha1.SandboxSpec, error) {
	if cp.Status.SandboxTemplateName == "" || cp.Status.SandboxTemplateUID == "" {
		return nil, fmt.Errorf("%w: checkpoint %s has no recorded recovery template", ErrCheckpointNotRestorable, cp.Name)
	}
	if !cp.DeletionTimestamp.IsZero() || cp.Status.Phase != agentsv1alpha1.CheckpointSucceeded {
		return nil, fmt.Errorf("%w: checkpoint %s is deleting or has not succeeded", ErrCheckpointNotRestorable, cp.Name)
	}
	if cp.Status.CheckpointId == "" {
		return nil, fmt.Errorf("%w: checkpoint %s has no remote snapshot data", ErrCheckpointNotRestorable, cp.Name)
	}
	delta, err := DecodeSandboxTemplateDelta(cp.Status.SandboxTemplateDelta)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCheckpointNotRestorable, err)
	}
	if delta == nil {
		// Independent cloning requires neither delta to be nonempty, even when there are no configuration differences.
		delta = &SandboxTemplateDelta{
			TemplatePatch: json.RawMessage(`{}`), ConfigurationPatch: json.RawMessage(`{}`),
		}
	}
	tpl := &agentsv1alpha1.SandboxTemplate{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: cp.Status.SandboxTemplateName}, tpl); err != nil {
		return nil, fmt.Errorf("resolve checkpoint recovery template: %w", err)
	}
	if err := ValidateTemplate(tpl, cp.Status.SandboxTemplateUID); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCheckpointNotRestorable, err)
	}
	return restoreConfiguration(tpl, delta)
}

// restoreConfiguration is used only by Claims to assemble new Sandbox CRs; normal resume does not replay this configuration.
func restoreConfiguration(tpl *agentsv1alpha1.SandboxTemplate, delta *SandboxTemplateDelta) (*agentsv1alpha1.SandboxSpec, error) {
	var template corev1.PodTemplateSpec
	if err := applyMergePatch(tpl.Spec.Template, delta.TemplatePatch, &template); err != nil {
		return nil, err
	}
	baselineConfiguration := &agentsv1alpha1.SandboxTemplateSpec{
		VolumeClaimTemplates: tpl.Spec.VolumeClaimTemplates,
		Runtimes:             tpl.Spec.Runtimes, Probes: tpl.Spec.Probes,
		PauseStrategy: tpl.Spec.PauseStrategy, Lifecycle: tpl.Spec.Lifecycle,
	}
	var config agentsv1alpha1.SandboxTemplateSpec
	if err := applyMergePatch(baselineConfiguration, delta.ConfigurationPatch, &config); err != nil {
		return nil, err
	}
	inherited := tpl.Spec.DeepCopy()
	return &agentsv1alpha1.SandboxSpec{
		EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &template, VolumeClaimTemplates: config.VolumeClaimTemplates},
		PersistentContents:      inherited.PersistentContents, Runtimes: config.Runtimes,
		PauseStrategy: config.PauseStrategy, Probes: config.Probes, AutoPausePolicy: inherited.AutoPausePolicy,
		StartupMode: inherited.StartupMode, Lifecycle: config.Lifecycle,
	}, nil
}

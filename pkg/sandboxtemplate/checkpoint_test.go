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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/defaults"
)

func TestTemplateDefinitionState(t *testing.T) {
	ready := &api.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec: api.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "business", Image: "test/image"}},
		}}},
		Status: api.SandboxTemplateStatus{Phase: api.SandboxTemplatePhaseReady, ObservedGeneration: 2},
	}
	for _, test := range []struct {
		name      string
		change    func(*api.SandboxTemplate)
		submitted bool
		static    bool
	}{
		{name: "Ready without submission metadata", submitted: true, static: true},
		{name: "multiple submitted containers", submitted: true, static: true, change: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers = append(v.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "test/sidecar"})
		}},
		{name: "multiple Draft containers", change: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Spec.Template.Spec.Containers = append(v.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar"})
			v.Status.Phase = api.SandboxTemplatePhasePending
		}},
		{name: "image outside first container denotes submission", submitted: true, change: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Spec.Template.Spec.Containers = append(v.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "test/sidecar"})
			v.Status.Phase = api.SandboxTemplatePhasePending
		}},
		{name: "Draft", change: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Status.Phase = api.SandboxTemplatePhasePending
		}},
		{name: "submitted before status convergence", submitted: true, change: func(v *api.SandboxTemplate) {
			v.Status.Phase = api.SandboxTemplatePhasePending
			v.Status.ObservedGeneration = 1
		}},
		{name: "building", submitted: true, change: func(v *api.SandboxTemplate) { v.Status.Phase = api.SandboxTemplatePhaseBuilding }},
		{name: "stale Ready", submitted: true, change: func(v *api.SandboxTemplate) { v.Status.ObservedGeneration = 1 }},
		{name: "Ready captured definition", submitted: true, change: func(v *api.SandboxTemplate) {
			v.Status.Artifacts = []api.SandboxTemplateArtifact{{Type: "checkpoint", Name: "checkpoint", Value: "backend-checkpoint"}}
		}},
		{name: "Ready reader trusts observed status", static: true, change: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Spec.BuildOptions = &api.SandboxTemplateBuildOptions{Steps: []api.TemplateBuildStep{{Command: &api.TemplateBuildCommand{Command: "echo build"}}}}
			v.Spec.Checkpoint = &api.CheckpointStrategy{Enable: true}
		}},
		{name: "missing Pod template is not submitted", change: func(v *api.SandboxTemplate) {
			v.Spec.Template = nil
			v.Status.Phase = api.SandboxTemplatePhasePending
		}},
		{name: "missing container is not submitted", change: func(v *api.SandboxTemplate) {
			v.Spec.Template.Spec.Containers = nil
			v.Status.Phase = api.SandboxTemplatePhasePending
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			version := ready.DeepCopy()
			if test.change != nil {
				test.change(version)
			}
			require.Equal(t, test.submitted, IsSubmitted(version))
			require.Equal(t, test.static, IsStaticReady(version))
		})
	}
}

func TestTemplateOwnerReferences(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*api.SandboxTemplate)
		valid  bool
	}{
		{name: "controller owner", valid: true},
		{name: "no owner", mutate: func(v *api.SandboxTemplate) { v.OwnerReferences = nil }},
		{name: "non-controller owner", mutate: func(v *api.SandboxTemplate) { v.OwnerReferences[0].Controller = ptr.To(false) }},
		{name: "unspecified controller", mutate: func(v *api.SandboxTemplate) { v.OwnerReferences[0].Controller = nil }},
		{name: "wrong API version", mutate: func(v *api.SandboxTemplate) { v.OwnerReferences[0].APIVersion = "other.io/v1" }},
		{name: "wrong kind", mutate: func(v *api.SandboxTemplate) { v.OwnerReferences[0].Kind = "Sandbox" }},
		{name: "missing name", mutate: func(v *api.SandboxTemplate) { v.OwnerReferences[0].Name = "" }},
		{name: "missing UID", mutate: func(v *api.SandboxTemplate) { v.OwnerReferences[0].UID = "" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			obj := &api.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
				APIVersion: api.GroupVersion.String(), Kind: "SandboxTemplate", Name: "owner", UID: "owner-uid", Controller: ptr.To(true),
			}}}}
			if tt.mutate != nil {
				tt.mutate(obj)
			}
			owner := VersionOwnerReference(obj)
			if tt.valid {
				require.Same(t, &obj.OwnerReferences[0], owner)
			} else {
				require.Nil(t, owner)
			}
		})
	}
}

func TestBuildSandboxTemplateDeltaInvalidInputs(t *testing.T) {
	for _, tt := range []struct {
		name     string
		template *api.SandboxTemplate
		source   *api.Sandbox
	}{
		{name: "missing template", source: &api.Sandbox{}},
		{name: "missing Pod template", template: &api.SandboxTemplate{}, source: &api.Sandbox{}},
		{name: "missing source Pod template", template: &api.SandboxTemplate{Spec: api.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{}}}, source: &api.Sandbox{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := BuildSandboxTemplateDelta(tt.template, tt.source)
			require.Error(t, err)
			require.Empty(t, raw.Raw)
		})
	}
}

func TestSandboxTemplateDelta(t *testing.T) {
	base := &api.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: "default", UID: "template-uid"},
		Spec: api.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"keep": "base", "remove": "base"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}, {Name: "remove", Image: "sidecar:v1"}}},
			},
			Runtimes:             []api.RuntimeConfig{{Name: "old-runtime"}},
			Probes:               []api.Probe{{Name: "old-probe"}},
			PauseStrategy:        &api.PauseStrategy{Type: api.PauseStrategyStop},
			Lifecycle:            &api.SandboxLifecycle{PrePause: &api.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"old-hook"}}}},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "old-volume"}}},
			PersistentContents:   []string{api.CheckpointPersistentContentFilesystem},
			StartupMode:          api.StartupModeDeferred,
			AutoPausePolicy:      &api.AutoPausePolicy{Resume: &api.ResumePolicy{OnIngressTraffic: &api.IngressTrafficRule{}}},
		},
	}
	for _, tt := range []struct {
		name              string
		mutate            func(*api.Sandbox)
		prepare           func(*api.SandboxTemplate, *api.Sandbox)
		unchanged         bool
		wantTemplatePatch string
	}{
		{name: "inherit the baseline when there are no differences", unchanged: true},
		{name: "omitted termination settings equal baseline defaults", unchanged: true, prepare: func(tpl *api.SandboxTemplate, _ *api.Sandbox) {
			tpl.Spec.Template.Spec.Containers[0].TerminationMessagePath = corev1.TerminationMessagePathDefault
			tpl.Spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
		}},
		{name: "explicit termination defaults equal omitted baseline settings", unchanged: true, mutate: func(box *api.Sandbox) {
			box.Spec.Template.Spec.Containers[0].TerminationMessagePath = corev1.TerminationMessagePathDefault
			box.Spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
		}},
		{name: "omitted pod and init container defaults equal the baseline", unchanged: true, prepare: func(tpl *api.SandboxTemplate, box *api.Sandbox) {
			tpl.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "init:v1"}}
			box.Spec.Template.Spec.InitContainers = tpl.Spec.Template.DeepCopy().Spec.InitContainers
			defaults.SetDefaultPodSpec(&tpl.Spec.Template.Spec)
		}},
		{name: "explicit pod defaults equal the omitted baseline", unchanged: true, mutate: func(box *api.Sandbox) {
			defaults.SetDefaultPodSpec(&box.Spec.Template.Spec)
		}},
		{name: "preserve custom termination settings", mutate: func(box *api.Sandbox) {
			box.Spec.Template.Spec.Containers[0].TerminationMessagePath = "/tmp/custom-termination-log"
			box.Spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
		}},
		{name: "restore default termination settings from a custom baseline", prepare: func(tpl *api.SandboxTemplate, _ *api.Sandbox) {
			tpl.Spec.Template.Spec.Containers[0].TerminationMessagePath = "/tmp/custom-termination-log"
			tpl.Spec.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
		}},
		{name: "preserve an explicit default grace period over an unset baseline", wantTemplatePatch: `{"spec":{"terminationGracePeriodSeconds":30}}`, mutate: func(box *api.Sandbox) {
			box.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To[int64](corev1.DefaultTerminationGracePeriodSeconds)
		}},
		{name: "restore an unset grace period over an explicit default baseline", wantTemplatePatch: `{"spec":{"terminationGracePeriodSeconds":null}}`, prepare: func(tpl *api.SandboxTemplate, _ *api.Sandbox) {
			tpl.Spec.Template.Spec.TerminationGracePeriodSeconds = ptr.To[int64](corev1.DefaultTerminationGracePeriodSeconds)
		}},
		{name: "preserve image and resource changes alongside omitted defaults", prepare: func(tpl *api.SandboxTemplate, box *api.Sandbox) {
			defaults.SetDefaultPodSpec(&tpl.Spec.Template.Spec)
			box.Spec.Template.Spec.Containers[0].Image = "app:v2"
			box.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("2Gi")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("2Gi")},
			}
		}},
		{name: "ignore system labels added to the source", unchanged: true, mutate: func(box *api.Sandbox) {
			box.Spec.Template.Labels[api.AnnotationOwner] = "source-owner"
			box.Spec.Template.Labels[api.LabelSandboxPool] = "source-pool"
			box.Spec.Template.Labels[api.LabelSandboxTemplate] = "source-template"
		}},
		{name: "ignore system labels removed from the baseline", unchanged: true, prepare: func(tpl *api.SandboxTemplate, _ *api.Sandbox) {
			tpl.Spec.Template.Labels[api.AnnotationOwner] = "baseline-owner"
			tpl.Spec.Template.Labels[api.LabelSandboxPool] = "baseline-pool"
			tpl.Spec.Template.Labels[api.LabelSandboxTemplate] = "baseline-template"
		}},
		{name: "ignore system labels changed on both sides", unchanged: true, prepare: func(tpl *api.SandboxTemplate, box *api.Sandbox) {
			for _, key := range []string{api.AnnotationOwner, api.LabelSandboxPool, api.LabelSandboxTemplate} {
				tpl.Spec.Template.Labels[key] = "baseline"
				box.Spec.Template.Labels[key] = "source"
			}
		}},
		{name: "ignore system-only labels with an empty baseline", unchanged: true, prepare: func(tpl *api.SandboxTemplate, box *api.Sandbox) {
			tpl.Spec.Template.Labels = nil
			box.Spec.Template.Labels = map[string]string{
				api.AnnotationOwner: "source-owner", api.LabelSandboxPool: "source-pool", api.LabelSandboxTemplate: "source-template",
			}
		}},
		{name: "preserve other labels and annotations alongside system labels", wantTemplatePatch: `{"metadata":{"labels":{"keep":"changed","remove":null,"agents.kruise.io/identity":"custom"},"annotations":{"business":"new","agents.kruise.io/owner":"annotation-owner"}}}`, mutate: func(box *api.Sandbox) {
			box.Spec.Template.Labels = map[string]string{
				"keep": "changed", api.InternalPrefix + "identity": "custom",
				api.AnnotationOwner: "source-owner", api.LabelSandboxPool: "source-pool", api.LabelSandboxTemplate: "source-template",
			}
			box.Spec.Template.Annotations = map[string]string{"business": "new", api.AnnotationOwner: "annotation-owner"}
		}},
		{name: "do not save on-demand mounts from spec", unchanged: true, mutate: func(box *api.Sandbox) {
			box.Spec.OndemandVolumesMount = []api.CSIMountConfig{{PvName: "source-pv", MountPath: "/data"}}
		}},
		{name: "do not save CSI mount annotations", unchanged: true, mutate: func(box *api.Sandbox) {
			box.Annotations = map[string]string{api.AnnotationCSIVolumeConfig: `[{"pvName":"source-pv","mountPath":"/data"}]`}
		}},
		{name: "do not parse CSI mount annotations", unchanged: true, mutate: func(box *api.Sandbox) {
			box.Annotations = map[string]string{api.AnnotationCSIVolumeConfig: `{invalid`}
		}},
		{name: "additions, modifications, deletions, and order", mutate: func(box *api.Sandbox) {
			box.Spec.Template.Labels = map[string]string{"keep": "changed", "added": "new", api.InternalPrefix + "identity": "old"}
			box.Spec.Template.Annotations = map[string]string{"business": "new", api.E2BPrefix + "identity": "old"}
			box.Spec.Template.Spec.NodeName = "source-node"
			box.Spec.Template.Spec.Containers = []corev1.Container{{Name: "new", Image: "sidecar:v2"}, {Name: "main", Image: "app:v2", Env: []corev1.EnvVar{{Name: "NEW", Value: "value"}}}}
			box.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "new", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			box.Spec.Runtimes = []api.RuntimeConfig{{Name: "new-runtime"}}
			box.Spec.Probes = []api.Probe{{Name: "new-probe"}}
			box.Spec.PauseStrategy = &api.PauseStrategy{Type: api.PauseStrategyHibernate}
			box.Spec.Lifecycle = &api.SandboxLifecycle{PostResume: &api.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"new-hook"}}}}
			box.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "new-volume"}}}
			box.Spec.OndemandVolumesMount = []api.CSIMountConfig{{PvName: "shared-pv", MountPath: "/data"}}
		}},
		{name: "clear all five configuration fields", mutate: func(box *api.Sandbox) {
			box.Spec.Runtimes, box.Spec.Probes, box.Spec.VolumeClaimTemplates = nil, nil, nil
			box.Spec.PauseStrategy, box.Spec.Lifecycle = nil, nil
		}},
		{name: "fields outside the configuration delta inherit the baseline", unchanged: true, mutate: func(box *api.Sandbox) {
			box.Spec.PersistentContents = []string{api.CheckpointPersistentContentMemory}
			box.Spec.StartupMode = api.StartupModeImmediate
			box.Spec.AutoPausePolicy = nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tpl := base.DeepCopy()
			box := &api.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: tpl.Namespace, UID: "sandbox-uid"},
				Spec: api.SandboxSpec{
					EmbeddedSandboxTemplate: api.EmbeddedSandboxTemplate{Template: tpl.Spec.Template.DeepCopy(), VolumeClaimTemplates: tpl.Spec.DeepCopy().VolumeClaimTemplates},
					Runtimes:                tpl.Spec.DeepCopy().Runtimes, Probes: tpl.Spec.DeepCopy().Probes,
					PauseStrategy: tpl.Spec.PauseStrategy.DeepCopy(), Lifecycle: tpl.Spec.Lifecycle.DeepCopy(),
					PersistentContents: tpl.Spec.PersistentContents, StartupMode: tpl.Spec.StartupMode, AutoPausePolicy: tpl.Spec.AutoPausePolicy.DeepCopy(),
				},
			}
			if tt.mutate != nil {
				tt.mutate(box)
			}
			if tt.prepare != nil {
				tt.prepare(tpl, box)
			}
			before := tpl.DeepCopy()
			sourceBefore := box.DeepCopy()
			raw, err := BuildSandboxTemplateDelta(tpl, box)
			require.NoError(t, err)
			require.Equal(t, before, tpl, "delta construction must not modify the baseline template")
			require.Equal(t, sourceBefore, box, "delta construction must not modify the source sandbox")
			delta, err := DecodeSandboxTemplateDelta(raw)
			require.NoError(t, err)
			require.NotNil(t, delta)
			if tt.unchanged {
				require.JSONEq(t, `{}`, string(delta.TemplatePatch))
				require.JSONEq(t, `{}`, string(delta.ConfigurationPatch))
			}
			if tt.wantTemplatePatch != "" {
				require.JSONEq(t, tt.wantTemplatePatch, string(delta.TemplatePatch))
			}
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw.Raw, &fields))
			require.NotContains(t, fields, "podPatch")
			require.NotContains(t, fields, "version")
			require.NotContains(t, fields, "templateName")
			require.NotContains(t, fields, "templateUID")
			require.NotContains(t, fields, "source")
			require.NotContains(t, fields, "dynamicVolumesMount")
			restored, err := restoreConfiguration(tpl, delta)
			require.NoError(t, err)
			wantTemplate := box.Spec.Template.DeepCopy()
			for _, key := range []string{api.AnnotationOwner, api.LabelSandboxPool, api.LabelSandboxTemplate} {
				if value, ok := tpl.Spec.Template.Labels[key]; ok {
					if wantTemplate.Labels == nil {
						wantTemplate.Labels = map[string]string{}
					}
					wantTemplate.Labels[key] = value
				} else {
					delete(wantTemplate.Labels, key)
				}
			}
			if len(wantTemplate.Labels) == 0 {
				wantTemplate.Labels = nil
			}
			defaults.SetDefaultPodSpec(&wantTemplate.Spec)
			restoredTemplate := restored.Template.DeepCopy()
			defaults.SetDefaultPodSpec(&restoredTemplate.Spec)
			require.Equal(t, wantTemplate, restoredTemplate)
			require.Equal(t, box.Spec.Runtimes, restored.Runtimes)
			require.Equal(t, box.Spec.Probes, restored.Probes)
			require.Equal(t, box.Spec.PauseStrategy, restored.PauseStrategy)
			require.Equal(t, box.Spec.Lifecycle, restored.Lifecycle)
			require.Equal(t, box.Spec.VolumeClaimTemplates, restored.VolumeClaimTemplates)
			require.Empty(t, restored.OndemandVolumesMount)
			require.Equal(t, tpl.Spec.PersistentContents, restored.PersistentContents)
			require.Equal(t, tpl.Spec.StartupMode, restored.StartupMode)
			require.Equal(t, tpl.Spec.AutoPausePolicy, restored.AutoPausePolicy)
			require.Equal(t, before, tpl, "restore must not modify the baseline template")
		})
	}
}

func TestBuildSandboxSpecFromCheckpointEmptyDeltas(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	for _, tt := range []struct {
		name            string
		raw             string
		mutate          func(*api.Checkpoint, *api.SandboxTemplate)
		wantError       bool
		wantImage       string
		wantRuntime     string
		missingTemplate bool
		wantDecodeError bool
	}{
		{name: "recovery template is missing", missingTemplate: true},
		{name: "restored Pod template has an invalid field type", raw: `{"templatePatch":{"spec":{"containers":"invalid"}},"configurationPatch":{}}`, wantDecodeError: true},
		{name: "restored configuration has an invalid field type", raw: `{"templatePatch":{},"configurationPatch":{"runtimes":"invalid"}}`, wantDecodeError: true},
		{name: "Checkpoint is being deleted", wantError: true, mutate: func(cp *api.Checkpoint, _ *api.SandboxTemplate) { now := metav1.Now(); cp.DeletionTimestamp = &now }},
		{name: "template is being deleted", wantError: true, mutate: func(_ *api.Checkpoint, tpl *api.SandboxTemplate) {
			now := metav1.Now()
			tpl.DeletionTimestamp = &now
			tpl.Finalizers = []string{"test-finalizer"}
		}},
		{name: "template has no Pod template", wantError: true, mutate: func(_ *api.Checkpoint, tpl *api.SandboxTemplate) { tpl.Spec.Template = nil }},
		{name: "Build Version is not Ready", wantError: true, mutate: func(_ *api.Checkpoint, tpl *api.SandboxTemplate) {
			tpl.Labels = map[string]string{api.LabelTemplateName: "python-agent"}
		}},
		{name: "Ready static Build Version", mutate: func(_ *api.Checkpoint, tpl *api.SandboxTemplate) {
			tpl.Labels = map[string]string{api.LabelTemplateName: "python-agent"}
			tpl.Generation = 1
			tpl.Status.Phase = api.SandboxTemplatePhaseReady
			tpl.Status.ObservedGeneration = 1
		}},
		{name: "both deltas are empty"},
		{name: "empty configuration object", raw: `{}`},
		{name: "valid configuration patches", raw: `{"templatePatch":{},"configurationPatch":{}}`},
		{name: "ignore overrides outside the five configuration fields", raw: `{"templatePatch":{},"configurationPatch":{"persistentContents":["memory"],"startupMode":"Immediate","autoPausePolicy":{"resume":null}}}`},
		{name: "ignore clearing fields outside the five configuration fields", raw: `{"templatePatch":{},"configurationPatch":{"persistentContents":null,"startupMode":null,"autoPausePolicy":null}}`},
		{name: "restore supported fields alongside ignored overrides", raw: `{"templatePatch":{},"configurationPatch":{"runtimes":[{"name":"runtime"}],"persistentContents":["memory"],"startupMode":"Immediate","autoPausePolicy":null}}`, wantRuntime: "runtime"},
		{name: "directly return the configuration merged from both patches", raw: `{"templatePatch":{"spec":{"containers":[{"name":"main","image":"app:v2"}]}},"configurationPatch":{"runtimes":[{"name":"runtime"}]}}`, wantImage: "app:v2", wantRuntime: "runtime"},
		{name: "invalid configuration", raw: `{invalid`, wantError: true},
		{name: "configuration is not an object", raw: `null`, wantError: true},
		{name: "template patch is not an object", raw: `{"templatePatch":[],"configurationPatch":{}}`, wantError: true},
		{name: "configuration patch is not an object", raw: `{"templatePatch":{},"configurationPatch":null}`, wantError: true},
		{name: "missing configuration patch", raw: `{"templatePatch":{}}`, wantError: true},
		{name: "missing template record", mutate: func(cp *api.Checkpoint, _ *api.SandboxTemplate) { cp.Status.SandboxTemplateName = "" }, wantError: true},
		{name: "missing fixed template UID", mutate: func(cp *api.Checkpoint, _ *api.SandboxTemplate) { cp.Status.SandboxTemplateUID = "" }, wantError: true},
		{name: "template recreated with the same name", mutate: func(_ *api.Checkpoint, tpl *api.SandboxTemplate) { tpl.UID = "new-uid" }, wantError: true},
		{name: "validate the fixed template UID even when patches exist", raw: `{"templatePatch":{},"configurationPatch":{}}`, mutate: func(_ *api.Checkpoint, tpl *api.SandboxTemplate) { tpl.UID = "new-uid" }, wantError: true},
		{name: "missing remote snapshot", mutate: func(cp *api.Checkpoint, _ *api.SandboxTemplate) { cp.Status.CheckpointId = "" }, wantError: true},
		{name: "snapshot creation is incomplete", mutate: func(cp *api.Checkpoint, _ *api.SandboxTemplate) { cp.Status.Phase = api.CheckpointPending }, wantError: true},
		{name: "podInfo cannot be cloned independently", mutate: func(cp *api.Checkpoint, _ *api.SandboxTemplate) {
			cp.Spec.PersistentContents = []string{api.CheckpointPersistentContentPodInfo}
			cp.Status.CheckpointId = ""
		}, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tpl := &api.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: "default", UID: "template-uid"},
				Spec: api.SandboxTemplateSpec{
					Template:           &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}}},
					PersistentContents: []string{api.CheckpointPersistentContentFilesystem},
					StartupMode:        api.StartupModeDeferred,
					AutoPausePolicy:    &api.AutoPausePolicy{Resume: &api.ResumePolicy{OnIngressTraffic: &api.IngressTrafficRule{}}},
				},
			}
			cp := &api.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "checkpoint", Namespace: tpl.Namespace}, Status: api.CheckpointStatus{Phase: api.CheckpointSucceeded, CheckpointId: "snapshot-id", SandboxTemplateName: tpl.Name, SandboxTemplateUID: tpl.UID}}
			if tt.raw != "" {
				cp.Status.SandboxTemplateDelta.Raw = []byte(tt.raw)
			}
			if tt.mutate != nil {
				tt.mutate(cp, tpl)
			}
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if !tt.missingTemplate {
				builder = builder.WithObjects(tpl)
			}
			cli := builder.Build()
			before := tpl.DeepCopy()
			spec, err := BuildSandboxSpecFromCheckpoint(context.Background(), cli, cp)
			if tt.missingTemplate {
				require.True(t, apierrors.IsNotFound(err))
				require.Nil(t, spec)
				return
			}
			if tt.wantDecodeError {
				var typeError *json.UnmarshalTypeError
				require.ErrorAs(t, err, &typeError)
				require.Nil(t, spec)
				return
			}
			if tt.wantError {
				require.ErrorIs(t, err, ErrCheckpointNotRestorable)
				return
			}
			require.NoError(t, err)
			wantTemplate := tpl.Spec.Template.DeepCopy()
			if tt.wantImage != "" {
				wantTemplate.Spec.Containers[0].Image = tt.wantImage
			}
			require.Equal(t, wantTemplate, spec.Template)
			if tt.wantRuntime != "" {
				require.Equal(t, []api.RuntimeConfig{{Name: tt.wantRuntime}}, spec.Runtimes)
			} else {
				require.Equal(t, tpl.Spec.Runtimes, spec.Runtimes)
			}
			require.Equal(t, tpl.Spec.PersistentContents, spec.PersistentContents)
			require.Equal(t, tpl.Spec.StartupMode, spec.StartupMode)
			require.Equal(t, tpl.Spec.AutoPausePolicy, spec.AutoPausePolicy)
			spec.PersistentContents[0] = api.CheckpointPersistentContentMemory
			spec.AutoPausePolicy.Resume.OnIngressTraffic = nil
			require.Equal(t, before, tpl, "restore must not modify the baseline template")
		})
	}
}

func TestBuildVersionLabel(t *testing.T) {
	require.False(t, IsBuildVersion(nil))
	for _, tt := range []struct {
		name   string
		labels map[string]string
		build  bool
	}{
		{name: "ordinary template"},
		{name: "unrelated label", labels: map[string]string{"app": "test"}},
		{name: "empty template name", labels: map[string]string{api.LabelTemplateName: ""}},
		{name: "Build Version", labels: map[string]string{api.LabelTemplateName: "python-agent"}, build: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.build, IsBuildVersion(&api.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Labels: tt.labels}}))
		})
	}
}

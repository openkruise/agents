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

// Package pool holds neutral primitives for materializing pool Sandbox CRs from
// a SandboxSet. It is shared by the SandboxSet controller and the Sandbox CR
// infra claim path, so it must depend only on the API types and neutral
// utilities, never on controller or sandbox-manager packages.
package pool

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
)

// TemplateSpec returns the effective pool configuration without sharing cached state.
func TemplateSpec(sbs *agentsv1alpha1.SandboxSet, ref *agentsv1alpha1.SandboxTemplate) (*agentsv1alpha1.SandboxTemplateSpec, error) {
	spec := sbs.Spec.DeepCopy()
	template := spec.Template
	if template == nil && ref != nil {
		if err := sandboxtemplate.ValidateTemplate(ref, ""); err != nil {
			return nil, err
		}
		template = ref.Spec.Template.DeepCopy()
	}
	if template == nil {
		return nil, fmt.Errorf("sandboxset %s/%s has no effective pod template", sbs.Namespace, sbs.Name)
	}
	return &agentsv1alpha1.SandboxTemplateSpec{
		Template: template, VolumeClaimTemplates: spec.VolumeClaimTemplates,
		PersistentContents: spec.PersistentContents, Runtimes: spec.Runtimes,
		PauseStrategy: spec.PauseStrategy, Probes: spec.Probes,
		AutoPausePolicy: spec.AutoPausePolicy, StartupMode: spec.StartupMode, Lifecycle: spec.Lifecycle,
	}, nil
}

// RevisionHash preserves the pool revision algorithm for all creation entrypoints.
func RevisionHash(spec *agentsv1alpha1.SandboxTemplateSpec) (string, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	h := fnv.New32()
	_, _ = h.Write(data)
	return rand.SafeEncodeString(fmt.Sprint(h.Sum32())), nil
}

// NewSandboxFromSandboxSet builds a privately owned Sandbox from the SandboxSet. When
// spec.templateRef is used, refTemplate must be the resolved SandboxTemplate.
// Its PodTemplateSpec is copied into the new Sandbox; callers pass nil for the
// inline template case.
func NewSandboxFromSandboxSet(sbs *agentsv1alpha1.SandboxSet, refTemplate *agentsv1alpha1.SandboxTemplate) *agentsv1alpha1.Sandbox {
	// Callers may mutate the new Sandbox before writing it to the API server.
	// None of its spec can share mutable state with the cached SandboxSet.
	spec := sbs.Spec.DeepCopy()
	generateName := utils.GenerateSandboxName(sbs.Name)
	templateName := sbs.Name
	var template *corev1.PodTemplateSpec
	var inheritedLabels, inheritedAnnotations map[string]string
	// spec.template takes precedence over spec.templateRef. The inline pod
	// template comes from the copy above; copy a referenced template as well.
	// The metadata maps are cloned (not shared) so metadata-only internal labels
	// do not leak into the Pod template. Pool and template identity labels are
	// added to the materialized Pod template explicitly below.
	if spec.Template != nil {
		template = spec.Template
		inheritedLabels = maps.Clone(template.Labels)
		inheritedAnnotations = maps.Clone(template.Annotations)
	} else if refTemplate != nil && refTemplate.Spec.Template != nil {
		template = refTemplate.Spec.Template.DeepCopy()
		templateName = refTemplate.Name
		inheritedLabels = maps.Clone(template.Labels)
		inheritedAnnotations = maps.Clone(template.Annotations)
	}

	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: generateName,
			Namespace:    sbs.Namespace,
			Labels:       inheritedLabels,
			Annotations:  inheritedAnnotations,
		},
		Spec: agentsv1alpha1.SandboxSpec{
			PersistentContents: spec.PersistentContents,
			Runtimes:           spec.Runtimes,
			PauseStrategy:      spec.PauseStrategy,
			Probes:             spec.Probes,
			AutoPausePolicy:    spec.AutoPausePolicy,
			Lifecycle:          spec.Lifecycle,
			StartupMode:        spec.StartupMode,
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template:             template,
				VolumeClaimTemplates: spec.VolumeClaimTemplates,
			},
		},
	}
	sbx.Annotations = clearAndInitInnerKeys(sbx.Annotations)
	sbx.Labels = clearAndInitInnerKeys(sbx.Labels)
	sbx.Labels[agentsv1alpha1.LabelSandboxPool] = sbs.Name
	sbx.Labels[agentsv1alpha1.LabelSandboxTemplate] = templateName
	sbx.Labels[agentsv1alpha1.LabelSandboxIsClaimed] = "false"
	// The caller sets the inline template's baseline name from the existing template record.
	if spec.Template == nil && refTemplate != nil {
		sbx.Annotations[agentsv1alpha1.AnnotationSandboxTemplate] = refTemplate.Name
	}
	if sbx.Spec.Template != nil {
		delete(sbx.Spec.Template.Annotations, agentsv1alpha1.AnnotationSandboxTemplate)
		if sbx.Spec.Template.Labels == nil {
			sbx.Spec.Template.Labels = map[string]string{}
		}
		sbx.Spec.Template.Labels[agentsv1alpha1.LabelSandboxTemplate] = sbx.Labels[agentsv1alpha1.LabelSandboxTemplate]
		sbx.Spec.Template.Labels[agentsv1alpha1.LabelSandboxPool] = sbx.Labels[agentsv1alpha1.LabelSandboxPool]
	}

	return sbx
}

func clearAndInitInnerKeys(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	for k := range m {
		if strings.HasPrefix(k, agentsv1alpha1.InternalPrefix) {
			if _, preserve := agentsv1alpha1.InternalKeysPreservedOnCreation[k]; !preserve {
				delete(m, k)
			}
		}
	}
	return m
}

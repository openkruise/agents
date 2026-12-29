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

// Package pool selects warm candidates and constructs Sandboxes from SandboxSets
// and SandboxTemplates. It is shared by the controller and claim paths and must
// stay independent of controller and sandbox-manager packages.
package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

// ValidateResolvedTemplate checks the current reference at rollout and
// creation time. A template edit can bypass SandboxSet admission.
func ValidateResolvedTemplate(sbs *agentsv1alpha1.SandboxSet, tpl *agentsv1alpha1.SandboxTemplate) error {
	if tpl.Spec.Template == nil {
		return fmt.Errorf("sandbox template %s/%s has no pod template", tpl.Namespace, tpl.Name)
	}
	if strategy := sbs.Spec.PauseStrategy; strategy != nil && strategy.Type == agentsv1alpha1.PauseStrategyReclaim &&
		utils.PodTemplateHasPVC(tpl.Spec.Template) {
		return fmt.Errorf("Reclaim cannot use sandbox template %s/%s with PVC volumes", tpl.Namespace, tpl.Name)
	}
	return nil
}

// RevisionHash uses the SandboxSet revision fields for both pool and Build
// lookups. Their JSON encoding is a persisted contract. Build settings and
// defaulted fields such as StartupMode must not change existing revisions.
func RevisionHash(spec *agentsv1alpha1.SandboxTemplateSpec) (string, error) {
	data, err := json.Marshal(agentsv1alpha1.SandboxTemplateSpec{
		Template:             spec.Template,
		VolumeClaimTemplates: spec.VolumeClaimTemplates,
		PersistentContents:   spec.PersistentContents,
		Runtimes:             spec.Runtimes,
		PauseStrategy:        spec.PauseStrategy,
		Probes:               spec.Probes,
		AutoPausePolicy:      spec.AutoPausePolicy,
		Lifecycle:            spec.Lifecycle,
	})
	if err != nil {
		return "", err
	}
	hf := fnv.New32()
	hf.Write(data) // #nosec G104 -- hash.Write never returns error
	return rand.SafeEncodeString(fmt.Sprint(hf.Sum32())), nil
}

// CandidatesForBuild keeps Sandboxes whose pool still serves the Build's
// template name and workload revision. A rollout can leave old members in the index.
func CandidatesForBuild(ctx context.Context, reader client.Reader, stock []*agentsv1alpha1.Sandbox, version *agentsv1alpha1.SandboxTemplate, revision string) ([]*agentsv1alpha1.Sandbox, error) {
	var candidates []*agentsv1alpha1.Sandbox
	// Check the current reference once per pool, without modifying shared cache slices.
	eligible := make(map[types.UID]bool)
	for _, sbx := range stock {
		owner := metav1.GetControllerOfNoCopy(sbx)
		matches, checked := eligible[owner.UID]
		if !checked {
			var err error
			matches, err = poolMatchesBuild(ctx, reader, owner, version, revision)
			if err != nil {
				return nil, fmt.Errorf("check pool %s: %w", owner.Name, err)
			}
			eligible[owner.UID] = matches
		}
		if matches {
			candidates = append(candidates, sbx)
		}
	}
	return candidates, nil
}

func poolMatchesBuild(ctx context.Context, c client.Reader, owner *metav1.OwnerReference, version *agentsv1alpha1.SandboxTemplate, revision string) (bool, error) {
	set := &agentsv1alpha1.SandboxSet{}
	key := client.ObjectKey{Namespace: version.Namespace, Name: owner.Name}
	if err := c.Get(ctx, key, set); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if set.UID != owner.UID || set.DeletionTimestamp != nil {
		return false, nil
	}

	// UpdateRevision identifies the workload. CurrentRevision holds the
	// referenced Version name and can lag a switch to an equivalent Build.
	ref := set.Spec.TemplateRef
	if ref == nil || set.Status.UpdateRevision != revision {
		return false, nil
	}
	if ref.Name == version.Name {
		return true, nil
	}

	// A pool can switch templates without changing the workload revision.
	target := &agentsv1alpha1.SandboxTemplate{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: version.Namespace, Name: ref.Name}, target); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return target.Labels[agentsv1alpha1.LabelTemplateName] == version.Labels[agentsv1alpha1.LabelTemplateName], nil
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
		// Keep the exact source Version for diagnostics. The pool index pairs
		// the shared template name with the revision to find equivalent Builds.
		sbx.Annotations[agentsv1alpha1.AnnotationSandboxTemplate] = refTemplate.Name
		if name := refTemplate.Labels[agentsv1alpha1.LabelTemplateName]; name != "" {
			sbx.Annotations[agentsv1alpha1.AnnotationTemplateName] = name
		}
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

// NewSandboxFromTemplate copies the workload for a cold claim or clone.
// The caller supplies private metadata and applies request-specific inputs.
func NewSandboxFromTemplate(tmpl *agentsv1alpha1.SandboxTemplate, meta metav1.ObjectMeta) *agentsv1alpha1.Sandbox {
	spec := tmpl.Spec.DeepCopy()
	// The Sandbox controller stamps the new Pod's identity at creation.
	StripPodIdentityLabels(spec.Template)
	return &agentsv1alpha1.Sandbox{
		ObjectMeta: meta,
		Spec: agentsv1alpha1.SandboxSpec{
			PersistentContents: spec.PersistentContents,
			Runtimes:           spec.Runtimes,
			// Pause behavior travels with the template. A clone that dropped these
			// would keep running forever while its source sandbox auto-pauses, so
			// every field the template carries about pausing is copied here.
			PauseStrategy:   spec.PauseStrategy,
			Probes:          spec.Probes,
			AutoPausePolicy: spec.AutoPausePolicy,
			Lifecycle:       spec.Lifecycle,
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template:             spec.Template,
				VolumeClaimTemplates: spec.VolumeClaimTemplates,
			},
		},
	}
}

// StripPodIdentityLabels drops controller-owned pod identity labels from a pod
// template. They describe the sandbox a template was captured from, so neither a
// checkpoint nor a clone may carry them: the sandbox controller stamps the
// target's own identity when it creates the Pod. A nil template is a no-op.
func StripPodIdentityLabels(tmpl *corev1.PodTemplateSpec) {
	if tmpl == nil {
		return
	}
	for k := range tmpl.Labels {
		if agentsv1alpha1.IsPodIdentityLabel(k) {
			delete(tmpl.Labels, k)
		}
	}
}

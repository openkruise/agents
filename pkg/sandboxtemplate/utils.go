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
	"time"

	corev1 "k8s.io/api/core/v1"

	api "github.com/openkruise/agents/api/v1alpha1"
)

// BuildContainerName names the business container that a template Build
// provisions and captures. The E2B protocol carries no container name, so
// the manager stamps the generated pod template with this fixed name, and
// the controller and Checkpoint spec share it as their contract.
const BuildContainerName = "business"

// BusinessContainer returns the named build container in the pod template, if present.
func BusinessContainer(template *corev1.PodTemplateSpec) *corev1.Container {
	if template != nil {
		for i := range template.Spec.Containers {
			if template.Spec.Containers[i].Name == BuildContainerName {
				return &template.Spec.Containers[i]
			}
		}
	}
	return nil
}

// ExecutionIdentityAnnotation stores the execution identity of the build
// worker on the Version, in the E2B key domain.
const ExecutionIdentityAnnotation = api.E2BPrefix + "template-execution-identity"

// TemplateTagsAnnotation stores the tags a Build holds, as a JSON object
// mapping each free-form tag to its assignment time. Tags live outside the
// frozen Spec: moving a tag only patches this annotation.
const TemplateTagsAnnotation = api.E2BPrefix + "template-tags"

func IsBuildVersion(v *api.SandboxTemplate) bool {
	return v != nil && v.Labels[api.LabelTemplateName] != ""
}

// LatestReservationTime compares all Versions in one template group. A newer Build
// still supersedes older Drafts after submission and while deletion is pending.
func LatestReservationTime(versions []api.SandboxTemplate) time.Time {
	var latest time.Time
	for i := range versions {
		if created := versions[i].CreationTimestamp.Time; created.After(latest) {
			latest = created
		}
	}
	return latest
}

// IsActiveDraftPhase identifies phases in which an unsubmitted Version can accept work.
func IsActiveDraftPhase(phase api.SandboxTemplateBuildPhase) bool {
	return phase == "" || phase == api.SandboxTemplatePhasePending || phase == api.SandboxTemplatePhaseInitializing
}

// IsSubmitted reports whether any regular container has an image.
// Submission writes exactly that image, so it is the marker between a
// reserved Draft and a submitted definition. Init containers are injected
// by the runtime and infra layers and may exist on an unsubmitted Draft,
// so checking them would misclassify Drafts as submitted.
func IsSubmitted(v *api.SandboxTemplate) bool {
	if v.Spec.Template != nil {
		for _, container := range v.Spec.Template.Spec.Containers {
			if container.Image != "" {
				return true
			}
		}
	}
	return false
}

func IsStaticReady(v *api.SandboxTemplate) bool {
	return v.Status.Phase == api.SandboxTemplatePhaseReady && v.Status.ObservedGeneration == v.Generation && len(v.Status.Artifacts) == 0
}

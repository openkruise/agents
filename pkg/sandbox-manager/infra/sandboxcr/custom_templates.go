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
	"bytes"
	"context"
	"encoding/json"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/templatebuild"
)

// podWorkload is the Kubernetes projection of a complete v1 definition.
// The caller cannot supply Version metadata, worker settings or a build recipe.
type podWorkload struct {
	corev1.PodSpec
	VolumeClaimTemplates []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec corev1.PersistentVolumeClaimSpec `json:"spec"`
	} `json:"volumeClaimTemplates"`
	PersistentContents []string                     `json:"persistentContents"`
	Runtimes           []v1alpha1.RuntimeConfig     `json:"runtimes"`
	PauseStrategy      *v1alpha1.PauseStrategy      `json:"pauseStrategy"`
	Checkpoint         *v1alpha1.CheckpointStrategy `json:"checkpoint"`
}

func (i *Infra) CreateTemplate(ctx context.Context, opts infra.CreateTemplateOptions) (infra.TemplateInfo, error) {
	scope, err := i.templateScopeLabels(opts.Namespace, opts.Name, "", opts.Definition.Labels)
	if err != nil {
		return infra.TemplateInfo{}, err
	}
	var workload podWorkload
	decoder := json.NewDecoder(bytes.NewReader(opts.Definition.PodWorkloadV1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&workload); err != nil {
		return infra.TemplateInfo{}, managererrors.WrapError(managererrors.ErrorBadRequest, err, "invalid template spec: %v", err)
	}
	if err := workload.validateCustomWorkload(); err != nil {
		return infra.TemplateInfo{}, err
	}

	// Reuse the name index, including unready groups. Concurrent reservations
	// that are not yet visible in the informer can still create another Version.
	current, err := i.ListTemplateBuilds(ctx, opts.Namespace, opts.Name)
	if err != nil {
		return infra.TemplateInfo{}, err
	}
	if len(current) != 0 {
		return infra.TemplateInfo{}, managererrors.NewError(managererrors.ErrorConflict, "template %q already exists", opts.Name)
	}
	version := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: opts.Namespace, Name: buildVersionPrefix + opts.BuildID, Labels: scope, Annotations: opts.Definition.Annotations},
		Spec:       workload.templateSpec(),
	}
	if err := i.Cache.GetClient().Create(ctx, version); err != nil {
		// A policy or RBAC denial is a terminal platform error, as for Sandbox creation.
		if apierrors.IsForbidden(err) {
			return infra.TemplateInfo{}, managererrors.WrapError(managererrors.ErrorInternal, err, "create template %q: %v", opts.Name, err)
		}
		return infra.TemplateInfo{}, templateError(err, "create template %q", opts.Name)
	}
	// Use the accepted object, without waiting for informer propagation.
	group := newBuildGroup(toTemplateBuild(ctx, version))
	return templateSummary(&group), nil
}

func (w *podWorkload) templateSpec() v1alpha1.SandboxTemplateSpec {
	names := make([]string, 0, len(w.Runtimes))
	for _, runtime := range w.Runtimes {
		names = append(names, runtime.Name)
	}
	// A workload never inherits the namespace's default service account token.
	w.AutomountServiceAccountToken = ptr.To(false)
	spec := v1alpha1.SandboxTemplateSpec{
		Backend:            v1alpha1.SandboxTemplateBackendKubernetes,
		Template:           &corev1.PodTemplateSpec{Spec: w.PodSpec},
		Runtimes:           templateRuntimeConfigs(names),
		PersistentContents: w.PersistentContents,
		PauseStrategy:      w.PauseStrategy,
		Checkpoint:         w.Checkpoint,
	}
	for _, claim := range w.VolumeClaimTemplates {
		spec.VolumeClaimTemplates = append(spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claim.Metadata.Name}, Spec: claim.Spec,
		})
	}
	return spec
}

// validateCustomWorkload enforces the Custom API's static workload and access
// restrictions. The SandboxTemplate webhook validates the Pod template on create.
func (w *podWorkload) validateCustomWorkload() error {
	const invalid = managererrors.ErrorBadRequest
	switch {
	case w.Checkpoint != nil && w.Checkpoint.Enable:
		return managererrors.NewError(invalid, "spec.checkpoint.enable is unsupported for static templates")
	case w.HostNetwork || w.HostPID || w.HostIPC:
		return managererrors.NewError(invalid, "spec must not use host namespaces")
	case w.ServiceAccountName != "" || w.DeprecatedServiceAccount != "" || ptr.Deref(w.AutomountServiceAccountToken, false):
		return managererrors.NewError(invalid, "spec must not request a service account or token")
	}
	for i, content := range w.PersistentContents {
		switch content {
		case v1alpha1.PersistentContentIp, v1alpha1.PersistentContentMemory, v1alpha1.PersistentContentFilesystem:
		default:
			return managererrors.NewError(invalid, "unsupported spec.persistentContents[%d] %q", i, content)
		}
	}
	for i, runtime := range w.Runtimes {
		if len(validation.IsDNS1123Subdomain(runtime.Name)) != 0 {
			return managererrors.NewError(invalid, "spec.runtimes[%d].name must be a valid DNS subdomain", i)
		}
	}
	for i, volume := range w.Volumes {
		if e := volume.Ephemeral; e != nil && e.VolumeClaimTemplate != nil {
			claim := e.VolumeClaimTemplate
			if key := templatebuild.ReservedMetadataKey(claim.Labels, claim.Annotations); key != "" {
				return managererrors.NewError(invalid, "spec.volumes[%d].ephemeral.volumeClaimTemplate.metadata contains reserved key %q", i, key)
			}
		}
		if volume.Projected != nil {
			for _, source := range volume.Projected.Sources {
				if source.ServiceAccountToken != nil {
					return managererrors.NewError(invalid, "spec.volumes.projected.serviceAccountToken is unsupported")
				}
			}
		}
		if volume.HostPath != nil {
			return managererrors.NewError(invalid, "spec.volumes.hostPath is unsupported")
		}
	}
	for _, containers := range [][]corev1.Container{w.Containers, w.InitContainers} {
		for _, c := range containers {
			// Admission allows image-free Drafts. Custom templates are submitted directly.
			if strings.TrimSpace(c.Image) == "" {
				return managererrors.NewError(invalid, "spec container %q requires an image", c.Name)
			}
			if sc := c.SecurityContext; sc != nil && ptr.Deref(sc.Privileged, false) {
				return managererrors.NewError(invalid, "spec container %q cannot be privileged", c.Name)
			}
		}
	}
	return nil
}

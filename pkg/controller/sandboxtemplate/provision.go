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
	"flag"
	"fmt"
	"maps"

	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/openkruise/agents/api/v1alpha1"
	template "github.com/openkruise/agents/pkg/sandboxtemplate"
)

// buildSandboxImage is the placeholder image a materialized Build Sandbox
// runs before submission. An empty value disables build sandbox materialization.
var buildSandboxImage string

// eventCreateBuildSandboxFailed is the Warning event reason for a failed
// build-sandbox materialization.
const eventCreateBuildSandboxFailed = "CreateBuildSandboxFailed"

func init() {
	flag.StringVar(&buildSandboxImage, "sandboxtemplate-placeholder-image", buildSandboxImage,
		"Placeholder image for template Build Sandboxes, by tag or digest; required for independent template builds")
}

// validateBuildSandboxImage rejects an unparsable image reference at
// controller setup instead of failing every materialized Build Sandbox at
// image pull time.
func validateBuildSandboxImage(image string) error {
	if image == "" {
		return nil
	}
	if _, err := reference.ParseNormalizedNamed(image); err != nil {
		return fmt.Errorf("parse --sandboxtemplate-placeholder-image: %w", err)
	}
	return nil
}

// ensureBuildSandbox reports whether the same-named Build Sandbox the upload
// and execution paths address by name is present, materializing it when it
// is missing. A Version with a recorded execution identity never gets its
// sandbox recreated: the identity means build state — uploaded files, step
// progress — lives in that sandbox, and a fresh sandbox would silently drop
// it.
func (r *Reconciler) ensureBuildSandbox(ctx context.Context, version *api.SandboxTemplate) (bool, error) {
	identity, err := parseExecutionIdentity(version.Annotations[executionIdentityAnnotation])
	if err != nil {
		return false, err
	}
	box := &api.Sandbox{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(version), box); err == nil {
		return true, nil
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}
	if identity.PodUID != "" || buildSandboxImage == "" || template.BusinessContainer(version.Spec.Template) == nil {
		return false, nil
	}
	if err := r.Create(ctx, buildSandboxFor(version)); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return true, nil
		}
		// The reconciler retries with backoff and the client's first symptom
		// is an upload-probe timeout, so the event carries the cause onto
		// the object for kubectl describe.
		r.Recorder.Eventf(version, corev1.EventTypeWarning, eventCreateBuildSandboxFailed, "Failed to create the build sandbox: %s", err)
		return false, fmt.Errorf("create build sandbox: %w", err)
	}
	logf.FromContext(ctx).Info("build sandbox created", "sandbox", client.ObjectKeyFromObject(version))
	return true, nil
}

// buildSandboxFor derives the Build Sandbox from the Version: the business
// container carries its reserved resource envelope, the placeholder image
// fills in for the workload before submission, and the /blobs volume holds
// the uploaded build context. Scope labels come from the Version minus the
// logical template name the Sandbox does not select on.
func buildSandboxFor(version *api.SandboxTemplate) *api.Sandbox {
	labels := maps.Clone(version.Labels)
	delete(labels, api.LabelTemplateName)
	container := *template.BusinessContainer(version.Spec.Template).DeepCopy()
	container.Image = buildSandboxImage
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "blobs", MountPath: "/blobs"})
	return &api.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       version.Namespace,
			Name:            version.Name,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(version, api.SandboxTemplateControllerKind)},
		},
		Spec: api.SandboxSpec{
			Runtimes: version.Spec.Runtimes,
			EmbeddedSandboxTemplate: api.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				AutomountServiceAccountToken: ptr.To(false),
				RestartPolicy:                corev1.RestartPolicyNever,
				Containers:                   []corev1.Container{container},
				Volumes:                      []corev1.Volume{{Name: "blobs", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			}}},
		},
	}
}

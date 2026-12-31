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

package sandboxset

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/pool"
)

// ensureTemplateRevision builds the effective SandboxTemplateSpec, computes its
// revision hash, and materialises it as a SandboxTemplate CR (for inline templates).
// Returns (revisionHash, templateName, error).
func (r *Reconciler) ensureTemplateRevision(ctx context.Context, sbs *agentsv1alpha1.SandboxSet) (string, string, error) {
	spec, err := r.buildSandboxTemplateSpec(ctx, sbs)
	if err != nil {
		return "", "", err
	}
	hash, err := pool.RevisionHash(spec)
	if err != nil {
		return "", "", err
	}
	name, err := r.ensureSandboxTemplate(ctx, sbs, spec, hash)
	if err != nil {
		return "", "", err
	}
	return hash, name, nil
}

// ensureSandboxTemplate saves the inline configuration as a "{sbs.Name}-{hash}" template.
// In templateRef mode, it returns the referenced name without creating a template.
func (r *Reconciler) ensureSandboxTemplate(ctx context.Context, sbs *agentsv1alpha1.SandboxSet, spec *agentsv1alpha1.SandboxTemplateSpec, hash string) (string, error) {
	if sbs.Spec.Template == nil && sbs.Spec.TemplateRef != nil {
		return sbs.Spec.TemplateRef.Name, nil
	}
	if sbs.Spec.Template == nil {
		return "", nil
	}
	name := fmt.Sprintf("%s-%s", sbs.Name, hash)
	sbt := &agentsv1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sbs.Namespace,
			Name:      name,
			Labels:    map[string]string{agentsv1alpha1.LabelSandboxPool: sbs.Name},
		},
		Spec: *spec.DeepCopy(),
	}
	if err := r.Create(ctx, sbt); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// TODO: Validate existing SandboxTemplate content on AlreadyExists
			// as part of the SandboxSet rolling-update optimization.
			return name, nil
		}
		return "", err
	}
	logf.FromContext(ctx).Info("created auto-materialised SandboxTemplate", "name", name, "revision", hash)
	return name, nil
}

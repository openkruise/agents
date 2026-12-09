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

package cache

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/discovery"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

// Index name constants
var (
	IndexSandboxPool            = "sandboxPool"
	IndexClaimedSandboxID       = "sandboxID"
	IndexUser                   = "user"
	IndexTemplateID             = "templateID"
	IndexCheckpointID           = "checkpointID"
	IndexVolumeName             = "volumeName"
	IndexTrafficPolicySandboxID = "trafficPolicySandboxID"

	trafficPolicyKind = agentsv1alpha1.GroupVersion.WithKind("TrafficPolicy")
)

// discoverGVK is indirected through a variable so tests can simulate an
// absent CRD without a live API server. Callers must ensure the generic
// client registry is initialized (client.NewRegistry) before relying on it.
var discoverGVK = discovery.DiscoverGVK

// IndexFunc defines a field index function for a specific resource type.
type IndexFunc struct {
	Obj       client.Object
	FieldName string
	Extract   func(obj client.Object) []string
	// OptionalGVK marks the index as optional: when set, registration is
	// skipped if the GVK is reliably absent from API server discovery (e.g.
	// the corresponding CRD is not installed).
	OptionalGVK schema.GroupVersionKind
}

// SandboxManagerTemplateIndex is registered only on the sandbox-manager's
// cache. The controller already registers it through RegisterFieldIndexes.
func SandboxManagerTemplateIndex() IndexFunc {
	return IndexFunc{
		Obj:       &agentsv1alpha1.SandboxTemplate{},
		FieldName: fieldindex.IndexNameForTemplateName,
		Extract:   fieldindex.TemplateNameIndexFunc,
	}
}

// BuildPoolKey uses a slash to keep build inventory separate from ordinary
// pool names. The caller scopes the lookup to the build namespace.
func BuildPoolKey(templateName, revision string) string {
	return templateName + "/" + revision
}

// GetIndexFuncs defines the shared indexes for AddIndexesToCache and NewTestCache.
func GetIndexFuncs() []IndexFunc {
	return []IndexFunc{
		{
			Obj:       &agentsv1alpha1.Sandbox{},
			FieldName: IndexSandboxPool,
			Extract: func(obj client.Object) []string {
				sbx, ok := obj.(*agentsv1alpha1.Sandbox)
				if !ok {
					return nil
				}
				state, _ := utils.GetSandboxState(sbx)
				if state == sandboxstate.Available ||
					(state == sandboxstate.Creating && sandboxobservation.ControlledBySandboxSet(sbx)) {
					tmpl := utils.GetTemplateFromSandbox(sbx)
					if tmpl != "" {
						name := sbx.Annotations[agentsv1alpha1.AnnotationTemplateName]
						revision := sbx.Labels[agentsv1alpha1.LabelTemplateHash]
						// StartupMode is not part of the revision. Deferred stock is only for pool claims.
						if name != "" && revision != "" && sbx.Spec.StartupMode != agentsv1alpha1.StartupModeDeferred {
							return []string{tmpl, BuildPoolKey(name, revision)}
						}
						return []string{tmpl}
					}
				}
				return nil
			},
		},
		{
			Obj:       &agentsv1alpha1.Sandbox{},
			FieldName: IndexClaimedSandboxID,
			Extract: func(obj client.Object) []string {
				sbx, ok := obj.(*agentsv1alpha1.Sandbox)
				if !ok {
					return nil
				}
				if sbx.Labels[agentsv1alpha1.LabelSandboxIsClaimed] == agentsv1alpha1.True {
					return []string{sandboxid.Resolve(sbx)}
				}
				return nil
			},
		},
		{
			Obj:       &agentsv1alpha1.Sandbox{},
			FieldName: IndexUser,
			Extract: func(obj client.Object) []string {
				sbx, ok := obj.(*agentsv1alpha1.Sandbox)
				if !ok {
					return nil
				}
				if user := sbx.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; user != "" {
					return []string{user}
				}
				return nil
			},
		},
		{
			Obj:       &agentsv1alpha1.SandboxSet{},
			FieldName: IndexTemplateID,
			Extract: func(obj client.Object) []string {
				sbs, ok := obj.(*agentsv1alpha1.SandboxSet)
				if !ok {
					return nil
				}
				return []string{sbs.Name}
			},
		},
		{
			Obj:       &agentsv1alpha1.Checkpoint{},
			FieldName: IndexCheckpointID,
			Extract: func(obj client.Object) []string {
				cp, ok := obj.(*agentsv1alpha1.Checkpoint)
				if !ok {
					return nil
				}
				if cp.Status.CheckpointId != "" {
					return []string{cp.Status.CheckpointId}
				}
				return nil
			},
		},
		{
			Obj:       &agentsv1alpha1.Checkpoint{},
			FieldName: IndexUser,
			Extract: func(obj client.Object) []string {
				cp, ok := obj.(*agentsv1alpha1.Checkpoint)
				if !ok {
					return nil
				}
				if user := cp.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; user != "" {
					return []string{user}
				}
				return nil
			},
		},
		{
			Obj:       &corev1.PersistentVolumeClaim{},
			FieldName: IndexUser,
			Extract: func(obj client.Object) []string {
				pvc, ok := obj.(*corev1.PersistentVolumeClaim)
				if !ok {
					return nil
				}
				// Only bound PVCs are volumes; pending claims must not be
				// listed or resolved.
				if pvc.Status.Phase != corev1.ClaimBound {
					return nil
				}
				if user := pvc.GetAnnotations()[agentsv1alpha1.AnnotationOwner]; user != "" {
					return []string{user}
				}
				return nil
			},
		},
		{
			Obj:       &corev1.PersistentVolumeClaim{},
			FieldName: IndexVolumeName,
			Extract: func(obj client.Object) []string {
				pvc, ok := obj.(*corev1.PersistentVolumeClaim)
				if !ok {
					return nil
				}
				if pvc.Status.Phase != corev1.ClaimBound {
					return nil
				}
				if pvc.Spec.VolumeName != "" {
					return []string{pvc.Spec.VolumeName}
				}
				return nil
			},
		},
		{
			Obj:         &agentsv1alpha1.TrafficPolicy{},
			FieldName:   IndexTrafficPolicySandboxID,
			OptionalGVK: trafficPolicyKind,
			Extract: func(obj client.Object) []string {
				tp, ok := obj.(*agentsv1alpha1.TrafficPolicy)
				if !ok {
					return nil
				}
				if sandboxID := tp.GetAnnotations()[agentsv1alpha1.AnnotationSandboxID]; sandboxID != "" {
					return []string{sandboxID}
				}
				return nil
			},
		},
	}
}

// AddIndexesToCache registers required field indexes on the controller-runtime cache.
// When sandboxOnly is true, only indexes for the Sandbox CR are registered;
// SandboxSet, Checkpoint, and PersistentVolumeClaim indexes are skipped.
// Indexes whose OptionalGVK is reliably absent from API server discovery (e.g. the
// corresponding CRD is not installed) are skipped instead of failing the startup.
func AddIndexesToCache(c ctrlcache.Cache, sandboxOnly bool) error {
	if c == nil {
		return nil
	}
	for _, idx := range GetIndexFuncs() {
		if sandboxOnly {
			if _, ok := idx.Obj.(*agentsv1alpha1.Sandbox); !ok {
				continue
			}
		}
		if !idx.OptionalGVK.Empty() && !discoverGVK(idx.OptionalGVK) {
			klog.InfoS("Skipping field index for absent CRD", "field", idx.FieldName, "gvk", idx.OptionalGVK.String())
			continue
		}
		if err := c.IndexField(context.Background(), idx.Obj, idx.FieldName, idx.Extract); err != nil {
			return err
		}
	}
	return nil
}

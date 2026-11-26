/*
Copyright 2026 The Kruise Authors.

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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

// recordingCache records IndexField calls; any other ctrlcache.Cache method
// falls through to the embedded nil interface and panics, which is the
// desired loud-failure behavior for paths the tests should not reach.
type recordingCache struct {
	ctrlcache.Cache
	fields []string
}

func (r *recordingCache) IndexField(_ context.Context, _ client.Object, field string, _ client.IndexerFunc) error {
	r.fields = append(r.fields, field)
	return nil
}

func TestGetIndexFuncs_OptionalGVK(t *testing.T) {
	for _, idx := range GetIndexFuncs() {
		_, isTrafficPolicy := idx.Obj.(*agentsv1alpha1.TrafficPolicy)
		wantGVK := schema.GroupVersionKind{}
		if isTrafficPolicy {
			wantGVK = trafficPolicyKind
		}
		if idx.OptionalGVK != wantGVK {
			t.Errorf("index %q OptionalGVK = %v, want %v", idx.FieldName, idx.OptionalGVK, wantGVK)
		}
	}
}

func TestAddIndexesToCache(t *testing.T) {
	allFields := make([]string, 0)
	for _, idx := range GetIndexFuncs() {
		allFields = append(allFields, idx.FieldName)
	}
	withoutTrafficPolicy := make([]string, 0, len(allFields)-1)
	for _, f := range allFields {
		if f != IndexTrafficPolicySandboxID {
			withoutTrafficPolicy = append(withoutTrafficPolicy, f)
		}
	}

	tests := []struct {
		name        string
		absent      bool
		sandboxOnly bool
		wantFields  []string
	}{
		{
			name:       "TrafficPolicy CRD present registers every index",
			absent:     false,
			wantFields: allFields,
		},
		{
			name:       "TrafficPolicy CRD absent skips its index",
			absent:     true,
			wantFields: withoutTrafficPolicy,
		},
		{
			name:        "sandboxOnly registers only Sandbox indexes",
			sandboxOnly: true,
			wantFields:  []string{IndexSandboxPool, IndexClaimedSandboxID, IndexUser},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := discoverGVK
			discoverGVK = func(gvk schema.GroupVersionKind) bool {
				return !(tt.absent && gvk == trafficPolicyKind)
			}
			t.Cleanup(func() { discoverGVK = old })

			c := &recordingCache{}
			if err := AddIndexesToCache(c, tt.sandboxOnly); err != nil {
				t.Fatalf("AddIndexesToCache() error = %v", err)
			}
			if slices.Contains(c.fields, fieldindex.IndexNameForTemplateName) {
				t.Error("shared cache must leave the template name index to the controller's RegisterFieldIndexes")
			}
			if len(c.fields) != len(tt.wantFields) {
				t.Fatalf("registered fields = %v, want %v", c.fields, tt.wantFields)
			}
			for _, want := range tt.wantFields {
				if !slices.Contains(c.fields, want) {
					t.Errorf("registered fields = %v, missing %q", c.fields, want)
				}
			}
		})
	}
}

func TestAddIndexesToCache_NilCache(t *testing.T) {
	if err := AddIndexesToCache(nil, false); err != nil {
		t.Errorf("AddIndexesToCache(nil) error = %v, want nil", err)
	}
}

func TestPVCIndexExtractors(t *testing.T) {
	extract := func(field string, obj client.Object) []string {
		for _, idx := range GetIndexFuncs() {
			if _, ok := idx.Obj.(*corev1.PersistentVolumeClaim); ok && idx.FieldName == field {
				return idx.Extract(obj)
			}
		}
		t.Fatalf("no PVC index for field %q", field)
		return nil
	}
	pvc := func(phase corev1.PersistentVolumeClaimPhase, owner, volumeName string) *corev1.PersistentVolumeClaim {
		p := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "vol", Namespace: "sandbox-system"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: volumeName},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
		}
		if owner != "" {
			p.Annotations = map[string]string{agentsv1alpha1.AnnotationOwner: owner}
		}
		return p
	}

	tests := []struct {
		name       string
		field      string
		obj        client.Object
		wantValues []string
	}{
		{
			name:       "bound PVC with owner is user-indexed",
			field:      IndexUser,
			obj:        pvc(corev1.ClaimBound, "user-1", "pv-1"),
			wantValues: []string{"user-1"},
		},
		{
			name:  "pending PVC with owner is not user-indexed",
			field: IndexUser,
			obj:   pvc(corev1.ClaimPending, "user-1", "pv-1"),
		},
		{
			name:  "bound PVC without owner is not user-indexed",
			field: IndexUser,
			obj:   pvc(corev1.ClaimBound, "", "pv-1"),
		},
		{
			name:       "bound PVC with volume name is volume-name-indexed",
			field:      IndexVolumeName,
			obj:        pvc(corev1.ClaimBound, "user-1", "pv-1"),
			wantValues: []string{"pv-1"},
		},
		{
			name:  "pending PVC with volume name is not volume-name-indexed",
			field: IndexVolumeName,
			obj:   pvc(corev1.ClaimPending, "user-1", "pv-1"),
		},
		{
			name:  "bound PVC without volume name is not volume-name-indexed",
			field: IndexVolumeName,
			obj:   pvc(corev1.ClaimBound, "user-1", ""),
		},
		{
			name:  "lost PVC is not indexed",
			field: IndexVolumeName,
			obj:   pvc(corev1.ClaimLost, "user-1", "pv-1"),
		},
		{
			name:  "non-PVC object is not indexed",
			field: IndexUser,
			obj:   &agentsv1alpha1.Sandbox{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extract(tt.field, tt.obj)
			if len(got) != len(tt.wantValues) {
				t.Fatalf("Extract() = %v, want %v", got, tt.wantValues)
			}
			for i := range got {
				if got[i] != tt.wantValues[i] {
					t.Errorf("Extract()[%d] = %q, want %q", i, got[i], tt.wantValues[i])
				}
			}
		})
	}
}

func TestIndexSandboxPool_Keys(t *testing.T) {
	var sandboxPool func(client.Object) []string
	for _, idx := range GetIndexFuncs() {
		if idx.FieldName == IndexSandboxPool {
			sandboxPool = idx.Extract
			break
		}
	}
	if sandboxPool == nil {
		t.Fatal("sandboxPool index not registered")
	}

	sbsRef := metav1.OwnerReference{
		APIVersion: agentsv1alpha1.SandboxSetControllerKind.GroupVersion().String(),
		Kind:       agentsv1alpha1.SandboxSetControllerKind.Kind,
		Controller: ptr.To(true),
	}
	newSandbox := func(labels map[string]string) *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "sbx",
				Namespace:       "default",
				Labels:          labels,
				OwnerReferences: []metav1.OwnerReference{sbsRef},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
			},
		}
	}

	tests := []struct {
		name   string
		labels map[string]string
		want   []string
	}{
		{
			name: "templateRef pool indexes by pool name instead of referenced template",
			labels: map[string]string{
				agentsv1alpha1.LabelSandboxPool:     "pool-a",
				agentsv1alpha1.LabelSandboxTemplate: "shared-template",
			},
			want: []string{"pool-a"},
		},
		{
			name:   "sandbox without pool label falls back to template label",
			labels: map[string]string{agentsv1alpha1.LabelSandboxTemplate: "shared-template"},
			want:   []string{"shared-template"},
		},
		{
			name:   "sandbox without template label still indexes by pool name",
			labels: map[string]string{agentsv1alpha1.LabelSandboxPool: "pool-b"},
			want:   []string{"pool-b"},
		},
		{
			name:   "sandbox without pool identity is not indexed",
			labels: map[string]string{},
			want:   nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sandboxPool(newSandbox(tt.labels))
			if len(got) != len(tt.want) {
				t.Fatalf("extract = %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("extract = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestBuildCacheConfig_SkipsTrafficPolicyWhenCRDAbsent(t *testing.T) {
	tests := []struct {
		name              string
		absent            bool
		wantTrafficPolicy bool
	}{
		{
			name:              "TrafficPolicy CRD present keeps informer config",
			absent:            false,
			wantTrafficPolicy: true,
		},
		{
			name:              "TrafficPolicy CRD absent skips informer config",
			absent:            true,
			wantTrafficPolicy: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := discoverGVK
			discoverGVK = func(gvk schema.GroupVersionKind) bool {
				return !(tt.absent && gvk == trafficPolicyKind)
			}
			t.Cleanup(func() { discoverGVK = old })

			byObject, err := BuildCacheConfig(CacheScope{})
			if err != nil {
				t.Fatalf("BuildCacheConfig() error = %v", err)
			}
			var ok bool
			for obj := range byObject {
				if _, isTrafficPolicy := obj.(*agentsv1alpha1.TrafficPolicy); isTrafficPolicy {
					ok = true
					break
				}
			}
			if ok != tt.wantTrafficPolicy {
				t.Errorf("TrafficPolicy in byObject = %v, want %v", ok, tt.wantTrafficPolicy)
			}
		})
	}
}

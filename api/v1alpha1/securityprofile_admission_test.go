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

package v1alpha1_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// This test installs only the two profile CRDs in a private API server. It
// checks real CRD admission (including CEL cost limits), creates and updates;
// it never uses an existing cluster or runs a data-plane controller.
func TestSecurityProfileProxyAdmission(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; real APIserver admission was not tested")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			"../../config/crd/bases/agents.kruise.io_securityprofiles.yaml",
			"../../config/crd/bases/agents.kruise.io_globalsecurityprofiles.yaml",
		},
		ErrorIfCRDPathMissing: true,
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop private APIserver: %v", err)
		}
	})
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("install CRDs in private APIserver: %v", err)
	}
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-admission-"}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"SecurityProfile", "GlobalSecurityProfile"} {
		t.Run(kind, func(t *testing.T) {
			for _, tt := range securityProfileProxyCases() {
				t.Run(tt.name, func(t *testing.T) {
					obj := &unstructured.Unstructured{Object: map[string]interface{}{
						"apiVersion": "agents.kruise.io/v1alpha1", "kind": kind,
						"spec": map[string]interface{}{
							"selector": map[string]interface{}{},
							"audit":    []interface{}{map[string]interface{}{"name": "log", "webhook": map[string]interface{}{"url": "https://audit.example"}}},
						},
					}}
					obj.SetGenerateName("proxy-")
					if kind == "SecurityProfile" {
						obj.SetNamespace(ns.Name)
					}
					var actions, match interface{}
					if err := json.Unmarshal([]byte(tt.actions), &actions); err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal([]byte(tt.match), &match); err != nil {
						t.Fatal(err)
					}
					rules := []interface{}{map[string]interface{}{"name": "test", "match": match, "actions": actions}}
					if err := unstructured.SetNestedSlice(obj.Object, rules, "spec", "rules"); err != nil {
						t.Fatal(err)
					}
					err := c.Create(ctx, obj)
					if tt.wantError {
						if !apierrors.IsInvalid(err) {
							t.Fatalf("create error = %v, want Invalid", err)
						}
					} else if err != nil {
						t.Fatalf("create: %v", err)
					}
					// Begin with an accepted profile and apply the same candidate
					// on update, so update validation cannot lag behind create.
					baseline := &unstructured.Unstructured{Object: map[string]interface{}{
						"apiVersion": "agents.kruise.io/v1alpha1", "kind": kind,
						"spec": map[string]interface{}{
							"selector": map[string]interface{}{},
							"audit":    []interface{}{map[string]interface{}{"name": "log", "webhook": map[string]interface{}{"url": "https://audit.example"}}},
						},
					}}
					baseline.SetGenerateName("update-")
					baseline.SetNamespace(obj.GetNamespace())
					if err := c.Create(ctx, baseline); err != nil {
						t.Fatal(err)
					}
					if err := unstructured.SetNestedSlice(baseline.Object, rules, "spec", "rules"); err != nil {
						t.Fatal(err)
					}
					err = c.Update(ctx, baseline)
					if tt.wantError {
						if !apierrors.IsInvalid(err) {
							t.Fatalf("update error = %v, want Invalid", err)
						}
					} else if err != nil {
						t.Fatalf("update: %v", err)
					}
				})
			}
		})
	}
}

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
	"os"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func loadCheckpointCRD(t *testing.T) *apiextensions.CustomResourceDefinition {
	t.Helper()
	data, err := os.ReadFile("../../config/crd/bases/agents.kruise.io_checkpoints.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var external apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(data, &external); err != nil {
		t.Fatal(err)
	}
	var crd apiextensions.CustomResourceDefinition
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&external, &crd, nil); err != nil {
		t.Fatal(err)
	}
	crd.Status.StoredVersions = []string{"v1alpha1"}
	return &crd
}

// checkpointLocationSchema returns the schema of status.checkpointLocation, the
// discriminated union the CEL rules guard.
func checkpointLocationSchema(t *testing.T, crd *apiextensions.CustomResourceDefinition) *apiextensions.JSONSchemaProps {
	t.Helper()
	if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), crd); len(errs) != 0 {
		t.Fatalf("CRD admission: %v", errs)
	}
	root := crd.Spec.Validation.OpenAPIV3Schema
	status, ok := root.Properties["status"]
	if !ok {
		t.Fatal("status is missing from the Checkpoint schema")
	}
	loc, ok := status.Properties["checkpointLocation"]
	if !ok {
		t.Fatal("status.checkpointLocation is missing")
	}
	return &loc
}

func TestCheckpointLocationUnionSchema(t *testing.T) {
	if agentsv1alpha1.CheckpointSourceTypeNodeLocal != "NodeLocal" {
		t.Fatalf("node-local discriminator wire value = %q", agentsv1alpha1.CheckpointSourceTypeNodeLocal)
	}
	if agentsv1alpha1.CheckpointSourceTypeRemote != "Remote" {
		t.Fatalf("remote discriminator wire value = %q", agentsv1alpha1.CheckpointSourceTypeRemote)
	}
	loc := checkpointLocationSchema(t, loadCheckpointCRD(t))

	for _, name := range []string{"type", "remote", "nodeLocal"} {
		if _, ok := loc.Properties[name]; !ok {
			t.Fatalf("union member %q is missing", name)
		}
	}
	enum := loc.Properties["type"].Enum
	if len(enum) != 2 || enum[0] != "Remote" || enum[1] != "NodeLocal" {
		t.Fatalf("type enum = %v, want [Remote NodeLocal]", enum)
	}

	// The node lives at status.nodeName, not inside the member, so the member
	// carries only a relative path.
	nodeLocal := loc.Properties["nodeLocal"]
	if len(nodeLocal.Properties) != 1 {
		t.Fatalf("nodeLocal properties = %v, want only path", nodeLocal.Properties)
	}
	if len(nodeLocal.Required) != 1 || nodeLocal.Required[0] != "path" {
		t.Fatalf("nodeLocal required = %v, want [path]", nodeLocal.Required)
	}
	path := nodeLocal.Properties["path"]
	if path.MinLength == nil || *path.MinLength != 1 {
		t.Fatalf("nodeLocal.path minLength = %v, want 1", path.MinLength)
	}
	status := loadCheckpointCRD(t).Spec.Validation.OpenAPIV3Schema.Properties["status"]
	if _, ok := status.Properties["nodeName"]; !ok {
		t.Fatal("status.nodeName is missing; the node must be recorded outside the union member")
	}

	// The union is only fully validated when both directions are present for
	// both members: "set when its type" and "absent otherwise".
	want := map[string]bool{
		"self.type != 'Remote' || has(self.remote)":        false,
		"self.type != 'NodeLocal' || has(self.nodeLocal)":  false,
		"self.type == 'Remote' || !has(self.remote)":       false,
		"self.type == 'NodeLocal' || !has(self.nodeLocal)": false,
	}
	for _, r := range loc.XValidations {
		if _, ok := want[r.Rule]; ok {
			want[r.Rule] = true
		}
	}
	for rule, seen := range want {
		if !seen {
			t.Fatalf("union rule missing from the CRD: %s", rule)
		}
	}
}

// location wraps a union value the way the API server sees it: the rules live on
// status.checkpointLocation, not on the root object.
func location(loc map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"status": map[string]interface{}{"checkpointLocation": loc}}
}

func TestCheckpointLocationCELRules(t *testing.T) {
	crd := loadCheckpointCRD(t)
	loc := checkpointLocationSchema(t, crd)
	structural, err := schema.NewStructural(loc)
	if err != nil {
		t.Fatal(err)
	}
	validator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	if validator == nil {
		t.Fatal("checkpointLocation carries no CEL rules")
	}

	nodeLocal := map[string]interface{}{"path": "cp-1"}
	remote := map[string]interface{}{"endpoint": "nas-1", "path": "cp-1"}

	tests := []struct {
		name    string
		obj     map[string]interface{}
		wantErr string
	}{
		{name: "NodeLocal with nodeLocal passes", obj: location(map[string]interface{}{"type": "NodeLocal", "nodeLocal": nodeLocal})},
		{name: "Remote with remote passes", obj: location(map[string]interface{}{"type": "Remote", "remote": remote})},
		{
			name:    "NodeLocal without nodeLocal rejected",
			obj:     location(map[string]interface{}{"type": "NodeLocal"}),
			wantErr: "nodeLocal must be set when type is NodeLocal",
		},
		{
			name:    "Remote without remote rejected",
			obj:     location(map[string]interface{}{"type": "Remote"}),
			wantErr: "remote must be set when type is Remote",
		},
		{
			name:    "NodeLocal carrying remote rejected",
			obj:     location(map[string]interface{}{"type": "NodeLocal", "nodeLocal": nodeLocal, "remote": remote}),
			wantErr: "remote may only be set when type is Remote",
		},
		{
			name:    "Remote carrying nodeLocal rejected",
			obj:     location(map[string]interface{}{"type": "Remote", "remote": remote, "nodeLocal": nodeLocal}),
			wantErr: "nodeLocal may only be set when type is NodeLocal",
		},
		{
			name:    "NodeLocal with only remote rejected",
			obj:     location(map[string]interface{}{"type": "NodeLocal", "remote": remote}),
			wantErr: "nodeLocal must be set when type is NodeLocal",
		},
		{
			name:    "Remote with only nodeLocal rejected",
			obj:     location(map[string]interface{}{"type": "Remote", "nodeLocal": nodeLocal}),
			wantErr: "remote must be set when type is Remote",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs, _ := validator.Validate(context.Background(), field.NewPath("status", "checkpointLocation"), structural, tt.obj["status"].(map[string]interface{})["checkpointLocation"], nil, celconfig.RuntimeCELCostBudget)
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected validation errors: %v", errs)
				}
				return
			}
			if len(errs) == 0 {
				t.Fatalf("expected error containing %q, got none", tt.wantErr)
			}
			for _, e := range errs {
				if strings.Contains(e.Error(), tt.wantErr) {
					return
				}
			}
			t.Fatalf("validation errors %v do not contain %q", errs, tt.wantErr)
		})
	}
}

func TestCheckpointLocationStructuralValidation(t *testing.T) {
	loc := checkpointLocationSchema(t, loadCheckpointCRD(t))
	validator, _, err := validation.NewSchemaValidator(loc)
	if err != nil {
		t.Fatal(err)
	}
	nodeLocal := func(v map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"type": "NodeLocal", "nodeLocal": v}
	}

	tests := []struct {
		name    string
		obj     map[string]interface{}
		wantErr string
	}{
		{name: "unknown discriminator rejected", obj: map[string]interface{}{"type": "Local"}, wantErr: "Unsupported value"},
		{name: "empty path rejected", obj: nodeLocal(map[string]interface{}{"path": ""}), wantErr: "at least 1 chars long"},
		{name: "missing path rejected", obj: nodeLocal(map[string]interface{}{}), wantErr: "Required value"},
		{name: "well-formed nodeLocal passes", obj: nodeLocal(map[string]interface{}{"path": "cp-1"})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validation.ValidateCustomResource(field.NewPath("status", "checkpointLocation"), tt.obj, validator)
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) == 0 {
				t.Fatalf("expected error containing %q, got none", tt.wantErr)
			}
			for _, e := range errs {
				if strings.Contains(e.Error(), tt.wantErr) {
					return
				}
			}
			t.Fatalf("errors %v do not contain %q", errs, tt.wantErr)
		})
	}
}

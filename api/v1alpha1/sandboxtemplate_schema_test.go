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
	"reflect"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func loadTemplateCRD(t *testing.T, resource string) (*apiextensionsv1.CustomResourceDefinition, *apiextensions.CustomResourceDefinition) {
	t.Helper()
	data, err := os.ReadFile("../../config/crd/bases/agents.kruise.io_" + resource + ".yaml")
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
	return &external, &crd
}

func TestSandboxTemplatePresenceCRDSchema(t *testing.T) {
	podTemplate := map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": "test"}},
		"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{"name": "app", "image": "test:v1"}},
		},
	}
	for _, resource := range []struct {
		name             string
		templateRequired bool
	}{
		{name: "sandboxes", templateRequired: true},
		{name: "sandboxsets"},
	} {
		t.Run(resource.name, func(t *testing.T) {
			_, crd := loadTemplateCRD(t, resource.name)
			if errs := crdvalidation.ValidateCustomResourceDefinition(t.Context(), crd); len(errs) != 0 {
				t.Fatalf("CRD admission: %v", errs)
			}
			root := crd.Spec.Validation.OpenAPIV3Schema
			templateSchema := root.Properties["spec"].Properties["template"]
			if templateSchema.Type != "object" || templateSchema.XPreserveUnknownFields == nil || !*templateSchema.XPreserveUnknownFields {
				t.Fatal("template must remain an object with preserved unknown fields")
			}
			structural, err := schema.NewStructural(root)
			if err != nil {
				t.Fatal(err)
			}
			openapi, _, err := validation.NewSchemaValidator(root)
			if err != nil {
				t.Fatal(err)
			}
			celValidator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
			if celValidator == nil {
				t.Fatal("CRD carries no CEL rules")
			}

			for _, tt := range []struct {
				name        string
				spec        map[string]interface{}
				update      bool
				hasTemplate bool
			}{
				{name: "inline template passes", spec: map[string]interface{}{"template": podTemplate}, hasTemplate: true},
				{name: "inline template update passes", spec: map[string]interface{}{"template": podTemplate}, update: true, hasTemplate: true},
				{name: "empty template object only checks presence", spec: map[string]interface{}{"template": map[string]interface{}{}}, hasTemplate: true},
				{name: "missing template", spec: map[string]interface{}{}},
				{name: "null template", spec: map[string]interface{}{"template": nil}},
				{name: "templateRef without inline template", spec: map[string]interface{}{"templateRef": map[string]interface{}{"name": "base-template"}}},
				{name: "remove template on update", spec: map[string]interface{}{}, update: true},
				{name: "set null template on update", spec: map[string]interface{}{"template": nil}, update: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					spec := runtime.DeepCopyJSON(tt.spec)
					if resource.name == "sandboxsets" {
						spec["replicas"] = int64(1)
					}
					obj := map[string]interface{}{"spec": spec}
					var oldObj interface{}
					if tt.update {
						oldSpec := runtime.DeepCopyJSON(spec)
						oldSpec["template"] = runtime.DeepCopyJSON(podTemplate)
						old := map[string]interface{}{"spec": oldSpec}
						defaulting.Default(old, structural)
						oldObj = old
					}
					// Match the API server's null pruning, defaulting, and field pruning sequence.
					defaulting.PruneNonNullableNullsWithoutDefaults(obj, structural)
					defaulting.Default(obj, structural)
					pruning.Prune(obj, structural, true)
					errs := validation.ValidateCustomResource(field.NewPath(""), obj, openapi)
					celErrs, _ := celValidator.Validate(t.Context(), field.NewPath(""), structural, obj, oldObj, celconfig.RuntimeCELCostBudget)
					errs = append(errs, celErrs...)
					wantInvalid := resource.templateRequired && !tt.hasTemplate
					if (len(errs) > 0) != wantInvalid {
						t.Fatalf("invalid=%v want=%v: %v", len(errs) > 0, wantInvalid, errs)
					}
					if wantInvalid && !strings.Contains(errs.ToAggregate().Error(), "spec.template is required") {
						t.Fatalf("expected template presence validation, got: %v", errs)
					}
					if tt.hasTemplate && !reflect.DeepEqual(tt.spec["template"], spec["template"]) {
						t.Fatalf("template content was changed by schema processing: %v", spec["template"])
					}
					if ref, ok := tt.spec["templateRef"]; ok && resource.name == "sandboxsets" && !reflect.DeepEqual(ref, spec["templateRef"]) {
						t.Fatalf("SandboxSet templateRef was not preserved: %v", spec["templateRef"])
					}
				})
			}
		})
	}
}

func TestSandboxTemplateBuildLabelDeepCopy(t *testing.T) {
	version := &agentsv1alpha1.SandboxTemplate{}
	version.Labels = map[string]string{agentsv1alpha1.LabelTemplateName: "python-agent"}
	copied := version.DeepCopy()
	copied.Labels[agentsv1alpha1.LabelTemplateName] = "another-template"
	if version.Labels[agentsv1alpha1.LabelTemplateName] != "python-agent" {
		t.Fatal("copy changed the original template name")
	}
}

func TestSandboxTemplateCRDSchema(t *testing.T) {
	if agentsv1alpha1.SandboxTemplateBackendKubernetes != "k8s" {
		t.Fatalf("kubernetes backend wire value = %q", agentsv1alpha1.SandboxTemplateBackendKubernetes)
	}
	if agentsv1alpha1.SandboxTemplateBackendSubstrate != "substrate" {
		t.Fatalf("substrate backend wire value = %q", agentsv1alpha1.SandboxTemplateBackendSubstrate)
	}
	external, crd := loadTemplateCRD(t, "sandboxtemplates")
	if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), crd); len(errs) != 0 {
		t.Fatalf("CRD admission: %v", errs)
	}

	version := external.Spec.Versions[0]
	if version.Subresources == nil || version.Subresources.Status == nil {
		t.Fatal("status subresource is missing")
	}

	root := crd.Spec.Validation.OpenAPIV3Schema
	spec := root.Properties["spec"]
	backend, ok := spec.Properties["backend"]
	if !ok {
		t.Fatal("spec.backend is missing")
	}
	if len(backend.Enum) != 1 || backend.Enum[0] != "k8s" {
		t.Fatalf("backend enum = %#v, want only k8s", backend.Enum)
	}
	buildOptions, ok := spec.Properties["buildOptions"]
	if !ok {
		t.Fatal("spec.buildOptions is missing")
	}
	for _, name := range []string{"steps", "startCommand", "readyCommand"} {
		if _, ok := buildOptions.Properties[name]; !ok {
			t.Errorf("spec.buildOptions.%s is missing", name)
		}
	}
	for _, name := range []string{"checkpoint", "artifactsAcceleration"} {
		if _, ok := spec.Properties[name]; !ok {
			t.Errorf("spec.%s is missing", name)
		}
	}
	steps := buildOptions.Properties["steps"]
	cwd := steps.Items.Schema.Properties["command"].Properties["cwd"]
	if len(cwd.XValidations) != 1 || cwd.XValidations[0].Rule != "self == '' || self.startsWith('/')" {
		t.Fatalf("cwd absolute-path validation = %#v", cwd.XValidations)
	}

	for _, name := range []string{"templateBuildOptions", "imageCache", "businessProcess", "runCommands"} {
		if _, ok := spec.Properties[name]; ok {
			t.Errorf("legacy spec.%s must not be exposed", name)
		}
		if _, ok := buildOptions.Properties[name]; ok {
			t.Errorf("legacy spec.buildOptions.%s must not be exposed", name)
		}
	}
	if _, ok := buildOptions.Properties["fromTemplate"]; ok {
		t.Error("legacy spec.buildOptions.fromTemplate must not be exposed")
	}

	startup := spec.Properties["startupMode"]
	if len(startup.Enum) != 2 || startup.Enum[0] != "Immediate" || startup.Enum[1] != "Deferred" {
		t.Fatalf("startup mode contract changed: %#v", startup.Enum)
	}
	status := root.Properties["status"]
	for _, name := range []string{"observedGeneration", "phase", "artifacts", "conditions"} {
		if _, ok := status.Properties[name]; !ok {
			t.Errorf("status.%s is missing", name)
		}
	}
	artifact := status.Properties["artifacts"].Items.Schema
	if _, ok := artifact.Properties["value"]; !ok {
		t.Fatal("artifact backend value is missing")
	}
	valueRequired := false
	for _, name := range artifact.Required {
		valueRequired = valueRequired || name == "value"
	}
	if !valueRequired {
		t.Fatal("artifact backend value must remain required")
	}
	for _, name := range []string{"artifactRef", "message", "startTime", "readyTime"} {
		if _, ok := status.Properties[name]; ok {
			t.Errorf("legacy status.%s must not be exposed", name)
		}
	}

	structural, err := schema.NewStructural(root)
	if err != nil {
		t.Fatal(err)
	}
	obj := map[string]interface{}{
		"apiVersion": "agents.kruise.io/v1alpha1",
		"kind":       "SandboxTemplate",
		"metadata":   map[string]interface{}{"name": "python-agent"},
		"spec":       map[string]interface{}{},
	}
	defaulting.Default(obj, structural)
	got := obj["spec"].(map[string]interface{})["backend"]
	if got != "k8s" {
		t.Fatalf("default backend = %v, want k8s", got)
	}
}

func TestSandboxTemplateCRDCELRules(t *testing.T) {
	_, crd := loadTemplateCRD(t, "sandboxtemplates")
	structural, err := schema.NewStructural(crd.Spec.Validation.OpenAPIV3Schema)
	if err != nil {
		t.Fatal(err)
	}
	validator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	if validator == nil {
		t.Fatal("CRD carries no CEL rules")
	}

	command := map[string]interface{}{"command": "echo hi"}
	resource := func(spec map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"spec": spec}
	}
	buildOnly := func(buildOptions map[string]interface{}) map[string]interface{} {
		return resource(map[string]interface{}{"buildOptions": buildOptions})
	}

	tests := []struct {
		name    string
		obj     map[string]interface{}
		oldObj  map[string]interface{}
		wantErr string
	}{
		{name: "empty buildOptions passes", obj: buildOnly(map[string]interface{}{})},
		{name: "empty steps passes", obj: buildOnly(map[string]interface{}{"steps": []interface{}{}})},
		{name: "steps pass", obj: buildOnly(map[string]interface{}{"steps": []interface{}{map[string]interface{}{"command": command}}})},
		{name: "COPY passes with explicit zero mode", obj: buildOnly(map[string]interface{}{"steps": []interface{}{map[string]interface{}{"copy": map[string]interface{}{"src": "app", "dest": "/app", "mode": int64(0)}}}})},
		{name: "empty step rejected", obj: buildOnly(map[string]interface{}{"steps": []interface{}{map[string]interface{}{}}}), wantErr: "exactly one of command or copy"},
		{name: "both step variants rejected", obj: buildOnly(map[string]interface{}{"steps": []interface{}{map[string]interface{}{"command": command, "copy": map[string]interface{}{"src": "app", "dest": "/app"}}}}), wantErr: "exactly one of command or copy"},
		{name: "startCommand passes", obj: buildOnly(map[string]interface{}{"startCommand": command})},
		{
			name:    "backend change on update is rejected",
			obj:     resource(map[string]interface{}{"backend": "substrate"}),
			oldObj:  resource(map[string]interface{}{"backend": "k8s"}),
			wantErr: "backend is immutable",
		},
		{name: "unchanged backend on update passes", obj: resource(map[string]interface{}{"backend": "k8s"}), oldObj: resource(map[string]interface{}{"backend": "k8s"})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs, _ := validator.Validate(context.Background(), field.NewPath(""), structural, tt.obj, tt.oldObj, celconfig.RuntimeCELCostBudget)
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

func TestInstallerPatchVersionSchema(t *testing.T) {
	tests := []struct {
		name         string
		version      string
		omitVersion  bool
		strategy     string
		oldVersion   string
		wantError    bool
		wantOpsError bool
	}{
		{name: "missing version", omitVersion: true, wantError: true},
		{name: "empty version", wantError: true},
		{name: "payload version", version: "1.4.0"},
		{name: "single character", version: "1"},
		{name: "label punctuation", version: "V1.4.0_rc-1"},
		{name: "63 characters", version: strings.Repeat("v", 63)},
		{name: "64 characters", version: strings.Repeat("v", 64), wantError: true},
		{name: "leading punctuation", version: "-v1", wantError: true},
		{name: "trailing punctuation", version: "v1.", wantError: true},
		{name: "build separator", version: "1.4.0+build", wantError: true},
		{name: "slash", version: "release/v1", wantError: true},
		{name: "space", version: "release v1", wantError: true},
		{name: "non-ASCII", version: "v1-é", wantError: true},
		{name: "Recreate without version", strategy: "Recreate", omitVersion: true},
		{name: "CheckpointRestore without version", strategy: "CheckpointRestore", omitVersion: true},
		{name: "unchanged version", version: "1.4.0", oldVersion: "1.4.0"},
		{name: "new attempt", version: "1.4.0", oldVersion: "1.3.0", wantOpsError: true},
		{name: "removed version", omitVersion: true, oldVersion: "1.3.0", wantError: true},
	}
	for kind, policyField := range map[string]string{"sandboxes": "upgradePolicy", "sandboxupdateops": "updateStrategy"} {
		t.Run(kind, func(t *testing.T) {
			data, err := os.ReadFile("../../config/crd/bases/agents.kruise.io_" + kind + ".yaml")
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
			if errs := crdvalidation.ValidateCustomResourceDefinition(t.Context(), &crd); len(errs) != 0 {
				t.Fatalf("CRD admission: %v", errs)
			}
			policySchema := crd.Spec.Validation.OpenAPIV3Schema.Properties["spec"].Properties[policyField]
			validator, _, err := validation.NewSchemaValidator(&policySchema)
			if err != nil {
				t.Fatal(err)
			}
			structural, err := schema.NewStructural(&policySchema)
			if err != nil {
				t.Fatal(err)
			}
			celValidator := cel.NewValidator(structural, false, celconfig.PerCallLimit)
			if celValidator == nil {
				t.Fatal("installer version CEL validation is missing")
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					strategy := tt.strategy
					if strategy == "" {
						strategy = "InstallerUpdate"
					}
					obj := map[string]interface{}{"type": strategy}
					if !tt.omitVersion {
						obj["patchVersion"] = tt.version
					}
					var oldObj interface{}
					if tt.oldVersion != "" {
						oldObj = map[string]interface{}{"type": strategy, "patchVersion": tt.oldVersion}
					}
					path := field.NewPath("spec", policyField)
					errs := validation.ValidateCustomResource(path, obj, validator)
					celErrs, _ := celValidator.Validate(t.Context(), path, structural, obj, oldObj, celconfig.RuntimeCELCostBudget)
					errs = append(errs, celErrs...)
					wantError := tt.wantError || (kind == "sandboxupdateops" && tt.wantOpsError)
					if (len(errs) > 0) != wantError {
						t.Fatalf("validation errors = %v, wantError = %v", errs, wantError)
					}
				})
			}
		})
	}
}

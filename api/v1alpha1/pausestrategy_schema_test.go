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
	"os"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"
)

// TestPauseStrategyStopStrategySchema checks the pause grace period bounds on
// every CRD that embeds PauseStrategy. Neither stopStrategy nor the field has
// a schema default: an unset value must stay unset, so existing objects keep
// their revision hashes and the controller applies its 5 second fallback.
func TestPauseStrategyStopStrategySchema(t *testing.T) {
	const gracePeriodPath = "spec.pauseStrategy.stopStrategy.gracePeriodSeconds"
	stopStrategy := func(stop map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"spec": map[string]interface{}{
			"pauseStrategy": map[string]interface{}{"stopStrategy": stop},
		}}
	}

	for _, crdFile := range []string{
		"agents.kruise.io_sandboxes.yaml",
		"agents.kruise.io_sandboxsets.yaml",
		"agents.kruise.io_sandboxtemplates.yaml",
		"agents.kruise.io_sessionservices.yaml",
	} {
		t.Run(crdFile, func(t *testing.T) {
			data, err := os.ReadFile("../../config/crd/bases/" + crdFile)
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
			root := crd.Spec.Validation.OpenAPIV3Schema
			structural, err := schema.NewStructural(root)
			if err != nil {
				t.Fatal(err)
			}
			openapi, _, err := validation.NewSchemaValidator(root)
			if err != nil {
				t.Fatal(err)
			}

			// A default on stopStrategy or on its grace period would be stored
			// on every object and change existing revision hashes.
			for _, tt := range []struct {
				name  string
				obj   map[string]interface{}
				unset []string
			}{
				{
					name:  "no pauseStrategy",
					obj:   map[string]interface{}{"spec": map[string]interface{}{}},
					unset: []string{"spec", "pauseStrategy", "stopStrategy"},
				},
				{
					name:  "empty pauseStrategy",
					obj:   map[string]interface{}{"spec": map[string]interface{}{"pauseStrategy": map[string]interface{}{}}},
					unset: []string{"spec", "pauseStrategy", "stopStrategy"},
				},
				{
					name:  "empty stopStrategy",
					obj:   stopStrategy(map[string]interface{}{}),
					unset: []string{"spec", "pauseStrategy", "stopStrategy", "gracePeriodSeconds"},
				},
			} {
				t.Run("defaulting/"+tt.name, func(t *testing.T) {
					defaulting.Default(tt.obj, structural)
					value, found, err := unstructured.NestedFieldNoCopy(tt.obj, tt.unset...)
					if err != nil {
						t.Fatal(err)
					}
					if found {
						t.Fatalf("%s defaulted to %v, want it to stay unset", strings.Join(tt.unset, "."), value)
					}
				})
			}

			for _, tt := range []struct {
				name    string
				value   int64
				invalid bool
			}{
				{name: "minimum", value: 1},
				{name: "maximum", value: 600},
				{name: "zero would force-delete the Pod", value: 0, invalid: true},
				{name: "negative", value: -1, invalid: true},
				{name: "above the sandbox-manager pause wait", value: 601, invalid: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					obj := stopStrategy(map[string]interface{}{"gracePeriodSeconds": tt.value})
					// Minimal objects miss unrelated required fields; only
					// errors on the grace period decide the case.
					var errs field.ErrorList
					for _, err := range validation.ValidateCustomResource(field.NewPath(""), obj, openapi) {
						if strings.Contains(err.Field, gracePeriodPath) {
							errs = append(errs, err)
						}
					}
					if invalid := len(errs) > 0; invalid != tt.invalid {
						t.Fatalf("gracePeriodSeconds=%d invalid=%v, want %v: %v", tt.value, invalid, tt.invalid, errs)
					}
				})
			}
		})
	}
}

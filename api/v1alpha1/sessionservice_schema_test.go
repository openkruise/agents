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
	"maps"
	"os"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	agents "github.com/openkruise/agents/api/v1alpha1"
)

func TestSessionServiceSchema(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/agents.kruise.io_sessionservices.yaml")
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
	if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &crd); len(errs) > 0 {
		t.Fatalf("CRD admission: %v", errs)
	}
	scale := external.Spec.Versions[0].Subresources.Scale
	if scale == nil || scale.SpecReplicasPath != ".spec.replicas" || scale.StatusReplicasPath != ".status.replicas" || (scale.LabelSelectorPath == nil || *scale.LabelSelectorPath != ".status.selector") {
		t.Fatalf("invalid scale mapping: %+v", scale)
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
	celValidator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	sampleData, err := os.ReadFile("../../config/samples/agents_v1alpha1_sessionservice.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var sample map[string]interface{}
	if err := yaml.Unmarshal(sampleData, &sample); err != nil {
		t.Fatal(err)
	}
	podTemplate := map[string]interface{}{"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": "test"}}, "spec": map[string]interface{}{"containers": []interface{}{map[string]interface{}{"name": "app", "image": "test:v1"}}}}
	base := map[string]interface{}{"spec": map[string]interface{}{"template": podTemplate, "ports": []interface{}{int64(8080)}}}
	defaulting.Default(base, structural)
	base["metadata"] = map[string]interface{}{"name": "test"}
	pruned := runtime.DeepCopyJSON(base)
	pruning.Prune(pruned, structural, true)
	metadata := pruned["spec"].(map[string]interface{})["template"].(map[string]interface{})["metadata"].(map[string]interface{})
	if _, exists := metadata["labels"]; !exists {
		t.Fatal("structural pruning discarded PodTemplate metadata.labels")
	}
	spec := base["spec"].(map[string]interface{})
	if spec["replicas"] != int64(1) && spec["replicas"] != float64(1) {
		t.Fatalf("replicas default=%v", spec["replicas"])
	}
	if spec["sessionPolicy"].(map[string]interface{})["affinity"] != "BestEffort" || spec["updateStrategy"].(map[string]interface{})["maxSurge"] != "25%" {
		t.Fatalf("missing defaults: %v", spec)
	}
	for _, tt := range []struct {
		name      string
		oldMutate func(map[string]interface{})
		mutate    func(map[string]interface{})
		update    bool
		invalid   bool
	}{
		{name: "valid", mutate: func(map[string]interface{}) {}},
		{name: "Strict affinity on create", mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["affinity"] = "Strict"
		}},
		{name: "BestEffort to Strict rejected", update: true, invalid: true, mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["affinity"] = "Strict"
		}},
		{name: "Strict to BestEffort rejected", update: true, invalid: true,
			oldMutate: func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["affinity"] = "Strict" },
			mutate:    func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["affinity"] = "BestEffort" }},
		{name: "Strict affinity removal rejected", update: true, invalid: true,
			oldMutate: func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["affinity"] = "Strict" },
			mutate:    func(s map[string]interface{}) { delete(s["sessionPolicy"].(map[string]interface{}), "affinity") }},
		{name: "Strict policy removal rejected", update: true, invalid: true,
			oldMutate: func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["affinity"] = "Strict" },
			mutate:    func(s map[string]interface{}) { delete(s, "sessionPolicy") }},
		{name: "BestEffort policy omission keeps default", update: true, mutate: func(s map[string]interface{}) { delete(s, "sessionPolicy") }},
		{name: "Strict affinity unchanged", update: true,
			oldMutate: func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["affinity"] = "Strict" },
			mutate:    func(s map[string]interface{}) { s["replicas"] = int64(2) }},
		{name: "lower session capacity allowed", update: true,
			oldMutate: func(s map[string]interface{}) {
				s["sessionPolicy"].(map[string]interface{})["maxSessionsPerSandbox"] = int64(512)
			},
			mutate: func(s map[string]interface{}) {
				s["sessionPolicy"].(map[string]interface{})["maxSessionsPerSandbox"] = int64(100)
			}},
		{name: "checked-in sample", mutate: func(s map[string]interface{}) {
			clear(s)
			maps.Copy(s, sample["spec"].(map[string]interface{}))
		}},
		{name: "zero", mutate: func(s map[string]interface{}) { s["replicas"] = int64(0) }},
		{name: "missing nested template is handled by the controller", mutate: func(s map[string]interface{}) {
			delete(s, "template")
		}},
		{name: "empty buildOptions", invalid: true, mutate: func(s map[string]interface{}) {
			s["buildOptions"] = map[string]interface{}{}
		}},
		{name: "configured buildOptions", invalid: true, mutate: func(s map[string]interface{}) {
			s["buildOptions"] = map[string]interface{}{"fromTemplate": "base"}
		}},
		{name: "unsupported backend", invalid: true, mutate: func(s map[string]interface{}) {
			s["backend"] = "other"
		}},
		{name: "valid PVC and probe policy", mutate: func(s map[string]interface{}) {
			template := s
			template["volumeClaimTemplates"] = []interface{}{map[string]interface{}{"metadata": map[string]interface{}{"name": "data", "labels": map[string]interface{}{"storage": "test"}}, "spec": map[string]interface{}{"accessModes": []interface{}{"ReadWriteOnce"}, "resources": map[string]interface{}{"requests": map[string]interface{}{"storage": "1Gi"}}}}}
			template["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["volumeMounts"] = []interface{}{map[string]interface{}{"name": "data", "mountPath": "/data"}}
			template["probes"] = []interface{}{map[string]interface{}{"name": "idle", "exec": map[string]interface{}{"command": []interface{}{"check"}}}}
			template["autoPausePolicy"] = map[string]interface{}{"pause": map[string]interface{}{"whenProbedIdleState": map[string]interface{}{"probe": "idle", "messageRegex": "^idle$", "thresholdDuration": "1m"}}}
		}},
		{name: "valid pause resume lifecycle", mutate: func(s map[string]interface{}) {
			s["lifecycle"] = map[string]interface{}{"prePause": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"flush"}}, "timeoutSeconds": int64(1)}, "postResume": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"restore"}}, "timeoutSeconds": int64(60)}}
		}},
		{name: "upgrade lifecycle forbidden", invalid: true, mutate: func(s map[string]interface{}) {
			s["lifecycle"] = map[string]interface{}{"preUpgrade": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"upgrade"}}}}
		}},
		{name: "pause lifecycle requires command", invalid: true, mutate: func(s map[string]interface{}) {
			s["lifecycle"] = map[string]interface{}{"prePause": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{}}}}
		}},
		{name: "resume lifecycle timeout limit", invalid: true, mutate: func(s map[string]interface{}) {
			s["lifecycle"] = map[string]interface{}{"postResume": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"restore"}}, "timeoutSeconds": int64(61)}}
		}},
		{name: "pause lifecycle explicit zero timeout", invalid: true, mutate: func(s map[string]interface{}) {
			s["lifecycle"] = map[string]interface{}{"prePause": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"flush"}}, "timeoutSeconds": int64(0)}}
		}},
		{name: "negative replicas", mutate: func(s map[string]interface{}) { s["replicas"] = int64(-1) }, invalid: true},
		{name: "capacity zero", mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["maxSessionsPerSandbox"] = int64(0)
		}, invalid: true},
		{name: "capacity 512", mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["maxSessionsPerSandbox"] = int64(512)
		}},
		{name: "capacity 513", mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["maxSessionsPerSandbox"] = int64(513)
		}, invalid: true},
		{name: "duplicate ports", mutate: func(s map[string]interface{}) { s["ports"] = []interface{}{int64(80), int64(80)} }, invalid: true},
		{name: "empty ports", mutate: func(s map[string]interface{}) { s["ports"] = []interface{}{} }, invalid: true},
		{name: "port zero", mutate: func(s map[string]interface{}) { s["ports"] = []interface{}{int64(0)} }, invalid: true},
		{name: "port too high", mutate: func(s map[string]interface{}) { s["ports"] = []interface{}{int64(65536)} }, invalid: true},
		{name: "creation expiry", mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["expireAfterCreation"] = "6h"
		}},
		{name: "zero creation expiry", invalid: true, mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["expireAfterCreation"] = "0s"
		}},
		{name: "negative creation expiry", invalid: true, mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["expireAfterCreation"] = "-1h"
		}},
		{name: "malformed creation expiry", invalid: true, mutate: func(s map[string]interface{}) {
			s["sessionPolicy"].(map[string]interface{})["expireAfterCreation"] = "tomorrow"
		}},
		{name: "negative idle", mutate: func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["pauseAfterIdle"] = "-1m" }, invalid: true},
		{name: "zero idle", mutate: func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["expireAfterIdle"] = "0s" }, invalid: true},
		{name: "valid idle declaration", mutate: func(s map[string]interface{}) { s["sessionPolicy"].(map[string]interface{})["pauseAfterIdle"] = "30m" }},
		{name: "image mutable", update: true, mutate: func(s map[string]interface{}) {
			s["template"].(map[string]interface{})["spec"].(map[string]interface{})["containers"].([]interface{})[0].(map[string]interface{})["image"] = "test:v2"
		}},
		{name: "metadata mutable", update: true, mutate: func(s map[string]interface{}) {
			s["template"].(map[string]interface{})["metadata"].(map[string]interface{})["labels"].(map[string]interface{})["app"] = "changed"
		}},
		{name: "template field addition mutable", update: true, mutate: func(s map[string]interface{}) {
			s["persistentContents"] = []interface{}{"filesystem"}
		}},
		{name: "positive integer surge", mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = int64(1) }},
		{name: "positive percentage surge", mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = "1%" }},
		{name: "leading zero positive percentage surge", mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = "025%" }},
		{name: "zero integer surge", invalid: true, mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = int64(0) }},
		{name: "zero percentage surge", invalid: true, mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = "0%" }},
		{name: "leading zero zero percentage surge", invalid: true, mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = "00%" }},
		{name: "negative integer surge", invalid: true, mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = int64(-1) }},
		{name: "negative percentage surge", invalid: true, mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = "-1%" }},
		{name: "fractional percentage surge", invalid: true, mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = "0.5%" }},
		{name: "string integer surge", invalid: true, mutate: func(s map[string]interface{}) { s["updateStrategy"].(map[string]interface{})["maxSurge"] = "1" }},
		{name: "scale and ports mutable", update: true, mutate: func(s map[string]interface{}) {
			s["replicas"] = int64(3)
			s["ports"] = []interface{}{int64(8081)}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			previous := runtime.DeepCopyJSON(base)
			if tt.oldMutate != nil {
				tt.oldMutate(previous["spec"].(map[string]interface{}))
			}
			obj := runtime.DeepCopyJSON(previous)
			tt.mutate(obj["spec"].(map[string]interface{}))
			defaulting.Default(obj, structural)
			pruning.Prune(obj, structural, true)
			errs := validation.ValidateCustomResource(field.NewPath(""), obj, openapi)
			errs = append(errs, listtype.ValidateListSetsAndMaps(field.NewPath(""), structural, obj)...)
			var old interface{}
			if tt.update {
				old = previous
			}
			celErrs, _ := celValidator.Validate(context.Background(), field.NewPath(""), structural, obj, old, celconfig.RuntimeCELCostBudget)
			encoded, err := json.Marshal(map[string]interface{}{"apiVersion": agents.GroupVersion.String(), "kind": "SessionServiceList", "items": []interface{}{obj}})
			if err != nil {
				t.Fatal(err)
			}
			var typed agents.SessionServiceList
			decodeErr := json.Unmarshal(encoded, &typed)
			invalid := len(errs)+len(celErrs) > 0
			if invalid != tt.invalid {
				t.Fatalf("invalid=%v want=%v, schema=%v CEL=%v typedListDecode=%v", invalid, tt.invalid, errs, celErrs, decodeErr)
			}
			if !invalid && decodeErr != nil {
				t.Fatalf("schema-admitted SessionService poisoned typed list decoding: %v", decodeErr)
			}
		})
	}
	for key, values := range map[string]struct {
		before interface{}
		after  interface{}
	}{
		"pauseStrategy": {
			before: map[string]interface{}{"type": "Stop"},
			after:  map[string]interface{}{"type": "Hibernate"},
		},
		"persistentContents": {
			before: []interface{}{"filesystem"},
			after:  []interface{}{"filesystem", "memory"},
		},
		"runtimes": {
			before: []interface{}{map[string]interface{}{"name": "agent-runtime"}},
			after:  []interface{}{map[string]interface{}{"name": "another-runtime"}},
		},
		"volumeClaimTemplates": {
			before: []interface{}{map[string]interface{}{"metadata": map[string]interface{}{"name": "data"}, "spec": map[string]interface{}{"accessModes": []interface{}{"ReadWriteOnce"}}}},
			after:  []interface{}{map[string]interface{}{"metadata": map[string]interface{}{"name": "data"}, "spec": map[string]interface{}{"accessModes": []interface{}{"ReadWriteMany"}}}},
		},
		"probes": {
			before: []interface{}{map[string]interface{}{"name": "idle", "exec": map[string]interface{}{"command": []interface{}{"check"}}}},
			after:  []interface{}{map[string]interface{}{"name": "idle", "exec": map[string]interface{}{"command": []interface{}{"check-updated"}}}},
		},
		"autoPausePolicy": {
			before: map[string]interface{}{"resume": map[string]interface{}{"onIngressTraffic": map[string]interface{}{}}},
			after:  map[string]interface{}{"resume": map[string]interface{}{}},
		},
		"lifecycle": {
			before: map[string]interface{}{"prePause": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"flush"}}}},
			after:  map[string]interface{}{"prePause": map[string]interface{}{"exec": map[string]interface{}{"command": []interface{}{"flush-updated"}}}},
		},
	} {
		t.Run(key+" template updates", func(t *testing.T) {
			old := runtime.DeepCopyJSON(base)
			old["spec"].(map[string]interface{})[key] = values.before
			changed := runtime.DeepCopyJSON(old)
			changed["spec"].(map[string]interface{})[key] = values.after
			for _, update := range []struct {
				name string
				old  map[string]interface{}
				new  map[string]interface{}
			}{
				{name: "addition", old: base, new: old},
				{name: "removal", old: old, new: base},
				{name: "modification", old: old, new: changed},
			} {
				t.Run(update.name, func(t *testing.T) {
					errs := validation.ValidateCustomResource(field.NewPath(""), update.new, openapi)
					errs = append(errs, listtype.ValidateListSetsAndMaps(field.NewPath(""), structural, update.new)...)
					celErrs, _ := celValidator.Validate(context.Background(), field.NewPath(""), structural, update.new, update.old, celconfig.RuntimeCELCostBudget)
					if len(errs)+len(celErrs) > 0 {
						t.Fatalf("template field %s rejected: schema=%v CEL=%v", update.name, errs, celErrs)
					}
				})
			}
		})
	}
}

func TestSessionServicePublicSchema(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/agents.kruise.io_sessionservices.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(data, &crd); err != nil {
		t.Fatal(err)
	}
	if crd.Spec.Names.Kind != "SessionService" {
		t.Errorf("kind=%q, want SessionService", crd.Spec.Names.Kind)
	}
	if len(crd.Spec.Names.ShortNames) != 1 || crd.Spec.Names.ShortNames[0] != "ssvc" {
		t.Errorf("shortNames=%v, want [ssvc]", crd.Spec.Names.ShortNames)
	}
	status := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
	if selector, ok := status.Properties["selector"]; !ok || selector.Type != "string" {
		t.Error("status.selector must be a string for the scale subresource")
	}
	if _, ok := status.Properties["replicasByRevision"]; ok {
		t.Error("obsolete replicasByRevision status remains")
	}
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	for _, name := range []string{"template", "volumeClaimTemplates", "pauseStrategy", "persistentContents", "runtimes", "probes", "autoPausePolicy", "lifecycle"} {
		if _, ok := spec.Properties[name]; !ok {
			t.Errorf("missing flat creation field %s", name)
		}
	}
	if _, ok := spec.Properties["provision"]; ok {
		t.Error("obsolete provision wrapper remains")
	}
}

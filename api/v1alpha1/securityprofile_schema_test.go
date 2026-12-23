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
)

// proxySchemaCase is shared by local schema evaluation and real admission.
type proxySchemaCase struct {
	name, actions, match string
	wantError            bool
}

func securityProfileProxyCases() []proxySchemaCase {
	maxURL := "https://" + strings.Repeat("a", 2048-len("https://"))
	tests := []struct {
		name, actions string
		wantError     bool
	}{
		{"omitted", `{}`, false},
		{"http", `{"proxy":{"url":"http://proxy.example:80"}}`, false},
		{"https root", `{"proxy":{"url":"https://proxy.example:443/"}}`, false},
		{"socks IPv4 rejected", `{"proxy":{"url":"socks5://127.0.0.1:1080"}}`, true},
		{"socks domain rejected", `{"proxy":{"url":"SoCkS5://proxy.example:1080"}}`, true},
		{"IPv6", `{"proxy":{"url":"http://[2001:db8::1]:65535"}}`, false},
		{"bypass false", `{"proxy":{"url":"http://proxy:80"},"bypass":false}`, false},
		{"header", `{"proxy":{"url":"http://proxy:80"},"headerManipulation":{"set":[{"name":"x-test","value":"yes"}]}}`, false},
		{"uppercase and trailing dot", `{"proxy":{"url":"HTTPS://Proxy.Example.:443"}}`, false},
		{"mapped IPv6", `{"proxy":{"url":"http://[::ffff:192.0.2.1]:1080"}}`, false},
		{"socks mapped IPv6 rejected", `{"proxy":{"url":"socks5://[::ffff:192.0.2.1]:1080"}}`, true},
		{"leading zero port", `{"proxy":{"url":"http://proxy:00080"}}`, false},
		{"IPv6 loopback", `{"proxy":{"url":"http://[::1]:80"}}`, false},
		{"IPv6 unspecified", `{"proxy":{"url":"http://[::]:80"}}`, false},
		{"IPv6 full", `{"proxy":{"url":"http://[1:2:3:4:5:6:7:8]:80"}}`, false},
		{"IPv6 trailing compression", `{"proxy":{"url":"http://[2001:db8::]:80"}}`, false},
		{"IPv6 full IPv4 tail", `{"proxy":{"url":"http://[1:2:3:4:5:6:192.0.2.1]:80"}}`, false},
		{"IPv6 compressed IPv4 tail", `{"proxy":{"url":"http://[1:2::3:192.0.2.1]:80"}}`, false},
		{"callout", `{"proxy":{"url":"http://proxy:80"},"httpCallout":{"provider":{"name":"scanner"},"request":{}}}`, false},
		{"MCP", `{"proxy":{"url":"http://proxy:80"},"mcpToolPolicy":{"defaultAction":"deny","rules":[{"method":"tools/call","action":"allow"}]}}`, false},
		{"empty proxy", `{"proxy":{}}`, true},
		{"empty URL", `{"proxy":{"url":""}}`, true},
		{"direct", `{"proxy":{"url":"direct"}}`, true},
		{"default", `{"proxy":{"url":"default"}}`, true},
		{"scheme", `{"proxy":{"url":"ftp://proxy:80"}}`, true},
		{"actions array", `[]`, true},
		{"non-string URL", `{"proxy":{"url":42}}`, true},
		{"embedded scheme", `{"proxy":{"url":"xhttp://proxy:80"}}`, true},
		{"missing slash", `{"proxy":{"url":"http:/proxy:80"}}`, true},
		{"max length", `{"proxy":{"url":"` + maxURL + `"}}`, false},
		{"too long", `{"proxy":{"url":"` + maxURL + `a"}}`, true},
		{"block", `{"proxy":{"url":"http://proxy:80"},"block":{}}`, true},
		{"bypass true", `{"proxy":{"url":"http://proxy:80"},"bypass":true}`, false},
		{"header proxy and bypass", `{"headerManipulation":{"set":[{"name":"x-source","value":"agentio"}]},"proxy":{"url":"https://proxy:443"},"bypass":true}`, false},
		{"tls", `{"proxy":{"url":"http://proxy:80"},"tls":{"action":"Passthrough"}}`, false},
		{"existing block", `{"block":{}}`, false},
		{"existing tls", `{"tls":{"action":"Deny"}}`, false},
	}
	var cases []proxySchemaCase
	for _, tt := range tests {
		cases = append(cases, proxySchemaCase{tt.name, tt.actions, `[{"domains":["example.com"]}]`, tt.wantError})
	}
	add := func(name, actions, match string, wantError bool) {
		cases = append(cases, proxySchemaCase{name, actions, match, wantError})
	}
	for _, proxy := range []string{"", `,"proxy":{"url":"http://proxy:443"}`, `,"proxy":{"url":"HTTPS://[::1]:80/"}`} {
		for _, action := range []string{"Passthrough", "Deny"} {
			base := `{"tls":{"action":"` + action + `"}` + proxy
			name := action + proxy
			add(name, base+`}`, `[{"domains":["*.example.com","*"],"ports":[1,443,65535]}]`, false)
			add(name+" empty audit and bypass false", base+`,"bypass":false,"audit":[]}`, `[{"domains":["*"]},{"domains":["a"],"ports":[]}]`, false)
			for _, extra := range []string{
				`"bypass":true`, `"block":{}`, `"headerManipulation":{}`,
				`"mcpToolPolicy":{"defaultAction":"deny","rules":[{"method":"tools/call","action":"allow"}]}`,
				`"httpCallout":{"provider":{"name":"scanner"},"request":{}}`,
				`"tokenTransformation":{"credentialRef":{"secret":{"name":"token"}},"apiKey":{}}`,
				`"audit":[{"name":"log","webhook":{"url":"https://audit.example"}}]`,
			} {
				// TLS action conflicts remain consumer validation.
				wantError := proxy != "" && extra == `"block":{}`
				add(name+extra, base+`,`+extra+`}`, `[{"domains":["a"]}]`, wantError)
				if proxy == "" && action == "Passthrough" {
					// Each HTTP action is independently valid.
					add("HTTP "+extra, `{`+extra+`}`, `[{"domains":["a"]}]`, false)
				}
			}
			for _, matchField := range []string{
				`"paths":[{"type":"Prefix","value":"/"}]`, `"methods":["GET"]`,
				`"schemes":["https"]`, `"headers":[{"name":"x-test","value":"yes"}]`,
				`"queryParams":[{"name":"q","value":"yes"}]`,
			} {
				for _, empty := range []bool{false, true} {
					field := matchField
					if empty {
						field = strings.SplitN(field, ":", 2)[0] + ":[]"
					}
					// Cross-match TLS restrictions remain consumer validation;
					// pin that admission boundary without adding list limits.
					add(name+" deferred match check "+field, base+`}`, `[{"domains":["a"]},{"domains":["b"],`+field+`}]`, false)
				}
			}
			for _, match := range []string{`[]`, `[{}]`, `[{"domains":[]}]`, `[{"domains":["a"],"ports":[0]}]`, `[{"domains":["a"],"ports":[65536]}]`} {
				add(name+match, base+`}`, match, true)
			}
		}
	}
	add("tls SOCKS5 rejected", `{"tls":{"action":"Passthrough"},"proxy":{"url":"SoCkS5://proxy:1080"}}`, `[{"domains":["a"]}]`, true)
	// Consumers validate everything after the scheme in both modes.
	for _, url := range []string{
		"hTtP://", "http://proxy:0", "https://proxy:65536", "https://proxy",
		"https://user:pass@proxy:443", "https://proxy:443/path", "http://proxy:80?query",
		"http://proxy:80#fragment", "http://[:::1]:80", "http://proxy name:abc",
	} {
		add("HTTP deferred URL "+url, `{"proxy":{"url":"`+url+`"}}`, `[{"domains":["a"]}]`, false)
		add("TLS deferred URL "+url, `{"tls":{"action":"Passthrough"},"proxy":{"url":"`+url+`"}}`, `[{"domains":["a"]}]`, false)
	}
	add("HTTP proxy with HTTP matches", `{"proxy":{"url":"http://proxy:80"}}`, `[{"domains":["a"],"paths":[{"type":"Prefix","value":"/"}],"methods":["GET"],"schemes":["https"],"headers":[{"name":"x-test","value":"yes"}],"queryParams":[{"name":"q","value":"yes"}]}]`, false)
	return cases
}

func TestSecurityProfileProxySchema(t *testing.T) {
	for _, kind := range []string{"securityprofiles", "globalsecurityprofiles"} {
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
			if errs := crdvalidation.ValidateCustomResourceDefinition(context.Background(), &crd); len(errs) != 0 {
				t.Fatalf("CRD admission: %v", errs)
			}
			root := crd.Spec.Validation.OpenAPIV3Schema
			url := root.Properties["spec"].Properties["rules"].Items.Schema.Properties["actions"].Properties["proxy"].Properties["url"]
			if url.Type != "string" || url.Pattern != `^(?i:https?)://` || url.MinLength == nil || *url.MinLength != 1 || url.MaxLength == nil || *url.MaxLength != 2048 {
				t.Fatalf("unexpected proxy URL schema: %+v", url)
			}
			validator, _, err := validation.NewSchemaValidator(root)
			if err != nil {
				t.Fatal(err)
			}
			structural, err := schema.NewStructural(root)
			if err != nil {
				t.Fatal(err)
			}
			celValidator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
			if celValidator == nil {
				t.Fatal("missing CEL validator")
			}
			for _, tt := range securityProfileProxyCases() {
				t.Run(tt.name, func(t *testing.T) {
					var actions interface{}
					if err := json.Unmarshal([]byte(tt.actions), &actions); err != nil {
						t.Fatal(err)
					}
					var match interface{}
					if err := json.Unmarshal([]byte(tt.match), &match); err != nil {
						t.Fatal(err)
					}
					obj := map[string]interface{}{"spec": map[string]interface{}{
						"selector": map[string]interface{}{},
						"rules":    []interface{}{map[string]interface{}{"name": "test", "match": match, "actions": actions}},
						// Profile-level HTTP audit must not invalidate TLS rules.
						"audit": []interface{}{map[string]interface{}{"name": "log", "webhook": map[string]interface{}{"url": "https://audit.example"}}},
					}}
					errs := validation.ValidateCustomResource(field.NewPath(""), obj, validator)
					celErrs, _ := celValidator.Validate(context.Background(), field.NewPath(""), structural, obj, nil, celconfig.RuntimeCELCostBudget)
					errs = append(errs, celErrs...)
					if (len(errs) > 0) != tt.wantError {
						t.Fatalf("errors = %v, wantError = %v", errs, tt.wantError)
					}
				})
			}
		})
	}
}

func TestSecurityProfileTCPRulesSchema(t *testing.T) {
	tests := []struct {
		name      string
		rules     string
		wantError bool
	}{
		{name: "omitted rules"},
		{name: "empty rules", rules: `[]`},
		{name: "mixed addresses", rules: `[{"name":"db","action":"Allow","match":[{"cidrs":["192.0.2.0/24"],"fqdns":["db.example.com"],"services":[{"name":"db"}],"workloads":[{"namespace":"ns","selector":{"app":"db"}}],"ports":[5432]}]}]`},
		{name: "empty FQDNs", rules: `[{"name":"db","action":"Allow","match":[{"fqdns":[]}]}]`, wantError: true},
		{name: "empty DNS name", rules: `[{"name":"db","action":"Allow","match":[{"fqdns":[""]}]}]`, wantError: true},
		{name: "empty services", rules: `[{"name":"db","action":"Allow","match":[{"services":[]}]}]`, wantError: true},
		{name: "missing service name", rules: `[{"name":"db","action":"Allow","match":[{"services":[{}]}]}]`, wantError: true},
		{name: "empty workloads", rules: `[{"name":"db","action":"Allow","match":[{"workloads":[]}]}]`, wantError: true},
		{name: "missing workload namespace", rules: `[{"name":"db","action":"Allow","match":[{"workloads":[{"selector":{}}]}]}]`, wantError: true},
		{name: "missing workload selector", rules: `[{"name":"db","action":"Allow","match":[{"workloads":[{"namespace":"ns"}]}]}]`, wantError: true},
		{name: "allow IPv4", rules: `[{"name":"database","match":[{"cidrs":["10.20.0.0/16"],"ports":[5432]}],"action":"Allow"}]`},
		{name: "deny IPv6", rules: `[{"name":"deny","match":[{"cidrs":["::/0"]}],"action":"Deny"}]`},
		{name: "single IPv4", rules: `[{"name":"host","match":[{"cidrs":["140.205.162.5"]}],"action":"Allow"}]`},
		{name: "single IPv6", rules: `[{"name":"host","match":[{"cidrs":["2001:db8::1"]}],"action":"Deny"}]`},
		{name: "match all", rules: `[{"name":"deny","match":[{}],"action":"Deny"}]`},
		{name: "lowercase action", rules: `[{"name":"deny","match":[{}],"action":"deny"}]`, wantError: true},
		{name: "missing action", rules: `[{"name":"deny","match":[{}]}]`, wantError: true},
		{name: "empty name", rules: `[{"name":"","match":[{}],"action":"Deny"}]`, wantError: true},
		{name: "missing match", rules: `[{"name":"deny","action":"Deny"}]`, wantError: true},
		{name: "empty match", rules: `[{"name":"deny","match":[],"action":"Deny"}]`, wantError: true},
		{name: "port zero", rules: `[{"name":"deny","match":[{"ports":[0]}],"action":"Deny"}]`, wantError: true},
		{name: "port too large", rules: `[{"name":"deny","match":[{"ports":[65536]}],"action":"Deny"}]`, wantError: true},
	}
	for _, kind := range []string{"securityprofiles", "globalsecurityprofiles"} {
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
			validator, _, err := validation.NewSchemaValidator(crd.Spec.Validation.OpenAPIV3Schema)
			if err != nil {
				t.Fatal(err)
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					obj := map[string]interface{}{"spec": map[string]interface{}{"selector": map[string]interface{}{}}}
					if tt.rules != "" {
						var rules interface{}
						if err := json.Unmarshal([]byte(tt.rules), &rules); err != nil {
							t.Fatal(err)
						}
						obj["spec"].(map[string]interface{})["tcpRules"] = rules
					}
					errs := validation.ValidateCustomResource(field.NewPath(""), obj, validator)
					if (len(errs) > 0) != tt.wantError {
						t.Fatalf("validation errors = %v, wantError = %v", errs, tt.wantError)
					}
				})
			}
		})
	}
}

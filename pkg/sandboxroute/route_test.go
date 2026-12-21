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

package sandboxroute

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

func TestRouteValidation(t *testing.T) {
	tests := []struct {
		name        string
		route       Route
		expectError string
	}{
		{name: "full", route: fullRoute("id", "ns", "name", "uid", "1")},
		{name: "ID only", route: idOnlyRoute("id", "uid", "1"), expectError: "namespace and name must not be empty"},
		{name: "partial namespace", route: Route{ID: "id", Namespace: "ns", UID: "uid", ResourceVersion: "1"}, expectError: "namespace and name must not be empty"},
		{name: "partial name", route: Route{ID: "id", Name: "name", UID: "uid", ResourceVersion: "1"}, expectError: "namespace and name must not be empty"},
		{name: "missing ID", route: Route{Namespace: "ns", Name: "name", UID: "uid", ResourceVersion: "1"}, expectError: "ID must not be empty"},
		{name: "missing UID", route: Route{ID: "id", Namespace: "ns", Name: "name", ResourceVersion: "1"}, expectError: "UID must not be empty"},
		{name: "missing resource version", route: Route{ID: "id", Namespace: "ns", Name: "name", UID: "uid"}, expectError: "resource version must not be empty"},
		{name: "zero resource version", route: fullRoute("id", "ns", "name", "uid", "0"), expectError: "resource version is invalid"},
		{name: "leading-zero resource version", route: fullRoute("id", "ns", "name", "uid", "01"), expectError: "resource version is invalid"},
		{name: "non-numeric resource version", route: fullRoute("id", "ns", "name", "uid", "rv"), expectError: "resource version is invalid"},
		{
			name:  "arbitrary-precision resource version",
			route: fullRoute("id", "ns", "name", "uid", "18446744073709551616"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.route.Validate()
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRouteSecurityAndJSONCompatibility(t *testing.T) {
	tests := []struct {
		name          string
		route         Route
		expectObject  bool
		expectJSONKey bool
		expectAuth    bool
		expectBuild   bool
	}{
		{name: "full token", route: fullRoute("id", "ns", "name", "uid", "1"), expectObject: true, expectJSONKey: true, expectAuth: true},
		{name: "id only empty token", route: idOnlyRoute("id", "uid", "1")},
		{
			name: "build route", expectObject: true, expectJSONKey: true, expectBuild: true,
			route: func() Route {
				route := fullRoute("opaque-id", "ns", "name", "uid", "1")
				route.TemplateBuild = true
				return route
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.route.AccessToken = "secret-value"
			tt.route.RequireTrafficAuth = tt.expectAuth
			if strings.Contains(tt.name, "empty token") {
				tt.route.AccessToken = ""
			}
			rendered := tt.route.String()
			assert.Contains(t, rendered, "AccessToken:***")
			assert.Contains(t, rendered, fmt.Sprintf("RequireTrafficAuth:%t", tt.expectAuth))
			assert.NotContains(t, rendered, "secret-value")

			key, ok := tt.route.ObjectKey()
			assert.Equal(t, tt.expectObject, ok)
			if ok {
				assert.Equal(t, types.NamespacedName{Namespace: "ns", Name: "name"}, key)
			}
			payload, err := json.Marshal(tt.route)
			require.NoError(t, err)
			assert.Equal(t, tt.expectJSONKey, strings.Contains(string(payload), `"namespace"`))
			assert.Equal(t, tt.expectJSONKey, strings.Contains(string(payload), `"name"`))
			assert.Equal(t, tt.expectBuild, strings.Contains(string(payload), `"templateBuild"`))
			var decoded Route
			require.NoError(t, json.Unmarshal(payload, &decoded))
			assert.Equal(t, tt.route, decoded)
			assert.Equal(t, tt.expectBuild, decoded.TemplateBuild)
		})
	}
}

func fullRoute(id, namespace, name string, uid types.UID, resourceVersion string) Route {
	return Route{ID: id, Namespace: namespace, Name: name, UID: uid, ResourceVersion: resourceVersion}
}

func idOnlyRoute(id string, uid types.UID, resourceVersion string) Route {
	return Route{ID: id, UID: uid, ResourceVersion: resourceVersion}
}

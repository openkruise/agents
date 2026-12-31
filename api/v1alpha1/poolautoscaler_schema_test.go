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
	"testing"

	"github.com/stretchr/testify/require"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/utils/ptr"
)

func TestPoolAutoscalerRateLimitSchema(t *testing.T) {
	_, crd := loadTemplateCRD(t, "poolautoscalers")
	require.Empty(t, crdvalidation.ValidateCustomResourceDefinition(t.Context(), crd))

	capacity := crd.Spec.Validation.OpenAPIV3Schema.Properties["spec"].Properties["capacityPolicy"]
	for _, direction := range []string{"scaleUp", "scaleDown"} {
		t.Run(direction, func(t *testing.T) {
			rules := capacity.Properties[direction]
			require.NotContains(t, rules.Required, "selectPolicy")
			require.NotContains(t, rules.Required, "policies")
			selection := rules.Properties["selectPolicy"]
			require.Nil(t, selection.Default)
			require.ElementsMatch(t, []string{"Min", "Max", "Disabled"}, selection.Enum)
			policies := rules.Properties["policies"]
			require.Nil(t, policies.Default)
			require.Equal(t, ptr.To("atomic"), policies.XListType)
			require.Equal(t, ptr.To(int64(10)), policies.MaxItems)
			require.NotNil(t, policies.Items)
			item := policies.Items.Schema
			require.NotNil(t, item)
			require.ElementsMatch(t, []string{"type", "value", "periodSeconds"}, item.Required)
			require.ElementsMatch(t, []string{"Replicas", "Percent"}, item.Properties["type"].Enum)
			require.Equal(t, ptr.To(1.0), item.Properties["value"].Minimum)
			require.Equal(t, ptr.To(1.0), item.Properties["periodSeconds"].Minimum)
			require.Equal(t, ptr.To(1800.0), item.Properties["periodSeconds"].Maximum)
		})
	}
}

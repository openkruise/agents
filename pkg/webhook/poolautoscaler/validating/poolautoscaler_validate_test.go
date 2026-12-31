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

package validating

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func TestValidatePoolAutoscalerSpec(t *testing.T) {
	tests := []struct {
		name        string
		spec        agentsv1alpha1.PoolAutoscalerSpec
		expectError string
	}{
		{
			name: "valid spec with capacity policy",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				MinReplicas: 5,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
				},
			},
			expectError: "",
		},
		{
			name: "valid spec with cron policies",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 100,
				CronPolicies: []agentsv1alpha1.CronScalingPolicy{
					{Name: "scale-up", Schedule: "0 8 * * *", TargetReplicas: 50},
					{Name: "scale-down", Schedule: "0 20 * * *", TargetReplicas: 10},
				},
			},
			expectError: "",
		},
		{
			name: "missing scaleTargetRef kind",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Name: "my-pool",
				},
				MaxReplicas: 50,
			},
			expectError: "kind is required",
		},
		{
			name: "missing scaleTargetRef name",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
				},
				MaxReplicas: 50,
			},
			expectError: "name is required",
		},
		{
			name: "unsupported kind",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "Deployment",
					Name: "my-deploy",
				},
				MaxReplicas: 50,
			},
			expectError: "only SandboxSet is supported",
		},
		{
			name: "maxReplicas must be positive",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 0,
			},
			expectError: "must be greater than 0",
		},
		{
			name: "minReplicas greater than maxReplicas",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				MinReplicas: 20,
			},
			expectError: "must be <= maxReplicas",
		},
		{
			name: "minReplicas equals maxReplicas - valid (fixed pool size)",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				MinReplicas: 10,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
				},
			},
			expectError: "",
		},
		{
			name: "cron and capacity policies coexist - valid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CronPolicies: []agentsv1alpha1.CronScalingPolicy{
					{Name: "up", Schedule: "0 8 * * *", TargetReplicas: 20},
				},
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
				},
			},
			expectError: "",
		},
		{
			name: "duplicate cron policy names",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CronPolicies: []agentsv1alpha1.CronScalingPolicy{
					{Name: "same-name", Schedule: "0 8 * * *", TargetReplicas: 20},
					{Name: "same-name", Schedule: "0 20 * * *", TargetReplicas: 5},
				},
			},
			expectError: "Duplicate value",
		},
		{
			name: "cron policy missing name",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CronPolicies: []agentsv1alpha1.CronScalingPolicy{
					{Name: "", Schedule: "0 8 * * *", TargetReplicas: 20},
				},
			},
			expectError: "name is required",
		},
		{
			name: "cron policy missing schedule",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CronPolicies: []agentsv1alpha1.CronScalingPolicy{
					{Name: "up", Schedule: "", TargetReplicas: 20},
				},
			},
			expectError: "schedule is required",
		},
		{
			name: "stabilization window too large",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					ScaleUp: &agentsv1alpha1.CapacityScalingRules{
						StabilizationWindowSeconds: int32Ptr(7200),
					},
				},
			},
			expectError: "must be >= 60 and <= 3600",
		},
		{
			name: "scale-up stabilization window below minimum",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					ScaleUp: &agentsv1alpha1.CapacityScalingRules{
						StabilizationWindowSeconds: int32Ptr(30),
					},
				},
			},
			expectError: "must be >= 60 and <= 3600",
		},
		{
			name: "scale-down stabilization window below minimum",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					ScaleDown: &agentsv1alpha1.CapacityScalingRules{
						StabilizationWindowSeconds: int32Ptr(-1),
					},
				},
			},
			expectError: "must be >= 60 and <= 3600",
		},
		{
			name: "stabilization window at lower bound is allowed",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					ScaleUp: &agentsv1alpha1.CapacityScalingRules{
						StabilizationWindowSeconds: int32Ptr(60),
					},
					ScaleDown: &agentsv1alpha1.CapacityScalingRules{
						StabilizationWindowSeconds: int32Ptr(60),
					},
				},
			},
			expectError: "",
		},
		{
			name: "stabilization window at upper bound is allowed",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					ScaleUp: &agentsv1alpha1.CapacityScalingRules{
						StabilizationWindowSeconds: int32Ptr(3600),
					},
					ScaleDown: &agentsv1alpha1.CapacityScalingRules{
						StabilizationWindowSeconds: int32Ptr(3600),
					},
				},
			},
			expectError: "",
		},
		{
			name: "bounds only without any policy - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				MinReplicas: 5,
			},
			expectError: "at least one scaling policy",
		},
		{
			name: "no capacity policy and no cron policies - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
			},
			expectError: "at least one scaling policy",
		},
		{
			name: "absolute targetAvailable greater than maxReplicas",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(20),
				},
			},
			expectError: "must not be greater than maxReplicas",
		},
		{
			name: "absolute targetAvailable equal to maxReplicas - valid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
				},
			},
			expectError: "",
		},
		{
			name: "percentage targetAvailable above maxReplicas is not statically rejected",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				MinReplicas: 1,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("70%"),
				},
			},
			expectError: "",
		},
		{
			name: "percentage targetAvailable with minReplicas=0 - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				MinReplicas: 0,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("50%"),
				},
			},
			expectError: "percentage targetAvailable requires minReplicas >= 1 to prevent empty-pool deadlock",
		},
		{
			name: "percentage targetAvailable with minReplicas=1 - valid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				MinReplicas: 1,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("50%"),
				},
			},
			expectError: "",
		},
		{
			name: "absolute targetAvailable with minReplicas=0 - valid (no deadlock)",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 10,
				MinReplicas: 0,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(5),
				},
			},
			expectError: "",
		},
		{
			name: "percentage tolerance equal to percentage target - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("70%"),
					Tolerance:       intOrStrPtr(intstr.FromString("70%")),
				},
			},
			expectError: "must be less than targetAvailable",
		},
		{
			name: "percentage tolerance greater than percentage target - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("30%"),
					Tolerance:       intOrStrPtr(intstr.FromString("50%")),
				},
			},
			expectError: "must be less than targetAvailable",
		},
		{
			name: "absolute tolerance equal to absolute target - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					Tolerance:       intOrStrPtr(intstr.FromInt32(10)),
				},
			},
			expectError: "must be less than targetAvailable",
		},
		{
			name: "absolute tolerance greater than absolute target - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(5),
					Tolerance:       intOrStrPtr(intstr.FromInt32(8)),
				},
			},
			expectError: "must be less than targetAvailable",
		},
		{
			name: "percentage tolerance at 100 with absolute target - invalid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					Tolerance:       intOrStrPtr(intstr.FromString("100%")),
				},
			},
			expectError: "must be less than targetAvailable",
		},
		{
			name: "absolute target with percentage tolerance below 100 - valid",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					Tolerance:       intOrStrPtr(intstr.FromString("50%")),
				},
			},
			expectError: "",
		},
		{
			name: "percentage target with absolute tolerance - not statically rejected",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				MinReplicas: 1,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("30%"),
					Tolerance:       intOrStrPtr(intstr.FromInt32(10)),
				},
			},
			expectError: "",
		},
		{
			name: "valid percentage target and tolerance",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				MinReplicas: 1,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("70%"),
					Tolerance:       intOrStrPtr(intstr.FromString("10%")),
				},
			},
			expectError: "",
		},
		{
			name: "targetAvailable malformed percentage string",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("70"),
				},
			},
			expectError: "must be a percentage in the form",
		},
		{
			name: "targetAvailable percentage above 100",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromString("150%"),
				},
			},
			expectError: "percentage must be between 0 and 100",
		},
		{
			name: "negative targetAvailable integer",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(-1),
				},
			},
			expectError: "must be >= 0",
		},
		{
			name: "tolerance malformed percentage string",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					Tolerance:       intOrStrPtr(intstr.FromString("10%%")),
				},
			},
			expectError: "must be a percentage in the form",
		},
		{
			name: "negative tolerance integer",
			spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "my-pool",
				},
				MaxReplicas: 50,
				CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
					TargetAvailable: intstr.FromInt32(10),
					Tolerance:       intOrStrPtr(intstr.FromInt32(-2)),
				},
			},
			expectError: "must be >= 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errList := validatePoolAutoscalerSpec(tt.spec, nil)
			if tt.expectError == "" {
				assert.Empty(t, errList, "expected no errors but got: %v", errList)
			} else {
				assert.NotEmpty(t, errList, "expected an error containing %q", tt.expectError)
				found := false
				for _, e := range errList {
					if strings.Contains(e.Error(), tt.expectError) {
						found = true
						break
					}
				}
				assert.True(t, found, "expected error containing %q, got: %v", tt.expectError, errList)
			}
		})
	}
}

func TestValidateCapacityScalingRules(t *testing.T) {
	replicas := agentsv1alpha1.CapacityScalingPolicy{Type: agentsv1alpha1.ReplicasScalingPolicy, Value: 1, PeriodSeconds: 1}
	percent := agentsv1alpha1.CapacityScalingPolicy{Type: agentsv1alpha1.PercentScalingPolicy, Value: 150, PeriodSeconds: 1800}
	tests := []struct {
		name       string
		up, down   *agentsv1alpha1.CapacityScalingRules
		wantFields []string
	}{
		{
			name: "omitted selection and empty policies",
			up:   &agentsv1alpha1.CapacityScalingRules{Policies: []agentsv1alpha1.CapacityScalingPolicy{percent}},
			down: &agentsv1alpha1.CapacityScalingRules{Policies: []agentsv1alpha1.CapacityScalingPolicy{}},
		},
		{
			name: "disabled with or without policies",
			up:   &agentsv1alpha1.CapacityScalingRules{SelectPolicy: ptr.To(agentsv1alpha1.DisabledPolicySelect)},
			down: &agentsv1alpha1.CapacityScalingRules{
				SelectPolicy: ptr.To(agentsv1alpha1.DisabledPolicySelect),
				Policies:     []agentsv1alpha1.CapacityScalingPolicy{replicas},
			},
		},
		{
			name: "ten policies per direction and both period bounds",
			up: &agentsv1alpha1.CapacityScalingRules{
				SelectPolicy: ptr.To(agentsv1alpha1.MaxChangePolicySelect),
				Policies:     slices.Repeat([]agentsv1alpha1.CapacityScalingPolicy{replicas, percent}, 5),
			},
			down: &agentsv1alpha1.CapacityScalingRules{
				SelectPolicy: ptr.To(agentsv1alpha1.MinChangePolicySelect),
				Policies:     slices.Repeat([]agentsv1alpha1.CapacityScalingPolicy{percent, replicas}, 5),
			},
		},
		{
			name: "eleven policies",
			down: &agentsv1alpha1.CapacityScalingRules{
				Policies: slices.Repeat([]agentsv1alpha1.CapacityScalingPolicy{replicas}, 11),
			},
			wantFields: []string{"spec.capacityPolicy.scaleDown.policies"},
		},
		{
			name: "unknown selection without policies and invalid disabled policy",
			up:   &agentsv1alpha1.CapacityScalingRules{SelectPolicy: ptr.To(agentsv1alpha1.ScalingPolicySelect("Unknown"))},
			down: &agentsv1alpha1.CapacityScalingRules{
				SelectPolicy: ptr.To(agentsv1alpha1.DisabledPolicySelect),
				Policies:     []agentsv1alpha1.CapacityScalingPolicy{replicas, {Type: "Unknown", Value: -1, PeriodSeconds: 1801}},
			},
			wantFields: []string{
				"spec.capacityPolicy.scaleUp.selectPolicy",
				"spec.capacityPolicy.scaleDown.policies[1].type",
				"spec.capacityPolicy.scaleDown.policies[1].value",
				"spec.capacityPolicy.scaleDown.policies[1].periodSeconds",
			},
		},
		{
			name: "missing required policy fields",
			up:   &agentsv1alpha1.CapacityScalingRules{Policies: []agentsv1alpha1.CapacityScalingPolicy{{}}},
			wantFields: []string{
				"spec.capacityPolicy.scaleUp.policies[0].type",
				"spec.capacityPolicy.scaleUp.policies[0].value",
				"spec.capacityPolicy.scaleUp.policies[0].periodSeconds",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &agentsv1alpha1.CapacityPolicy{TargetAvailable: intstr.FromInt32(10), ScaleUp: tt.up, ScaleDown: tt.down}
			before := policy.DeepCopy()
			errs := validateCapacityPolicy(policy, 50, field.NewPath("spec", "capacityPolicy"))
			assert.Equal(t, before, policy)
			var fields []string
			for _, err := range errs {
				fields = append(fields, err.Field)
			}
			assert.ElementsMatch(t, tt.wantFields, fields)
		})
	}
}

func int32Ptr(v int32) *int32 {
	return &v
}

func intOrStrPtr(v intstr.IntOrString) *intstr.IntOrString {
	return &v
}

// ---------------------------------------------------------------------------
// Path and Enabled tests
// ---------------------------------------------------------------------------

func TestPath(t *testing.T) {
	h := &PoolAutoscalerValidatingHandler{}
	assert.Equal(t, "/validate-poolautoscaler", h.Path())
}

func TestEnabled(t *testing.T) {
	h := &PoolAutoscalerValidatingHandler{}
	assert.True(t, h.Enabled())
}

// ---------------------------------------------------------------------------
// Handle tests
// ---------------------------------------------------------------------------

func TestHandle(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)
	decoder := admission.NewDecoder(scheme)

	// A legacy manifest must round-trip without gaining rate limits.
	validPA := &agentsv1alpha1.PoolAutoscaler{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(`
apiVersion: agents.kruise.io/v1alpha1
kind: PoolAutoscaler
metadata: {name: test-pa, namespace: default}
spec:
  scaleTargetRef: {kind: SandboxSet, name: test-sbs}
  maxReplicas: 50
  capacityPolicy:
    targetAvailable: 10
    scaleUp: {stabilizationWindowSeconds: 60}
    scaleDown: {stabilizationWindowSeconds: 300}
`), validPA))
	legacyJSON, err := json.Marshal(validPA)
	require.NoError(t, err)
	require.NotContains(t, string(legacyJSON), "selectPolicy")
	require.NotContains(t, string(legacyJSON), "policies")

	invalidLimits := validPA.DeepCopy()
	invalidLimits.Spec.CapacityPolicy.ScaleUp.SelectPolicy = ptr.To(agentsv1alpha1.ScalingPolicySelect("Unknown"))
	invalidLimits.Spec.CapacityPolicy.ScaleDown.Policies = []agentsv1alpha1.CapacityScalingPolicy{
		{Type: agentsv1alpha1.ReplicasScalingPolicy, Value: 5, PeriodSeconds: 300},
		{Type: agentsv1alpha1.PercentScalingPolicy, Value: 10, PeriodSeconds: 0},
	}

	invalidPA := &agentsv1alpha1.PoolAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pa", Namespace: "default"},
		Spec: agentsv1alpha1.PoolAutoscalerSpec{
			ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
				Kind: "SandboxSet",
				Name: "test-sbs",
			},
			MaxReplicas: 0, // invalid: must be > 0
		},
	}

	tests := []struct {
		name          string
		pa            *agentsv1alpha1.PoolAutoscaler
		rawBytes      []byte // if non-nil, use these raw bytes instead of encoding pa
		expectAllowed bool
		expectCode    int32 // 0 means do not check
		expectFields  []string
	}{
		{
			name:          "valid PoolAutoscaler - allowed",
			pa:            validPA,
			expectAllowed: true,
		},
		{
			name:       "invalid scaling rules in both directions",
			pa:         invalidLimits,
			expectCode: 422,
			expectFields: []string{
				"spec.capacityPolicy.scaleUp.selectPolicy",
				"spec.capacityPolicy.scaleDown.policies[1].periodSeconds",
			},
		},
		{
			name:          "invalid PoolAutoscaler - denied with 422",
			pa:            invalidPA,
			expectAllowed: false,
			expectCode:    422,
		},
		{
			name:          "decode error - returns 400",
			rawBytes:      []byte("invalid json"),
			expectAllowed: false,
			expectCode:    400,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// No field index registered: the webhook must work without the
			// controller-registered index (e.g. when the feature gate is off).
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			h := &PoolAutoscalerValidatingHandler{
				Client:  fc,
				Decoder: decoder,
			}

			var raw []byte
			if tt.rawBytes != nil {
				raw = tt.rawBytes
			} else {
				var err error
				raw, err = json.Marshal(tt.pa)
				require.NoError(t, err)
			}

			for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
				t.Run(string(operation), func(t *testing.T) {
					req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
						Operation: operation,
						Object:    runtime.RawExtension{Raw: raw},
					}}
					if operation == admissionv1.Update {
						req.OldObject.Raw = legacyJSON
					}
					resp := h.Handle(context.Background(), req)
					assert.Equal(t, tt.expectAllowed, resp.Allowed)
					assert.Empty(t, resp.Patches)
					if tt.expectCode != 0 {
						require.NotNil(t, resp.Result)
						assert.Equal(t, tt.expectCode, resp.Result.Code)
						for _, path := range tt.expectFields {
							assert.Contains(t, resp.Result.Message, path)
						}
					}
				})
			}
		})
	}
}

// ---------------------------------------------------------------------------
// validateOneToOne tests
// ---------------------------------------------------------------------------

func TestValidateOneToOne(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)

	makePA := func(name, sbsName string) *agentsv1alpha1.PoolAutoscaler {
		return &agentsv1alpha1.PoolAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: sbsName,
				},
				MaxReplicas: 50,
			},
		}
	}

	tests := []struct {
		name        string
		existingPAs []client.Object
		targetPA    *agentsv1alpha1.PoolAutoscaler
		expectError string
	}{
		{
			name:        "no conflict - empty list",
			existingPAs: nil,
			targetPA:    makePA("test-pa", "test-sbs"),
			expectError: "",
		},
		{
			name: "conflict - another PA targeting same SandboxSet",
			existingPAs: []client.Object{
				makePA("other-pa", "test-sbs"),
			},
			targetPA:    makePA("test-pa", "test-sbs"),
			expectError: "already managed by PoolAutoscaler",
		},
		{
			name: "skip self on update - no conflict",
			existingPAs: []client.Object{
				makePA("test-pa", "test-sbs"),
			},
			targetPA:    makePA("test-pa", "test-sbs"),
			expectError: "",
		},
		{
			name: "different SandboxSet targets - no conflict",
			existingPAs: []client.Object{
				makePA("other-pa", "other-sbs"),
			},
			targetPA:    makePA("test-pa", "test-sbs"),
			expectError: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// No field index registered: validateOneToOne lists and filters
			// manually so it works without the controller-registered index.
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.existingPAs...).Build()
			h := &PoolAutoscalerValidatingHandler{Client: fc}
			errList := h.validateOneToOne(context.Background(), tt.targetPA)
			if tt.expectError == "" {
				assert.Empty(t, errList)
			} else {
				require.NotEmpty(t, errList)
				found := false
				for _, e := range errList {
					if strings.Contains(e.Error(), tt.expectError) {
						found = true
						break
					}
				}
				assert.True(t, found, "expected error containing %q, got: %v", tt.expectError, errList)
			}
		})
	}

	t.Run("client list error - returns InternalError", func(t *testing.T) {
		// Use a scheme without agentsv1alpha1 to cause a List error
		bareScheme := runtime.NewScheme()
		_ = clientgoscheme.AddToScheme(bareScheme)
		fc := fake.NewClientBuilder().WithScheme(bareScheme).Build()
		h := &PoolAutoscalerValidatingHandler{Client: fc}
		targetPA := makePA("test-pa", "test-sbs")
		errList := h.validateOneToOne(context.Background(), targetPA)
		assert.NotEmpty(t, errList)
		found := false
		for _, e := range errList {
			if strings.Contains(e.Error(), "failed to list PoolAutoscalers") {
				found = true
				break
			}
		}
		assert.True(t, found, "expected internal error about failed list, got: %v", errList)
	})
}

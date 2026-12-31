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

// Package scalingpolicy validates capacity rate limits for admission and reconciliation.
package scalingpolicy

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/util/validation/field"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

const (
	// MaxPeriodSeconds is the longest rolling window supported by a capacity policy.
	MaxPeriodSeconds = 1800
	maxPolicies      = 10
)

// Validate checks one direction's rate limits, including any policies retained
// while scaling is disabled. The webhook validates the cooldown separately.
func Validate(rules *agentsv1alpha1.CapacityScalingRules, path *field.Path) field.ErrorList {
	if rules == nil {
		return nil
	}

	var errs field.ErrorList
	selections := []agentsv1alpha1.ScalingPolicySelect{
		agentsv1alpha1.MaxChangePolicySelect, agentsv1alpha1.MinChangePolicySelect, agentsv1alpha1.DisabledPolicySelect,
	}
	if rules.SelectPolicy != nil && !slices.Contains(selections, *rules.SelectPolicy) {
		errs = append(errs, field.NotSupported(path.Child("selectPolicy"), *rules.SelectPolicy, selections))
	}

	policiesPath := path.Child("policies")
	if len(rules.Policies) > maxPolicies {
		return append(errs, field.TooMany(policiesPath, len(rules.Policies), maxPolicies))
	}
	types := []agentsv1alpha1.ScalingPolicyType{agentsv1alpha1.ReplicasScalingPolicy, agentsv1alpha1.PercentScalingPolicy}
	for i, policy := range rules.Policies {
		p := policiesPath.Index(i)
		if policy.Type == "" {
			errs = append(errs, field.Required(p.Child("type"), "type is required"))
		} else if !slices.Contains(types, policy.Type) {
			errs = append(errs, field.NotSupported(p.Child("type"), policy.Type, types))
		}
		if policy.Value <= 0 {
			errs = append(errs, field.Invalid(p.Child("value"), policy.Value, "must be greater than 0"))
		}
		if policy.PeriodSeconds < 1 || policy.PeriodSeconds > MaxPeriodSeconds {
			errs = append(errs, field.Invalid(p.Child("periodSeconds"), policy.PeriodSeconds,
				fmt.Sprintf("must be >= 1 and <= %d", MaxPeriodSeconds)))
		}
	}
	return errs
}

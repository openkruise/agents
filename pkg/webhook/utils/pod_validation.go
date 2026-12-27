/*
Copyright 2025 The Kruise Authors.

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

package util

import (
	corev1 "k8s.io/api/core/v1"
	corevalidation "k8s.io/kubernetes/pkg/apis/core/validation"
	"k8s.io/utils/ptr"
)

var (
	DefaultPodValidationOptions = corevalidation.PodValidationOptions{
		AllowInvalidPodDeletionCost:                       true,
		AllowIndivisibleHugePagesValues:                   true,
		AllowInvalidLabelValueInSelector:                  true,
		AllowInvalidTopologySpreadConstraintLabelSelector: true,
		ResourceIsPod: false,
	}
)

// SetDefaultTerminationGracePeriod sets the Kubernetes default on template if
// terminationGracePeriodSeconds is unset. The mutating webhooks leave the field
// unset, but the core Pod validation requires it. Pass a copy of the admitted
// template, because a validating webhook must not change the object.
func SetDefaultTerminationGracePeriod(template *corev1.PodTemplateSpec) {
	if template.Spec.TerminationGracePeriodSeconds == nil {
		template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(corev1.DefaultTerminationGracePeriodSeconds))
	}
}

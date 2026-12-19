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

package util

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

// reclaimIncompatibleContents are the persistentContents values a Reclaim pause
// strategy cannot honor. The Pod is dropped on pause and the resume adopts a donor
// Pod from the pool, which carries neither the original memory image nor the
// original IP; "filesystem" is fine because it is exactly what the on-demand CSI
// re-mount restores.
var reclaimIncompatibleContents = map[string]struct{}{
	"memory": {},
	"ip":     {},
}

// ValidateReclaimPauseStrategy rejects the combinations a Reclaim pause strategy
// cannot honor once the sandbox resumes.
//
// These checks live in a webhook rather than in CEL on the CRD because
// volumeClaimTemplates is emitted by controller-gen with
// x-kubernetes-preserve-unknown-fields and no declared type, and the API server's
// CEL compiler refuses to resolve an untyped field — a rule mentioning it makes the
// whole CRD uninstallable. The equivalent persistentContents rule is also expressed
// as CEL on SandboxSpec, and is repeated here so a pool is rejected when it is
// defined rather than later, when each Sandbox it creates fails to be admitted.
//
// fldPath is the path of the spec being validated; the reported errors point at the
// offending sibling fields.
func ValidateReclaimPauseStrategy(
	pauseStrategy *agentsv1alpha1.PauseStrategy,
	volumeClaimTemplateCount int,
	template *corev1.PodTemplateSpec,
	persistentContents []string,
	fldPath *field.Path,
) field.ErrorList {
	if pauseStrategy == nil || pauseStrategy.Type != agentsv1alpha1.PauseStrategyReclaim {
		return nil
	}

	var errList field.ErrorList
	if volumeClaimTemplateCount > 0 {
		errList = append(errList, field.Forbidden(fldPath.Child("volumeClaimTemplates"),
			"pauseStrategy.type=Reclaim resumes by adopting a warm Pod from the pool, and pod.spec.volumes is immutable, so PVC-backed volumes can never be re-attached to the adopted Pod"))
	}
	if utils.PodTemplateHasPVC(template) {
		errList = append(errList, field.Forbidden(fldPath.Child("template", "spec", "volumes"),
			"pauseStrategy.type=Reclaim cannot reattach PVC volumes to an adopted Pod"))
	}
	for _, content := range persistentContents {
		if _, ok := reclaimIncompatibleContents[content]; ok {
			errList = append(errList, field.Forbidden(fldPath.Child("persistentContents"),
				"pauseStrategy.type=Reclaim cannot preserve "+content+": the Pod is dropped on pause and a donor Pod from the pool has neither the original memory image nor the original IP"))
			break
		}
	}
	if pauseStrategy.HibernateStrategy != nil {
		errList = append(errList, field.Forbidden(fldPath.Child("pauseStrategy", "hibernateStrategy"),
			"hibernateStrategy is only valid with pauseStrategy.type=Hibernate"))
	}
	return errList
}

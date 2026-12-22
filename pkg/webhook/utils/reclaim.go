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

// ValidateReclaimPauseStrategy rejects incompatible fields on a pool or template
// before it creates a Sandbox. CEL on SandboxSpec covers persistentContents,
// but cannot inspect the untyped volumeClaimTemplates field.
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
		if content == "memory" || content == "ip" {
			errList = append(errList, field.Forbidden(fldPath.Child("persistentContents"),
				"pauseStrategy.type=Reclaim cannot preserve "+content+": the Pod is dropped on pause and a donor Pod from the pool has neither the original memory image nor the original IP"))
			break
		}
	}
	if pauseStrategy.HibernateStrategy != nil {
		errList = append(errList, field.Forbidden(fldPath.Child("pauseStrategy", "hibernateStrategy"),
			"hibernateStrategy is not valid with pauseStrategy.type=Reclaim"))
	}
	return errList
}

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

package revision

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/rand"
)

// HashData returns the short, label-safe revision hash of data.
func HashData(data []byte) string {
	shaSum := sha256.Sum256(data)
	hexStr := fmt.Sprintf("%x", shaSum)
	if len(hexStr) > 9 {
		hexStr = hexStr[:9]
	}
	return rand.SafeEncodeString(hexStr)
}

// HashPodTemplate returns the full and immutable hashes of a Pod template.
// The immutable hash excludes labels, annotations, and the images and resources
// of regular and init containers. A nil template returns two empty hashes.
func HashPodTemplate(template *corev1.PodTemplateSpec) (string, string) {
	if template == nil {
		return "", ""
	}

	fullHash := hashPodTemplate(template)
	immutable := template.DeepCopy()
	immutable.Labels = nil
	immutable.Annotations = nil
	for i := range immutable.Spec.Containers {
		container := &immutable.Spec.Containers[i]
		container.Image = ""
		container.Resources = corev1.ResourceRequirements{}
	}
	for i := range immutable.Spec.InitContainers {
		container := &immutable.Spec.InitContainers[i]
		container.Image = ""
		container.Resources = corev1.ResourceRequirements{}
	}
	return fullHash, hashPodTemplate(immutable)
}

func hashPodTemplate(template *corev1.PodTemplateSpec) string {
	data, err := json.Marshal(*template)
	if err != nil {
		// Preserve the legacy hash of empty input when encoding fails.
		return HashData(nil)
	}
	return HashData(data)
}

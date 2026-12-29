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

package expectations

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// resourceVersionExpectation usage:
// 1. Observed in pkg/cache/controllers, the final step of selecting an object from the informer.
// 2. Expects when sandbox state changes, including claim, pause, resume, delete, etc.
// 3. Always check satisfied after select.
// 4. Use functions like ResourceVersionExpectationSatisfied, don't call IsSatisfied directly.
var resourceVersionExpectation = NewResourceVersionExpectation()

func ExpectedResourceVersion(obj metav1.Object) string {
	return resourceVersionExpectation.ExpectedVersion(obj)
}

func ResourceVersionExpectationObserve(obj metav1.Object) {
	resourceVersionExpectation.Observe(obj)
}

func ResourceVersionExpectationExpect(obj metav1.Object) {
	resourceVersionExpectation.Expect(obj)
}

func ResourceVersionExpectationDelete(obj metav1.Object) {
	resourceVersionExpectation.Delete(obj)
}

func ResourceVersionExpectationSatisfied(obj metav1.Object) bool {
	satisfied, sinceFirstUnsatisfied := resourceVersionExpectation.IsSatisfied(obj)
	if sinceFirstUnsatisfied > ExpectationTimeout {
		ResourceVersionExpectationDelete(obj)
		return true
	}
	return satisfied
}

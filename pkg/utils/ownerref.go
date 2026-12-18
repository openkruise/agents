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

package utils

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

// IsSandboxOwnerReference reports whether ref points at a Sandbox in this API group.
// The group is matched on APIVersion rather than the whole string so objects created
// under a different served version of the same group still resolve.
func IsSandboxOwnerReference(ref *metav1.OwnerReference) bool {
	if ref == nil || ref.Kind != agentsv1alpha1.SandboxControllerKind.Kind {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == agentsv1alpha1.GroupVersion.Group
}

// GetSandboxOwnerReference returns the first Sandbox owner reference of obj.
func GetSandboxOwnerReference(obj metav1.Object) *metav1.OwnerReference {
	if obj == nil {
		return nil
	}
	refs := obj.GetOwnerReferences()
	for i := range refs {
		if IsSandboxOwnerReference(&refs[i]) {
			return &refs[i]
		}
	}
	return nil
}

// GetSandboxControllerOwnerReference returns obj's controller owner reference when
// it points at a Sandbox.
func GetSandboxControllerOwnerReference(obj metav1.Object) *metav1.OwnerReference {
	ref := metav1.GetControllerOf(obj)
	if !IsSandboxOwnerReference(ref) {
		return nil
	}
	return ref
}

// IsPodOwnedBySandbox reports whether pod is controlled by box.
func IsPodOwnedBySandbox(pod *corev1.Pod, box *agentsv1alpha1.Sandbox) bool {
	if pod == nil || box == nil {
		return false
	}
	ref := GetSandboxControllerOwnerReference(pod)
	return ref != nil && ref.UID == box.UID && ref.Name == box.Name
}

// SandboxKeyForPod maps a Pod back to the Sandbox that owns it.
//
// It reads the controller ownerReference instead of assuming the Pod is named after
// its Sandbox, since a Pod's name is immutable and is not required to match the
// Sandbox that owns it. Pods with no Sandbox controller ownerReference fall back to
// their own name so the event is still delivered rather than silently dropped.
func SandboxKeyForPod(obj client.Object) types.NamespacedName {
	key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
	if ref := GetSandboxControllerOwnerReference(obj); ref != nil {
		key.Name = ref.Name
	}
	return key
}

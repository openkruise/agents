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
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func TestSandboxKeyForPod(t *testing.T) {
	ownedBy := func(refs ...metav1.OwnerReference) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "donor-pod",
				Namespace:       "default",
				OwnerReferences: refs,
			},
		}
	}
	sandboxRef := func(name, apiVersion string, controller bool) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion: apiVersion,
			Kind:       agentsv1alpha1.SandboxControllerKind.Kind,
			Name:       name,
			UID:        "sandbox-uid",
			Controller: ptr.To(controller),
		}
	}
	currentAPIVersion := agentsv1alpha1.GroupVersion.String()

	tests := []struct {
		name     string
		pod      *corev1.Pod
		expected types.NamespacedName
	}{
		{
			name:     "controller ownerReference wins over a differing Pod name",
			pod:      ownedBy(sandboxRef("original-sandbox", currentAPIVersion, true)),
			expected: types.NamespacedName{Namespace: "default", Name: "original-sandbox"},
		},
		{
			name:     "controller ownerReference matching the Pod name is unchanged",
			pod:      ownedBy(sandboxRef("donor-pod", currentAPIVersion, true)),
			expected: types.NamespacedName{Namespace: "default", Name: "donor-pod"},
		},
		{
			name:     "a different served version of the same group still resolves",
			pod:      ownedBy(sandboxRef("original-sandbox", agentsv1alpha1.GroupVersion.Group+"/v1beta1", true)),
			expected: types.NamespacedName{Namespace: "default", Name: "original-sandbox"},
		},
		{
			name:     "the Sandbox ownerReference is picked out of several owners",
			pod:      ownedBy(metav1.OwnerReference{APIVersion: "v1", Kind: "Node", Name: "node-1"}, sandboxRef("original-sandbox", currentAPIVersion, true)),
			expected: types.NamespacedName{Namespace: "default", Name: "original-sandbox"},
		},
		{
			name:     "non-controller Sandbox ownerReference falls back to the Pod name",
			pod:      ownedBy(sandboxRef("original-sandbox", currentAPIVersion, false)),
			expected: types.NamespacedName{Namespace: "default", Name: "donor-pod"},
		},
		{
			name:     "Sandbox ownerReference from another group falls back to the Pod name",
			pod:      ownedBy(sandboxRef("original-sandbox", "example.com/v1", true)),
			expected: types.NamespacedName{Namespace: "default", Name: "donor-pod"},
		},
		{
			name: "controller ownerReference of another kind falls back to the Pod name",
			pod: ownedBy(metav1.OwnerReference{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       "some-rs",
				UID:        "rs-uid",
				Controller: ptr.To(true),
			}),
			expected: types.NamespacedName{Namespace: "default", Name: "donor-pod"},
		},
		{
			name:     "empty APIVersion falls back to the Pod name",
			pod:      ownedBy(sandboxRef("original-sandbox", "", true)),
			expected: types.NamespacedName{Namespace: "default", Name: "donor-pod"},
		},
		{
			name:     "no ownerReference falls back to the Pod name",
			pod:      ownedBy(),
			expected: types.NamespacedName{Namespace: "default", Name: "donor-pod"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, SandboxKeyForPod(tt.pod))
		})
	}
}

func TestIsPodOwnedBySandbox(t *testing.T) {
	const (
		sandboxName = "test-sandbox"
		sandboxUID  = types.UID("sandbox-uid")
	)
	sandboxRef := func(name string, uid types.UID, controller bool) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion: agentsv1alpha1.SchemeGroupVersion.String(),
			Kind:       agentsv1alpha1.SandboxControllerKind.Kind,
			Name:       name,
			UID:        uid,
			Controller: ptr.To(controller),
		}
	}
	podWith := func(refs ...metav1.OwnerReference) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "bound-pod",
				Namespace:       "default",
				OwnerReferences: refs,
			},
		}
	}

	tests := []struct {
		name     string
		pod      *corev1.Pod
		box      *agentsv1alpha1.Sandbox
		expected bool
	}{
		{
			name:     "controlled by matching sandbox",
			pod:      podWith(sandboxRef(sandboxName, sandboxUID, true)),
			box:      &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, UID: sandboxUID}},
			expected: true,
		},
		{
			name: "owner reference from another served version of the same group",
			pod: podWith(metav1.OwnerReference{
				APIVersion: agentsv1alpha1.GroupVersion.Group + "/v1beta1",
				Kind:       agentsv1alpha1.SandboxControllerKind.Kind,
				Name:       sandboxName,
				UID:        sandboxUID,
				Controller: ptr.To(true),
			}),
			box:      &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, UID: sandboxUID}},
			expected: true,
		},
		{
			name:     "different sandbox uid",
			pod:      podWith(sandboxRef(sandboxName, "old-uid", true)),
			box:      &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, UID: sandboxUID}},
			expected: false,
		},
		{
			name:     "different sandbox name",
			pod:      podWith(sandboxRef("other-sandbox", sandboxUID, true)),
			box:      &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, UID: sandboxUID}},
			expected: false,
		},
		{
			name:     "non-controller ownerReference",
			pod:      podWith(sandboxRef(sandboxName, sandboxUID, false)),
			box:      &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, UID: sandboxUID}},
			expected: false,
		},
		{
			name:     "nil pod",
			box:      &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, UID: sandboxUID}},
			expected: false,
		},
		{
			name:     "nil sandbox",
			pod:      podWith(sandboxRef(sandboxName, sandboxUID, true)),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsPodOwnedBySandbox(tt.pod, tt.box))
		})
	}
}

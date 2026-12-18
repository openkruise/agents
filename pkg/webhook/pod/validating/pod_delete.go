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
	"fmt"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

const (
	subResourceEviction      = "eviction"
	garbageCollectorUsername = "system:serviceaccount:kube-system:generic-garbage-collector"
)

type PodValidatingHandler struct {
	Client  client.Client
	Decoder admission.Decoder
}

// +kubebuilder:webhook:path=/validate-pod-delete,mutating=false,failurePolicy=ignore,sideEffects=None,admissionReviewVersions=v1;v1beta1,groups=core,resources=pods,verbs=delete,versions=v1,name=v-pod-delete.kb.io
// +kubebuilder:webhook:path=/validate-pod-delete,mutating=false,failurePolicy=ignore,sideEffects=None,admissionReviewVersions=v1;v1beta1,groups=core,resources=pods/eviction,verbs=create,versions=v1,name=v-pod-eviction.kb.io

func (h *PodValidatingHandler) Path() string {
	return "/validate-pod-delete"
}

func (h *PodValidatingHandler) Enabled() bool {
	return true
}

func (h *PodValidatingHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	// Allow sandbox controller to delete pods without restriction
	if req.UserInfo.Username == utils.GetSandboxControllerUsername() {
		return admission.Allowed("")
	}
	// Allow Kubernetes garbage collector to cascade-delete owned pods.
	// KCM GC verifies owner absence/deletion directly against the API server
	// before deleting dependents, whereas this webhook's informer cache may lag
	// behind Sandbox deletion and cause spurious 403 denials and GC throttling.
	if req.Operation == admissionv1.Delete && req.UserInfo.Username == garbageCollectorUsername {
		return admission.Allowed("")
	}

	var pod *corev1.Pod
	var err error

	switch req.Operation {
	case admissionv1.Delete:
		pod = &corev1.Pod{}
		if err = h.Decoder.DecodeRaw(req.OldObject, pod); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}

	case admissionv1.Create:
		// Only handle eviction subresource
		if req.SubResource != subResourceEviction {
			return admission.Allowed("")
		}
		// Decode eviction request
		eviction := &policyv1.Eviction{}
		if err = h.Decoder.Decode(req, eviction); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		// Get the pod being evicted
		pod = &corev1.Pod{}
		podKey := types.NamespacedName{
			Namespace: req.Namespace,
			Name:      req.Name,
		}
		if err = h.Client.Get(ctx, podKey, pod); err != nil {
			// If pod not found, allow eviction
			return admission.Allowed("")
		}
	default:
		// Allow other operations
		return admission.Allowed("")
	}
	// If pod is already being deleted, allow
	if !pod.DeletionTimestamp.IsZero() {
		return admission.Allowed("")
	}
	// Check if this pod was created by sandbox controller
	if pod.Labels[utils.PodLabelCreatedBy] != utils.CreatedBySandbox {
		// Not created by sandbox, allow deletion/eviction
		return admission.Allowed("")
	}
	// Find the owner reference to sandbox
	sandboxOwner := utils.GetSandboxOwnerReference(pod)
	if sandboxOwner == nil {
		// No sandbox owner reference found, allow deletion/eviction
		return admission.Allowed("")
	}
	// Check if the sandbox exists and is not being deleted. The key is taken from the
	// ownerReference rather than derived from the Pod's own name: a Pod's name is
	// immutable and is not required to match the Sandbox that owns it, so deriving it
	// would look up the wrong object — or nothing at all.
	sandbox := &agentsv1alpha1.Sandbox{}
	sandboxKey := types.NamespacedName{
		Namespace: pod.Namespace,
		Name:      sandboxOwner.Name,
	}
	if err = h.Client.Get(ctx, sandboxKey, sandbox); err != nil {
		// Sandbox not found, allow deletion/eviction
		return admission.Allowed("")
	}
	if sandbox.UID != sandboxOwner.UID {
		// The ownerReference names a Sandbox that has since been recreated, so this
		// Pod is an orphan of an earlier generation; allow deletion (typically by the
		// GC controller) so it can be reclaimed.
		return admission.Allowed("")
	}
	if sandbox.DeletionTimestamp.IsZero() {
		// Sandbox exists and is not being deleted, deny pod deletion/eviction
		return admission.Denied(fmt.Sprintf(
			"cannot delete/evict pod %s/%s: corresponding sandbox exists. "+
				"Please delete the sandbox instead",
			pod.Namespace, pod.Name,
		))
	}
	return admission.Allowed("")
}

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
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

// TemplateBuildID returns an ordered UUIDv4 for template fixtures.
func TemplateBuildID(n int) string {
	return fmt.Sprintf("%08x-0000-4000-8000-000000000000", n)
}

// NewTemplateVersion returns a submitted Build retained during deletion.
func NewTemplateVersion(namespace, name, id string, phase api.SandboxTemplateBuildPhase, created int64) *api.SandboxTemplate {
	resources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("512Mi")}
	container := corev1.Container{Name: sandboxtemplate.BuildContainerName, Image: "busybox:1.37",
		Resources: corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()}}
	return &api.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "st-" + id, UID: types.UID(id + "-uid"),
			CreationTimestamp: metav1.NewTime(time.Unix(created, 0)), Labels: map[string]string{api.LabelTemplateName: name}, Finalizers: []string{"test/retain"}},
		Spec:   api.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{container}}}},
		Status: api.SandboxTemplateStatus{Phase: phase},
	}
}

// CreateBuildWorker supplies the UIDs and running worker normally provided by
// the API server and controllers for an existing Draft in a fake client.
func CreateBuildWorker(t *testing.T, c client.Client, v *api.SandboxTemplate, runtimeURL string) *api.Sandbox {
	t.Helper()
	if v.UID == "" {
		v.UID = types.UID(v.Name + "-uid")
		require.NoError(t, c.Update(t.Context(), v))
	}
	v.Status.Phase, v.Status.ObservedGeneration = api.SandboxTemplatePhaseInitializing, v.Generation
	require.NoError(t, c.Status().Update(t.Context(), v))
	box := &api.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: v.Namespace, Name: v.Name, UID: types.UID(v.Name + "-sandbox"),
			Labels:          maps.Clone(v.Labels),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, api.SandboxTemplateControllerKind)},
			Annotations:     map[string]string{api.AnnotationRuntimeURL: runtimeURL},
		},
		Spec: api.SandboxSpec{
			Runtimes:                v.Spec.Runtimes,
			EmbeddedSandboxTemplate: api.EmbeddedSandboxTemplate{Template: v.Spec.Template.DeepCopy()},
		},
	}
	delete(box.Labels, api.LabelTemplateName)
	box.Spec.Template.Spec.Containers[0].Image = "registry.example/pause:v1"
	require.NoError(t, c.Create(t.Context(), box))
	box.Status = api.SandboxStatus{
		Phase: api.SandboxRunning, ObservedGeneration: box.Generation,
		Conditions: []metav1.Condition{{Type: string(api.SandboxConditionReady), Status: metav1.ConditionTrue}},
		PodInfo:    api.PodInfo{Name: v.Name + "-worker", PodIP: "127.0.0.1", PodUID: types.UID(v.Name + "-pod")},
	}
	require.NoError(t, c.Status().Update(t.Context(), box))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: v.Namespace, Name: box.Status.PodInfo.Name, UID: box.Status.PodInfo.PodUID,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, api.GroupVersion.WithKind("Sandbox"))},
	}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	require.NoError(t, c.Create(t.Context(), pod))
	return box
}

// NewInitRecorder serves POST /init and returns a snapshot function safe for
// concurrent probes. A nil onInit returns 204 without changing backend state.
func NewInitRecorder(t *testing.T, onInit func(context.Context) int) (url string, requests func() []runtimeconfig.InitRuntimeOptions) {
	t.Helper()
	var mu sync.Mutex
	var received []runtimeconfig.InitRuntimeOptions
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/init" {
			t.Error("unexpected runtime endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var opts runtimeconfig.InitRuntimeOptions
		if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
			t.Errorf("decode runtime init: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, opts)
		mu.Unlock()
		status := http.StatusNoContent
		if onInit != nil {
			status = onInit(r.Context())
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server.URL, func() []runtimeconfig.InitRuntimeOptions {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(received)
	}
}

// NewReclaimHandoff builds a resuming receiver and a compatible donor.
// The three distinct names make accidental lookups by Sandbox name visible.
func NewReclaimHandoff() (receiver, donor *api.Sandbox, pod *corev1.Pod) {
	pool := &api.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: "default", UID: "pool-uid"}}
	receiver = &api.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: "receiver", Namespace: pool.Namespace, UID: "receiver-uid",
		Labels: map[string]string{api.LabelSandboxPool: pool.Name},
	}}
	receiver.Spec.PauseStrategy = &api.PauseStrategy{Type: api.PauseStrategyReclaim}
	receiver.Spec.Runtimes = []api.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
	receiver.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "main", Image: "busybox"}},
	}}
	receiver.Status.Phase = api.SandboxResuming
	receiver.Status.UpdateRevision, _ = revision.HashPodTemplate(receiver.Spec.Template)
	receiver.Status.Conditions = []metav1.Condition{{
		Type: string(api.SandboxConditionResumed), Status: metav1.ConditionFalse, Reason: api.SandboxResumeReasonCreatePod,
	}}

	donor = &api.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: "donor", Namespace: pool.Namespace, UID: "donor-uid", CreationTimestamp: metav1.Now(),
		Labels:          maps.Clone(receiver.Labels),
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, api.SandboxSetControllerKind)},
	}}
	donor.Spec.Runtimes = slices.Clone(receiver.Spec.Runtimes)
	donor.Spec.Template = receiver.Spec.Template.DeepCopy()
	donor.Status.Phase = api.SandboxRunning
	donor.Status.UpdateRevision = receiver.Status.UpdateRevision
	donor.Status.Conditions = []metav1.Condition{{
		Type: string(api.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Ready", LastTransitionTime: metav1.Now(),
	}}
	pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "warm-pod", Namespace: pool.Namespace, UID: "pod-uid",
			Labels:          map[string]string{api.PodLabelTemplateHash: donor.Status.UpdateRevision},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(donor, api.SandboxControllerKind)},
		},
		Spec: *donor.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.9",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	donor.Status.PodInfo = api.PodInfo{Name: pod.Name, PodIP: pod.Status.PodIP, PodUID: pod.UID}
	return receiver, donor, pod
}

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

package runtime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

func newStartupRaceTarget(t *testing.T, record string) (*api.Sandbox, *corev1.Pod, *k8sruntime.Scheme) {
	t.Helper()
	const podUID = "pod-uid"
	box := &api.Sandbox{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default", Name: "sandbox", UID: "sandbox-id", Generation: 1,
			Annotations: map[string]string{api.AnnotationInitRuntimeRequest: record},
		},
		Spec: api.SandboxSpec{StartupMode: api.StartupModeDeferred},
		Status: api.SandboxStatus{
			ObservedGeneration: 1, UpdateRevision: "r1", PodInfo: api.PodInfo{PodUID: podUID},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: box.Namespace, Name: box.Name, UID: podUID,
			Labels:          map[string]string{api.PodLabelTemplateHash: "r1"},
			OwnerReferences: []meta.OwnerReference{*meta.NewControllerRef(box, api.GroupVersion.WithKind("Sandbox"))},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app",
			ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
				Command: []string{"/bin/bash", utils.RunWithEnvsScript, "--probe", utils.StartupHealthReportArg, "--", "/app-health"},
			}}},
		}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "app", ContainerID: "old-container",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
	scheme := k8sruntime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return box, pod, scheme
}

func TestRecordStartupDeliveredRejectsLateRevision(t *testing.T) {
	ctx := t.Context()
	old, pod, scheme := newStartupRaceTarget(t, `{"skipInit":true,"startupAttempt":{"podUID":"pod-uid","revision":"r1","prepared":true}}`)
	// The same Pod has reached r2 after r1's preparation, before the r1 publisher records completion.
	current := old.DeepCopy()
	current.Generation = 2
	current.Status.ObservedGeneration = 2
	current.Status.UpdateRevision = "r2"
	pod.Labels[api.PodLabelTemplateHash] = "r2"
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current, pod).Build()
	require.Error(t, RecordStartupDelivered(ctx, old, cli), "late publication for r1 must not record delivery at r2")
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(old), current))
	req, err := GetInitRuntimeRequest(current)
	require.NoError(t, err)
	require.Equal(t, "r2", current.Status.UpdateRevision)
	require.False(t, req.StartupDelivered)
	require.NotNil(t, req.StartupAttempt)
	require.Equal(t, "r1", req.StartupAttempt.Revision)
}

func TestWaitForStartupHealthRejectsReceiptAfterContainerRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	box, pod, scheme := newStartupRaceTarget(t, `{"skipInit":true,"startupDelivered":true,"startupPodUID":"pod-uid","startupHealthPending":true}`)
	var mu sync.Mutex
	var challenge string
	var apiClient client.WithWatch
	var updateError error
	restarted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "missing challenge", 400)
				return
			}
			defer f.Close()
			data, err := io.ReadAll(f)
			if err != nil {
				http.Error(w, "failed read", 400)
				return
			}
			challenge = string(data)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// The old container wrote a valid receipt, then restarted. The receipt
		// remains in emptyDir while the informer has not observed the status event.
		if !restarted {
			p := &corev1.Pod{}
			updateError = apiClient.Get(ctx, client.ObjectKeyFromObject(pod), p)
			if updateError == nil {
				p.Status.ContainerStatuses[0].ContainerID = "new-container"
				updateError = apiClient.Status().Update(ctx, p)
			}
			if updateError != nil {
				http.Error(w, "failed fixture update", 500)
				return
			}
			restarted = true
		}
		_, _ = io.WriteString(w, challenge)
	}))
	defer server.Close()
	box.Annotations[api.AnnotationRuntimeURL] = server.URL
	apiClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, pod).Build()
	stale := pod.DeepCopy()
	cached := interceptor.NewClient(apiClient, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if p, ok := obj.(*corev1.Pod); ok && key == client.ObjectKeyFromObject(stale) {
			stale.DeepCopyInto(p)
			return nil
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	healthErr := WaitForStartupHealth(ctx, box, cached, apiClient)
	mu.Lock()
	restartObserved, fixtureErr := restarted, updateError
	mu.Unlock()
	require.NoError(t, fixtureErr)
	require.True(t, restartObserved)
	current := &api.Sandbox{}
	require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(box), current))
	req, err := GetInitRuntimeRequest(current)
	require.NoError(t, err)
	require.True(t, req.StartupHealthPending, "the old receipt must not clear health on the restarted container")
	p := &corev1.Pod{}
	require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(pod), p))
	require.Equal(t, "new-container", p.Status.ContainerStatuses[0].ContainerID)
	require.Error(t, healthErr)
}

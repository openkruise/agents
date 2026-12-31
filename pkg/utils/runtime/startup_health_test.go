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
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

func TestDeferredApplicationProbeReceipt(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join("..", "..", "agent-runtime", "run_with_envs.sh")
	write := func(name, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	probe := func(mode, command string) error {
		// #nosec G204 -- Known script and fixed test probe commands.
		cmd := exec.CommandContext(t.Context(), "/bin/bash", wrapper, "--probe", mode, "--", "/bin/bash", "-c", command)
		cmd.Env = append(os.Environ(), "SANDBOX_ENV_DIR="+dir, "SANDBOX_UID=sandbox-one", "SANDBOX_STARTUP_HEALTH_POD_UID=pod-one")
		return cmd.Run()
	}
	const request = "pod-one:01234567-0123-0123-0123-012345678901"
	write(".health_request", request)
	require.NoError(t, probe(utils.StartupHealthReportArg, "exit 17"), "prewarm exits without running the command")
	require.NoFileExists(t, filepath.Join(dir, ".health_receipt"))
	write(".env_ready", "sandbox-one")
	write("env.sh", "export DEFERRED_PROBE_FIXTURE='claim-env'\n")
	require.Error(t, probe(utils.StartupHealthReportArg, "exit 17"))
	require.NoFileExists(t, filepath.Join(dir, ".health_receipt"))
	write(".health_request", "pod-two:01234567-0123-0123-0123-012345678901")
	require.NoError(t, probe(utils.StartupHealthOnceArg, "exit 17"), "fallback is inactive for a different Pod")
	require.NoFileExists(t, filepath.Join(dir, ".health_receipt"))
	write(".health_request", request)
	require.NoError(t, probe(utils.StartupHealthOnceArg, `test "$DEFERRED_PROBE_FIXTURE" = claim-env`))
	receipt, err := os.ReadFile(filepath.Join(dir, ".health_receipt"))
	require.NoError(t, err)
	require.Equal(t, request, string(receipt))
	require.NoError(t, probe(utils.StartupHealthOnceArg, "exit 17"), "fallback stops after verifying this challenge")
	require.Error(t, probe(utils.StartupHealthReportArg, "exit 17"), "readiness is still checked after a successful receipt")
}

func TestWaitForDeferredStartupHealth(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		probe, instrumented, pass bool
	}{
		{name: "injected runtime probe does not gate delivery"},
		{name: "old workload probe cannot silently pass", probe: true},
		{name: "prewarm and stale receipts cannot pass", probe: true, instrumented: true},
		{name: "retries until a current receipt is observed", probe: true, instrumented: true, pass: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var request string
			reads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodPost {
					assert.Equal(t, utils.SandboxEnvClaimDir+"/.health_request", r.URL.Query().Get("path"))
					file, _, err := r.FormFile("file")
					if !assert.NoError(t, err) {
						return
					}
					defer file.Close()
					data, err := io.ReadAll(file)
					assert.NoError(t, err)
					request = string(data)
					assert.Contains(t, request, "pod:")
					w.WriteHeader(http.StatusNoContent)
					return
				}
				reads++
				assert.Equal(t, utils.SandboxEnvClaimDir+"/.health_receipt", r.URL.Query().Get("path"))
				if tt.pass && reads > 1 {
					_, _ = io.WriteString(w, request)
					return
				}
				_, _ = io.WriteString(w, "pod:00000000-0000-0000-0000-000000000000")
			}))
			defer server.Close()
			box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: "default", UID: "sandbox", Annotations: map[string]string{
				agentsv1alpha1.AnnotationInitRuntimeRequest: `{"skipInit":true}`, agentsv1alpha1.AnnotationRuntimeURL: server.URL,
			}}, Spec: agentsv1alpha1.SandboxSpec{StartupMode: agentsv1alpha1.StartupModeDeferred},
				Status: agentsv1alpha1.SandboxStatus{PodInfo: agentsv1alpha1.PodInfo{PodUID: "pod"}, UpdateRevision: "r1"}}
			cmd := []string{"/runtime-health"}
			if tt.probe {
				cmd = []string{"/bin/bash", utils.RunWithEnvsScript, "--probe"}
				if tt.instrumented {
					cmd = append(cmd, utils.StartupHealthReportArg)
				}
				cmd = append(cmd, "--", "/app-health")
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "pod",
				Labels: map[string]string{agentsv1alpha1.PodLabelTemplateHash: "r1"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.GroupVersion.WithKind("Sandbox"))}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: cmd}}}}}},
				Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ContainerID: "app-id", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
			scheme := runtime.NewScheme()
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, pod).Build()
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			require.NoError(t, RecordStartupDelivered(t.Context(), box, cli))
			budget := time.Second
			if !tt.pass {
				budget = 400 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), budget)
			defer cancel()
			err := WaitForStartupHealth(ctx, box, cli, cli)
			if tt.probe && !tt.pass {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			stored := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), stored))
			initRequest, err := GetInitRuntimeRequest(stored)
			require.NoError(t, err)
			require.True(t, initRequest.StartupDelivered, "health failure never unpublishes startup")
			require.Equal(t, tt.probe && !tt.pass, initRequest.StartupHealthPending)
		})
	}
}

func TestWaitForStartupHealthRejectsReceiptAfterContainerRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	const podUID = "pod-uid"
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "sandbox", UID: "sandbox-id", Generation: 1,
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationInitRuntimeRequest: `{"skipInit":true,"startupDelivered":true,"startupPodUID":"pod-uid","startupHealthPending":true}`,
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{StartupMode: agentsv1alpha1.StartupModeDeferred},
		Status: agentsv1alpha1.SandboxStatus{
			ObservedGeneration: 1, UpdateRevision: "r1", PodInfo: agentsv1alpha1.PodInfo{PodUID: podUID},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: box.Namespace, Name: box.Name, UID: podUID,
			Labels:          map[string]string{agentsv1alpha1.PodLabelTemplateHash: "r1"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.GroupVersion.WithKind("Sandbox"))},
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
	scheme := runtime.NewScheme()
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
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
				http.Error(w, "missing challenge", http.StatusBadRequest)
				return
			}
			defer f.Close()
			data, err := io.ReadAll(f)
			if err != nil {
				http.Error(w, "failed read", http.StatusBadRequest)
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
				http.Error(w, "failed fixture update", http.StatusInternalServerError)
				return
			}
			restarted = true
		}
		_, _ = io.WriteString(w, challenge)
	}))
	defer server.Close()
	box.Annotations[agentsv1alpha1.AnnotationRuntimeURL] = server.URL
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
	current := &agentsv1alpha1.Sandbox{}
	require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(box), current))
	req, err := GetInitRuntimeRequest(current)
	require.NoError(t, err)
	require.True(t, req.StartupHealthPending, "the old receipt must not clear health on the restarted container")
	p := &corev1.Pod{}
	require.NoError(t, apiClient.Get(ctx, client.ObjectKeyFromObject(pod), p))
	require.Equal(t, "new-container", p.Status.ContainerStatuses[0].ContainerID)
	require.Error(t, healthErr)
}

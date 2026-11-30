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

package sandbox_manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
)

func TestSandboxManagerBuilderProcessKubernetesSharesSandboxControllerManager(t *testing.T) {
	// controller-runtime keeps registered controller names for the life of
	// the process. Exercise the real builder in a fresh process on each run.
	const childEnv = "TEST_PROCESS_KUBE_DEFAULT_BUILDER"
	if os.Getenv(childEnv) != "1" {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	gv := agentsv1alpha1.GroupVersion
	agentsVersion := metav1.GroupVersionForDiscovery{GroupVersion: gv.String(), Version: gv.Version}
	discovery := map[string]any{
		"/api": &metav1.APIVersions{Versions: []string{"v1"}},
		"/apis": &metav1.APIGroupList{
			Groups: []metav1.APIGroup{{Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{agentsVersion}, PreferredVersion: agentsVersion}},
		},
		"/api/v1": &metav1.APIResourceList{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "configmaps", Kind: "ConfigMap", Namespaced: true},
				{Name: "persistentvolumeclaims", Kind: "PersistentVolumeClaim", Namespaced: true},
				{Name: "persistentvolumes", Kind: "PersistentVolume"},
				{Name: "pods", Kind: "Pod", Namespaced: true},
				{Name: "secrets", Kind: "Secret", Namespaced: true},
			},
		},
		"/apis/" + gv.String(): &metav1.APIResourceList{
			GroupVersion: gv.String(),
			APIResources: []metav1.APIResource{
				{Name: "checkpoints", Kind: "Checkpoint", Namespaced: true},
				{Name: "sandboxes", Kind: "Sandbox", Namespaced: true},
				{Name: "sandboxsets", Kind: "SandboxSet", Namespaced: true},
				{Name: "sandboxtemplates", Kind: "SandboxTemplate", Namespaced: true},
			},
		},
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, ok := discovery[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode discovery response: %v", err)
		}
	}))
	t.Cleanup(api.Close)

	opts := config.SandboxManagerOptions{RestConfig: &rest.Config{Host: api.URL}}
	builder := NewSandboxManagerBuilder(opts)
	custom, err := builder.WithCustomInfra(withTestInfra(t, opts)).Build()
	require.NoError(t, err)
	require.NotNil(t, custom.processCluster)

	manager, err := builder.WithSandboxInfra().Build()
	require.NoError(t, err)
	backendCache := manager.GetInfra().GetCache()
	proc := manager.ProcessKubernetes()
	assert.Same(t, backendCache.GetClient(), proc.Client)
	assert.Same(t, backendCache.GetAPIReader(), proc.APIReader)
	assert.Same(t, backendCache.GetCache(), proc.Cache)
	assert.Nil(t, manager.processCluster, "Sandbox Cache.Run owns the shared controller manager")
}

func TestSandboxManagerBuilderProcessKubernetesWithCustomInfra(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Kubernetes request during process cache startup: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(api.Close)
	opts := config.SandboxManagerOptions{RestConfig: &rest.Config{Host: api.URL}, EnableShortSandboxID: true}
	manager, err := NewSandboxManagerBuilder(opts).WithCustomInfra(withTestInfra(t, opts)).Build()
	require.NoError(t, err)
	require.NotNil(t, manager.processCluster)
	proc := manager.ProcessKubernetes()
	assert.NotNil(t, proc.Client)
	assert.NotNil(t, proc.APIReader)
	assert.NotNil(t, proc.Cache)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	kube := processClusterWithStart{Cluster: manager.processCluster, start: func(ctx context.Context) error {
		err := manager.processCluster.Start(ctx)
		stopped <- err
		return err
	}}
	stop, err := startProcessCluster(ctx, kube)
	require.NoError(t, err)
	stop()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("process cluster did not stop")
	}
}

type processClusterWithStart struct {
	cluster.Cluster
	start func(context.Context) error
}

func (k processClusterWithStart) Start(ctx context.Context) error {
	return k.start(ctx)
}

func TestStartProcessKubernetesClusterBeforeCacheSync(t *testing.T) {
	for _, tt := range []struct {
		name        string
		start       func(context.Context) error
		wantError   error
		wantMessage string
	}{
		{name: "startup error", start: func(context.Context) error { return assert.AnError }, wantError: assert.AnError},
		{name: "unexpected early exit", start: func(context.Context) error { return nil }, wantMessage: "exited during startup"},
		{name: "caller cancellation", start: func(ctx context.Context) error { <-ctx.Done(); return nil }, wantError: context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				kube, err := newProcessCluster(&rest.Config{Host: "https://127.0.0.1:1"}, "system")
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				stop, err := startProcessCluster(ctx, processClusterWithStart{Cluster: kube, start: tt.start})
				require.Nil(t, stop)
				if tt.wantError != nil {
					require.ErrorIs(t, err, tt.wantError)
				} else {
					require.ErrorContains(t, err, tt.wantMessage)
				}
			})
		})
	}
}

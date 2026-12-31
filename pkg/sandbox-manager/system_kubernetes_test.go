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
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
)

func TestSandboxManagerBuilderSystemKubernetesSharesSandboxControllerManager(t *testing.T) {
	// controller-runtime keeps registered controller names for the life of
	// the process. Exercise the real builder in a fresh process on each run.
	const childEnv = "TEST_SYSTEM_KUBE_DEFAULT_BUILDER"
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
	storageVersion := metav1.GroupVersionForDiscovery{GroupVersion: "storage.k8s.io/v1", Version: "v1"}
	discovery := map[string]any{
		"/api": &metav1.APIVersions{Versions: []string{"v1"}},
		"/apis": &metav1.APIGroupList{
			Groups: []metav1.APIGroup{
				{Name: gv.Group, Versions: []metav1.GroupVersionForDiscovery{agentsVersion}, PreferredVersion: agentsVersion},
				{Name: "storage.k8s.io", Versions: []metav1.GroupVersionForDiscovery{storageVersion}, PreferredVersion: storageVersion},
			},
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
		"/apis/storage.k8s.io/v1": &metav1.APIResourceList{
			GroupVersion: "storage.k8s.io/v1",
			APIResources: []metav1.APIResource{
				{Name: "storageclasses", Kind: "StorageClass"},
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
	require.NotNil(t, custom.systemCluster)

	manager, err := builder.WithSandboxInfra().Build()
	require.NoError(t, err)
	backendCache := manager.infra.(*sandboxcr.Infra).Cache
	system := manager.SystemKubernetes()
	assert.Same(t, backendCache.GetClient(), system.Client)
	assert.Same(t, backendCache.GetAPIReader(), system.APIReader)
	assert.Same(t, backendCache.GetCache(), system.Cache)
	assert.Nil(t, manager.systemCluster, "Sandbox Cache.Run owns the shared controller manager")
}

func TestSandboxManagerBuilderSystemKubernetesWithCustomInfra(t *testing.T) {
	const systemNamespace = "system"
	namespacePath := "/api/v1/namespaces"
	secretPath := namespacePath + "/" + systemNamespace + "/secrets"
	listed := make(chan string, 2)
	responses := map[string]any{
		"/api":  &metav1.APIVersions{Versions: []string{"v1"}},
		"/apis": &metav1.APIGroupList{},
		"/api/v1": &metav1.APIResourceList{
			GroupVersion: "v1",
			APIResources: []metav1.APIResource{
				{Name: "namespaces", Kind: "Namespace"},
				{Name: "secrets", Kind: "Secret", Namespaced: true},
			},
		},
		namespacePath: &corev1.NamespaceList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NamespaceList"},
			ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		},
		secretPath: &corev1.SecretList{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"},
			ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		},
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, ok := responses[r.URL.Path]
		if !ok {
			t.Errorf("unexpected Kubernetes request during system cache startup: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("watch") == "true" {
			if r.URL.Query().Get("sendInitialEvents") == "true" {
				http.Error(w, "use list for initial state", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if r.URL.Path == namespacePath || r.URL.Path == secretPath {
			select {
			case listed <- r.URL.Path:
			default:
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode Kubernetes response: %v", err)
		}
	}))
	t.Cleanup(api.Close)
	opts := config.SandboxManagerOptions{
		RestConfig:           &rest.Config{Host: api.URL},
		SystemNamespace:      systemNamespace,
		EnableShortSandboxID: true,
	}
	manager, err := NewSandboxManagerBuilder(opts).WithCustomInfra(withTestInfra(t, opts)).Build()
	require.NoError(t, err)
	require.NotNil(t, manager.systemCluster)
	system := manager.SystemKubernetes()
	assert.NotNil(t, system.Client)
	assert.NotNil(t, system.APIReader)
	assert.NotNil(t, system.Cache)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	kube := systemClusterWithStart{Cluster: manager.systemCluster, start: func(ctx context.Context) error {
		err := manager.systemCluster.Start(ctx)
		stopped <- err
		return err
	}}
	stop, err := startSystemCluster(ctx, kube, &corev1.Namespace{}, &corev1.Secret{})
	require.NoError(t, err)
	defer stop()
	require.Len(t, listed, 2)
	assert.ElementsMatch(t, []string{namespacePath, secretPath}, []string{<-listed, <-listed})
	stop()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("process cluster did not stop")
	}
}

type systemClusterWithStart struct {
	cluster.Cluster
	start func(context.Context) error
}

func (k systemClusterWithStart) Start(ctx context.Context) error {
	return k.start(ctx)
}

func TestStartSystemKubernetesClusterBeforeCacheSync(t *testing.T) {
	for _, tt := range []struct {
		name        string
		start       func(context.Context) error
		cancelAfter time.Duration
		wantElapsed time.Duration
		wantError   error
		wantMessage string
	}{
		{name: "startup error", start: func(context.Context) error { return assert.AnError }, wantError: assert.AnError},
		{name: "unexpected early exit", start: func(context.Context) error { return nil }, wantMessage: "exited unexpectedly"},
		{
			name: "caller cancellation", start: func(ctx context.Context) error { <-ctx.Done(); return nil },
			cancelAfter: time.Second, wantElapsed: time.Second, wantError: context.DeadlineExceeded,
		},
		{
			name: "sync timeout", start: func(ctx context.Context) error { <-ctx.Done(); return nil },
			cancelAfter: time.Minute, wantElapsed: systemCacheSyncTimeout,
			wantError: context.DeadlineExceeded, wantMessage: "sync system Kubernetes cache",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				kube, err := newSystemCluster(&rest.Config{Host: "https://127.0.0.1:1"}, "system")
				require.NoError(t, err)
				ctx := t.Context()
				if tt.cancelAfter != 0 {
					boundedCtx, cancel := context.WithTimeout(ctx, tt.cancelAfter)
					defer cancel()
					ctx = boundedCtx
				}
				started := time.Now()
				stop, err := startSystemCluster(ctx, systemClusterWithStart{Cluster: kube, start: tt.start})
				require.Nil(t, stop)
				if tt.wantError != nil {
					require.ErrorIs(t, err, tt.wantError)
				}
				if tt.wantMessage != "" {
					require.ErrorContains(t, err, tt.wantMessage)
				}
				require.Equal(t, tt.wantElapsed, time.Since(started))
			})
		})
	}
}

func TestSystemClusterCanceledDuringDiscovery(t *testing.T) {
	discovering := make(chan struct{}, 1)
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api" {
			http.NotFound(w, r)
			return
		}
		select {
		case discovering <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.Error(w, "discovery unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(api.Close)
	defer close(release)

	kube, err := newSystemCluster(&rest.Config{Host: api.URL}, "system")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		stop, err := startSystemCluster(ctx, kube, &corev1.Namespace{})
		if stop != nil {
			stop()
		}
		result <- err
	}()
	select {
	case <-discovering:
	case <-time.After(5 * time.Second):
		t.Fatal("startup never requested discovery")
	}
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not return while discovery was blocked")
	}
}

func TestSystemClusterUnexpectedExitAfterSync(t *testing.T) {
	const childEnv = "TEST_SYSTEM_CLUSTER_EXIT_AFTER_SYNC"
	if os.Getenv(childEnv) != "1" {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(output), "panic: system Kubernetes cluster exited unexpectedly: injected cache failure")
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	kube, err := newSystemCluster(&rest.Config{Host: "https://127.0.0.1:1"}, "system")
	require.NoError(t, err)
	runCtx, fail := context.WithCancel(ctx)
	defer fail()
	stop, err := startSystemCluster(ctx, systemClusterWithStart{
		Cluster: kube,
		start: func(context.Context) error {
			if err := kube.Start(runCtx); err != nil {
				return err
			}
			return errors.New("injected cache failure")
		},
	})
	require.NoError(t, err)
	defer stop()
	fail()
	<-ctx.Done()
	t.Fatal("process kept running after the system cache exited")
}

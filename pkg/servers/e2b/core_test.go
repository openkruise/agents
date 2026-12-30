/*
Copyright 2025.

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

package e2b

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/configreload"
	"github.com/openkruise/agents/pkg/proxy"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/utils/network"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/testutils"
)

var TestServerPort = 9999
var Namespace = models.AdminTeamName
var InitKey = "admin-987654321"

// adminTestUser returns the canonical admin API key used across handler tests.
// Tests needing Team or other fields keep constructing their own literal.
func adminTestUser() *models.CreatedTeamAPIKey {
	return &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
	}
}

func CreateSandboxWithStatus(t *testing.T, c ctrlclient.Client, sbx *agentsv1alpha1.Sandbox) {
	t.Helper()
	ctx := t.Context()
	err := c.Create(ctx, sbx)
	assert.NoError(t, err)
	err = c.Status().Update(ctx, sbx)
	assert.NoError(t, err)
}

func Setup(t *testing.T) (*Controller, ctrlclient.Client, func()) {
	return setupWithQuota(t, nil, false)
}

func SetupWithQuota(t *testing.T, enforcer sandboxmanager.QuotaEnforcer) (*Controller, ctrlclient.Client, func()) {
	return setupWithQuota(t, enforcer, false)
}

func refreshKeyStorageForTest(t *testing.T, controller *Controller) {
	t.Helper()
	// These fixtures have no refresh worker. An empty admin increment observes
	// the store without creating or rotating its existing admin entry.
	_, err := controller.keys.Reload(t.Context(), map[string]string{configreload.AdminKey: ""})
	require.NoError(t, err)
}

func TestConfigurationSourceIsRequired(t *testing.T) {
	sc := NewController(ControllerOptions{})
	require.ErrorContains(t, sc.Init(t.Context()), "ConfigSource is required")
	require.Nil(t, sc.manager)
	require.Nil(t, sc.configDone)
}

func TestConfigurationStartsBeforeInitWait(t *testing.T) {
	for _, tt := range []struct {
		cancelBeforeConfig bool
		authentication     bool
	}{
		{authentication: true},
		{authentication: true, cancelBeforeConfig: true},
		{},
		{cancelBeforeConfig: true},
	} {
		t.Run(fmt.Sprintf("cancel=%v/auth=%v", tt.cancelBeforeConfig, tt.authentication), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started, provide := make(chan struct{}), make(chan struct{})
				var reads atomic.Int32
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: keys.KeySecretName}, Data: map[string][]byte{}}
				processCache, fc, err := cachetest.NewTestCache(t, secret)
				require.NoError(t, err)
				reader := interceptor.NewClient(fc.(ctrlclient.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
						// The first Reload reads once for persistence and once for
						// observation. A later outage must not restart bootstrap.
						if reads.Add(1) > 2 {
							return apierrors.NewServiceUnavailable("temporary outage after accepted reload")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
				manager := &sandboxmanager.SandboxManager{}
				require.NoError(t, manager.ConfigureQuota(ctx, config.QuotaOptions{}, nil))
				sc := &Controller{manager: manager, configSource: func(ctx context.Context, d *configreload.Dispatcher) error {
					close(started)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-provide:
					}
					if err := d.Apply(ctx, map[string]string{configreload.AdminKey: InitKey}); err != nil {
						return err
					}
					<-ctx.Done()
					return ctx.Err()
				}}
				if tt.authentication {
					sc.keyCfg = &keys.Config{Mode: keys.StorageModeSecret, Namespace: "ns"}
				}
				require.NoError(t, sc.initKeyStorage(sandboxmanager.SystemKubernetes{Client: fc, APIReader: reader, Cache: processCache.GetCache()}))
				done := make(chan error, 1)
				go func() { done <- sc.initializeConfiguration(ctx) }()
				<-started
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("initialization completed without config: %v", err)
				default:
				}
				if tt.cancelBeforeConfig {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				} else {
					close(provide)
					require.NoError(t, <-done)
					if tt.authentication {
						_, ok := sc.keys.LoadByKey(ctx, InitKey)
						require.True(t, ok)
						require.EqualValues(t, 2, reads.Load())
					} else {
						require.Zero(t, reads.Load())
					}
				}
				cancel()
				<-sc.configDone
			})
		})
	}
}

func TestInitKeyStorageValidatesSystemDependencies(t *testing.T) {
	for _, tt := range []struct {
		name        string
		cfg         *keys.Config
		want        string
		wantObjects []ctrlclient.Object
	}{
		{name: "authentication disabled"},
		{
			name: "Secret storage requires Kubernetes dependencies", cfg: &keys.Config{},
			want: "secret key storage requires", wantObjects: []ctrlclient.Object{&corev1.Secret{}},
		},
		{
			name: "MySQL requires no Kubernetes dependencies", cfg: &keys.Config{Mode: keys.StorageModeMySQL},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc := &Controller{keyCfg: tt.cfg}
			assert.Equal(t, tt.wantObjects, sc.systemCacheObjects())
			err := sc.initKeyStorage(sandboxmanager.SystemKubernetes{})
			if tt.want != "" {
				require.ErrorContains(t, err, tt.want)
				require.Nil(t, sc.keys)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.cfg != nil, sc.keys != nil)
		})
	}
}

func TestConfigurationSourceExitsBeforeInitialization(t *testing.T) {
	for _, sourceErr := range []error{nil, errors.New("observer failed")} {
		t.Run(fmt.Sprint(sourceErr), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := &sandboxmanager.SandboxManager{}
				require.NoError(t, manager.ConfigureQuota(t.Context(), config.QuotaOptions{}, nil))
				sc := &Controller{manager: manager, configSource: func(context.Context, *configreload.Dispatcher) error {
					return sourceErr
				}}
				require.ErrorContains(t, sc.initializeConfiguration(context.Background()), "configuration observer stopped before initialization")
				<-sc.configDone
				// No separate initialization waiter may outlive the source. The
				// bubble must exit without needing to cancel the caller's context.
			})
		})
	}
}

// TestNewController pins the ControllerOptions -> Controller mapping so a field
// cannot be silently dropped by the constructor, and so the manager options
// reach the sandbox-manager builder verbatim.
func TestNewController(t *testing.T) {
	keyCfg := &keys.Config{Mode: keys.StorageModeSecret, Namespace: "sandbox-system"}
	bundle := &utilruntime.TLSBundle{CABundle: []byte("pem")}
	mgrOpts := config.SandboxManagerOptions{
		SystemNamespace:       "sandbox-system",
		PeerSelector:          "component=sandbox-manager",
		BindAddress:           "10.0.0.2",
		SandboxNamespace:      "sandboxes",
		SandboxLabelSelector:  "app=sandbox",
		MaxClaimWorkers:       7,
		MaxCreateQPS:          11,
		ExtProcMaxConcurrency: 13,
		MemberlistBindPort:    config.DefaultMemberlistBindPort,
		Quota:                 config.QuotaOptions{RedisAddr: "127.0.0.1:6379"},
	}

	tests := []struct {
		name string
		opts ControllerOptions
	}{
		{
			name: "fully populated options",
			opts: ControllerOptions{
				Domain:           "example.com",
				Port:             8080,
				MaxTimeout:       3600,
				KeyConfig:        keyCfg,
				EnableVolumeAPI:  true,
				Manager:          mgrOpts,
				RuntimeTLSBundle: bundle,
			},
		},
		{
			name: "zero options leave auth and runtime TLS disabled",
			opts: ControllerOptions{},
		},
		{
			name: "dedicated metrics port",
			opts: ControllerOptions{
				Port:        8080,
				MetricsPort: 9090,
			},
		},
		{
			name: "equal metrics port reuses API listener",
			opts: ControllerOptions{
				Port:        8080,
				MetricsPort: 8080,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewController(tt.opts)
			require.NotNil(t, sc)
			sc.registerRoutes()

			assert.Equal(t, tt.opts.Domain, sc.domain)
			assert.Equal(t, tt.opts.MaxTimeout, sc.maxTimeout)
			assert.Equal(t, tt.opts.KeyConfig, sc.keyCfg)
			assert.Equal(t, tt.opts.EnableVolumeAPI, sc.enableVolumeAPI)
			assert.Equal(t, tt.opts.RuntimeTLSBundle, sc.runtimeTLSBundle)
			// The manager options are handed to the sandbox-manager builder
			// unchanged, so they must survive the constructor verbatim.
			assert.Equal(t, tt.opts.Manager, sc.mgrOpts)

			// Port is not retained as a field; it only shapes the server address.
			require.NotNil(t, sc.server)
			assert.Equal(t, network.ListenAddress(tt.opts.Manager.BindAddress, tt.opts.Port), sc.server.Addr)
			if tt.opts.Manager.BindAddress != "" {
				assert.Equal(t, fmt.Sprintf("%s:%d", tt.opts.Manager.BindAddress, tt.opts.Port), sc.adapter.Entry())
			}
			assert.NotNil(t, sc.mux)
			assert.NotNil(t, sc.adapter)

			respond := func(h http.Handler, path string) (int, string) {
				t.Helper()
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				return rec.Code, rec.Body.String()
			}
			// Gateway-facing health stays on the business mux in every mode.
			code, body := respond(sc.mux, "/kruise/api/health")
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, "OK", body)
			if tt.opts.MetricsPort > 0 && tt.opts.MetricsPort != tt.opts.Port {
				require.NotNil(t, sc.metricsServer)
				assert.Equal(t, fmt.Sprintf(":%d", tt.opts.MetricsPort), sc.metricsServer.Addr)
				code, _ = respond(sc.mux, "/metrics")
				assert.Equal(t, http.StatusNotFound, code)
				code, _ = respond(sc.mux, "/health")
				assert.Equal(t, http.StatusNotFound, code)
				code, body = respond(sc.metricsServer.Handler, "/health")
				assert.Equal(t, http.StatusOK, code)
				assert.Equal(t, "OK", body)
				code, _ = respond(sc.metricsServer.Handler, "/metrics")
				assert.Equal(t, http.StatusOK, code)
				code, _ = respond(sc.metricsServer.Handler, "/kruise/api/health")
				assert.Equal(t, http.StatusNotFound, code)
			} else {
				assert.Nil(t, sc.metricsServer)
				code, body = respond(sc.mux, "/health")
				assert.Equal(t, http.StatusOK, code)
				assert.Equal(t, "OK", body)
				code, _ = respond(sc.mux, "/metrics")
				assert.Equal(t, http.StatusOK, code)
			}
		})
	}
}

func SetupWithMinResumeTimeout(t *testing.T, _ int) (*Controller, ctrlclient.Client, func()) {
	return setupWithQuota(t, nil, false)
}

func setupWithQuota(t *testing.T, quotaEnforcer sandboxmanager.QuotaEnforcer, networkPolicyAnnotations bool) (*Controller, ctrlclient.Client, func()) {
	return setupWithInfraCache(t, quotaEnforcer, networkPolicyAnnotations, nil)
}

// setupWithInfraCache is setupWithQuota with an optional wrapper applied to the
// cache.Provider handed to Infra, so tests can inject client failures on Infra
// reads without affecting key storage or the controller's own cache.
func setupWithInfraCache(t *testing.T, quotaEnforcer sandboxmanager.QuotaEnforcer, networkPolicyAnnotations bool, wrapInfraCache func(infracache.Provider) infracache.Provider) (*Controller, ctrlclient.Client, func()) {
	testutils.InitLogOutput()
	namespace := "sandbox-system"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	opts := config.InitOptions(config.SandboxManagerOptions{
		SystemNamespace:          namespace,
		MaxClaimWorkers:          10,
		MemberlistBindPort:       config.DefaultMemberlistBindPort,
		NetworkPolicyAnnotations: networkPolicyAnnotations,
	})
	cache, fc, cacheErr := cachetest.NewTestCacheWithSandboxStatusNotifications(t)
	require.NoError(t, cacheErr)
	infraCache := infracache.Provider(cache)
	if wrapInfraCache != nil {
		infraCache = wrapInfraCache(cache)
	}
	// The controller gets its own copy so the peer selector it advertises does not
	// leak into the proxy/infra built from opts below.
	ctrlMgrOpts := opts
	ctrlMgrOpts.PeerSelector = "component=sandbox-manager"
	controller := NewController(ControllerOptions{
		Domain:     "example.com",
		Port:       TestServerPort,
		MaxTimeout: models.DefaultMaxTimeout,
		KeyConfig: &keys.Config{
			Mode:      keys.StorageModeSecret,
			Namespace: namespace,
			AdminKey:  InitKey,
		},
		Manager: ctrlMgrOpts,
	})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-manager",
			Namespace: namespace,
			Labels:    map[string]string{"component": "sandbox-manager"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
			PodIP: "127.0.0.1",
		},
	}
	require.NoError(t, fc.Create(t.Context(), pod))
	require.NoError(t, fc.Status().Update(t.Context(), pod))

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: keys.KeySecretName, Namespace: namespace},
		Data:       map[string][]byte{},
	}
	require.NoError(t, fc.Create(t.Context(), secret))

	proxyServer := proxy.NewServer(opts)
	builder := sandboxcr.NewInfraBuilder(opts).WithCache(infraCache).WithAPIReader(fc).WithRouteReader(proxyServer)
	sandboxManager, err := sandboxmanager.NewSandboxManagerBuilder(opts).
		WithRequestAdapter(controller.adapter).
		WithQuotaEnforcer(quotaEnforcer).
		WithCustomInfra(func() (infra.Builder, error) {
			return builder, nil
		}).
		Build()
	require.NoError(t, err)
	backend := builder.Build().(*sandboxcr.Infra)
	require.NoError(t, backend.Run(t.Context()))
	testBackends.Store(controller, backend)
	t.Cleanup(func() { testBackends.Delete(controller) })

	controller.manager = sandboxManager
	controller.registerRoutes()

	require.NoError(t, controller.initKeyStorage(sandboxmanager.SystemKubernetes{
		Client: fc, APIReader: fc, Cache: cache.GetCache(),
	}))
	_, err = controller.keys.Reload(t.Context(), map[string]string{configreload.AdminKey: InitKey})
	require.NoError(t, err)

	if quotaEnforcer == nil {
		// Initialize quota through the manager (mirrors Init() logic).
		if controller.keys != nil {
			require.NoError(t, controller.manager.ConfigureQuota(t.Context(), config.QuotaOptions{}, keys.NewQuotaSubjectLister(controller.keys)))
		} else {
			require.NoError(t, controller.manager.ConfigureQuota(t.Context(), config.QuotaOptions{}, nil))
		}
	}

	serverErr := make(chan error, 1)
	go func() {
		if err := controller.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	return controller, fc, func() {
		t.Helper()
		_ = controller.server.Close()
		require.NoError(t, <-serverErr)
	}
}

func TestNewControllerPropagatesShortSandboxIDOption(t *testing.T) {
	tests := []struct {
		name                 string
		enableShortSandboxID bool
		shortSandboxIDPrefix string
	}{
		{name: "disabled", enableShortSandboxID: false},
		{name: "enabled with prefix", enableShortSandboxID: true, shortSandboxIDPrefix: "prod-"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller := NewController(ControllerOptions{
				Manager: config.SandboxManagerOptions{
					EnableShortSandboxID: tt.enableShortSandboxID,
					ShortSandboxIDPrefix: tt.shortSandboxIDPrefix,
				},
			})

			assert.Equal(t, tt.enableShortSandboxID, controller.mgrOpts.EnableShortSandboxID)
			assert.Equal(t, tt.shortSandboxIDPrefix, controller.mgrOpts.ShortSandboxIDPrefix)
		})
	}
}

// hookInfraBuilder builds hookInfra around a real sandboxcr infra.
type hookInfraBuilder struct {
	base infra.Builder
	run  func(context.Context) error
	stop func()
}

func (b hookInfraBuilder) Build() infra.Infrastructure {
	return hookInfra{Infrastructure: b.base.Build(), run: b.run, stop: b.stop}
}

// hookInfra lets tests replace Run and observe Stop on an otherwise real
// Infrastructure; its route source never emits events.
type hookInfra struct {
	infra.Infrastructure
	run  func(context.Context) error
	stop func()
}

func (i hookInfra) Run(ctx context.Context) error {
	if i.run != nil {
		return i.run(ctx)
	}
	return i.Infrastructure.Run(ctx)
}

func (i hookInfra) Stop(ctx context.Context) {
	if i.stop != nil {
		i.stop()
	}
	i.Infrastructure.Stop(ctx)
}

func (hookInfra) GetSandboxRouteSource() sandboxroute.Source {
	return noOpSandboxRouteSource{}
}

type noOpSandboxRouteSource struct{}

func (noOpSandboxRouteSource) Subscribe(context.Context, sandboxroute.EventHandler) error {
	return nil
}

func newStopProbeManager(t *testing.T, stop func()) *sandboxmanager.SandboxManager {
	t.Helper()
	opts := config.InitOptions(config.SandboxManagerOptions{
		SystemNamespace:    "sandbox-system",
		MemberlistBindPort: config.DefaultMemberlistBindPort,
	})
	fakeCache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	proxyServer := proxy.NewServer(opts)
	mgr, err := sandboxmanager.NewSandboxManagerBuilder(opts).
		WithCustomInfra(func() (infra.Builder, error) {
			return hookInfraBuilder{
				base: sandboxcr.NewInfraBuilder(opts).
					WithCache(fakeCache).
					WithAPIReader(fc).
					WithRouteReader(proxyServer),
				stop: stop,
			}, nil
		}).
		Build()
	require.NoError(t, err)
	return mgr
}

func TestControllerRunStartsDedicatedObservabilityListener(t *testing.T) {
	sc := NewController(ControllerOptions{Port: 8080, MetricsPort: 9090, CustomPort: 8081, KeyConfig: &keys.Config{}})
	sc.registerRoutes()
	sc.manager = newStopProbeManager(t, func() {})

	apiAddr := make(chan string, 1)
	metricsAddr := make(chan string, 1)
	templateAddr := make(chan string, 1)
	sc.server.Addr = "127.0.0.1:0"
	sc.server.BaseContext = func(listener net.Listener) context.Context {
		apiAddr <- listener.Addr().String()
		return context.Background()
	}
	sc.metricsServer.Addr = "127.0.0.1:0"
	sc.metricsServer.BaseContext = func(listener net.Listener) context.Context {
		metricsAddr <- listener.Addr().String()
		return context.Background()
	}

	require.NotNil(t, sc.customServer)
	assert.Equal(t, network.ListenAddress(sc.mgrOpts.BindAddress, 8081), sc.customServer.Addr)
	sc.customServer.Addr = "127.0.0.1:0"
	sc.customServer.BaseContext = func(listener net.Listener) context.Context {
		templateAddr <- listener.Addr().String()
		return context.Background()
	}

	stop := make(chan os.Signal, 1)
	runCtx, err := sc.Run(stop)
	require.NoError(t, err)
	t.Cleanup(func() {
		select {
		case stop <- syscall.SIGTERM:
		case <-runCtx.Done():
		}
		select {
		case <-runCtx.Done():
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for controller shutdown")
		}
	})

	waitAddr := func(name string, ch <-chan string) string {
		t.Helper()
		select {
		case addr := <-ch:
			return addr
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s listener", name)
			return ""
		}
	}
	controlAddr := waitAddr("control API", apiAddr)
	observabilityAddr := waitAddr("observability", metricsAddr)
	customAddr := waitAddr("custom template", templateAddr)

	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	t.Cleanup(client.CloseIdleConnections)
	fetch := func(addr, path string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		payload, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(payload)
	}

	code, _ := fetch(controlAddr, "/health")
	assert.Equal(t, http.StatusNotFound, code)
	code, body := fetch(controlAddr, "/kruise/api/health")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "OK", body)
	code, _ = fetch(controlAddr, "/metrics")
	assert.Equal(t, http.StatusNotFound, code)
	code, body = fetch(observabilityAddr, "/health")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "OK", body)
	code, _ = fetch(observabilityAddr, "/kruise/api/health")
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = fetch(observabilityAddr, "/metrics")
	assert.Equal(t, http.StatusOK, code)
	code, _ = fetch(controlAddr, "/sandboxes")
	assert.Equal(t, http.StatusMethodNotAllowed, code)
	code, _ = fetch(observabilityAddr, "/sandboxes")
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = fetch(customAddr, "/v1/templates")
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = fetch(customAddr, "/health")
	assert.Equal(t, http.StatusNotFound, code)
	for _, addr := range []string{controlAddr, observabilityAddr} {
		code, _ = fetch(addr, "/v1/templates")
		assert.Equal(t, http.StatusNotFound, code)
	}
}

func TestControllerShutdownStopsManagerAfterHTTPShutdown(t *testing.T) {
	tests := []struct {
		name        string
		withMetrics bool
	}{
		{name: "api listener only"},
		{name: "api and metrics listeners", withMetrics: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &http.Client{
				Timeout:   5 * time.Second,
				Transport: &http.Transport{Proxy: nil},
			}
			t.Cleanup(client.CloseIdleConnections)

			type liveServer struct {
				server    *http.Server
				release   chan struct{}
				onStop    chan struct{}
				clientErr chan error
				serveErr  chan error
			}
			start := func() *liveServer {
				t.Helper()
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				s := &liveServer{
					release:   make(chan struct{}),
					onStop:    make(chan struct{}),
					clientErr: make(chan error, 1),
					serveErr:  make(chan error, 1),
				}
				started := make(chan struct{})
				s.server = &http.Server{
					Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						close(started)
						<-s.release
						_, _ = w.Write([]byte("ok"))
					}),
				}
				s.server.RegisterOnShutdown(func() { close(s.onStop) })
				go func() { s.serveErr <- s.server.Serve(ln) }()
				go func() {
					resp, err := client.Get("http://" + ln.Addr().String())
					if err != nil {
						s.clientErr <- err
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					s.clientErr <- resp.Body.Close()
				}()
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for request to start")
				}
				return s
			}

			api := start()
			sc := &Controller{server: api.server}
			servers := []*liveServer{api}
			if tt.withMetrics {
				metrics := start()
				sc.metricsServer = metrics.server
				servers = append(servers, metrics)
			}

			cancelCalled := atomic.Bool{}
			managerStopped := make(chan struct{})
			sc.manager = newStopProbeManager(t, func() { close(managerStopped) })

			shutdownCtx, shutdownCancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer shutdownCancel()
			shutdownDone := make(chan struct{})
			go func() {
				sc.shutdown(shutdownCtx, func() { cancelCalled.Store(true) })
				close(shutdownDone)
			}()

			for _, s := range servers {
				select {
				case <-s.onStop:
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for HTTP shutdown to start")
				}
			}
			for _, s := range servers[:len(servers)-1] {
				close(s.release)
			}
			select {
			case <-managerStopped:
				t.Fatal("manager.Stop must not run while HTTP requests are draining")
			case <-shutdownDone:
				t.Fatal("shutdown completed before the active request drained")
			case <-time.After(50 * time.Millisecond):
			}
			assert.False(t, cancelCalled.Load(), "server context must remain active while HTTP requests drain")

			close(servers[len(servers)-1].release)
			select {
			case <-shutdownDone:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for shutdown to finish")
			}
			select {
			case <-managerStopped:
			default:
				t.Fatal("manager.Stop must run after HTTP requests drain")
			}
			for _, s := range servers {
				require.NoError(t, <-s.clientErr)
				require.ErrorIs(t, <-s.serveErr, http.ErrServerClosed)
			}
			assert.True(t, cancelCalled.Load())
		})
	}
}

func NewRequest(t *testing.T, query map[string]string, body any, pathValues map[string]string, user *models.CreatedTeamAPIKey) *http.Request {
	var bodyBuf io.Reader
	if body != nil {
		marshal, err := json.Marshal(body)
		require.NoError(t, err)
		bodyBuf = bytes.NewBuffer(marshal)
	}
	urlStr := fmt.Sprintf("http://127.0.0.1:%d", TestServerPort)
	if query != nil {
		q := url.Values{}
		for k, v := range query {
			q.Set(k, v)
		}
		urlStr += "?" + q.Encode()
	}
	req, err := http.NewRequest("", urlStr, bodyBuf)
	require.NoError(t, err)
	if pathValues != nil {
		for k, v := range pathValues {
			req.SetPathValue(k, v)
		}
	}
	return req.WithContext(context.WithValue(req.Context(), userContextKey, user))
}

func GetSbsOwnerReference(sbs *agentsv1alpha1.SandboxSet) []metav1.OwnerReference {
	return []metav1.OwnerReference{*metav1.NewControllerRef(sbs, agentsv1alpha1.SandboxSetControllerKind)}
}

type CreateSandboxPoolOptions struct {
	Namespace   string
	RuntimeURL  string
	AccessToken string
	CPURequest  string
	Memory      string
}

func CreateSandboxPool(t *testing.T, controller *Controller, name string, available int, opts ...CreateSandboxPoolOptions) func() {
	var options CreateSandboxPoolOptions
	if len(opts) > 0 {
		options = opts[0]
	}
	ns := Namespace
	if options.Namespace != "" {
		ns = options.Namespace
	}
	container := corev1.Container{Name: "main", Image: "old-image"}
	if options.CPURequest != "" || options.Memory != "" {
		container.Resources.Requests = corev1.ResourceList{}
		container.Resources.Limits = corev1.ResourceList{}
		if options.CPURequest != "" {
			container.Resources.Requests[corev1.ResourceCPU] = resource.MustParse(options.CPURequest)
			container.Resources.Limits[corev1.ResourceCPU] = resource.MustParse(options.CPURequest)
		}
		if options.Memory != "" {
			container.Resources.Requests[corev1.ResourceMemory] = resource.MustParse(options.Memory)
			container.Resources.Limits[corev1.ResourceMemory] = resource.MustParse(options.Memory)
		}
	}
	tmpl := agentsv1alpha1.EmbeddedSandboxTemplate{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{container}},
		},
	}
	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID(uuid.NewString())},
		Spec:       agentsv1alpha1.SandboxSetSpec{EmbeddedSandboxTemplate: tmpl},
	}
	fc := getTestCRClient(controller)
	err := fc.Create(t.Context(), sbs)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
	now := metav1.Now()
	for i := 0; i < available; i++ {
		annotations := map[string]string{}
		if options.RuntimeURL != "" {
			annotations[agentsv1alpha1.AnnotationRuntimeURL] = options.RuntimeURL
		}
		if options.AccessToken != "" {
			annotations[agentsv1alpha1.AnnotationRuntimeAccessToken] = options.AccessToken
		}
		sbx := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("%s-%d", name, i), Namespace: ns,
				Labels: map[string]string{
					agentsv1alpha1.LabelSandboxTemplate:  name,
					agentsv1alpha1.LabelSandboxIsClaimed: "false",
				},
				Annotations: annotations, OwnerReferences: GetSbsOwnerReference(sbs),
				UID: types.UID(uuid.NewString()), CreationTimestamp: now,
			},
			Spec: agentsv1alpha1.SandboxSpec{EmbeddedSandboxTemplate: tmpl},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{
					Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue,
				}},
				PodInfo: agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"},
			},
		}
		CreateSandboxWithStatus(t, fc, sbx)
	}
	pool, err := getTestCache(controller).ListSandboxesInPool(t.Context(), infracache.ListSandboxesInPoolOptions{Namespace: ns, Pool: name})
	require.NoError(t, err)
	require.Len(t, pool, available)
	return func() {
		for i := 0; i < available; i++ {
			sbx := &agentsv1alpha1.Sandbox{}
			sbx.Name = fmt.Sprintf("%s-%d", name, i)
			sbx.Namespace = ns
			assert.NoError(t, fc.Delete(t.Context(), sbx))
		}
		sbs.Namespace = ns
		assert.NoError(t, fc.Delete(t.Context(), sbs))
	}
}

func CreateClaimedSandboxCR(t *testing.T, controller *Controller, namespace, name, template, owner string, annotations map[string]string) *agentsv1alpha1.Sandbox {
	t.Helper()
	fc := getTestCRClient(controller)
	now := metav1.Now()
	copiedAnnotations := map[string]string{
		agentsv1alpha1.AnnotationClaimTime: now.Format(time.RFC3339),
		agentsv1alpha1.AnnotationOwner:     owner,
	}
	for key, value := range annotations {
		copiedAnnotations[key] = value
	}
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace,
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxTemplate:  template,
				agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True,
			},
			Annotations: copiedAnnotations, UID: types.UID(uuid.NewString()), CreationTimestamp: now,
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test-image"}}},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{
				Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue,
			}},
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"},
		},
	}
	CreateSandboxWithStatus(t, fc, sbx)
	sandboxID := fmt.Sprintf("%s--%s", namespace, name)
	_, err := getTestCache(controller).GetClaimedSandbox(t.Context(), infracache.GetClaimedSandboxOptions{Namespace: namespace, SandboxID: sandboxID})
	require.NoError(t, err)
	return sbx
}

func CreateCheckpointAndTemplateInNamespace(t *testing.T, controller *Controller, namespace, name, checkpointID, owner, sandboxID, creationTime string) func() {
	t.Helper()
	fc := getTestCRClient(controller)
	createdAt, err := time.Parse(time.RFC3339, creationTime)
	require.NoError(t, err)
	tmpl := agentsv1alpha1.EmbeddedSandboxTemplate{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "checkpoint-image"}}},
		},
	}
	sbt := &agentsv1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(uuid.NewString())},
		Spec:       agentsv1alpha1.SandboxTemplateSpec{Template: tmpl.Template},
	}
	require.NoError(t, fc.Create(t.Context(), sbt))
	cp := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: types.UID(uuid.NewString()), CreationTimestamp: metav1.NewTime(createdAt),
			Labels:      map[string]string{agentsv1alpha1.LabelSandboxTemplate: name},
			Annotations: map[string]string{agentsv1alpha1.AnnotationOwner: owner, agentsv1alpha1.AnnotationSandboxID: sandboxID},
		},
		Status: agentsv1alpha1.CheckpointStatus{Phase: agentsv1alpha1.CheckpointSucceeded, CheckpointId: checkpointID},
	}
	require.NoError(t, fc.Create(t.Context(), cp))
	require.NoError(t, fc.Status().Update(t.Context(), cp))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = getTestCache(controller).GetCheckpoint(ctx, infracache.GetCheckpointOptions{Namespace: namespace, CheckpointID: checkpointID})
	require.NoError(t, err)
	return func() {
		_ = fc.Delete(t.Context(), cp)
		_ = fc.Delete(t.Context(), sbt)
	}
}

// Keep test access to the injected backend outside the production Manager API.
var testBackends sync.Map

func getTestBackend(controller *Controller) *sandboxcr.Infra {
	backend, _ := testBackends.Load(controller)
	return backend.(*sandboxcr.Infra)
}

func getTestCache(controller *Controller) infracache.Provider {
	return getTestBackend(controller).Cache
}

func getTestInfraRoutes(controller *Controller) *proxy.Server {
	return getTestBackend(controller).Routes.(*proxy.Server)
}

func getTestCRClient(controller *Controller) ctrlclient.Client {
	return getTestCache(controller).GetClient()
}

func GetSandbox(t *testing.T, sandboxID string, c ctrlclient.Client) *agentsv1alpha1.Sandbox {
	split := strings.Split(sandboxID, "--")
	namespace, name := split[0], split[1]
	sbx := &agentsv1alpha1.Sandbox{}
	err := c.Get(t.Context(), ctrlclient.ObjectKey{Namespace: namespace, Name: name}, sbx)
	require.NoError(t, err)
	return sbx
}

type DoFunc func(t *testing.T, c ctrlclient.Client, sbx *agentsv1alpha1.Sandbox)
type WhenFunc func(sbx *agentsv1alpha1.Sandbox) bool

func Immediately(sbx *agentsv1alpha1.Sandbox) bool { return sbx != nil }

func UpdateSandboxWhen(t *testing.T, c ctrlclient.Client, sandboxID string, when WhenFunc, do DoFunc) {
	t.Helper()
	namespace, name, _ := strings.Cut(sandboxID, "--")
	key := ctrlclient.ObjectKey{Namespace: namespace, Name: name}
	sbx := &agentsv1alpha1.Sandbox{}
	err := wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, key, sbx); err != nil {
			return false, err
		}
		return when(sbx), nil
	})
	if assert.NoError(t, err, "waiting to update sandbox %s", sandboxID) {
		do(t, c, sbx)
	}
}

func simulateSandboxUpdate(t *testing.T, c ctrlclient.Client, sandboxID string, when WhenFunc, do DoFunc) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		UpdateSandboxWhen(t, c, sandboxID, when, do)
	}()
	t.Cleanup(func() { <-done })
	return done
}

func DoSetSandboxStatus(phase agentsv1alpha1.SandboxPhase, pausedStatus, readyStatus metav1.ConditionStatus) DoFunc {
	return func(t *testing.T, c ctrlclient.Client, sbx *agentsv1alpha1.Sandbox) {
		t.Helper()
		var conditions []metav1.Condition
		if pausedStatus != "" {
			conditions = append(conditions, metav1.Condition{
				Type: string(agentsv1alpha1.SandboxConditionPaused), Status: pausedStatus,
			})
		}
		if readyStatus != "" {
			conditions = append(conditions, metav1.Condition{
				Type: string(agentsv1alpha1.SandboxConditionReady), Status: readyStatus,
			})
		}
		ctx := t.Context()
		key := ctrlclient.ObjectKeyFromObject(sbx)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			// Concurrent Connect requests can update the spec while the
			// simulated controller is preparing the status update.
			current := &agentsv1alpha1.Sandbox{}
			if err := c.Get(ctx, key, current); err != nil {
				return err
			}
			current.Status.Phase = phase
			current.Status.Conditions = conditions
			return c.Status().Update(ctx, current)
		})
		assert.NoError(t, err, "updating sandbox %s status", key)
	}
}

func AssertEndAt(t *testing.T, expect time.Time, endAt string) {
	endAtTime, err := time.Parse(time.RFC3339, endAt)
	assert.NoError(t, err)
	assert.WithinDuration(t, expect, endAtTime, 5*time.Second)
}

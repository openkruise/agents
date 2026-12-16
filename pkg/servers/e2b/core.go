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
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/configreload"
	"github.com/openkruise/agents/pkg/externalgate"
	"github.com/openkruise/agents/pkg/peersecurity"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/network"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

// Controller handles sandbox-related operations
type Controller struct {
	// E2B API surface
	maxTimeout      int
	domain          string
	keyCfg          *keys.Config
	enableVolumeAPI bool

	// mgrOpts is handed to the sandbox-manager builder unchanged. It also carries
	// the system namespace the API handlers fall back to, so it is the single
	// place a manager-level knob has to be threaded through.
	mgrOpts config.SandboxManagerOptions
	// runtimeTLSBundle is the client TLS bundle for reaching TLS-capable
	// agent-runtimes; nil disables runtime TLS for this manager, so every
	// sandbox is served over the legacy plaintext paths.
	runtimeTLSBundle *utilruntime.TLSBundle
	externalGate     *externalgate.Registry
	peerSecurity     peersecurity.Inputs

	// fields
	mux                 *http.ServeMux
	server              *http.Server
	metricsServer       *http.Server
	cache               cache.Provider
	storageRegistry     storages.VolumeMountProviderRegistry
	teamNamespaceReader client.Reader
	adapter             *adapters.E2BAdapter
	manager             *sandboxmanager.SandboxManager
	keys                keys.KeyStorage
	configSource        func(context.Context, *configreload.Dispatcher) error
	configCancel        context.CancelFunc
	// configDone closes when the configuration observer goroutine returns. It
	// bounds the Init wait and lets shutdown confirm the observer exited.
	configDone <-chan struct{}
	// configReady closes once every component confirmed its first
	// configuration. It stays closed after later reload failures.
	configReady       <-chan struct{}
	readyBeforeConfig bool
	active            atomic.Bool
	activity          requestActivity
}

// ControllerOptions carries everything NewController needs. Passing a struct
// instead of a long positional parameter list keeps every value named at the
// call site, so adding a knob cannot silently shift an argument.
type ControllerOptions struct {
	// Domain is the static E2B domain. When empty the domain is resolved per
	// request from the HTTP Host header.
	Domain string
	// Port is the port the E2B HTTP server listens on.
	Port int
	// MetricsPort is the port for GET /metrics and GET /health. 0 or the same
	// value as Port serves both on the control API listener; any other positive
	// port starts a dedicated observability listener. Negative values are
	// invalid and rejected by startup validation.
	MetricsPort int
	// MaxTimeout is the E2B maximum sandbox timeout in seconds.
	MaxTimeout int
	// KeyConfig configures API key storage. Nil disables E2B authentication.
	KeyConfig *keys.Config
	// EnableVolumeAPI registers the E2B volume management endpoints (/volumes).
	EnableVolumeAPI bool

	// Manager is passed to the sandbox-manager builder unchanged.
	Manager config.SandboxManagerOptions
	// RuntimeTLSBundle is the client TLS bundle used to reach TLS-capable
	// agent-runtimes during claim and clone post-processing. Nil keeps every
	// runtime call on the legacy plaintext paths.
	RuntimeTLSBundle *utilruntime.TLSBundle
	// ExternalGate is the external callout registry consulted by claim and
	// clone post-processing. Nil keeps trigger-stamped claims/clones failing
	// closed with the missing-registry configuration error.
	ExternalGate *externalgate.Registry
	// PeerSecurity is the parsed peer memberlist/mTLS startup input. Zero
	// values keep plaintext peer channels.
	PeerSecurity peersecurity.Inputs
	// ConfigSource is required, starts before readiness waits, and runs for the process lifetime.
	ConfigSource func(context.Context, *configreload.Dispatcher) error
	// ReadyBeforeConfig is effective only when the entrypoint selected a Secret source.
	ReadyBeforeConfig bool
}

// NewController creates a new E2B Controller from opts.
func NewController(opts ControllerOptions) *Controller {
	sc := &Controller{
		mux:               http.NewServeMux(),
		domain:            opts.Domain,
		adapter:           adapters.DefaultAdapterFactory(opts.Port, opts.Manager.BindAddress),
		maxTimeout:        opts.MaxTimeout,
		keyCfg:            opts.KeyConfig,
		enableVolumeAPI:   opts.EnableVolumeAPI,
		mgrOpts:           opts.Manager,
		runtimeTLSBundle:  opts.RuntimeTLSBundle,
		externalGate:      opts.ExternalGate,
		peerSecurity:      opts.PeerSecurity,
		configSource:      opts.ConfigSource,
		readyBeforeConfig: opts.ReadyBeforeConfig,
	}

	sc.server = &http.Server{
		Addr:              network.ListenAddress(opts.Manager.BindAddress, opts.Port),
		Handler:           sc.mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	if opts.MetricsPort > 0 && opts.MetricsPort != opts.Port {
		metricsMux := http.NewServeMux()
		registerObservabilityRoutes(metricsMux)
		sc.metricsServer = &http.Server{
			Addr:              fmt.Sprintf(":%d", opts.MetricsPort),
			Handler:           metricsMux,
			ReadHeaderTimeout: 5 * time.Second,
		}
	} else {
		registerObservabilityRoutes(sc.mux)
	}

	return sc
}

func (sc *Controller) Init(ctx context.Context) error {
	if sc.configSource == nil {
		return errors.New("ConfigSource is required")
	}
	log := klog.FromContext(ctx)
	log.Info("init controller")

	sandboxManager, err := sandboxmanager.NewSandboxManagerBuilder(sc.mgrOpts).
		WithSandboxInfra().
		WithMemberlistPeers().
		WithPeerSecurity(sc.peerSecurity).
		WithRequestAdapter(sc.adapter).
		WithRuntimeTLSBundle(sc.runtimeTLSBundle).
		WithExternalGate(sc.externalGate).
		Build()

	if err != nil {
		return err
	}

	sc.manager = sandboxManager
	sc.cache = sandboxManager.GetInfra().GetCache()
	sc.storageRegistry = storages.NewStorageProvider()
	sc.registerRoutes()

	if err := sc.initKeyStorage(sandboxManager.SystemKubernetes()); err != nil {
		return err
	}

	// Initialize quota through the sandbox-manager, which owns the runtime lifecycle.
	if sc.keys != nil {
		log.Info("will init quota management with quota options")
		if err := sc.manager.ConfigureQuota(ctx, sc.mgrOpts.Quota, keys.NewQuotaSubjectLister(sc.keys)); err != nil {
			return err
		}
	} else {
		log.Info("api-key quota is unenforced because E2B auth is disabled")
		if err := sc.manager.ConfigureQuota(ctx, config.QuotaOptions{}, nil); err != nil {
			return err
		}
	}
	return sc.initializeConfiguration(ctx)
}

func (sc *Controller) initializeConfiguration(ctx context.Context) error {
	components := []configreload.Component{{Name: "quota", Keys: []string{configreload.RedisUsername, configreload.RedisPassword}, Reload: sc.manager.ReloadQuota}}
	if sc.keys != nil {
		keyFields := []string{configreload.AdminKey}
		if sc.keyCfg != nil && sc.keyCfg.Mode == keys.StorageModeMySQL {
			keyFields = append(keyFields, configreload.DSN, configreload.Pepper)
		}
		components = append(components, configreload.Component{Name: "api-keys", Keys: keyFields, Reload: sc.keys.Reload})
	}
	dispatcher := configreload.NewDispatcher(components)
	sourceDone := make(chan struct{})
	sourceCtx, cancel := context.WithCancel(ctx)
	sc.configCancel = cancel
	sc.configDone = sourceDone
	go func() {
		defer close(sourceDone)
		if err := sc.configSource(sourceCtx, dispatcher); err != nil && sourceCtx.Err() == nil {
			// Source errors may contain credentials; expose only a fixed category.
			klog.FromContext(sourceCtx).Info("configuration observer stopped", "category", "source")
		}
	}()
	sc.configReady = dispatcher.Initialized()
	if sc.readyBeforeConfig {
		return nil
	}
	return sc.awaitConfiguration(ctx)
}

func (sc *Controller) awaitConfiguration(ctx context.Context) error {
	select {
	case <-sc.configReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-sc.configDone:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("configuration observer stopped before initialization")
	}
}

func (sc *Controller) initKeyStorage(kube sandboxmanager.SystemKubernetes) error {
	if sc.keyCfg == nil {
		return nil
	}
	cfg := *sc.keyCfg
	cfg.Client = kube.Client
	cfg.APIReader = kube.APIReader
	cfg.Cache = kube.Cache
	storage, err := keys.NewKeyStorage(cfg)
	if err != nil {
		return err
	}
	if kube.Client == nil {
		return errors.New("team namespace validation requires a system Kubernetes client")
	}
	sc.keys = storage
	sc.teamNamespaceReader = kube.Client
	return nil
}

// Run starts the controller in two phases.
//
// stop delivers the termination signal and must be buffered (capacity >= 1)
// so a signal racing startup is not dropped by a non-blocking sender.
//
// The returned context is canceled when the controller is done: immediately
// after an interrupted or failed startup, and only after the graceful
// shutdown chain completes in steady state.
//
// In default mode, interrupted startup skips memberlist Leave and leader lease release;
// peers converge through the memberlist suspicion timeout (a few seconds with
// the tuned probe settings) and the lease expires via TTL. Both self-heal
// without operator action. Upgrade path: run the shutdown chain in the
// interrupted branch once graceful leaf cleanup during default startup is required.
// Early-listener mode instead waits for startup to release its partial state before cleanup.
func (sc *Controller) Run(stop <-chan os.Signal) (context.Context, error) {
	ctx, cancel := context.WithCancel(logs.NewContext())
	startupDone := make(chan startupResult)
	go sc.start(ctx, startupDone)
	return ctx, sc.run(ctx, cancel, stop, startupDone)
}

func (sc *Controller) run(ctx context.Context, cancel context.CancelFunc, stop <-chan os.Signal, startupDone <-chan startupResult) error {
	result, stopReceived := awaitStartup(startupDone, stop)
	if result == nil || result.err != nil {
		cancel()
		var err error
		if result != nil {
			err = result.err
			klog.FromContext(ctx).Error(err, "startup failed, exiting")
		} else if !sc.readyBeforeConfig {
			klog.FromContext(ctx).Info("termination signal during startup, exiting without graceful cleanup")
		}
		if sc.readyBeforeConfig {
			sc.shutdownAfterStartup(startupDone)
		}
		return err
	}
	sc.active.Store(true)
	if result.listener != nil {
		sc.serveHTTPServers(result.listener)
	}

	go func() {
		// awaitStartup may already have consumed the signal. In that case, drain immediately.
		if !stopReceived {
			<-stop
		}
		log := klog.FromContext(ctx)
		log.Info("Waiting for E2B business traffic to become idle")
		drainStart := time.Now()
		sc.activity.waitAndSeal()
		log.Info("E2B business traffic idle; admission sealed", "drainDuration", time.Since(drainStart))
		shutdownCtx, shutdownCancel := context.WithTimeout(logs.NewContext("action", "shutdown"), consts.ShutdownTimeout)
		defer shutdownCancel()
		sc.shutdown(shutdownCtx, cancel)
	}()
	return nil
}

func (sc *Controller) shutdownAfterStartup(startupDone <-chan startupResult) {
	ctx, cancel := context.WithTimeout(logs.NewContext("action", "shutdown"), consts.ShutdownTimeout)
	defer cancel()
	go func() {
		<-startupDone
		sc.shutdown(ctx, cancel)
	}()
	<-ctx.Done()
}

type startupResult struct {
	listener net.Listener // Only default startup has a listener waiting to be served.
	err      error
}

func (sc *Controller) start(ctx context.Context, done chan<- startupResult) {
	defer close(done)
	listener, err := sc.startComponents(ctx)
	result := startupResult{listener: listener, err: err}
	select {
	case done <- result: // The receiver now owns the pending listener.
	case <-ctx.Done():
		// Default startup was interrupted before the handoff. Early listeners
		// and their dependencies are already owned by shutdownAfterStartup.
		if listener != nil {
			if err := listener.Close(); err != nil {
				klog.FromContext(ctx).Error(err, "Failed to close unused E2B listener")
			}
			if sc.keys != nil {
				sc.keys.Stop()
			}
		}
	}
}

func (sc *Controller) startComponents(ctx context.Context) (net.Listener, error) {
	if sc.manager == nil {
		if err := sc.Init(ctx); err != nil {
			return nil, err
		}
	}
	if sc.readyBeforeConfig {
		if err := sc.manager.StartTransports(ctx); err != nil {
			return nil, err
		}
	} else if err := sc.startManager(ctx); err != nil {
		return nil, err
	}

	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", sc.server.Addr)
	if err != nil {
		return nil, fmt.Errorf("listen for E2B API on %s: %w", sc.server.Addr, err)
	}

	if sc.readyBeforeConfig {
		sc.serveHTTPServers(listener)
		listener = nil // The HTTP server now owns the listener.
		if err := sc.awaitConfiguration(ctx); err != nil {
			return nil, err
		}
		if err := sc.startManager(ctx); err != nil {
			return nil, err
		}
	}
	if sc.keys != nil {
		sc.keys.Run()
	}
	return listener, ctx.Err()
}

func (sc *Controller) startManager(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sc.manager.Run(ctx, sc.systemCacheObjects()...); err != nil {
		return fmt.Errorf("sandbox manager failed to start: %w", err)
	}
	return ctx.Err()
}

func (sc *Controller) systemCacheObjects() []client.Object {
	if sc.keyCfg == nil {
		return nil
	}
	objects := []client.Object{&corev1.Namespace{}}
	if sc.keyCfg.Mode != keys.StorageModeMySQL {
		objects = append(objects, &corev1.Secret{})
	}
	return objects
}

func (sc *Controller) businessReady() bool {
	return !sc.readyBeforeConfig || sc.active.Load()
}

// Prefer an available startup result. Report a consumed signal so steady-state
// shutdown can drain immediately without waiting for a second signal.
func awaitStartup(startupDone <-chan startupResult, stop <-chan os.Signal) (result *startupResult, stopReceived bool) {
	select {
	case ready := <-startupDone:
		return &ready, false
	case <-stop:
		select {
		case ready := <-startupDone:
			return &ready, true
		default:
			return nil, true
		}
	}
}

func (sc *Controller) serveHTTPServers(listener net.Listener) {
	go func() {
		klog.InfoS("Starting Server", "address", listener.Addr().String())
		if err := sc.server.Serve(listener); err != nil &&
			!errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			klog.Fatalf("HTTP server failed: %v", err)
		}
	}()
	if sc.metricsServer != nil {
		go serveMetrics(sc.metricsServer)
	}
}

func serveMetrics(server *http.Server) {
	klog.InfoS("Starting metrics server", "address", server.Addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		// Metrics live only on this listener once a dedicated port is configured,
		// so a bind failure is a fatal misconfiguration, matching the control API listener.
		klog.Fatalf("metrics HTTP server failed to start: %v", err)
	}
}

func shutdownHTTPServer(ctx context.Context, srv *http.Server, msg string) {
	if srv == nil {
		return
	}
	if err := srv.Shutdown(ctx); err != nil {
		klog.ErrorS(err, msg)
	}
}

func (sc *Controller) shutdown(ctx context.Context, cancel context.CancelFunc) {
	sc.active.Store(false)
	log := klog.FromContext(ctx)
	log.Info("Shutting down server...")
	defer cancel()
	if sc.configCancel != nil {
		sc.configCancel()
		select {
		case <-sc.configDone:
		case <-ctx.Done():
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		shutdownHTTPServer(ctx, sc.server, "HTTP server forced to shutdown")
	}()
	go func() {
		defer wg.Done()
		shutdownHTTPServer(ctx, sc.metricsServer, "metrics HTTP server forced to shutdown")
	}()
	wg.Wait()
	if sc.manager != nil {
		sc.manager.Stop(ctx)
	}
	if sc.keys != nil {
		// known-limit: KeyStorage.Stop has no context. On budget expiry the
		// process exits without draining it; a context-aware storage lifecycle
		// would allow the leaf worker itself to honor the remaining budget.
		done := make(chan struct{})
		go func() { sc.keys.Stop(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	klog.InfoS("Server exited")
}

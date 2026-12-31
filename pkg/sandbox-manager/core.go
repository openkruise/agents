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
	"crypto/tls"
	stderrors "errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/configreload"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/peers"
	"github.com/openkruise/agents/pkg/peersecurity"
	"github.com/openkruise/agents/pkg/proxy"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	"github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	infraid "github.com/openkruise/agents/pkg/sandbox-manager/infra/id"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandbox-manager/quota"
	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/utils/runtime"
)

// QuotaEnforcer is the minimal surface sandbox-manager needs for admission, delete release, and cleanup.
// ConfigureQuota wires the production implementation.
type QuotaEnforcer interface {
	Acquire(ctx context.Context, req quota.AcquireRequest) error
	Release(ctx context.Context, req quota.ReleaseRequest) error
	Cleanup(ctx context.Context, user string) error
}

// Backend error details can contain credentials; return a fixed reload category.
var errQuotaReloadIncomplete = stderrors.New("quota redis reload incomplete")

type GetInfraBuilderFunc func() (infra.Builder, error)

type GetPeersFunc func() (peers.Peers, error)

type SandboxManagerBuilder struct {
	instance        *SandboxManager
	opts            config.SandboxManagerOptions
	buildInfraFunc  GetInfraBuilderFunc
	useSandboxInfra bool
	getPeersFunc    GetPeersFunc
	requestAdapter  proxy.RequestAdapter
	peerSecurity    peersecurity.Inputs
	peerReader      client.Reader
	// runtimeTLSBundle is the client TLS bundle for reaching TLS-capable
	// agent-runtimes. It is carried on the builder rather than on
	// config.SandboxManagerOptions (which the cache layer imports) and handed to
	// the sandbox infra so claim/clone post-processing can resolve the
	// per-sandbox runtime transport. Nil disables runtime TLS.
	runtimeTLSBundle *runtime.TLSBundle
}

func NewSandboxManagerBuilder(opts config.SandboxManagerOptions) *SandboxManagerBuilder {
	opts = config.InitOptions(opts)
	return &SandboxManagerBuilder{
		instance: &SandboxManager{
			proxy:                    proxy.NewServer(opts),
			memberlistBindPort:       opts.MemberlistBindPort,
			bindAddress:              opts.BindAddress,
			systemNamespace:          opts.SystemNamespace,
			secretsNamespace:         opts.SecretsNamespace,
			maxSecrets:               opts.MaxSecrets,
			enableShortID:            opts.EnableShortSandboxID,
			shortIDPrefix:            opts.ShortSandboxIDPrefix,
			primary:                  &primaryState{},
			trafficTokenOptions:      identity.TokenOptions{RequestedValidity: opts.TrafficAccessToken.Validity},
			trafficTokenSingleflight: newTrafficTokenSingleflight(),
			trafficTokenIssues:       trafficTokenIssueLifecycle{timeout: defaultTrafficTokenIssueTimeout},
		},
		opts: opts,
	}
}

func (b *SandboxManagerBuilder) WithSandboxInfra() *SandboxManagerBuilder {
	b.useSandboxInfra = true
	b.buildInfraFunc = func() (infra.Builder, error) {
		mgr, health, err := infracache.NewControllerManagerWithHealth(b.opts.RestConfig, infracache.CacheScope{
			SandboxNamespace:     b.opts.SandboxNamespace,
			SystemNamespace:      b.opts.SystemNamespace,
			SecretsNamespace:     b.opts.SecretsNamespace,
			SandboxLabelSelector: b.opts.SandboxLabelSelector,
		})
		if err != nil {
			return nil, err
		}
		cache, err := infracache.NewCacheWithHealth(mgr, health, false)
		if err != nil {
			return nil, err
		}
		if err := cache.EnableTemplateBuilds(); err != nil {
			return nil, err
		}
		if b.opts.EnableVolumeAPI {
			cache.WithVolumeInformers()
		}
		// Sandbox Infra starts the shared controller manager through Cache.Run.
		b.instance.systemKube = systemKubernetesFromCluster(mgr)
		b.instance.systemCluster = nil
		return sandboxcr.NewInfraBuilder(b.opts).
			WithCache(cache).
			WithRouteReader(b.instance.proxy).
			WithAPIReader(mgr.GetAPIReader()).
			WithRuntimeTLSBundle(b.runtimeTLSBundle), nil
	}
	return b
}

// WithRuntimeTLSBundle supplies the client TLS bundle used to reach TLS-capable
// agent-runtimes. It may be called in any order relative to WithSandboxInfra
// because the infra builder is materialized lazily at Build time. A nil bundle
// (the default) keeps every runtime call on the legacy plaintext paths.
func (b *SandboxManagerBuilder) WithRuntimeTLSBundle(bundle *runtime.TLSBundle) *SandboxManagerBuilder {
	b.runtimeTLSBundle = bundle
	return b
}

func (b *SandboxManagerBuilder) WithCustomInfra(builderFunc GetInfraBuilderFunc) *SandboxManagerBuilder {
	b.useSandboxInfra = false
	b.buildInfraFunc = builderFunc
	return b
}

func (b *SandboxManagerBuilder) WithPeerSecurity(inputs peersecurity.Inputs) *SandboxManagerBuilder {
	b.peerSecurity = inputs
	return b
}

func (b *SandboxManagerBuilder) WithMemberlistPeers() *SandboxManagerBuilder {
	b.getPeersFunc = func() (peers.Peers, error) {
		if b.opts.SystemNamespace == "" {
			return nil, fmt.Errorf("system namespace is empty")
		}
		if b.opts.PeerSelector == "" {
			return nil, fmt.Errorf("peer selector is empty")
		}
		if _, err := labels.Parse(b.opts.PeerSelector); err != nil {
			return nil, fmt.Errorf("invalid peer selector: %w", err)
		}
		if b.opts.RestConfig == nil {
			return nil, fmt.Errorf("rest config is required for peer discovery")
		}
		peerClient, err := client.New(b.opts.RestConfig, client.Options{})
		if err != nil {
			return nil, fmt.Errorf("create peer client: %w", err)
		}
		b.peerReader = peerClient
		// build node name of sandbox-manager
		nodeName := os.Getenv("HOSTNAME")
		if nodeName == "" {
			nodeName = os.Getenv("POD_NAME")
		}
		if nodeName == "" {
			nodeName = uuid.NewString()[:8]
		}
		return peers.NewMemberlistPeers(
			peerClient,
			peers.NodePrefixSandboxManager+nodeName,
			b.opts.SystemNamespace,
			b.opts.PeerSelector), nil
	}

	return b
}

func (b *SandboxManagerBuilder) WithRequestAdapter(adapter proxy.RequestAdapter) *SandboxManagerBuilder {
	b.requestAdapter = adapter
	return b
}

// WithQuotaEnforcer injects a quota enforcer before Build.
// ConfigureQuota overwrites this value; tests using this helper skip configuration.
func (b *SandboxManagerBuilder) WithQuotaEnforcer(qe QuotaEnforcer) *SandboxManagerBuilder {
	b.instance.quota = qe
	return b
}

func (b *SandboxManagerBuilder) Build() (*SandboxManager, error) {
	if err := sandboxid.ValidatePrefix(b.opts.ShortSandboxIDPrefix); err != nil {
		return nil, errors.NewError(errors.ErrorInternal, "short sandbox id prefix: %v", err)
	}
	if len(b.opts.ShortSandboxIDPrefix)+sandboxid.ShortIDLength > content.LabelValueMaxLength {
		return nil, errors.NewError(
			errors.ErrorInternal,
			"short sandbox id prefix %q is too long: prefix plus %d-character short ID must fit a %d-character label value, so the prefix may use at most %d characters",
			b.opts.ShortSandboxIDPrefix,
			sandboxid.ShortIDLength,
			content.LabelValueMaxLength,
			content.LabelValueMaxLength-sandboxid.ShortIDLength,
		)
	}
	if err := config.ValidateTrafficAccessTokenOptions(b.opts.TrafficAccessToken); err != nil {
		return nil, errors.NewError(errors.ErrorInternal, "invalid traffic access token options: %v", err)
	}
	// Build infra
	if b.buildInfraFunc == nil {
		return nil, errors.NewError(errors.ErrorInternal, "infra builder is not configured: call WithSandboxInfra or WithCustomInfra before Build")
	}
	builder, err := b.buildInfraFunc()
	if err != nil {
		return nil, errors.NewError(errors.ErrorInternal, "failed to get infra builder: %v", err)
	}
	b.instance.infra = builder.Build()
	if b.instance.infra == nil {
		return nil, errors.NewError(errors.ErrorInternal, "sandbox infrastructure is not configured")
	}
	b.instance.infraID = ""
	if _, ok := b.instance.infra.(*sandboxcr.Infra); ok {
		b.instance.infraID = infraid.OpenKruise
	}
	routeSource := b.instance.infra.GetSandboxRouteSource()
	if routeSource == nil {
		return nil, errors.NewError(errors.ErrorInternal, "sandbox route source is not configured")
	}
	b.instance.routeSource = routeSource

	if !b.useSandboxInfra && b.opts.RestConfig != nil {
		systemCluster, err := newSystemCluster(b.opts.RestConfig, b.opts.SystemNamespace)
		if err != nil {
			return nil, errors.NewError(errors.ErrorInternal, "failed to build system Kubernetes dependencies: %v", err)
		}
		b.instance.systemKube = systemKubernetesFromCluster(systemCluster)
		b.instance.systemCluster = systemCluster
	}
	if b.instance.enableShortID && (b.instance.systemKube.Client == nil || b.instance.systemKube.APIReader == nil) {
		return nil, errors.NewError(errors.ErrorInternal, "short sandbox ID requires a system Kubernetes client and API reader")
	}

	// Build peers from RestConfig, not from the sandbox cache or Infra.
	if b.getPeersFunc != nil {
		peersManager, err := b.getPeersFunc()
		if err != nil {
			return nil, errors.NewError(errors.ErrorInternal, "failed to get peers manager: %v", err)
		}
		b.instance.peersManager = peersManager
		b.instance.proxy.SetPeersManager(peersManager)
	}
	b.instance.peerSecurity = b.peerSecurity
	b.instance.peerReader = b.peerReader
	if b.peerSecurity.Configured() && b.peerReader == nil {
		return nil, errors.NewError(errors.ErrorInternal, "peer security is configured but peer discovery is not")
	}

	// Wire request adapter onto the proxy if provided
	if b.requestAdapter != nil {
		b.instance.proxy.SetRequestAdapter(b.requestAdapter)
	}

	if b.opts.RestConfig != nil {
		elector, err := newPrimaryElector(b.opts, b.instance.primary)
		if err != nil {
			return nil, errors.NewError(errors.ErrorInternal, "failed to create primary elector: %v", err)
		}
		b.instance.elector = elector
	} else {
		b.instance.primary.set(true)
	}

	// The /metrics registry is process-wide, so recording and exposure of legacy
	// claim/pause/resume/delete *_responses counters cannot be scoped to a manager instance.
	if b.opts.EnableDeprecatedResponseMetrics {
		registerDeprecatedResponseMetrics()
	}

	return b.instance, nil
}

type SandboxManager struct {
	peersManager       peers.Peers
	memberlistBindPort int
	bindAddress        string
	peerSecurity       peersecurity.Inputs
	peerReader         client.Reader

	infra             infra.Infrastructure
	infraID           infraid.ID
	proxy             *proxy.Server
	transportsStarted bool

	systemKube    SystemKubernetes
	systemCluster cluster.Cluster // Owned by Manager when using a custom Infra.
	systemCancel  context.CancelFunc

	routeSource sandboxroute.Source

	systemNamespace   string
	secretsNamespace  string
	maxSecrets        int
	enableShortID     bool
	shortIDPrefix     string
	generateSandboxID func() (string, error)

	primary *primaryState
	elector *primaryElector

	quota          QuotaEnforcer          // nil until ConfigureQuota or builder injection
	quotaAntiDrift *quota.AntiDriftDriver // nil when Redis is not configured
	// quotaRedisBackend owns the Redis connection, which ReloadQuota replaces in
	// place. Always close through the backend so the connection currently in use
	// is closed; a cached *redis.Client would point at a stale connection.
	quotaRedisBackend *quota.RedisBackend
	quotaOptions      config.QuotaOptions
	quotaReloadMu     sync.Mutex

	trafficTokenOptions      identity.TokenOptions
	trafficTokenSingleflight *trafficTokenSingleflight
	trafficTokenIssues       trafficTokenIssueLifecycle
}

// ConfigureQuota assembles the quota subsystem once, before configuration starts.
// When opts.RedisAddr is empty, a no-op backend is used (limited keys are accepted but unenforced).
// subjects may be nil when key storage is disabled.
func (m *SandboxManager) ConfigureQuota(ctx context.Context, opts config.QuotaOptions, subjects quotaspec.SubjectLister) error {
	log := klog.FromContext(ctx)
	m.quotaOptions = opts
	if opts.RedisAddr == "" {
		m.quota = quota.NewManager(quota.NoopBackend{})
		log.Info("api-key quota Redis is not configured; limited keys are accepted but unenforced")
		return nil
	}
	provider, ok := m.infra.(infra.QuotaSandboxSourceProvider)
	if !ok {
		return fmt.Errorf("api-key quota Redis is configured but quota sandbox source is not available")
	}
	source := provider.GetQuotaSandboxSource()
	if source == nil {
		return fmt.Errorf("api-key quota Redis is configured but quota sandbox source is not available")
	}

	// Apply defensive defaults for programmatic callers that skip InitOptions.
	if opts.OperationTimeout <= 0 {
		opts.OperationTimeout = consts.DefaultQuotaRedisOperationTimeout
	}
	if opts.BreakerN <= 0 {
		opts.BreakerN = consts.DefaultQuotaRedisBreakerN
	}
	if opts.BreakerD <= 0 {
		opts.BreakerD = consts.DefaultQuotaRedisBreakerD
	}
	if opts.AntiDriftInterval <= 0 {
		opts.AntiDriftInterval = consts.DefaultQuotaAntiDriftInterval
	}
	if opts.AntiDriftGrace <= 0 {
		opts.AntiDriftGrace = consts.DefaultQuotaAntiDriftGrace
	}

	redisBackend := quota.NewRedisBackend(nil, opts.OperationTimeout)
	hotBackend := quota.NewBreakerBackend(redisBackend, opts.BreakerN, opts.BreakerD)
	// Request admission and anti-drift events share this breaker so Redis release
	// failures trip request-path fail-open behavior instead of drifting silently.
	driver := quota.NewAntiDriftDriver(quota.AntiDriftConfig{
		Interval: opts.AntiDriftInterval,
		Grace:    opts.AntiDriftGrace,
	}, m, subjects, source, hotBackend)
	subscription, err := source.Subscribe(ctx, driver.QuotaEventHandler())
	if err != nil {
		return err
	}
	driver.SetSubscription(subscription)
	m.quota = quota.NewManager(hotBackend)
	m.quotaAntiDrift = driver
	m.quotaRedisBackend = redisBackend
	log.Info("api-key quota Redis configured; Redis transport errors fail open", "addr", opts.RedisAddr)
	return nil
}

// ReloadQuota verifies candidate Redis credentials and swaps the connection in
// place. The backend, breaker, quota manager and repair driver stay stable.
func (m *SandboxManager) ReloadQuota(ctx context.Context, changes map[string]string) (configreload.Result, error) {
	log := klog.FromContext(ctx)
	m.quotaReloadMu.Lock()
	defer m.quotaReloadMu.Unlock()
	if m.quotaRedisBackend == nil {
		log.Info("quota redis credentials not applied: quota enforcement is disabled")
		return configreload.NotNecessary, nil
	}
	next := m.quotaOptions
	if value, ok := changes[configreload.RedisUsername]; ok {
		next.RedisUsername = value
	}
	if value, ok := changes[configreload.RedisPassword]; ok {
		next.RedisPassword = value
	}
	// Every explicit intent is verified, including a retry that returns to old inputs.
	// The dispatcher bounds each reload attempt, including verification and publication.
	client := redis.NewClient(&redis.Options{
		Addr:                  next.RedisAddr,
		DB:                    next.RedisDB,
		Username:              next.RedisUsername,
		Password:              next.RedisPassword,
		DialTimeout:           5 * time.Second,
		ReadTimeout:           5 * time.Second,
		WriteTimeout:          5 * time.Second,
		ContextTimeoutEnabled: true,
	})
	if err := quota.NewRedisBackend(client, next.OperationTimeout).Verify(ctx); err != nil {
		// Redis errors can contain credentials or server-supplied sensitive text.
		log.Error(nil, "quota redis connection verification failed", "category", "connection_preparation")
		if closeErr := client.Close(); closeErr != nil {
			log.Info("failed to close rejected quota connection")
		}
		return "", errQuotaReloadIncomplete
	}
	published, err := m.quotaRedisBackend.ReplaceClient(ctx, client)
	if !published {
		if closeErr := client.Close(); closeErr != nil {
			log.Info("failed to close rejected quota connection")
		}
		return "", fmt.Errorf("%w: %w", errQuotaReloadIncomplete, err)
	}
	if err != nil {
		// Publication succeeded. A close error cannot undo the new connection.
		log.Info("failed to close drained quota connection")
	}
	m.quotaOptions = next
	return configreload.Accepted, nil
}

// CleanupQuota removes quota state for the given user (e.g. after API-key deletion).
// Safe to call when quota is not initialized.
func (m *SandboxManager) CleanupQuota(ctx context.Context, user string) error {
	if m == nil || m.quota == nil || user == "" {
		return nil
	}
	return m.quota.Cleanup(ctx, user)
}

// Run starts the manager. systemCacheObjects are the resource types that must
// sync before startup completes when the manager owns a separate system cache.
func (m *SandboxManager) Run(ctx context.Context, systemCacheObjects ...client.Object) (startupErr error) {
	log := klog.FromContext(ctx)

	if m.routeSource != nil {
		if err := m.routeSource.Subscribe(ctx, m.handleSandboxRouteEvent); err != nil {
			return fmt.Errorf("subscribe manager route feeder: %w", err)
		}
	}

	if m.systemCluster != nil {
		cancel, err := startSystemCluster(ctx, m.systemCluster, systemCacheObjects...)
		if err != nil {
			return err
		}
		m.systemCancel = cancel
		defer func() {
			if startupErr != nil {
				cancel()
			}
		}()
	}

	if m.elector != nil {
		go m.elector.Run(ctx)
	} else {
		m.primary.set(true)
	}

	if err := m.infra.Run(ctx); err != nil {
		return err
	}
	m.trafficTokenIssues.init(ctx)
	if m.enableShortID {
		if err := m.initializeSandboxIDGenerator(ctx); err != nil {
			return err
		}
	}

	// Local peer credentials are validated before the route listener binds so
	// a misconfigured replica never advertises itself.
	if err := m.StartTransports(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.peersManager != nil {
		if err := m.peersManager.Start(ctx, m.bindAddress, m.memberlistBindPort); err != nil {
			m.proxy.Stop(ctx)
			return fmt.Errorf("failed to start memberlist: %w", err)
		}
		log.Info("memberlist started successfully")
	} else {
		log.Info("peers manager not configured, skip starting memberlist")
	}
	if m.quotaAntiDrift != nil {
		m.quotaAntiDrift.Run(ctx)
	}
	return nil
}

// StartTransports starts controlled listeners without starting business workers
// or advertising membership. Startup is serialized by the Controller; Run reuses
// these listeners after initial configuration and route synchronization.
func (m *SandboxManager) StartTransports(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.transportsStarted {
		return nil
	}
	if err := m.applyPeerSecurity(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The route listener accepts refreshes before memberlist advertises this
	// replica; peers start syncing as soon as the background join succeeds.
	klog.InfoS("starting proxy")
	if err := m.proxy.Run(); err != nil {
		return fmt.Errorf("failed to start proxy: %w", err)
	}
	m.transportsStarted = true
	return nil
}

func (m *SandboxManager) initializeSandboxIDGenerator(ctx context.Context) error {
	workerID, err := m.allocateWorkerID(ctx, m.shortIDPrefix)
	if err != nil {
		return fmt.Errorf("allocate sandbox ID worker for prefix %q: %w", m.shortIDPrefix, err)
	}
	generator, err := sandboxid.NewGenerator(workerID)
	if err != nil {
		return err
	}
	m.generateSandboxID = generator
	klog.FromContext(ctx).Info("sandbox ID generator initialized", "workerID", workerID, "prefix", m.shortIDPrefix)
	return nil
}

func (m *SandboxManager) applyPeerSecurity(ctx context.Context) error {
	if m.peerReader == nil {
		if m.peerSecurity.Configured() {
			return fmt.Errorf("peer security is configured but the peer client is not")
		}
		return nil
	}
	loadCtx, cancel := context.WithTimeout(ctx, peersecurity.LoadTimeout)
	defer cancel()
	secretKey, serverTLS, clientTLS, err := peersecurity.Load(loadCtx, m.peerReader, m.peerSecurity)
	if err != nil {
		return fmt.Errorf("load peer security: %w", err)
	}
	if len(secretKey) > 0 {
		memberlist, ok := m.peersManager.(*peers.MemberlistPeers)
		if !ok {
			return fmt.Errorf("memberlist secret key is configured but the peer manager does not accept it")
		}
		memberlist.SetSecretKey(secretKey)
	}
	if serverTLS != nil {
		// The peer listener serves peers only and its probes are bare TCP
		// connects, so inbound peer HTTPS can demand a client certificate
		// during the handshake and drop unauthenticated peers there.
		cfg := serverTLS.Clone()
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		m.proxy.SetPeerServerTLS(cfg)
	}
	m.proxy.SetPeerOutbound(clientTLS)
	return nil
}

func (m *SandboxManager) Stop(ctx context.Context) {
	log := klog.FromContext(ctx)
	if err := m.trafficTokenIssues.stop(ctx); err != nil {
		log.Error(err, "failed to stop traffic access token issuance")
	}
	if m.elector != nil {
		m.elector.Stop(ctx)
	}
	m.proxy.Stop(ctx)
	m.infra.Stop(ctx)
	if m.systemCancel != nil {
		m.systemCancel()
	}
	if m.peersManager != nil {
		if err := m.peersManager.Stop(ctx); err != nil {
			log.Error(err, "failed to stop peers manager")
		}
	}
	// Stop quota anti-drift before closing the Redis client
	if m.quotaAntiDrift != nil {
		m.quotaAntiDrift.Stop(ctx)
	}
	// Close through the backend: ReloadQuota may have replaced the connection.
	if m.quotaRedisBackend != nil {
		if err := m.quotaRedisBackend.Close(ctx); err != nil {
			log.Error(err, "failed to close quota Redis client")
		}
	}
}

func (m *SandboxManager) GetInfra() infra.Infrastructure {
	return m.infra
}

func (m *SandboxManager) IsPrimary() bool {
	if m == nil || m.primary == nil {
		return true
	}
	return m.primary.IsPrimary()
}

func (m *SandboxManager) WaitPrimary(ctx context.Context) error {
	if m == nil || m.primary == nil {
		return nil
	}
	return m.primary.WaitPrimary(ctx)
}

func (m *SandboxManager) PrimaryChanged() <-chan struct{} {
	if m == nil || m.primary == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return m.primary.PrimaryChanged()
}

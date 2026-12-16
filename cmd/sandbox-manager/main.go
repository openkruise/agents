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

package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"         // Added for pprof server
	_ "net/http/pprof" // #nosec -- intentional pprof endpoint for diagnostics
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"
	zapRaw "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	agentsclient "github.com/openkruise/agents/client"
	"github.com/openkruise/agents/pkg/configreload"
	"github.com/openkruise/agents/pkg/externalgate"
	"github.com/openkruise/agents/pkg/peersecurity"
	"github.com/openkruise/agents/pkg/sandbox-manager/clients"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	"github.com/openkruise/agents/pkg/sandboxroute/refresh"
	"github.com/openkruise/agents/pkg/servers/e2b"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/network"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

// validateE2BTimeoutFlags rejects a non-positive E2B max timeout, which would
// make every request violate the API ceiling.
func validateE2BTimeoutFlags(maxTimeout int) error {
	if maxTimeout <= 0 {
		return fmt.Errorf("--e2b-max-timeout must be greater than 0, got %d", maxTimeout)
	}
	return nil
}

// Memberlist starts after configuration. Detect conflicts with the service
// listeners before they can make the pod Ready.
func validateListenerPorts(metricsPort, controlPort, memberlistBindPort int, disableEnvoyExtProc bool) error {
	if metricsPort < 0 || metricsPort > 65535 {
		return fmt.Errorf("--metrics-port must be 0 or a valid TCP port in the range 1-65535, got %d", metricsPort)
	}
	if memberlistBindPort <= 0 {
		memberlistBindPort = config.DefaultMemberlistBindPort
	}
	switch {
	case memberlistBindPort > 65535:
		return fmt.Errorf("--memberlist-bind-port exceeds the maximum TCP port 65535: %d", memberlistBindPort)
	case memberlistBindPort == controlPort:
		return fmt.Errorf("--port (%d) must differ from --memberlist-bind-port", controlPort)
	case memberlistBindPort == metricsPort:
		return fmt.Errorf("--metrics-port (%d) must differ from --memberlist-bind-port (%d) when using a dedicated metrics listener", metricsPort, memberlistBindPort)
	case memberlistBindPort == refresh.DefaultPort:
		return fmt.Errorf("--memberlist-bind-port (%d) conflicts with the route refresh listener", memberlistBindPort)
	case !disableEnvoyExtProc && memberlistBindPort == consts.ExtProcPort:
		return fmt.Errorf("--memberlist-bind-port (%d) conflicts with the Envoy ext-proc listener", memberlistBindPort)
	}
	return nil
}

// newStartupSecretClient serves the fixed runtime TLS bootstrap only. Runtime
// configuration uses its dedicated informer instead of this direct client.
func newStartupSecretClient(clientConfig *rest.Config, runtimeClientCertSecret string) (ctrlclient.Client, error) {
	if runtimeClientCertSecret == "" {
		return nil, nil
	}
	return ctrlclient.New(clientConfig, ctrlclient.Options{})
}

func main() {
	// Define variables for pprof configuration
	var enablePprof bool
	var pprofAddr string

	// Define variables for server configuration
	var port int
	var metricsPort int
	var e2bAdminKey string
	var e2bEnableAuth bool
	var e2bEnableVolumeAPI bool
	var domain string
	var e2bMaxTimeout int
	var e2bNetworkAnnotation bool
	var enableShortSandboxID bool
	var enableDeprecatedResponseMetrics bool
	var shortSandboxIDPrefix string
	var sysNs string
	var externalCalloutDynamicConfig string
	var externalCalloutMaxInflight int64
	var externalCalloutTimeout time.Duration
	var peerSelector string
	var networkInterface string
	var sandboxNamespace string
	var sandboxLabelSelector string
	var maxClaimWorkers int
	var maxCreateQPS int
	var extProcMaxConcurrency uint32
	var disableEnvoyExtProc bool
	var kubeClientQPS float64
	var kubeClientBurst int
	var memberlistBindPort int
	var e2bKeyStorage string
	var e2bKeyHashPepperDefault string
	var e2bKeyStorageDisableAutoMigrate bool
	var quotaRedisAddr string
	var quotaRedisDB int
	var quotaRedisOperationTimeout time.Duration
	var quotaRedisBreakerN int
	var quotaRedisBreakerD time.Duration
	var quotaAntiDriftInterval time.Duration
	var quotaAntiDriftGrace time.Duration
	var runtimeClientCertSecret string
	var peerKeySecret string
	var peerTLSServerSecret string
	var peerTLSClientSecret string
	var peerAllowedClientCNs string
	var trafficTokenValidity time.Duration
	var trafficTokenMinValidity time.Duration
	var trafficTokenMaxValidity time.Duration
	var secretConfigRef string
	var readyBeforeConfig bool

	utilfeature.DefaultMutableFeatureGate.AddFlag(pflag.CommandLine)
	pflag.BoolVar(&readyBeforeConfig, "ready-before-config", false, "With --secret-config, start probe listeners early and reject Control API business requests until initialization completes. Sandbox traffic follows available routes")

	// Register the new pprof flags
	pflag.BoolVar(&enablePprof, "enable-pprof", false, "Enable pprof profiling")
	pflag.StringVar(&pprofAddr, "pprof-addr", ":6060", "The address the pprof debug maps to.")

	// Register server configuration flags
	pflag.IntVar(&port, "port", 8080, "The port the server listens on")
	pflag.IntVar(&metricsPort, "metrics-port", 0,
		"Port for GET /metrics and GET /health; 0 or the same value as --port serves both on the control API listener")
	pflag.StringVar(&e2bAdminKey, "e2b-admin-key", "", "E2B admin API key. Empty skips creating and rotating the canonical admin key; --e2b-enable-auth still controls authentication")
	pflag.BoolVar(&e2bEnableAuth, "e2b-enable-auth", true, "Enable E2B authentication")
	pflag.BoolVar(&e2bEnableVolumeAPI, "e2b-enable-volume-api", false, "Enable the E2B volume management API endpoints (/volumes)")
	pflag.StringVar(&domain, "e2b-domain", "",
		"Static E2B domain. When empty, the domain is resolved per-request from "+
			"the HTTP Host header (api. prefix stripped for native paths; host "+
			"preserved for /kruise/* customized paths).")
	pflag.IntVar(&e2bMaxTimeout, "e2b-max-timeout", models.DefaultMaxTimeout, "E2B maximum timeout in seconds")
	pflag.BoolVar(&e2bNetworkAnnotation, "e2b-network-annotation", false,
		"Persist network policies for new E2B sandboxes as annotations. Requires Agentio Sandbox policy discovery and outbound traffic through the Agentio egress gateway.")
	pflag.BoolVar(&enableShortSandboxID, "enable-short-sandbox-id", false, "Assign short IDs to successfully claimed or cloned Sandboxes")
	pflag.BoolVar(&enableDeprecatedResponseMetrics, "enable-deprecated-response-metrics", true,
		"Deprecated: keep recording and exposing sandbox_claim_creation_responses and the legacy "+
			"sandbox_{pause,resume,delete}_responses counters, which have migrated to sandbox_claim_total and "+
			"sandbox_{pause,resume,delete}_total respectively. When disabled, the legacy counters are "+
			"neither recorded nor exposed; the operation counts remain available on the _total counters. "+
			"Will be removed in a future release.")
	pflag.StringVar(&shortSandboxIDPrefix, "short-sandbox-id-prefix", "",
		"Prefix prepended verbatim to newly assigned short Sandbox IDs when --enable-short-sandbox-id is set; "+
			"must start with a lowercase letter or digit and otherwise contain only lowercase letters, digits, or hyphens; "+
			"must not contain the legacy ID separator --; "+
			"at most 50 characters (validated at startup: prefix plus the 13-character short ID must fit a 63-character Kubernetes label value); "+
			"with Native E2B dynamic domains (<port>-<sandbox-id>.<domain>) keep the prefix at 44 characters or fewer so the DNS label stays valid; during mixed-version rollout keep it at 37 characters or fewer; the customized path is not subject to this DNS limit; "+
			"use the same value on every sandbox-manager replica")
	pflag.StringVar(&sysNs, "system-namespace", utils.DefaultSandboxDeployNamespace, "The namespace where the sandbox manager is running (required)")
	pflag.StringVar(&externalCalloutDynamicConfig, "external-callout-dynamic-configmap", "",
		"Tenant ConfigMap reference (namespace/name:key) holding the external callout adapter registry "+
			"(dynamicConfig form, TTL re-read), gating claim and clone delivery for trigger-stamped sandboxes. "+
			"Empty disables the gate; trigger-stamped claims/clones then fail closed.")
	pflag.Int64Var(&externalCalloutMaxInflight, "external-callout-max-inflight", externalgate.DefaultMaxInflight,
		"Maximum in-flight external callout invocations across the manager.")
	pflag.DurationVar(&externalCalloutTimeout, "external-callout-timeout", externalgate.DefaultTimeout,
		"Default deadline for a single external callout invocation; individual adapters may override it.")
	pflag.StringVar(&peerSelector, "peer-selector", "", "Peer selector for sandbox manager (required)")
	pflag.StringVar(&networkInterface, "network-interface", "", "Network interface whose single global-unicast address (IPv4 preferred, IPv6 otherwise) serves sandbox-cluster traffic")
	pflag.StringVar(&sandboxNamespace, "sandbox-namespace", "", "Namespace to filter sandbox-related custom resources (Sandbox, SandboxSet, Checkpoint, SandboxTemplate, TrafficPolicy). Defaults to all.")
	pflag.StringVar(&sandboxLabelSelector, "sandbox-label-selector", "", "Label selector to filter sandbox-related custom resources (Sandbox, SandboxSet, Checkpoint, SandboxTemplate, TrafficPolicy). Defaults to all.")
	pflag.IntVar(&maxClaimWorkers, "max-claim-workers", consts.DefaultClaimWorkers, "Maximum number of claim workers (0 uses default)")
	pflag.IntVar(&maxCreateQPS, "max-create-qps", consts.DefaultCreateQPS, "Maximum QPS for sandbox creation (0 uses default)")
	pflag.Uint32Var(&extProcMaxConcurrency, "ext-proc-max-concurrency", consts.DefaultExtProcConcurrency, "Maximum concurrency for external processor (0 uses default)")
	pflag.BoolVar(&disableEnvoyExtProc, "disable-envoy-ext-proc", false, "Disable the Envoy ext-proc gRPC listener (port 9002). HTTP route refresh still starts.")
	pflag.Float64Var(&kubeClientQPS, "kube-client-qps", 500, "QPS for Kubernetes client")
	pflag.IntVar(&kubeClientBurst, "kube-client-burst", 1000, "Burst for Kubernetes client")
	pflag.IntVar(&memberlistBindPort, "memberlist-bind-port", 7946, "Port for memberlist gossip (default 7946)")
	pflag.StringVar(&e2bKeyStorage, "e2b-key-storage", "secret",
		"Storage backend for E2B API keys. Valid values: 'secret' (K8s Secret, default), 'mysql' (MySQL via GORM). "+
			"MySQL requires a DSN from "+configreload.DSN+" or --secret-config and uses the effective HMAC pepper; secret mode ignores both.")
	// known-limit: the shared default is compatibility material, not an independent
	// secret. Set a deployment-specific pepper before first MySQL use; rotating an
	// existing database's pepper requires a separately designed migration.
	pflag.StringVar(&e2bKeyHashPepperDefault, "e2b-key-hash-pepper-default", "123456", "Default HMAC pepper when the configured pepper is empty.")
	pflag.BoolVar(&e2bKeyStorageDisableAutoMigrate, "e2b-key-storage-disable-schema-auto-update", false,
		"Disable schema auto-migration for DB-Based key storage like mysql; when enabled, schema changes are skipped but admin team bootstrap still runs, and a configured admin key is still created or rotated")
	pflag.StringVar(&quotaRedisAddr, "quota-redis-addr", "", "Redis address for sandbox-manager quota enforcement. Empty disables enforcement and fails open.")
	pflag.IntVar(&quotaRedisDB, "quota-redis-db", 0, "Redis DB for sandbox-manager quota enforcement.")
	pflag.DurationVar(&quotaRedisOperationTimeout, "quota-redis-operation-timeout", consts.DefaultQuotaRedisOperationTimeout, "Per-operation timeout for Redis quota commands.")
	pflag.IntVar(&quotaRedisBreakerN, "quota-redis-breaker-max-failures", consts.DefaultQuotaRedisBreakerN, "Consecutive Redis quota backend errors required to open the fail-open breaker.")
	pflag.DurationVar(&quotaRedisBreakerD, "quota-redis-breaker-open-duration", consts.DefaultQuotaRedisBreakerD, "How long the Redis quota fail-open breaker stays open before probing again.")
	pflag.DurationVar(&quotaAntiDriftInterval, "quota-anti-drift-interval", consts.DefaultQuotaAntiDriftInterval, "Interval for quota anti-drift reconciliation.")
	pflag.DurationVar(&quotaAntiDriftGrace, "quota-anti-drift-grace", consts.DefaultQuotaAntiDriftGrace, "Grace period before periodic quota anti-drift releases suspected leaked entries.")
	pflag.StringVar(&runtimeClientCertSecret, "runtime-client-cert-secret", "",
		"namespace/name of the Secret holding the agent-runtime client TLS bundle. Leave it empty to disable the runtime mTLS.")
	pflag.StringVar(&peerKeySecret, "peer-key-secret", "",
		"namespace/name of the Secret holding the 32-byte memberlist key in data key \"key\". Empty keeps plaintext memberlist.")
	pflag.StringVar(&peerTLSServerSecret, "peer-tls-server-secret", "",
		"namespace/name of the Secret holding the agent-runtime server TLS bundle, used to receive peer HTTPS. "+
			"Must be set together with --peer-tls-client-secret; leave both empty to keep plaintext peer HTTP. "+
			"Reads ca.crt and prefers tls.crt/tls.key over client.crt/client.key.")
	pflag.StringVar(&peerTLSClientSecret, "peer-tls-client-secret", "",
		"namespace/name of the Secret holding this process's agent-runtime client TLS bundle, used to send peer HTTPS "+
			"(typically the same Secret as --runtime-client-cert-secret). "+
			"Must be set together with --peer-tls-server-secret; leave both empty to keep plaintext peer HTTP. "+
			"Reads ca.crt and prefers tls.crt/tls.key over client.crt/client.key.")
	pflag.StringVar(&peerAllowedClientCNs, "peer-allowed-client-cns", "",
		"Comma-separated client identities allowed on inbound peer mTLS, matched against the client certificate CN or its DNS SANs. "+
			"Empty allows any client trusted by the peer server CA. A non-empty value requires --peer-tls-server-secret and --peer-tls-client-secret.")
	pflag.DurationVar(&trafficTokenValidity, "traffic-access-token-validity", config.DefaultTrafficAccessTokenValidity,
		"Validity requested from the identity provider for traffic access tokens. "+
			"Must be between --traffic-access-token-min-validity and --traffic-access-token-max-validity.")
	pflag.DurationVar(&trafficTokenMinValidity, "traffic-access-token-min-validity", config.DefaultTrafficAccessTokenMinValidity,
		"Lower bound accepted for --traffic-access-token-validity.")
	pflag.DurationVar(&trafficTokenMaxValidity, "traffic-access-token-max-validity", config.DefaultTrafficAccessTokenMaxValidity,
		"Upper bound accepted for --traffic-access-token-validity.")
	pflag.StringVar(&secretConfigRef, "secret-config", "",
		"namespace/name of the Secret whose data keys "+configreload.AdminKey+", "+configreload.DSN+", "+
			configreload.Pepper+", "+configreload.RedisUsername+", "+configreload.RedisPassword+
			" provide the values of the same-named environment variables. "+
			"When set, the Secret is watched and overrides flag and environment values. "+
			"All data keys except pepper must be present; invalid configuration waits for correction. "+
			"Leave it empty to keep the flag and environment values.")

	// Tracing flags (definitions shared with agent-sandbox-controller via
	// tracing.Config.BindFlags; pulled into pflag by AddGoFlagSet below)
	var tracingCfg tracing.Config
	tracingCfg.BindFlags(flag.CommandLine)

	opts := zap.Options{
		Development: false,
	}
	opts.BindFlags(flag.CommandLine)
	klog.InitFlags(nil)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	logger := zap.New(
		zap.UseFlagOptions(&opts),
		zap.RawZapOpts(zapRaw.AddCaller()),
		zap.StacktraceLevel(zapcore.DPanicLevel),
	)
	klog.SetLogger(logger)
	// klog.SetLogger does not fulfill controller-runtime's global root logger;
	// without this, its internal logs (cache controllers, informers) are dropped.
	ctrllog.SetLogger(logger)
	if e2bNetworkAnnotation {
		klog.InfoS("E2B network annotation mode enabled. Missing Agentio Sandbox policy discovery or egress gateway routing can leave Sandbox egress unrestricted",
			"flag", "--e2b-network-annotation")
	}

	// Start pprof server if enabled
	if enablePprof {
		go func() {
			klog.Infof("Starting pprof server on %s", pprofAddr)
			pprofServer := &http.Server{Addr: pprofAddr, ReadHeaderTimeout: 10 * time.Second}
			if err := pprofServer.ListenAndServe(); err != nil {
				klog.Errorf("Unable to start pprof server: %v", err)
			}
		}()
	}

	// Validate required flags
	if readyBeforeConfig && secretConfigRef == "" {
		klog.InfoS("Ignoring --ready-before-config because --secret-config is unset")
	}
	if sysNs == "" {
		klog.Fatalf("--system-namespace is required")
	}

	if peerSelector == "" {
		klog.Fatalf("--peer-selector is required")
	}
	// Parse the peer security flags before anything binds: a malformed Secret
	// reference or an incomplete TLS pair must fail startup.
	peerKeyRef, err := utils.ParseSecretRef(peerKeySecret)
	if err != nil {
		klog.Fatalf("Invalid --peer-key-secret: %v", err)
	}
	peerTLSServerRef, err := utils.ParseSecretRef(peerTLSServerSecret)
	if err != nil {
		klog.Fatalf("Invalid --peer-tls-server-secret: %v", err)
	}
	peerTLSClientRef, err := utils.ParseSecretRef(peerTLSClientSecret)
	if err != nil {
		klog.Fatalf("Invalid --peer-tls-client-secret: %v", err)
	}
	peerSecurity := peersecurity.Inputs{
		PeerKeySecret:    peerKeyRef,
		TLSServerSecret:  peerTLSServerRef,
		TLSClientSecret:  peerTLSClientRef,
		AllowedClientCNs: peerAllowedClientCNs,
	}
	if err := peerSecurity.Validate(); err != nil {
		klog.Fatalf("Invalid peer security flags: %v", err)
	}
	bindAddress, err := network.ResolveNetworkInterfaceAddress(networkInterface)
	if err != nil {
		klog.Fatalf("Invalid --network-interface: %v", err)
	}

	if err := validateE2BTimeoutFlags(e2bMaxTimeout); err != nil {
		klog.Fatalf("invalid e2b timeout flags: %v", err)
	}
	if err := validateListenerPorts(metricsPort, port, memberlistBindPort, disableEnvoyExtProc); err != nil {
		klog.Fatalf("invalid listener ports: %v", err)
	}
	if quotaRedisOperationTimeout <= 0 {
		klog.Fatalf("--quota-redis-operation-timeout must be greater than 0")
	}
	trafficTokenOpts := config.TrafficAccessTokenOptions{
		Validity: trafficTokenValidity, MinValidity: trafficTokenMinValidity, MaxValidity: trafficTokenMaxValidity,
	}

	if maxClaimWorkers < 0 {
		klog.Fatalf("--max-claim-workers must be non-negative")
	}

	if maxCreateQPS < 0 {
		klog.Fatalf("--max-create-qps must be non-negative")
	}

	if kubeClientQPS <= 0 {
		klog.Fatalf("--kube-client-qps must be greater than 0")
	}

	if kubeClientBurst <= 0 {
		klog.Fatalf("--kube-client-burst must be greater than 0")
	}

	e2bKeyStorageDSN := strings.TrimSpace(os.Getenv(configreload.DSN))
	e2bKeyStoragePepper := strings.TrimSpace(os.Getenv(configreload.Pepper))
	quotaRedisUsername := strings.TrimSpace(os.Getenv(configreload.RedisUsername))
	quotaRedisPassword := strings.TrimSpace(os.Getenv(configreload.RedisPassword))

	clientConfig, err := clients.NewRestConfig(float32(kubeClientQPS), kubeClientBurst)
	if err != nil {
		klog.Fatalf("Failed to initialize Kubernetes client: %v", err)
	}

	startupReader, err := newStartupSecretClient(clientConfig, runtimeClientCertSecret)
	if err != nil {
		klog.Fatalf("Failed to create client for startup Secrets: %v", err)
	}
	configSource, err := secretConfigSource(clientConfig, secretConfigRef, e2bKeyHashPepperDefault, secretConfig{
		AdminKey:      e2bAdminKey,
		KeyStorageDSN: e2bKeyStorageDSN,
		KeyHashPepper: e2bKeyStoragePepper,
		RedisUsername: quotaRedisUsername,
		RedisPassword: quotaRedisPassword,
	})
	if err != nil {
		klog.Fatalf("Invalid configuration source: %v", err)
	}

	quotaOpts := config.QuotaOptions{
		RedisAddr:         quotaRedisAddr,
		RedisUsername:     quotaRedisUsername,
		RedisPassword:     quotaRedisPassword,
		RedisDB:           quotaRedisDB,
		OperationTimeout:  quotaRedisOperationTimeout,
		BreakerN:          quotaRedisBreakerN,
		BreakerD:          quotaRedisBreakerD,
		AntiDriftInterval: quotaAntiDriftInterval,
		AntiDriftGrace:    quotaAntiDriftGrace,
	}

	// Initialize tracing
	tracingCfg.ServiceName = "sandbox-manager"
	tracing.SetSecretLookupConfig(clientConfig)
	tracingShutdown, err := tracing.InitTracerProvider(context.Background(), tracingCfg)
	if err != nil {
		klog.Fatalf("Failed to initialize tracing: %v", err)
	}
	defer func() {
		if err := tracingShutdown(context.Background()); err != nil {
			klog.Errorf("Failed to shutdown tracing: %v", err)
		}
	}()

	// Initialize the generic client registry so CRD discovery
	// (discovery.DiscoverGVK) works; the shared cache uses it to skip
	// optional CRD-dependent setup when a CRD is not installed.
	if err := agentsclient.NewRegistry(clientConfig); err != nil {
		klog.Fatalf("Failed to initialize generic client registry: %v", err)
	}

	// Load the runtime client TLS bundle. The certificate Secret is fetched once
	// at startup (fail fast on a broken reference) and held for the lifetime of
	// the process: the material is long-lived and static, so a replacement is
	// picked up by the next restart.
	var runtimeTLSBundle *utilruntime.TLSBundle
	if runtimeClientCertSecret != "" {
		secretRef, parseErr := utils.ParseSecretRef(runtimeClientCertSecret)
		if parseErr != nil {
			klog.Fatalf("--runtime-client-cert-secret must be in namespace/name form: %v", parseErr)
		}
		loadCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		runtimeTLSBundle, err = utilruntime.NewTLSBundleFromSecret(loadCtx, startupReader, secretRef.Namespace, secretRef.Name)
		cancel()
		if err != nil {
			klog.Fatalf("Failed to load the runtime client TLS bundle: %v", err)
		}
		klog.InfoS("runtime client TLS enabled", "secret", runtimeClientCertSecret)
	} else {
		klog.InfoS("runtime client TLS disabled, using the legacy plaintext runtime paths")
	}

	// Load the external callout registry. A configured reference must be
	// parseable now so a broken config fails fast at startup.
	externalGateRegistry := mustLoadExternalCalloutRegistry(
		clientConfig, externalCalloutDynamicConfig, externalCalloutMaxInflight, externalCalloutTimeout)

	var keyCfg *keys.Config
	if e2bEnableAuth {
		// Keep key storage enabled even with an empty admin key: a nil keyCfg
		// would authenticate every request as the anonymous admin.
		keyCfg = &keys.Config{
			Mode:               keys.StorageMode(e2bKeyStorage),
			Namespace:          sysNs,
			AdminKey:           e2bAdminKey,
			DSN:                e2bKeyStorageDSN,
			DisableAutoMigrate: e2bKeyStorageDisableAutoMigrate,
			Pepper:             e2bKeyStoragePepper,
		}
	}

	// hookCtx is a cancelable context for the startup hook and any background
	// work it starts. A signal handler is not registered here: doing so before
	// the controller registers its own in Run would suppress the default process
	// exit for a SIGTERM during controller Init. Cancellation runs on main
	// return via defer; klog.Fatalf skips that defer, and the hook is not waited.
	hookCtx, hookCancel := context.WithCancel(context.Background())
	defer hookCancel()
	if err := startupHook(hookCtx, clientConfig); err != nil {
		klog.Fatalf("startup hook failed: %v", err)
	}

	sandboxController := e2b.NewController(e2b.ControllerOptions{
		Domain:          domain,
		Port:            port,
		MetricsPort:     metricsPort,
		MaxTimeout:      e2bMaxTimeout,
		KeyConfig:       keyCfg,
		EnableVolumeAPI: e2bEnableVolumeAPI,
		Manager: config.SandboxManagerOptions{
			SystemNamespace:                 sysNs,
			PeerSelector:                    peerSelector,
			BindAddress:                     bindAddress,
			SandboxNamespace:                sandboxNamespace,
			SandboxLabelSelector:            sandboxLabelSelector,
			MaxClaimWorkers:                 maxClaimWorkers,
			MaxCreateQPS:                    maxCreateQPS,
			ExtProcMaxConcurrency:           extProcMaxConcurrency,
			DisableEnvoyExtProc:             disableEnvoyExtProc,
			MemberlistBindPort:              memberlistBindPort,
			EnableShortSandboxID:            enableShortSandboxID,
			ShortSandboxIDPrefix:            shortSandboxIDPrefix,
			RestConfig:                      clientConfig,
			Quota:                           quotaOpts,
			TrafficAccessToken:              trafficTokenOpts,
			EnableDeprecatedResponseMetrics: enableDeprecatedResponseMetrics,
			NetworkPolicyAnnotations:        e2bNetworkAnnotation,
			EnableVolumeAPI:                 e2bEnableVolumeAPI,
		},
		RuntimeTLSBundle:  runtimeTLSBundle,
		ExternalGate:      externalGateRegistry,
		PeerSecurity:      peerSecurity,
		ConfigSource:      configSource,
		ReadyBeforeConfig: readyBeforeConfig && secretConfigRef != "",
	})

	// Start HTTP Server
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	sandboxCtx, err := sandboxController.Run(stop)
	if err != nil {
		klog.Fatalf("Failed to start sandbox controller: %v", err)
	}
	<-sandboxCtx.Done()
	klog.Info("Sandbox controller stopped")
}

// mustLoadExternalCalloutRegistry assembles the gate registry from the
// --external-callout-dynamic-configmap reference and exits on a broken
// configuration. It returns nil when the gate is disabled.
func mustLoadExternalCalloutRegistry(clientConfig *rest.Config, ref string, maxInflight int64, timeout time.Duration) *externalgate.Registry {
	if ref == "" {
		klog.InfoS("external callout gate disabled, no --external-callout-dynamic-configmap provided")
		return nil
	}
	parsed, err := externalgate.ParseConfigMapRef(ref)
	if err != nil {
		klog.Fatalf("invalid --external-callout-dynamic-configmap: %v", err)
	}
	gateClient, err := ctrlclient.New(clientConfig, ctrlclient.Options{})
	if err != nil {
		klog.Fatalf("failed to build external callout strategy client: %v", err)
	}
	registry, err := externalgate.LoadConfig(externalgate.Config{
		DynamicConfig: &externalgate.DynamicConfigConfig{ConfigMapRef: *parsed},
	}, maxInflight, timeout, &externalgate.K8sStrategy{Reader: gateClient})
	if err != nil {
		klog.Fatalf("unable to load external callout registry: %v", err)
	}
	klog.InfoS("external callout gate enabled", "configMapRef", ref)
	return registry
}

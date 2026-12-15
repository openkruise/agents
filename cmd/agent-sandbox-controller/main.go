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
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"         // Added for pprof server
	_ "net/http/pprof" // #nosec -- intentional pprof endpoint for diagnostics
	"os"
	"strings"
	"time"
	_ "time/tzdata" // Embed timezone database for scratch-based container images

	"github.com/google/uuid"
	"github.com/spf13/pflag"
	gozap "go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth" // Import all Kubernetes client auth plugins (Azure, GCP, OIDC, etc.)
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/capabilities"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/client"
	"github.com/openkruise/agents/pkg/controller"
	sandboxctrl "github.com/openkruise/agents/pkg/controller/sandbox"
	"github.com/openkruise/agents/pkg/controller/sandboxmetricsgc"
	"github.com/openkruise/agents/pkg/externalgate"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/peers"
	"github.com/openkruise/agents/pkg/peersecurity"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxroute/refresh"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	"github.com/openkruise/agents/pkg/utils/network"
	agentsruntime "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/webhookutils"
	customwebhook "github.com/openkruise/agents/pkg/webhook"
	"github.com/openkruise/agents/pkg/webhook/sandboxset/mutating"
	kruiseappsv1alpha1 "github.com/openkruise/kruise-api/apps/v1alpha1"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

var defaultPeerSelector = "component=sandbox-manager"

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(agentsv1alpha1.AddToScheme(scheme))
	utilruntime.Must(kruiseappsv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var leaderElectionNamespace string
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	var clientQPS int
	var clientBurst int
	var defaultPersistentContents string
	var runtimeClientCertDir string
	var templateBuildTimeout time.Duration
	var externalCalloutConfigPath string
	var externalCalloutDynamicConfig string
	var externalCalloutMaxInflight int64
	var externalCalloutTimeout time.Duration
	var peerSelector string
	var networkInterface string
	var memberlistBindPort int
	var peerKeySecret, peerTLSServerSecret, peerTLSClientSecret string
	var peerSecurity peersecurity.Inputs

	// New variables for pprof
	var enablePprof bool
	var pprofAddr string
	var allowPrivileged bool
	var metricLabelsAllowlist string

	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&leaderElectionNamespace, "leader-elect-namespace", "sandbox-system",
		"leader election namespace.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.IntVar(&clientQPS, "client-qps", 3000, "The QPS to use for the client")
	flag.IntVar(&clientBurst, "client-burst", 6000, "The burst to use for the client")

	// Define the pprof flags using the standard flag package (which is then merged into pflag)
	flag.BoolVar(&enablePprof, "enable-pprof", false, "Enable pprof profiling")
	flag.StringVar(&pprofAddr, "pprof-addr", ":6060", "The address the pprof debug maps to.")
	flag.BoolVar(&allowPrivileged, "allow-privileged", true, "If true, allow privileged containers. It will only work if api-server is also"+
		"started with --allow-privileged=true.")
	flag.StringVar(&defaultPersistentContents, "default-persistent-contents", "", "Default persistent state configuration for sandbox, "+
		"supporting three states: ip, memory, and filesystem. Format: comma-separated, e.g.: memory,filesystem")
	flag.StringVar(&metricLabelsAllowlist, "metric-labels-allowlist", "",
		"Comma-separated list of Sandbox label keys to expose as sandbox_labels metric labels (e.g., app,env,version)")
	flag.DurationVar(&templateBuildTimeout, "template-build-timeout", 30*time.Minute, "Timeout for Draft upload/submission and, separately, build execution plus checkpoint capture")
	flag.StringVar(&runtimeClientCertDir, "runtime-client-cert-dir", "",
		"Directory holding the agent-runtime client TLS material (ca.crt, client.crt, client.key). "+
			"When set, the controller reaches TLS-capable agent-runtimes over HTTPS and advertises the runtime "+
			"HTTPS capability on newly created sandboxes; empty disables both. Set it only after the sidecar "+
			"injection template already serves HTTPS, since the capability annotation is write-once.")

	flag.StringVar(&externalCalloutConfigPath, "external-callout-config", "",
		"Path to the external callout adapter config file (YAML/JSON). When set, sandboxes stamped with "+
			"the external-sandbox-webhook annotation wait for the adapter's synchronous approval before "+
			"each CSI re-mount; empty disables the gate.")
	flag.StringVar(&externalCalloutDynamicConfig, "external-callout-dynamic-configmap", "",
		"Tenant ConfigMap reference (namespace/name:key) holding the external callout adapter registry "+
			"(dynamicConfig form, TTL re-read). Fill as e.g. sandbox-system/external-sandbox-webhook-adapters:adapters.yaml. "+
			"The referenced ConfigMap and Secrets are read through the controller's cluster client on every "+
			"invocation. Used when --external-callout-config is empty.")
	flag.Int64Var(&externalCalloutMaxInflight, "external-callout-max-inflight", externalgate.DefaultMaxInflight,
		"Maximum in-flight external callout invocations across the controller. Bounds the reconcile "+
			"workers a stampede of concurrent sandbox wakes can occupy.")
	flag.DurationVar(&externalCalloutTimeout, "external-callout-timeout", externalgate.DefaultTimeout,
		"Default deadline for a single external callout invocation; individual adapters may override it.")

	flag.IntVar(&memberlistBindPort, "memberlist-bind-port", 7946, "Port for memberlist gossip; only used when SandboxRouteSync is enabled; non-positive values use the default.")
	flag.StringVar(&peerSelector, "peer-selector", defaultPeerSelector, "Label selector of memberlist seed Pods in sandbox-system; only used when SandboxRouteSync is enabled; empty disables sync.")
	flag.StringVar(&networkInterface, "network-interface", "eni1", "Network interface whose single global-unicast address (IPv4 preferred, IPv6 otherwise) binds and advertises controller memberlist; only used when SandboxRouteSync is enabled; empty uses POD_IP or the first non-loopback IPv4.")

	flag.StringVar(&peerKeySecret, "peer-key-secret", "", "Existing 32-byte memberlist key Secret (namespace/name); only used when SandboxRouteSync is enabled.")
	flag.StringVar(&peerTLSServerSecret, "peer-tls-server-secret", "", "Peer TLS server Secret (namespace/name), shared with sandbox-manager; only used when SandboxRouteSync is enabled.")
	flag.StringVar(&peerTLSClientSecret, "peer-tls-client-secret", "", "Peer TLS client Secret (namespace/name), shared with sandbox-manager; only used when SandboxRouteSync is enabled.")

	var metricsAsyncWorkers int
	var metricsAsyncQueueCap int
	flag.IntVar(&metricsAsyncWorkers, "metrics-async-workers", 8,
		"Concurrent reconciles for the sandbox metric GC controller.")
	flag.IntVar(&metricsAsyncQueueCap, "metrics-async-queue-cap", 50000,
		"Buffer size for the sandbox metric GC controller event channel. "+
			"Sends that would block are counted under sandbox_metrics_gc_dropped_total{reason=\"channel_full\"}.")

	// Tracing flags (definitions shared with sandbox-manager via
	// tracing.Config.BindFlags)
	var tracingCfg tracing.Config
	tracingCfg.BindFlags(flag.CommandLine)

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	utilfeature.DefaultMutableFeatureGate.AddFlag(pflag.CommandLine)
	klog.InitFlags(nil)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	// AddCaller annotates each log line with the source file and line number of
	// the calling site, so that structured logs (which by default omit it) are as
	// locatable as klog-native logs.
	//
	// The explicit Encoder fixes the format to one JSON object per line with
	// the trace ID first and ISO8601 timestamps (see tracing.NewTraceFirstJSONEncoder).
	// Both --zap-encoder and --zap-time-encoding are overridden and have no effect;
	// --zap-log-level and --zap-stacktrace-level remain effective.
	opts.Encoder = tracing.NewTraceFirstJSONEncoder()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts), zap.RawZapOpts(gozap.AddCaller())))
	setupLog.Info("controller logger initialized with trace-first JSON encoder and ISO8601 timestamps; --zap-encoder and --zap-time-encoding are overridden and have no effect")

	if metricLabelsAllowlist != "" {
		keys := strings.Split(metricLabelsAllowlist, ",")
		for i := range keys {
			keys[i] = strings.TrimSpace(keys[i])
		}
		sandboxctrl.InitSandboxLabelsMetric(keys)
	}

	err := mutating.SetDefaultPersistentContents(defaultPersistentContents)
	if err != nil {
		setupLog.Error(err, "unable to start")
		os.Exit(1)
	}

	peerSelector = strings.TrimSpace(peerSelector)
	var bindAddress string
	if utilfeature.DefaultFeatureGate.Enabled(features.SandboxRouteSyncGate) && peerSelector != "" {
		if memberlistBindPort <= 0 {
			memberlistBindPort = 7946
		}
		if memberlistBindPort > 65535 {
			setupLog.Error(errors.New("port is outside the range 1-65535"), "invalid --memberlist-bind-port", "port", memberlistBindPort)
			os.Exit(1)
		}
		if peerSecurity.PeerKeySecret, err = utils.ParseSecretRef(peerKeySecret); err != nil {
			setupLog.Error(err, "invalid --peer-key-secret")
			os.Exit(1)
		}
		if peerSecurity.TLSServerSecret, err = utils.ParseSecretRef(peerTLSServerSecret); err != nil {
			setupLog.Error(err, "invalid --peer-tls-server-secret")
			os.Exit(1)
		}
		if peerSecurity.TLSClientSecret, err = utils.ParseSecretRef(peerTLSClientSecret); err != nil {
			setupLog.Error(err, "invalid --peer-tls-client-secret")
			os.Exit(1)
		}
		if err = peerSecurity.Validate(); err != nil {
			setupLog.Error(err, "invalid peer security flags")
			os.Exit(1)
		}
		if bindAddress, err = network.ResolveNetworkInterfaceAddress(networkInterface); err != nil {
			setupLog.Error(err, "invalid --network-interface", "interface", networkInterface)
			os.Exit(1)
		}
	}

	// Start pprof server if enabled
	if enablePprof {
		go func() {
			setupLog.Info("starting pprof server", "addr", pprofAddr)
			pprofServer := &http.Server{Addr: pprofAddr, ReadHeaderTimeout: 10 * time.Second}
			if err := pprofServer.ListenAndServe(); err != nil {
				setupLog.Error(err, "unable to start pprof server")
			}
		}()
	}

	if allowPrivileged {
		capabilities.Initialize(capabilities.Capabilities{
			AllowPrivileged: allowPrivileged,
		})
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		// Default the cert dir to where the webhook controller writes its
		// self-managed certificates (webhookutils.GetCertDir). Otherwise the
		// server would fall back to controller-runtime's default directory and
		// fail to find the certs generated by the controller on startup.
		CertDir: webhookutils.GetCertDir(),
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	config := ctrl.GetConfigOrDie()
	config.QPS = float32(clientQPS)
	config.Burst = clientBurst
	setupLog.Info("setup client", "qps", clientQPS, "burst", clientBurst)

	// Initialize tracing
	tracingCfg.ServiceName = "sandbox-controller"
	tracing.SetSecretLookupConfig(config)
	tracingShutdown, err := tracing.InitTracerProvider(context.Background(), tracingCfg)
	if err != nil {
		setupLog.Error(err, "unable to initialize tracing")
		os.Exit(1)
	}
	defer func() {
		if err := tracingShutdown(context.Background()); err != nil {
			setupLog.Error(err, "failed to shutdown tracing")
		}
	}()

	err = client.NewRegistry(config)
	if err != nil {
		setupLog.Error(err, "unable to set up client")
		os.Exit(1)
	}
	cacheOptions := ctrlcache.Options{}
	if utilfeature.DefaultFeatureGate.Enabled(features.CachePodLabelSelectorGate) {
		podLabelReq, err := labels.NewRequirement(utils.PodLabelCreatedBy, selection.Exists, nil)
		if err != nil {
			setupLog.Error(err, "unable to create pod label requirement")
			os.Exit(1)
		}
		podLabelSelector := labels.NewSelector().Add(*podLabelReq)
		cacheOptions.ByObject = map[ctrlclient.Object]ctrlcache.ByObject{
			&corev1.Pod{}: {
				Label: podLabelSelector,
			},
		}
		setupLog.Info("Pod informer cache label selector enabled")
	} else {
		setupLog.Info("Pod informer cache label selector disabled, all Pods will be cached")
	}

	shutdownTimeout := 30 * time.Second
	if !enableLeaderElection {
		klog.Warning("sandbox-template builds run on the controller's reconcile workers; without leader election every replica starts its own controller and concurrent replicas may fail each other's builds")
	}
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		GracefulShutdownTimeout: &shutdownTimeout,
		Scheme:                  scheme,
		Metrics:                 metricsServerOptions,
		WebhookServer:           webhookServer,
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          enableLeaderElection,
		LeaderElectionID:        "f57b9a68.kruise.io",
		LeaderElectionNamespace: leaderElectionNamespace,
		Cache:                   cacheOptions,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	metricsGC := sandboxmetricsgc.NewReconciler(sandboxmetricsgc.Options{
		Workers:       metricsAsyncWorkers,
		ChannelBuffer: metricsAsyncQueueCap,
	})
	if err := metricsGC.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to setup sandbox metrics GC controller")
		os.Exit(1)
	}

	// Load the runtime client TLS bundle. A configured directory must be loadable
	// now, so a broken mount fails fast instead of on the first runtime call.
	runtimeTLSBundle, err := agentsruntime.NewTLSBundle(runtimeClientCertDir)
	if err != nil {
		setupLog.Error(err, "unable to load runtime client TLS bundle", "dir", runtimeClientCertDir)
		os.Exit(1)
	}
	if runtimeTLSBundle != nil {
		setupLog.Info("runtime client TLS enabled", "certDir", runtimeClientCertDir)
	} else {
		setupLog.Info("runtime client TLS disabled, using legacy plaintext runtime paths")
	}

	// Load the external callout registry. A configured path must be loadable
	// now, so a broken config or certificate mount fails fast instead of on
	// the first gated sandbox re-mount.
	var externalGateRegistry *externalgate.Registry
	if externalCalloutConfigPath != "" {
		strategy := &adapterStrategy{client: mgr.GetClient()}
		externalGateRegistry, err = externalgate.Load(externalCalloutConfigPath, externalCalloutMaxInflight, externalCalloutTimeout, strategy)
		if err != nil {
			setupLog.Error(err, "unable to load external callout registry", "path", externalCalloutConfigPath)
			os.Exit(1)
		}
		setupLog.Info("external callout gate enabled",
			"path", externalCalloutConfigPath, "adapters", externalGateRegistry.Len(),
			"maxInflight", externalCalloutMaxInflight, "timeout", externalCalloutTimeout)
		if ns, name, key, ok := externalGateRegistry.DynamicSource(); ok {
			setupLog.Info("external callout adapters loaded dynamically from tenant ConfigMap",
				"configMapRef", ns+"/"+name+":"+key)
		}
	} else if externalCalloutDynamicConfig != "" {
		ref, err := parseExternalCalloutDynamicConfigMap(externalCalloutDynamicConfig)
		if err != nil {
			setupLog.Error(err, "invalid --external-callout-dynamic-configmap")
			os.Exit(1)
		}
		strategy := &adapterStrategy{client: mgr.GetClient()}
		externalGateRegistry, err = externalgate.LoadConfig(externalgate.Config{
			DynamicConfig: &externalgate.DynamicConfigConfig{ConfigMapRef: *ref},
		}, externalCalloutMaxInflight, externalCalloutTimeout, strategy)
		if err != nil {
			setupLog.Error(err, "unable to load external callout registry", "configMapRef", externalCalloutDynamicConfig)
			os.Exit(1)
		}
		setupLog.Info("external callout gate enabled",
			"configMapRef", externalCalloutDynamicConfig, "adapters", externalGateRegistry.Len(),
			"maxInflight", externalCalloutMaxInflight, "timeout", externalCalloutTimeout)
	} else {
		setupLog.Info("external callout gate disabled, no --external-callout-config or --external-callout-dynamic-configmap provided")
	}

	ctx, cancelRun := context.WithCancel(ctrl.SetupSignalHandler())
	defer cancelRun()
	deps := controller.Deps{MetricsCleanup: metricsGC, RuntimeTLSBundle: runtimeTLSBundle, TemplateBuildTimeout: templateBuildTimeout, ExternalGate: externalGateRegistry}
	var peerManager *peers.MemberlistPeers
	var peerOutbound *refresh.PeerOutbound
	if utilfeature.DefaultFeatureGate.Enabled(features.SandboxRouteSyncGate) && peerSelector != "" {
		peerClient, err := ctrlclient.New(config, ctrlclient.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
		if err != nil {
			setupLog.Error(err, "unable to create peer client")
			os.Exit(1)
		}
		nodeName := os.Getenv("HOSTNAME")
		if nodeName == "" {
			nodeName = os.Getenv("POD_NAME")
		}
		if nodeName == "" {
			nodeName = uuid.NewString()[:8]
		}
		peerManager = peers.NewMemberlistPeers(peerClient, peers.NodePrefixSandboxController+nodeName, utils.DefaultSandboxDeployNamespace, peerSelector)
		loadCtx, cancel := context.WithTimeout(ctx, peersecurity.LoadTimeout)
		secretKey, _, clientTLS, err := peersecurity.Load(loadCtx, peerClient, peerSecurity)
		if err == nil {
			err = loadCtx.Err()
		}
		cancel()
		if err != nil {
			setupLog.Error(err, "unable to load peer security")
			os.Exit(1)
		}
		peerManager.SetSecretKey(secretKey)
		peerOutbound = refresh.NewPeerOutbound(clientTLS)
		deps.SyncRouteWithPeers = func(ctx context.Context, route sandboxroute.Route) error {
			return refresh.SyncRouteWithPeers(ctx, peerManager, route, peerOutbound)
		}
	}
	setupLog.Info("setup controllers",
		"metricsAsyncWorkers", metricsAsyncWorkers,
		"metricsAsyncQueueCap", metricsAsyncQueueCap,
		"routeSyncEnabled", peerManager != nil)
	if err = controller.SetupWithManager(mgr, deps); err != nil {
		setupLog.Error(err, "unable to setup controllers")
		os.Exit(1)
	}

	// Execute all registered CA binding callbacks. Community bindings are
	// registered in ca_binding.go; enterprise bindings in inner_ca_binding.go.
	// This keeps main.go free of binding details and avoids merge conflicts
	// when enterprise adds new CA specs.
	executeCABindings()

	setupLog.Info("register field index")
	if err := fieldindex.RegisterFieldIndexes(mgr.GetCache()); err != nil {
		setupLog.Error(err, "failed to register field index")
		os.Exit(1)
	}

	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := customwebhook.SetupWithManager(setupLog, mgr); err != nil {
			setupLog.Error(err, "unable to create webhooks")
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// The shared Start launches discovery in the background on every replica, independently of leader election.
	var peerStopDone chan error
	if peerManager != nil {
		if err := peerManager.Start(ctx, bindAddress, memberlistBindPort); err != nil {
			peerOutbound.CloseIdleConnections()
			setupLog.Error(err, "unable to start controller peers")
			os.Exit(1)
		}
		peerStopDone = make(chan error, 1)
		// Start waiting from the same stop signal so join and cleanup get the full manager shutdown budget,
		// instead of restarting the clock after mgr.Start returns or ending early on a separate 15-second limit.
		context.AfterFunc(ctx, func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			peerStopDone <- peerManager.Stop(stopCtx)
		})
	}
	setupLog.Info("starting manager")
	err = mgr.Start(ctx)
	// Manager startup failure also cancels peers; Stop is still called only once, by the callback above.
	cancelRun()
	if peerStopDone != nil {
		stopErr := <-peerStopDone
		peerOutbound.CloseIdleConnections()
		if stopErr != nil {
			setupLog.Error(stopErr, "unable to stop controller peers")
			err = errors.Join(err, stopErr)
		}
	}
	if err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// parseExternalCalloutDynamicConfigMap parses the --external-callout-dynamic-configmap
// reference in the namespace/name:key form.
func parseExternalCalloutDynamicConfigMap(raw string) (*externalgate.ConfigMapRef, error) {
	rest, key, ok := strings.Cut(raw, ":")
	if !ok || strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("want namespace/name:key, got %q", raw)
	}
	namespace, name, ok := strings.Cut(rest, "/")
	if !ok || strings.TrimSpace(namespace) == "" || strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("want namespace/name:key, got %q", raw)
	}
	return &externalgate.ConfigMapRef{Namespace: strings.TrimSpace(namespace), Name: strings.TrimSpace(name), Key: strings.TrimSpace(key)}, nil
}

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

// Command agent-identity-manager runs the controllers and services that own
// agent identity and delegated credentials.
//
// It is a separate process from agent-sandbox-controller on purpose: identity is
// a distinct failure domain with its own RBAC and its own release cadence, and a
// cluster that has not opted into the identity path should not be running this
// code at all. Keeping it out of the shared controller manager is what makes
// that possible.
package main

import (
	"flag"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	"github.com/openkruise/agents/client"
	agentidentitymanager "github.com/openkruise/agents/pkg/agent-identity-manager"
	"github.com/openkruise/agents/pkg/identity/aead"
	"github.com/openkruise/agents/pkg/utils"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(securityv1alpha1.AddToScheme(scheme))
}

func main() {
	var metricsAddr, probeAddr string
	var issuerCfg agentidentitymanager.IssuerConfig
	var encryptionKeyDir string
	var leaderElect bool
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Use leader election for reconciliation and background maintenance. HTTPS endpoints run on all replicas.")

	// JWT issuer identity and signing. The URL becomes the iss claim, and
	// JWKS publishes the public key corresponding to the signing key.
	// Deploy with a dedicated HTTPS origin without a path prefix, such as
	// https://identity.example.com. OAuth2 uses that origin for /oauth2/callback.
	flag.StringVar(&issuerCfg.IssuerURL, "issuer-url", "",
		"Absolute HTTPS URL this issuer is reachable at. Becomes the iss claim. Required.")
	flag.StringVar(&issuerCfg.SigningKeyFile, "signing-key-file", "",
		"PEM private key to sign tokens with. Required.")

	// Public HTTPS listener for Discovery and JWKS. The TLS key is only for
	// handshakes, and the local bind address can differ from the issuer URL.
	flag.StringVar(&issuerCfg.BindAddress, "issuer-bind-address", ":8443",
		"The address the discovery and JWKS endpoints bind to.")
	flag.StringVar(&issuerCfg.TLSCertFile, "tls-cert-file", "",
		"Certificate serving the discovery and JWKS endpoints. Required.")
	flag.StringVar(&issuerCfg.TLSKeyFile, "tls-key-file", "",
		"Private key for --tls-cert-file. Required.")

	// Dedicated control-plane mTLS listener for Agent Token issuance. When
	// enabled, all four flags below are required.
	flag.StringVar(&issuerCfg.ControlPlaneBindAddress, "controlplane-bind-address", "",
		"Bind address for the dedicated mTLS token issuer, for example :9444. Empty disables it.")
	flag.StringVar(&issuerCfg.ControlPlaneTLSCertFile, "controlplane-tls-cert-file", "",
		"Serving certificate for control plane issuance.")
	flag.StringVar(&issuerCfg.ControlPlaneTLSKeyFile, "controlplane-tls-key-file", "",
		"Serving private key for control plane issuance.")
	flag.StringVar(&issuerCfg.ControlPlaneClientCAFile, "controlplane-client-ca-file", "",
		"Dedicated CA for control plane client certificates.")

	// The manager uses this shared keyring to encrypt:
	//   - Principal Token userinfo, including the verified user ID Token.
	//   - Pending OAuth2 sessions, including the PKCE verifier, before writing them to Kubernetes Secrets.
	//   - OAuth2 delegation records, including the access token and any refresh token, before writing them to Kubernetes Secrets.
	flag.StringVar(&encryptionKeyDir, "encryption-key-dir", "",
		"Directory of root keys sealing Principal Token userinfo and OAuth2 delegation records, "+
			"one file per key ID alongside an \"active\" file. Empty disables Principal Token exchange and OAuth2 delegation.")
	flag.StringVar(&issuerCfg.OAuth2TokenEndpoints, "oauth2-token-endpoints", "",
		"Comma-separated exact HTTPS token endpoints allowed for user delegation. Empty allows none.")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	issuerCfg.PodNamespace = os.Getenv("POD_NAMESPACE")
	if issuerCfg.PodNamespace == "" {
		issuerCfg.PodNamespace = utils.DefaultSandboxDeployNamespace
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	cfg := ctrl.GetConfigOrDie()

	// The generic client backs discovery, which the controller uses to decide
	// whether the AgentIdentity CRD is installed before it registers anything.
	if err := client.NewRegistry(cfg); err != nil {
		setupLog.Error(err, "unable to initialise the client registry")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:  probeAddr,
		LeaderElection:          leaderElect,
		LeaderElectionID:        "agent-identity-manager",
		LeaderElectionNamespace: issuerCfg.PodNamespace,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := agentidentitymanager.Add(mgr); err != nil {
		setupLog.Error(err, "unable to add the AgentIdentity controller")
		os.Exit(1)
	}

	// Without this nothing ever sets an AgentAuthenticationConfig Ready, and
	// since authenticationRefs is required and every reference must be Ready, no
	// AgentIdentity could reach Ready either.
	if err := agentidentitymanager.AddAuthConfig(mgr); err != nil {
		setupLog.Error(err, "unable to add the AgentAuthenticationConfig controller")
		os.Exit(1)
	}

	if err := agentidentitymanager.AddRoleReadiness(mgr); err != nil {
		setupLog.Error(err, "unable to add AgentRole and AgentRoleBinding readiness controllers")
		os.Exit(1)
	}

	// Load once at startup so a broken mount fails before serving requests.
	issuerCfg.EncryptionKeyring, err = loadEncryptionKeys(encryptionKeyDir)
	if err != nil {
		setupLog.Error(err, "unable to load the encryption keys")
		os.Exit(1)
	}
	if issuerCfg.EncryptionKeyring != nil {
		setupLog.Info("encryption keys loaded", "activeKeyID", issuerCfg.EncryptionKeyring.ActiveKeyID())
	}
	if _, err := agentidentitymanager.AddIssuer(mgr, issuerCfg); err != nil {
		setupLog.Error(err, "unable to add the token issuer")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up the health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up the ready check")
		os.Exit(1)
	}

	setupLog.Info("starting agent-identity-manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// loadEncryptionKeys loads the shared keyring for Principal Token exchange and
// OAuth2 delegation. An empty path leaves both disabled.
//
// Read the keys from a file mount, not the API server. A root key stored with
// the encrypted session and delegation Secrets could be reachable by the same
// RBAC grant that reaches the ciphertext it protects.
func loadEncryptionKeys(dir string) (*aead.Keyring, error) {
	if dir == "" {
		return nil, nil
	}
	return aead.LoadKeyringFromDir(dir)
}

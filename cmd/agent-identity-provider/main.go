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

// Command agent-identity-provider runs the controllers and, in later phases,
// the services that own agent identity.
//
// It is a separate process from agent-sandbox-controller on purpose: identity is
// a distinct failure domain with its own RBAC and its own release cadence, and a
// cluster that has not opted into the identity path should not be running this
// code at all. Keeping it out of the shared controller manager is what makes
// that possible.
package main

import (
	"errors"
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
	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/client"
	"github.com/openkruise/agents/pkg/agentidentity"
	"github.com/openkruise/agents/pkg/identity/aead"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(securityv1alpha1.AddToScheme(scheme))
	utilruntime.Must(agentsv1alpha1.AddToScheme(scheme))
}

func main() {
	var metricsAddr, probeAddr string
	var enableLeaderElection bool
	var issuerCfg agentidentity.IssuerConfig
	var encryptionKeyDir, userInfoKeyDir, agentEnvKeyDir string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election, ensuring only one active instance reconciles.")
	flag.StringVar(&issuerCfg.IssuerURL, "issuer-url", "",
		"Absolute HTTPS URL this issuer is reachable at. Becomes the iss claim.")
	flag.StringVar(&issuerCfg.SigningKeyFile, "signing-key-file", "",
		"PEM private key to sign tokens with. Empty disables token issuance.")
	flag.Func("retained-signing-key-file",
		"PEM key published in the JWKS without signing, for a rotation overlap: a private key or just "+
			"its public half. Repeat the flag to retain more than one.",
		func(path string) error {
			if path == "" {
				return errors.New("a retained signing key file must not be empty")
			}
			issuerCfg.RetainedSigningKeyFiles = append(issuerCfg.RetainedSigningKeyFiles, path)
			return nil
		})
	flag.StringVar(&issuerCfg.TLSCertFile, "tls-cert-file", "",
		"Certificate serving the discovery and JWKS endpoints. Required with --signing-key-file.")
	flag.StringVar(&issuerCfg.TLSKeyFile, "tls-key-file", "",
		"Private key for --tls-cert-file. Required with --signing-key-file.")
	flag.StringVar(&issuerCfg.BindAddress, "issuer-bind-address", ":8443",
		"The address the discovery and JWKS endpoints bind to.")
	flag.StringVar(&issuerCfg.ControlPlaneBindAddress, "controlplane-bind-address", "",
		"Bind address for the dedicated mTLS token issuer, for example :9444. Empty disables it.")
	flag.StringVar(&issuerCfg.ControlPlaneTLSCertFile, "controlplane-tls-cert-file", "", "Serving certificate for control plane issuance.")
	flag.StringVar(&issuerCfg.ControlPlaneTLSKeyFile, "controlplane-tls-key-file", "", "Serving private key for control plane issuance.")
	flag.StringVar(&issuerCfg.ControlPlaneClientCAFile, "controlplane-client-ca-file", "", "Dedicated CA for control plane client certificates.")
	flag.BoolVar(&issuerCfg.ControlPlaneMTLSOnly, "controlplane-mtls-only", false,
		"Authorize only the dedicated Controller certificate identity without ServiceAccount TokenReview. Do not combine with ServiceAccount authentication flags.")
	flag.StringVar(&issuerCfg.AdminServiceAccountAudience, "controlplane-service-account-audience", "", "Required audience in projected ServiceAccount tokens for the control plane listener.")
	flag.Func("controlplane-admin-service-account", "Allowed ServiceAccount in namespace/name form. Repeat for each caller.", func(account string) error {
		issuerCfg.AdminServiceAccounts = append(issuerCfg.AdminServiceAccounts, account)
		return nil
	})
	flag.StringVar(&agentEnvKeyDir, "agent-envinfo-key-dir", "", "Separate keyring directory for the encrypted Agent Token envInfo claim.")
	flag.StringVar(&encryptionKeyDir, "encryption-key-dir", "",
		"Directory of root keys sealing persisted credential records, one file per key ID "+
			"alongside an \"active\" file naming which of them seals. Empty disables credential storage.")
	flag.StringVar(&userInfoKeyDir, "userinfo-key-dir", "",
		"Directory of root keys sealing the userinfo claim of a principal token, laid out like "+
			"--encryption-key-dir. Empty disables ExchangePrincipalToken.")
	flag.StringVar(&issuerCfg.CredentialStorageNamespace, "credential-storage-namespace", "", "Namespace for encrypted OAuth sessions and delegations.")
	flag.StringVar(&issuerCfg.BrowserOIDCConfigFile, "browser-oidc-config-file", "", "JSON network policy for trusted private OIDC issuers used to verify user ID tokens.")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	cfg := ctrl.GetConfigOrDie()

	// The generic client backs discovery, which the controller uses to decide
	// whether the AgentIdentity CRD is installed before it registers anything.
	if err := client.NewRegistry(cfg); err != nil {
		setupLog.Error(err, "unable to initialise the client registry")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "agent-identity-provider.agents.kruise.io",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err := agentidentity.Add(mgr); err != nil {
		setupLog.Error(err, "unable to add the AgentIdentity controller")
		os.Exit(1)
	}

	// Without this nothing ever sets an AgentAuthenticationConfig Ready, and
	// since authenticationRefs is required and every reference must be Ready, no
	// AgentIdentity could reach Ready either.
	if err := agentidentity.AddAuthConfig(mgr, issuerCfg.BrowserOIDCConfigFile); err != nil {
		setupLog.Error(err, "unable to add the AgentAuthenticationConfig controller")
		os.Exit(1)
	}

	if err := agentidentity.AddRoleReadiness(mgr); err != nil {
		setupLog.Error(err, "unable to add AgentRole and AgentRoleBinding readiness controllers")
		os.Exit(1)
	}

	// Nothing else derives status.callbackUrl, which is the value an operator
	// registers with the third party, so without this a CredentialProvider
	// stays unusable no matter how it is configured.
	if err := agentidentity.AddCredentialProvider(mgr); err != nil {
		setupLog.Error(err, "unable to add the CredentialProvider controller")
		os.Exit(1)
	}

	// Loaded before the issuer, which only serves ExchangePrincipalToken when
	// it has these keys, and loaded at startup for the same reason as the
	// credential keys below: a broken mount stops the process here.
	issuerCfg.UserInfoKeyring, err = loadUserInfoKeys(userInfoKeyDir)
	if err != nil {
		setupLog.Error(err, "unable to load the userinfo keys")
		os.Exit(1)
	}

	issuerCfg.CredentialKeyring, err = loadEncryptionKeys(encryptionKeyDir)
	if err != nil {
		setupLog.Error(err, "unable to load the credential encryption keys")
		os.Exit(1)
	}
	if issuerCfg.CredentialKeyring != nil {
		setupLog.Info("credential encryption keys loaded", "activeKeyID", issuerCfg.CredentialKeyring.ActiveKeyID())
	}
	if agentEnvKeyDir != "" {
		issuerCfg.AgentEnvKeyring, err = aead.LoadKeyringFromDir(agentEnvKeyDir)
		if err != nil {
			setupLog.Error(err, "unable to load the Agent Token envInfo keys")
			os.Exit(1)
		}
	}
	if _, err := agentidentity.AddIssuer(mgr, issuerCfg); err != nil {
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

	setupLog.Info("starting agent-identity-provider")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// loadEncryptionKeys builds the keyring that seals persisted credential
// records, or reports that credential storage is disabled.
//
// Encryption is opt-in configuration rather than a feature gate, the same shape
// as the signing key: an empty directory means the process runs without
// credential storage, so a deployment that has not reached the credential flow
// does not have to invent a key to start.
//
// Where the keys come from is not optional. They are read from a file mount and
// never from the API server, because session and delegation records live in
// Secrets in sandbox-system, and a root key held in a Secret there would be
// reachable by the same RBAC grant that reaches the ciphertext it protects.
func loadEncryptionKeys(dir string) (*aead.Keyring, error) {
	if dir == "" {
		setupLog.Info("credential record encryption is disabled: no key directory configured")
		return nil, nil
	}
	return aead.LoadKeyringFromDir(dir)
}

// loadUserInfoKeys builds the keyring that seals a principal token's userinfo
// claim, or reports that ExchangePrincipalToken is disabled.
//
// It is its own key set rather than the credential encryption keys: section 4
// has the userinfo key held by the service alone and managed on its own, and
// the two rotate on different schedules, since dropping a userinfo key
// invalidates the principal tokens it sealed while dropping a credential key
// invalidates stored delegations.
func loadUserInfoKeys(dir string) (*aead.Keyring, error) {
	if dir == "" {
		return nil, nil
	}
	keys, err := aead.LoadKeyringFromDir(dir)
	if err != nil {
		return nil, err
	}
	// The active key ID, never key material, as for the credential keys.
	setupLog.Info("principal token userinfo sealing is enabled", "activeKeyID", keys.ActiveKeyID())
	return keys, nil
}

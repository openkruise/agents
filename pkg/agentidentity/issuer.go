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

package agentidentity

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	"github.com/openkruise/agents/pkg/agentidentity/authorization"
	"github.com/openkruise/agents/pkg/agentidentity/credential"
	"github.com/openkruise/agents/pkg/identity/aead"
	"github.com/openkruise/agents/pkg/identity/delegation"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
	"github.com/openkruise/agents/pkg/utils"
)

// readHeaderTimeout bounds how long a client may take to send its headers,
// which is what stops an idle connection holding a slot open indefinitely.
const readHeaderTimeout = 5 * time.Second

// IssuerConfig is the operator-supplied configuration for token issuance.
//
// Every field names a path or URL the operator chose. None of it is derived
// from a request.
type IssuerConfig struct {
	// IssuerURL is the absolute HTTPS URL this issuer is reachable at. It
	// becomes the iss claim, and a verifier compares it against the issuer
	// advertised by discovery, so it must match how callers actually reach the
	// service rather than how the pod binds.
	IssuerURL string

	// SigningKeyFile is the required PEM private key to sign with, normally a
	// Secret projected as a volume.
	SigningKeyFile string

	// TLSCertFile and TLSKeyFile serve the discovery and JWKS endpoints.
	// Required whenever SigningKeyFile is set.
	TLSCertFile string
	TLSKeyFile  string

	// BindAddress is the address the endpoints listen on.
	BindAddress string

	// UserInfoKeyring seals the userinfo claim on a minted principal token,
	// and is what enables ExchangePrincipalToken. Nil leaves that endpoint
	// unserved: IssuePrincipalToken refuses outright without a keyring rather
	// than issue a token whose userinfo claim would be absent or unsealed, so
	// serving the endpoint without one would fail every exchange.
	UserInfoKeyring *aead.Keyring

	// ControlPlaneBindAddress opts into a separate listener for issuance.
	ControlPlaneBindAddress  string
	ControlPlaneTLSCertFile  string
	ControlPlaneTLSKeyFile   string
	ControlPlaneClientCAFile string
	AgentEnvKeyring          *aead.Keyring

	// PodNamespace is the namespace of the identity provider Pod, where it
	// persists OAuth sessions and delegations. Empty defaults to sandbox-system.
	PodNamespace string
	// CredentialKeyring enables GitHub delegation and encrypts its records.
	CredentialKeyring *aead.Keyring
}

// AddIssuer builds an Issuer from cfg and registers a listener serving its
// discovery and JWKS endpoints with the manager.
//
// A signing key and TLS are required. The JWKS tells every verifier which keys
// to trust, so serving it over plaintext would let anyone on the path
// substitute their own and have forged tokens accepted.
//
// ExchangePrincipalToken is opt-in through UserInfoKeyring: without it,
// discovery and JWKS are served and the exchange path is not.
func AddIssuer(mgr ctrl.Manager, cfg IssuerConfig) (*jwtissuer.Issuer, error) {
	return addIssuer(mgr, cfg, newJWKSCache())
}

func addIssuer(mgr ctrl.Manager, cfg IssuerConfig, publicKeys *jwksCache) (*jwtissuer.Issuer, error) {
	if cfg.SigningKeyFile == "" {
		return nil, errors.New("--signing-key-file is required")
	}
	controlPlane := cfg.ControlPlaneBindAddress != "" || cfg.ControlPlaneTLSCertFile != "" ||
		cfg.ControlPlaneTLSKeyFile != "" || cfg.ControlPlaneClientCAFile != ""
	if controlPlane {
		if cfg.ControlPlaneBindAddress == "" || cfg.ControlPlaneTLSCertFile == "" ||
			cfg.ControlPlaneTLSKeyFile == "" || cfg.ControlPlaneClientCAFile == "" {
			return nil, errors.New("control plane issuance requires a bind address, server certificate/key and client CA")
		}
		if cfg.AgentEnvKeyring == nil {
			return nil, errors.New("control plane issuance requires an envInfo keyring")
		}
	}
	resources := cfg.CredentialKeyring != nil
	if resources && cfg.UserInfoKeyring == nil {
		return nil, errors.New("GitHub delegation requires principal token issuance (--userinfo-key-dir)")
	}
	if cfg.IssuerURL == "" {
		return nil, errors.New("issuer URL is required")
	}
	if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
		return nil, errors.New("TLS certificate and key are required: " +
			"the JWKS determines which keys verifiers trust and must not be served over plaintext")
	}

	signingKey, err := jwtissuer.LoadSigningKeyFromFile(cfg.SigningKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load signing key: %w", err)
	}

	var opts []jwtissuer.Option
	if cfg.UserInfoKeyring != nil {
		opts = append(opts, jwtissuer.WithUserInfoKeyring(cfg.UserInfoKeyring))
	}
	if cfg.AgentEnvKeyring != nil {
		opts = append(opts, jwtissuer.WithAgentEnvKeyring(cfg.AgentEnvKeyring))
	}
	issuer, err := jwtissuer.New(cfg.IssuerURL, signingKey, opts...)
	if err != nil {
		return nil, fmt.Errorf("build issuer: %w", err)
	}

	var exchange *exchangePrincipalTokenHandler
	if cfg.UserInfoKeyring == nil {
		klog.InfoS("ExchangePrincipalToken is disabled: no userinfo key configured")
	} else {
		// The exchange handler authorizes through mgr.GetClient(), whose List
		// over AgentRoleBindings needs this index on the same cache. It has to
		// be registered before the manager starts, and failing here keeps a
		// missing AgentRoleBinding CRD a startup error rather than a 500 on
		// every exchange.
		if err := authorization.SetupFieldIndex(context.Background(), mgr.GetCache()); err != nil {
			return nil, err
		}
		exchange = newExchangePrincipalTokenHandler(mgr.GetClient(), issuer)
		exchange.keys = publicKeys
	}

	var resource *resourceService
	if resources {
		resource, err = addResourceService(mgr, cfg, issuer)
		if err != nil {
			return nil, fmt.Errorf("configure resource delegation: %w", err)
		}
	}
	var exchangeHandler http.Handler
	if exchange != nil {
		exchangeHandler = exchange
	}
	handler, err := issuerMux(issuer, exchangeHandler, resource)
	if err != nil {
		return nil, fmt.Errorf("build issuer endpoints: %w", err)
	}

	if controlPlane || cfg.UserInfoKeyring != nil {
		objects := []client.Object{&securityv1alpha1.AgentIdentity{}}
		if controlPlane {
			objects = append(objects, issuingPodMetadata())
		}
		if cfg.UserInfoKeyring != nil {
			objects = append(objects, &securityv1alpha1.AgentRole{}, &securityv1alpha1.AgentAuthenticationConfig{})
		}
		if resources {
			objects = append(objects, &securityv1alpha1.CredentialProvider{}, &corev1.Secret{})
		}
		for _, obj := range objects {
			if _, err := mgr.GetCache().GetInformer(context.Background(), obj); err != nil {
				return nil, fmt.Errorf("register issuer informer for %T: %w", obj, err)
			}
		}
		var ready atomic.Bool
		if err := mgr.AddReadyzCheck("identity-cache", func(*http.Request) error {
			if !ready.Load() {
				return errors.New("identity cache is not synchronized")
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if err := mgr.Add(everyReplica(func(ctx context.Context) error {
			if mgr.GetCache().WaitForCacheSync(ctx) {
				ready.Store(true)
				<-ctx.Done()
				ready.Store(false)
			}
			return nil
		})); err != nil {
			return nil, err
		}
	}

	var closeControlPlane func(error) error
	if controlPlane {
		ca, err := os.ReadFile(cfg.ControlPlaneClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("read control plane client CA: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			return nil, errors.New("control plane client CA contains no PEM certificates")
		}
		controlPlaneHandler := agentTokenHandler{client: mgr.GetClient(), issuer: issuer}
		closeControlPlane, err = addIssuerListener(mgr, cfg.ControlPlaneBindAddress, cfg.ControlPlaneTLSCertFile,
			cfg.ControlPlaneTLSKeyFile, controlPlaneHandler, roots)
		if err != nil {
			return nil, fmt.Errorf("configure control plane issuer: %w", err)
		}
	}
	if _, err := addIssuerListener(mgr, cfg.BindAddress, cfg.TLSCertFile, cfg.TLSKeyFile, handler, nil); err != nil {
		if closeControlPlane != nil {
			err = closeControlPlane(err)
		}
		return nil, err
	}
	klog.InfoS("Token issuance is enabled", "issuerURL", cfg.IssuerURL,
		"keyID", signingKey.KeyID, "bindAddress", cfg.BindAddress,
		"exchangePrincipalToken", exchange != nil, "controlPlane", controlPlane)
	return issuer, nil
}

func addIssuerListener(mgr ctrl.Manager, address, certFile, keyFile string, handler http.Handler, clientCAs *x509.CertPool) (func(error) error, error) {
	// certwatcher caches the parsed pair and refreshes it from fsnotify events
	// plus a poll, so a cert-manager renewal is still picked up without a
	// restart but a handshake does not read the files.
	watcher, err := certwatcher.New(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("watch issuer serving certificate: %w", err)
	}

	server := &http.Server{
		Handler: handler,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: watcher.GetCertificate,
		},
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      45 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    128 << 10,
	}
	if clientCAs != nil {
		server.TLSConfig.ClientAuth = tls.RequireAndVerifyClientCert
		server.TLSConfig.ClientCAs = clientCAs
	}

	// Bound here rather than inside the Runnable so a port already in use fails
	// startup, instead of surfacing later from a goroutine nobody is watching.
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen for issuer endpoints on %s: %w", address, err)
	}
	closeListener := func(err error) error {
		if closeErr := listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			return errors.Join(err, closeErr)
		}
		return err
	}

	// Both of these must run on every replica, not just the leader. Discovery
	// and JWKS are read-only, every replica has already bound the port, and
	// /readyz answers before the lease is held, so a non-leader would enter
	// Service endpoints and then accept connections it never answers.
	if err := mgr.Add(everyReplica(func(ctx context.Context) error {
		return watcher.Start(ctx)
	})); err != nil {
		return nil, closeListener(fmt.Errorf("register the certificate watcher: %w", err))
	}
	if err := mgr.Add(everyReplica(func(ctx context.Context) error {
		return serve(ctx, server, listener)
	})); err != nil {
		return nil, closeListener(fmt.Errorf("register issuer endpoints: %w", err))
	}
	return closeListener, nil
}

// issuerMux combines issuer's own discovery and JWKS endpoints with
// ExchangePrincipalToken, when exchange is non-nil, so one HTTP server
// answers all three.
//
// The issuer endpoints are mounted at "/" rather than re-registered here:
// they already carry their own full paths, including the issuer URL's own
// base path if it has one, and issuer.Handler() is the single place that
// decides what those are. ExchangePrincipalToken is mounted at its own exact
// path instead, since - unlike discovery and JWKS - it is not something an
// external OIDC consumer needs to find relative to the issuer URL.
func issuerMux(issuer *jwtissuer.Issuer, exchange http.Handler, resources ...*resourceService) (http.Handler, error) {
	discoveryHandler, err := issuer.Handler()
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.Handle("/", discoveryHandler)
	if exchange != nil {
		mux.Handle(ExchangePrincipalTokenPath, exchange)
	}
	if len(resources) != 0 && resources[0] != nil {
		s := resources[0]
		mux.HandleFunc(identityapi.GetResourceOAuth2TokenPath, s.getResource)
		mux.HandleFunc(securityv1alpha1.CallbackPath, s.githubCallback)
	}
	return mux, nil
}

func addResourceService(mgr ctrl.Manager, cfg IssuerConfig, issuer *jwtissuer.Issuer) (*resourceService, error) {
	u, err := parseOAuthURL(cfg.IssuerURL)
	if err != nil || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return nil, errors.New("GitHub delegation requires an HTTPS origin as the public issuer URL")
	}
	origin := u.Scheme + "://" + u.Host
	storageNamespace := cfg.PodNamespace
	if storageNamespace == "" {
		storageNamespace = utils.DefaultSandboxDeployNamespace
	}
	c := mgr.GetClient()
	sessions, err := delegation.NewSecretSessionStore(c, cfg.CredentialKeyring, storageNamespace)
	if err != nil {
		return nil, err
	}
	records, err := delegation.NewSecretDelegationStore(c, cfg.CredentialKeyring, storageNamespace)
	if err != nil {
		return nil, err
	}
	github := oauthOutbound([]string{"github.com:443", "api.github.com:443"})
	service := &resourceService{
		reader: c, issuer: issuer, authorizer: authorization.New(c), sessions: sessions, delegations: records,
		publicURL: origin, github: github, probes: make(map[[32]byte]githubProbe),
		refresher: credential.NewGitHubRefresher(c, records, github),
	}
	providerChanged := make(chan struct{}, 1)
	notifyProviderChange := func() {
		service.clearProbes()
		select {
		case providerChanged <- struct{}{}:
		default:
		}
	}
	informer, err := mgr.GetCache().GetInformer(context.Background(), &securityv1alpha1.CredentialProvider{})
	if err != nil {
		return nil, err
	}
	if _, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		DeleteFunc: func(any) { notifyProviderChange() },
		UpdateFunc: func(old, current any) {
			before, oldOK := old.(*securityv1alpha1.CredentialProvider)
			after, newOK := current.(*securityv1alpha1.CredentialProvider)
			if oldOK && newOK && (before.UID != after.UID || before.DeletionTimestamp == nil && after.DeletionTimestamp != nil) {
				notifyProviderChange()
			}
		},
	}); err != nil {
		return nil, err
	}
	maintain := manager.RunnableFunc(func(ctx context.Context) error {
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return nil
		}
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for ctx.Err() == nil {
			func() {
				cycle, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				logger := klog.Background().WithValues("requestID", string(uuid.NewUUID()))
				if _, err := sessions.SweepExpiredSessions(cycle, time.Now()); err != nil {
					logger.Error(err, "Could not sweep expired OAuth sessions")
				}
				removed, err := service.sweepProviderRecords(cycle, mgr.GetAPIReader())
				if removed > 0 {
					logger.Info("Provider delegation invalidation", "result", "orphan_records_removed", "records", removed)
				}
				if err != nil {
					logger.Error(err, "Could not sweep orphaned Provider records")
				}
			}()
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			case <-providerChanged:
			}
		}
		return nil
	})
	if err := mgr.Add(maintain); err != nil {
		return nil, err
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		wait.UntilWithContext(ctx, func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if _, err := records.ResealDelegations(ctx); err != nil {
				klog.ErrorS(err, "Could not re-seal delegation records")
			}
		}, time.Hour)
		return nil
	})); err != nil {
		return nil, err
	}
	return service, nil
}

// unconditionalRunnable is a Runnable that runs whether or not this replica
// holds the leader lease.
//
// A bare manager.RunnableFunc does not implement LeaderElectionRunnable, and
// the manager's default for anything that does not is the leader-election
// group. Serving read-only endpoints from the leader alone is wrong here: every
// replica binds the port at startup and answers /readyz before the lease is
// held, so a non-leader joins Service endpoints and then accepts connections it
// never answers.
type unconditionalRunnable func(context.Context) error

func (r unconditionalRunnable) Start(ctx context.Context) error { return r(ctx) }

// NeedLeaderElection puts this runnable in the manager's "others" group.
func (r unconditionalRunnable) NeedLeaderElection() bool { return false }

func everyReplica(run func(context.Context) error) manager.Runnable {
	return unconditionalRunnable(run)
}

// serve runs server on listener until ctx is cancelled, then drains it.
func serve(ctx context.Context, server *http.Server, listener net.Listener) error {
	errs := make(chan error, 1)
	go func() {
		klog.InfoS("Serving issuer discovery and JWKS", "address", listener.Addr())
		if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}

	// A fresh context: ctx is already cancelled, so passing it would skip the
	// drain entirely.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down issuer endpoints: %w", err)
	}
	return nil
}

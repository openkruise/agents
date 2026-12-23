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

// Package jwtissuer mints the signed traffic access tokens that
// pkg/identity/oidc verifies, and publishes the public keys needed to verify
// them. It is the issuing half of the contract described in
// docs/proposals/20260713-traffic-access-token-jwt-verification.md.
package jwtissuer

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openkruise/agents/pkg/identity/aead"
	"github.com/openkruise/agents/pkg/identity/identityapi"
)

// DefaultTokenLifetime is the validity stamped on a traffic access token when
// the caller does not choose one.
const DefaultTokenLifetime = time.Hour

// DefaultPrincipalTokenLifetime is how long a principal token stays valid when
// a caller sets no validity.
//
// Three days, which is a different order of magnitude from the agent token
// above on purpose. A principal token spares the caller from re-presenting an
// ID Token on every credential request, and re-authenticating the user daily
// would defeat that. The ID Token must still be valid at the moment of
// exchange; this is not an extension of it.
//
// It is long enough to need a revocation story. Disabling a user at the IdP
// does not invalidate an already-issued principal token, so a deployment must
// either revoke by jti or accept a bounded delay. What is not delayed is
// authorization: every credential request rechecks the Sandbox, the
// AgentRoleBinding and the delegation, so a withdrawn delegation or a deleted
// binding fails closed at once.
const DefaultPrincipalTokenLifetime = 72 * time.Hour

// minRSAKeyBits is the smallest RSA modulus RFC 7518 section 3.3 permits for
// RS256.
const minRSAKeyBits = 2048

const (
	// AgentTokenType is the token_type claim on an agent token. An agent token
	// and a principal token may be signed by the same key, so a verifier that
	// checks only the signature would accept either wherever it expects one.
	// This claim is what makes them non-interchangeable.
	AgentTokenType = "agent"

	// AgentTokenAudience is the aud claim on an agent token. The identity
	// provider is the only intended consumer: a sandbox presents this token to
	// exchange it for a principal token, and nothing else should accept it.
	AgentTokenAudience = "agent-identity-provider"

	// PrincipalTokenType is the token_type claim on a principal token. It is
	// what stops a principal token being presented where an agent token is
	// expected, and the reverse, given both may be signed by the same key.
	PrincipalTokenType = "principal"

	// PrincipalTokenAudience is the aud claim on a principal token. The
	// credential provider is the only intended consumer: this token authorises
	// fetching a third-party credential the user delegated, so the identity
	// provider itself must not accept one.
	//
	// gosec reads the name and the value as a credential. It is the opposite of
	// one: an audience names the service a token is addressed to, it is public,
	// and it travels in the clear inside every principal token.
	PrincipalTokenAudience = "credential-provider" // #nosec G101 -- an audience name, not a credential
)

// SigningKey is the private key an Issuer signs with, paired with the key ID it
// publishes in the JWKS. The KeyID must be stable for as long as tokens signed
// by this key can still be presented.
type SigningKey struct {
	KeyID      string
	PrivateKey crypto.Signer
}

// VerificationKey is a public key published in the JWKS but no longer used for
// signing. Retaining the previous key here is what makes rotation safe.
//
// As the gateway behaves today it snapshots the JWKS once at startup and never
// refetches, so a new key must be published and rolled out before it signs
// anything. If the verifier gains a refresh, retention stops being the only
// thing preventing a fleet of 401s and becomes a window for verifiers that have
// not refreshed yet. Retaining the previous key is correct under both.
type VerificationKey struct {
	KeyID     string
	PublicKey crypto.PublicKey
}

// SandboxBinding identifies the sandbox a token is minted for. The gateway
// compares these against the route it selected, so a token for one sandbox
// cannot be replayed against another.
//
// Tokens carry no jti. They are short-lived bearer tokens bound to a single
// sandbox, and a jti would only be useful alongside a revocation store that
// nothing here maintains. The trade is that a leaked token stays valid for the
// rest of its lifetime; shortening the lifetime is the lever, or rotating the
// signing key and dropping the retained one to invalidate every outstanding
// token at once.
type SandboxBinding struct {
	SandboxID  string
	SandboxUID string
}

// Issuer mints tokens for a single issuer URL.
type Issuer struct {
	issuerURL string
	lifetime  time.Duration
	// principalLifetime is kept apart from lifetime because the two are
	// different orders of magnitude. An agent token is short-lived and proves
	// a workload is running now; a principal token stands in for an
	// authentication that happened once and is measured in days. Sharing one
	// default would force each to constrain the other.
	principalLifetime time.Duration

	// userInfoKeys seals the userinfo claim. It is deliberately not the
	// signing key: a verifier needs the public signing key to check the token,
	// and must not thereby be able to read the user identity inside it.
	userInfoKeys *aead.Keyring
	agentEnvKeys *aead.Keyring

	active   SigningKey
	retained []VerificationKey

	now func() time.Time
}

// Option adjusts an Issuer at construction time.
type Option func(*Issuer)

// WithTokenLifetime sets how long minted agent and traffic access tokens stay
// valid. It does not affect principal tokens; see WithPrincipalTokenLifetime.
func WithTokenLifetime(lifetime time.Duration) Option {
	return func(i *Issuer) { i.lifetime = lifetime }
}

// WithPrincipalTokenLifetime sets how long minted principal tokens stay valid.
//
// Separate from WithTokenLifetime because the two serve different purposes and
// a deployment will want very different numbers for them.
func WithPrincipalTokenLifetime(lifetime time.Duration) Option {
	return func(i *Issuer) { i.principalLifetime = lifetime }
}

// WithUserInfoKeyring supplies the keyring that seals the userinfo claim.
//
// Without it IssuePrincipalToken refuses to mint anything. A principal token
// whose userinfo were absent or in cleartext would either be unusable, because
// nothing could recover the user identity to find their delegation, or would
// publish that identity to every holder of the token.
func WithUserInfoKeyring(keyring *aead.Keyring) Option {
	return func(i *Issuer) { i.userInfoKeys = keyring }
}

// WithRetainedKeys publishes additional public keys that are no longer used for
// signing. Use this during a rotation overlap window so verifiers holding an
// older JWKS snapshot still accept tokens signed by the previous key.
func WithRetainedKeys(keys ...VerificationKey) Option {
	return func(i *Issuer) { i.retained = append(i.retained, keys...) }
}

// withClock overrides the time source. Tests use it to mint tokens outside the
// current validity window.
func withClock(now func() time.Time) Option {
	return func(i *Issuer) { i.now = now }
}

// New returns an Issuer that signs with active and publishes it under issuerURL.
// issuerURL must be an absolute HTTPS URL: it becomes the iss claim, and the
// verifier compares it against the issuer advertised by OIDC discovery.
func New(issuerURL string, active SigningKey, opts ...Option) (*Issuer, error) {
	if err := validateHTTPSURL(issuerURL); err != nil {
		return nil, fmt.Errorf("issuer URL: %w", err)
	}
	if active.KeyID == "" {
		return nil, fmt.Errorf("signing key ID must not be empty")
	}
	if active.PrivateKey == nil {
		return nil, fmt.Errorf("signing key must not be nil")
	}
	if _, err := signatureAlgorithmFor(active.PrivateKey.Public()); err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}

	issuer := &Issuer{
		issuerURL:         issuerURL,
		lifetime:          DefaultTokenLifetime,
		principalLifetime: DefaultPrincipalTokenLifetime,
		active:            active,
		now:               time.Now,
	}
	for _, opt := range opts {
		opt(issuer)
	}

	if issuer.lifetime <= 0 {
		return nil, fmt.Errorf("token lifetime must be positive")
	}
	if issuer.principalLifetime <= 0 {
		// Caught here rather than left to surface as an expired token at the
		// credential provider. A validity of 0 means "use the default"
		// elsewhere in this file, so WithPrincipalTokenLifetime(0) looks like a
		// reasonable way to ask for that and would otherwise mint a token whose
		// exp equals its iat.
		return nil, fmt.Errorf("principal token lifetime must be positive")
	}
	if err := issuer.validateRetainedKeys(); err != nil {
		return nil, err
	}
	return issuer, nil
}

func (i *Issuer) validateRetainedKeys() error {
	seen := map[string]struct{}{i.active.KeyID: {}}
	for _, key := range i.retained {
		if key.KeyID == "" {
			return fmt.Errorf("retained key ID must not be empty")
		}
		if _, exists := seen[key.KeyID]; exists {
			return fmt.Errorf("duplicate key ID %q", key.KeyID)
		}
		if _, err := signatureAlgorithmFor(key.PublicKey); err != nil {
			return fmt.Errorf("retained key %q: %w", key.KeyID, err)
		}
		seen[key.KeyID] = struct{}{}
	}
	return nil
}

// IssueTrafficAccessToken mints a token binding subject to a single sandbox and
// returns it alongside its expiry, so callers can record the expiry without
// parsing the token back.
//
// validity overrides the issuer's default lifetime for this token; zero uses the
// default. The caller resolves validity as policy per request, so it cannot be
// fixed at construction: sandbox-manager normalizes TokenOptions.RequestedValidity
// before issuance and the value is not client-controlled.
func (i *Issuer) IssueTrafficAccessToken(subject string, binding SandboxBinding,
	validity time.Duration) (string, time.Time, error) {
	if subject == "" {
		return "", time.Time{}, fmt.Errorf("subject must not be empty")
	}
	if binding.SandboxID == "" {
		return "", time.Time{}, fmt.Errorf("sandbox ID must not be empty")
	}
	if binding.SandboxUID == "" {
		return "", time.Time{}, fmt.Errorf("sandbox UID must not be empty")
	}

	signer, err := i.newSigner()
	if err != nil {
		return "", time.Time{}, err
	}

	// The verifier requires exp, iat and nbf to all be present.
	issuedAt, expiry := i.window(validity)
	claims := trafficAccessTokenClaims{
		Claims: jwt.Claims{
			Issuer:    i.issuerURL,
			Subject:   subject,
			IssuedAt:  jwt.NewNumericDate(issuedAt),
			NotBefore: jwt.NewNumericDate(issuedAt),
			Expiry:    jwt.NewNumericDate(expiry),
		},
		Sandbox: sandboxClaims{
			SandboxID:  binding.SandboxID,
			SandboxUID: binding.SandboxUID,
		},
	}

	rawJWT, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign token: %w", err)
	}
	return rawJWT, expiry, nil
}

// AgentBinding identifies the workload an agent token is minted for.
//
// The authenticated control plane supplies the AgentIdentity reference and
// the Sandbox UID, which the issuer checks against the Pod owner.
type AgentBinding struct {
	Namespace         string
	AgentIdentityName string
	// SandboxUID identifies the workload rather than the sandbox name, because a
	// name can be reused and a UID cannot.
	SandboxUID string
}

// IssueAgentToken mints a token proving which workload is calling, and returns
// it alongside its expiry so callers can record the expiry without parsing the
// token back.
//
// This is a different credential from IssueTrafficAccessToken, not a variant of
// it. That one lets a client into a sandbox through the gateway; this one lets a
// sandbox prove to the identity provider which agent it is running. They may
// share a signing key, so token_type and a distinct audience are what stop one
// being presented where the other is expected.
//
// validity of zero uses the issuer default.
func (i *Issuer) IssueAgentToken(binding AgentBinding, validity time.Duration) (string, time.Time, error) {
	if binding.Namespace == "" {
		return "", time.Time{}, fmt.Errorf("namespace must not be empty")
	}
	if binding.AgentIdentityName == "" {
		return "", time.Time{}, fmt.Errorf("agent identity name must not be empty")
	}
	if binding.SandboxUID == "" {
		return "", time.Time{}, fmt.Errorf("sandbox UID must not be empty")
	}

	signer, err := i.newSigner()
	if err != nil {
		return "", time.Time{}, err
	}

	issuedAt, expiry := i.window(validity)

	claims := AgentTokenClaims{
		Claims: jwt.Claims{
			Issuer: i.issuerURL,
			// The subject names the logical agent, not the sandbox running it.
			// Delegations are isolated by namespace and agent identity, so two
			// sandboxes of the same agent share a subject and a delegation, while
			// the same sandbox under a different identity does not. The sandbox is
			// identified by sandbox_uid, which is what binds a token to one
			// workload.
			Subject:   fmt.Sprintf("agent:%s:%s", binding.Namespace, binding.AgentIdentityName),
			Audience:  jwt.Audience{AgentTokenAudience},
			IssuedAt:  jwt.NewNumericDate(issuedAt),
			NotBefore: jwt.NewNumericDate(issuedAt),
			Expiry:    jwt.NewNumericDate(expiry),
		},
		TokenType:         AgentTokenType,
		Namespace:         binding.Namespace,
		AgentIdentityName: binding.AgentIdentityName,
		SandboxUID:        binding.SandboxUID,
	}

	rawJWT, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign agent token: %w", err)
	}
	return rawJWT, expiry, nil
}

// WithAgentEnvKeyring supplies the separate keyring used to seal workload metadata.
func WithAgentEnvKeyring(keys *aead.Keyring) Option {
	return func(i *Issuer) { i.agentEnvKeys = keys }
}

const (
	agentTrustDomain     = "agentidentity.openkruise.io"
	agentEnvContext      = "agent-token-envinfo"
	agentRefreshLifetime = time.Hour
)

// AgentEnvironment is the authenticated instance metadata carried in envInfo.
// PodUID must come from the Pod read by the issuer, not the issuance request.
type AgentEnvironment struct {
	Agent   identityapi.AgentReference `json:"-"`
	Sandbox agentSandboxEnvironment    `json:"sandboxInfo"`
}

type agentSandboxEnvironment struct {
	identityapi.SandboxReference
	PodUID          string `json:"podUid"`
	SandboxClientID string `json:"sandboxClientId"`
	WorkloadID      string `json:"workloadId"`
}

type agentEnvInfo struct {
	Agent struct {
		AgentName string `json:"agentName"`
		Namespace string `json:"podNamespace"`
	} `json:"agentInfo"`
	Sandbox agentSandboxEnvironment `json:"sandboxInfo"`
}

type agentAccessClaims struct {
	jwt.Claims
	TokenType string `json:"tokenType"`
	TokenID   string `json:"tokenId"`
	SandboxID string `json:"sandboxId"`
	EnvInfo   string `json:"envInfo"`
}

// IssueAgentTokenPair mints the control-plane protocol's workload token pair.
func (i *Issuer) IssueAgentTokenPair(request identityapi.IssueAgentTokenRequest, podUID string) (identityapi.IssueAgentTokenResponse, error) {
	return i.signAgentPair(AgentEnvironment{Agent: request.Agent, Sandbox: agentSandboxEnvironment{
		SandboxReference: request.Sandbox, PodUID: podUID, SandboxClientID: uuid.NewString(), WorkloadID: request.Sandbox.SandboxID,
	}}, "agent_"+uuid.NewString())
}

func agentSubject(env AgentEnvironment) string {
	return "spiffe://" + agentTrustDomain + "/ns/" + env.Agent.Namespace + "/agent/" + env.Agent.AgentName + "/sandbox/" + env.Sandbox.SandboxName
}

func (i *Issuer) signAgentPair(env AgentEnvironment, id string) (identityapi.IssueAgentTokenResponse, error) {
	var result identityapi.IssueAgentTokenResponse
	if i.agentEnvKeys == nil || !validAgentEnvironment(env) {
		return result, fmt.Errorf("missing envInfo keyring or invalid workload binding")
	}
	var info agentEnvInfo
	info.Agent.AgentName, info.Agent.Namespace = env.Agent.AgentName, env.Agent.Namespace
	info.Sandbox = env.Sandbox
	data, err := json.Marshal(info)
	if err != nil {
		return result, fmt.Errorf("encode envInfo: %w", err)
	}
	encrypted, err := i.agentEnvKeys.Seal(data, agentEnvContext, id)
	if err != nil {
		return result, fmt.Errorf("seal envInfo: %w", err)
	}
	signer, err := i.newSigner()
	if err != nil {
		return result, err
	}
	issuedAt := i.now().UTC().Truncate(time.Second)
	accessExpiry := issuedAt.Add(i.lifetime)
	refreshExpiry := issuedAt.Add(agentRefreshLifetime)
	claims := jwt.Claims{Issuer: i.issuerURL, IssuedAt: jwt.NewNumericDate(issuedAt), NotBefore: jwt.NewNumericDate(issuedAt)}
	access := agentAccessClaims{Claims: claims, TokenType: identityapi.AgentTokenType, TokenID: id,
		SandboxID: env.Sandbox.SandboxID, EnvInfo: base64.StdEncoding.EncodeToString(encrypted)}
	access.Subject, access.Expiry, access.Audience = agentSubject(env), jwt.NewNumericDate(accessExpiry), jwt.Audience{AgentTokenAudience}
	accessJWT, err := jwt.Signed(signer).Claims(access).Serialize()
	if err != nil {
		return result, fmt.Errorf("sign agent access token: %w", err)
	}
	claims.Subject, claims.Expiry = "refresh_"+id, jwt.NewNumericDate(refreshExpiry)
	refreshJWT, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		return result, fmt.Errorf("sign agent refresh token: %w", err)
	}
	return identityapi.IssueAgentTokenResponse{
		AccessToken: identityapi.Sensitive(accessJWT), AccessTokenExpiration: accessExpiry,
		RefreshToken: identityapi.Sensitive(refreshJWT), RefreshTokenExpiration: refreshExpiry, SandboxClientID: env.Sandbox.SandboxClientID,
	}, nil
}

func validAgentEnvironment(env AgentEnvironment) bool {
	return len(validation.IsDNS1123Label(env.Agent.Namespace)) == 0 &&
		len(validation.IsDNS1123Subdomain(env.Agent.AgentName)) == 0 &&
		len(validation.IsDNS1123Label(env.Sandbox.PodNamespace)) == 0 &&
		len(validation.IsDNS1123Subdomain(env.Sandbox.PodName)) == 0 &&
		len(validation.IsDNS1123Subdomain(env.Sandbox.SandboxName)) == 0 &&
		env.Sandbox.SandboxUID != "" && env.Sandbox.PodUID != "" && env.Sandbox.SandboxID != "" && env.Sandbox.SandboxClientID != ""
}

func (i *Issuer) openAgentEnvironment(claims agentAccessClaims) (AgentEnvironment, error) {
	var env AgentEnvironment
	if i.agentEnvKeys == nil || !strings.HasPrefix(claims.TokenID, "agent_") || claims.TokenType != identityapi.AgentTokenType {
		return env, fmt.Errorf("invalid agent access token or missing envInfo keyring")
	}
	sealed, err := base64.StdEncoding.DecodeString(claims.EnvInfo)
	if err != nil {
		return env, fmt.Errorf("invalid envInfo encoding")
	}
	plaintext, err := i.agentEnvKeys.Open(sealed, agentEnvContext, claims.TokenID)
	if err != nil {
		return env, fmt.Errorf("cannot open agent envInfo: %w", err)
	}
	var decoded agentEnvInfo
	if err := json.Unmarshal(plaintext, &decoded); err != nil {
		return env, fmt.Errorf("cannot decode agent envInfo")
	}
	env = AgentEnvironment{Agent: identityapi.AgentReference{Namespace: decoded.Agent.Namespace, AgentName: decoded.Agent.AgentName}, Sandbox: decoded.Sandbox}
	if !validAgentEnvironment(env) || claims.SandboxID != env.Sandbox.SandboxID || claims.Subject != agentSubject(env) {
		return AgentEnvironment{}, fmt.Errorf("agent environment does not match signed claims")
	}
	return env, nil
}

// ErrAgentTokenPairRejected reports invalid, expired, or mismatched credentials.
var ErrAgentTokenPairRejected = errors.New("agent token pair rejected")

// RefreshAgentTokenPair verifies both tokens before the caller rechecks the
// workload. A rejected credential never reaches the workload check.
func (i *Issuer) RefreshAgentTokenPair(request identityapi.RefreshAgentTokenRequest, checkWorkload func(identityapi.SandboxReference, string) error) (identityapi.IssueAgentTokenResponse, error) {
	var result identityapi.IssueAgentTokenResponse
	var access agentAccessClaims
	var refresh jwt.Claims
	if err := i.verifyOwnToken(string(request.AccessToken), "agent access", &access); err != nil {
		return result, ErrAgentTokenPairRejected
	}
	if err := i.verifyOwnToken(string(request.RefreshToken), "agent refresh", &refresh); err != nil {
		return result, ErrAgentTokenPairRejected
	}
	if err := i.validateOwnClaims(access.Claims, "agent access", AgentTokenAudience); err != nil {
		return result, ErrAgentTokenPairRejected
	}
	now := i.now()
	if !now.Before(access.Expiry.Time()) || refresh.Expiry == nil || !now.Before(refresh.Expiry.Time()) ||
		refresh.IssuedAt == nil || refresh.NotBefore == nil || refresh.Issuer != i.issuerURL ||
		refresh.Subject != "refresh_"+access.TokenID || len(refresh.Audience) != 0 ||
		refresh.ValidateWithLeeway(jwt.Expected{Issuer: i.issuerURL, Time: now}, agentTokenClockSkew) != nil {
		return result, ErrAgentTokenPairRejected
	}
	env, err := i.openAgentEnvironment(access)
	if err != nil {
		return result, ErrAgentTokenPairRejected
	}
	if err := checkWorkload(env.Sandbox.SandboxReference, env.Sandbox.PodUID); err != nil {
		return result, err
	}
	return i.signAgentPair(env, access.TokenID)
}

// AgentTokenClaims carries the workload identity the control plane derived.
// Claim names follow the proposal rather than the camelCase the traffic access
// token uses, because this token has a different consumer.
//
// Exported so VerifyAgentToken can hand its result straight to a caller: the
// identity provider's ExchangePrincipalToken handler reads Namespace,
// AgentIdentityName and SandboxUID off of it to look up the AgentIdentity and
// build the AgentBinding for the principal token it mints in exchange.
type AgentTokenClaims struct {
	jwt.Claims
	TokenType         string `json:"token_type"`
	Namespace         string `json:"namespace"`
	AgentIdentityName string `json:"agent_identity_name"`
	SandboxUID        string `json:"sandbox_uid"`
}

// agentTokenClockSkew bounds how far a clock may drift when checking an agent
// token's time claims.
//
// This package has no existing skew constant of its own: oidc.DefaultClockSkew
// is what the gateway's verifier uses for traffic access tokens, but that
// package verifies tokens fetched from elsewhere and is not something this
// one, the issuing side, should start depending on just to share one constant.
// One minute matches it anyway, since the two verifiers run in the same
// cluster and the justification is the same: ordinary clock drift between
// replicas, not a security boundary.
const agentTokenClockSkew = time.Minute

// maxAgentTokenSize bounds how large a presented agent token may be before it
// is parsed at all. Matches oidc.DefaultMaxTokenSize: an agent token is a
// small, flat JWT, and nothing legitimate needs more.
const maxAgentTokenSize = 64 << 10

// agentTokenSignatureAlgorithms lists the algorithms VerifyAgentToken accepts.
// Kept in step with signatureAlgorithmFor's cases, so a key this issuer could
// mint with is never unverifiable here.
var agentTokenSignatureAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.ES256, jose.ES384, jose.ES512, jose.EdDSA,
}

// VerifyAgentToken verifies a raw agent token against this issuer's own active
// and retained keys and returns its claims.
//
// Unlike oidc.Verifier, which checks a traffic access token against a JWKS
// snapshot fetched from a separate issuer, this checks a token against the
// very keys this process signs with: the identity provider is both the
// issuer and the only intended verifier of an agent token, per
// AgentTokenAudience, so no network fetch is involved.
func (i *Issuer) VerifyAgentToken(rawJWT string) (*AgentTokenClaims, error) {
	claims := &AgentTokenClaims{}
	var access agentAccessClaims
	if err := i.verifyOwnToken(rawJWT, AgentTokenType, claims, &access); err != nil {
		return nil, err
	}
	if err := i.validateOwnClaims(claims.Claims, AgentTokenType, AgentTokenAudience); err != nil {
		return nil, err
	}
	if access.TokenType != "" {
		env, err := i.openAgentEnvironment(access)
		if err != nil {
			return nil, err
		}
		claims.TokenType = access.TokenType
		claims.Namespace = env.Agent.Namespace
		claims.AgentIdentityName = env.Agent.AgentName
		claims.SandboxUID = env.Sandbox.SandboxUID
		return claims, nil
	}
	// Legacy access tokens can still be exchanged until they expire, but cannot be refreshed.
	if claims.TokenType != AgentTokenType {
		return nil, fmt.Errorf("agent token token_type is %q, want %q", claims.TokenType, AgentTokenType)
	}
	if claims.Namespace == "" {
		return nil, fmt.Errorf("agent token is missing namespace")
	}
	if claims.AgentIdentityName == "" {
		return nil, fmt.Errorf("agent token is missing agent_identity_name")
	}
	if claims.SandboxUID == "" {
		return nil, fmt.Errorf("agent token is missing sandbox_uid")
	}
	return claims, nil
}

func (i *Issuer) verifyOwnToken(rawJWT, kind string, claims ...any) error {
	if rawJWT == "" {
		return fmt.Errorf("%s token must not be empty", kind)
	}
	if len(rawJWT) > maxAgentTokenSize {
		return fmt.Errorf("%s token exceeds maximum size of %d bytes", kind, maxAgentTokenSize)
	}

	keySet, err := i.PublicKeySet()
	if err != nil {
		return fmt.Errorf("build key set: %w", err)
	}
	token, err := jwt.ParseSigned(rawJWT, agentTokenSignatureAlgorithms)
	if err != nil {
		return fmt.Errorf("parse %s token: %w", kind, err)
	}
	header := token.Headers[0]
	if header.KeyID == "" {
		return fmt.Errorf("%s token header must contain a kid", kind)
	}
	key, ok := publicKeyByID(keySet, header.KeyID)
	if !ok {
		return fmt.Errorf("%s token references unknown kid", kind)
	}
	if key.Algorithm != header.Algorithm {
		return fmt.Errorf("%s token algorithm does not match key algorithm", kind)
	}
	if err := token.Claims(key.Key, claims...); err != nil {
		return fmt.Errorf("verify %s token signature and decode claims: %w", kind, err)
	}
	return nil
}

func (i *Issuer) validateOwnClaims(claims jwt.Claims, kind, audience string) error {
	if claims.Expiry == nil {
		return fmt.Errorf("%s token is missing exp claim", kind)
	}
	if claims.IssuedAt == nil {
		return fmt.Errorf("%s token is missing iat claim", kind)
	}
	if claims.NotBefore == nil {
		return fmt.Errorf("%s token is missing nbf claim", kind)
	}
	if claims.Issuer != i.issuerURL {
		return fmt.Errorf("%s token issuer does not match expected issuer", kind)
	}
	if !audienceContains(claims.Audience, audience) {
		return fmt.Errorf("%s token audience does not contain %q", kind, audience)
	}
	if err := claims.ValidateWithLeeway(
		jwt.Expected{Issuer: i.issuerURL, Time: i.now()}, agentTokenClockSkew); err != nil {
		return fmt.Errorf("validate %s token claims: %w", kind, err)
	}
	return nil
}

// publicKeyByID finds a key in a key set by its kid.
func publicKeyByID(keySet jose.JSONWebKeySet, kid string) (jose.JSONWebKey, bool) {
	for _, key := range keySet.Keys {
		if key.KeyID == kid {
			return key, true
		}
	}
	return jose.JSONWebKey{}, false
}

// audienceContains reports whether an aud claim names want.
func audienceContains(audience jwt.Audience, want string) bool {
	for _, value := range audience {
		if value == want {
			return true
		}
	}
	return false
}

// PrincipalBinding identifies the user a principal token speaks for and the
// agent acting on their behalf.
//
// Issuer and Subject must come from an inbound credential this process has
// already verified. The proposal is explicit that the principal is derived and
// never passed: a user identity a caller can populate freely is an assertion
// rather than an authentication, so anything able to request issuance could
// otherwise name an arbitrary user and reach the credentials that user
// delegated.
type PrincipalBinding struct {
	// IDToken is the raw ID Token this process has already verified. It is
	// sealed into the userinfo claim so the service can recover the user
	// identity later, which is what a delegation is keyed by.
	//
	// It is not re-verified here. Issuing is not the boundary that checks it;
	// by the time a binding reaches this function the caller must have
	// validated the signature, issuer, audience and expiry, and these fields
	// are what it read out of doing so.
	IDToken string

	// Issuer is the iss claim of that verified token. Carried alongside the
	// token so the service can read it without parsing the JWT again, and
	// because a subject is only unique within its issuer: two providers may
	// both call a user "1234".
	Issuer string

	// Subject is the sub claim of that same verified token.
	Subject string

	// Agent is the workload acting for the user, taken from its own verified
	// agent token rather than from the request.
	Agent AgentBinding
}

// userInfo is the sealed payload of the userinfo claim.
//
// The issuer and subject are stored beside the token so a consumer can find a
// delegation without parsing the JWT again, and the token itself is kept so
// anything else about that authentication remains recoverable.
type userInfo struct {
	Issuer  string `json:"iss"`
	Subject string `json:"sub"`
	IDToken string `json:"id_token"`
}

// IssuePrincipalToken mints a token proving which user an agent is acting for,
// and returns it alongside its expiry.
//
// This is what the exchange an agent token buys produces: the sandbox proves
// which agent it runs, the identity provider verifies the user inbound
// credential, and the result is a token the credential provider accepts for
// that user and that agent together. Neither half alone is enough, which is
// what act carries.
//
// validity of zero uses the issuer default.
func (i *Issuer) IssuePrincipalToken(binding PrincipalBinding,
	validity time.Duration) (string, time.Time, error) {
	if binding.Issuer == "" {
		return "", time.Time{}, fmt.Errorf("verified credential issuer must not be empty")
	}
	if binding.Subject == "" {
		return "", time.Time{}, fmt.Errorf("verified credential subject must not be empty")
	}
	if binding.Agent.Namespace == "" {
		return "", time.Time{}, fmt.Errorf("namespace must not be empty")
	}
	if binding.Agent.AgentIdentityName == "" {
		return "", time.Time{}, fmt.Errorf("agent identity name must not be empty")
	}
	if binding.Agent.SandboxUID == "" {
		return "", time.Time{}, fmt.Errorf("sandbox UID must not be empty")
	}
	if binding.IDToken == "" {
		return "", time.Time{}, fmt.Errorf("verified ID token must not be empty")
	}
	if err := checkIDTokenMatchesBinding(binding); err != nil {
		return "", time.Time{}, err
	}
	if i.userInfoKeys == nil {
		// Refused rather than minting a token with no userinfo. Such a token
		// would verify and then be useless, because nothing could recover the
		// user identity needed to find their delegation.
		return "", time.Time{}, fmt.Errorf(
			"no userinfo keyring configured; principal tokens cannot be issued without one")
	}

	signer, err := i.newSigner()
	if err != nil {
		return "", time.Time{}, err
	}

	// A fresh identifier per issuance. Nothing looks a delegation up by it, so
	// it does not need to be stable; it exists to name this one token, which
	// is what a revocation list would name.
	tokenID, err := randomTokenID()
	if err != nil {
		return "", time.Time{}, err
	}

	// The subject identifies this token, not the user. The user is in userinfo,
	// sealed. Deriving sub from the user identity is what previously forced it
	// to be a one-way hash and made the identity unrecoverable.
	subject, err := randomTokenID()
	if err != nil {
		return "", time.Time{}, err
	}

	// Sealed under the token's own identifier, so a userinfo blob lifted out of
	// one token and pasted into another fails to open.
	encoded, err := encodeUserInfo(binding)
	if err != nil {
		return "", time.Time{}, err
	}
	sealed, err := i.userInfoKeys.Seal(encoded, userInfoContext, tokenID)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("seal userinfo: %w", err)
	}

	issuedAt, expiry := i.principalWindow(validity)

	claims := principalTokenClaims{
		Claims: jwt.Claims{
			Issuer:    i.issuerURL,
			Subject:   subject,
			ID:        tokenID,
			Audience:  jwt.Audience{PrincipalTokenAudience},
			IssuedAt:  jwt.NewNumericDate(issuedAt),
			NotBefore: jwt.NewNumericDate(issuedAt),
			Expiry:    jwt.NewNumericDate(expiry),
		},
		TokenType: PrincipalTokenType,
		UserInfo:  base64.RawURLEncoding.EncodeToString(sealed),
		Actor: actorClaim{
			// namespace and agent_identity_name are separate claims rather
			// than parts of a formatted subject. The delegation key consumes
			// both directly, and making a consumer split "agent:<ns>:<name>"
			// back apart would turn a formatting choice into a contract that
			// breaks silently if the separator ever changes.
			Namespace:         binding.Agent.Namespace,
			AgentIdentityName: binding.Agent.AgentIdentityName,
			SandboxUID:        binding.Agent.SandboxUID,
			// Kept as well, so a verifier comparing this against the agent
			// token's own subject does not have to rebuild it.
			Subject: fmt.Sprintf("agent:%s:%s",
				binding.Agent.Namespace, binding.Agent.AgentIdentityName),
		},
	}

	rawJWT, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign principal token: %w", err)
	}
	return rawJWT, expiry, nil
}

// VerifiedPrincipal carries only the identity needed to authorize a credential request.
type VerifiedPrincipal struct {
	ID          string
	ExpiresAt   time.Time
	UserIssuer  string
	UserSubject string
	Agent       AgentBinding
}

// VerifyPrincipalToken verifies the envelope before opening its userinfo claim.
// It does not reauthenticate the ID token: that happened before issuance.
func (i *Issuer) VerifyPrincipalToken(rawJWT string) (*VerifiedPrincipal, error) {
	var claims principalTokenClaims
	if err := i.verifyOwnToken(rawJWT, PrincipalTokenType, &claims); err != nil {
		return nil, err
	}
	if err := i.validateOwnClaims(claims.Claims, PrincipalTokenType, PrincipalTokenAudience); err != nil {
		return nil, err
	}
	if claims.TokenType != PrincipalTokenType || len(claims.Audience) != 1 ||
		!isTokenIdentifier(claims.ID) || !isTokenIdentifier(claims.Subject) ||
		!claims.Expiry.Time().After(claims.IssuedAt.Time()) || claims.Expiry.Time().Before(claims.NotBefore.Time()) {
		return nil, fmt.Errorf("invalid principal token claims")
	}
	actor := claims.Actor
	if actor.Namespace == "" || actor.AgentIdentityName == "" || actor.SandboxUID == "" ||
		actor.Subject != fmt.Sprintf("agent:%s:%s", actor.Namespace, actor.AgentIdentityName) {
		return nil, fmt.Errorf("invalid principal token workload binding")
	}
	issuer, subject, idToken, err := OpenUserInfo(i.userInfoKeys, claims.UserInfo, claims.ID)
	if err != nil {
		return nil, err
	}
	if issuer == "" || subject == "" || checkIDTokenMatchesBinding(PrincipalBinding{
		IDToken: idToken, Issuer: issuer, Subject: subject,
	}) != nil {
		return nil, fmt.Errorf("invalid principal token user binding")
	}
	return &VerifiedPrincipal{
		ID: claims.ID, ExpiresAt: claims.Expiry.Time(), UserIssuer: issuer, UserSubject: subject,
		Agent: AgentBinding{Namespace: actor.Namespace, AgentIdentityName: actor.AgentIdentityName, SandboxUID: actor.SandboxUID},
	}, nil
}

func isTokenIdentifier(id string) bool {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(id)
	return err == nil && len(decoded) == 16
}

// principalTokenClaims carries the user the token speaks for and the agent
// acting for them.
type principalTokenClaims struct {
	jwt.Claims
	TokenType string `json:"token_type"`
	// UserInfo is the sealed user identity, base64url encoded. Only the
	// service holding the userinfo key can read it; a verifier checking the
	// signature cannot.
	UserInfo string `json:"userinfo"`
	// Actor is the act claim from RFC 8693 section 4.1, which exists for
	// exactly this shape: a token whose subject is one party while another
	// party is acting. The RFC permits additional members, so the sandbox
	// travels inside it rather than at the top level, where it would read as a
	// property of the user.
	Actor actorClaim `json:"act"`
}

// actorClaim names the party acting on the subject behalf.
type actorClaim struct {
	Subject string `json:"sub"`
	// Named to match AgentTokenClaims, so the same value has the same name
	// wherever it appears.
	Namespace         string `json:"namespace"`
	AgentIdentityName string `json:"agent_identity_name"`
	SandboxUID        string `json:"sandbox_uid"`
}

// userInfoContext is the first associated-data part every userinfo seal
// carries, so a blob from this claim cannot be opened as anything else.
const userInfoContext = "principal-userinfo"

// principalWindow resolves a principal token's validity, falling back to the
// principal default rather than the shared one.
func (i *Issuer) principalWindow(validity time.Duration) (issuedAt, expiry time.Time) {
	if validity <= 0 {
		validity = i.principalLifetime
	}
	issuedAt = i.now()
	return issuedAt, issuedAt.Add(validity)
}

// randomTokenID returns 128 bits of randomness as unpadded base64url.
//
// Enough that a jti cannot be guessed, which matters if a deployment ever
// revokes by jti: a guessable identifier would let somebody revoke a token
// they never saw.
func randomTokenID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, buffer); err != nil {
		return "", fmt.Errorf("generate token identifier: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

// idTokenSignatureAlgorithms are the algorithms checkIDTokenMatchesBinding
// reads an ID token with: every one oidc.SignatureAlgorithms lets a caller
// verify with. A narrower list would refuse, as a 500 after verification, an
// ID token the caller had just accepted. It is a copy rather than an import
// because the two packages' tests already import each other;
// TestIssuePrincipalTokenAcceptsEveryProviderAlgorithm holds them together.
var idTokenSignatureAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512,
	jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512,
	jose.EdDSA,
}

// checkIDTokenMatchesBinding confirms IDToken, Issuer and Subject agree.
//
// A caller supplies all three. If they came from mismatched verifications, the
// signature on the outer token and the AEAD on userinfo both still verify, and
// the user would be silently bound to a delegation for whichever identity Issuer
// and Subject name rather than the one IDToken actually proves. This is a
// consistency check on the caller's own input, not a signature verification:
// the caller is required to have verified IDToken before building the binding,
// and this only confirms the other two fields were not swapped for a different
// token's.
func checkIDTokenMatchesBinding(binding PrincipalBinding) error {
	parsed, err := jwt.ParseSigned(binding.IDToken, idTokenSignatureAlgorithms)
	if err != nil {
		return fmt.Errorf("parse ID token: %w", err)
	}
	var claims jwt.Claims
	if err := parsed.UnsafeClaimsWithoutVerification(&claims); err != nil {
		return fmt.Errorf("read ID token claims: %w", err)
	}
	if claims.Issuer != binding.Issuer {
		return fmt.Errorf("ID token issuer %q does not match the binding's %q",
			claims.Issuer, binding.Issuer)
	}
	if claims.Subject != binding.Subject {
		return fmt.Errorf("ID token subject %q does not match the binding's %q",
			claims.Subject, binding.Subject)
	}
	return nil
}

// encodeUserInfo encodes the user identity for sealing.
//
// The error is returned rather than dropped. json.Marshal cannot fail on
// three string fields today, but silently sealing an empty plaintext on a
// hypothetical future failure would mint a validly signed token whose
// userinfo decodes to nothing, and the failure would only surface as a
// decode error at the credential provider, far from where it happened. The
// message carries no value, matching decode userinfo in OpenUserInfo.
func encodeUserInfo(binding PrincipalBinding) ([]byte, error) {
	encoded, err := json.Marshal(userInfo{
		Issuer:  binding.Issuer,
		Subject: binding.Subject,
		IDToken: binding.IDToken,
	})
	if err != nil {
		return nil, fmt.Errorf("encode userinfo")
	}
	return encoded, nil
}

// OpenUserInfo decrypts the userinfo claim of a principal token.
//
// A package-level function over an *aead.Keyring rather than a method on
// *Issuer, so the party that decrypts it does not have to be the party that
// signs tokens. The credential provider is the consumer per the proposal, and
// an Issuer can only be built from a SigningKey; making this a method would
// have forced a consumer that only needs to read the user identity to also
// hold the signing private key, which is exactly what keeping the two keys
// separate was meant to prevent.
//
// tokenID is the token's jti, which the claim was sealed under: passing the
// wrong one fails rather than returning somebody else's identity. The caller
// must have verified the token's signature first, because this says nothing
// about whether the surrounding token is genuine.
func OpenUserInfo(keys *aead.Keyring, encoded, tokenID string) (issuer, subject, idToken string, err error) {
	if keys == nil {
		return "", "", "", fmt.Errorf("no userinfo keyring configured")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", "", fmt.Errorf("decode userinfo")
	}
	plaintext, err := keys.Open(sealed, userInfoContext, tokenID)
	if err != nil {
		return "", "", "", fmt.Errorf("open userinfo: %w", err)
	}
	var info userInfo
	if err := json.Unmarshal(plaintext, &info); err != nil {
		return "", "", "", fmt.Errorf("decode userinfo")
	}
	return info.Issuer, info.Subject, info.IDToken, nil
}

// window resolves the validity for one issuance and returns when the token is
// issued alongside when it expires.
//
// A validity of zero or less falls back to the issuer default, since the caller
// resolves validity as per-request policy and may have none to pass. nbf is set
// equal to iat by both callers rather than backdated: oidc.DefaultClockSkew is
// one minute, so a replica running slightly ahead of a gateway does not trip
// nbf.
func (i *Issuer) window(validity time.Duration) (issuedAt, expiry time.Time) {
	if validity <= 0 {
		validity = i.lifetime
	}
	issuedAt = i.now()
	return issuedAt, issuedAt.Add(validity)
}

// newSigner builds a signer over the active key. Shared by both token kinds so
// a change to the algorithm choice or the kid header cannot apply to one and
// miss the other.
func (i *Issuer) newSigner() (jose.Signer, error) {
	algorithm, err := signatureAlgorithmFor(i.active.PrivateKey.Public())
	if err != nil {
		return nil, err
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: algorithm, Key: i.active.PrivateKey},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", i.active.KeyID),
	)
	if err != nil {
		return nil, fmt.Errorf("create signer: %w", err)
	}
	return signer, nil
}

// trafficAccessTokenClaims mirrors oidc.TrafficAccessTokenClaims. It is
// duplicated rather than imported so the issuer and the verifier stay
// independently changeable; the round-trip test is what keeps them aligned.
type trafficAccessTokenClaims struct {
	jwt.Claims
	Sandbox sandboxClaims `json:"sandbox"`
}

type sandboxClaims struct {
	SandboxID  string `json:"sandboxId"`
	SandboxUID string `json:"sandboxUid"`
}

// PublicKeySet returns the keys to publish at the JWKS endpoint: the active
// signing key first, then any retained keys.
func (i *Issuer) PublicKeySet() (jose.JSONWebKeySet, error) {
	keys := make([]jose.JSONWebKey, 0, 1+len(i.retained))

	activeKey, err := publicJWK(i.active.KeyID, i.active.PrivateKey.Public())
	if err != nil {
		return jose.JSONWebKeySet{}, err
	}
	keys = append(keys, activeKey)

	for _, retained := range i.retained {
		key, err := publicJWK(retained.KeyID, retained.PublicKey)
		if err != nil {
			return jose.JSONWebKeySet{}, err
		}
		keys = append(keys, key)
	}
	return jose.JSONWebKeySet{Keys: keys}, nil
}

func publicJWK(keyID string, publicKey crypto.PublicKey) (jose.JSONWebKey, error) {
	algorithm, err := signatureAlgorithmFor(publicKey)
	if err != nil {
		return jose.JSONWebKey{}, fmt.Errorf("key %q: %w", keyID, err)
	}
	return jose.JSONWebKey{
		Key:       publicKey,
		KeyID:     keyID,
		Use:       "sig",
		Algorithm: string(algorithm),
	}, nil
}

// signatureAlgorithmFor picks the JWS algorithm for a key type. The verifier
// rejects a token whose algorithm does not match its key, so this is the single
// place that decides the pairing.
func signatureAlgorithmFor(publicKey crypto.PublicKey) (jose.SignatureAlgorithm, error) {
	switch key := publicKey.(type) {
	case *rsa.PublicKey:
		// RFC 7518 section 3.3 requires at least 2048 bits for RS256, and neither
		// go-jose nor the gateway verifier enforces it: oidc.algorithmSupportsKey
		// pairs on key type and curve size and never looks at the RSA modulus. The
		// issuer is the only side that can decline to create the problem, so a weak
		// key is refused here rather than producing tokens nothing flags.
		if bits := key.N.BitLen(); bits < minRSAKeyBits {
			return "", fmt.Errorf("RSA key is %d bits, RS256 requires at least %d", bits, minRSAKeyBits)
		}
		return jose.RS256, nil
	case *ecdsa.PublicKey:
		switch bitSize := key.Curve.Params().BitSize; bitSize {
		case 256:
			return jose.ES256, nil
		case 384:
			return jose.ES384, nil
		case 521:
			return jose.ES512, nil
		default:
			return "", fmt.Errorf("unsupported ECDSA curve size %d", bitSize)
		}
	case ed25519.PublicKey:
		return jose.EdDSA, nil
	default:
		return "", fmt.Errorf("unsupported key type %T", publicKey)
	}
}

func validateHTTPSURL(rawURL string) error {
	parsedURL, err := url.Parse(rawURL)
	if err != nil || !parsedURL.IsAbs() || parsedURL.Scheme != "https" || parsedURL.Host == "" {
		return fmt.Errorf("must be an absolute HTTPS URL")
	}
	return nil
}

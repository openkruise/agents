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

package delegation

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/pkg/identity/aead"
	"github.com/openkruise/agents/pkg/identity/authzcode"
)

// Secret types, so the two kinds of record are distinguishable at a glance and
// an RBAC rule or an audit query can tell them apart. Section 8.2 asks for
// stable types and labels.
const (
	SessionSecretType    corev1.SecretType = "identity.agents.kruise.io/oauth-session"
	DelegationSecretType corev1.SecretType = "identity.agents.kruise.io/user-delegation"
)

// Labels carried on records. The values are addresses, never secrets: an
// agent identity and a provider are resource names, a namespace is a
// namespace, and a state digest is what section 6.4 stores in place of the
// state precisely because it cannot complete a flow on its own. No label
// carries a raw user identifier.
const (
	LabelRecordKind         = "identity.agents.kruise.io/record"
	LabelAgentIdentity      = "identity.agents.kruise.io/agent-identity"
	LabelCredentialProvider = "identity.agents.kruise.io/credential-provider"

	// These diagnostic labels belong only to final delegations. Workload
	// identity here is the logical AgentIdentity, not a Sandbox instance.
	userIDHashLabel           = "identity.agents.kruise.io/user-id-hash"
	workloadIdentityHashLabel = "identity.agents.kruise.io/workload-identity-hash"

	// LabelSessionNamespace and LabelStateDigest are carried on a session
	// alone, not a delegation, and exist for one reason: ResolveStateDigest.
	// Section 6.4 looks a session up "by the digest" of the state a callback
	// returns, and a callback is explicitly given nothing else - no namespace,
	// per section 7.5 - so a SessionKey, which needs a namespace to compute
	// SessionSecretName at all, cannot be assembled from what the callback
	// has. These labels are the secondary index that lets it be recovered from
	// the digest alone instead.
	//
	// LabelSessionNamespace is the Kubernetes namespace name a session's
	// SessionKey.Namespace holds, not the Secret's own namespace, which is
	// always this store's fixed storage location. A Kubernetes namespace name
	// is a DNS label capped at 63 characters by the API server itself, so,
	// unlike LabelAgentIdentity and LabelCredentialProvider, it is never run
	// through safeLabelValue: nothing this store is ever handed can be too
	// long for a label value in the first place.
	LabelSessionNamespace = "identity.agents.kruise.io/session-namespace"
	// LabelStateDigest indexes the session by a label-safe hash of its digest.
	LabelStateDigest  = "identity.agents.kruise.io/state-digest"
	launchDigestLabel = "identity.agents.kruise.io/launch-digest"
)

// payloadKey holds the entire sealed record.
//
// One opaque blob rather than a field per value, because the fields are sealed
// together under associated data that binds them to this address. Splitting
// them would invite sealing each on its own, and a record whose fields can be
// mixed and matched from different records is not bound to anything.
const payloadKey = "payload"

// delegationMetadataKey holds plaintext diagnostics and is not read for authorization.
const delegationMetadataKey = "metadata"

// namePrefix keeps the two kinds apart in the namespace and makes a stray
// record recognisable.
const (
	sessionNamePrefix    = "oauth-session-"
	pendingNamePrefix    = "oauth-pending-"
	delegationNamePrefix = "user-delegation-"
)

// recordKind values, what LabelRecordKind is actually set to on each kind of
// record. Named apart from the Secret name prefixes above, which carry a
// trailing hyphen these do not.
const (
	sessionRecordKind    = "oauth-session"
	delegationRecordKind = "user-delegation"
)

// secretStore is what the two stores share: a client, a keyring and the one
// namespace every record lives in.
//
// Every record's credential payload is sealed before it is written. The root
// key is held in a file mount and never in a Secret
// alongside these, because a key reachable by the same RBAC grant as the
// ciphertext protects nothing.
//
// The namespace is a deployment decision rather than a property of a record:
// sessions and delegations are kept together in sandbox-system so one RBAC
// rule covers them.
type secretStore struct {
	client    client.Client
	keyring   *aead.Keyring
	namespace string
}

// SecretSessionStore persists OAuth sessions as Kubernetes Secrets.
type SecretSessionStore struct{ secretStore }

// SecretDelegationStore persists user delegations as Kubernetes Secrets.
//
// Separate from the session store rather than one type with both sets of
// methods: section 8.2 keeps the two kinds of record apart, their keys are
// different shapes, and a caller that only refreshes delegations has no
// business holding a handle that can claim sessions.
type SecretDelegationStore struct{ secretStore }

// NewSecretSessionStore returns a session store writing into namespace.
func NewSecretSessionStore(c client.Client, keyring *aead.Keyring, namespace string) (*SecretSessionStore, error) {
	base, err := newSecretStore(c, keyring, namespace)
	if err != nil {
		return nil, err
	}
	return &SecretSessionStore{base}, nil
}

// NewSecretDelegationStore returns a delegation store writing into namespace.
func NewSecretDelegationStore(c client.Client, keyring *aead.Keyring, namespace string) (*SecretDelegationStore, error) {
	base, err := newSecretStore(c, keyring, namespace)
	if err != nil {
		return nil, err
	}
	return &SecretDelegationStore{base}, nil
}

func newSecretStore(c client.Client, keyring *aead.Keyring, namespace string) (secretStore, error) {
	if c == nil {
		return secretStore{}, fmt.Errorf("delegation: a client is required")
	}
	if keyring == nil {
		// Refused rather than defaulted to storing cleartext. A store that
		// silently wrote unsealed refresh tokens would be worse than one that
		// would not start.
		return secretStore{}, fmt.Errorf("delegation: a keyring is required; records are never stored unsealed")
	}
	if namespace == "" {
		return secretStore{}, fmt.Errorf("delegation: a namespace is required")
	}
	return secretStore{client: c, keyring: keyring, namespace: namespace}, nil
}

var (
	_ SessionStore    = (*SecretSessionStore)(nil)
	_ DelegationStore = (*SecretDelegationStore)(nil)
)

// expiresAtAnnotation holds a session's expiry in plaintext RFC3339, so a
// sweep can decide whether a session is still live without opening the
// keyring. It is not a secret: when an authorization attempt closes is not
// sensitive, only the material inside the payload is.
const expiresAtAnnotation = "identity.agents.kruise.io/expires-at"

const (
	providerNamespaceAnnotation = "identity.agents.kruise.io/provider-namespace"
	providerNameAnnotation      = "identity.agents.kruise.io/provider-name"
	providerUIDAnnotation       = "identity.agents.kruise.io/provider-uid"
)

func providerAnnotations(namespace, name, uid string) map[string]string {
	return map[string]string{
		providerNamespaceAnnotation: namespace,
		providerNameAnnotation:      name,
		providerUIDAnnotation:       uid,
	}
}

// sessionPayload is the sealed part of a session. Outside it, a session
// Secret carries only its name, the labels above (record kind, agent
// identity, credential provider, and the namespace and state digest
// ResolveStateDigest looks it up by), and the expiry and Provider ownership annotations.
type sessionPayload struct {
	Verifier           string    `json:"verifier"`
	AgentIdentity      string    `json:"agentIdentity"`
	SandboxUID         string    `json:"sandboxUid"`
	UserIssuer         string    `json:"userIssuer"`
	UserSubject        string    `json:"userSubject"`
	CredentialProvider string    `json:"credentialProvider"`
	Scopes             []string  `json:"scopes"`
	RedirectURI        string    `json:"redirectUri"`
	CreatedAt          time.Time `json:"createdAt"`
	ExpiresAt          time.Time `json:"expiresAt"`
	Status             string    `json:"status"`
	StateDigest        string    `json:"stateDigest,omitempty"`
	AgentIdentityUID   string    `json:"agentIdentityUid,omitempty"`
	ProviderUID        string    `json:"providerUid,omitempty"`
	ProviderConfig     string    `json:"providerConfig,omitempty"`
	PrincipalID        string    `json:"principalId,omitempty"`
	AuthorizationURL   string    `json:"authorizationUrl,omitempty"`
	DirectCallback     bool      `json:"directCallback,omitempty"`
	LaunchURL          string    `json:"launchUrl,omitempty"`
	LaunchDigest       string    `json:"launchDigest,omitempty"`
	BrowserDigest      string    `json:"browserDigest,omitempty"`
	LoginNonce         string    `json:"loginNonce,omitempty"`
	ParentLaunch       string    `json:"parentLaunch,omitempty"`
}

// delegationPayload is the sealed part of a delegation.
type delegationPayload struct {
	AccessToken          string    `json:"accessToken"`
	RefreshToken         string    `json:"refreshToken"`
	ExternalAccountID    string    `json:"externalAccountId"`
	AgentIdentityUID     string    `json:"agentIdentityUid,omitempty"`
	ProviderUID          string    `json:"providerUid,omitempty"`
	ProviderConfig       string    `json:"providerConfig,omitempty"`
	TokenType            string    `json:"tokenType,omitempty"`
	Scopes               []string  `json:"scopes"`
	AccessTokenExpiresAt time.Time `json:"accessTokenExpiresAt"`
	State                string    `json:"state"`
	UpdatedAt            time.Time `json:"updatedAt"`
}

// SessionSecretName is the Secret name for a session key.
//
// Derived rather than composed, because a state digest is mixed-case
// base64url, which a Secret name does not allow. The parts are
// length-prefixed before hashing for the same reason DelegationSecretName's
// are: concatenation would let two different addresses collide, and a
// collision here means one session overwriting another.
func SessionSecretName(key SessionKey) string {
	if key.Slot != "" {
		return pendingNamePrefix + key.Slot
	}
	return sessionNamePrefix + digestOf(key.Namespace, key.StateDigest)
}

// DelegationSecretName is the Secret name for a delegation key.
//
// All five parts of section 8.1 go into the digest. Dropping any of them would
// merge delegations the proposal requires to stay separate, most consequentially
// AgentIdentity: two agents acting for the same user would share one
// authorization.
//
// Use the exact issuer. Change the digest domain so old delegations whose
// address folded distinct issuer strings cannot be reused by either issuer.
func DelegationSecretName(key DelegationKey) string {
	return delegationNamePrefix + digestOf(
		"exact-issuer-v2", key.Namespace, key.UserIssuer, key.UserSubject,
		key.AgentIdentity, key.CredentialProvider)
}

// digestOf encodes the hash of length-prefixed parts for an existing Secret name.
func digestOf(parts ...string) string {
	// Preserve the existing DNS-safe encoding: it is part of the record address.
	return toDNS(base64.RawURLEncoding.EncodeToString(hashParts(parts...)))
}

// delegationDigestLabel keeps the full hash in a label-safe alphabet.
func delegationDigestLabel(parts ...string) string {
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hashParts(parts...)))
}

func hashParts(parts ...string) []byte {
	digest := sha256.New()
	for _, part := range parts {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		digest.Write(length[:])
		digest.Write([]byte(part))
	}
	return digest.Sum(nil)
}

// toDNS maps base64url output into the lowercase alphanumeric set a Secret
// name allows, leaving "-" alone and replacing "_".
func toDNS(encoded string) string {
	out := make([]byte, 0, len(encoded))
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		switch {
		case c >= 'A' && c <= 'Z':
			out = append(out, c+('a'-'A'))
		case c == '_':
			out = append(out, '-')
		default:
			out = append(out, c)
		}
	}
	return string(out)
}

// labelValueLimit is the length Kubernetes allows for a label value.
const labelValueLimit = 63

// safeLabelValue returns name if it fits a label value, or a fixed-length
// digest of it otherwise.
//
// AgentIdentity and CredentialProvider names come from a CR's metadata.name,
// a DNS subdomain allowed up to 253 characters, well past what a label value
// permits. The API server rejects the whole Secret as Invalid the moment any
// label exceeds the limit, which would make the Secret impossible to create
// for an agent or provider whose name happens to be long, and the fake client
// used in this package's tests does not enforce the limit, so nothing catches
// it there.
//
// A name within the limit is returned unchanged rather than digested, because
// CR names and label values already share the same character set; only the
// length ever needs handling, not the syntax. The digest form is deliberately
// fixed length and keeps hex and a literal hyphen, both legal in a label
// value, so it never needs this same fallback recursively.
func safeLabelValue(name string) string {
	if len(name) <= labelValueLimit {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	// "sha256-" (7) + 56 hex characters = 63, the limit exactly. 56 hex
	// characters is 28 bytes of the 32-byte digest, 224 bits, far past what a
	// label needs to stay collision-free for this purpose.
	return "sha256-" + hex.EncodeToString(sum[:])[:56]
}

// sessionContext is the associated data a session is sealed under.
//
// Binding the address into the seal is what stops a record being moved: a
// session Secret copied to another namespace, or relabelled for another state,
// fails to open rather than decrypting into a session that looks legitimate.
func sessionContext(key SessionKey) []string {
	if key.Slot != "" {
		return []string{"pending-session-v2", key.Namespace, SessionSecretName(key)}
	}
	return []string{"session", key.Namespace, key.StateDigest}
}

// delegationContext is the associated data a delegation is sealed under, for
// the same reason: its Secret name, which is the digest of every part of its
// key.
//
// The name rather than the parts themselves, because the parts include the
// user's issuer and subject, which a delegation deliberately keeps nowhere
// outside the seal. Bound to them, a record could only be opened by a caller
// already holding its key, so ResealDelegations could not re-seal one after a
// rotation until its user came back, and a refresh token lives for months.
// The name binds the record to its address just as firmly: it is a
// collision-resistant digest of the same length-prefixed parts, so a record
// copied to another delegation's name still fails to open.
func delegationContext(secretName string) []string {
	return []string{"delegation", secretName}
}

func sessionToPayload(session *Session) sessionPayload {
	return sessionPayload{
		Verifier:           session.Verifier,
		AgentIdentity:      session.AgentIdentity,
		SandboxUID:         session.SandboxUID,
		UserIssuer:         session.UserIssuer,
		UserSubject:        session.UserSubject,
		CredentialProvider: session.CredentialProvider,
		Scopes:             session.Scopes,
		RedirectURI:        session.RedirectURI,
		CreatedAt:          session.CreatedAt,
		ExpiresAt:          session.ExpiresAt,
		// A session is always created Pending whatever the caller set, because
		// creating one already Exchanging would skip the single-use check.
		Status:           string(StatusPending),
		StateDigest:      session.Key.StateDigest,
		AgentIdentityUID: session.AgentIdentityUID,
		ProviderUID:      session.ProviderUID,
		ProviderConfig:   session.ProviderConfig,
		PrincipalID:      session.PrincipalID,
		AuthorizationURL: session.AuthorizationURL,
		DirectCallback:   session.DirectCallback,
		LaunchURL:        session.LaunchURL,
		LaunchDigest:     session.LaunchDigest,
		BrowserDigest:    session.BrowserDigest,
		LoginNonce:       session.LoginNonce,
		ParentLaunch:     session.ParentLaunch,
	}
}

func (s *SecretSessionStore) Create(ctx context.Context, session *Session) error {
	if err := validateSessionKey(session.Key); err != nil {
		return err
	}
	if session.Key.Slot != "" {
		return fmt.Errorf("delegation: use AcquirePending for a stable slot")
	}
	return s.writeSession(ctx, session, "", "")
}

func (s *SecretSessionStore) writeSession(ctx context.Context, session *Session, version string, uid types.UID) error {
	sealed, err := s.seal(sessionToPayload(session), sessionContext(session.Key)...)
	if err != nil {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            SessionSecretName(session.Key),
			Namespace:       s.namespace,
			ResourceVersion: version,
			UID:             uid,
			Labels: map[string]string{
				LabelRecordKind:         sessionRecordKind,
				LabelAgentIdentity:      safeLabelValue(session.AgentIdentity),
				LabelCredentialProvider: safeLabelValue(session.CredentialProvider),
				LabelSessionNamespace:   session.Key.Namespace,
				LabelStateDigest:        opaqueDigestLabel(session.Key.StateDigest),
			},
			Annotations: providerAnnotations(session.Key.Namespace, session.CredentialProvider, session.ProviderUID),
		},
		Type: SessionSecretType,
		Data: map[string][]byte{payloadKey: sealed},
	}
	secret.Annotations[expiresAtAnnotation] = session.ExpiresAt.UTC().Format(time.RFC3339Nano)
	if session.LaunchDigest != "" {
		secret.Labels[launchDigestLabel] = opaqueDigestLabel(session.LaunchDigest)
	}
	if version == "" {
		err = s.client.Create(ctx, secret)
	} else {
		err = s.client.Update(ctx, secret)
	}
	if err != nil {
		if apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) || apierrors.IsNotFound(err) && version != "" {
			return ErrConflict
		}
		return fmt.Errorf("delegation: persist session: %w", err)
	}
	session.Status = StatusPending
	session.Version = secret.ResourceVersion
	return nil
}

// ResolveStateDigest finds the SessionKey for a session addressed only by its
// state digest, with no namespace.
//
// This is what the OAuth callback needs: section 7.5 gives it nothing but
// code, state and error, so by the time it runs, the only thing it can
// compute from the request is the state's digest, never the namespace half of
// a SessionKey. Every other method on this store takes a full SessionKey
// because computing SessionSecretName needs both halves; this is the one way
// to recover the half the callback was not given. The labels Create writes on
// every session are what make the lookup possible.
func (s *SecretSessionStore) ResolveStateDigest(ctx context.Context, digest string) (SessionKey, error) {
	if digest == "" {
		return SessionKey{}, fmt.Errorf("delegation: state digest must not be empty")
	}

	var candidates corev1.SecretList
	if err := s.client.List(ctx, &candidates, client.InNamespace(s.namespace), client.MatchingLabels{
		LabelRecordKind:  sessionRecordKind,
		LabelStateDigest: opaqueDigestLabel(digest),
	}); err != nil {
		return SessionKey{}, fmt.Errorf("delegation: list sessions by state digest: %w", err)
	}

	switch len(candidates.Items) {
	case 0:
		return SessionKey{}, ErrNotFound
	case 1:
		namespace := candidates.Items[0].Labels[LabelSessionNamespace]
		name := candidates.Items[0].Name
		key := SessionKey{Namespace: namespace, StateDigest: digest}
		if slot, ok := strings.CutPrefix(name, pendingNamePrefix); ok {
			if slot == "" {
				return SessionKey{}, ErrNotFound
			}
			key.Slot = slot
		}
		if name != SessionSecretName(key) {
			return SessionKey{}, ErrNotFound
		}
		return key, nil
	default:
		return SessionKey{}, fmt.Errorf("delegation: expected one session for state digest, got %d", len(candidates.Items))
	}
}

func (s *SecretSessionStore) Get(ctx context.Context, key SessionKey) (*Session, error) {
	if err := validateSessionKey(key); err != nil {
		return nil, err
	}
	secret, payload, err := s.readSession(ctx, key)
	if err != nil {
		return nil, err
	}
	return sessionFrom(key, secret.ResourceVersion, payload), nil
}

func (s *SecretSessionStore) BeginExchange(ctx context.Context, key SessionKey, now time.Time) (*Session, error) {
	if key.Slot != "" {
		return nil, ErrNotPending
	}
	return s.beginExchange(ctx, key, now, "", "")
}

// BeginCallbackExchange claims the exact direct-callback attempt that the caller validated.
func (s *SecretSessionStore) BeginCallbackExchange(ctx context.Context, key SessionKey, version string, now time.Time) (*Session, error) {
	if key.Slot == "" || key.StateDigest == "" || version == "" {
		return nil, ErrNotPending
	}
	return s.beginExchange(ctx, key, now, version, "")
}

func (s *SecretSessionStore) beginExchange(ctx context.Context, key SessionKey, now time.Time, version, browserProof string) (*Session, error) {
	if err := validateSessionKey(key); err != nil {
		return nil, err
	}
	secret, payload, err := s.readSession(ctx, key)
	if err != nil {
		return nil, err
	}

	// Expiry first. Answering "the state was right but you are too late"
	// confirms a guessed state to whoever asked.
	if !now.Before(payload.ExpiresAt) {
		return nil, ErrExpired
	}
	if SessionStatus(payload.Status) != StatusPending {
		return nil, ErrNotPending
	}
	if key.Slot != "" {
		if secret.ResourceVersion != version || payload.DirectCallback != (browserProof == "") ||
			(!payload.DirectCallback && !authzcode.StateDigest(payload.BrowserDigest).Matches(authzcode.State(browserProof))) {
			return nil, ErrNotPending
		}
	}

	payload.Status = string(StatusExchanging)
	sealed, err := s.seal(payload, sessionContext(key)...)
	if err != nil {
		return nil, err
	}
	secret.Data[payloadKey] = sealed

	// The update carries the resourceVersion the read returned, so two
	// callbacks racing the same state cannot both pass: the API server accepts
	// one and rejects the other with a conflict. This is the single-use
	// guarantee, and it is the API server enforcing it rather than this code.
	if err := s.client.Update(ctx, secret); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			// Another callback claimed it between the read and the write. From
			// the caller's side that is indistinguishable from finding it
			// already claimed, and must stay that way.
			return nil, ErrNotPending
		}
		return nil, fmt.Errorf("delegation: claim session: %w", err)
	}
	return sessionFrom(key, secret.ResourceVersion, payload), nil
}

func (s *SecretSessionStore) Finish(ctx context.Context, session *Session, status SessionStatus) error {
	if status != StatusCompleted && status != StatusFailed {
		return fmt.Errorf("delegation: %q is not a terminal session status", status)
	}
	if err := validateSessionKey(session.Key); err != nil {
		return err
	}
	// Finish is meant to take the Session BeginExchange just returned, so an
	// empty Version means the caller skipped it. Falling back to an
	// unconditional write here would let a caller carrying only a Key move any
	// session straight to a terminal status, bypassing both the CAS contract
	// this interface declares and BeginExchange's single-use check entirely.
	if session.Version == "" {
		return fmt.Errorf("delegation: finish session: a version is required; call BeginExchange first")
	}

	secret, payload, err := s.readSession(ctx, session.Key)
	if err != nil {
		return err
	}
	// The status guard below is only trustworthy when this read landed on
	// exactly the version BeginExchange wrote. A client backed by an informer
	// cache can still be serving the pre-exchange Secret here, which would
	// show Pending even though the exchange already happened; failing that
	// case closed with ErrNotPending would make a completed session
	// unfinishable forever. A version mismatch is retried by the caller, so it
	// returns ErrConflict rather than the terminal ErrNotPending.
	if secret.ResourceVersion != session.Version {
		return ErrConflict
	}
	// Section 6.4's state machine only allows Exchanging -> Completed/Failed.
	// Without this, a Pending session could be finished directly and never
	// pass through the single-use check BeginExchange performs.
	if SessionStatus(payload.Status) != StatusExchanging {
		return ErrNotPending
	}

	// A terminal session is deleted rather than rewritten with its outcome,
	// because nothing ever reads one: background retries look for the
	// delegation, not the session, and only an unexpired Pending session can
	// be reused (section 6.3). Keeping it until SweepExpiredSessions reached
	// it would only be one more Secret per authorization attempt.
	//
	// The delete is conditioned on the version the caller holds, so it is the
	// same compare-and-swap the terminal write used to be: a caller whose copy
	// has moved on gets ErrConflict and removes nothing.
	if err := s.client.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &session.Version}); err != nil {
		if apierrors.IsConflict(err) {
			return ErrConflict
		}
		if apierrors.IsNotFound(err) {
			// Removed between the read above and this delete, which only a
			// concurrent Finish or Delete can do. Either way this caller did
			// not end it.
			return ErrNotPending
		}
		return fmt.Errorf("delegation: finish session: %w", err)
	}
	session.Status = status
	session.Version = ""
	return nil
}

func (s *SecretSessionStore) Delete(ctx context.Context, key SessionKey) error {
	if err := validateSessionKey(key); err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: SessionSecretName(key), Namespace: s.namespace},
	}
	var opts []client.DeleteOption
	if key.Slot != "" {
		var err error
		secret, _, err = s.readSession(ctx, key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		opts = append(opts, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion})
	}
	if err := client.IgnoreNotFound(s.client.Delete(ctx, secret, opts...)); err != nil {
		return fmt.Errorf("delegation: delete session: %w", err)
	}
	return nil
}

// SweepExpiredSessions deletes session Secrets whose window has closed.
//
// Finish deletes every session that reaches it, so this is for the ones that
// never do. An authorization a user starts and abandons, closing the page or
// simply walking away, stays Pending forever, and one whose callback crashed
// between BeginExchange and Finish stays Exchanging; without this, the count
// of oauth-session Secrets would grow with every such attempt. A single sweep
// over expiresAt reclaims both, once their window has passed.
//
// The expiry is read from the plaintext annotation rather than decrypted from
// each payload, so sweeping needs no key and scales with the number of
// expired sessions rather than with decryption cost.
//
// This package does not schedule anything; a caller runs this periodically,
// the way a controller process already runs other periodic work.
func (s *SecretSessionStore) SweepExpiredSessions(ctx context.Context, now time.Time) (int, error) {
	var sessions corev1.SecretList
	if err := s.client.List(ctx, &sessions, client.InNamespace(s.namespace),
		client.MatchingLabels{LabelRecordKind: sessionRecordKind}); err != nil {
		return 0, fmt.Errorf("delegation: list sessions: %w", err)
	}

	deleted := 0
	for i := range sessions.Items {
		secret := &sessions.Items[i]
		raw, ok := secret.Annotations[expiresAtAnnotation]
		if !ok {
			// A session this package wrote always carries the annotation.
			// One without it is not ours to reclaim.
			continue
		}
		expiresAt, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			continue
		}
		if now.Before(expiresAt) {
			continue
		}
		if err := s.client.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion}); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				continue
			}
			return deleted, fmt.Errorf("delegation: delete expired session %s: %w", secret.Name, err)
		}
		deleted++
	}
	return deleted, nil
}

func (s *SecretSessionStore) readSession(ctx context.Context, key SessionKey) (*corev1.Secret, sessionPayload, error) {
	secret := &corev1.Secret{}
	name := client.ObjectKey{Namespace: s.namespace, Name: SessionSecretName(key)}
	if err := s.client.Get(ctx, name, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, sessionPayload{}, ErrNotFound
		}
		return nil, sessionPayload{}, fmt.Errorf("delegation: read session: %w", err)
	}

	var payload sessionPayload
	if err := s.open(secret.Data[payloadKey], &payload, sessionContext(key)...); err != nil {
		return nil, sessionPayload{}, err
	}
	if key.Slot != "" && key.StateDigest != "" && payload.StateDigest != key.StateDigest {
		return nil, sessionPayload{}, ErrNotFound
	}
	return secret, payload, nil
}

func sessionFrom(key SessionKey, version string, payload sessionPayload) *Session {
	if key.Slot != "" {
		key.StateDigest = payload.StateDigest
	}
	return &Session{
		Key:                key,
		Verifier:           payload.Verifier,
		AgentIdentity:      payload.AgentIdentity,
		SandboxUID:         payload.SandboxUID,
		UserIssuer:         payload.UserIssuer,
		UserSubject:        payload.UserSubject,
		CredentialProvider: payload.CredentialProvider,
		Scopes:             payload.Scopes,
		RedirectURI:        payload.RedirectURI,
		AgentIdentityUID:   payload.AgentIdentityUID,
		ProviderUID:        payload.ProviderUID,
		ProviderConfig:     payload.ProviderConfig,
		PrincipalID:        payload.PrincipalID,
		AuthorizationURL:   payload.AuthorizationURL,
		DirectCallback:     payload.DirectCallback,
		LaunchURL:          payload.LaunchURL,
		LaunchDigest:       payload.LaunchDigest,
		BrowserDigest:      payload.BrowserDigest,
		LoginNonce:         payload.LoginNonce,
		ParentLaunch:       payload.ParentLaunch,
		CreatedAt:          payload.CreatedAt,
		ExpiresAt:          payload.ExpiresAt,
		Status:             SessionStatus(payload.Status),
		Version:            version,
	}
}

func (s *SecretDelegationStore) Get(ctx context.Context, key DelegationKey) (*Delegation, error) {
	if err := validateDelegationKey(key); err != nil {
		return nil, err
	}
	secret := &corev1.Secret{}
	name := client.ObjectKey{Namespace: s.namespace, Name: DelegationSecretName(key)}
	if err := s.client.Get(ctx, name, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("delegation: read delegation: %w", err)
	}

	var payload delegationPayload
	if err := s.open(secret.Data[payloadKey], &payload, delegationContext(secret.Name)...); err != nil {
		return nil, err
	}
	return &Delegation{
		Key:                  key,
		AccessToken:          payload.AccessToken,
		RefreshToken:         payload.RefreshToken,
		ExternalAccountID:    payload.ExternalAccountID,
		AgentIdentityUID:     payload.AgentIdentityUID,
		ProviderUID:          payload.ProviderUID,
		ProviderConfig:       payload.ProviderConfig,
		TokenType:            payload.TokenType,
		Scopes:               payload.Scopes,
		AccessTokenExpiresAt: payload.AccessTokenExpiresAt,
		State:                DelegationState(payload.State),
		UpdatedAt:            payload.UpdatedAt,
		Version:              secret.ResourceVersion,
	}, nil
}

func (s *SecretDelegationStore) Put(ctx context.Context, record *Delegation) error {
	if err := validateDelegationKey(record.Key); err != nil {
		return err
	}
	payload := delegationPayload{
		AccessToken:          record.AccessToken,
		RefreshToken:         record.RefreshToken,
		ExternalAccountID:    record.ExternalAccountID,
		AgentIdentityUID:     record.AgentIdentityUID,
		ProviderUID:          record.ProviderUID,
		ProviderConfig:       record.ProviderConfig,
		TokenType:            record.TokenType,
		Scopes:               record.Scopes,
		AccessTokenExpiresAt: record.AccessTokenExpiresAt,
		State:                string(record.State),
		UpdatedAt:            record.UpdatedAt,
	}
	name := DelegationSecretName(record.Key)
	sealed, err := s.seal(payload, delegationContext(name)...)
	if err != nil {
		return err
	}

	var refreshedAt time.Time
	// Active credentials are written on exchange or refresh. Invalidation
	// also advances UpdatedAt, but must not report a successful refresh.
	if record.State == DelegationActive && record.AccessToken != "" {
		refreshedAt = record.UpdatedAt.UTC()
	}
	metadata, err := json.Marshal(struct {
		ExpiresAt   time.Time `json:"expiresAt,omitzero"`
		RefreshedAt time.Time `json:"refreshedAt,omitzero"`
		Scope       string    `json:"scope"`
		Grant       string    `json:"grant"`
	}{
		ExpiresAt:   record.AccessTokenExpiresAt.UTC(),
		RefreshedAt: refreshedAt,
		Scope:       strings.Join(record.Scopes, " "),
		Grant:       "UserFederation",
	})
	if err != nil {
		return fmt.Errorf("delegation: encode diagnostic metadata: %w", err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   s.namespace,
			Annotations: providerAnnotations(record.Key.Namespace, record.Key.CredentialProvider, record.ProviderUID),
			Labels: map[string]string{
				LabelRecordKind:           delegationRecordKind,
				LabelAgentIdentity:        safeLabelValue(record.Key.AgentIdentity),
				LabelCredentialProvider:   safeLabelValue(record.Key.CredentialProvider),
				userIDHashLabel:           delegationDigestLabel("delegation-user-v1", record.Key.UserIssuer, record.Key.UserSubject),
				workloadIdentityHashLabel: delegationDigestLabel("delegation-agent-v1", record.Key.Namespace, record.Key.AgentIdentity),
			},
		},
		Type: DelegationSecretType,
		Data: map[string][]byte{payloadKey: sealed, delegationMetadataKey: metadata},
	}

	if record.Version == "" {
		// A create, which fails if something is already there. A refresh that
		// forgot to carry its version must not silently clobber a delegation
		// another writer established in the meantime.
		if err := s.client.Create(ctx, secret); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return ErrConflict
			}
			return fmt.Errorf("delegation: create delegation: %w", err)
		}
		record.Version = secret.ResourceVersion
		return nil
	}

	secret.ResourceVersion = record.Version
	if err := s.client.Update(ctx, secret); err != nil {
		if apierrors.IsConflict(err) {
			return ErrConflict
		}
		if apierrors.IsNotFound(err) {
			return ErrNotFound
		}
		return fmt.Errorf("delegation: update delegation: %w", err)
	}
	record.Version = secret.ResourceVersion
	return nil
}

// ResealDelegations re-seals, under the keyring's active key, every delegation
// still sealed under another one, and returns how many it re-sealed.
//
// This is what lets a retired encryption key actually be dropped. A rotation
// makes the new key active at once, but a delegation is only sealed again
// when something writes it, and one whose user has not been back keeps
// needing the old key for as long as its refresh token lives. A sweep that
// returns no error has left nothing sealed under any other key, apart from
// records a replica still running the old keyring writes meanwhile.
//
// Each record is rewritten with compare-and-swap, so one that a refresh or a
// callback writes during the sweep is left to that writer, which seals under
// the active key too. A record that cannot be re-sealed, because it was
// sealed under a key this keyring no longer holds or does not open, is
// reported and the sweep carries on: one bad record must not keep the rest on
// a key that is being retired.
//
// Sessions are not swept. They live for minutes, so a rotation waits them out.
// Like SweepExpiredSessions, this package schedules nothing; a caller runs it
// after a rotation, and periodically.
func (s *SecretDelegationStore) ResealDelegations(ctx context.Context) (int, error) {
	var delegations corev1.SecretList
	if err := s.client.List(ctx, &delegations, client.InNamespace(s.namespace),
		client.MatchingLabels{LabelRecordKind: delegationRecordKind}); err != nil {
		return 0, fmt.Errorf("delegation: list delegations: %w", err)
	}

	resealed := 0
	var errs []error
	for i := range delegations.Items {
		if err := ctx.Err(); err != nil {
			return resealed, errors.Join(append(errs, err)...)
		}
		secret := delegations.Items[i].DeepCopy()
		payload, changed, err := s.keyring.Reseal(secret.Data[payloadKey], delegationContext(secret.Name)...)
		if err != nil {
			errs = append(errs, fmt.Errorf("delegation: re-seal %s: %w", secret.Name, err))
			continue
		}
		if !changed {
			continue
		}
		secret.Data[payloadKey] = payload
		if err := s.client.Update(ctx, secret); err != nil {
			// A conflict or a deletion means another writer got there first,
			// and whatever it wrote was sealed under the active key, or was a
			// withdrawal. Neither is this sweep's to undo.
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("delegation: write re-sealed %s: %w", secret.Name, err))
			continue
		}
		resealed++
	}
	return resealed, errors.Join(errs...)
}

func (s *SecretDelegationStore) Delete(ctx context.Context, key DelegationKey) error {
	if err := validateDelegationKey(key); err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: DelegationSecretName(key), Namespace: s.namespace},
	}
	if err := client.IgnoreNotFound(s.client.Delete(ctx, secret)); err != nil {
		return fmt.Errorf("delegation: delete delegation: %w", err)
	}
	return nil
}

// SweepOrphanedProviders 仅在调用方确认原 Provider UID 不存在后清理记录。
// 归属注解不含用户或 Token 数据；缺少归属信息的旧记录不会按哈希猜测后删除。
func (s *SecretSessionStore) SweepOrphanedProviders(ctx context.Context, orphaned func(context.Context, string, string, string) (bool, error)) (int, error) {
	return s.sweepOrphanedProviders(ctx, sessionRecordKind, SessionSecretType, orphaned)
}

// SweepOrphanedProviders 使用相同的 UID 和版本前置条件清理委托。
func (s *SecretDelegationStore) SweepOrphanedProviders(ctx context.Context, orphaned func(context.Context, string, string, string) (bool, error)) (int, error) {
	return s.sweepOrphanedProviders(ctx, delegationRecordKind, DelegationSecretType, orphaned)
}

func (s *secretStore) sweepOrphanedProviders(ctx context.Context, kind string, secretType corev1.SecretType, orphaned func(context.Context, string, string, string) (bool, error)) (int, error) {
	if orphaned == nil {
		return 0, errors.New("delegation: an ownership confirmation is required")
	}
	var records corev1.SecretList
	if err := s.client.List(ctx, &records, client.InNamespace(s.namespace), client.MatchingLabels{LabelRecordKind: kind}); err != nil {
		return 0, fmt.Errorf("delegation: list provider records: %w", err)
	}
	deleted := 0
	var errs []error
	for i := range records.Items {
		if err := ctx.Err(); err != nil {
			return deleted, errors.Join(append(errs, err)...)
		}
		secret := &records.Items[i]
		namespace, name, uid := secret.Annotations[providerNamespaceAnnotation], secret.Annotations[providerNameAnnotation], secret.Annotations[providerUIDAnnotation]
		if secret.Type != secretType || namespace == "" || name == "" || uid == "" || secret.UID == "" || secret.ResourceVersion == "" {
			continue
		}
		gone, err := orphaned(ctx, namespace, name, uid)
		if err != nil {
			errs = append(errs, fmt.Errorf("delegation: confirm record owner: %w", err))
			continue
		}
		if !gone {
			continue
		}
		if err := s.client.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion}); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("delegation: delete orphan record: %w", err))
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

func (s *secretStore) seal(payload any, context ...string) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		// Deliberately not wrapped with the payload: an encoding error message
		// carrying a refresh token would defeat the point of sealing it.
		return nil, fmt.Errorf("delegation: encode record")
	}
	sealed, err := s.keyring.Seal(encoded, context...)
	if err != nil {
		return nil, fmt.Errorf("delegation: seal record: %w", err)
	}
	return sealed, nil
}

func (s *secretStore) open(sealed []byte, into any, context ...string) error {
	if len(sealed) == 0 {
		return fmt.Errorf("delegation: record has no %q", payloadKey)
	}
	plaintext, err := s.keyring.Open(sealed, context...)
	if err != nil {
		// aead already refuses to say whether the key, the ciphertext or the
		// address was wrong, and that is preserved here.
		return fmt.Errorf("delegation: open record: %w", err)
	}
	if err := json.Unmarshal(plaintext, into); err != nil {
		return fmt.Errorf("delegation: decode record")
	}
	return nil
}

func validateSessionKey(key SessionKey) error {
	if key.Namespace == "" {
		return fmt.Errorf("delegation: session namespace must not be empty")
	}
	if key.StateDigest == "" {
		// An empty digest would name the same Secret for every session in a
		// namespace, so the first callback would find somebody else's.
		return fmt.Errorf("delegation: session state digest must not be empty")
	}
	return nil
}

func validateDelegationKey(key DelegationKey) error {
	switch {
	case key.Namespace == "":
		return fmt.Errorf("delegation: namespace must not be empty")
	case key.UserIssuer == "":
		return fmt.Errorf("delegation: user issuer must not be empty")
	case key.UserSubject == "":
		return fmt.Errorf("delegation: user subject must not be empty")
	case key.AgentIdentity == "":
		return fmt.Errorf("delegation: agent identity must not be empty")
	case key.CredentialProvider == "":
		return fmt.Errorf("delegation: credential provider must not be empty")
	}
	return nil
}

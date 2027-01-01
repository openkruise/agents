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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/pkg/identity/authzcode"
)

func opaqueDigestLabel(digest string) string {
	sum := sha256.Sum256([]byte(digest))
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
}

// AcquirePending reuses the active authorization attempt for the same principal,
// provider and scopes. Only an expired attempt may be replaced.
func (s *SecretSessionStore) AcquirePending(ctx context.Context, candidate Session, now time.Time) (*Session, error) {
	if err := validateDelegationKey(DelegationKey{
		Namespace: candidate.Key.Namespace, UserIssuer: candidate.UserIssuer, UserSubject: candidate.UserSubject,
		AgentIdentity: candidate.AgentIdentity, CredentialProvider: candidate.CredentialProvider,
	}); err != nil {
		return nil, err
	}
	if candidate.Verifier == "" || candidate.AuthorizationURL == "" ||
		(!candidate.DirectCallback && (candidate.LaunchDigest == "" || candidate.LaunchURL == "")) ||
		(candidate.DirectCallback && (candidate.LaunchDigest != "" || candidate.LaunchURL != "")) ||
		candidate.AgentIdentityUID == "" || candidate.ProviderUID == "" || candidate.ProviderConfig == "" ||
		candidate.PrincipalID == "" ||
		candidate.RedirectURI == "" || !candidate.ExpiresAt.After(now) {
		return nil, fmt.Errorf("delegation: incomplete pending session")
	}
	candidate.Scopes = slices.Clone(candidate.Scopes)
	slices.Sort(candidate.Scopes)
	candidate.Scopes = slices.Compact(candidate.Scopes)
	// Keep the same slot for an existing Principal Token carrying a legacy Sandbox UID.
	parts := []string{"pending-slot-v2", candidate.Key.Namespace, candidate.UserIssuer, candidate.UserSubject,
		candidate.PrincipalID, candidate.AgentIdentity, candidate.SandboxUID, candidate.CredentialProvider}
	if candidate.DirectCallback {
		// Do not reuse links issued under the previous callback contract.
		parts[0] = "pending-slot-v4"
	}
	candidate.Key.Slot = digestOf(append(parts, candidate.Scopes...)...)
	if err := validateSessionKey(candidate.Key); err != nil {
		return nil, err
	}
	candidate.BrowserDigest = ""

	var result *Session
	backoff := wait.Backoff{Duration: 25 * time.Millisecond, Factor: 2, Jitter: 0.2, Steps: 6}
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		lookup := SessionKey{Namespace: candidate.Key.Namespace, Slot: candidate.Key.Slot}
		secret, payload, err := s.readSession(ctx, lookup)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		}
		var version string
		var uid types.UID
		if secret != nil {
			current := sessionFrom(lookup, secret.ResourceVersion, payload)
			if !current.Expired(now) {
				if current.AgentIdentityUID != candidate.AgentIdentityUID || current.ProviderUID != candidate.ProviderUID ||
					current.ProviderConfig != candidate.ProviderConfig || current.RedirectURI != candidate.RedirectURI {
					return false, ErrConflict
				}
				if current.Status != StatusPending && current.Status != StatusExchanging {
					return false, ErrNotPending
				}
				result = current
				return true, nil
			}
			version, uid = secret.ResourceVersion, secret.UID
		}
		if err := s.writeSession(ctx, &candidate, version, uid); err != nil {
			if errors.Is(err, ErrConflict) {
				return false, nil
			}
			return false, err
		}
		result = &candidate
		return true, nil
	})
	if wait.Interrupted(err) && ctx.Err() == nil {
		return nil, ErrConflict
	}
	return result, err
}

// FindPendingByLaunch uses metadata only as an index; the sealed record must
// independently match the proof before returning the session.
func (s *SecretSessionStore) FindPendingByLaunch(ctx context.Context, proof authzcode.State, now time.Time) (*Session, error) {
	if proof == "" {
		return nil, ErrNotFound
	}
	var candidates corev1.SecretList
	if err := s.client.List(ctx, &candidates, client.InNamespace(s.namespace), client.MatchingLabels{
		LabelRecordKind: sessionRecordKind, launchDigestLabel: opaqueDigestLabel(string(proof.Digest())),
	}); err != nil {
		return nil, fmt.Errorf("delegation: list sessions by launch digest: %w", err)
	}
	if len(candidates.Items) != 1 {
		return nil, ErrNotFound
	}
	item := &candidates.Items[0]
	slot, ok := strings.CutPrefix(item.Name, pendingNamePrefix)
	key := SessionKey{Namespace: item.Labels[LabelSessionNamespace], Slot: slot}
	if !ok || slot == "" || key.Namespace == "" {
		return nil, ErrNotFound
	}
	secret, payload, err := s.readSession(ctx, key)
	if err != nil {
		return nil, err
	}
	if !authzcode.StateDigest(payload.LaunchDigest).Matches(proof) {
		return nil, ErrNotFound
	}
	if !now.Before(payload.ExpiresAt) {
		return nil, ErrExpired
	}
	if SessionStatus(payload.Status) != StatusPending {
		return nil, ErrNotPending
	}
	return sessionFrom(key, secret.ResourceVersion, payload), nil
}

// BindBrowser is called only after verifying the browser's OIDC user. Once set,
// a different browser proof cannot replace the binding on this attempt.
func (s *SecretSessionStore) BindBrowser(ctx context.Context, key SessionKey, version string, proof authzcode.State, now time.Time) (*Session, error) {
	if err := validateSessionKey(key); err != nil {
		return nil, err
	}
	if key.Slot == "" || version == "" || proof == "" {
		return nil, ErrNotPending
	}
	secret, payload, err := s.readSession(ctx, key)
	if err != nil {
		return nil, err
	}
	if !now.Before(payload.ExpiresAt) {
		return nil, ErrExpired
	}
	if SessionStatus(payload.Status) != StatusPending {
		return nil, ErrNotPending
	}
	if payload.BrowserDigest != "" {
		if !authzcode.StateDigest(payload.BrowserDigest).Matches(proof) {
			return nil, ErrNotPending
		}
		return sessionFrom(key, secret.ResourceVersion, payload), nil
	}
	if secret.ResourceVersion != version {
		return nil, ErrConflict
	}
	payload.BrowserDigest = string(proof.Digest())
	sealed, err := s.seal(payload, sessionContext(key)...)
	if err != nil {
		return nil, err
	}
	secret.Data[payloadKey] = sealed
	if err := s.client.Update(ctx, secret); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return nil, ErrConflict
		}
		return nil, fmt.Errorf("delegation: bind browser: %w", err)
	}
	return sessionFrom(key, secret.ResourceVersion, payload), nil
}

// BeginBoundExchange claims a stable pending attempt once for its bound browser.
func (s *SecretSessionStore) BeginBoundExchange(ctx context.Context, key SessionKey, version string, proof authzcode.State, now time.Time) (*Session, error) {
	if key.Slot == "" || version == "" || proof == "" {
		return nil, ErrNotPending
	}
	return s.beginExchange(ctx, key, now, version, string(proof))
}

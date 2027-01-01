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
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

func opaqueDigestLabel(digest string) string {
	sum := sha256.Sum256([]byte(digest))
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
}

// AcquirePending reuses the active authorization attempt for the same principal,
// provider and scopes. Only an expired attempt may be replaced. The principal ID
// and Sandbox UID are used to select the slot, not stored with the session.
func (s *SecretSessionStore) AcquirePending(ctx context.Context, candidate Session, principalID, sandboxUID string, now time.Time) (*Session, error) {
	if err := validateDelegationKey(DelegationKey{
		Namespace: candidate.Key.Namespace, UserIssuer: candidate.UserIssuer, UserSubject: candidate.UserSubject,
		AgentIdentity: candidate.AgentIdentity, CredentialProvider: candidate.CredentialProvider,
	}); err != nil {
		return nil, err
	}
	if candidate.Verifier == "" || candidate.AuthorizationURL == "" ||
		candidate.AgentIdentityUID == "" || candidate.ProviderUID == "" || candidate.ProviderConfigFingerprint == "" ||
		principalID == "" || candidate.RedirectURI == "" || !candidate.ExpiresAt.After(now) {
		return nil, fmt.Errorf("delegation: incomplete pending session")
	}
	candidate.Scopes = slices.Clone(candidate.Scopes)
	slices.Sort(candidate.Scopes)
	candidate.Scopes = slices.Compact(candidate.Scopes)
	// A new slot domain keeps earlier session formats out of the reuse path.
	parts := []string{"pending-slot-v5", candidate.Key.Namespace, candidate.UserIssuer, candidate.UserSubject,
		principalID, candidate.AgentIdentity, sandboxUID, candidate.CredentialProvider}
	candidate.Key.Slot = digestOf(append(parts, candidate.Scopes...)...)
	if err := validateSessionKey(candidate.Key); err != nil {
		return nil, err
	}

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
					current.ProviderConfigFingerprint != candidate.ProviderConfigFingerprint || current.RedirectURI != candidate.RedirectURI {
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

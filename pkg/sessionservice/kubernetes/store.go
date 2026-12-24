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

// Package kubernetes implements informer-backed SessionService observations and
// conditional binding writes using Sandbox annotations.
package kubernetes

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agents "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	session "github.com/openkruise/agents/pkg/sessionservice"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

// SessionServiceUIDIndex identifies SessionServices within the Gateway cache scope.
const SessionServiceUIDIndex = "metadata.uid"

// Store reads member bindings from the informer cache and uses the
// shared RV expectations to detect observations older than local writes. Local
// write watermarks also protect a captured List after asynchronous cache
// observation clears a shared expectation. The mutex serializes binding writes and reads
// while a conditional write is in flight and protects the watermarks.
type Store struct {
	client       client.Client
	healthy      func() bool
	sessionLock  chan struct{}
	memberWrites map[types.UID]servingMemberWrite
}

// A watermark belongs to one SessionService membership and retains no Sandbox object.
// Like shared expectations, its timeout starts at the first stale observation.
type servingMemberWrite struct {
	sessionServiceUID string
	version           string
	firstUnsatisfied  time.Time
}

// NewStore uses the process's cached client and informer health signal.
func NewStore(c client.Client, healthy func() bool) *Store {
	return &Store{client: c, healthy: healthy, sessionLock: make(chan struct{}, 1)}
}

// A single permit preserves the full read/write critical section while letting
// callers stop waiting for an unrelated member operation that holds the lock.
func (s *Store) lockSessions(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case s.sessionLock <- struct{}{}:
		return nil
	}
}

func (s *Store) unlockSessions() { <-s.sessionLock }

// ForgetSessionService releases local write watermarks after a parent leaves
// the informer. Sharing the write lock lets any in-flight PATCH finish before
// cleanup, so its response cannot recreate a watermark after cleanup returns.
func (s *Store) ForgetSessionService(ctx context.Context, uid string) error {
	if err := s.lockSessions(ctx); err != nil {
		return err
	}
	defer s.unlockSessions()
	for memberUID, write := range s.memberWrites {
		if write.sessionServiceUID == uid {
			delete(s.memberWrites, memberUID)
		}
	}
	return nil
}

func (s *Store) ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.healthy == nil || !s.healthy() {
		return session.ErrSessionServiceUnavailable
	}
	return nil
}

func servingValue(parent *agents.SessionService) session.SessionService {
	maxSessions := sessionbinding.MaxRecords
	if limit := parent.Spec.SessionPolicy.MaxSessionsPerSandbox; limit != nil {
		maxSessions = int(*limit)
	}
	value := session.SessionService{
		Namespace:           parent.Namespace,
		Name:                parent.Name,
		UID:                 string(parent.UID),
		Version:             parent.ResourceVersion,
		Ports:               append([]int32(nil), parent.Spec.Ports...),
		Deleting:            !parent.DeletionTimestamp.IsZero(),
		Affinity:            parent.Spec.SessionPolicy.Affinity,
		MaxSessions:         maxSessions,
		ExpireAfterCreation: parent.Spec.SessionPolicy.ExpireAfterCreation,
	}
	token := parent.Annotations[sessionbinding.AccessTokenAnnotation]
	if sessionbinding.ValidAccessToken(token) {
		value.AccessTokenHash = sha256.Sum256([]byte(token))
	}
	return value
}

func (s *Store) GetSessionService(ctx context.Context, namespace, name string) (session.SessionService, error) {
	if err := s.ready(ctx); err != nil {
		return session.SessionService{}, err
	}
	var parent agents.SessionService
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &parent); err != nil {
		if apierrors.IsNotFound(err) {
			return session.SessionService{}, session.ErrSessionServiceNotFound
		}
		return session.SessionService{}, fmt.Errorf("lookup SessionService: %w", err)
	}
	return servingValue(&parent), nil
}

func (s *Store) GetSessionServiceByUID(ctx context.Context, uid string) (session.SessionService, error) {
	if err := s.ready(ctx); err != nil {
		return session.SessionService{}, err
	}
	var list agents.SessionServiceList
	if err := s.client.List(ctx, &list, client.MatchingFields{SessionServiceUIDIndex: uid}); err != nil {
		return session.SessionService{}, fmt.Errorf("%w: lookup SessionService UID: %v", session.ErrSessionServiceUnavailable, err)
	}
	if len(list.Items) == 0 {
		return session.SessionService{}, session.ErrSessionServiceNotFound
	}
	if len(list.Items) != 1 || string(list.Items[0].UID) != uid {
		return session.SessionService{}, fmt.Errorf("%w: ambiguous SessionService UID lookup", session.ErrSessionServiceUnavailable)
	}
	return servingValue(&list.Items[0]), nil
}

// GetMemberRuntimeToken reads credentials only for the same eligible member that was allocated.
func (s *Store) GetMemberRuntimeToken(ctx context.Context, parent session.SessionService, route sandboxroute.Route, allowLegacyEnvd bool) (string, error) {
	current, err := s.GetSessionService(ctx, parent.Namespace, parent.Name)
	if err != nil {
		return "", err
	}
	if current.UID != parent.UID {
		return "", session.ErrSessionServiceNotFound
	}
	if current.Deleting || (!allowLegacyEnvd && current.AccessTokenHash != parent.AccessTokenHash) {
		return "", session.ErrSessionServiceUnavailable
	}
	var box agents.Sandbox
	key := client.ObjectKey{Namespace: route.Namespace, Name: route.Name}
	if err := s.client.Get(ctx, key, &box); err != nil {
		if apierrors.IsNotFound(err) {
			return "", &session.Error{Reason: "BoundSandboxUnavailable", Cause: err}
		}
		return "", fmt.Errorf("lookup bound Sandbox: %w", err)
	}
	state, _ := utils.GetSandboxState(&box)
	if route.UID == "" || box.UID != route.UID || box.Name != route.Name || box.Namespace != route.Namespace || !ownedMember(current, &box) ||
		sandboxid.Resolve(&box) != route.ID || route.IP == "" || box.Status.PodInfo.PodIP != route.IP ||
		state != sandboxstate.Running {
		return "", &session.Error{Reason: "BoundSandboxUnavailable"}
	}
	if allowLegacyEnvd {
		return sandboxobservation.AccessToken(&box), nil
	}
	return box.Annotations[agents.AnnotationRuntimeAccessToken], nil
}

func ownedMember(parent session.SessionService, box *agents.Sandbox) bool {
	owner := metav1.GetControllerOf(box)
	return box.Namespace == parent.Namespace && box.Labels[sessionbinding.SessionServiceUIDLabel] == parent.UID &&
		owner != nil && string(owner.UID) == parent.UID && owner.Name == parent.Name &&
		owner.Kind == "SessionService" && owner.APIVersion == agents.GroupVersion.String()
}

// membersForParent reads members of an already validated parent snapshot.
func (s *Store) membersForParent(ctx context.Context, parent *agents.SessionService) ([]*agents.Sandbox, error) {
	serving := servingValue(parent)
	var list agents.SandboxList
	if err := s.client.List(ctx, &list, client.InNamespace(serving.Namespace), client.MatchingLabels{sessionbinding.SessionServiceUIDLabel: serving.UID}); err != nil {
		return nil, err
	}
	out := make([]*agents.Sandbox, 0, len(list.Items))
	currentUIDs := make(map[types.UID]struct{}, len(list.Items))
	for i := range list.Items {
		box := &list.Items[i]
		if !ownedMember(serving, box) {
			continue
		}
		out = append(out, box)
		currentUIDs[box.UID] = struct{}{}
	}
	for uid, write := range s.memberWrites {
		_, current := currentUIDs[uid]
		if (write.sessionServiceUID == serving.UID && !current) || (!write.firstUnsatisfied.IsZero() && time.Since(write.firstUnsatisfied) > expectations.ExpectationTimeout) {
			delete(s.memberWrites, uid)
		}
	}
	for _, box := range out {
		sharedSatisfied := expectations.ResourceVersionExpectationSatisfied(box)
		if write, exists := s.memberWrites[box.UID]; exists {
			if !expectations.IsResourceVersionNewerOrEqual(write.version, box.ResourceVersion) {
				if write.firstUnsatisfied.IsZero() {
					write.firstUnsatisfied = time.Now()
					s.memberWrites[box.UID] = write
				}
				return nil, fmt.Errorf("%w: waiting for fresh member %s", session.ErrSessionServiceUnavailable, box.Name)
			}
			// Reads and writes hold the session lock across List and this check. Once this
			// backend accepts a fresh snapshot, it has no older request still
			// awaiting validation. Revisit this if the lock scope changes.
			delete(s.memberWrites, box.UID)
		}
		// Skipping a stale member would silently omit its other durable bindings.
		// Reject the entire snapshot until the shared expectation is satisfied.
		if !sharedSatisfied {
			return nil, fmt.Errorf("%w: waiting for fresh member %s", session.ErrSessionServiceUnavailable, box.Name)
		}
	}
	return out, nil
}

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

// Package sessionservice routes SessionService traffic through the local Session allocator.
package sessionservice

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	"github.com/google/uuid"

	"github.com/openkruise/agents/pkg/sandboxroute"
	session "github.com/openkruise/agents/pkg/sessionservice"
	"github.com/openkruise/agents/pkg/sessionservice/allocator"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
)

const SessionHeader = "x-kruise-agent-session-id"

// ParseAuthority identifies svc-<port>-<SessionService UID>.<domain> authorities.
// The first DNS label's "svc-" prefix is reserved for SessionService routing,
// even when the remaining authority is malformed. Other prefixes retain E2B handling.
// TODO: Pass the configured domain to the Gateway Deployment through a flag or
// environment variable and classify authorities by their full suffix. Prefix-only
// classification cannot distinguish an E2B authority with the same hostname shape.
// With the domain configured, require exactly svc-<port>-<uid> before that suffix;
// explicit Sandbox headers must continue to retain E2B handling in the filter.
func ParseAuthority(authority string) (uid string, port int, matched bool, err error) {
	host := strings.ToLower(authority)
	// Classify before transport-port validation so malformed SessionService ports
	// fail locally without claiming unrelated E2B authorities.
	hostname, _, _ := strings.Cut(host, ":")
	labels := strings.Split(strings.TrimSuffix(hostname, "."), ".")
	if !strings.HasPrefix(labels[0], "svc-") {
		return "", 0, false, nil
	}
	invalid := func() (string, int, bool, error) {
		return "", 0, true, errInvalidAuthority
	}
	if strings.Contains(host, ":") {
		parsed, transportPort, splitErr := net.SplitHostPort(host)
		p, portErr := strconv.Atoi(transportPort)
		if splitErr != nil || portErr != nil || p < 1 || p > 65535 {
			return invalid()
		}
		host = parsed
	}
	host = strings.TrimSuffix(host, ".")
	labels = strings.Split(host, ".")
	if len(host) > 253 || len(labels) < 2 {
		return invalid()
	}
	portText, uid, ok := strings.Cut(strings.TrimPrefix(labels[0], "svc-"), "-")
	parsedUID, uidErr := uuid.Parse(uid)
	if !ok || len(labels[0]) > 63 || len(uid) != 36 || uidErr != nil || parsedUID.String() != uid {
		return invalid()
	}
	for _, label := range labels[1:] {
		if len(utilvalidation.IsDNS1123Label(label)) > 0 {
			return invalid()
		}
	}
	for _, ch := range portText {
		if ch < '0' || ch > '9' {
			return invalid()
		}
	}
	port, err = strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return invalid()
	}
	return uid, port, true, nil
}

type servingStore interface {
	session.Store
	GetMemberRuntimeToken(context.Context, session.SessionService, sandboxroute.Route, bool) (string, error)
}

type servingResources struct {
	servingStore servingStore
	allocator    *allocator.Allocator
}

// Service is assembled once per Gateway. It owns no network transport to Manager.
type Service struct {
	resources    atomic.Pointer[servingResources]
	newSessionID func() (string, error)
}

// NewService creates the local SessionService routing service.
func NewService() *Service {
	return &Service{newSessionID: randomSessionID}
}

func randomSessionID() (string, error) {
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(entropy[:]), nil
}

// Configure installs the Store once at the Gateway composition boundary.
func (s *Service) Configure(store servingStore) error {
	if store == nil {
		return errNilStore
	}
	if !s.resources.CompareAndSwap(nil, &servingResources{servingStore: store, allocator: allocator.New(store)}) {
		return errAlreadyConfigured
	}
	return nil
}

// Stop prevents new admissions from acquiring the configured resources.
func (s *Service) Stop() { s.resources.Store(nil) }

// Result contains a route and the Session identity confirmed by the allocator.
type Result struct {
	sandboxroute.Route
	SessionID string
	// RuntimeToken is the selected member's credential for upstream forwarding only.
	RuntimeToken string `json:"-"`
}

// Request carries one stream's routing inputs. EnableAuth comes exclusively
// from Gateway configuration, independent of the credentials sent by a caller.
type Request struct {
	UID                string
	Port               int
	SessionID          string
	DuplicateSessionID bool
	EnableAuth         bool
	AccessToken        string `json:"-"`
}

func (req Request) ValidSession() bool {
	return !req.DuplicateSessionID && (req.SessionID == "" || sessionbinding.ValidSessionID(req.SessionID))
}

// ResolveRoute repeats authentication if policy changes before a binding write.
func (s *Service) ResolveRoute(ctx context.Context, req Request) (Result, error) {
	if req.Port < 1 || req.Port > 65535 {
		return Result{}, ErrInvalidRequest
	}
	resources := s.resources.Load()
	if resources == nil {
		return Result{}, ErrSessionManagerUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sessionID := req.SessionID
	creating := sessionID == ""
	for {
		if err := ctx.Err(); err != nil {
			return Result{}, ErrSessionManagerUnavailable
		}
		parent, err := resolveSessionService(ctx, resources.servingStore, req)
		if err != nil {
			return Result{}, err
		}
		if !req.ValidSession() {
			return Result{}, ErrInvalidSessionID
		}
		if creating && sessionID == "" {
			var generationErr error
			sessionID, generationErr = s.newSessionID()
			if generationErr != nil {
				return Result{}, ErrSessionManagerUnavailable
			}
		}
		route, err := allocateSession(ctx, resources.allocator, parent, sessionID, creating, req)
		if errors.Is(err, session.ErrPolicyChanged) {
			timer := time.NewTimer(20 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return Result{}, ErrSessionManagerUnavailable
			case <-timer.C:
			}
			continue
		}
		if err != nil {
			return Result{}, err
		}
		if net.ParseIP(route.IP) == nil {
			if req.EnableAuth {
				return Result{}, ErrBoundSandboxUnavailable
			}
			return Result{}, ErrSessionManagerUnavailable
		}
		result := Result{Route: route, SessionID: sessionID}
		if req.EnableAuth || req.Port == utils.RuntimePort {
			allowLegacyEnvd := !req.EnableAuth && req.Port == utils.RuntimePort
			result.RuntimeToken, err = resources.servingStore.GetMemberRuntimeToken(ctx, parent, route, allowLegacyEnvd)
			if err != nil {
				mapped := mapAllocationError(err)
				if mapped == ErrSessionManagerUnavailable {
					klog.FromContext(ctx).Error(err, "SessionService member credential lookup failed", "namespace", parent.Namespace, "sessionService", parent.Name)
				}
				return Result{}, mapped
			}
			if req.EnableAuth && !req.validMemberToken(result.RuntimeToken) {
				return Result{}, ErrBoundSandboxUnavailable
			}
		}
		return result, nil
	}
}

// resolveSessionService authenticates before disclosing the service's ports.
// Keep a failed cache lookup distinguishable from a confirmed missing UID.
func resolveSessionService(ctx context.Context, store session.Store, req Request) (session.SessionService, error) {
	parent, err := store.GetSessionServiceByUID(ctx, req.UID)
	if err != nil {
		if req.EnableAuth && errors.Is(err, session.ErrSessionServiceNotFound) {
			return session.SessionService{}, ErrUnauthorized
		}
		return session.SessionService{}, mapAllocationError(err)
	}
	if req.EnableAuth {
		if parent.Deleting {
			return session.SessionService{}, ErrUnauthorized
		}
		log := klog.FromContext(ctx).WithValues("namespace", parent.Namespace, "sessionService", parent.Name, "port", req.Port)
		if parent.AccessTokenHash == [sha256.Size]byte{} {
			log.Error(nil, "SessionService access token is missing or malformed")
			return session.SessionService{}, ErrUnauthorized
		}
		digest := sha256.Sum256([]byte(req.AccessToken))
		if subtle.ConstantTimeCompare(digest[:], parent.AccessTokenHash[:]) != 1 {
			log.V(logs.DebugLogLevel).Info("SessionService access token mismatch")
			return session.SessionService{}, ErrUnauthorized
		}
	} else {
		if parent.Deleting {
			return session.SessionService{}, ErrSessionManagerUnavailable
		}
		// No service credential participated in admission. Issuance and rotation
		// must not invalidate this request while the allocator confirms a write.
		parent.AccessTokenHash = [sha256.Size]byte{}
	}
	for _, p := range parent.Ports {
		if int(p) == req.Port {
			return parent, nil
		}
	}
	return session.SessionService{}, ErrPortNotAllowed
}

func (req Request) validMemberToken(token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(req.AccessToken)) != 1
}

func allocateSession(ctx context.Context, sessionAllocator *allocator.Allocator, parent session.SessionService, sessionID string, creating bool, req Request) (sandboxroute.Route, error) {
	var route sandboxroute.Route
	var err error
	if creating {
		// A failed first request cannot return its Session ID. Avoid consuming
		// capacity on members already known to lack a usable credential.
		// Existing bindings, including BestEffort migrations, belong to the
		// controller, which cannot see this Gateway's enable-auth setting.
		// Upgrade all members before enabling auth. If a migration lands on a
		// legacy member, fail closed above instead of creating a second binding.
		var eligible func(sandboxroute.Route) bool
		if req.EnableAuth {
			eligible = func(route sandboxroute.Route) bool {
				return req.validMemberToken(route.AccessToken) && net.ParseIP(route.IP) != nil
			}
		}
		route, err = sessionAllocator.CreateWithRouteFilter(ctx, parent, sessionID, eligible)
	} else {
		route, err = sessionAllocator.Resolve(ctx, parent, sessionID)
	}
	// Only a policy change before mutation may restart admission. After a write,
	// the allocator wraps the cause in a completed failure to retain target pinning.
	var failure *session.Error
	if ctx.Err() == nil && errors.Is(err, session.ErrPolicyChanged) && !errors.As(err, &failure) {
		return sandboxroute.Route{}, session.ErrPolicyChanged
	}
	if err != nil {
		klog.FromContext(ctx).Error(err, "SessionService allocation failed", "namespace", parent.Namespace, "sessionService", parent.Name, "sessionID", sessionID)
		return sandboxroute.Route{}, mapAllocationError(err)
	}
	if ctx.Err() != nil {
		return sandboxroute.Route{}, ErrSessionManagerUnavailable
	}
	return route, nil
}

func mapAllocationError(err error) *Error {
	if errors.Is(err, session.ErrSessionServiceNotFound) {
		return ErrSessionServiceNotFound
	}
	if errors.Is(err, session.ErrSessionNotFound) {
		return ErrSessionNotFound
	}
	if errors.Is(err, session.ErrInvalidSession) {
		return ErrInvalidSessionID
	}
	var domain *session.Error
	if errors.As(err, &domain) {
		switch domain.Reason {
		case ErrNoHealthySandbox.Reason:
			return ErrNoHealthySandbox
		case ErrSessionCapacityExhausted.Reason:
			return ErrSessionCapacityExhausted
		case ErrBoundSandboxUnavailable.Reason:
			return ErrBoundSandboxUnavailable
		case ErrSessionBindingConflict.Reason:
			return ErrSessionBindingConflict
		case ErrSessionRebinding.Reason:
			return ErrSessionRebinding
		}
	}
	return ErrSessionManagerUnavailable
}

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

// Package externalhook defines the neutral contract for gating sandbox
// operations on an external webhook's synchronous approval. The community
// build ships only the interface, the registration hook and the call-site
// entry point; the concrete implementation (configuration parsing, service
// discovery, HTTP transport, authentication) is provided by the distribution
// and registered at startup via Register.
package externalhook

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/openkruise/agents/api/v1alpha1"
)

// ErrMisconfigured reports a permanent configuration problem: an armed
// sandbox has no approver registered, or the registered approver rejected
// the configuration. Callers treat it as terminal instead of retrying.
var ErrMisconfigured = errors.New("external webhook approver is not configured")

// ErrRejected reports an explicit, definitive refusal from the external
// webhook (for example an approval response with approved=false). Claims
// complete terminally with ExternalWebhookRejected; sandbox initialization
// marks RuntimeInitialized=False with ExternalWebhookRejected and stops
// retrying until the sandbox is recreated or reset.
var ErrRejected = errors.New("external webhook rejected the request")

// ErrInvalidMetadata reports sandbox metadata rejected by the registered
// MetadataValidator (for example oversized network parameters). Claims
// complete terminally with ExternalWebhookInvalidMetadata rather than being
// classified as platform misconfiguration. Sandbox initialization marks
// RuntimeInitialized=False with ExternalWebhookInvalidMetadata and stops
// retrying until the sandbox is recreated or a resume resets the condition.
var ErrInvalidMetadata = errors.New("external webhook metadata is invalid")

// Distribution-supplied approvers typically discover self-hosted webhook
// Services and their backing Pods through Kubernetes Endpoints and
// EndpointSlices. The generated controller ClusterRole therefore grants read
// access to both even though the community build ships no concrete Approver.
// +kubebuilder:rbac:groups=core,resources=endpoints,verbs=get;list;watch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch

// Approver is the external webhook implementation supplied by the
// distribution. Approve blocks until the external system decides and returns
// nil only when the operation is approved; any error blocks the gated step.
// The sandbox object is passed whole so a vendor-specific implementation can
// read whatever fields it needs (annotations, labels, spec, ...).
type Approver interface {
	Approve(ctx context.Context, sandbox *v1alpha1.Sandbox) error
}

// Reservist is an optional interface an Approver may implement to reserve
// capacity before a claim modifies and locks a pool sandbox. Reserve returns a
// context carrying the reservation to Approve and a release function the
// caller must invoke when the claim attempt ends. Returning an error means no
// sandbox was locked and the caller may retry safely.
type Reservist interface {
	Reserve(ctx context.Context) (context.Context, func(), error)
}

var (
	approverMu sync.RWMutex
	approver   Approver

	metadataValidatorMu sync.RWMutex
	metadataValidator   MetadataValidator
)

// MetadataValidator validates distribution-specific sandbox metadata (for
// example bounded network parameters) before a claim locks a pool instance.
// It is optional: the community build registers none.
type MetadataValidator func(annotations, labels map[string]string) error

// RegisterMetadataValidator installs the process-wide metadata validator.
func RegisterMetadataValidator(v MetadataValidator) {
	metadataValidatorMu.Lock()
	metadataValidator = v
	metadataValidatorMu.Unlock()
}

// HasMetadataValidator reports whether a metadata validator is registered.
func HasMetadataValidator() bool {
	metadataValidatorMu.RLock()
	defer metadataValidatorMu.RUnlock()
	return metadataValidator != nil
}

// ValidateMetadata runs the registered metadata validator, if any.
func ValidateMetadata(annotations, labels map[string]string) error {
	metadataValidatorMu.RLock()
	v := metadataValidator
	metadataValidatorMu.RUnlock()
	if v == nil {
		return nil
	}
	return v(annotations, labels)
}

// Reserve calls the registered Approver's Reserve method when it implements
// Reservist. Without a reservist it returns ctx unchanged with a no-op release.
func Reserve(ctx context.Context) (context.Context, func(), error) {
	approverMu.RLock()
	a := approver
	approverMu.RUnlock()
	if r, ok := a.(Reservist); ok {
		return r.Reserve(ctx)
	}
	return ctx, func() {}, nil
}

// Register installs the process-wide approver implementation.
func Register(a Approver) {
	approverMu.Lock()
	approver = a
	approverMu.Unlock()
}

// HasApprover reports whether an approver implementation is registered.
func HasApprover() bool {
	approverMu.RLock()
	defer approverMu.RUnlock()
	return approver != nil
}

// Enabled reports whether the sandbox arms the external webhook: the
// external-sandbox-webhook trigger is "true" on annotations or labels.
func Enabled(annotations, labels map[string]string) bool {
	return strings.EqualFold(annotations[v1alpha1.AnnotationExternalSandboxWebhook], "true") ||
		strings.EqualFold(labels[v1alpha1.AnnotationExternalSandboxWebhook], "true")
}

// WaitForApproval is the single call-site entry point: sandboxes without the
// trigger skip the gate; an armed sandbox with no registered approver fails
// closed with ErrMisconfigured; otherwise the registered approver is invoked
// synchronously.
func WaitForApproval(ctx context.Context, sbx *v1alpha1.Sandbox) error {
	if !Enabled(sbx.Annotations, sbx.Labels) {
		return nil
	}
	approverMu.RLock()
	a := approver
	approverMu.RUnlock()
	if a == nil {
		return fmt.Errorf("%w: sandbox %s/%s arms the external webhook", ErrMisconfigured, sbx.Namespace, sbx.Name)
	}
	return a.Approve(ctx, sbx)
}

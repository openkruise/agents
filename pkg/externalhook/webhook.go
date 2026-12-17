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
// and registered at startup via RegisterApprover.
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

// Request carries the sandbox identity handed to the registered approver.
// The approver decides what it needs from the metadata (trigger semantics,
// parameters, adapter selection and discovery are implementation details).
type Request struct {
	// Name is the sandbox name.
	Name string
	// ID is the sandbox UID.
	ID string
	// Namespace is the sandbox namespace.
	Namespace string
	// Annotations and Labels are the sandbox's metadata snapshots.
	Annotations map[string]string
	Labels      map[string]string
}

// Approver is the external webhook implementation supplied by the
// distribution. Approve blocks until the external system decides and returns
// nil only when the operation is approved; any error blocks the gated step.
type Approver interface {
	Approve(ctx context.Context, req Request) error
}

var (
	approverMu sync.RWMutex
	approver   Approver
)

// RegisterApprover installs the process-wide approver implementation.
func RegisterApprover(a Approver) {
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
// external-sandbox-webhook trigger is "true" on annotations or labels, or
// the deprecated external-callout annotation carries an adapter name.
func Enabled(annotations, labels map[string]string) bool {
	if strings.EqualFold(annotations[v1alpha1.AnnotationExternalSandboxWebhook], "true") ||
		strings.EqualFold(labels[v1alpha1.AnnotationExternalSandboxWebhook], "true") {
		return true
	}
	return annotations[v1alpha1.AnnotationExternalCallout] != ""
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
	return a.Approve(ctx, Request{
		Name:        sbx.Name,
		ID:          string(sbx.UID),
		Namespace:   sbx.Namespace,
		Annotations: sbx.Annotations,
		Labels:      sbx.Labels,
	})
}

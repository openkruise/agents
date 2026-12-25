/*
Copyright 2025.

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

package core

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
)

var (
	sandboxControllerKind       = agentsv1alpha1.SandboxControllerKind
	ResourceVersionExpectations = expectations.NewResourceVersionExpectation()
	ScaleExpectation            = expectations.NewScaleExpectations()
)

type EnsureFuncArgs struct {
	Pod       *corev1.Pod
	Box       *agentsv1alpha1.Sandbox
	NewStatus *agentsv1alpha1.SandboxStatus
	// LiveOndemandRemount is true for the current pass when an on-demand spec
	// change armed initialization on an already-serving Running sandbox.
	LiveOndemandRemount bool
	// GenerateName is a Pod name prefix for a confirmed name collision.
	GenerateName string
	reclaim      *reclaimState
}

type SandboxControl interface {
	// EnsureSandboxRunning handle sandbox with status phase = Pending
	EnsureSandboxRunning(ctx context.Context, args EnsureFuncArgs) (time.Duration, error)

	// EnsureSandboxUpdated handle sandbox with status phase = Running
	EnsureSandboxUpdated(ctx context.Context, args EnsureFuncArgs) (time.Duration, error)

	// EnsureSandboxPaused handle sandbox with status phase = Paused
	EnsureSandboxPaused(ctx context.Context, args EnsureFuncArgs) error

	// EnsureSandboxResumed handle sandbox with status phase = Resuming
	EnsureSandboxResumed(ctx context.Context, args EnsureFuncArgs) error

	// EnsureSandboxUpgraded handle sandbox with status phase = Upgrading
	EnsureSandboxUpgraded(ctx context.Context, args EnsureFuncArgs) error

	// EnsureSandboxRecycled handle sandbox with status phase = Recycling
	EnsureSandboxRecycled(ctx context.Context, args EnsureFuncArgs) (time.Duration, error)

	// EnsureSandboxTerminated handle sandbox with status phase = Terminating
	EnsureSandboxTerminated(ctx context.Context, args EnsureFuncArgs) error
}

// SandboxRecycler handles the recycle of user and container data inside a sandbox.
// Implementations should wrap transient errors (API timeouts, network issues) with
// RetriableError so the caller can distinguish them from permanent failures.
type SandboxRecycler interface {
	Recycle(ctx context.Context, sandbox *agentsv1alpha1.Sandbox, pod *corev1.Pod) error
	IsRecycleComplete(ctx context.Context, sandbox *agentsv1alpha1.Sandbox, pod *corev1.Pod) (complete bool, err error)
}

// RetriableError wraps a transient error that the caller should retry.
type RetriableError struct {
	Err error
}

func (e *RetriableError) Error() string { return e.Err.Error() }
func (e *RetriableError) Unwrap() error { return e.Err }

func IsRetriable(err error) bool {
	var re *RetriableError
	return errors.As(err, &re)
}

// FailedReason allows a permanent error to specify a condition reason other
// than the default SandboxRecyclingReasonFailed. handleRecycleFailed checks for
// this interface to set the correct condition reason.
type FailedReason interface {
	Reason() string
}

// SandboxRecycleConfig groups all recycle-related configuration for the sandbox controller.
type SandboxRecycleConfig struct {
	Recycler             SandboxRecycler
	Timeout              time.Duration
	GracePeriod          time.Duration
	FailureShutdownGrace time.Duration
	// CSIResetSignalDir is the directory inside the sandbox where a reset signal
	// file is written before recycle when the sandbox carries CSI mounts, so that a
	// stopping csi-sidecar can detect it during prestop/SIGTERM and unmount stale
	// volumes. Empty disables the behavior.
	CSIResetSignalDir string
	// CSIResetSignalFileName is the name of the reset signal file written into
	// CSIResetSignalDir.
	CSIResetSignalFileName string
}

type SandboxControlArgs struct {
	Client            client.Client
	APIReader         client.Reader
	Recorder          record.EventRecorder
	RateLimiter       *RateLimiter
	LifecycleHooks    *LifecycleHookManager
	CheckpointControl *CheckpointControl
	PodControl        *PodControl
	RecycleConfig     SandboxRecycleConfig
	// RuntimeTLSBundle is the client TLS bundle for reaching TLS-capable
	// agent-runtimes (sandboxes advertising AnnotationRuntimeTLSPort). Nil means
	// this controller is not configured for runtime TLS: it neither advertises
	// the capability on new sandboxes nor speaks HTTPS, so legacy sandboxes keep
	// the plaintext paths. An already stamped sandbox then fails its
	// initialization instead of being downgraded silently.
	RuntimeTLSBundle *runtimeclient.TLSBundle
}

func NewSandboxControl(args SandboxControlArgs) map[string]SandboxControl {
	controls := map[string]SandboxControl{}
	controls[CommonControlName] = NewCommonControl(args)
	return controls
}

// SandboxInitializer handles sandbox post-recreation initialization after resume or recreate upgrade.
// When a sandbox pod becomes available again, runtime and dynamic CSI mounts need to be re-initialized.
type SandboxInitializer interface {
	Initialize(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) error
	InitializeLiveRemount(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) error
}

// InPlaceUpdateHandler defines the interface for inplace update handlers
type InPlaceUpdateHandler interface {
	GetInPlaceUpdateControl() *inplaceupdate.InPlaceUpdateControl
	GetRecorder() record.EventRecorder
}

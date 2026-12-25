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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	csimountutils "github.com/openkruise/agents/pkg/utils/csiutils"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

// defaultSandboxInitializer wraps the package-level Initialize function to implement SandboxInitializer.
type defaultSandboxInitializer struct {
	client          client.Client
	apiReader       client.Reader
	storageRegistry storages.VolumeMountProviderRegistry
	recorder        record.EventRecorder
	// tlsBundle is the client TLS bundle for TLS-capable sandboxes, loaded once
	// at startup. Nil means the controller is not configured for runtime TLS,
	// which also keeps it from advertising the capability on new sandboxes (see
	// PodControl.SetAdvertiseRuntimeTLS).
	tlsBundle *utilruntime.TLSBundle
}

func (d *defaultSandboxInitializer) Initialize(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) error {
	return d.initialize(ctx, box, newStatus, false)
}

func (d *defaultSandboxInitializer) InitializeLiveRemount(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) error {
	return d.initialize(ctx, box, newStatus, true)
}

func (d *defaultSandboxInitializer) initialize(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus, liveRemount bool) error {
	err := d.doInitialize(ctx, box, newStatus, liveRemount)
	if err != nil {
		klog.FromContext(ctx).Error(err, "runtime initialization failed", "sandbox", klog.KObj(box))
		d.recorder.Event(box, corev1.EventTypeWarning, string(agentsv1alpha1.RuntimeInitialized),
			fmt.Sprintf("Failed to perform initialization: %v", err))
		reason := runtimeInitFailureReason(err)
		var terminalErr *terminalInitializationError
		keepServing := (errors.As(err, &terminalErr) && terminalErr.keepInitialized) ||
			(liveRemount && !isTerminalInitializationError(err) &&
				!errors.Is(err, externalhook.ErrRejected) && !errors.Is(err, externalhook.ErrInvalidMetadata))
		if keepServing {
			detail := "on-demand volume mount failed"
			if !isTerminalInitializationError(err) {
				detail = "on-demand volume mount retry pending"
			}
			// A live remount failure must not undefine a serving runtime: keep
			// RuntimeInitialized True so retries retain live-remount semantics
			// and token refresh/Running maintenance continue.
			utils.SetSandboxCondition(newStatus, metav1.Condition{
				Type:   string(agentsv1alpha1.RuntimeInitialized),
				Status: metav1.ConditionTrue,
				Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
				Message: utils.TruncateConditionMessage(fmt.Sprintf(
					"Runtime initialization completed; %s: %v", detail, err)),
				LastTransitionTime: metav1.Now(),
			})
			return err
		}
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type:               string(agentsv1alpha1.RuntimeInitialized),
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            utils.TruncateConditionMessage(fmt.Sprintf("Runtime initialization failed: %v", err)),
			LastTransitionTime: metav1.Now(),
		})
		return err
	}
	d.recorder.Event(box, corev1.EventTypeNormal, string(agentsv1alpha1.RuntimeInitialized),
		"Initialization completed successfully")
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:               string(agentsv1alpha1.RuntimeInitialized),
		Status:             metav1.ConditionTrue,
		Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
		Message:            "Runtime initialization completed",
		LastTransitionTime: metav1.Now(),
	})
	return nil
}

// doInitialize resolves the per-sandbox runtime transport once and delegates to
// the package-level Initialize. A sandbox advertising the runtime TLS capability
// while this controller holds no TLS bundle (or carrying a broken annotation) is
// a hard failure by design: now that the /init handshake and the CSI re-mount
// both ride the resolved transport, silently downgrading a TLS-capable sandbox
// to the plaintext paths would be a security regression, so the
// misconfiguration must surface instead.
func (d *defaultSandboxInitializer) doInitialize(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus, liveRemount bool) error {
	rtOpts, err := utilruntime.TransportOptionsFor(box, d.tlsBundle)
	if err != nil {
		return fmt.Errorf("failed to resolve runtime transport: %w", err)
	}
	return initializeWithMode(ctx, box, newStatus, d.client, d.apiReader, d.storageRegistry, liveRemount, rtOpts...)
}

// runtimeInitFailureReason classifies an initialization failure into the
// RuntimeInitialized condition reason.
func runtimeInitFailureReason(err error) string {
	switch {
	case isTerminalInitializationError(err):
		return agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected
	case errors.Is(err, externalhook.ErrRejected):
		return agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected
	case errors.Is(err, externalhook.ErrInvalidMetadata):
		return agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata
	default:
		return agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed
	}
}

// terminalInitializationError marks an initialization failure that is permanent
// for the current request and must not be retried (for example a runtime 4xx
// rejection while mounting CSI volumes). keepInitialized marks a failed
// on-demand remount on a runtime that was already initialized, which keeps
// RuntimeInitialized True so maintenance and token refresh continue.
type terminalInitializationError struct {
	err             error
	keepInitialized bool
}

func (e *terminalInitializationError) Error() string { return e.err.Error() }
func (e *terminalInitializationError) Unwrap() error { return e.err }

func isTerminalInitializationError(err error) bool {
	var terminal *terminalInitializationError
	return errors.As(err, &terminal)
}

// isRuntimeMountClientError reports whether every mount failure in err is a
// permanent rejection: a runtime API 4xx or a terminal sandbox-storage CLI
// exit code. Joined errors with any retryable child stay retryable so transient
// failures in the same batch are not swallowed.
func isRuntimeMountClientError(err error) bool {
	if err == nil {
		return false
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !isRuntimeMountClientError(child) {
				return false
			}
		}
		return true
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		if inner := single.Unwrap(); inner != nil {
			return isRuntimeMountClientError(inner)
		}
	}
	var cliErr *utilruntime.StorageCLIExitError
	if errors.As(err, &cliErr) {
		return cliErr.Terminal()
	}
	var apiErr *utilruntime.APIError
	return errors.As(err, &apiErr) && apiErr.IsClientError()
}

// runtimeInitTerminal reports whether initialization already reached a terminal
// outcome that must not be retried: an explicit webhook refusal/invalid tenant
// metadata or a permanent runtime 4xx mount rejection.
func runtimeInitTerminal(status *agentsv1alpha1.SandboxStatus) bool {
	if status == nil {
		return false
	}
	cond := sandboxobservation.Condition(status, string(agentsv1alpha1.RuntimeInitialized))
	if cond == nil || cond.Status != metav1.ConditionFalse {
		return false
	}
	switch cond.Reason {
	case agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
		agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata,
		agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected:
		return true
	}
	return false
}

// initializeRuntimeUnlessTerminal runs initializer unless the sandbox already
// stopped initialization on a terminal outcome (webhook refusal/invalid
// metadata or a permanent runtime 4xx mount rejection). Such an outcome
// returned by this call is converted to stop=true so shared and upgrade paths
// do not keep retrying it.
func initializeRuntimeUnlessTerminal(ctx context.Context, initializer SandboxInitializer,
	box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus, liveRemount bool) (stopped bool, err error) {
	if runtimeInitTerminal(newStatus) {
		return true, nil
	}
	var initErr error
	if liveRemount {
		initErr = initializer.InitializeLiveRemount(ctx, box, newStatus)
	} else {
		initErr = initializer.Initialize(ctx, box, newStatus)
	}
	if err := initErr; err != nil {
		if isTerminalInitializationError(err) || errors.Is(err, externalhook.ErrRejected) || errors.Is(err, externalhook.ErrInvalidMetadata) ||
			runtimeInitTerminal(newStatus) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// Initialize performs post-recreation initialization for a sandbox.
// It sequentially executes:
//  1. Re-init runtime (if initRuntimeRequest annotation is set)
//  2. Re-mount CSI storage concurrently (if CSI mount annotations are set)
//
// This is the unified initialization logic for all sandboxes after resume or recreate upgrade.
// Both E2B and SandboxClaim paths rely on this to re-initialize runtime and CSI mounts.
//
// rtOpts selects the runtime transport for this sandbox, applied uniformly to
// the /init handshake (see InitRuntime), the security-token propagation (see
// identity.ProcessSandboxToken) and the CSI re-mount (see ProcessCSIMounts):
// non-empty (typically the TLS options resolved by TransportOptionsFor) routes
// them over HTTPS to the agent-runtime sidecar, which also relays /init to the
// in-container runtime; empty keeps the legacy plaintext paths untouched.
func Initialize(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus,
	client client.Client, apiReader client.Reader, storageRegistry storages.VolumeMountProviderRegistry,
	rtOpts ...utilruntime.Option) error {
	return initializeWithMode(ctx, box, newStatus, client, apiReader, storageRegistry, false, rtOpts...)
}

func initializeWithMode(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus,
	client client.Client, apiReader client.Reader, storageRegistry storages.VolumeMountProviderRegistry,
	liveRemount bool, rtOpts ...utilruntime.Option) error {
	if client == nil || apiReader == nil {
		return nil
	}
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(box))

	// build a lightweight sandbox object with the latest status for runtime operations
	sbxForInit := &agentsv1alpha1.Sandbox{
		ObjectMeta: box.ObjectMeta,
		Status:     *newStatus,
	}

	// External webhook gate: an armed sandbox waits for the registered
	// approver's synchronous approval before runtime re-initialization
	// delivers credentials and before CSI volumes re-mount. Errors ride the
	// normal Initialize error path.
	if err := externalhook.WaitForApproval(ctx, box); err != nil {
		return fmt.Errorf("external webhook did not approve sandbox: %w", err)
	}

	// Re-init runtime
	// TODO: check whether agent-runtime is available in sandbox, if not, we should just return and skip the initialization
	if err := reinitRuntime(ctx, logger, box, sbxForInit, rtOpts...); err != nil {
		return err
	}

	// Re-issue and propagate the security token before re-mounting CSI storage.
	// Ordering mirrors the claim flow (InitRuntime -> SecurityToken -> CSIMount):
	// the freshly recreated runtime holds no token, so the credential must be
	// delivered before agent-identity CSI mounts below rely on it.
	if err := reinitSecurityToken(ctx, client, sbxForInit, rtOpts...); err != nil {
		return err
	}

	// Re-mount CSI storage (concurrent)
	csiMountConfigRequests, err := utilruntime.GetCSIMountConfigs(box)
	if err != nil {
		logger.Error(err, "failed to get csi mount request")
		return fmt.Errorf("failed to get csi mount request: %w", err)
	}
	keepInitializedOnReject := liveRemount && len(csiMountConfigRequests) > 0 &&
		len(box.Spec.OndemandVolumesMount) > 0

	if len(csiMountConfigRequests) != 0 {
		ondemandCondType := ondemandMountResultConditionType(newStatus, liveRemount)
		logger.Info("will re-mount csi storage after resume or upgrade", "count", len(csiMountConfigRequests))
		csiMountHandler := csimountutils.NewCSIMountHandler(client, apiReader, storageRegistry, utils.DefaultSandboxDeployNamespace)

		// Resolve all CSIMountConfig annotations into MountConfig (driver + publish request)
		var mountOptionList []runtimeconfig.MountConfig
		for _, req := range csiMountConfigRequests {
			driverName, publishRequest, genErr := csiMountHandler.GenerateNodePublishVolumeRequest(ctx, req)
			if genErr != nil {
				wrapped := fmt.Errorf("failed to generate csi mount options config for sandbox, err: %v", genErr)
				markOndemandMountResult(newStatus, box.Spec.OndemandVolumesMount, ondemandCondType, wrapped)
				return wrapped
			}
			mountOptionList = append(mountOptionList, runtimeconfig.MountConfig{
				Driver:         driverName,
				PublishRequest: publishRequest,
			})
		}

		// Cleanup ProcessCSIMounts for concurrent mount execution
		duration, mountErr := utilruntime.ProcessCSIMounts(ctx, sbxForInit, runtimeconfig.CSIMountOptions{
			MountOptionList: mountOptionList,
		}, rtOpts...)
		if mountErr != nil {
			wrapped := fmt.Errorf("failed to perform ReCSIMount after resume: %w", mountErr)
			markOndemandMountResult(newStatus, box.Spec.OndemandVolumesMount, ondemandCondType, wrapped)
			if isRuntimeMountClientError(mountErr) {
				// A runtime 4xx rejection is permanent for this mount config:
				// record it on the status condition and return a terminal error so
				// callers surface the failure and stop retrying.
				if hashErr := patchOndemandSettledHash(ctx, client, box, box.Spec.OndemandVolumesMount); hashErr != nil {
					logger.Error(hashErr, "failed to persist rejected ondemand volume mount hash", "sandbox", klog.KObj(box))
				}
				return &terminalInitializationError{err: wrapped, keepInitialized: keepInitializedOnReject}
			}
			return wrapped
		}
		logger.Info("ReCSIMount completed after resume or upgrade", "costTime", duration)
	}
	// Record success only after every mount succeeded so a transient failure
	// leaves the failure detail on the selected condition until the next retry.
	markOndemandMountResult(newStatus, box.Spec.OndemandVolumesMount,
		ondemandMountResultConditionType(newStatus, liveRemount), nil)
	if err := patchOndemandSettledHash(ctx, client, box, box.Spec.OndemandVolumesMount); err != nil {
		return fmt.Errorf("failed to persist settled ondemand volume mount state: %w", err)
	}
	return nil
}

// patchOndemandSettledHash writes the rejected terminal spec hash through the
// shared annotation-state patch path.
func patchOndemandSettledHash(ctx context.Context, cli client.Client, box *agentsv1alpha1.Sandbox, mounts []agentsv1alpha1.CSIMountConfig) error {
	if cli == nil || box == nil || len(mounts) == 0 {
		return nil
	}
	hash, err := OndemandMountConfigHash(mounts)
	if err != nil {
		return err
	}
	_, err = patchOndemandAnnotationState(ctx, cli, box, hash)
	return err
}

// reinitRuntime performs runtime re-initialization after pod recreation.
// This is the common runtime re-initialization logic used by Initialize.
// rtOpts is forwarded to InitRuntime so a TLS-capable sandbox performs the
// /init handshake against the agent-runtime HTTPS endpoint; empty rtOpts keeps
// the legacy plaintext transport.
func reinitRuntime(ctx context.Context, logger klog.Logger, box *agentsv1alpha1.Sandbox, sbxForInit *agentsv1alpha1.Sandbox, rtOpts ...utilruntime.Option) error {
	logger.Info("start to decode init runtime request...")
	initRuntimeOpts, err := utilruntime.GetInitRuntimeRequest(box)
	if err != nil {
		logger.Error(err, "failed to get init runtime request")
		return err
	}
	if initRuntimeOpts != nil {
		initRuntimeOpts.SkipRefresh = true
		// Resume/recreate restores the same token the annotation records, so a
		// 401 means envd already holds it (e.g. older envd builds reject any
		// re-init): the desired end state is already reached.
		initRuntimeOpts.ReInit = true
		logger.Info("will re-init runtime after resume")
		if _, err = utilruntime.InitRuntime(ctx, sbxForInit, *initRuntimeOpts, nil, rtOpts...); err != nil {
			logger.Error(err, "failed to perform ReInit after resume")
			return err
		}
		logger.Info("re-init completed after resume")
	}
	return nil
}

// reinitSecurityToken re-issues and propagates the sandbox security token during
// post-resume/recreate initialization: a recreated runtime sidecar starts without the
// token file, and a long hibernation may have expired it. It runs before any CSI
// re-mount so agent-identity mounts observe a valid credential.
//
// It checks IsIDTokenRequested and then delegates to identity.ProcessSandboxToken, so
// all three call sites share the same gating and lifecycle. sbxForInit carries the
// fresh runtime status but the original ObjectMeta; rtOpts supplies the transport.
func reinitSecurityToken(ctx context.Context, c client.Client, sbxForInit *agentsv1alpha1.Sandbox,
	rtOpts ...utilruntime.Option) error {
	if !identity.IsIDTokenRequested(sbxForInit) {
		return nil
	}
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbxForInit))
	if _, err := identity.ProcessSandboxToken(ctx, c, sbxForInit, rtOpts...); err != nil {
		return fmt.Errorf("failed to reinitialize security token after resume: %w", err)
	}
	logger.Info("security token re-issued after resume or upgrade")
	return nil
}

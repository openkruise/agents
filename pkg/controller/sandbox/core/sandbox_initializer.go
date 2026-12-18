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

const startupPublicationUncertainReason = "StartupPublicationUncertain"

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
	err := d.doInitialize(ctx, box, newStatus)
	if errors.Is(err, utilruntime.ErrStartupDeliveryPending) || errors.Is(err, utilruntime.ErrStartupPublicationUncertain) {
		reason, message := "StartupDeliveryPending", utilruntime.ErrStartupDeliveryPending.Error()
		if errors.Is(err, utilruntime.ErrStartupPublicationUncertain) {
			reason, message = startupPublicationUncertainReason, utilruntime.ErrStartupPublicationUncertain.Error()
		}
		var apiErr *utilruntime.APIError
		if errors.As(err, &apiErr) {
			message = fmt.Sprintf("%s (HTTP %d)", message, apiErr.StatusCode)
		}
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionFalse,
			Reason: reason, Message: message, LastTransitionTime: metav1.Now(),
		})
		return nil
	}
	if err != nil {
		klog.FromContext(ctx).Error(err, "post-resume/upgrade initialization failed", "sandbox", klog.KObj(box))
		d.recorder.Event(box, corev1.EventTypeWarning, string(agentsv1alpha1.RuntimeInitialized),
			fmt.Sprintf("Failed to perform initialization: %v", err))
		reason := agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed
		switch {
		case errors.Is(err, externalhook.ErrRejected):
			reason = agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected
		case errors.Is(err, externalhook.ErrInvalidMetadata):
			reason = agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata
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
func (d *defaultSandboxInitializer) doInitialize(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) error {
	rtOpts, err := utilruntime.TransportOptionsFor(box, d.tlsBundle)
	if err != nil {
		return fmt.Errorf("failed to resolve runtime transport: %w", err)
	}
	return Initialize(ctx, box, newStatus, d.client, d.apiReader, d.storageRegistry, rtOpts...)
}

// runtimeInitExternalWebhookTerminal reports whether initialization was
// already stopped by a definitive external webhook outcome: an explicit
// refusal or invalid tenant metadata.
func runtimeInitExternalWebhookTerminal(status *agentsv1alpha1.SandboxStatus) bool {
	if status == nil {
		return false
	}
	cond := sandboxobservation.Condition(status, string(agentsv1alpha1.RuntimeInitialized))
	if cond == nil || cond.Status != metav1.ConditionFalse {
		return false
	}
	switch cond.Reason {
	case agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
		agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata:
		return true
	}
	return false
}

// initializeRuntimeUnlessTerminal runs initializer unless the sandbox already
// stopped initialization on a terminal external webhook outcome (refusal or
// invalid metadata). Such an outcome returned by this call is converted to
// stop=true so shared and upgrade paths do not keep retrying the external
// service.
func initializeRuntimeUnlessTerminal(ctx context.Context, initializer SandboxInitializer,
	box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) (stopped bool, err error) {
	if runtimeInitExternalWebhookTerminal(newStatus) {
		return true, nil
	}
	if err := initializer.Initialize(ctx, box, newStatus); err != nil {
		if errors.Is(err, externalhook.ErrRejected) || errors.Is(err, externalhook.ErrInvalidMetadata) ||
			runtimeInitExternalWebhookTerminal(newStatus) {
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
	if client == nil || apiReader == nil {
		return nil
	}
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(box))

	sbxForInit := box.DeepCopy()
	sbxForInit.Status = *newStatus.DeepCopy()

	var startupRequest *runtimeconfig.InitRuntimeOptions
	if utils.IsClaimedDeferredSandbox(box) {
		var err error
		startupRequest, err = utilruntime.GetInitRuntimeRequest(box)
		if err != nil {
			return err
		}
		if startupRequest == nil {
			return fmt.Errorf("claimed Deferred sandbox has no recorded startup data")
		}
		if startupRequest.StartupDelivered && startupRequest.StartupPodUID == string(sbxForInit.Status.PodInfo.PodUID) {
			return nil
		}
		initCondition := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
		// An unfinished claim or an unconfirmed replay can still have remote post-processes in flight.
		var pendingErr error
		if initCondition != nil && initCondition.Reason == startupPublicationUncertainReason {
			pendingErr = utilruntime.ErrStartupPublicationUncertain
		} else if !startupRequest.StartupDelivered {
			pendingErr = utilruntime.ErrStartupDeliveryPending
		}
		published, err := utilruntime.StartupDataPublished(ctx, sbxForInit, rtOpts...)
		if err != nil {
			return errors.Join(pendingErr, fmt.Errorf("failed to verify startup publication: %w", err))
		}
		if published {
			return utilruntime.RecordStartupDelivered(ctx, sbxForInit, client)
		}
		if pendingErr != nil {
			return pendingErr
		}
	}

	// A replay on a replacement Pod is fenced by a durable attempt record.
	// The non-idempotent steps below run only when no attempt has started on
	// this Pod; once they complete, a later reconcile may only republish.
	replayPrepared := false
	if startupRequest != nil {
		podUID := string(sbxForInit.Status.PodInfo.PodUID)
		if attempt := startupRequest.StartupAttempt; attempt != nil && attempt.PodUID == podUID {
			if !attempt.Prepared || attempt.Revision != sbxForInit.Status.UpdateRevision {
				return fmt.Errorf("%w: replay preparation on Pod %s cannot be verified", utilruntime.ErrStartupPublicationUncertain, podUID)
			}
			replayPrepared = true
		}
	}
	if !replayPrepared {
		// External webhook gate: an armed sandbox waits for the registered
		// approver's synchronous approval before recording an attempt,
		// delivering credentials, or remounting CSI volumes. Errors ride the
		// normal Initialize error path.
		if err := externalhook.WaitForApproval(ctx, box); err != nil {
			return fmt.Errorf("external webhook did not approve sandbox: %w", err)
		}
		if startupRequest != nil {
			if err := utilruntime.SetStartupPreparation(ctx, sbxForInit, client, false); err != nil {
				return err
			}
		}
		if err := replayPostProcesses(ctx, logger, box, sbxForInit, client, apiReader, storageRegistry, rtOpts...); err != nil {
			return err
		}
		if startupRequest != nil {
			if err := utilruntime.SetStartupPreparation(ctx, sbxForInit, client, true); err != nil {
				return err
			}
		}
	}

	if startupRequest != nil {
		_, err := utilruntime.DeliverStartupData(ctx, sbxForInit, client, rtOpts...)
		return err
	}
	return nil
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

// replayPostProcesses repeats the non-idempotent post-processing of the
// original delivery on a replacement Pod.
func replayPostProcesses(ctx context.Context, logger klog.Logger, box, sbxForInit *agentsv1alpha1.Sandbox, client client.Client,
	apiReader client.Reader, storageRegistry storages.VolumeMountProviderRegistry, rtOpts ...utilruntime.Option) error {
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
	csiMountConfigRequests, err := utilruntime.GetCsiMountExtensionRequest(box)
	if err != nil {
		logger.Error(err, "failed to get csi mount request")
		return fmt.Errorf("failed to get csi mount request: %w", err)
	}

	if len(csiMountConfigRequests) != 0 {
		logger.Info("will re-mount csi storage after resume or upgrade", "count", len(csiMountConfigRequests))
		csiMountHandler := csimountutils.NewCSIMountHandler(client, apiReader, storageRegistry, utils.DefaultSandboxDeployNamespace)

		// Resolve all CSIMountConfig annotations into MountConfig (driver + publish request)
		var mountOptionList []runtimeconfig.MountConfig
		for _, req := range csiMountConfigRequests {
			driverName, publishRequest, genErr := csiMountHandler.GenerateNodePublishVolumeRequest(ctx, req)
			if genErr != nil {
				return fmt.Errorf("failed to generate csi mount options config for sandbox, err: %v", genErr)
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
			return fmt.Errorf("failed to perform ReCSIMount after resume: %w", mountErr)
		}
		logger.Info("ReCSIMount completed after resume or upgrade", "costTime", duration)
	}
	return nil
}

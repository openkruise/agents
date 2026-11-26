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
	"github.com/openkruise/agents/pkg/identity"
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
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type:               string(agentsv1alpha1.RuntimeInitialized),
			Status:             metav1.ConditionFalse,
			Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed,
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
	if box.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred && box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] == agentsv1alpha1.True {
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
		initCondition := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
		publicationUncertain := initCondition != nil && initCondition.Reason == startupPublicationUncertainReason
		deliveryPending := !startupRequest.StartupDelivered || publicationUncertain
		published, err := utilruntime.StartupDataPublished(ctx, sbxForInit, rtOpts...)
		if err != nil {
			err = fmt.Errorf("failed to verify startup publication: %w", err)
			if publicationUncertain {
				err = errors.Join(utilruntime.ErrStartupPublicationUncertain, err)
			} else if deliveryPending {
				err = errors.Join(utilruntime.ErrStartupDeliveryPending, err)
			}
			return err
		}
		if published {
			return utilruntime.RecordStartupDelivered(ctx, sbxForInit, client)
		}
		// An unfinished claim or an unconfirmed replay can still have remote post-processes in flight.
		if publicationUncertain {
			return utilruntime.ErrStartupPublicationUncertain
		}
		if deliveryPending {
			return utilruntime.ErrStartupDeliveryPending
		}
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

// reinitSecurityToken re-issues and propagates a sandbox's security token during
// post-resume/recreate initialization. When a sandbox pod is recreated the
// runtime sidecar starts fresh and no longer holds the token file previously
// delivered by the identity provider; a long hibernation may additionally have
// let the token expire. It therefore mints a new token and pushes it to the
// fresh runtime before any CSI re-mount runs, so agent-identity mounts observe a
// valid credential.
//
// It delegates to identity.ProcessSandboxToken so the post-resume path shares
// the exact issue -> propagate -> record implementation used by the claim flow,
// rather than re-deriving it here.
//
// The opt-in gate (IsIDTokenRequested) is checked here before invoking
// ProcessSandboxToken, mirroring the claim/clone flows so all three call sites
// share the same explicit gating and keep the community baseline inert for
// non-identity sandboxes. sbxForInit carries the freshly recreated runtime
// status so the provider can resolve the runtime URL during propagation, while
// sharing the original sandbox ObjectMeta (annotations, name), so the opt-in
// gate and the annotation patch behave identically to operating on the original
// sandbox.
//
// rtOpts is forwarded to ProcessSandboxToken so the credential travels over the
// transport resolved for this sandbox, exactly like the /init handshake and the
// CSI re-mount.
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

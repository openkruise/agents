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
	logf "sigs.k8s.io/controller-runtime/pkg/log"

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

// startInit sends only /init to the Pod returned by the ownership patch.
// Keep the request independent of the receiver writes on the reconcile thread.
func (s *reclaimState) startInit(ctx context.Context, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
	d := s.control.initializer
	if d == nil || d.client == nil || d.apiReader == nil {
		return
	}
	snapshot := &agentsv1alpha1.Sandbox{ObjectMeta: *box.ObjectMeta.DeepCopy()}
	snapshot.Status.PodInfo = podInfoFor(pod)
	opts, err := utilruntime.TransportOptionsFor(snapshot, d.tlsBundle)
	if err != nil {
		// The serial initializer reports transport errors after binding.
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	s.initDone, s.cancelInit, s.rtOpts = done, cancel, opts
	go func() {
		done <- reinitRuntime(ctx, snapshot, false, opts...)
		close(done)
	}()
}

// CancelReclaimInit joins an unfinished handshake on every reconcile exit,
// including a failed template patch, a lost binding write or cancellation.
func (args EnsureFuncArgs) CancelReclaimInit(ctx context.Context) {
	if s := args.reclaim; s != nil && s.cancelInit != nil {
		s.cancelInit()
		if err := <-s.initDone; err != nil && !errors.Is(err, context.Canceled) {
			logf.FromContext(ctx).Error(err, "Discarding /init after interrupted Reclaim", "sandbox", klog.KObj(args.Box))
		}
	}
}

func (args EnsureFuncArgs) initializeRuntime(ctx context.Context, initializer SandboxInitializer) (bool, error) {
	s := args.reclaim
	if s == nil || s.initDone == nil {
		return initializeRuntimeUnlessTerminal(ctx, initializer, args.Box, args.NewStatus)
	}
	// Only the handshake ran early. Use the saved binding for credentials and
	// mounts, and publish the ordinary initialization result exactly once.
	d := s.control.initializer
	err := <-s.initDone
	if err == nil {
		bound := &agentsv1alpha1.Sandbox{ObjectMeta: args.Box.ObjectMeta, Status: *args.NewStatus}
		err = restoreRuntime(ctx, args.Box, bound, d.client, d.apiReader, d.storageRegistry, s.rtOpts...)
	}
	return false, d.recordResult(ctx, args.Box, args.NewStatus, err)
}

func (d *defaultSandboxInitializer) Initialize(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) error {
	err := d.doInitialize(ctx, box, newStatus)
	return d.recordResult(ctx, box, newStatus, err)
}

func (d *defaultSandboxInitializer) recordResult(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus, err error) error {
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
//  2. Re-issue and propagate the security token if requested
//  3. Re-mount CSI storage concurrently (if CSI mount annotations are set)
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

	if err := reinitRuntime(ctx, sbxForInit, !reclaimInitPending(box), rtOpts...); err != nil {
		return err
	}
	return restoreRuntime(ctx, box, sbxForInit, client, apiReader, storageRegistry, rtOpts...)
}

func restoreRuntime(ctx context.Context, box, sbxForInit *agentsv1alpha1.Sandbox, client client.Client, apiReader client.Reader,
	storageRegistry storages.VolumeMountProviderRegistry, rtOpts ...utilruntime.Option) error {
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbxForInit))

	// Re-issue and propagate the security token before re-mounting CSI storage.
	// Ordering mirrors the claim flow (InitRuntime -> SecurityToken -> CSIMount):
	// the freshly recreated runtime holds no token, so the credential must be
	// delivered before agent-identity CSI mounts below rely on it.
	if err := reinitSecurityToken(ctx, client, box, sbxForInit, rtOpts...); err != nil {
		return err
	}

	// Re-mount CSI storage (concurrent)
	csiMountConfigRequests, err := utilruntime.GetCsiMountExtensionRequest(sbxForInit)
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

// reinitRuntime performs runtime re-initialization after pod recreation.
// This is the common runtime re-initialization logic used by Initialize.
// rtOpts is forwarded to InitRuntime so a TLS-capable sandbox performs the
// /init handshake against the agent-runtime HTTPS endpoint; empty rtOpts keeps
// the legacy plaintext transport.
func reinitRuntime(ctx context.Context, box *agentsv1alpha1.Sandbox, reInit bool, rtOpts ...utilruntime.Option) error {
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(box))
	logger.Info("start to decode init runtime request...")
	initRuntimeOpts, err := utilruntime.GetInitRuntimeRequest(box)
	if err != nil {
		logger.Error(err, "failed to get init runtime request")
		return err
	}
	if initRuntimeOpts != nil {
		initRuntimeOpts.SkipRefresh = true
		// Ordinary resume restores the same token. A transferred Pod can
		// still hold an older request, so a 401 cannot confirm this init.
		initRuntimeOpts.ReInit = reInit
		logger.Info("will re-init runtime after resume")
		if _, err = utilruntime.InitRuntime(ctx, box, *initRuntimeOpts, nil, rtOpts...); err != nil {
			logger.Error(err, "failed to perform ReInit after resume")
			return err
		}
		logger.Info("re-init completed after resume")
	}
	return nil
}

// reinitSecurityToken refreshes missing or expired credentials before CSI mounts.
// Use the current Pod binding for delivery and the original Sandbox for version checks.
func reinitSecurityToken(ctx context.Context, c client.Client, box, sbxForInit *agentsv1alpha1.Sandbox,
	rtOpts ...utilruntime.Option) error {
	if !identity.IsIDTokenRequested(sbxForInit) {
		return nil
	}
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbxForInit))
	versioned := ReclaimInitNeedsVersion(box)
	if _, err := identity.ProcessSandboxTokenWithVersionCheck(ctx, c, sbxForInit, versioned, rtOpts...); err != nil {
		return fmt.Errorf("failed to reinitialize security token after resume: %w", err)
	}
	if versioned {
		// The next status write also needs this version if a CSI mount fails.
		box.ResourceVersion = sbxForInit.ResourceVersion
		ResourceVersionExpectations.Expect(box)
	}
	logger.Info("security token re-issued after resume or upgrade")
	return nil
}

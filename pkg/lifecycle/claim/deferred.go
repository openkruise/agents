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

package claim

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func deferredStartupRequest(box *v1alpha1.Sandbox) (*runtimeconfig.InitRuntimeOptions, bool, error) {
	request, err := runtime.GetInitRuntimeRequest(box)
	if err != nil {
		return nil, false, err
	}
	if request == nil {
		return nil, false, fmt.Errorf("claimed Deferred sandbox has no recorded startup data")
	}
	return request, request.StartupDelivered && !request.StartupHealthPending, nil
}

// ResumeDeferredClaim completes the recorded post-processing of a claimed
// Deferred sandbox without picking or locking another instance. Resolve CSI
// lazily: a confirmed publication needs neither initialization nor mounts.
func ResumeDeferredClaim(ctx context.Context, box *v1alpha1.Sandbox, opts Options, cache infracache.Provider,
	resolveMounts func(context.Context, *v1alpha1.Sandbox) (*runtimeconfig.CSIMountOptions, error)) error {
	if box.Spec.StartupMode != v1alpha1.StartupModeDeferred {
		return nil
	}
	_, complete, err := deferredStartupRequest(box)
	if err != nil || complete {
		return err
	}
	if opts.WaitReadyTimeout <= 0 {
		opts.WaitReadyTimeout = DefaultWaitReadyTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, opts.WaitReadyTimeout)
	defer cancel()
	sbx := NewSandbox(box.DeepCopy(), cache)
	// A started application may be unready. Recovery must be able to inspect
	// publication and health without waiting for the readiness it gates.
	if err := waitForDeferredStartupPod(ctx, sbx, opts.WaitReadyTimeout, cache, false, true); err != nil {
		return err
	}
	return resumeDeferredStartupOnPod(ctx, sbx, opts, cache, resolveMounts)
}

func resumeDeferredStartupOnPod(ctx context.Context, sbx *Sandbox, opts Options, cache infracache.Provider,
	resolveMounts func(context.Context, *v1alpha1.Sandbox) (*runtimeconfig.CSIMountOptions, error)) error {
	request, complete, err := deferredStartupRequest(sbx.Sandbox)
	if err != nil || complete {
		return err
	}
	rtOpts, err := runtime.TransportOptionsFor(sbx.Sandbox, opts.RuntimeTLSBundle)
	if err != nil {
		return err
	}
	waitHealth := func() error {
		return runtime.WaitForStartupHealth(ctx, sbx.Sandbox, cache.GetClient(), cache.GetAPIReader(), rtOpts...)
	}
	if request.StartupDelivered && request.StartupPodUID == string(sbx.Status.PodInfo.PodUID) {
		return waitHealth()
	}
	attempt := request.StartupAttempt
	if request.StartupDelivered || attempt == nil || attempt.PodUID != "" {
		published, err := runtime.StartupDataPublished(ctx, sbx.Sandbox, rtOpts...)
		if err != nil {
			return errors.Join(runtime.ErrStartupPublicationUncertain, err)
		}
		if published {
			if err := runtime.RecordStartupDelivered(ctx, sbx.Sandbox, cache.GetClient()); err != nil {
				return err
			}
			return waitHealth()
		}
	}
	if attempt != nil && attempt.PodUID != "" && !request.StartupDelivered {
		if !attempt.Prepared || attempt.PodUID != string(sbx.Status.PodInfo.PodUID) || attempt.Revision != sbx.Status.UpdateRevision {
			return runtime.ErrStartupPublicationUncertain
		}
		if _, err := runtime.DeliverStartupData(ctx, sbx.Sandbox, cache.GetClient(), rtOpts...); err != nil {
			return err
		}
		return waitHealth()
	}
	if request.StartupDelivered || GetSandboxCondition(sbx.Sandbox, v1alpha1.RuntimeInitialized).Reason == "StartupPublicationUncertain" {
		return runtime.ErrStartupPublicationUncertain
	}
	// Legacy records do not tell us whether non-replayable operations ran.
	// Only the publication primitive can be retried without this evidence.
	if attempt == nil && !deferredPublicationOnly(sbx.Sandbox, request, opts) {
		return runtime.ErrStartupPublicationUncertain
	}
	opts.InitRuntime = request
	opts.InplaceUpdate = nil
	if resolveMounts != nil {
		opts.CSIMount, err = resolveMounts(ctx, sbx.Sandbox)
		if err != nil {
			return err
		}
	}
	_, err = runClaimPostProcesses(ctx, sbx, LockTypeSpeculate, opts, cache, &Metrics{})
	return err
}

func deferredPublicationOnly(box *v1alpha1.Sandbox, request *runtimeconfig.InitRuntimeOptions, opts Options) bool {
	return request.SkipInit && box.Annotations[v1alpha1.AnnotationCSIVolumeConfig] == "" && opts.CSIMount == nil &&
		!identity.IsIDTokenRequested(box) && !identity.IsAccessTokenRequested(box)
}

// waitForDeferredStartupPod is the claim wait predicate for an unfinished
// deferred delivery. It never publishes Sandbox Ready and uses cached Gets only.
func waitForDeferredStartupPod(ctx context.Context, sbx *Sandbox, timeout time.Duration, cache infracache.Provider, newlyCreated, allowUnready bool) error {
	expected := sbx.Sandbox
	key := client.ObjectKeyFromObject(sbx)
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	observed := !newlyCreated
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := observeDeferredStartupPod(waitCtx, sbx, expected, key, cache, &observed, allowUnready)
		if waitCtx.Err() == nil && (ready || err != nil) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &cacheutils.WaitNotSatisfiedError{Object: key, Action: cacheutils.WaitActionWaitReady, Timeout: timeout}
		case <-ticker.C:
		}
	}
}

func observeDeferredStartupPod(ctx context.Context, sbx *Sandbox, expected *v1alpha1.Sandbox, key client.ObjectKey, cache infracache.Provider, observed *bool, allowUnready bool) (bool, error) {
	fresh := &v1alpha1.Sandbox{}
	if err := cache.GetClient().Get(ctx, key, fresh); err != nil {
		if !*observed && apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if expected.UID == "" || fresh.UID != expected.UID {
		return false, fmt.Errorf("sandbox %s/%s UID changed while waiting for startup delivery", key.Namespace, key.Name)
	}
	*observed = true
	// A freshly claimed wrapper can be newer than the informer. Never
	// replace its delivery record with the pre-claim warm-stock snapshot.
	if fresh.Generation < expected.Generation || !expectations.IsResourceVersionNewerOrEqual(expected.ResourceVersion, fresh.ResourceVersion) {
		return false, nil
	}
	sbx.Sandbox = fresh.DeepCopy()
	if fresh.Status.ObservedGeneration != fresh.Generation {
		return false, nil
	}
	ready := GetSandboxCondition(fresh, v1alpha1.SandboxConditionReady)
	if utils.IsSandboxDefinitiveStartupFailureReason(ready.Reason) {
		return false, fmt.Errorf("sandbox startup failed (reason=%s): %s", ready.Reason, ready.Message)
	}
	inplace := GetSandboxCondition(fresh, v1alpha1.SandboxConditionInplaceUpdate)
	active := fresh.Status.Phase == v1alpha1.SandboxRunning && !fresh.Spec.Paused
	// Upgrade initialization can also be waiting for this same delivery.
	if fresh.Status.Phase == v1alpha1.SandboxUpgrading {
		init := GetSandboxCondition(fresh, v1alpha1.RuntimeInitialized)
		active = init.Status != metav1.ConditionTrue && init.Reason == "StartupDeliveryPending"
	}
	if !active || !utils.IsClaimedDeferredSandbox(fresh) || !fresh.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if fresh.Spec.ShutdownTime != nil && !time.Now().Before(fresh.Spec.ShutdownTime.Time) {
		return false, nil
	}
	switch inplace.Reason {
	case v1alpha1.SandboxInplaceUpdateReasonInplaceUpdating:
		return false, nil
	case v1alpha1.SandboxInplaceUpdateReasonFailed, v1alpha1.SandboxInplaceUpdateReasonUnsupportedResize:
		return false, fmt.Errorf("sandbox in-place update failed: %s", inplace.Message)
	}

	podKey := client.ObjectKey{Namespace: fresh.Namespace, Name: v1alpha1.PodNameFor(fresh)}
	pod := &corev1.Pod{}
	if err := cache.GetClient().Get(ctx, podKey, pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !deferredStartupPodReady(fresh, pod, allowUnready) || pod.Labels[v1alpha1.PodLabelTemplateHash] != fresh.Status.UpdateRevision {
		return false, nil
	}
	state, err := inplaceupdate.GetPodInPlaceUpdateState(pod)
	if err != nil {
		return false, err
	}
	completed, err := inplaceupdate.IsInplaceUpdateCompleted(ctx, pod, state)
	if err != nil || !completed {
		return false, err
	}
	sbx.Status.PodInfo = v1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID, PodIP: pod.Status.PodIP, NodeName: pod.Spec.NodeName}
	sbx.Status.SandboxIp = pod.Status.PodIP
	sbx.Status.NodeName = pod.Spec.NodeName
	return true, nil
}

func deferredStartupPodReady(box *v1alpha1.Sandbox, pod *corev1.Pod, allowUnready bool) bool {
	owner := metav1.GetControllerOfNoCopy(pod)
	ready := utils.GetPodCondition(&pod.Status, corev1.PodReady)
	return owner != nil && owner.UID == box.UID && owner.Name == box.Name &&
		owner.Kind == "Sandbox" && owner.APIVersion == v1alpha1.GroupVersion.String() &&
		pod.UID != "" && pod.DeletionTimestamp.IsZero() && pod.Status.Phase == corev1.PodRunning &&
		(allowUnready || ready != nil && ready.Status == corev1.ConditionTrue) && pod.Status.PodIP != ""
}

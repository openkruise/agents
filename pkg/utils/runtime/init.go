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

package runtime

// init.go groups the runtime initialization capability: resolving the init
// request from sandbox annotations and driving the /init handshake against the
// runtime sidecar. The InitAPI capability group rides on the shared call
// transport, so retry/refresh semantics and HTTPS with forced resolution
// (WithTLS) apply to init exactly as they do to the other capability groups.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/runtime/config"
)

// initPath is the route of the agent-runtime init handshake endpoint. The
// handler authenticates via the accessToken carried in the JSON body (not the
// X-Access-Token header) and answers 204 No Content on success.
const initPath = "/init"

// initRequestTimeout bounds a single /init attempt, preserving the historical
// InitRuntime behavior (1s per attempt across the retry schedule).
const initRequestTimeout = time.Second

// InitAPI is the runtime initialization capability group. It maps to the
// /init handshake endpoint exposed by agent-runtime.
type InitAPI interface {
	// Init drives the POST /init handshake, delivering env vars and the access
	// token in the JSON body. A 204/2xx response means the runtime accepted the
	// init data. When opts.ReInit is true, a 401 response is treated as success:
	// the runtime already holds a token, i.e. it is already initialized.
	Init(ctx context.Context, opts config.InitRuntimeOptions) error
}

// initAPI is the default InitAPI implementation. It delegates transport to the
// owning runtimeClient and carries only the init-specific status mapping.
type initAPI struct {
	r *runtimeClient
}

// Init implements InitAPI by posting the init options to the runtime init
// endpoint through the shared call transport (retry, refresh and optional
// TLS/pinned addressing included).
//
// The handshake runs once per sandbox lifecycle, so the resolved transport is
// logged at the default verbosity: it is the cheapest way to tell whether init
// reached the runtime over HTTPS/mTLS or plaintext HTTP, without turning on the
// V(DebugLogLevel) per-attempt logs of the shared transport.
func (i *initAPI) Init(ctx context.Context, opts config.InitRuntimeOptions) error {
	if opts.SkipInit {
		return nil
	}
	// Command belongs to the startup file protocol, not the envd /init API.
	opts.Command = nil
	opts.StartupDelivered = false
	opts.StartupPodUID = ""
	opts.StartupHealthPending = false
	opts.StartupAttempt = nil
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(i.r.sbx))
	transport := i.r.transportLogValues(i.r.sbx)
	log.Info("init runtime starting", append(transport, "reInit", opts.ReInit)...)

	start := time.Now()
	err := i.r.call(ctx, http.MethodPost, initPath, opts, nil)
	// The runtime rejects an init whose body token is absent or no longer
	// matches its stored token with 401. On a re-init (resume/recreate) that
	// means the runtime is already initialized, which is the desired end state.
	// call never retries a 4xx, so this classification happens exactly once.
	var apiErr *APIError
	if opts.ReInit && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized {
		log.Info("init runtime returned 401, treated as success because ReInit is true",
			append(transport, "cost", time.Since(start))...)
		return nil
	}
	if err != nil {
		// Logged here (in addition to the caller's own error handling) because
		// this is the only layer that knows which transport was actually used,
		// which is the first thing to check on a runtime connectivity failure.
		log.Error(err, "init runtime failed", append(transport, "cost", time.Since(start))...)
		return err
	}
	log.Info("init runtime completed", append(transport, "cost", time.Since(start))...)
	return nil
}

// GetInitRuntimeRequest parses init runtime configuration from object annotations.
func GetInitRuntimeRequest(s metav1.Object) (*config.InitRuntimeOptions, error) {
	// Build initRuntimeOpts from annotation at the beginning
	var initRuntimeOpts *config.InitRuntimeOptions
	if initRuntimeRequest := s.GetAnnotations()[agentsv1alpha1.AnnotationInitRuntimeRequest]; initRuntimeRequest != "" {
		var opts config.InitRuntimeOptions
		if err := json.Unmarshal([]byte(initRuntimeRequest), &opts); err != nil {
			return nil, fmt.Errorf("failed to unmarshal init runtime request: %w", err)
		}
		initRuntimeOpts = &opts
	}
	return initRuntimeOpts, nil
}

var ErrStartupDeliveryPending = errors.New("claim startup post-processing is incomplete")

func RecordStartupDelivered(ctx context.Context, box *agentsv1alpha1.Sandbox, c client.Client) error {
	return recordStartupState(ctx, box, c, nil, nil)
}

// SetStartupPreparation records intent before opaque preparation and records
// completion only after all its operations succeed. A stale executor cannot
// acquire preparation or move another Pod's attempt forward.
func SetStartupPreparation(ctx context.Context, box *agentsv1alpha1.Sandbox, cli client.Client, prepared bool) error {
	err := patchStartupAnnotation(ctx, box, cli, nil, nil, func(current *agentsv1alpha1.Sandbox, pod *corev1.Pod) (*config.InitRuntimeOptions, error) {
		// box carries the status this reconcile derived; current is the persisted
		// object, whose observed generation may trail by one reconcile.
		if box.Status.ObservedGeneration != current.Generation || !current.DeletionTimestamp.IsZero() || !pod.DeletionTimestamp.IsZero() ||
			current.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] != box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] {
			return nil, fmt.Errorf("Deferred preparation target or request changed")
		}
		request, err := GetInitRuntimeRequest(current)
		if err != nil {
			return nil, err
		}
		// Delivery recorded on a previous Pod still needs a fenced replay here.
		if request == nil || (request.StartupDelivered && request.StartupPodUID == string(pod.UID)) {
			return nil, fmt.Errorf("Deferred startup request is missing or already delivered")
		}
		if prepared {
			attempt := request.StartupAttempt
			if attempt == nil || attempt.PodUID != string(pod.UID) || attempt.Revision != box.Status.UpdateRevision {
				return nil, fmt.Errorf("Deferred startup attempt changed")
			}
		} else if request.StartupAttempt != nil && request.StartupAttempt.PodUID != "" {
			return nil, fmt.Errorf("Deferred preparation may already have run")
		}
		request.StartupAttempt = &config.StartupAttempt{PodUID: string(pod.UID), Revision: box.Status.UpdateRevision, Prepared: prepared}
		return request, nil
	})
	if err != nil {
		return errors.Join(ErrStartupPublicationUncertain, fmt.Errorf("record Deferred preparation: %w", err))
	}
	return nil
}

// startupPodKey resolves the bound Pod; the Pod may not be named after the Sandbox.
func startupPodKey(box *agentsv1alpha1.Sandbox) client.ObjectKey {
	return client.ObjectKey{Namespace: box.Namespace, Name: agentsv1alpha1.PodNameFor(box)}
}

// recordStartupState acknowledges publication or, with a verified container ID,
// clears the independent post-publication health gate for that same target.
// live bypasses the informer: a receipt is trusted only while the API server
// still reports the container that produced it, since a restarted container
// can answer for a challenge issued to the previous one.
func recordStartupState(ctx context.Context, box *agentsv1alpha1.Sandbox, c client.Client, healthyContainerID *string, live client.Reader) error {
	return patchStartupAnnotation(ctx, box, c, live, healthyContainerID, func(current *agentsv1alpha1.Sandbox, pod *corev1.Pod) (*config.InitRuntimeOptions, error) {
		return nextStartupRecord(box, current, pod, healthyContainerID)
	})
}

func patchStartupAnnotation(ctx context.Context, box *agentsv1alpha1.Sandbox, c client.Client, live client.Reader, healthyContainerID *string, mutate func(current *agentsv1alpha1.Sandbox, pod *corev1.Pod) (*config.InitRuntimeOptions, error)) error {
	if box == nil || box.Status.PodInfo.PodUID == "" {
		return fmt.Errorf("sandbox has no pod UID for startup completion")
	}
	key := client.ObjectKeyFromObject(box)
	podKey := startupPodKey(box)
	var lastErr error
	// A transport failure may have committed the patch. Re-read and validate the
	// same delivery on every attempt instead of issuing a blind second write.
	retryAPIError := func(err error) (bool, error) {
		lastErr = err
		var status apierrors.APIStatus
		if errors.As(err, &status) {
			code := status.Status().Code
			if code >= 400 && code < 500 && !apierrors.IsConflict(err) && !apierrors.IsTimeout(err) && !apierrors.IsTooManyRequests(err) {
				return false, err
			}
		}
		return false, nil
	}
	err := wait.ExponentialBackoffWithContext(ctx, wait.Backoff{Duration: 100 * time.Millisecond, Factor: 2, Steps: 6}, func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		current := &agentsv1alpha1.Sandbox{}
		if err := c.Get(ctx, key, current); err != nil {
			return retryAPIError(fmt.Errorf("read sandbox before recording startup completion: %w", err))
		}
		if current.UID == box.UID && !expectations.IsResourceVersionNewerOrEqual(box.ResourceVersion, current.ResourceVersion) {
			return false, nil
		}
		current = current.DeepCopy()
		pod := &corev1.Pod{}
		if err := c.Get(ctx, podKey, pod); err != nil {
			return retryAPIError(fmt.Errorf("read pod before recording startup completion: %w", err))
		}
		owner := metav1.GetControllerOfNoCopy(pod)
		if current.UID != box.UID || pod.UID != box.Status.PodInfo.PodUID || owner == nil || owner.UID != box.UID ||
			current.Generation != box.Generation || current.Status.UpdateRevision != box.Status.UpdateRevision ||
			pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != box.Status.UpdateRevision {
			return false, fmt.Errorf("sandbox or pod generation changed during startup delivery")
		}
		if healthyContainerID != nil {
			running := &corev1.Pod{}
			if err := live.Get(ctx, podKey, running); err != nil {
				return retryAPIError(fmt.Errorf("read running pod before recording startup health: %w", err))
			}
			if running.UID != pod.UID || startupHealthContainerID(running) != *healthyContainerID {
				return false, fmt.Errorf("startup health target changed before recording success")
			}
		}
		request, err := mutate(current, pod)
		if err != nil {
			return false, err
		}
		if request == nil {
			box.Annotations = current.Annotations
			box.ResourceVersion = current.ResourceVersion
			lastErr = nil
			return true, nil
		}
		// #nosec G117 -- Preserve the runtime token only in its existing replay annotation.
		raw, err := json.Marshal(request)
		if err != nil {
			return false, err
		}
		original := current.DeepCopy()
		current.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = string(raw)
		if err := c.Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return retryAPIError(fmt.Errorf("record startup completion: %w", err))
		}
		box.Annotations = current.Annotations
		box.ResourceVersion = current.ResourceVersion
		lastErr = nil
		return true, nil
	})
	if errors.Is(err, wait.ErrWaitTimeout) && lastErr != nil {
		return lastErr
	}
	return errors.Join(err, lastErr, ctx.Err())
}

// nextStartupRecord returns nil when the desired state is already recorded.
func nextStartupRecord(box, current *agentsv1alpha1.Sandbox, pod *corev1.Pod, healthyContainerID *string) (*config.InitRuntimeOptions, error) {
	request, err := GetInitRuntimeRequest(current)
	if err != nil {
		return nil, err
	}
	if request == nil {
		return nil, fmt.Errorf("claimed Deferred sandbox has no recorded startup data")
	}
	if healthyContainerID != nil && !startupHealthTargetMatches(box, current, pod, request, *healthyContainerID) {
		return nil, fmt.Errorf("startup health target changed before recording success")
	}
	if request.StartupDelivered && request.StartupPodUID == string(pod.UID) {
		// Completion metadata can differ after a lost response, but changes
		// to the startup payload are still fenced even for the same Pod.
		expected, err := GetInitRuntimeRequest(box)
		if err != nil {
			return nil, err
		}
		if !sameStartupRequest(expected, request) {
			return nil, fmt.Errorf("startup request changed during delivery")
		}
		if healthyContainerID == nil || !request.StartupHealthPending {
			return nil, nil
		}
	} else if current.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] != box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] {
		return nil, fmt.Errorf("startup request changed during delivery")
	}
	if !request.StartupDelivered {
		request.StartupHealthPending, _ = startupHealthProbe(pod)
	}
	if healthyContainerID != nil {
		request.StartupHealthPending = false
	}
	request.StartupAttempt = nil
	request.StartupDelivered = true
	request.StartupPodUID = string(pod.UID)
	return request, nil
}

func sameStartupRequest(expected, current *config.InitRuntimeOptions) bool {
	return expected != nil && expected.SkipInit == current.SkipInit && expected.AccessToken == current.AccessToken &&
		expected.SkipRefresh == current.SkipRefresh && maps.Equal(expected.EnvVars, current.EnvVars) &&
		slices.Equal(expected.Command, current.Command)
}

// InitRuntime sends an init request to the sandbox runtime sidecar. It is a
// thin adapter over the Runtime Init capability kept for signature
// compatibility with existing callers.
//
// The sbx parameter is the raw Sandbox API object. When opts.SkipRefresh is
// false and refreshFn is provided, the sandbox is re-resolved before each retry
// attempt so a freshly stamped runtime URL (or Pod IP in TLS mode) is picked
// up. Additional Options (e.g. WithTLS to reach the runtime over HTTPS with
// forced resolution) are appended after the init defaults and may override
// them.
func InitRuntime(ctx context.Context, sbx *agentsv1alpha1.Sandbox, opts config.InitRuntimeOptions, refreshFn RefreshFunc, rtOpts ...Option) (time.Duration, error) {
	ctx = logs.Extend(ctx, "action", "initRuntime")
	start := time.Now()
	options := []Option{WithRequestTimeout(initRequestTimeout)}
	if !opts.SkipRefresh && refreshFn != nil {
		options = append(options, WithRefresh(refreshFn))
	}
	options = append(options, rtOpts...)
	err := NewRuntime(sbx, options...).Init().Init(ctx, opts)
	return time.Since(start), err
}

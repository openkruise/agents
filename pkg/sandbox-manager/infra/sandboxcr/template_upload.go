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

package sandboxcr

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/openkruise/agents/api/v1alpha1"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func (i *Infra) PrepareBuildSandboxForUpload(ctx context.Context, namespace, name, token string) (*sandboxroute.Route, error) {
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template namespace and name are required")
	}
	var draft *api.SandboxTemplate
	var lastSelectionErr error
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		versions, err := i.listTemplateBuilds(ctx, namespace, name)
		lastSelectionErr = nil
		if err != nil {
			return false, err
		}
		var retryAfterCacheSync bool
		draft, retryAfterCacheSync, err = selectTemplateUploadDraft(versions, name)
		if retryAfterCacheSync {
			lastSelectionErr = err
			return false, nil
		}
		return true, err
	})
	if err != nil {
		return nil, templateError(cmp.Or(ctx.Err(), lastSelectionErr, err), "find upload Draft for template %s", name)
	}
	return i.initializeBuildUpload(ctx, draft, token)
}

// Select the single active Draft at the newest reservation time. On error,
// retryAfterCacheSync distinguishes an empty group or previously submitted
// builds from a definitive conflict such as two active Drafts tied for newest.
func selectTemplateUploadDraft(versions []api.SandboxTemplate, name string) (selected *api.SandboxTemplate, retryAfterCacheSync bool, err error) {
	if len(versions) == 0 {
		return nil, true, managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", name)
	}
	latest := latestReservationTime(versions)
	retryAfterCacheSync = true
	for index := range versions {
		v := &versions[index]
		if !v.CreationTimestamp.Time.Equal(latest) {
			continue
		}
		if v.DeletionTimestamp == nil && sandboxtemplate.IsSubmitted(v) {
			continue
		}
		retryAfterCacheSync = false
		if v.DeletionTimestamp != nil || !isActiveDraftPhase(v.Status.Phase) {
			continue
		}
		if selected != nil {
			return nil, false, managererrors.NewError(managererrors.ErrorConflict, "template %s has multiple active Drafts with the newest creation timestamp", name)
		}
		selected = v
	}
	if selected == nil {
		return nil, retryAfterCacheSync, managererrors.NewError(managererrors.ErrorConflict, "template %s has no active upload Draft", name)
	}
	return selected, false, nil
}

func (i *Infra) initializeBuildUpload(ctx context.Context, draft *api.SandboxTemplate, token string) (*sandboxroute.Route, error) {
	start := time.Now()
	state := &templateUploadSandbox{
		infra: i, key: client.ObjectKeyFromObject(draft),
		templateName: draft.Labels[api.LabelTemplateName], buildUID: draft.UID,
	}
	ctx = logs.Extend(ctx, "namespace", state.key.Namespace, "template", state.templateName, "buildID", state.key.Name)
	if err := state.waitForRunningPod(ctx); err != nil {
		return nil, templateError(err, "wait for build sandbox %s", state.key.Name)
	}
	klog.FromContext(ctx).V(logs.DebugLogLevel).Info("build sandbox ready for upload", "sandboxUID", state.sandboxUID, "podUID", state.podUID, "cost", time.Since(start))
	if err := state.bindIdentity(ctx); err != nil {
		return nil, templateError(err, "record upload Pod for build %s", state.key.Name)
	}
	box, token, err := state.persistRuntimeConfig(ctx, token)
	if err != nil {
		return nil, templateError(err, "prepare runtime for build %s", state.key.Name)
	}
	rtOpts, err := runtime.TransportOptionsFor(box, i.RuntimeTLSBundle)
	if err != nil {
		return nil, templateError(err, "resolve build runtime transport")
	}
	if _, err := runtime.InitRuntime(ctx, box, runtimeconfig.InitRuntimeOptions{AccessToken: token}, state.read, rtOpts...); err != nil {
		return nil, templateError(err, "initialize build sandbox %s", state.key.Name)
	}
	return state.uploadTarget(ctx, token)
}

func (s *templateUploadSandbox) uploadTarget(ctx context.Context, token string) (*sandboxroute.Route, error) {
	// A newer reservation may have arrived during runtime initialization.
	// Recheck the active Draft before issuing the upload address.
	versions, err := s.infra.listTemplateBuilds(ctx, s.key.Namespace, s.templateName)
	if err != nil {
		return nil, err
	}
	active, _, err := selectTemplateUploadDraft(versions, s.templateName)
	if err != nil || active.Name != s.key.Name || active.UID != s.buildUID {
		// Preserve NotFound for a removed or deleting reservation, even when a sibling exists.
		if !slices.ContainsFunc(versions, func(v api.SandboxTemplate) bool {
			return v.Name == s.key.Name && v.DeletionTimestamp == nil
		}) {
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", s.key.Name)
		}
		if err != nil {
			return nil, err
		}
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build %s is no longer the active upload Draft", s.key.Name)
	}
	// Verify the execution identity from that same list observation.
	identity, err := parseUploadIdentity(active)
	if err != nil {
		return nil, err
	}
	if identity["sandboxUID"] != string(s.sandboxUID) || identity["podUID"] != string(s.podUID) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build upload identity changed")
	}
	current, err := s.readWorker(ctx, identity)
	if err != nil {
		return nil, templateError(err, "revalidate build sandbox %s", s.key.Name)
	}
	route, err := sandboxroute.RouteFromSandbox(current)
	if err != nil {
		return nil, managererrors.WrapError(managererrors.ErrorUnavailable, err, "prepare build upload route")
	}
	if route.AccessToken != token {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "runtime token of build %s has not converged", s.key.Name)
	}
	return &route, nil
}

// templateUploadSandbox tracks the identity of a build's Sandbox and Pod
// during upload preparation so every read can detect replacement or ownership drift.
type templateUploadSandbox struct {
	infra        *Infra
	key          client.ObjectKey
	templateName string
	buildUID     types.UID

	sandboxUID types.UID
	podUID     types.UID
}

// read returns the build's Sandbox, or nil while the controller has not
// materialized it yet. It fails with a conflict as soon as the recorded
// execution identity or the owner reference stops matching.
func (s *templateUploadSandbox) read(ctx context.Context) (*api.Sandbox, error) {
	_, identity, err := s.pinnedDraft(ctx)
	if err != nil {
		return nil, err
	}
	return s.readWorker(ctx, identity)
}

func (s *templateUploadSandbox) readWorker(ctx context.Context, identity map[string]string) (*api.Sandbox, error) {
	c := s.infra.Cache.GetClient()
	box := &api.Sandbox{}
	if err := c.Get(ctx, s.key, box); err != nil {
		if apierrors.IsNotFound(err) {
			if s.sandboxUID == "" && identity["sandboxUID"] == "" && identity["podUID"] == "" {
				return nil, nil // The controller has not materialized the Sandbox yet.
			}
			return nil, managererrors.NewError(managererrors.ErrorConflict, "recorded sandbox of build %s is missing", s.key.Name)
		}
		return nil, err
	}
	owner := sandboxtemplate.VersionOwnerReference(box)
	if owner == nil || owner.UID != s.buildUID || box.DeletionTimestamp != nil {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build sandbox ownership changed or sandbox is deleting")
	}
	if uploadUIDChanged(s.sandboxUID, box.UID) || uploadUIDChanged(types.UID(identity["sandboxUID"]), box.UID) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build sandbox identity changed")
	}
	// Pin the Sandbox on first observation, even while its Pod is starting.
	s.sandboxUID = box.UID
	if uploadUIDChanged(s.podUID, box.Status.PodInfo.PodUID) ||
		uploadUIDChanged(types.UID(identity["podUID"]), box.Status.PodInfo.PodUID) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build Pod identity changed")
	}
	if s.podUID != "" {
		if _, err := s.validatedPodUID(ctx, box); err != nil {
			return nil, err
		}
	}
	return box, nil
}

// Wait on Sandbox events. The controller may not have created the worker yet.
func (s *templateUploadSandbox) waitForRunningPod(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, consts.DefaultWaitReadyTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	box, err := s.read(ctx)
	if err != nil {
		return err
	}
	if box == nil {
		box = &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: s.key.Namespace, Name: s.key.Name}}
	}
	task := s.infra.Cache.NewBuildSandboxReadyTask(ctx, box)
	// The upload request owns the deadline, including runtime initialization.
	ready, err := task.WaitForObject(box, consts.DefaultWaitReadyTimeout)
	if errors.Is(err, cacheutils.ErrWaitNotSatisfied) {
		return s.uploadTimeout(ctx, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// WaitForObject returns the input pointer on its fast path. After a wait,
	// re-read the Draft and worker to check for deletion or replacement.
	if ready != box {
		current, readErr := s.read(ctx)
		if readErr != nil {
			return readErr
		}
		if err == nil && (current == nil || ready.UID != current.UID || ready.Status.PodInfo.PodUID != current.Status.PodInfo.PodUID) {
			return managererrors.NewError(managererrors.ErrorConflict, "build upload identity changed")
		}
	}
	if err != nil {
		return err
	}

	// Sandbox and Pod informers may observe the same startup in either order.
	err = wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		uid, err := s.validatedPodUID(ctx, ready)
		if err == nil {
			s.podUID = uid
		}
		return err == nil, client.IgnoreNotFound(err)
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return s.uploadTimeout(ctx, err)
	}
	return err
}

// Only sample the local Pod cache for diagnostics when the wait expires.
func (s *templateUploadSandbox) uploadTimeout(ctx context.Context, cause error) error {
	diagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	last := "Sandbox not created"
	box, err := s.read(diagCtx)
	if err != nil {
		return errors.Join(cause, err)
	}
	if box != nil {
		pod := &corev1.Pod{}
		err := s.infra.Cache.GetClient().Get(diagCtx, uploadPodKey(box), pod)
		switch {
		case apierrors.IsNotFound(err):
			last = "Pod not found"
		case err != nil:
			return errors.Join(cause, err)
		case metav1.IsControlledBy(pod, box) && !uploadUIDChanged(box.Status.PodInfo.PodUID, pod.UID):
			last = uploadPodState(pod)
		default:
			last = "waiting for Sandbox readiness"
		}
	}
	klog.FromContext(ctx).Info("build upload timed out", "lastObserved", last)
	return fmt.Errorf("%w (last observed: %s)", cause, last)
}

func uploadPodKey(box *api.Sandbox) client.ObjectKey {
	return client.ObjectKey{Namespace: box.Namespace, Name: api.PodNameFor(box)}
}

func uploadPodState(pod *corev1.Pod) string {
	phase := "Pod " + string(pod.Status.Phase)
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if waiting := status.State.Waiting; waiting != nil && waiting.Reason != "" {
				return phase + " (" + waiting.Reason + ")"
			}
		}
	}
	if cond := utils.GetPodCondition(&pod.Status, corev1.PodScheduled); cond != nil && cond.Status == corev1.ConditionFalse {
		return phase + " (" + cond.Reason + ")"
	}
	return phase
}

func (s *templateUploadSandbox) validatedPodUID(ctx context.Context, box *api.Sandbox) (types.UID, error) {
	pod := &corev1.Pod{}
	if err := s.infra.Cache.GetClient().Get(ctx, uploadPodKey(box), pod); err != nil {
		return "", err
	}
	if !metav1.IsControlledBy(pod, box) || pod.UID != box.Status.PodInfo.PodUID {
		return "", managererrors.NewError(managererrors.ErrorConflict, "build Pod ownership changed")
	}
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return "", managererrors.NewError(managererrors.ErrorConflict, "build upload Pod was stopped")
	}
	return pod.UID, nil
}

// uploadUIDChanged compares a recorded identity only after it has been bound.
func uploadUIDChanged(recorded, current types.UID) bool {
	return recorded != "" && recorded != current
}

func (s *templateUploadSandbox) pinnedDraft(ctx context.Context) (*api.SandboxTemplate, map[string]string, error) {
	version := &api.SandboxTemplate{}
	if err := s.infra.Cache.GetClient().Get(ctx, s.key, version); err != nil {
		return nil, nil, templateError(err, "get template build %s", s.key.Name)
	}
	if version.Labels[api.LabelTemplateName] != s.templateName || version.DeletionTimestamp != nil {
		return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", s.key.Name)
	}
	if version.UID != s.buildUID || sandboxtemplate.IsSubmitted(version) || !isActiveDraftPhase(version.Status.Phase) {
		return nil, nil, managererrors.NewError(managererrors.ErrorConflict, "build %s is no longer the reserved upload Draft", s.key.Name)
	}
	identity, err := parseUploadIdentity(version)
	return version, identity, err
}

func (s *templateUploadSandbox) bindIdentity(ctx context.Context) error {
	return retryBuildConflict(ctx, retry.DefaultBackoff, func(ctx context.Context) error {
		version, identity, err := s.pinnedDraft(ctx)
		if err != nil {
			return err
		}
		if uploadUIDChanged(types.UID(identity["sandboxUID"]), s.sandboxUID) ||
			uploadUIDChanged(types.UID(identity["podUID"]), s.podUID) {
			return managererrors.NewError(managererrors.ErrorConflict, "build upload identity changed")
		}
		if identity["sandboxUID"] == string(s.sandboxUID) && identity["podUID"] == string(s.podUID) {
			return nil
		}
		identity["sandboxUID"], identity["podUID"] = string(s.sandboxUID), string(s.podUID)
		data, err := json.Marshal(identity)
		if err != nil {
			return err
		}
		desired := version.DeepCopy()
		metav1.SetMetaDataAnnotation(&desired.ObjectMeta, sandboxtemplate.ExecutionIdentityAnnotation, string(data))
		return patchBuild(ctx, s.infra.Cache.GetClient(), version, desired)
	})
}

func (s *templateUploadSandbox) persistRuntimeConfig(ctx context.Context, token string) (*api.Sandbox, string, error) {
	var box *api.Sandbox
	err := retryBuildConflict(ctx, retry.DefaultBackoff, func(ctx context.Context) error {
		current, err := s.read(ctx)
		if err != nil {
			return err
		}
		token = cmp.Or(utils.GetAccessToken(current), token)
		// #nosec G117 -- the token is deliberately delivered through the Sandbox's runtime-access annotations, the same contract the controller and the claim engine rely on.
		data, err := json.Marshal(runtimeconfig.InitRuntimeOptions{AccessToken: token})
		if err != nil {
			return err
		}
		if current.Annotations[api.AnnotationRuntimeAccessToken] == token &&
			current.Annotations[api.AnnotationInitRuntimeRequest] == string(data) {
			box = current
			return nil
		}
		box = current.DeepCopy()
		metav1.SetMetaDataAnnotation(&box.ObjectMeta, api.AnnotationRuntimeAccessToken, token)
		metav1.SetMetaDataAnnotation(&box.ObjectMeta, api.AnnotationInitRuntimeRequest, string(data))
		return patchBuild(ctx, s.infra.Cache.GetClient(), current, box)
	})
	return box, token, err
}

func parseUploadIdentity(version *api.SandboxTemplate) (map[string]string, error) {
	identity := map[string]string{}
	if data := version.Annotations[sandboxtemplate.ExecutionIdentityAnnotation]; data != "" {
		if err := json.Unmarshal([]byte(data), &identity); err != nil {
			return nil, managererrors.WrapError(managererrors.ErrorConflict, err, "build execution identity is invalid")
		}
		if identity == nil {
			return nil, managererrors.NewError(managererrors.ErrorConflict, "build execution identity must be an object")
		}
	}
	return identity, nil
}

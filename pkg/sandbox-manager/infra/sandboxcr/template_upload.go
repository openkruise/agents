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
	"context"
	"encoding/json"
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
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func (i *Infra) PrepareBuildSandboxForUpload(ctx context.Context, namespace, name, token string) (infra.Sandbox, error) {
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template namespace and name are required")
	}
	var versions []api.SandboxTemplate
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		var err error
		versions, err = i.listTemplateBuilds(ctx, namespace, name)
		return len(versions) > 0, err
	})
	if err != nil {
		if ctx.Err() == nil && wait.Interrupted(err) {
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", name)
		}
		return nil, templateError(err, "find upload Draft for template %s", name)
	}

	newest, err := selectTemplateUploadDraft(versions, name)
	if err != nil {
		return nil, err
	}
	return i.initializeBuildUpload(ctx, templateBuildFromVersion(newest), token)
}

func selectTemplateUploadDraft(versions []api.SandboxTemplate, name string) (*api.SandboxTemplate, error) {
	var newest *api.SandboxTemplate
	ambiguous := false
	for index := range versions {
		version := &versions[index]
		if !unsubmittedTemplateBuild(version) {
			continue
		}
		if newest == nil || templateReservationAfter(version, newest) {
			newest, ambiguous = version, false
			continue
		}
		if version.CreationTimestamp.Equal(&newest.CreationTimestamp) && activeTemplateDraft(version) {
			ambiguous = activeTemplateDraft(newest)
			newest = version
		}
	}
	// Do not fall back to an older Draft if submission would refuse it as superseded.
	if newest == nil || !activeTemplateDraft(newest) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "template %s has no active upload Draft", name)
	}
	if ambiguous {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "template %s has multiple active Drafts with the newest creation timestamp", name)
	}
	return newest, nil
}

func (i *Infra) initializeBuildUpload(ctx context.Context, build infra.TemplateBuild, token string) (infra.Sandbox, error) {
	ctx = logs.Extend(ctx, "namespace", build.Namespace, "template", build.Name, "buildID", build.BuildID)
	start := time.Now()
	state := &templateUploadSandbox{
		infra: i,
		build: build,
		key:   client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID},
	}
	if err := state.waitForRunningPod(ctx); err != nil {
		return nil, templateError(err, "wait for build sandbox %s", build.BuildID)
	}
	klog.FromContext(ctx).V(logs.DebugLogLevel).Info("build sandbox ready for upload", "sandboxUID", state.sandboxUID, "podUID", state.podUID, "cost", time.Since(start))
	if err := i.bindUploadIdentity(ctx, build, state.sandboxUID, state.podUID); err != nil {
		return nil, templateError(err, "record upload Pod for build %s", build.BuildID)
	}
	box, token, err := i.persistUploadRuntimeConfig(ctx, state.read, token)
	if err != nil {
		return nil, templateError(err, "prepare runtime for build %s", build.BuildID)
	}
	rtOpts, err := runtime.TransportOptionsFor(box, i.RuntimeTLSBundle)
	if err != nil {
		return nil, templateError(err, "resolve build runtime transport")
	}
	if _, err := runtime.InitRuntime(ctx, box, runtimeconfig.InitRuntimeOptions{AccessToken: token}, state.read, rtOpts...); err != nil {
		return nil, templateError(err, "initialize build sandbox %s", build.BuildID)
	}
	current, err := state.read(ctx)
	if err != nil {
		return nil, templateError(err, "revalidate build sandbox %s", build.BuildID)
	}
	if utils.GetAccessToken(current) != token {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "runtime token of build %s has not converged", build.BuildID)
	}
	// A newer reservation may have arrived during runtime initialization.
	// Recheck the active Draft before issuing the upload address.
	versions, err := i.listTemplateBuilds(ctx, build.Namespace, build.Name)
	if err != nil {
		return nil, err
	}
	active, err := selectTemplateUploadDraft(versions, build.Name)
	if err != nil {
		return nil, err
	}
	if active.Name != build.BuildID || string(active.UID) != build.UID {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build %s is no longer the active upload Draft", build.BuildID)
	}
	// Fence the same revision that won selection, including its execution identity.
	identity, err := parseUploadIdentity(active)
	if err != nil {
		return nil, err
	}
	if identity["sandboxUID"] != string(state.sandboxUID) || identity["podUID"] != string(state.podUID) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build upload identity changed")
	}
	if err := patchBuild(ctx, i.Cache.GetClient(), active, active.DeepCopy()); err != nil {
		return nil, templateError(err, "fence build upload %s", build.BuildID)
	}
	return AsSandbox(current, i.Cache), nil
}

// templateUploadSandbox tracks the identity of a build's Sandbox and Pod
// across polls, so every read can detect replacement or ownership drift.
type templateUploadSandbox struct {
	infra *Infra
	build infra.TemplateBuild
	key   client.ObjectKey

	sandboxUID types.UID
	podUID     types.UID
}

// read returns the build's Sandbox, or nil while the controller has not
// materialized it yet. It fails with a conflict as soon as the recorded
// execution identity or the owner reference stops matching.
func (s *templateUploadSandbox) read(ctx context.Context) (*api.Sandbox, error) {
	c := s.infra.Cache.GetClient()
	version, err := s.infra.getPinnedUploadDraft(ctx, s.build)
	if err != nil {
		return nil, err
	}
	identity, err := parseUploadIdentity(version)
	if err != nil {
		return nil, err
	}
	box := &api.Sandbox{}
	if err := c.Get(ctx, s.key, box); err != nil {
		if apierrors.IsNotFound(err) {
			if s.sandboxUID == "" && identity["sandboxUID"] == "" && identity["podUID"] == "" {
				return nil, nil // The controller has not materialized the Sandbox yet.
			}
			return nil, managererrors.NewError(managererrors.ErrorConflict, "recorded sandbox of build %s is missing", s.build.BuildID)
		}
		return nil, err
	}
	owner := sandboxtemplate.VersionOwnerReference(box)
	if owner == nil || owner.UID != version.UID || box.DeletionTimestamp != nil {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build sandbox ownership changed or sandbox is deleting")
	}
	if uploadUIDChanged(s.sandboxUID, box.UID) || uploadUIDChanged(types.UID(identity["sandboxUID"]), box.UID) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build sandbox identity changed")
	}
	s.sandboxUID = box.UID
	if uploadUIDChanged(s.podUID, box.Status.PodInfo.PodUID) ||
		uploadUIDChanged(types.UID(identity["podUID"]), box.Status.PodInfo.PodUID) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build Pod identity changed")
	}
	if s.podUID != "" {
		if _, err := s.readPod(ctx, box); err != nil {
			return nil, err
		}
	}
	return box, nil
}

// waitForRunningPod polls until the controller has materialized a ready
// Sandbox with a running, Sandbox-owned Pod, and records the Pod identity.
func (s *templateUploadSandbox) waitForRunningPod(ctx context.Context) error {
	return wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		current, err := s.read(ctx)
		if err != nil {
			return false, err
		}
		if current == nil || !utils.IsSandboxReady(current) || current.Status.PodInfo.PodIP == "" {
			return false, nil
		}
		pod, err := s.readPod(ctx, current)
		if err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if pod.Status.Phase != corev1.PodRunning {
			return false, nil
		}
		s.podUID = pod.UID
		return true, nil
	})
}

// readPod checks the live Pod against the Sandbox identity both before and
// after binding the execution worker. Only the initial wait tolerates absence.
func (s *templateUploadSandbox) readPod(ctx context.Context, box *api.Sandbox) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := s.infra.Cache.GetClient().Get(ctx, s.key, pod); err != nil {
		return nil, err
	}
	owner := metav1.GetControllerOfNoCopy(pod)
	if owner == nil || owner.UID != box.UID || pod.UID != box.Status.PodInfo.PodUID {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build Pod ownership changed")
	}
	if uploadPodStopped(pod) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build upload Pod was stopped")
	}
	return pod, nil
}

// uploadUIDChanged compares a recorded identity only after it has been bound.
func uploadUIDChanged(recorded, current types.UID) bool {
	return recorded != "" && recorded != current
}

func uploadPodStopped(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}

func (i *Infra) getPinnedUploadDraft(ctx context.Context, build infra.TemplateBuild) (*api.SandboxTemplate, error) {
	version, err := i.getBuildVersion(ctx, build.Namespace, build.Name, build.BuildID)
	if err != nil {
		return nil, err
	}
	if string(version.UID) != build.UID || !activeTemplateDraft(version) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build %s is no longer the reserved upload Draft", build.BuildID)
	}
	return version, nil
}

func (i *Infra) bindUploadIdentity(ctx context.Context, build infra.TemplateBuild, sandboxUID, podUID types.UID) error {
	c := i.Cache.GetClient()
	return retryBuildConflict(ctx, retry.DefaultBackoff, func(ctx context.Context) error {
		version, err := i.getPinnedUploadDraft(ctx, build)
		if err != nil {
			return err
		}
		identity, err := parseUploadIdentity(version)
		if err != nil {
			return err
		}
		if uploadUIDChanged(types.UID(identity["sandboxUID"]), sandboxUID) ||
			uploadUIDChanged(types.UID(identity["podUID"]), podUID) {
			return managererrors.NewError(managererrors.ErrorConflict, "build upload identity changed")
		}
		if identity["sandboxUID"] == string(sandboxUID) && identity["podUID"] == string(podUID) {
			return nil
		}
		desired := version.DeepCopy()
		identity["sandboxUID"], identity["podUID"] = string(sandboxUID), string(podUID)
		data, err := json.Marshal(identity)
		if err != nil {
			return err
		}
		if desired.Annotations == nil {
			desired.Annotations = map[string]string{}
		}
		desired.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = string(data)
		return patchBuild(ctx, c, version, desired)
	})
}

func (i *Infra) persistUploadRuntimeConfig(ctx context.Context, read func(context.Context) (*api.Sandbox, error), token string) (*api.Sandbox, string, error) {
	c := i.Cache.GetClient()
	var box *api.Sandbox
	err := retryBuildConflict(ctx, retry.DefaultBackoff, func(ctx context.Context) error {
		current, err := read(ctx)
		if err != nil {
			return err
		}
		if existing := utils.GetAccessToken(current); existing != "" {
			token = existing
		}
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
		desired := current.DeepCopy()
		if desired.Annotations == nil {
			desired.Annotations = map[string]string{}
		}
		desired.Annotations[api.AnnotationRuntimeAccessToken] = token
		desired.Annotations[api.AnnotationInitRuntimeRequest] = string(data)
		if err := patchBuild(ctx, c, current, desired); err != nil {
			return err
		}
		box = desired
		return nil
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

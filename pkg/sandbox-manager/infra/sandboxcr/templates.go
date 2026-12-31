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
	"errors"
	"fmt"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/lifecycle/pool"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/templatebuild"
)

// templateCacheBackoff bridges informer lag for a Build queried right after its creation.
var templateCacheBackoff = wait.Backoff{Duration: 50 * time.Millisecond, Factor: 2, Steps: 5}

func templateRuntimeConfigs(names []string) []v1alpha1.RuntimeConfig {
	configs := make([]v1alpha1.RuntimeConfig, len(names))
	for i, name := range names {
		configs[i].Name = name
	}
	return normalizeTemplateRuntimes(configs)
}

// Inject the agent runtime first and preserve the order of other runtimes.
func normalizeTemplateRuntimes(configs []v1alpha1.RuntimeConfig) []v1alpha1.RuntimeConfig {
	const agent = v1alpha1.RuntimeConfigForInjectAgentRuntime
	seen := sets.New(agent)
	runtimes := make([]v1alpha1.RuntimeConfig, 1, len(configs)+1)
	runtimes[0].Name = agent
	for _, config := range configs {
		if !seen.Has(config.Name) {
			seen.Insert(config.Name)
			runtimes = append(runtimes, config)
		}
	}
	return runtimes
}

func (i *Infra) CreateTemplateBuild(ctx context.Context, opts infra.CreateTemplateBuildOptions) error {
	scope, err := i.templateScopeLabels(opts.Namespace, opts.Name, opts.BuildSandboxID, nil)
	if err != nil {
		return err
	}
	resources := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(opts.CPUCount, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(opts.MemoryMB*1024*1024, resource.BinarySI),
	}
	envelope := corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()}
	version := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: opts.Namespace, Name: buildVersionPrefix + opts.BuildID, Labels: scope},
		Spec: v1alpha1.SandboxTemplateSpec{
			Backend: v1alpha1.SandboxTemplateBackendKubernetes,
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: sandboxtemplate.BuildContainerName, Resources: envelope}},
			}},
			Runtimes: templateRuntimeConfigs(opts.OpenKruise.Runtimes),
		},
	}
	if err := setTemplateTags(version, nil, opts.Tags); err != nil {
		return err
	}
	if err := i.Cache.GetClient().Create(ctx, version); err != nil {
		return templateError(err, "create template build %s", opts.BuildID)
	}
	return nil
}

// templateScopeLabels returns labels for a new Version in the manager's cache scope.
func (i *Infra) templateScopeLabels(namespace, name, buildSandboxID string, business map[string]string) (map[string]string, error) {
	if i.sandboxNamespace != "" && i.sandboxNamespace != namespace {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "template namespace %s is outside the Sandbox cache scope", namespace)
	}
	selector, err := labels.Parse(i.sandboxLabelSelector)
	if err != nil {
		return nil, managererrors.WrapError(managererrors.ErrorUnavailable, err, "parse Sandbox label selector")
	}
	scope := map[string]string{}
	requirements, _ := selector.Requirements()
	for _, requirement := range requirements {
		if _, ok := business[requirement.Key()]; ok {
			return nil, managererrors.NewError(managererrors.ErrorBadRequest, "metadata.labels key %q is reserved by the Sandbox selector", requirement.Key())
		}
		switch requirement.Operator() {
		case selection.Equals, selection.DoubleEquals, selection.In:
			scope[requirement.Key()] = requirement.Values().List()[0]
		case selection.Exists:
			if _, ok := scope[requirement.Key()]; !ok {
				scope[requirement.Key()] = v1alpha1.True
			}
		}
	}
	scope[v1alpha1.LabelTemplateName] = name
	// A SessionService member cannot publish a build upload route.
	delete(scope, sessionbinding.SessionServiceUIDLabel)
	// Only Manager can assign the worker's ID, even when the selector references it.
	if buildSandboxID != "" {
		scope[sandboxid.LabelKey] = buildSandboxID
	} else {
		delete(scope, sandboxid.LabelKey)
	}
	if !selector.Matches(labels.Set(scope)) || scope[v1alpha1.LabelSandboxIsClaimed] == v1alpha1.True {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "Sandbox label selector cannot select template build resources")
	}
	maps.Copy(scope, business)
	return scope, nil
}

func (i *Infra) SubmitTemplateBuild(ctx context.Context, opts infra.SubmitTemplateBuildOptions) error {
	err := retryBuildConflict(ctx, retry.DefaultBackoff, func(ctx context.Context) error {
		version, err := i.getBuildVersion(ctx, opts.Namespace, opts.Name, opts.BuildID)
		if err != nil {
			return err
		}
		alreadySubmitted := sandboxtemplate.IsSubmitted(version)
		if !alreadySubmitted {
			if !sandboxtemplate.IsActiveDraftPhase(version.Status.Phase) {
				return managererrors.NewError(managererrors.ErrorConflict, "template build %s is not an active Draft (%s)", opts.BuildID, version.Status.Phase)
			}
			versions, err := i.listTemplateBuilds(ctx, version.Namespace, version.Labels[v1alpha1.LabelTemplateName])
			if err != nil {
				return err
			}
			if version.CreationTimestamp.Time.Before(sandboxtemplate.LatestReservationTime(versions)) {
				return managererrors.NewError(managererrors.ErrorConflict, "template build %s was superseded by a newer reservation", opts.BuildID)
			}
		}
		if names := opts.OpenKruise.Runtimes; len(names) > 0 && !matchesReservedRuntimes(version.Spec.Runtimes, templateRuntimeConfigs(names)) {
			return managererrors.NewError(managererrors.ErrorConflict, "reserved runtimes are immutable")
		}
		desired, err := submittedVersion(version, opts)
		if err != nil {
			return err
		}
		if alreadySubmitted {
			// A retried submission is idempotent only for the definition already accepted.
			if !equality.Semantic.DeepEqual(version.Spec, desired.Spec) {
				return managererrors.NewError(managererrors.ErrorConflict, "template build %s already accepted a different definition", opts.BuildID)
			}
			return nil
		}
		if err := patchBuild(ctx, i.Cache.GetClient(), version, desired); err != nil {
			return templateError(err, "submit template build %s", opts.BuildID)
		}
		klog.FromContext(ctx).Info("template build submitted", "namespace", desired.Namespace, "template", opts.Name,
			"buildID", opts.BuildID, "generation", desired.Generation, "captureFilesystem", len(opts.Steps) > 0, "accelerateArtifacts", opts.OpenKruise.AccelerateArtifacts)
		return nil
	})
	if wait.Interrupted(err) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return templateError(ctxErr, "submit template build %s", opts.BuildID)
		}
		return managererrors.WrapError(managererrors.ErrorUnavailable, err, "template build %s changed during submission", opts.BuildID)
	}
	return err
}

func submittedVersion(version *v1alpha1.SandboxTemplate, opts infra.SubmitTemplateBuildOptions) (*v1alpha1.SandboxTemplate, error) {
	desired := version.DeepCopy()
	container := sandboxtemplate.BusinessContainer(desired.Spec.Template)
	if container == nil {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template build %s has no %s container", opts.BuildID, sandboxtemplate.BuildContainerName)
	}
	container.Image = opts.Image
	desired.Spec.BuildOptions = templateBuildOptions(opts.Steps)
	desired.Spec.Checkpoint, desired.Spec.PersistentContents = nil, nil
	if len(opts.Steps) > 0 {
		desired.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
		desired.Spec.PersistentContents = []string{v1alpha1.PersistentContentFilesystem}
	}
	desired.Spec.ArtifactsAcceleration = nil
	if opts.OpenKruise.AccelerateArtifacts {
		desired.Spec.ArtifactsAcceleration = &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}
	}
	return desired, nil
}

func templateBuildOptions(steps []templatebuild.Step) *v1alpha1.SandboxTemplateBuildOptions {
	if len(steps) == 0 {
		return nil
	}
	options := &v1alpha1.SandboxTemplateBuildOptions{Steps: make([]v1alpha1.TemplateBuildStep, len(steps))}
	for index, step := range steps {
		options.Steps[index].Command = (*v1alpha1.TemplateBuildCommand)(step.Command)
		if file := step.Copy; file != nil {
			options.Steps[index].Copy = &v1alpha1.TemplateBuildCopy{
				Src: file.Src, Dest: file.Dest, User: file.User, Mode: file.Mode, FilesHash: file.FilesHash,
			}
		}
	}
	return options.DeepCopy()
}

// Match names without changing the runtime order stored at reservation.
func matchesReservedRuntimes(reserved, requested []v1alpha1.RuntimeConfig) bool {
	if len(reserved) != len(requested) {
		return false
	}
	counts := make(map[string]int, len(reserved))
	for _, runtime := range reserved {
		counts[runtime.Name]++
	}
	for _, runtime := range requested {
		if counts[runtime.Name] == 0 {
			return false
		}
		counts[runtime.Name]--
	}
	return true
}

// DeleteTemplateBuild requests foreground deletion of the selected Version.
// Delivered Sandboxes and external SandboxSets are not owned by this Version.
func (i *Infra) DeleteTemplateBuild(ctx context.Context, build infra.TemplateBuild) error {
	if build.Deleting {
		return nil // Deletion of this UID was already accepted.
	}
	version := &v1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: build.Namespace, Name: buildVersionPrefix + build.BuildID}}
	uid := types.UID(build.UID)
	err := i.Cache.GetClient().Delete(ctx, version, client.Preconditions{UID: &uid}, client.PropagationPolicy(metav1.DeletePropagationForeground))
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		if apierrors.IsConflict(err) {
			return managererrors.WrapError(managererrors.ErrorConflict, err, "delete template build %s: conflict deleting the selected Version", build.BuildID)
		}
		return templateError(err, "delete template build %s", build.BuildID)
	}
	klog.FromContext(ctx).Info("template build deletion accepted", "operation", "delete", "namespace", build.Namespace, "template", build.Name, "buildID", build.BuildID)
	return nil
}

// Retry Kubernetes optimistic-lock conflicts, preserving the last conflict on exhaustion.
func retryBuildConflict(ctx context.Context, backoff wait.Backoff, mutate func(context.Context) error) error {
	var lastConflict error
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		err := mutate(ctx)
		if apierrors.IsConflict(err) {
			lastConflict = err
			return false, nil
		}
		return err == nil, err
	})
	if lastConflict != nil && ctx.Err() == nil && wait.Interrupted(err) {
		return managererrors.WrapError(managererrors.ErrorUnavailable, errors.Join(err, lastConflict), "template build conflict retries exhausted: %v", lastConflict)
	}
	return err
}

// patchBuild applies changes only to the revision used to compute them.
func patchBuild(ctx context.Context, c client.Client, before, desired client.Object) error {
	return c.Patch(ctx, desired, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// pinTemplateBuild rechecks the selected Build before each claim attempt.
func (i *Infra) pinTemplateBuild(ctx context.Context, build *buildRef) (*claim.PinnedBuild, error) {
	version, err := getPinnedReadyBuild(ctx, i.Cache.GetClient(), build)
	if err != nil {
		return nil, err
	}
	revision, err := pool.RevisionHash(&version.Spec)
	if err != nil {
		return nil, templateError(err, "compute revision for build %s", version.Name)
	}
	return &claim.PinnedBuild{Version: version, Revision: revision, Metadata: templateMetadata(version, build)}, nil
}

// templateError classifies a Kubernetes failure of a template Build operation.
// Preserve existing manager error categories while adding operation context.
func templateError(err error, format string, args ...any) error {
	var classified *managererrors.Error
	code, message := managererrors.ErrorUnavailable, err.Error()
	switch {
	case errors.As(err, &classified):
		code, message = classified.Code, classified.Message
	case apierrors.IsNotFound(err):
		code = managererrors.ErrorNotFound
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		code = managererrors.ErrorConflict
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		code = managererrors.ErrorBadRequest
	}
	return managererrors.WrapError(code, err, "%s: %s", fmt.Sprintf(format, args...), message)
}

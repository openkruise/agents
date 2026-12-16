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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

// templateCacheBackoff bridges informer lag for a Build queried right after its creation.
var templateCacheBackoff = wait.Backoff{Duration: 50 * time.Millisecond, Factor: 2, Steps: 5}

func (i *Infra) CreateTemplateBuild(ctx context.Context, opts infra.CreateTemplateBuildOptions) error {
	scope, err := i.templateScopeLabels(opts.Namespace, opts.Name)
	if err != nil {
		return err
	}
	resources := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(opts.CPUCount, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(opts.MemoryMB*1024*1024, resource.BinarySI),
	}
	envelope := corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()}
	runtimes := make([]v1alpha1.RuntimeConfig, 0, len(opts.Runtimes))
	for _, name := range opts.Runtimes {
		runtimes = append(runtimes, v1alpha1.RuntimeConfig{Name: name})
	}
	version := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: opts.Namespace, Name: opts.BuildID, Labels: scope},
		Spec: v1alpha1.SandboxTemplateSpec{
			Backend: v1alpha1.SandboxTemplateBackendKubernetes,
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: sandboxtemplate.BuildContainerName, Resources: envelope}},
			}},
			Runtimes: runtimes,
		},
	}
	if err := i.Cache.GetClient().Create(ctx, version); err != nil {
		return templateError(err, "create template build %s", opts.BuildID)
	}
	return nil
}

// SupersedeTemplateBuilds requests the deletion of strictly older active
// Drafts; the ownerReference garbage collection releases their build
// sandboxes. Submission declines a superseded Draft independently.
func (i *Infra) SupersedeTemplateBuilds(ctx context.Context, opts infra.SupersedeTemplateBuildsOptions) error {
	// Watch delivery is ordered, so once this request's own Build is visible
	// every earlier sibling is too; waiting for it bridges concurrent reservations.
	var versions []v1alpha1.SandboxTemplate
	var kept *v1alpha1.SandboxTemplate
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		var err error
		versions, err = i.listTemplateBuilds(ctx, opts.Namespace, opts.Name)
		if err != nil {
			return false, err
		}
		for index := range versions {
			if versions[index].Name == opts.KeepBuildID {
				kept = &versions[index]
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return templateError(err, "list builds of template %s", opts.Name)
	}
	var result error
	for index := range versions {
		sibling := &versions[index]
		if templateReservationAfter(kept, sibling) && activeTemplateDraft(sibling) {
			result = errors.Join(result, i.deleteSupersededDraft(ctx, sibling))
		}
	}
	return result
}

// deleteSupersededDraft requests the deletion of an unsubmitted Build superseded
// by a newer reservation. The ownerReference garbage collection releases its
// build sandbox, and the UID and resourceVersion preconditions fence
// replacement and a concurrent submission the same way the controller's
// expiry deletion does.
func (i *Infra) deleteSupersededDraft(ctx context.Context, version *v1alpha1.SandboxTemplate) error {
	c := i.Cache.GetClient()
	return retryBuildMutation(ctx, retry.DefaultBackoff, "supersede", version.Name, func(ctx context.Context) error {
		current := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(version), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != version.UID || !activeTemplateDraft(current) {
			return nil
		}
		return requestBuildDeletion(ctx, c, current, "supersede")
	})
}

// supersededByNewerReservation reports whether an unsubmitted Build has a
// strictly newer-created unsubmitted sibling under the same template name.
// Equal creation timestamps never supersede: they describe same-second
// reservations that no order can distinguish.
func (i *Infra) supersededByNewerReservation(ctx context.Context, version *v1alpha1.SandboxTemplate) (bool, error) {
	versions, err := i.listTemplateBuilds(ctx, version.Namespace, version.Labels[v1alpha1.LabelTemplateName])
	if err != nil {
		return false, err
	}
	for index := range versions {
		sibling := &versions[index]
		if sibling.Name != version.Name && unsubmittedTemplateBuild(sibling) && templateReservationAfter(sibling, version) {
			return true, nil
		}
	}
	return false, nil
}

func templateReservationAfter(newer, older *v1alpha1.SandboxTemplate) bool {
	return newer.CreationTimestamp.After(older.CreationTimestamp.Time)
}

func unsubmittedTemplateBuild(version *v1alpha1.SandboxTemplate) bool {
	return version.DeletionTimestamp == nil && !sandboxtemplate.IsSubmitted(version)
}

func activeTemplateDraft(version *v1alpha1.SandboxTemplate) bool {
	if !unsubmittedTemplateBuild(version) {
		return false
	}
	switch version.Status.Phase {
	case "", v1alpha1.SandboxTemplatePhasePending, v1alpha1.SandboxTemplatePhaseInitializing:
		return true
	default:
		return false
	}
}

func (i *Infra) listTemplateBuilds(ctx context.Context, namespace, name string) ([]v1alpha1.SandboxTemplate, error) {
	return i.listBuildVersions(ctx, namespace, client.MatchingFields{fieldindex.IndexNameForTemplateName: name})
}

func (i *Infra) listBuildVersions(ctx context.Context, namespace string, selector client.ListOption) ([]v1alpha1.SandboxTemplate, error) {
	if i.Cache == nil {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "template cache unavailable")
	}
	versions := &v1alpha1.SandboxTemplateList{}
	if err := i.Cache.GetClient().List(ctx, versions, client.InNamespace(namespace), selector); err != nil {
		return nil, templateError(err, "list template builds in namespace %s", namespace)
	}
	return versions.Items, nil
}

func (i *Infra) GetTemplateBuild(ctx context.Context, opts infra.GetTemplateBuildOptions) (infra.TemplateBuild, error) {
	version, err := i.getBuildVersion(ctx, opts.Namespace, opts.Name, opts.BuildID)
	if err != nil {
		return infra.TemplateBuild{}, err
	}
	return templateBuildFromVersion(version), nil
}

func templateBuildOptions(steps []sandboxtemplate.BuildStep) *v1alpha1.SandboxTemplateBuildOptions {
	if len(steps) == 0 {
		return nil
	}
	options := &v1alpha1.SandboxTemplateBuildOptions{Steps: make([]v1alpha1.TemplateBuildStep, len(steps))}
	for index, step := range steps {
		if cmd := step.Command; cmd != nil {
			options.Steps[index].Command = &v1alpha1.TemplateBuildCommand{
				Command: cmd.Command, User: cmd.User, Cwd: cmd.Cwd, Env: cmd.Env,
			}
		}
		if file := step.Copy; file != nil {
			options.Steps[index].Copy = &v1alpha1.TemplateBuildCopy{
				Src: file.Src, Dest: file.Dest, User: file.User, Mode: file.Mode, FilesHash: file.FilesHash,
			}
		}
	}
	return options.DeepCopy()
}

// Match names without changing the runtime order stored at reservation.
func matchesReservedRuntimes(reserved []v1alpha1.RuntimeConfig, requested []string) bool {
	if len(reserved) != len(requested) {
		return false
	}
	counts := make(map[string]int, len(reserved))
	for _, runtime := range reserved {
		counts[runtime.Name]++
	}
	for _, name := range requested {
		if counts[name] == 0 {
			return false
		}
		counts[name]--
	}
	return true
}

func (i *Infra) SubmitTemplateBuild(ctx context.Context, opts infra.SubmitTemplateBuildOptions) error {
	err := retryBuildConflict(ctx, retry.DefaultBackoff, func(ctx context.Context) error {
		version, err := i.getBuildVersion(ctx, opts.Namespace, opts.Name, opts.BuildID)
		if err != nil {
			return err
		}
		alreadySubmitted := sandboxtemplate.IsSubmitted(version)
		if !alreadySubmitted {
			if !activeTemplateDraft(version) {
				return managererrors.NewError(managererrors.ErrorConflict, "template build %s is not an active Draft (%s)", opts.BuildID, version.Status.Phase)
			}
			superseded, err := i.supersededByNewerReservation(ctx, version)
			if err != nil {
				return err
			}
			if superseded {
				return managererrors.NewError(managererrors.ErrorConflict, "template build %s was superseded by a newer reservation", opts.BuildID)
			}
		}
		if len(opts.Runtimes) > 0 && !matchesReservedRuntimes(version.Spec.Runtimes, opts.Runtimes) {
			return managererrors.NewError(managererrors.ErrorConflict, "reserved runtimes are immutable")
		}
		desired := version.DeepCopy()
		container := sandboxtemplate.BusinessContainer(desired.Spec.Template)
		if container == nil {
			return managererrors.NewError(managererrors.ErrorBadRequest, "template build %s has no %s container", opts.BuildID, sandboxtemplate.BuildContainerName)
		}
		container.Image = opts.Image
		desired.Spec.BuildOptions = templateBuildOptions(opts.Steps)
		desired.Spec.Checkpoint, desired.Spec.PersistentContents = nil, nil
		if opts.CaptureFilesystem {
			desired.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
			desired.Spec.PersistentContents = []string{v1alpha1.PersistentContentFilesystem}
		}
		desired.Spec.ArtifactsAcceleration = nil
		if opts.AccelerateArtifacts {
			desired.Spec.ArtifactsAcceleration = &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}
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
		klog.FromContext(ctx).Info("template build submitted", "namespace", desired.Namespace, "template", opts.Name, "buildID", desired.Name, "generation", desired.Generation)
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

// A scoped cache rejects reads in other namespaces. Discovery should see no
// Builds there, while an unscoped list still covers all watched namespaces.
func (i *Infra) outsideBuildCache(namespace string) bool {
	return i.sandboxNamespace != "" && namespace != "" && namespace != i.sandboxNamespace
}

func (i *Infra) FindReadyTemplateBuild(ctx context.Context, namespace, buildID string) (*infra.TemplateBuild, error) {
	if i.outsideBuildCache(namespace) {
		return nil, nil
	}
	version := &v1alpha1.SandboxTemplate{}
	if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: namespace, Name: buildID}, version); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, templateError(err, "get template build %s", buildID)
	}
	if !sandboxtemplate.IsBuildVersion(version) {
		return nil, nil
	}
	if !isBuildDeliverable(version) {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s is not Ready", buildID)
	}
	build := templateBuildFromVersion(version)
	return &build, nil
}

func (i *Infra) ListTemplateBuildCandidates(ctx context.Context, namespace, name string) ([]infra.TemplateBuildCandidate, error) {
	if i.outsideBuildCache(namespace) {
		return nil, nil
	}
	versions, err := i.listTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	candidates := make([]infra.TemplateBuildCandidate, len(versions))
	for index := range versions {
		version := &versions[index]
		candidate := &candidates[index]
		*candidate = infra.TemplateBuildCandidate{
			BuildID:     version.Name,
			UID:         string(version.UID),
			CreatedAt:   version.CreationTimestamp.Time,
			Deliverable: isBuildDeliverable(version),
		}
		if candidate.Deliverable && len(version.Status.Artifacts) > 0 {
			candidate.CheckpointID = version.Status.Artifacts[0].Value
		}
	}
	return candidates, nil
}

// getBuildVersion reads a non-deleting Build Version, of the named template when name is set.
func (i *Infra) getBuildVersion(ctx context.Context, namespace, name, buildID string) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	var getErr error
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		getErr = i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: namespace, Name: buildID}, version)
		return getErr == nil, client.IgnoreNotFound(getErr)
	})
	if err != nil {
		if getErr != nil && ctx.Err() == nil {
			err = getErr
		}
		return nil, templateError(err, "get template build %s", buildID)
	}
	current := version.Labels[v1alpha1.LabelTemplateName]
	if current == "" || (name != "" && current != name) || version.DeletionTimestamp != nil {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", buildID)
	}
	return version, nil
}

// templateScopeLabels returns Version labels that keep both it and its Build Sandbox in the cache scope.
func (i *Infra) templateScopeLabels(namespace, name string) (map[string]string, error) {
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
		switch requirement.Operator() {
		case selection.Equals, selection.DoubleEquals, selection.In:
			scope[requirement.Key()] = requirement.Values().List()[0]
		case selection.Exists:
			if _, ok := scope[requirement.Key()]; !ok {
				scope[requirement.Key()] = v1alpha1.True
			}
		}
	}
	// The controller removes the logical template name from the Sandbox labels.
	delete(scope, v1alpha1.LabelTemplateName)
	if !selector.Matches(labels.Set(scope)) || scope[v1alpha1.LabelSandboxIsClaimed] == v1alpha1.True {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "Sandbox label selector cannot select template build resources")
	}
	scope[v1alpha1.LabelTemplateName] = name
	if !selector.Matches(labels.Set(scope)) {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "Sandbox label selector cannot select template Versions")
	}
	return scope, nil
}

// isBuildDeliverable reports a Ready Build whose published definition or artifact can be delivered.
func isBuildDeliverable(version *v1alpha1.SandboxTemplate) bool {
	if !sandboxtemplate.IsSubmitted(version) || version.DeletionTimestamp != nil ||
		version.Status.Phase != v1alpha1.SandboxTemplatePhaseReady ||
		version.Status.ObservedGeneration != version.Generation {
		return false
	}
	options := version.Spec.BuildOptions
	if len(version.Status.Artifacts) == 0 {
		// Captured definitions must not cold-start from their pre-provisioning image.
		return (version.Spec.Checkpoint == nil || !version.Spec.Checkpoint.Enable) && (options == nil || len(options.Steps) == 0)
	}
	return len(version.Status.Artifacts) == 1 &&
		version.Status.Artifacts[0].Type == v1alpha1.SandboxTemplateArtifactCheckpoint && version.Status.Artifacts[0].Value != ""
}

func templateBuildFromVersion(version *v1alpha1.SandboxTemplate) infra.TemplateBuild {
	submitted := sandboxtemplate.IsSubmitted(version)
	build := infra.TemplateBuild{
		Namespace:   version.Namespace,
		Name:        version.Labels[v1alpha1.LabelTemplateName],
		BuildID:     version.Name,
		UID:         string(version.UID),
		Submitted:   submitted,
		Deliverable: isBuildDeliverable(version),
		Phase:       string(version.Status.Phase),
		Deleting:    version.DeletionTimestamp != nil,
		CreatedAt:   version.CreationTimestamp.Time,
	}
	if version.Spec.Template != nil {
		containers := version.Spec.Template.Spec.Containers
		build.Resources = claim.CalculateResourceFromContainers(containers)
		if len(containers) == 1 {
			resources := containers[0].Resources
			cpu, cpuExact := resources.Requests.Cpu().AsInt64()
			memory, memoryExact := resources.Requests.Memory().AsInt64()
			build.ProjectionValid = equality.Semantic.DeepEqual(resources.Requests, resources.Limits) &&
				cpuExact && memoryExact && cpu > 0 && memory > 0 && memory%(1024*1024) == 0
		}
	}
	if version.Status.ObservedGeneration != version.Generation {
		build.Phase = ""
	} else if condition := meta.FindStatusCondition(version.Status.Conditions, v1alpha1.SandboxTemplateConditionBuildReady); condition != nil {
		build.Message = condition.Message
		if !condition.LastTransitionTime.IsZero() && (build.Phase == string(v1alpha1.SandboxTemplatePhaseReady) || build.Phase == string(v1alpha1.SandboxTemplatePhaseFailed)) {
			finishedAt := condition.LastTransitionTime.Time
			build.FinishedAt = &finishedAt
		}
	}
	for _, artifact := range version.Status.Artifacts {
		if artifact.Type == v1alpha1.SandboxTemplateArtifactCheckpoint {
			build.CheckpointID = artifact.Value
		}
	}
	return build
}

// getPinnedReadyVersion checks the pinned Version without writing to it.
func getPinnedReadyVersion(ctx context.Context, c client.Client, build *infra.TemplateBuild) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}, version); err != nil {
		return nil, templateError(err, "get template build %s", build.BuildID)
	}
	if !isBuildDeliverable(version) {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s is no longer Ready", build.Name, build.BuildID)
	}
	current := templateBuildFromVersion(version)
	if current.UID != build.UID || current.Name != build.Name || current.CheckpointID != build.CheckpointID {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s identity changed", build.Name, build.BuildID)
	}
	return version, nil
}

// fenceTemplateBuild checks the pinned Version against the API server through
// a conditional no-op patch. Call it immediately before and after creation;
// the earlier preparation is read-only.
func fenceTemplateBuild(ctx context.Context, c client.Client, build *infra.TemplateBuild) error {
	version, err := getPinnedReadyVersion(ctx, c, build)
	if err != nil {
		return err
	}
	if err := patchBuild(ctx, c, version, version.DeepCopy()); err != nil {
		if apierrors.IsConflict(err) {
			return claim.RetriableError{Message: fmt.Sprintf("template build %s changed during delivery: %s", build.BuildID, err)}
		}
		return templateError(err, "fence template build %s", build.BuildID)
	}
	return nil
}

// newSandboxFromTemplateBuild prepares a cold-start instance from a static Ready Version.
func newSandboxFromTemplateBuild(ctx context.Context, build *infra.TemplateBuild, source string, cache infracache.Provider) (*claim.Sandbox, error) {
	if build.CheckpointID != "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "captured template build %s must be restored from its checkpoint", build.BuildID)
	}
	version, err := getPinnedReadyVersion(ctx, cache.GetClient(), build)
	if err != nil {
		return nil, err
	}
	sbx, err := newSandboxFromTemplate(infra.CloneSandboxOptions{ControlPlaneSource: source, TemplateBuild: build}, version, cache)
	if err != nil {
		return nil, err
	}
	return claim.NewSandbox(sbx.Sandbox, cache), nil
}

func withBuildClaimHooks(opts claim.Options, build infra.TemplateBuild, cache infracache.Provider) claim.Options {
	source := opts.ControlPlaneSource
	opts.PrepareNewSandbox = func(ctx context.Context) (*claim.Sandbox, error) {
		return newSandboxFromTemplateBuild(ctx, &build, source, cache)
	}
	opts.CheckSource = func(ctx context.Context) error {
		return fenceTemplateBuild(ctx, cache.GetClient(), &build)
	}
	return opts
}

// validateTemplateBuildCheckpoint verifies the checkpoint CR the clone path
// fetched by name is still this Version's succeeded capture. The caller has
// already matched the fresh Version against the build (getPinnedReadyVersion)
// and fetched the CR at the published artifact's key, so only the checkpoint's
// own identity and usability remain to check here.
func validateTemplateBuildCheckpoint(version *v1alpha1.SandboxTemplate, build *infra.TemplateBuild, checkpoint *v1alpha1.Checkpoint) error {
	if owner := sandboxtemplate.VersionOwnerReference(checkpoint); owner == nil || owner.UID != version.UID ||
		checkpoint.Status.CheckpointId != build.CheckpointID {
		return managererrors.NewError(managererrors.ErrorNotFound, "checkpoint of build %s is not this Version's capture", build.BuildID)
	}
	if checkpoint.DeletionTimestamp != nil || checkpoint.Status.Phase != v1alpha1.CheckpointSucceeded {
		return managererrors.NewError(managererrors.ErrorNotFound, "checkpoint of build %s is not consumable", build.BuildID)
	}
	return nil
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

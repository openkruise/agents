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

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

// A scoped cache rejects reads in other namespaces. Discovery should see no
// Builds there, while an unscoped list still covers all watched namespaces.
func (i *Infra) outsideBuildCache(namespace string) bool {
	return i.sandboxNamespace != "" && namespace != "" && namespace != i.sandboxNamespace
}

// An empty name lists all Build groups. Named lookups use the template index.
func (i *Infra) listTemplateBuilds(ctx context.Context, namespace, name string) ([]v1alpha1.SandboxTemplate, error) {
	if i.Cache == nil {
		return nil, managererrors.ErrTemplateCacheUnavailable
	}
	var selector client.ListOption = client.HasLabels{v1alpha1.LabelTemplateName}
	if name != "" {
		selector = client.MatchingFields{fieldindex.IndexNameForTemplateName: name}
	}
	versions := &v1alpha1.SandboxTemplateList{}
	if err := i.Cache.GetClient().List(ctx, versions, client.InNamespace(namespace), selector); err != nil {
		return nil, templateError(err, "list template builds in namespace %s", namespace)
	}
	return versions.Items, nil
}

func (i *Infra) ListTemplateBuilds(ctx context.Context, namespace, name string) ([]infra.TemplateBuild, error) {
	if i.outsideBuildCache(namespace) {
		return nil, nil
	}
	versions, err := i.listTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	builds := make([]infra.TemplateBuild, 0, len(versions))
	for index := range versions {
		if version := &versions[index]; sandboxtemplate.IsBuildVersion(version) {
			builds = append(builds, templateBuildFromVersion(version))
		}
	}
	return builds, nil
}

func (i *Infra) GetTemplateBuild(ctx context.Context, opts infra.GetTemplateBuildOptions) (infra.TemplateBuild, error) {
	version, err := i.getBuildVersion(ctx, opts.Namespace, opts.Name, opts.BuildID)
	if err != nil {
		return infra.TemplateBuild{}, err
	}
	return templateBuildFromVersion(version), nil
}

// getBuildVersion reads a non-deleting Build Version, of the named template when name is set.
func (i *Infra) getBuildVersion(ctx context.Context, namespace, name, buildID string) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	key := client.ObjectKey{Namespace: namespace, Name: buildID}
	if err := waitForBuildObject(ctx, i.Cache.GetClient(), key, version); err != nil {
		return nil, templateError(err, "get template build %s", buildID)
	}
	current := version.Labels[v1alpha1.LabelTemplateName]
	if current == "" || (name != "" && current != name) || version.DeletionTimestamp != nil {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", buildID)
	}
	return version, nil
}

// waitForBuildObject bridges informer lag and preserves the last NotFound
// when the retry budget expires. Cancellation still takes precedence.
func waitForBuildObject(ctx context.Context, c client.Client, key client.ObjectKey, obj client.Object) error {
	var getErr error
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		getErr = c.Get(ctx, key, obj)
		return getErr == nil, client.IgnoreNotFound(getErr)
	})
	if getErr != nil && ctx.Err() == nil {
		return getErr
	}
	return err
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
	build := templateBuildFromVersion(version)
	if !build.Deliverable {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s is not Ready", buildID)
	}
	return &build, nil
}

func (i *Infra) ListTemplateBuildCandidates(ctx context.Context, namespace, name string) ([]infra.TemplateBuildCandidate, error) {
	if name == "" || i.outsideBuildCache(namespace) {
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
		candidate.BuildID, candidate.UID = version.Name, string(version.UID)
		candidate.CreatedAt = version.CreationTimestamp.Time
		_, candidate.Deliverable = buildReadiness(version)
		if candidate.Deliverable {
			candidate.CheckpointID = templateCheckpointID(version)
		}
	}
	return candidates, nil
}

// buildReadiness distinguishes a submitted definition from one ready for delivery.
func buildReadiness(version *v1alpha1.SandboxTemplate) (submitted, deliverable bool) {
	submitted = sandboxtemplate.IsSubmitted(version)
	if !submitted || version.DeletionTimestamp != nil || version.Status.Phase != v1alpha1.SandboxTemplatePhaseReady ||
		version.Status.ObservedGeneration != version.Generation {
		return submitted, false
	}
	artifacts := version.Status.Artifacts
	if len(artifacts) == 0 {
		// Captured definitions must not cold-start from their pre-provisioning image.
		cp, opts := version.Spec.Checkpoint, version.Spec.BuildOptions
		return true, (cp == nil || !cp.Enable) && (opts == nil || len(opts.Steps) == 0)
	}
	return true, len(artifacts) == 1 && artifacts[0].Type == v1alpha1.SandboxTemplateArtifactCheckpoint && artifacts[0].Value != ""
}

func templateBuildFromVersion(version *v1alpha1.SandboxTemplate) infra.TemplateBuild {
	build := infra.TemplateBuild{
		Namespace:    version.Namespace,
		Name:         version.Labels[v1alpha1.LabelTemplateName],
		BuildID:      version.Name,
		UID:          string(version.UID),
		CheckpointID: templateCheckpointID(version),
		Phase:        string(version.Status.Phase),
		Deleting:     version.DeletionTimestamp != nil,
		CreatedAt:    version.CreationTimestamp.Time,
	}
	build.Submitted, build.Deliverable = buildReadiness(version)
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
		build.LastTransitionTime = condition.LastTransitionTime.Time
		if !condition.LastTransitionTime.IsZero() && (build.Phase == string(v1alpha1.SandboxTemplatePhaseReady) || build.Phase == string(v1alpha1.SandboxTemplatePhaseFailed)) {
			finishedAt := build.LastTransitionTime
			build.FinishedAt = &finishedAt
		}
	}
	return build
}

func templateCheckpointID(version *v1alpha1.SandboxTemplate) string {
	var id string
	for _, artifact := range version.Status.Artifacts {
		if artifact.Type == v1alpha1.SandboxTemplateArtifactCheckpoint {
			id = artifact.Value
		}
	}
	return id
}

// getPinnedReadyVersion checks the pinned Version without writing to it.
func getPinnedReadyVersion(ctx context.Context, c client.Client, build *infra.TemplateBuild) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}, version); err != nil {
		return nil, templateError(err, "get template build %s", build.BuildID)
	}
	if _, ready := buildReadiness(version); !ready {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s is no longer Ready", build.Name, build.BuildID)
	}
	if string(version.UID) != build.UID || version.Labels[v1alpha1.LabelTemplateName] != build.Name || templateCheckpointID(version) != build.CheckpointID {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s identity changed", build.Name, build.BuildID)
	}
	return version, nil
}

func getTemplateBuildCheckpoint(ctx context.Context, c client.Client, opts infra.CloneSandboxOptions) (*v1alpha1.SandboxTemplate, *v1alpha1.Checkpoint, error) {
	// Ready Versions publish the exact Checkpoint resource name.
	build := opts.TemplateBuild
	if opts.Namespace != build.Namespace || opts.CheckPointID != build.CheckpointID || build.CheckpointID == "" {
		return nil, nil, managererrors.NewError(managererrors.ErrorBadRequest, "clone options do not match the resolved template Build")
	}
	version, err := getPinnedReadyVersion(ctx, c, build)
	if err != nil {
		return nil, nil, err
	}
	if len(version.Status.Artifacts) != 1 || version.Status.Artifacts[0].Name == "" {
		return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s has no checkpoint artifact", build.BuildID)
	}
	cp := &v1alpha1.Checkpoint{}
	key := client.ObjectKey{Namespace: version.Namespace, Name: version.Status.Artifacts[0].Name}
	if err := waitForBuildObject(ctx, c, key, cp); err != nil {
		return nil, nil, templateError(err, "get template build checkpoint %s", key.Name)
	}
	if err := validateTemplateBuildCheckpoint(version, build, cp); err != nil {
		return nil, nil, err
	}
	return version, cp, nil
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

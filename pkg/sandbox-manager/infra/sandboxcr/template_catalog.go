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
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	k8sresource "github.com/openkruise/agents/pkg/sandboxresource/kubernetes"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

var _ infra.TemplateBuildProvider = (*Infra)(nil)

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

func (i *Infra) ListTemplateCatalog(ctx context.Context, namespace, name string) ([]infra.TemplateEntry, error) {
	builds, err := i.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	entries := make([]infra.TemplateEntry, 0)
	groups := make(map[[2]string]int)
	for _, build := range builds {
		if build.Deleting {
			continue
		}
		key := [2]string{build.Namespace, build.Name}
		index, ok := groups[key]
		if !ok {
			groups[key] = len(entries)
			entries = append(entries, infra.TemplateEntry{
				Build:       build,
				LatestBuild: build,
				CreatedAt:   build.CreatedAt,
				BuildCount:  1,
			})
			continue
		}
		entry := &entries[index]
		if catalogBuildPreferred(build, entry.Build) {
			entry.Build = build
		}
		if newerTemplateBuild(build.CreatedAt, build.BuildID, entry.LatestBuild.CreatedAt, entry.LatestBuild.BuildID) {
			entry.LatestBuild = build
		}
		if build.CreatedAt.Before(entry.CreatedAt) {
			entry.CreatedAt = build.CreatedAt
		}
		entry.BuildCount++
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].Build.Name != entries[b].Build.Name {
			return entries[a].Build.Name < entries[b].Build.Name
		}
		return entries[a].Build.Namespace < entries[b].Build.Namespace
	})
	return entries, nil
}

func newerTemplateBuild(createdAt time.Time, id string, currentCreatedAt time.Time, currentID string) bool {
	return createdAt.After(currentCreatedAt) || createdAt.Equal(currentCreatedAt) && id > currentID
}

func catalogBuildPreferred(candidate, current infra.TemplateBuild) bool {
	if candidate.Deliverable != current.Deliverable {
		return candidate.Deliverable
	}
	return newerTemplateBuild(candidate.CreatedAt, candidate.BuildID, current.CreatedAt, current.BuildID)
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
	key := client.ObjectKey{Namespace: namespace, Name: buildID}
	version, err := i.Cache.GetVisibleSandboxTemplate(ctx, key)
	if err != nil {
		return nil, templateError(err, "get template build %s", buildID)
	}
	current := version.Labels[v1alpha1.LabelTemplateName]
	if current == "" || (name != "" && current != name) || version.DeletionTimestamp != nil {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", buildID)
	}
	return version, nil
}

// ResolveTemplateBuild projects the selected version for a detail lookup.
func (i *Infra) ResolveTemplateBuild(ctx context.Context, namespace, source string) (*infra.TemplateBuild, error) {
	version, err := i.selectReadyTemplateBuild(ctx, namespace, source)
	if err != nil || version == nil {
		return nil, err
	}
	build := templateBuildFromVersion(version)
	return &build, nil
}

func (i *Infra) resolveBuildRef(ctx context.Context, namespace, source string) (*buildRef, error) {
	version, err := i.selectReadyTemplateBuild(ctx, namespace, source)
	if err != nil || version == nil {
		return nil, err
	}
	build := buildRefFromVersion(version)
	return &build, nil
}

// selectReadyTemplateBuild keeps lookup independent of the template resource projection.
func (i *Infra) selectReadyTemplateBuild(ctx context.Context, namespace, source string) (*v1alpha1.SandboxTemplate, error) {
	if source == "" || i.outsideBuildCache(namespace) {
		return nil, nil
	}
	if templatebuild.ValidID(source) {
		version := &v1alpha1.SandboxTemplate{}
		err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: namespace, Name: source}, version)
		switch {
		case err == nil && sandboxtemplate.IsBuildVersion(version):
			if _, ready := buildReadiness(version); !ready {
				return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s is not Ready", source)
			}
			return version, nil
		case err != nil && !apierrors.IsNotFound(err):
			return nil, templateError(err, "get template build %s", source)
		}
		// With no exact Build match, the source can still be a template name.
	}
	versions, err := i.listTemplateBuilds(ctx, namespace, source)
	if err != nil || len(versions) == 0 {
		return nil, err
	}
	var selected *v1alpha1.SandboxTemplate
	for index := range versions {
		version := &versions[index]
		if _, ready := buildReadiness(version); !ready {
			continue
		}
		if selected == nil || newerTemplateBuild(version.CreationTimestamp.Time, version.Name, selected.CreationTimestamp.Time, selected.Name) {
			selected = version
		}
	}
	if selected == nil {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", source)
	}
	// A detail lookup also uses this selection. Report an observed change
	// to the selected Build instead of returning its stale catalog entry.
	build := buildRefFromVersion(selected)
	return getPinnedReadyVersion(ctx, i.Cache.GetClient(), &build)
}

// buildReadiness keeps progress separate from the eligibility of the published artifacts.
func buildReadiness(version *v1alpha1.SandboxTemplate) (templatebuild.State, bool) {
	phase := version.Status.Phase
	switch {
	case version.Status.ObservedGeneration != version.Generation:
		return templatebuild.Pending, false
	case phase == v1alpha1.SandboxTemplatePhaseFailed:
		return templatebuild.Failed, false
	case phase == "" || phase == v1alpha1.SandboxTemplatePhasePending || !sandboxtemplate.IsSubmitted(version):
		return templatebuild.Pending, false
	case phase != v1alpha1.SandboxTemplatePhaseReady:
		return templatebuild.Running, false
	case version.DeletionTimestamp != nil:
		return templatebuild.Ready, false
	}
	artifacts := version.Status.Artifacts
	if len(artifacts) == 0 {
		// Captured definitions must not cold-start from their pre-provisioning image.
		cp, opts := version.Spec.Checkpoint, version.Spec.BuildOptions
		return templatebuild.Ready, (cp == nil || !cp.Enable) && (opts == nil || len(opts.Steps) == 0)
	}
	return templatebuild.Ready, len(artifacts) == 1 && artifacts[0].Type == v1alpha1.SandboxTemplateArtifactCheckpoint && artifacts[0].Value != ""
}

// buildRef pins the native Version and its published capture for one creation.
type buildRef struct {
	Namespace    string
	Name         string
	BuildID      string
	UID          string
	CheckpointID string
}

func buildRefFromVersion(version *v1alpha1.SandboxTemplate) buildRef {
	return buildRef{
		Namespace:    version.Namespace,
		Name:         version.Labels[v1alpha1.LabelTemplateName],
		BuildID:      version.Name,
		UID:          string(version.UID),
		CheckpointID: templateCheckpointID(version),
	}
}

func templateBuildFromVersion(version *v1alpha1.SandboxTemplate) infra.TemplateBuild {
	build := infra.TemplateBuild{
		Namespace: version.Namespace,
		Name:      version.Labels[v1alpha1.LabelTemplateName],
		BuildID:   version.Name,
		Revision:  string(version.UID),
		Deleting:  version.DeletionTimestamp != nil,
		CreatedAt: version.CreationTimestamp.Time,
	}
	build.State, build.Deliverable = buildReadiness(version)
	build.Resources = k8sresource.ResourceUnits(version.Spec.Template)
	if version.Status.ObservedGeneration != version.Generation {
		return build
	}
	if condition := meta.FindStatusCondition(version.Status.Conditions, v1alpha1.SandboxTemplateConditionBuildReady); condition != nil {
		build.Message = condition.Message
		build.LastTransitionTime = condition.LastTransitionTime.Time
		if !condition.LastTransitionTime.IsZero() && (build.State == templatebuild.Ready || build.State == templatebuild.Failed) {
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
func getPinnedReadyVersion(ctx context.Context, c client.Client, build *buildRef) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}, version); err != nil {
		return nil, templateError(err, "get template build %s", build.BuildID)
	}
	if _, ready := buildReadiness(version); !ready {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s is no longer Ready", build.Name, build.BuildID)
	}
	if buildRefFromVersion(version) != *build {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s identity changed", build.Name, build.BuildID)
	}
	return version, nil
}

func getTemplateBuildCheckpoint(ctx context.Context, cache infracache.Provider, build *buildRef) (*v1alpha1.SandboxTemplate, *v1alpha1.Checkpoint, error) {
	// Ready Versions publish the exact Checkpoint resource name.
	version, err := getPinnedReadyVersion(ctx, cache.GetClient(), build)
	if err != nil {
		return nil, nil, err
	}
	if len(version.Status.Artifacts) != 1 || version.Status.Artifacts[0].Name == "" {
		return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s has no checkpoint artifact", build.BuildID)
	}
	key := client.ObjectKey{Namespace: version.Namespace, Name: version.Status.Artifacts[0].Name}
	cp, err := cache.GetVisibleCheckpoint(ctx, key)
	if err != nil {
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
func validateTemplateBuildCheckpoint(version *v1alpha1.SandboxTemplate, build *buildRef, checkpoint *v1alpha1.Checkpoint) error {
	if owner := sandboxtemplate.VersionOwnerReference(checkpoint); owner == nil || owner.UID != version.UID ||
		checkpoint.Status.CheckpointId != build.CheckpointID {
		return managererrors.NewError(managererrors.ErrorNotFound, "checkpoint of build %s is not this Version's capture", build.BuildID)
	}
	if checkpoint.DeletionTimestamp != nil || checkpoint.Status.Phase != v1alpha1.CheckpointSucceeded {
		return managererrors.NewError(managererrors.ErrorNotFound, "checkpoint of build %s is not consumable", build.BuildID)
	}
	return nil
}

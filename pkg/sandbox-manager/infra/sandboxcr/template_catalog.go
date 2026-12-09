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
	"errors"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	"github.com/openkruise/agents/pkg/utils/logs"
)

var _ infra.TemplateBuildProvider = (*Infra)(nil)

// The st- prefix belongs to the Kubernetes Version name only.
const buildVersionPrefix = "st-"

func buildIDFromVersion(version *v1alpha1.SandboxTemplate) string {
	return strings.TrimPrefix(version.Name, buildVersionPrefix)
}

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
	key := client.ObjectKey{Namespace: namespace, Name: buildVersionPrefix + buildID}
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

func (i *Infra) FindReadyTemplateBuild(ctx context.Context, namespace, buildID string) (*infra.TemplateBuild, error) {
	if i.outsideBuildCache(namespace) {
		return nil, nil
	}
	version := &v1alpha1.SandboxTemplate{}
	if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: namespace, Name: buildVersionPrefix + buildID}, version); err != nil {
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

func (i *Infra) ListTemplateBuildCandidates(ctx context.Context, namespace, name, tag string) ([]infra.TemplateBuildCandidate, error) {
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
		candidate.BuildID = buildIDFromVersion(version)
		candidate.UID = string(version.UID)
		candidate.AssignedAt = version.CreationTimestamp.Time
		_, candidate.Deliverable = buildReadiness(version)
		if candidate.Deliverable && tag != "" {
			candidate.AssignedAt, candidate.Deliverable = templateTags(version)[tag]
		}
		if candidate.Deliverable {
			candidate.CheckpointID = templateCheckpointID(version)
		}
	}
	return candidates, nil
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

func templateBuildFromVersion(version *v1alpha1.SandboxTemplate) infra.TemplateBuild {
	build := infra.TemplateBuild{
		Namespace:    version.Namespace,
		Name:         version.Labels[v1alpha1.LabelTemplateName],
		BuildID:      buildIDFromVersion(version),
		UID:          string(version.UID),
		CheckpointID: templateCheckpointID(version),
		Deleting:     version.DeletionTimestamp != nil,
		CreatedAt:    version.CreationTimestamp.Time,
		Tags:         templateTags(version),
	}
	build.State, build.Deliverable = buildReadiness(version)
	if version.Spec.Template != nil {
		containers := version.Spec.Template.Spec.Containers
		build.Resources = claim.CalculateResourceFromContainers(containers)
		build.ProjectionValid = supportsCatalogResources(containers)
	}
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

// Catalog resource fields describe one container in whole CPUs and MiB.
func supportsCatalogResources(containers []corev1.Container) bool {
	if len(containers) != 1 {
		return false
	}
	resources := containers[0].Resources
	cpu, cpuExact := resources.Requests.Cpu().AsInt64()
	memory, memoryExact := resources.Requests.Memory().AsInt64()
	return equality.Semantic.DeepEqual(resources.Requests, resources.Limits) &&
		cpuExact && cpu > 0 && memoryExact && memory > 0 && memory%(1024*1024) == 0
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
	if err := c.Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: buildVersionPrefix + build.BuildID}, version); err != nil {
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

func getTemplateBuildCheckpoint(ctx context.Context, cache infracache.Provider, opts infra.CloneSandboxOptions) (*v1alpha1.SandboxTemplate, *v1alpha1.Checkpoint, error) {
	// Ready Versions publish the exact Checkpoint resource name.
	build := opts.TemplateBuild
	if opts.Namespace != build.Namespace || opts.CheckPointID != build.CheckpointID || build.CheckpointID == "" {
		return nil, nil, managererrors.NewError(managererrors.ErrorBadRequest, "clone options do not match the resolved template Build")
	}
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

// Reassigning a tag to a previous holder moves it back to that Build.
func (i *Infra) AssignTemplateBuildTags(ctx context.Context, build infra.TemplateBuild, tags []string) error {
	v, err := i.getBuildVersion(ctx, build.Namespace, build.Name, build.BuildID)
	if err != nil {
		return err
	}
	changed, err := i.updateBuildTags(ctx, v, tags, nil)
	if changed {
		tagChangeLogger(ctx, build.Namespace, build.Name, tags).Info("template tags assigned", "buildID", build.BuildID)
	}
	return err
}

func tagChangeLogger(ctx context.Context, namespace, name string, tags []string) klog.Logger {
	log := klog.FromContext(ctx).WithValues("namespace", namespace, "template", name, "tagCount", len(tags))
	// Tags are free-form. Only include the name for a single short tag.
	if len(tags) == 1 && len(tags[0]) <= 64 {
		log = log.WithValues("tag", logs.SanitizeValue(tags[0]))
	}
	return log
}

// templateTags parses the tag annotation of a Build Version. A missing or
// malformed annotation reads as no tags; only Manager-side paths write it.
func templateTags(v *v1alpha1.SandboxTemplate) map[string]time.Time {
	raw := v.Annotations[sandboxtemplate.TemplateTagsAnnotation]
	if raw == "" {
		return nil
	}
	var tags map[string]time.Time
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		return nil
	}
	return tags
}

// setTemplateTags writes a caller-owned Version. Tags assigned together share a timestamp.
func setTemplateTags(v *v1alpha1.SandboxTemplate, held map[string]time.Time, assign []string) error {
	if len(held) == 0 && len(assign) == 0 {
		delete(v.Annotations, sandboxtemplate.TemplateTagsAnnotation)
		return nil
	}
	if held == nil {
		held = make(map[string]time.Time, len(assign))
	}
	now := time.Now()
	for _, tag := range assign {
		held[tag] = now
	}
	encoded, err := json.Marshal(held)
	if err != nil {
		return managererrors.WrapError(managererrors.ErrorBadRequest, err, "encode template build %s tags", buildIDFromVersion(v))
	}
	metav1.SetMetaDataAnnotation(&v.ObjectMeta, sandboxtemplate.TemplateTagsAnnotation, string(encoded))
	return nil
}

// RemoveTemplateBuildTags clears every live holder, including Drafts. Clearing
// only the latest assignment would make an older holder win again.
func (i *Infra) RemoveTemplateBuildTags(ctx context.Context, namespace, name string, tags []string) error {
	// An empty name or namespace would broaden the list beyond the requested group.
	if name == "" || namespace == "" {
		return managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", name)
	}
	versions, err := i.listTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return err
	}
	log := tagChangeLogger(ctx, namespace, name, tags)
	var live, updated, failed int
	var result error
	for idx := range versions {
		v := &versions[idx]
		if v.DeletionTimestamp != nil {
			continue
		}
		live++
		if v.Annotations[sandboxtemplate.TemplateTagsAnnotation] == "" {
			continue
		}
		changed, err := i.updateBuildTags(ctx, v, nil, tags)
		if err != nil && managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
			failed++
			result = errors.Join(result, err)
		}
		if changed {
			updated++
			log.V(logs.DebugLogLevel).Info("template tags removed from build", "buildID", buildIDFromVersion(v))
		}
	}
	if live == 0 {
		return managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", name)
	}
	log.Info("template tag removal result", "liveBuilds", live, "updatedBuilds", updated, "failedBuilds", failed)
	return result
}

// Count a Version only after a successful patch. Reread it only on conflict.
func (i *Infra) updateBuildTags(ctx context.Context, initial *v1alpha1.SandboxTemplate, assign, remove []string) (bool, error) {
	c := i.Cache.GetClient()
	v := initial
	changed := false
	err := retryBuildConflict(ctx, retry.DefaultBackoff, func(ctx context.Context) error {
		if v == nil {
			v = &v1alpha1.SandboxTemplate{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(initial), v); err != nil {
				return err
			}
			if v.UID != initial.UID || v.DeletionTimestamp != nil {
				return managererrors.NewError(managererrors.ErrorNotFound, "template build %s no longer exists", initial.Name)
			}
		}
		held := templateTags(v)
		before := len(held)
		for _, tag := range remove {
			delete(held, tag)
		}
		if len(assign) == 0 && before == len(held) {
			return nil
		}
		desired := v.DeepCopy()
		if err := setTemplateTags(desired, held, assign); err != nil {
			return err
		}
		if err := patchBuild(ctx, c, v, desired); err != nil {
			v = nil
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, templateError(err, "update tags on template build %s", buildIDFromVersion(initial))
	}
	return changed, nil
}

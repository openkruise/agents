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
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxresource/podresource"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	"github.com/openkruise/agents/pkg/utils/logs"
)

var _ infra.TemplateBuildProvider = (*Infra)(nil)

// Each Build is stored in one SandboxTemplate resource (the Version).
// Its name is st-<buildID>. The public Build ID excludes the prefix.
const buildVersionPrefix = "st-"

func templateBuildID(version *v1alpha1.SandboxTemplate) string {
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
			builds = append(builds, toTemplateBuild(ctx, version))
		}
	}
	return builds, nil
}

func (i *Infra) ListTemplates(ctx context.Context, namespace string) ([]infra.TemplateInfo, error) {
	entries, err := i.ListTemplateCatalog(ctx, namespace, "")
	if err != nil {
		return nil, err
	}
	templates := make([]infra.TemplateInfo, len(entries))
	for idx := range entries {
		templates[idx] = templateSummary(&entries[idx])
	}
	return templates, nil
}

func templateSummary(entry *infra.TemplateBuildGroup) infra.TemplateInfo {
	current, latest := entry.Build, entry.LatestBuild
	return infra.TemplateInfo{
		Namespace: current.Namespace, Name: current.Name, Resources: current.Resources,
		CreatedAt: entry.CreatedAt, UpdatedAt: ptr.Deref(latest.FinishedAt, latest.CreatedAt),
		State: latest.State, Message: latest.Message, Deliverable: current.Deliverable,
		Catalog: entry,
	}
}

func (i *Infra) GetTemplate(ctx context.Context, opts infra.GetTemplateOptions) (infra.TemplateInfo, error) {
	namespace, name := opts.Namespace, opts.Name
	// An immediate poll after create can reach another replica before its
	// informer has seen the write. Only retry an empty observation.
	var entries []infra.TemplateBuildGroup
	var listErr error
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		entries, listErr = i.ListTemplateCatalog(ctx, namespace, name)
		return opts.NoWait || len(entries) > 0 || i.outsideBuildCache(namespace), listErr
	})
	// Only an exhausted visibility wait can mean absence. A List timeout is a read failure.
	if listErr != nil {
		return infra.TemplateInfo{}, listErr
	}
	if err != nil && !errors.Is(err, wait.ErrWaitTimeout) {
		return infra.TemplateInfo{}, templateError(err, "get template %s", name)
	}
	if len(entries) == 0 {
		return infra.TemplateInfo{}, managererrors.NewError(managererrors.ErrorNotFound, "template %q not found", name)
	}
	info := templateSummary(&entries[0])
	info.Revisions = make(map[string]string, info.Catalog.BuildCount)
	for _, build := range info.Catalog.Builds {
		info.Revisions[build.BuildID] = build.UID
	}
	return info, nil
}

func (i *Infra) DeleteTemplate(ctx context.Context, opts infra.DeleteTemplateOptions) error {
	for _, id := range slices.Sorted(maps.Keys(opts.Revisions)) {
		build := infra.TemplateBuild{Namespace: opts.Namespace, Name: opts.Name, BuildID: id, UID: opts.Revisions[id]}
		if err := i.DeleteTemplateBuild(ctx, build); err != nil {
			return err
		}
	}
	return nil
}

func (i *Infra) ListTemplateCatalog(ctx context.Context, namespace, name string) ([]infra.TemplateBuildGroup, error) {
	builds, err := i.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	entries := make([]infra.TemplateBuildGroup, 0)
	groups := make(map[[2]string]int)
	for _, build := range builds {
		if build.Deleting {
			continue
		}
		key := [2]string{build.Namespace, build.Name}
		index, ok := groups[key]
		if !ok {
			groups[key] = len(entries)
			entries = append(entries, newBuildGroup(build))
			continue
		}
		entry := &entries[index]
		if catalogBuildPreferred(build, entry.Build) {
			entry.Build = build
		}
		includeBuild(entry, build)
	}
	if name != "" && len(entries) == 1 {
		// The detail response and its history must reflect the same cache read.
		entries[0].Builds = slices.DeleteFunc(builds, func(b infra.TemplateBuild) bool { return b.Deleting })
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].Build.Name != entries[b].Build.Name {
			return entries[a].Build.Name < entries[b].Build.Name
		}
		return entries[a].Build.Namespace < entries[b].Build.Namespace
	})
	return entries, nil
}

func newBuildGroup(build infra.TemplateBuild) infra.TemplateBuildGroup {
	return infra.TemplateBuildGroup{Build: build, LatestBuild: build, CreatedAt: build.CreatedAt, BuildCount: 1}
}

func includeBuild(entry *infra.TemplateBuildGroup, build infra.TemplateBuild) {
	if templatebuild.IsNewer(build.CreatedAt, build.BuildID, entry.LatestBuild.CreatedAt, entry.LatestBuild.BuildID) {
		entry.LatestBuild = build
	}
	if build.CreatedAt.Before(entry.CreatedAt) {
		entry.CreatedAt = build.CreatedAt
	}
	entry.BuildCount++
}

func catalogBuildPreferred(candidate, current infra.TemplateBuild) bool {
	if candidate.Deliverable != current.Deliverable {
		return candidate.Deliverable
	}
	return templatebuild.IsNewer(candidate.CreatedAt, candidate.BuildID, current.CreatedAt, current.BuildID)
}

func (i *Infra) GetTemplateBuild(ctx context.Context, opts infra.GetTemplateBuildOptions) (infra.TemplateBuild, error) {
	version, err := i.getBuildVersion(ctx, opts.Namespace, opts.Name, opts.BuildID)
	if err != nil {
		return infra.TemplateBuild{}, err
	}
	return toTemplateBuild(ctx, version), nil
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

// ResolveTemplateBuild reuses the selection's cache list for history without
// projecting every Version on the delivery or tag assignment paths.
func (i *Infra) ResolveTemplateBuild(ctx context.Context, namespace, name, tag string) (*infra.TemplateBuildGroup, error) {
	selected, versions, err := i.selectReadyTemplateBuild(ctx, namespace, name, tag)
	if err != nil || selected == nil {
		return nil, err
	}
	entry := newBuildGroup(toTemplateBuild(ctx, selected))
	entry.Builds = make([]infra.TemplateBuild, 1, max(1, len(versions)))
	entry.Builds[0] = entry.Build
	for idx := range versions {
		v := &versions[idx]
		if v.DeletionTimestamp != nil || v.Name == selected.Name {
			continue
		}
		build := toTemplateBuild(ctx, v)
		includeBuild(&entry, build)
		entry.Builds = append(entry.Builds, build)
	}
	return &entry, nil
}

func (i *Infra) resolveBuildRef(ctx context.Context, namespace, source string) (*buildRef, error) {
	// Non-Build sources retain their original pool or snapshot identifier.
	name, tag, err := templatebuild.ParseReference(source)
	if err != nil {
		return nil, nil
	}
	version, _, err := i.selectReadyTemplateBuild(ctx, namespace, name, tag)
	if err != nil || version == nil {
		return nil, err
	}
	build := toBuildRef(version)
	return &build, nil
}

// Only a name lookup returns the group alongside the pinned Version.
// A UUID selects a Build only after the colon. A bare UUID is a template name.
func (i *Infra) selectReadyTemplateBuild(ctx context.Context, namespace, name, tag string) (*v1alpha1.SandboxTemplate, []v1alpha1.SandboxTemplate, error) {
	if name == "" || i.outsideBuildCache(namespace) {
		return nil, nil, nil
	}
	if templatebuild.ValidID(tag) {
		version, err := i.readyBuildByID(ctx, namespace, tag)
		if err != nil {
			return nil, nil, err
		}
		if version == nil || version.Labels[v1alpha1.LabelTemplateName] != name {
			return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build %s", name, tag)
		}
		return version, nil, nil
	}
	versions, err := i.listTemplateBuilds(ctx, namespace, name)
	if err != nil || len(versions) == 0 {
		return nil, nil, err
	}
	var selected *v1alpha1.SandboxTemplate
	var latest time.Time
	for index := range versions {
		version := &versions[index]
		if _, ready := buildReadiness(version); !ready {
			continue
		}
		at := version.CreationTimestamp.Time
		if tag != "" {
			var held bool
			if at, held = templateTags(ctx, version)[tag]; !held {
				continue
			}
		}
		if selected == nil || templatebuild.IsNewer(at, version.Name, latest, selected.Name) {
			selected, latest = version, at
		}
	}
	if selected == nil {
		if tag != "" {
			return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s tag %s has no Ready build", name, tag)
		}
		return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", name)
	}
	// Recheck the selected Version before pinning it across delivery retries.
	build := toBuildRef(selected)
	version, err := getPinnedReadyBuild(ctx, i.Cache.GetClient(), &build)
	if err != nil {
		return nil, nil, err
	}
	if tag != "" {
		if _, held := templateTags(ctx, version)[tag]; !held {
			return nil, nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s tag %s changed during selection", name, tag)
		}
		return version, nil, nil
	}
	return version, versions, nil
}

func (i *Infra) readyBuildByID(ctx context.Context, namespace, id string) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: namespace, Name: buildVersionPrefix + id}, version); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, templateError(err, "get template build %s", id)
	}
	if !sandboxtemplate.IsBuildVersion(version) {
		return nil, nil
	}
	if _, ready := buildReadiness(version); !ready {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s is not Ready", id)
	}
	return version, nil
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

func toBuildRef(version *v1alpha1.SandboxTemplate) buildRef {
	return buildRef{
		Namespace:    version.Namespace,
		Name:         version.Labels[v1alpha1.LabelTemplateName],
		BuildID:      templateBuildID(version),
		UID:          string(version.UID),
		CheckpointID: templateCheckpointID(version),
	}
}

func toTemplateBuild(ctx context.Context, version *v1alpha1.SandboxTemplate) infra.TemplateBuild {
	build := infra.TemplateBuild{
		Namespace: version.Namespace,
		Name:      version.Labels[v1alpha1.LabelTemplateName],
		BuildID:   templateBuildID(version),
		Tags:      templateTags(ctx, version),
		UID:       string(version.UID),
		Deleting:  version.DeletionTimestamp != nil,
		CreatedAt: version.CreationTimestamp.Time,
	}
	build.State, build.Deliverable = buildReadiness(version)
	build.Resources = podresource.ResourceUnits(version.Spec.Template)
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

// getPinnedReadyBuild verifies that the Version still represents the selected Ready Build.
func getPinnedReadyBuild(ctx context.Context, c client.Client, build *buildRef) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: buildVersionPrefix + build.BuildID}, version); err != nil {
		return nil, templateError(err, "get template build %s", build.BuildID)
	}
	if _, ready := buildReadiness(version); !ready {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s is no longer Ready", build.Name, build.BuildID)
	}
	if toBuildRef(version) != *build {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s identity changed", build.Name, build.BuildID)
	}
	return version, nil
}

func getTemplateBuildCheckpoint(ctx context.Context, cache infracache.Provider, build *buildRef) (*v1alpha1.SandboxTemplate, *v1alpha1.Checkpoint, error) {
	// Ready Versions publish the exact Checkpoint resource name.
	version, err := getPinnedReadyBuild(ctx, cache.GetClient(), build)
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
// already matched the fresh Version against the build (getPinnedReadyBuild)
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

// Reassigning a tag to a previous holder moves it back to that Build.
func (i *Infra) AssignTemplateBuildTags(ctx context.Context, namespace, name, targetTag string, tags []string) (string, error) {
	v, _, err := i.selectReadyTemplateBuild(ctx, namespace, name, targetTag)
	if err != nil {
		return "", err
	}
	if v == nil {
		return "", managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", name)
	}
	if _, err := i.updateBuildTags(ctx, v, tags, nil); err != nil {
		return "", err
	}
	id := templateBuildID(v)
	tagChangeLogger(ctx, namespace, v.Labels[v1alpha1.LabelTemplateName], tags).Info("template tags assigned", "buildID", id)
	return id, nil
}

func tagChangeLogger(ctx context.Context, namespace, name string, tags []string) klog.Logger {
	log := klog.FromContext(ctx).WithValues("namespace", namespace, "template", name, "tagCount", len(tags))
	// Only include the name for a single short tag.
	if len(tags) == 1 && len(tags[0]) <= 64 {
		log = log.WithValues("tag", logs.SanitizeValue(tags[0]))
	}
	return log
}

// templateTags parses the tag annotation of a Build Version. A missing or
// malformed annotation reads as no tags; only Manager-side paths write it.
func templateTags(ctx context.Context, v *v1alpha1.SandboxTemplate) map[string]time.Time {
	raw := v.Annotations[sandboxtemplate.TemplateTagsAnnotation]
	if raw == "" {
		return nil
	}
	var tags map[string]time.Time
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		// A parse error can include the annotation value.
		klog.FromContext(ctx).V(logs.DebugLogLevel).Info("ignoring malformed template tag annotation",
			"namespace", v.Namespace, "template", v.Labels[v1alpha1.LabelTemplateName], "buildID", templateBuildID(v), "errorType", fmt.Sprintf("%T", err))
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
		return managererrors.WrapError(managererrors.ErrorBadRequest, err, "encode template build %s tags", templateBuildID(v))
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
			log.V(logs.DebugLogLevel).Info("template tags removed from build", "buildID", templateBuildID(v))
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
		held := templateTags(ctx, v)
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
		return false, templateError(err, "update tags on template build %s", templateBuildID(initial))
	}
	return changed, nil
}

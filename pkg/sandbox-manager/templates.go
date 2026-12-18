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

package sandbox_manager

import (
	"context"
	"math"
	"regexp"
	"slices"
	"sort"
	"time"

	"github.com/distribution/reference"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

const (
	templateRequestTimeout = 30 * time.Second
	templateBuildIDLength  = 20
)

var templateBuildIDPattern = regexp.MustCompile("^" + templatebuild.IDPrefix + "[a-z0-9]{20}$")

func (m *SandboxManager) CreateTemplateBuild(ctx context.Context, opts infra.CreateTemplateBuildOptions) (string, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return "", managererrors.ErrTemplateBuildUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if opts.CPUCount <= 0 || opts.MemoryMB <= 0 || opts.MemoryMB > math.MaxInt64/(1024*1024) {
		return "", managererrors.NewError(managererrors.ErrorBadRequest, "template build CPU and memory must be positive")
	}
	opts.BuildSandboxID = ""
	if m.enableShortID {
		if m.generateSandboxID == nil {
			return "", managererrors.NewError(managererrors.ErrorUnavailable, "short sandbox ID generator is not initialized")
		}
		id, err := m.generateSandboxID()
		if err != nil {
			return "", managererrors.WrapError(managererrors.ErrorUnavailable, err, "generate build sandbox ID")
		}
		opts.BuildSandboxID = m.shortIDPrefix + id
	}
	opts.BuildID = templatebuild.IDPrefix + utils.RandStringN(templateBuildIDLength)
	opts.Runtimes = templateRuntimes(opts.Runtimes)
	if err := provider.CreateTemplateBuild(ctx, opts); err != nil {
		return "", err
	}
	// TODO: Have the SandboxTemplate controller reclaim superseded Drafts
	// before their normal expiry. Reservation only creates the new Build.
	klog.FromContext(ctx).Info("template build reserved", "namespace", opts.Namespace, "template", opts.Name, "buildID", opts.BuildID)
	return opts.BuildID, nil
}

// SubmitTemplateBuild accepts the definition of a reserved Build once.
func (m *SandboxManager) SubmitTemplateBuild(ctx context.Context, opts infra.SubmitTemplateBuildOptions) error {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return managererrors.ErrTemplateBuildUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if !templateBuildIDPattern.MatchString(opts.BuildID) {
		return managererrors.NewError(managererrors.ErrorBadRequest, "invalid template build ID %q", opts.BuildID)
	}
	if _, err := reference.ParseNormalizedNamed(opts.Image); err != nil {
		return managererrors.WrapError(managererrors.ErrorBadRequest, err, "template build image %q is invalid", opts.Image)
	}
	// Provisioning effects are published through a filesystem capture.
	opts.CaptureFilesystem = len(opts.Steps) > 0
	if len(opts.Runtimes) > 0 {
		opts.Runtimes = templateRuntimes(opts.Runtimes)
	}
	return provider.SubmitTemplateBuild(ctx, opts)
}

func templateRuntimes(names []string) []string {
	runtimes := []string{v1alpha1.RuntimeConfigForInjectAgentRuntime}
	for _, name := range names {
		if !slices.Contains(runtimes, name) {
			runtimes = append(runtimes, name)
		}
	}
	return runtimes
}

// PrepareTemplateUpload initializes the active Draft and returns its published
// Sandbox ID and existing runtime access token.
func (m *SandboxManager) PrepareTemplateUpload(ctx context.Context, namespace, name string) (string, string, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return "", "", managererrors.ErrTemplateBuildUnsupported
	}
	// Upload preparation includes a cold start of the Build Sandbox.
	ctx, cancel := context.WithTimeout(ctx, consts.DefaultWaitReadyTimeout)
	defer cancel()
	start := time.Now()
	route, err := provider.PrepareBuildSandboxForUpload(ctx, namespace, name, runtimeconfig.NewDefaultAccessToken())
	if err != nil {
		return "", "", err
	}
	routeCtx, span := tracing.StartManagerSpan(ctx, tracing.SpanProxySyncRoute)
	err = m.publishRoute(routeCtx, *route)
	tracing.EndSpan(routeCtx, span, err)
	if err != nil {
		return "", "", managererrors.WrapError(managererrors.ErrorUnavailable, err, "publish build upload route")
	}
	klog.FromContext(ctx).V(logs.DebugLogLevel).Info("template upload route ready", "namespace", namespace, "template", name, "sandboxID", route.ID, "cost", time.Since(start))
	return route.ID, route.AccessToken, nil
}

func (m *SandboxManager) GetTemplateBuild(ctx context.Context, opts infra.GetTemplateBuildOptions) (infra.TemplateBuild, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return infra.TemplateBuild{}, managererrors.ErrTemplateBuildUnsupported
	}
	// Status lookups treat unknown IDs as missing without waiting for cache propagation.
	if !templateBuildIDPattern.MatchString(opts.BuildID) {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", opts.BuildID)
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return provider.GetTemplateBuild(ctx, opts)
}

// TemplateEntry projects one template name in the catalog. Build is the
// default Ready Build (or the latest Build when none is Ready). LatestBuild
// independently tracks the newest Build, and CreatedAt is the oldest visible Build time.
type TemplateEntry struct {
	Build       infra.TemplateBuild
	LatestBuild infra.TemplateBuild
	CreatedAt   time.Time
	BuildCount  int
}

// ResolveTemplateBuild pins a Build ID or selects the latest-created Ready Build of a template name.
func (m *SandboxManager) ResolveTemplateBuild(ctx context.Context, poolNamespace, namespace, ref string) (*infra.TemplateBuild, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	var build *infra.TemplateBuild
	var err error
	if templateBuildIDPattern.MatchString(ref) {
		build, err = provider.FindReadyTemplateBuild(ctx, namespace, ref)
	}
	if build == nil && err == nil {
		build, err = resolveNamedTemplateBuild(ctx, provider, namespace, ref)
	}
	if err != nil && managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
		return nil, err
	}
	if build == nil && err == nil {
		return nil, nil
	}
	if _, lookupErr := m.checkTemplateNameConflict(ctx, poolNamespace, ref); lookupErr != nil {
		return nil, lookupErr
	}
	return build, err
}

func resolveNamedTemplateBuild(ctx context.Context, provider infra.TemplateBuildProvider, namespace, name string) (*infra.TemplateBuild, error) {
	candidates, err := provider.ListTemplateBuildCandidates(ctx, namespace, name)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	var selected *infra.TemplateBuildCandidate
	for index := range candidates {
		candidate := &candidates[index]
		if !candidate.Deliverable {
			continue
		}
		if selected == nil || newerTemplateBuild(candidate.CreatedAt, candidate.BuildID, selected.CreatedAt, selected.BuildID) {
			selected = candidate
		}
	}
	if selected == nil {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", name)
	}

	build, err := provider.FindReadyTemplateBuild(ctx, namespace, selected.BuildID)
	if err != nil {
		return nil, err
	}
	if build == nil || build.UID != selected.UID || build.Name != name || build.CheckpointID != selected.CheckpointID {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s changed during selection", name, selected.BuildID)
	}
	return build, nil
}

// ListTemplateCatalog includes groups that have not yet produced a Ready Build.
func (m *SandboxManager) ListTemplateCatalog(ctx context.Context, namespace string) ([]TemplateEntry, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := provider.ListTemplateBuilds(ctx, namespace, "")
	if err != nil {
		return nil, err
	}
	entries := make([]TemplateEntry, 0)
	groups := make(map[[2]string]int)
	for _, build := range builds {
		if build.Deleting || build.Name == "" {
			continue
		}
		key := [2]string{build.Namespace, build.Name}
		index, ok := groups[key]
		if !ok {
			index = len(entries)
			groups[key] = index
			entries = append(entries, TemplateEntry{})
		}
		entries[index].addBuild(build)
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].Build.Name != entries[b].Build.Name {
			return entries[a].Build.Name < entries[b].Build.Name
		}
		return entries[a].Build.Namespace < entries[b].Build.Namespace
	})
	return entries, nil
}

func (entry *TemplateEntry) addBuild(build infra.TemplateBuild) {
	if entry.BuildCount == 0 || catalogBuildPreferred(build, entry.Build) {
		entry.Build = build
	}
	if entry.BuildCount == 0 || newerTemplateBuild(build.CreatedAt, build.BuildID, entry.LatestBuild.CreatedAt, entry.LatestBuild.BuildID) {
		entry.LatestBuild = build
	}
	if entry.BuildCount == 0 || build.CreatedAt.Before(entry.CreatedAt) {
		entry.CreatedAt = build.CreatedAt
	}
	entry.BuildCount++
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

// GetCatalogEntry summarizes the visible Builds of a template, including unready Builds.
func (m *SandboxManager) GetCatalogEntry(ctx context.Context, poolNamespace, namespace, name string) (*TemplateEntry, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template history requires a namespace and name")
	}
	builds, err := provider.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	var entry TemplateEntry
	for _, build := range builds {
		if !build.Deleting {
			entry.addBuild(build)
		}
	}
	if entry.BuildCount == 0 {
		return nil, nil
	}
	if _, err := m.checkTemplateNameConflict(ctx, poolNamespace, name); err != nil {
		return nil, err
	}
	return &entry, nil
}

// selectCatalogBuilds scopes ordinary names to their group. Build-shaped names
// need a namespace snapshot so even a deleting exact ID shadows the group.
func selectCatalogBuilds(ctx context.Context, provider infra.TemplateBuildProvider, namespace, id string, includeDeleting bool) ([]infra.TemplateBuild, error) {
	if id == "" {
		return nil, nil
	}
	name := id
	if templateBuildIDPattern.MatchString(id) {
		name = ""
	}
	builds, err := provider.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	var selected []infra.TemplateBuild
	for i := range builds {
		build := &builds[i]
		visible := includeDeleting || !build.Deleting
		if name == "" && build.BuildID == id {
			if !visible {
				return nil, nil
			}
			return builds[i : i+1], nil
		}
		if visible && build.Name == id {
			selected = append(selected, *build)
		}
	}
	return selected, nil
}

func (m *SandboxManager) TemplateExists(ctx context.Context, namespace, id string) (bool, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := selectCatalogBuilds(ctx, provider, namespace, id, false)
	return len(builds) > 0, err
}

// DeleteCatalogTemplate deletes a fixed request-time UID set. A later failure
// never rolls back an accepted deletion or affects subsequently reserved Builds.
func (m *SandboxManager) DeleteCatalogTemplate(ctx context.Context, poolNamespace, namespace, id string) (bool, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return false, nil
	}
	if namespace == "" {
		return false, managererrors.NewError(managererrors.ErrorBadRequest, "template cleanup requires a namespace")
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	selected, err := selectCatalogBuilds(ctx, provider, namespace, id, true)
	if err != nil || len(selected) == 0 {
		return false, err
	}
	if conflict, err := m.checkTemplateNameConflict(ctx, poolNamespace, id); err != nil {
		return conflict, err
	}
	sort.Slice(selected, func(a, b int) bool { return selected[a].BuildID < selected[b].BuildID })
	for _, build := range selected {
		if err := provider.DeleteTemplateBuild(ctx, build); err != nil {
			return true, err
		}
	}
	return true, nil
}

// A Build already exists. Check for visible name collisions without waiting
// for an unrelated pool or checkpoint to appear.
// Deletion needs to distinguish a confirmed conflict from a lookup failure.
func (m *SandboxManager) checkTemplateNameConflict(ctx context.Context, namespace, name string) (bool, error) {
	found, err := m.infra.HasTemplate(ctx, infra.HasTemplateOptions{Namespace: namespace, Name: name, NoWait: true})
	if err == nil && !found {
		found, err = m.infra.HasCheckpoint(ctx, infra.HasCheckpointOptions{Namespace: namespace, CheckpointID: name, NoWait: true})
	}
	if err != nil || !found {
		return false, err
	}
	return true, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", name)
}

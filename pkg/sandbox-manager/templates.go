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
	"slices"
	"sort"
	"time"

	"github.com/distribution/reference"
	"github.com/google/uuid"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/pkg/lifecycle"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils/logs"
)

const templateRequestTimeout = 30 * time.Second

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
	opts.BuildID = uuid.NewString()
	// The worker's upload route uses a short ID when enabled. Otherwise reuse
	// the Build UUID because a namespace-qualified name can exceed the DNS limit.
	opts.BuildSandboxID = opts.BuildID
	if generateID := m.identityGenerator(); generateID != nil {
		id, err := generateID()
		if err != nil {
			return "", managererrors.WrapError(managererrors.ErrorUnavailable, err, "generate build sandbox ID")
		}
		opts.BuildSandboxID = id
	}
	if err := provider.CreateTemplateBuild(ctx, opts); err != nil {
		return "", err
	}
	klog.FromContext(ctx).Info("template build reserved", "namespace", opts.Namespace, "template", opts.Name,
		"buildID", opts.BuildID, "tagCount", len(opts.Tags))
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
	if !templatebuild.ValidID(opts.BuildID) {
		return managererrors.NewError(managererrors.ErrorBadRequest, "invalid template build ID %q", opts.BuildID)
	}
	if _, err := reference.ParseNormalizedNamed(opts.Image); err != nil {
		return managererrors.WrapError(managererrors.ErrorBadRequest, err, "template build image %q is invalid", opts.Image)
	}
	return provider.SubmitTemplateBuild(ctx, opts)
}

// PrepareTemplateUpload initializes the active Draft and returns its published
// Sandbox ID and existing runtime access token.
func (m *SandboxManager) PrepareTemplateUpload(ctx context.Context, namespace, name string) (string, string, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return "", "", managererrors.ErrTemplateBuildUnsupported
	}
	// Upload preparation includes a cold start of the Build Sandbox.
	ctx, cancel := context.WithTimeout(ctx, lifecycle.DefaultWaitReadyTimeout)
	defer cancel()
	start := time.Now()
	route, err := provider.PrepareBuildSandboxForUpload(ctx, namespace, name)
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
	if !templatebuild.ValidID(opts.BuildID) {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", opts.BuildID)
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return provider.GetTemplateBuild(ctx, opts)
}

// TemplateFromBuild describes the selected version, which may differ from the latest Build.
func TemplateFromBuild(build infra.TemplateBuild) infra.TemplateInfo {
	return infra.TemplateInfo{
		Namespace: build.Namespace, Name: build.Name, Resources: build.Resources,
		CreatedAt: build.CreatedAt, Terminating: build.Deleting,
	}
}

// ResolveTemplateBuild pins a Build or selects the latest Ready Build by creation or tag assignment time.
// Pass an empty tag for the default selection. A nil result without an error
// lets the caller fall back to a legacy source.
func (m *SandboxManager) ResolveTemplateBuild(ctx context.Context, namespace, ref, tag string) (*infra.TemplateBuild, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return provider.ResolveTemplateBuild(ctx, namespace, ref, tag)
}

// ListTemplateCatalog includes groups that have not yet produced a Ready Build.
func (m *SandboxManager) ListTemplateCatalog(ctx context.Context, namespace string) ([]infra.TemplateEntry, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return provider.ListTemplateCatalog(ctx, namespace, "")
}

// GetCatalogEntry returns a template and its visible history from one observation.
func (m *SandboxManager) GetCatalogEntry(ctx context.Context, poolNamespace, namespace, name string) (*infra.TemplateEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	entry, err := m.templateHistory(ctx, namespace, name)
	if err != nil || entry == nil {
		return nil, err
	}
	if _, err := m.checkTemplateNameConflict(ctx, poolNamespace, name); err != nil {
		return nil, err
	}
	return entry, nil
}

// ReadyTemplateHistory returns only the selected Build for a tagged or pinned lookup.
func (m *SandboxManager) ReadyTemplateHistory(ctx context.Context, namespace, name, tag string) (*infra.TemplateEntry, error) {
	if tag != "" || templatebuild.ValidID(name) {
		build, err := m.ResolveTemplateBuild(ctx, namespace, name, tag)
		if err != nil || build == nil {
			return nil, err
		}
		return &infra.TemplateEntry{
			Build: *build, LatestBuild: *build, CreatedAt: build.CreatedAt,
			BuildCount: 1, Builds: []infra.TemplateBuild{*build},
		}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	entry, err := m.templateHistory(ctx, namespace, name)
	if entry != nil && !entry.Build.Deliverable {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", name)
	}
	return entry, err
}

func (m *SandboxManager) templateHistory(ctx context.Context, namespace, name string) (*infra.TemplateEntry, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template history requires a namespace and name")
	}
	entries, err := provider.ListTemplateCatalog(ctx, namespace, name)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	return &entries[0], nil
}

// selectCatalogBuilds scopes ordinary names to their group. Build-shaped names
// need a namespace snapshot so even a deleting exact ID shadows the group.
func selectCatalogBuilds(ctx context.Context, provider infra.TemplateBuildProvider, namespace, id string) ([]infra.TemplateBuild, error) {
	if id == "" {
		return nil, nil
	}
	if !templatebuild.ValidID(id) {
		return provider.ListTemplateBuilds(ctx, namespace, id)
	}
	builds, err := provider.ListTemplateBuilds(ctx, namespace, "")
	if err != nil {
		return nil, err
	}
	for i := range builds {
		if builds[i].BuildID == id {
			return builds[i : i+1], nil
		}
	}
	return slices.DeleteFunc(builds, func(build infra.TemplateBuild) bool { return build.Name != id }), nil
}

func (m *SandboxManager) TemplateExists(ctx context.Context, namespace, id string) (bool, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := selectCatalogBuilds(ctx, provider, namespace, id)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(builds, func(build infra.TemplateBuild) bool { return !build.Deleting }), nil
}

// DeleteCatalogTemplate deletes a fixed request-time set of Build revisions. A later failure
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
	selected, err := selectCatalogBuilds(ctx, provider, namespace, id)
	if err != nil || len(selected) == 0 {
		return false, err
	}
	if conflict, err := m.checkTemplateNameConflict(ctx, poolNamespace, id); err != nil {
		return conflict, err
	}
	sort.Slice(selected, func(a, b int) bool { return selected[a].BuildID < selected[b].BuildID })
	for processed, build := range selected {
		if err := provider.DeleteTemplateBuild(ctx, build); err != nil {
			if processed > 0 {
				klog.FromContext(ctx).Error(err, "template cleanup stopped after partial progress", "namespace", namespace,
					"template", build.Name, "selected", len(selected), "processed", processed, "failedBuildID", build.BuildID)
			}
			return true, err
		}
	}
	return true, nil
}

// A Build already exists. Check for visible name collisions without waiting
// for an unrelated pool or checkpoint to appear.
// Deletion needs to distinguish a confirmed conflict from a lookup failure.
func (m *SandboxManager) checkTemplateNameConflict(ctx context.Context, namespace, name string) (bool, error) {
	found, err := m.HasTemplate(ctx, infra.HasTemplateOptions{Namespace: namespace, Name: name, NoWait: true})
	if err == nil && !found {
		found, err = m.HasCheckpoint(ctx, infra.HasCheckpointOptions{Namespace: namespace, CheckpointID: name, NoWait: true})
	}
	if err != nil || !found {
		return false, err
	}
	return true, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", name)
}

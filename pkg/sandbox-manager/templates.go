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

type TemplateDefinition = infra.TemplateDefinition

func (m *SandboxManager) CreateTemplate(ctx context.Context, poolNamespace, namespace, name string, definition TemplateDefinition) (TemplateInfo, error) {
	if namespace == "" || name == "" {
		return TemplateInfo{}, managererrors.NewError(managererrors.ErrorBadRequest, "template creation requires a namespace and name")
	}
	if key := templatebuild.ReservedMetadataKey(definition.Labels, definition.Annotations); key != "" {
		return TemplateInfo{}, managererrors.NewError(managererrors.ErrorBadRequest, "reserved template metadata key %q", key)
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if err := m.checkTemplateCreation(ctx, poolNamespace, name); err != nil {
		return TemplateInfo{}, err
	}
	return m.infra.CreateTemplate(ctx, infra.CreateTemplateOptions{
		Namespace: namespace, Name: name, BuildID: uuid.NewString(), Definition: definition,
	})
}

func (m *SandboxManager) CreateTemplateBuild(ctx context.Context, poolNamespace string, opts infra.CreateTemplateBuildOptions) (string, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return "", managererrors.ErrTemplateBuildUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if opts.CPUCount <= 0 || opts.MemoryMB <= 0 || opts.MemoryMB > math.MaxInt64/(1024*1024) {
		return "", managererrors.NewError(managererrors.ErrorBadRequest, "template build CPU and memory must be positive")
	}
	if err := m.checkTemplateCreation(ctx, poolNamespace, opts.Name); err != nil {
		return "", err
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

// TemplateFromBuild describes the selected Build, which may differ from the latest attempt.
func TemplateFromBuild(build infra.TemplateBuild) infra.TemplateInfo {
	return infra.TemplateInfo{
		Namespace: build.Namespace, Name: build.Name, Resources: build.Resources,
		CreatedAt: build.CreatedAt, Terminating: build.Deleting,
	}
}

// ResolveTemplateBuild selects a Ready Build and returns its visible history.
// Tagged and pinned references include only the selected Build.
// Pass an empty tag for the default selection. A nil result without an error
// lets the caller fall back to a legacy source.
func (m *SandboxManager) ResolveTemplateBuild(ctx context.Context, namespace, name, tag string) (*infra.TemplateBuildGroup, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return provider.ResolveTemplateBuild(ctx, namespace, name, tag)
}

// TemplateInfo is the template summary exposed to protocol adapters.
type TemplateInfo = infra.TemplateInfo

// ListTemplates includes templates that are still being prepared.
func (m *SandboxManager) ListTemplates(ctx context.Context, namespace string) ([]TemplateInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return m.infra.ListTemplates(ctx, namespace)
}

// GetTemplate looks up a logical name, regardless of readiness.
func (m *SandboxManager) GetTemplate(ctx context.Context, namespace, name string) (TemplateInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	return m.getTemplate(ctx, infra.GetTemplateOptions{Namespace: namespace, Name: name})
}

func (m *SandboxManager) getTemplate(ctx context.Context, opts infra.GetTemplateOptions) (TemplateInfo, error) {
	if opts.Namespace == "" || opts.Name == "" {
		return TemplateInfo{}, managererrors.NewError(managererrors.ErrorBadRequest, "template lookup requires a namespace and name")
	}
	return m.infra.GetTemplate(ctx, opts)
}

// DeleteTemplate takes a single snapshot, even when no revisions are visible.
func (m *SandboxManager) DeleteTemplate(ctx context.Context, namespace, name string) error {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	selected, err := m.getTemplate(ctx, infra.GetTemplateOptions{Namespace: namespace, Name: name, NoWait: true})
	if err != nil {
		if managererrors.GetErrCode(err) == managererrors.ErrorNotFound {
			return nil
		}
		return err
	}
	return m.infra.DeleteTemplate(ctx, infra.DeleteTemplateOptions{
		Namespace: namespace, Name: name, Revisions: selected.Revisions,
	})
}

// GetTemplateBuildGroup returns a template and its visible history from one observation.
func (m *SandboxManager) GetTemplateBuildGroup(ctx context.Context, poolNamespace, namespace, name string) (*infra.TemplateBuildGroup, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template history requires a namespace and name")
	}
	groups, err := provider.ListTemplateCatalog(ctx, namespace, name)
	if err != nil || len(groups) == 0 {
		return nil, err
	}
	if _, err := m.checkTemplateNameConflict(ctx, poolNamespace, name); err != nil {
		return nil, err
	}
	return &groups[0], nil
}

func (m *SandboxManager) TemplateExists(ctx context.Context, namespace, name string) (bool, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok || name == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := provider.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(builds, func(build infra.TemplateBuild) bool { return !build.Deleting }), nil
}

// DeleteCatalogTemplate snapshots the named template's Versions once per request.
// Each delete is conditional on the UID observed in that snapshot.
func (m *SandboxManager) DeleteCatalogTemplate(ctx context.Context, poolNamespace, namespace, name string) (bool, error) {
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok || name == "" {
		return false, nil
	}
	if namespace == "" {
		return false, managererrors.NewError(managererrors.ErrorBadRequest, "template cleanup requires a namespace")
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	selected, err := provider.ListTemplateBuilds(ctx, namespace, name)
	if err != nil || len(selected) == 0 {
		return false, err
	}
	if conflict, err := m.checkTemplateNameConflict(ctx, poolNamespace, name); err != nil {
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

// A failed lookup cannot establish that a template name is available.
func (m *SandboxManager) checkTemplateCreation(ctx context.Context, poolNamespace, name string) error {
	conflict, err := m.checkTemplateNameConflict(ctx, poolNamespace, name)
	if err != nil && !conflict {
		return managererrors.WrapError(managererrors.ErrorUnavailable, err, "check template name %q: %v", name, err)
	}
	return err
}

// Check the same pool names and checkpoint IDs that Sandbox creation can
// resolve. For admins this scope extends beyond the template namespace.
// Deletion needs to distinguish a confirmed conflict from a lookup failure.
func (m *SandboxManager) checkTemplateNameConflict(ctx context.Context, namespace, name string) (bool, error) {
	found, err := m.HasPool(ctx, infra.HasPoolOptions{Namespace: namespace, Name: name, NoWait: true})
	if err == nil && !found {
		found, err = m.HasCheckpoint(ctx, infra.HasCheckpointOptions{Namespace: namespace, CheckpointID: name, NoWait: true})
	}
	if err != nil || !found {
		return false, err
	}
	return true, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", name)
}

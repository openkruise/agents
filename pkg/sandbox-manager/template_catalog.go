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
	"slices"
	"sort"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// ListTemplateCatalog includes groups that have not yet produced a Ready Build.
func (m *SandboxManager) ListTemplateCatalog(ctx context.Context, namespace string) ([]infra.TemplateEntry, error) {
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace, "")
	if err != nil {
		return nil, err
	}
	groups := make(map[[2]string]infra.TemplateEntry)
	for _, build := range builds {
		if build.Deleting || build.Name == "" {
			continue
		}
		key := [2]string{build.Namespace, build.Name}
		entry := groups[key]
		addCatalogBuild(&entry, build)
		groups[key] = entry
	}
	entries := make([]infra.TemplateEntry, 0, len(groups))
	for _, entry := range groups {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].Build.Name != entries[b].Build.Name {
			return entries[a].Build.Name < entries[b].Build.Name
		}
		return entries[a].Build.Namespace < entries[b].Build.Namespace
	})
	return entries, nil
}

func addCatalogBuild(entry *infra.TemplateEntry, build infra.TemplateBuild) {
	if entry.BuildCount == 0 || catalogBuildPreferred(build, entry.Build) {
		entry.Build = build
	}
	if entry.BuildCount == 0 || newerCatalogBuild(build, entry.LatestBuild) {
		entry.LatestBuild = build
	}
	if entry.BuildCount == 0 || build.CreatedAt.Before(entry.CreatedAt) {
		entry.CreatedAt = build.CreatedAt
	}
	entry.BuildCount++
}

func newerCatalogBuild(candidate, current infra.TemplateBuild) bool {
	return candidate.CreatedAt.After(current.CreatedAt) || candidate.CreatedAt.Equal(current.CreatedAt) && candidate.BuildID > current.BuildID
}

func catalogBuildPreferred(candidate, current infra.TemplateBuild) bool {
	if candidate.Deliverable != current.Deliverable {
		return candidate.Deliverable
	}
	return newerCatalogBuild(candidate, current)
}

// GetCatalogHistory returns the catalog entry and all visible Builds, including unready Builds.
func (m *SandboxManager) GetCatalogHistory(ctx context.Context, poolNamespace, namespace, name string) (*infra.TemplateEntry, []infra.TemplateBuild, error) {
	if namespace == "" || name == "" {
		return nil, nil, managererrors.NewError(managererrors.ErrorBadRequest, "template history requires a namespace and name")
	}
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, nil, err
	}
	builds = slices.DeleteFunc(builds, func(build infra.TemplateBuild) bool { return build.Deleting })
	if len(builds) == 0 {
		return nil, nil, nil
	}
	hasLegacy, err := m.hasLegacyTemplate(ctx, poolNamespace, name)
	if err != nil {
		return nil, nil, err
	}
	if hasLegacy {
		return nil, nil, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", name)
	}
	entry := &infra.TemplateEntry{}
	for _, build := range builds {
		addCatalogBuild(entry, build)
	}
	return entry, builds, nil
}

// catalogBuildSelection pins an exact Build before interpreting a Build-shaped group name.
func catalogBuildSelection(builds []infra.TemplateBuild, id string, includeDeleting bool) []infra.TemplateBuild {
	if id == "" {
		return nil
	}
	if templateBuildIDPattern.MatchString(id) {
		for _, build := range builds {
			if build.BuildID == id {
				if build.Deleting && !includeDeleting {
					return nil
				}
				return []infra.TemplateBuild{build}
			}
		}
	}
	var selected []infra.TemplateBuild
	for _, build := range builds {
		if build.Name == id && (includeDeleting || !build.Deleting) {
			selected = append(selected, build)
		}
	}
	sort.Slice(selected, func(a, b int) bool { return selected[a].BuildID < selected[b].BuildID })
	return selected
}

// selectCatalogBuilds scopes ordinary names to their group. Build-shaped IDs
// need a single namespace snapshot to preserve exact-ID precedence over names.
func (m *SandboxManager) selectCatalogBuilds(ctx context.Context, namespace, id string, includeDeleting bool) ([]infra.TemplateBuild, error) {
	if id == "" {
		return nil, nil
	}
	name := id
	if templateBuildIDPattern.MatchString(id) {
		name = ""
	}
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	return catalogBuildSelection(builds, id, includeDeleting), nil
}

func (m *SandboxManager) TemplateExists(ctx context.Context, namespace, id string) (bool, error) {
	builds, err := m.selectCatalogBuilds(ctx, namespace, id, false)
	return len(builds) > 0, err
}

// DeleteCatalogTemplate deletes a fixed request-time UID set. A later failure
// never rolls back an accepted deletion or affects subsequently reserved Builds.
func (m *SandboxManager) DeleteCatalogTemplate(ctx context.Context, poolNamespace, namespace, id string) (bool, error) {
	if namespace == "" {
		return false, managererrors.NewError(managererrors.ErrorBadRequest, "template cleanup requires a namespace")
	}
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	selected, err := m.selectCatalogBuilds(ctx, namespace, id, true)
	if err != nil {
		return false, err
	}
	if len(selected) == 0 {
		return false, nil
	}
	hasLegacy, err := m.hasLegacyTemplate(ctx, poolNamespace, id)
	if err != nil {
		return false, err
	}
	if hasLegacy {
		return true, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", id)
	}
	for _, build := range selected {
		if err := m.infra.DeleteTemplateBuild(ctx, build); err != nil {
			return true, err
		}
	}
	return true, nil
}

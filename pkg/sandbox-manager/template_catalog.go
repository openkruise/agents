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
	"sort"
	"time"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// TemplateEntry projects one template name in the catalog. Build is the
// default Ready Build (or the latest Build when none is Ready). LatestBuild
// independently tracks the newest Build, and CreatedAt is the oldest visible Build time.
type TemplateEntry struct {
	Build       infra.TemplateBuild
	LatestBuild infra.TemplateBuild
	CreatedAt   time.Time
	BuildCount  int
}

// ListTemplateCatalog includes groups that have not yet produced a Ready Build.
func (m *SandboxManager) ListTemplateCatalog(ctx context.Context, namespace string) ([]TemplateEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace, "")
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
		addCatalogBuild(&entries[index], build)
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].Build.Name != entries[b].Build.Name {
			return entries[a].Build.Name < entries[b].Build.Name
		}
		return entries[a].Build.Namespace < entries[b].Build.Namespace
	})
	return entries, nil
}

func addCatalogBuild(entry *TemplateEntry, build infra.TemplateBuild) {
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
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template history requires a namespace and name")
	}
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	var entry TemplateEntry
	for _, build := range builds {
		if !build.Deleting {
			addCatalogBuild(&entry, build)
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

// catalogBuildSelection pins an exact Build before interpreting a Build-shaped group name.
func catalogBuildSelection(builds []infra.TemplateBuild, id string, includeDeleting bool) []infra.TemplateBuild {
	if id == "" {
		return nil
	}
	var selected []infra.TemplateBuild
	for _, build := range builds {
		visible := includeDeleting || !build.Deleting
		if build.BuildID == id && templateBuildIDPattern.MatchString(id) {
			if !visible {
				return nil
			}
			return []infra.TemplateBuild{build}
		}
		if visible && build.Name == id {
			selected = append(selected, build)
		}
	}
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
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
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
	if err != nil || len(selected) == 0 {
		return false, err
	}
	if conflict, err := m.checkTemplateNameConflict(ctx, poolNamespace, id); err != nil {
		return conflict, err
	}
	sort.Slice(selected, func(a, b int) bool { return selected[a].BuildID < selected[b].BuildID })
	for _, build := range selected {
		if err := m.infra.DeleteTemplateBuild(ctx, build); err != nil {
			return true, err
		}
	}
	return true, nil
}

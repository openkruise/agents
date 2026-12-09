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
	"cmp"
	"context"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/templatebuild"
)

// TemplateTagEntry projects one held tag of one Build, ready or not, for the
// tag listing route.
type TemplateTagEntry struct {
	Tag        string
	BuildID    string
	AssignedAt time.Time
}

// TemplateTagAssignment projects one ready tag assignment. The
// AssignmentID is deterministic for its (Build UID, tag) pair.
type TemplateTagAssignment struct {
	AssignmentID    string
	BuildID         string
	AssignedAt      time.Time
	BuildCreatedAt  time.Time
	BuildFinishedAt *time.Time
}

// CompareTemplateTagAssignments orders assignments by newest time, then descending ID.
func CompareTemplateTagAssignments(a, b TemplateTagAssignment) int {
	return cmp.Or(b.AssignedAt.Compare(a.AssignedAt), cmp.Compare(b.AssignmentID, a.AssignmentID))
}

// Every Build implicitly receives default at creation. Read it alongside the
// explicit assignments without copying or modifying the Build's tags.
func buildTags(build *infra.TemplateBuild) iter.Seq2[string, time.Time] {
	return func(yield func(string, time.Time) bool) {
		if yield("default", build.CreatedAt) {
			maps.All(build.Tags)(yield)
		}
	}
}

func buildTagTime(build *infra.TemplateBuild, tag string) (time.Time, bool) {
	if tag == "default" {
		return build.CreatedAt, true
	}
	at, ok := build.Tags[tag]
	return at, ok
}

// latestTagAssignments selects one target per tag. History and delivery use
// Ready assignments, while the tag list also reports pending and failed builds.
func latestTagAssignments(builds []infra.TemplateBuild, readyOnly bool) map[string]TemplateTagEntry {
	latest := make(map[string]TemplateTagEntry)
	for _, build := range builds {
		if readyOnly && !build.Deliverable {
			continue
		}
		for tag, at := range buildTags(&build) {
			if current, ok := latest[tag]; !ok || templatebuild.Newer(at, build.BuildID, current.AssignedAt, current.BuildID) {
				latest[tag] = TemplateTagEntry{Tag: tag, BuildID: build.BuildID, AssignedAt: at}
			}
		}
	}
	return latest
}

// EffectiveTemplateTags groups tags by the Ready Build each would select.
// Resolve the entire history first so paging cannot revive an older assignment.
func EffectiveTemplateTags(builds []infra.TemplateBuild) map[string][]string {
	tagsByBuild := make(map[string][]string)
	for _, target := range latestTagAssignments(builds, true) {
		tagsByBuild[target.BuildID] = append(tagsByBuild[target.BuildID], target.Tag)
	}
	return tagsByBuild
}

func (m *SandboxManager) ListTemplateTags(ctx context.Context, namespace, name string) ([]TemplateTagEntry, error) {
	builds, err := m.templateGroupBuilds(ctx, namespace, name, false)
	if err != nil {
		return nil, err
	}
	entries := slices.Collect(maps.Values(latestTagAssignments(builds, false)))
	slices.SortFunc(entries, func(a, b TemplateTagEntry) int { return cmp.Compare(a.Tag, b.Tag) })
	return entries, nil
}

// ListTemplateTagGroups returns Ready assignments by tag, newest first.
func (m *SandboxManager) ListTemplateTagGroups(ctx context.Context, namespace, name string) (map[string][]TemplateTagAssignment, error) {
	builds, err := m.templateGroupBuilds(ctx, namespace, name, true)
	if err != nil {
		return nil, err
	}
	assignmentsByTag := make(map[string][]TemplateTagAssignment)
	for _, build := range builds {
		for tag, assignedAt := range buildTags(&build) {
			assignmentsByTag[tag] = append(assignmentsByTag[tag], tagAssignment(build, tag, assignedAt))
		}
	}
	for _, assignments := range assignmentsByTag {
		slices.SortFunc(assignments, CompareTemplateTagAssignments)
	}
	return assignmentsByTag, nil
}

// CountTemplateTags returns the number of distinct ready tags.
func (m *SandboxManager) CountTemplateTags(ctx context.Context, namespace, name string) (int, error) {
	builds, err := m.templateGroupBuilds(ctx, namespace, name, true)
	if err != nil {
		return 0, err
	}
	tags := make(map[string]struct{})
	for _, build := range builds {
		for tag := range buildTags(&build) {
			tags[tag] = struct{}{}
		}
	}
	return len(tags), nil
}

// TemplateTagExists reports whether any Ready Build holds the tag.
func (m *SandboxManager) TemplateTagExists(ctx context.Context, namespace, name, tag string) (bool, error) {
	builds, err := m.templateGroupBuilds(ctx, namespace, name, true)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(builds, func(build infra.TemplateBuild) bool {
		_, held := buildTagTime(&build, tag)
		return held
	}), nil
}

// ListTemplateTagAssignments returns the tag's ready assignments, latest
// first. An empty result means the tag has no ready holder.
func (m *SandboxManager) ListTemplateTagAssignments(ctx context.Context, namespace, name, tag string) ([]TemplateTagAssignment, error) {
	builds, err := m.templateGroupBuilds(ctx, namespace, name, true)
	if err != nil {
		return nil, err
	}
	var assignments []TemplateTagAssignment
	for _, build := range builds {
		if assignedAt, held := buildTagTime(&build, tag); held {
			assignments = append(assignments, tagAssignment(build, tag, assignedAt))
		}
	}
	slices.SortFunc(assignments, CompareTemplateTagAssignments)
	return assignments, nil
}

func tagAssignment(build infra.TemplateBuild, tag string, assignedAt time.Time) TemplateTagAssignment {
	return TemplateTagAssignment{
		AssignmentID: uuid.NewSHA1(uuid.NameSpaceDNS, []byte(build.Revision+"\x00"+tag)).String(),
		BuildID:      build.BuildID, AssignedAt: assignedAt,
		BuildCreatedAt: build.CreatedAt, BuildFinishedAt: build.FinishedAt,
	}
}

// AssignTemplateTags uses the same named, tagged or pinned target as delivery.
func (m *SandboxManager) AssignTemplateTags(ctx context.Context, namespace, name, tag string, tags []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if len(tags) == 0 {
		return "", managererrors.NewError(managererrors.ErrorBadRequest, "no tags to assign")
	}
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return "", managererrors.ErrTemplateBuildUnsupported
	}
	build, err := provider.ResolveTemplateBuild(ctx, namespace, name, tag)
	if err != nil {
		return "", err
	}
	if build == nil {
		return "", managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", name)
	}
	if err := provider.AssignTemplateBuildTags(ctx, *build, tags); err != nil {
		return "", err
	}
	return build.BuildID, nil
}

// RemoveTemplateTags deletes the named tags from every non-deleting Build
// of the template name.
func (m *SandboxManager) RemoveTemplateTags(ctx context.Context, namespace, name string, tags []string) error {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if len(tags) == 0 {
		return managererrors.NewError(managererrors.ErrorBadRequest, "no tags to remove")
	}
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return managererrors.ErrTemplateBuildUnsupported
	}
	return provider.RemoveTemplateBuildTags(ctx, namespace, name, tags)
}

// A group with only pending Builds exists but has no Ready assignments.
func (m *SandboxManager) templateGroupBuilds(ctx context.Context, namespace, name string, readyOnly bool) ([]infra.TemplateBuild, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	provider, ok := m.infra.(infra.TemplateBuildProvider)
	if !ok {
		return nil, managererrors.ErrTemplateBuildUnsupported
	}
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template history requires a namespace and name")
	}
	group, err := provider.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	group = slices.DeleteFunc(group, func(b infra.TemplateBuild) bool { return b.Deleting })
	if len(group) == 0 {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", name)
	}
	if readyOnly {
		group = slices.DeleteFunc(group, func(b infra.TemplateBuild) bool { return !b.Deliverable })
	}
	return group, nil
}

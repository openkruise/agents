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

package e2b

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/templatebuild"
)

const (
	tagGroupsSortLatestDesc         = "latest_desc"
	tagGroupsAssignmentLimitDefault = 6
	tagGroupsAssignmentLimitMax     = 25
	tagGroupsLimitDefault           = 25
	tagGroupsLimitMax               = 100
	tagGroupsSearchMaxLength        = 64
	tagAssignmentsLimitDefault      = 50
	tagAssignmentsLimitMax          = 100
)

func normalizeTemplateTag(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func parseTemplateTag(value string, allowBuildID bool) (string, *web.ApiError) {
	tag := normalizeTemplateTag(value)
	if !templatebuild.ValidTag(tag) {
		return "", badRequest("template tag must contain only letters, digits, dots, underscores, and hyphens")
	}
	if !allowBuildID && templatebuild.ValidID(tag) {
		return "", badRequest("template tag cannot be a UUID")
	}
	return tag, nil
}

func templateWriteTags(requested []string, removing bool) ([]string, *web.ApiError) {
	for index, value := range requested {
		tag, apiErr := parseTemplateTag(value, false)
		if apiErr != nil {
			return nil, apiErr
		}
		if removing && tag == defaultTag {
			return nil, badRequest("cannot delete the default tag")
		}
		requested[index] = tag
	}
	tags := slices.DeleteFunc(requested, func(tag string) bool { return tag == defaultTag })
	slices.Sort(tags)
	return slices.Compact(tags), nil
}

// AssignTemplateTags accepts the same named, tagged or pinned reference as creation.
func (sc *Controller) AssignTemplateTags(r *http.Request) (web.ApiResponse[models.AssignedTemplateTags], *web.ApiError) {
	var response web.ApiResponse[models.AssignedTemplateTags]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	var request models.AssignTemplateTagsRequest
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	name, tag, apiErr := templateRef(request.Target)
	if apiErr != nil {
		return response, apiErr
	}
	tags, apiErr := templateWriteTags(request.Tags, false)
	if apiErr != nil {
		return response, apiErr
	}
	namespace := sc.templateNamespace(user)
	buildID, err := sc.manager.AssignTemplateTags(r.Context(), namespace, name, tag, tags)
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	return web.ApiResponse[models.AssignedTemplateTags]{Code: http.StatusCreated, Body: models.AssignedTemplateTags{
		Tags: tags, BuildID: buildID,
	}}, nil
}

// RemoveTemplateTags removes the named tags from every Build of the
// template name.
func (sc *Controller) RemoveTemplateTags(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	var response web.ApiResponse[struct{}]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	var request models.DeleteTemplateTagsRequest
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	name, tag, apiErr := templateRef(request.Name)
	if apiErr != nil {
		return response, apiErr
	}
	if tag != "" {
		return response, badRequest("remove request name must not carry a tag")
	}
	tags, apiErr := templateWriteTags(request.Tags, true)
	if apiErr != nil {
		return response, apiErr
	}
	namespace := sc.templateNamespace(user)
	if err := sc.manager.RemoveTemplateTags(r.Context(), namespace, name, tags); err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	return web.ApiResponse[struct{}]{Code: http.StatusNoContent, EmptyBody: true}, nil
}

// GetTemplateCollection handles tags and builds. The reserved name "aliases"
// always goes to the more specific alias route, even for /templates/aliases/tags.
func (sc *Controller) GetTemplateCollection(r *http.Request) (web.ApiResponse[any], *web.ApiError) {
	switch r.PathValue("qualifier") {
	case "tags":
		resp, err := sc.ListTemplateTags(r)
		return web.ApiResponse[any]{Code: resp.Code, Body: resp.Body, Headers: resp.Headers}, err
	case "builds":
		resp, err := sc.ListTemplateBuilds(r)
		return web.ApiResponse[any]{Code: resp.Code, Body: resp.Body, Headers: resp.Headers}, err
	default:
		return web.ApiResponse[any]{}, &web.ApiError{Code: http.StatusNotFound, Message: "template route not found"}
	}
}

func (sc *Controller) templateTagScope(r *http.Request) (string, string, *web.ApiError) {
	user := GetUserFromContext(r.Context())
	if user == nil {
		return "", "", &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	name, _, apiErr := templateRef(r.PathValue("templateID"))
	return sc.templateNamespace(user), name, apiErr
}

// ListTemplateTags reports the latest assignment per tag, including non-Ready targets.
func (sc *Controller) ListTemplateTags(r *http.Request) (web.ApiResponse[[]models.TemplateTag], *web.ApiError) {
	var response web.ApiResponse[[]models.TemplateTag]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	entries, err := sc.manager.ListTemplateTags(r.Context(), namespace, name)
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	body := make([]models.TemplateTag, len(entries))
	for i, entry := range entries {
		body[i] = models.TemplateTag{Tag: entry.Tag, BuildID: entry.BuildID, CreatedAt: entry.AssignedAt}
	}
	return web.ApiResponse[[]models.TemplateTag]{Code: http.StatusOK, Body: body}, nil
}

func (a tagCursor) compareGroup(b tagCursor, order string) int {
	name := cmp.Compare(a.key, b.key)
	switch order {
	case "name_desc":
		return -name
	case "latest_asc":
		return cmp.Or(a.assignedAt.Compare(b.assignedAt), name)
	case tagGroupsSortLatestDesc:
		return cmp.Or(b.assignedAt.Compare(a.assignedAt), name)
	default: // name_asc
		return name
	}
}

// ListTemplateTagGroups lists the template's ready tags with their most
// recent ready assignments, keyset-paginated over tags.
func (sc *Controller) ListTemplateTagGroups(r *http.Request) (web.ApiResponse[models.TemplateTagGroupsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagGroupsResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	values, apiErr := parseTemplateQuery(r.URL.RawQuery, "tag groups", "assignmentLimit", "tagsLimit", "tagsCursor", "search", "sort")
	if apiErr != nil {
		return response, apiErr
	}
	assignmentLimit, apiErr := templateQueryLimit(values, "assignmentLimit", tagGroupsAssignmentLimitDefault, tagGroupsAssignmentLimitMax)
	if apiErr != nil {
		return response, apiErr
	}
	tagsLimit, apiErr := templateQueryLimit(values, "tagsLimit", tagGroupsLimitDefault, tagGroupsLimitMax)
	if apiErr != nil {
		return response, apiErr
	}
	search := normalizeTemplateTag(values.Get("search"))
	if len(search) > tagGroupsSearchMaxLength {
		return response, badRequest("search must be at most %d characters", tagGroupsSearchMaxLength)
	}
	if search != "" && !templatebuild.ValidTag(search) {
		return response, badRequest("search must contain only letters, digits, dots, underscores, and hyphens")
	}
	order := cmp.Or(values.Get("sort"), tagGroupsSortLatestDesc)
	if !slices.Contains([]string{tagGroupsSortLatestDesc, "latest_asc", "name_desc", "name_asc"}, order) {
		return response, badRequest("sort must be latest_desc, latest_asc, name_asc, or name_desc")
	}
	after, apiErr := parseTagCursor(values.Get("tagsCursor"), order)
	if apiErr != nil {
		return response, apiErr
	}

	groups, err := sc.manager.ListTemplateTagGroups(r.Context(), namespace, name)
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	tags := make([]tagCursor, 0, len(groups))
	for tag, assignments := range groups {
		cursor := tagCursor{assignedAt: assignments[0].AssignedAt, key: tag}
		if strings.Contains(tag, search) && (after == nil || cursor.compareGroup(*after, order) > 0) {
			tags = append(tags, cursor)
		}
	}
	slices.SortFunc(tags, func(a, b tagCursor) int { return a.compareGroup(b, order) })
	page := tags[:min(len(tags), tagsLimit)]
	body := models.TemplateTagGroupsResponse{Tags: make([]models.TemplateTagGroup, len(page))}
	for i, tag := range page {
		assignments := groups[tag.key]
		body.Tags[i] = models.TemplateTagGroup{
			Tag:         tag.key,
			Assignments: convertTagAssignments(assignments, assignmentLimit),
			HasMore:     len(assignments) > assignmentLimit,
		}
	}
	if len(tags) > len(page) {
		last := page[len(page)-1]
		cursor := fmt.Sprintf("%s|%s|%s", order, last.assignedAt.Format(time.RFC3339Nano), last.key)
		body.NextCursor = &cursor
	}
	return web.ApiResponse[models.TemplateTagGroupsResponse]{Code: http.StatusOK, Body: body}, nil
}

// CountTemplateTags returns the number of distinct ready tags.
func (sc *Controller) CountTemplateTags(r *http.Request) (web.ApiResponse[models.TemplateTagsCountResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagsCountResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	total, err := sc.manager.CountTemplateTags(r.Context(), namespace, name)
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	return web.ApiResponse[models.TemplateTagsCountResponse]{Code: http.StatusOK, Body: models.TemplateTagsCountResponse{Total: total}}, nil
}

// TemplateTagExists reports whether the tag has at least one ready
// assignment and echoes the normalized tag.
func (sc *Controller) TemplateTagExists(r *http.Request) (web.ApiResponse[models.TemplateTagExistsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagExistsResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	values, apiErr := parseTemplateQuery(r.URL.RawQuery, "tag existence", "tag")
	if apiErr != nil {
		return response, apiErr
	}
	tag, apiErr := parseTemplateTag(values.Get("tag"), false)
	if apiErr != nil {
		return response, apiErr
	}
	exists, err := sc.manager.TemplateTagExists(r.Context(), namespace, name, tag)
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	return web.ApiResponse[models.TemplateTagExistsResponse]{Code: http.StatusOK, Body: models.TemplateTagExistsResponse{Exists: exists, NormalizedTag: tag}}, nil
}

// ListTemplateTagAssignments lists one tag's ready assignments, latest
// first, with keyset cursor pagination.
func (sc *Controller) ListTemplateTagAssignments(r *http.Request) (web.ApiResponse[models.TemplateTagAssignmentsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagAssignmentsResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	values, apiErr := parseTemplateQuery(r.URL.RawQuery, "tag assignments", "cursor", limitQuery)
	if apiErr != nil {
		return response, apiErr
	}
	limit, apiErr := templateQueryLimit(values, limitQuery, tagAssignmentsLimitDefault, tagAssignmentsLimitMax)
	if apiErr != nil {
		return response, apiErr
	}
	after, apiErr := parseTagCursor(values.Get("cursor"), "")
	if apiErr != nil {
		return response, apiErr
	}
	tag, apiErr := parseTemplateTag(r.PathValue("tag"), false)
	if apiErr != nil {
		return response, apiErr
	}
	assignments, err := sc.manager.ListTemplateTagAssignments(r.Context(), namespace, name, tag)
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	if after != nil {
		cursor := sandboxmanager.TemplateTagAssignment{AssignmentID: after.key, AssignedAt: after.assignedAt}
		// The manager uses the same ordering as the cursor.
		start := sort.Search(len(assignments), func(index int) bool {
			return sandboxmanager.CompareTemplateTagAssignments(cursor, assignments[index]) < 0
		})
		assignments = assignments[start:]
	}
	body := models.TemplateTagAssignmentsResponse{Data: convertTagAssignments(assignments, limit)}
	if len(assignments) > limit {
		last := assignments[limit-1]
		cursor := fmt.Sprintf("%s|%s", last.AssignedAt.Format(time.RFC3339Nano), last.AssignmentID)
		body.NextCursor = &cursor
	}
	return web.ApiResponse[models.TemplateTagAssignmentsResponse]{Code: http.StatusOK, Body: body}, nil
}

func convertTagAssignments(assignments []sandboxmanager.TemplateTagAssignment, limit int) []models.TemplateTagAssignment {
	converted := make([]models.TemplateTagAssignment, min(len(assignments), limit))
	for i := range converted {
		converted[i] = models.TemplateTagAssignment(assignments[i])
	}
	return converted
}

type tagCursor struct {
	assignedAt time.Time
	key        string
}

// Group cursors prefix the assignment timestamp and tag with the requested sort.
// Assignment cursors carry the timestamp and assignment ID.
func parseTagCursor(raw, order string) (*tagCursor, *web.ApiError) {
	if raw == "" {
		return nil, nil
	}
	if order != "" {
		var ok bool
		if raw, ok = strings.CutPrefix(raw, order+"|"); !ok {
			return nil, badRequest("tagsCursor must match the requested sort")
		}
	}
	timestamp, key, _ := strings.Cut(raw, "|")
	assignedAt, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || key == "" {
		return nil, badRequest("cursor requires an RFC3339 timestamp and a non-empty key")
	}
	return &tagCursor{assignedAt: assignedAt, key: key}, nil
}

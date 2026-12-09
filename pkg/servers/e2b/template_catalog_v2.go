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
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/pagination"
)

const templatePageLimit = 100

func parseTemplatePage(raw string, filters ...string) (url.Values, int, *web.ApiError) {
	values, apiErr := parseTemplateQuery(raw, "template list", append([]string{limitQuery, nextTokenQuery}, filters...)...)
	if apiErr != nil {
		return nil, 0, apiErr
	}
	if token := values.Get(nextTokenQuery); token != "" && !pagination.ValidStableToken(token) {
		return nil, 0, badRequest("invalid nextToken")
	}
	limit := templatePageLimit
	if values.Has(limitQuery) {
		parsed, err := strconv.Atoi(values.Get(limitQuery))
		if err != nil || parsed < 1 || parsed > templatePageLimit {
			return nil, 0, badRequest("limit must be between 1 and 100")
		}
		limit = parsed
	}
	return values, limit, nil
}

func templatePageHeaders(token string) map[string]string {
	if token == "" {
		return nil
	}
	return map[string]string{"X-Next-Token": token}
}

func (sc *Controller) ListTemplatesV2(r *http.Request) (web.ApiResponse[[]*models.TemplateInfo], *web.ApiError) {
	values, limit, apiErr := parseTemplatePage(r.URL.RawQuery)
	if apiErr != nil {
		return web.ApiResponse[[]*models.TemplateInfo]{}, apiErr
	}
	response, apiErr := sc.listTemplates(r, true)
	if apiErr != nil {
		return response, apiErr
	}
	p := pagination.Paginator[*models.TemplateInfo]{
		Limit: limit, NextToken: values.Get(nextTokenQuery),
		GetKey:       func(info *models.TemplateInfo) string { return info.TemplateID },
		GetUniqueKey: func(info *models.TemplateInfo) string { return fmt.Sprintf("%t/%s", info.Public, info.Namespace) },
		Filter:       func(*models.TemplateInfo) bool { return true },
	}
	var token string
	response.Body, token = p.Apply(response.Body)
	response.Headers = templatePageHeaders(token)
	return response, nil
}

// The template ID of a catalog group is its logical name. V2 queries
// do not accept tag-qualified names (including the reserved default tag).
func (sc *Controller) templateHistory(r *http.Request) (*infra.TemplateEntry, []infra.TemplateBuild, *infra.TemplateInfo, *web.ApiError) {
	user := GetUserFromContext(r.Context())
	if user == nil {
		return nil, nil, nil, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	name := r.PathValue("templateID")
	if name == "" || strings.Contains(name, ":") {
		return nil, nil, nil, badRequest("template ID must not contain a tag")
	}
	namespace := sc.getNamespaceOfUser(user)
	if _, _, apiErr := templateRef(name); apiErr == nil {
		entry, builds, err := sc.manager.GetCatalogHistory(r.Context(), namespace, sc.templateNamespace(user), name)
		if err != nil {
			return nil, nil, nil, templateAPIError(r.Context(), err)
		}
		if entry != nil {
			return entry, builds, nil, nil
		}
	}
	legacy, err := sc.manager.GetTemplate(r.Context(), namespace, name)
	if err != nil {
		return nil, nil, nil, templateAPIError(r.Context(), err)
	}
	return nil, nil, &legacy, nil
}

func catalogBuildUpdatedAt(build infra.TemplateBuild) time.Time {
	if build.FinishedAt != nil {
		return *build.FinishedAt
	}
	return build.CreatedAt
}

func catalogBuildV2(build infra.TemplateBuild) models.TemplateBuildV2 {
	cpu, memory, disk := e2bResource(build.Resources)
	return models.TemplateBuildV2{
		BuildID: build.BuildID, Status: catalogBuildStatus(build),
		CreatedAt: build.CreatedAt, UpdatedAt: catalogBuildUpdatedAt(build), FinishedAt: build.FinishedAt,
		CPUCount: int(cpu), MemoryMB: int(memory), DiskSizeMB: int(disk),
		EnvdVersion: envdVersion,
	}
}

func legacyBuildV2(tmpl infra.TemplateInfo) models.TemplateBuildV2 {
	cpu, memory, disk := e2bTemplateResource(tmpl)
	build := models.TemplateBuildV2{
		BuildID: tmpl.Name, Status: buildStatusReady, CreatedAt: tmpl.CreatedAt, UpdatedAt: tmpl.CreatedAt,
		CPUCount: cpu, MemoryMB: memory, DiskSizeMB: disk, EnvdVersion: envdVersion,
	}
	if tmpl.Terminating {
		build.Status = buildStatusWaiting
	}
	return build
}

func (sc *Controller) GetTemplateV2(r *http.Request) (web.ApiResponse[models.TemplateV2], *web.ApiError) {
	var response web.ApiResponse[models.TemplateV2]
	entry, _, legacy, apiErr := sc.templateHistory(r)
	if apiErr != nil {
		return response, apiErr
	}
	var body models.TemplateV2
	if entry == nil {
		build := legacyBuildV2(*legacy)
		body = models.TemplateV2{
			TemplateID: legacy.Name, Names: []string{legacy.Name}, Public: true,
			CreatedAt: legacy.CreatedAt, UpdatedAt: legacy.CreatedAt, BuildCount: 1, BuildStatus: build.Status,
		}
		if build.Status == buildStatusReady {
			body.DefaultBuild = &build
		}
	} else {
		body = models.TemplateV2{
			TemplateID: entry.Build.Name, Names: []string{entry.Build.Name}, BuildCount: entry.BuildCount,
			CreatedAt: entry.CreatedAt, UpdatedAt: catalogBuildUpdatedAt(entry.LatestBuild),
			BuildStatus: catalogBuildStatus(entry.LatestBuild),
		}
		if entry.Build.Deliverable {
			if !entry.Build.ProjectionValid {
				return response, badRequest("template build %s cannot be represented", entry.Build.BuildID)
			}
			build := catalogBuildV2(entry.Build)
			body.DefaultBuild = &build
		}
	}
	return web.ApiResponse[models.TemplateV2]{Code: http.StatusOK, Body: body}, nil
}

func parseTemplateQuery(raw, kind string, allowed ...string) (url.Values, *web.ApiError) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, badRequest("invalid %s query", kind)
	}
	for name, occurrences := range values {
		if !slices.Contains(allowed, name) {
			return nil, badRequest("query %s is not supported", name)
		}
		if len(occurrences) != 1 {
			return nil, badRequest("query %s must occur once", name)
		}
	}
	return values, nil
}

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

	"k8s.io/utils/ptr"

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/pagination"
)

const templatePageLimit = 100

func parseTemplatePage(raw string) (url.Values, int, *web.ApiError) {
	values, apiErr := parseTemplateQuery(raw, "template list", limitQuery, nextTokenQuery)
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
	if token != "" {
		response.Headers = map[string]string{"X-Next-Token": token}
	}
	return response, nil
}

func catalogBuildUpdatedAt(build infra.TemplateBuild) time.Time {
	return ptr.Deref(build.FinishedAt, build.CreatedAt)
}

func templateBuildV2(info *models.TemplateInfo, finishedAt *time.Time) *models.TemplateBuildV2 {
	return &models.TemplateBuildV2{
		BuildID: info.BuildID, Status: info.BuildStatus, EnvdVersion: info.EnvdVersion,
		CPUCount: info.CPUCount, MemoryMB: info.MemoryMB, DiskSizeMB: info.DiskSizeMB,
		CreatedAt: info.CreatedAt, UpdatedAt: ptr.Deref(finishedAt, info.UpdatedAt), FinishedAt: finishedAt,
	}
}

func (sc *Controller) GetTemplateV2(r *http.Request) (web.ApiResponse[models.TemplateV2], *web.ApiError) {
	var response web.ApiResponse[models.TemplateV2]
	ctx := r.Context()
	user := GetUserFromContext(ctx)
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	// V2 identifies a catalog group by its untagged logical name.
	name := r.PathValue("templateID")
	if name == "" || strings.Contains(name, ":") {
		return response, badRequest("template ID must not contain a tag")
	}
	namespace := sc.getNamespaceOfUser(user)
	var entry *sandboxmanager.TemplateEntry
	if _, _, apiErr := templateRef(name); apiErr == nil {
		var err error
		entry, err = sc.manager.GetCatalogEntry(ctx, namespace, sc.templateNamespace(user), name)
		if err != nil {
			return response, templateAPIError(r, sc.templateNamespace(user), name, err)
		}
	}
	var body models.TemplateV2
	if entry == nil {
		legacy, err := sc.manager.GetTemplate(ctx, namespace, name)
		if err != nil {
			return response, templateAPIError(r, namespace, name, err)
		}
		info := legacyTemplateInfo(legacy, true)
		body = models.TemplateV2{
			TemplateID: info.TemplateID, Names: info.Names, Public: info.Public,
			CreatedAt: info.CreatedAt, UpdatedAt: info.UpdatedAt, BuildCount: info.BuildCount, BuildStatus: info.BuildStatus,
		}
		if info.BuildStatus == buildStatusReady {
			body.DefaultBuild = templateBuildV2(info, nil)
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
			body.DefaultBuild = templateBuildV2(catalogTemplateInfo(entry.Build, entry.BuildCount), entry.Build.FinishedAt)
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

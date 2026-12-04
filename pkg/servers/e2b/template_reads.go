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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/pagination"
)

// GetTemplateV2 serves GET /v2/templates/{templateID}, the detail read used by
// SDK Template.getInfo(). It shares the lookup and error mapping of GetTemplate
// and projects the same single-build view onto TemplateV2.
func (sc *Controller) GetTemplateV2(r *http.Request) (web.ApiResponse[*models.TemplateV2], *web.ApiError) {
	resp, apiErr := sc.GetTemplate(r)
	if apiErr != nil {
		return web.ApiResponse[*models.TemplateV2]{}, apiErr
	}

	tmpl := resp.Body
	// The template projection always carries exactly one build, the default one.
	build := tmpl.Builds[0]
	info := &models.TemplateV2{
		TemplateID:    tmpl.TemplateID,
		Names:         tmpl.Names,
		Public:        tmpl.Public,
		CreatedAt:     tmpl.CreatedAt,
		UpdatedAt:     tmpl.UpdatedAt,
		LastSpawnedAt: tmpl.LastSpawnedAt,
		SpawnCount:    tmpl.SpawnCount,
		BuildCount:    len(tmpl.Builds),
		BuildStatus:   build.Status,
	}
	if build.Status == "ready" {
		info.DefaultBuild = &build
	}
	return web.ApiResponse[*models.TemplateV2]{
		Code: http.StatusOK,
		Body: info,
	}, nil
}

// ListTemplateBuilds serves GET /templates/{templateID}/builds, the paged read
// used by SDK Template.listBuilds(). The projection exposes one build, tagged
// "default"; statuses and tags filter it and limit/nextToken page it.
func (sc *Controller) ListTemplateBuilds(r *http.Request) (web.ApiResponse[[]*models.TemplateBuildWithTags], *web.ApiError) {
	empty := web.ApiResponse[[]*models.TemplateBuildWithTags]{}
	query := r.URL.Query()
	limit := models.MaxListLimit
	if v := query.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < models.MinListLimit || n > models.MaxListLimit {
			return empty, &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Invalid limit: %v, must be between %d and %d", v, models.MinListLimit, models.MaxListLimit),
			}
		}
		limit = n
	}
	var statuses, tags []string
	if v := query.Get("statuses"); v != "" {
		statuses = strings.Split(v, ",")
	}
	if v := query.Get("tags"); v != "" {
		tags = strings.Split(v, ",")
	}

	resp, apiErr := sc.GetTemplate(r)
	if apiErr != nil {
		return empty, apiErr
	}
	builds := make([]*models.TemplateBuildWithTags, 0, len(resp.Body.Builds))
	for _, build := range resp.Body.Builds {
		builds = append(builds, &models.TemplateBuildWithTags{Build: build, Tags: []string{"default"}})
	}

	paged, nextToken := (&pagination.Paginator[*models.TemplateBuildWithTags]{
		Limit:     limit,
		NextToken: query.Get("nextToken"),
		GetKey: func(build *models.TemplateBuildWithTags) string {
			return build.CreatedAt.Format(time.RFC3339)
		},
		Filter: func(build *models.TemplateBuildWithTags) bool {
			if len(statuses) > 0 && !slices.Contains(statuses, build.Status) {
				return false
			}
			return len(tags) == 0 || slices.ContainsFunc(build.Tags, func(tag string) bool {
				return slices.Contains(tags, tag)
			})
		},
	}).Apply(builds)

	var headers map[string]string
	if nextToken != "" {
		headers = map[string]string{"x-next-token": nextToken}
	}
	return web.ApiResponse[[]*models.TemplateBuildWithTags]{
		Code:    http.StatusOK,
		Headers: headers,
		Body:    paged,
	}, nil
}

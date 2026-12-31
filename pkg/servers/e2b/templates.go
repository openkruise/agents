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
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/templatebuild"
	"github.com/openkruise/agents/pkg/utils/pagination"
)

const (
	templatePageLimit = 100
	// Keep the version previously advertised for legacy pools and checkpoints.
	legacyTemplateEnvdVersion   = "0.1.1"
	msgTemplateCacheUnavailable = "Cache not available"
)

// ListTemplates returns a list of all templates
func (sc *Controller) ListTemplates(r *http.Request) (web.ApiResponse[[]*models.TemplateInfo], *web.ApiError) {
	return sc.listTemplates(r, false)
}

func (sc *Controller) ListTemplatesV2(r *http.Request) (web.ApiResponse[[]*models.TemplateInfo], *web.ApiError) {
	return sc.listTemplates(r, true)
}

func (sc *Controller) listTemplates(r *http.Request, v2 bool) (web.ApiResponse[[]*models.TemplateInfo], *web.ApiError) {
	var response web.ApiResponse[[]*models.TemplateInfo]
	log := klog.FromContext(r.Context())
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgUserNotFound}
	}
	var values url.Values
	var limit int
	if v2 {
		var apiErr *web.ApiError
		values, limit, apiErr = parseTemplatePage(r.URL.RawQuery)
		if apiErr != nil {
			return response, apiErr
		}
	}
	namespace := sc.getNamespaceOfUser(user)
	log.Info("will list templates", "user", user.Name, "userID", user.ID, "namespace", namespace)

	pools, err := sc.manager.ListPools(r.Context(), namespace)
	if err != nil {
		if errors.GetErrCode(err) == errors.ErrorUnavailable {
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgTemplateCacheUnavailable}
		}
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: fmt.Sprintf("Failed to list templates: %v", err)}
	}

	buildNamespace := sc.templateNamespace(user)
	templates, err := sc.manager.ListTemplates(r.Context(), buildNamespace)
	if err != nil {
		return response, templateAPIError(r, buildNamespace, "", err)
	}
	response.Code = http.StatusOK
	response.Body = make([]*models.TemplateInfo, 0, len(pools)+len(templates))
	for _, pool := range pools {
		response.Body = append(response.Body, legacyTemplateInfo(pool, v2))
	}
	for _, tmpl := range templates {
		if info := listedTemplateInfo(tmpl, v2); info != nil {
			response.Body = append(response.Body, info)
		}
	}

	// V1 returns all items. V2 uses the same order with a stable cursor.
	p := pagination.Paginator[*models.TemplateInfo]{
		Limit: limit, NextToken: values.Get(nextTokenQuery),
		GetKey: func(info *models.TemplateInfo) string { return newestFirstKey(info.CreatedAt) },
		GetUniqueKey: func(info *models.TemplateInfo) string {
			return fmt.Sprintf("%s/%t/%s", info.TemplateID, info.Public, info.Namespace)
		},
		Filter: func(*models.TemplateInfo) bool { return true },
	}
	var token string
	response.Body, token = p.Apply(response.Body)
	response.Headers = templatePageHeaders(token)
	return response, nil
}

// GetTemplate looks up a template by name, optionally qualified by a tag or Build ID.
func (sc *Controller) GetTemplate(r *http.Request) (web.ApiResponse[*models.Template], *web.ApiError) {
	var response web.ApiResponse[*models.Template]
	log := klog.FromContext(r.Context())
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgUserNotFound}
	}

	values, limit, apiErr := parseTemplatePage(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	templateID := r.PathValue("templateID")
	namespace := sc.getNamespaceOfUser(user)
	log.Info("will get template", "user", user.Name, "userID", user.ID, "templateID", templateID, "namespace", namespace)
	// Legacy pool names that are not template names keep the existing lookup.
	if catalogName, tag, apiErr := templateRef(templateID); apiErr == nil {
		buildNamespace := sc.templateNamespace(user)
		entry, err := sc.manager.ResolveTemplateBuild(r.Context(), buildNamespace, catalogName, tag)
		if err != nil {
			if errors.GetErrCode(err) == errors.ErrorUnavailable {
				return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgTemplateCacheUnavailable}
			}
			return response, templateAPIError(r, buildNamespace, catalogName, err)
		}
		if entry != nil {
			info := catalogGroupInfo(*entry)
			return templateDetail(info, entry.Builds, limit, values.Get(nextTokenQuery)), nil
		}
	}

	template, err := sc.manager.GetPool(r.Context(), namespace, templateID)
	if err != nil {
		switch errors.GetErrCode(err) {
		case errors.ErrorUnavailable:
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgTemplateCacheUnavailable}
		case errors.ErrorNotFound:
			return response, &web.ApiError{Code: http.StatusNotFound, Message: fmt.Sprintf("Template not found: %s", templateID)}
		default:
			log.Error(err, "failed to get template", "templateID", templateID)
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: "Failed to get template"}
		}
	}

	return templateDetail(legacyTemplateInfo(template, true), nil, limit, values.Get(nextTokenQuery)), nil
}

// V2 queries use the template name alone, without a tag or a :default suffix.
func (sc *Controller) templateHistory(r *http.Request) (*infra.TemplateBuildGroup, *models.TemplateInfo, *web.ApiError) {
	user := GetUserFromContext(r.Context())
	if user == nil {
		return nil, nil, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	name := r.PathValue("templateID")
	if name == "" || strings.Contains(name, ":") {
		return nil, nil, badRequest("template ID must not contain a tag")
	}
	namespace := sc.getNamespaceOfUser(user)
	if normalized, _, apiErr := templateRef(name); apiErr == nil {
		name = normalized
		buildNamespace := sc.templateNamespace(user)
		entry, err := sc.manager.GetTemplateBuildGroup(r.Context(), namespace, buildNamespace, name)
		if err != nil {
			return nil, nil, templateAPIError(r, buildNamespace, name, err)
		}
		if entry != nil {
			return entry, nil, nil
		}
	}
	legacy, err := sc.manager.GetPool(r.Context(), namespace, name)
	if err != nil {
		return nil, nil, templateAPIError(r, namespace, name, err)
	}
	return nil, legacyTemplateInfo(legacy, true), nil
}

func (sc *Controller) GetTemplateV2(r *http.Request) (web.ApiResponse[models.TemplateV2], *web.ApiError) {
	entry, info, apiErr := sc.templateHistory(r)
	if apiErr != nil {
		return web.ApiResponse[models.TemplateV2]{}, apiErr
	}
	var body models.TemplateV2
	if entry == nil {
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
			body.DefaultBuild = templateBuildV2(catalogTemplateInfo(entry.Build, entry.BuildCount), entry.Build.FinishedAt)
		}
	}
	return web.ApiResponse[models.TemplateV2]{Code: http.StatusOK, Body: body}, nil
}

// GetTemplateAlias checks group existence or a tag with a Ready holder.
func (sc *Controller) GetTemplateAlias(r *http.Request) (web.ApiResponse[models.TemplateAliasResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateAliasResponse]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	alias := r.PathValue("alias")
	var exists bool
	var err error
	if name, tag, apiErr := templateRef(alias); apiErr == nil {
		alias = name
		namespace := sc.templateNamespace(user)
		if tag == "" {
			exists, err = sc.manager.TemplateExists(r.Context(), namespace, name)
		} else {
			// Both explicit tags and Build IDs must resolve to a Ready Build.
			var entry *infra.TemplateBuildGroup
			entry, err = sc.manager.ResolveTemplateBuild(r.Context(), namespace, name, tag)
			exists = entry != nil
			if err == nil && !exists {
				return response, &web.ApiError{Code: http.StatusNotFound, Message: "Template tag not found"}
			}
		}
		if err != nil {
			return response, templateAPIError(r, namespace, name, err)
		}
	}
	if !exists {
		exists, err = sc.manager.HasPool(r.Context(), infra.HasPoolOptions{Namespace: sc.getNamespaceOfUser(user), Name: alias})
		if err != nil {
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: templateLookupErrorMessage}
		}
	}
	if !exists {
		return response, &web.ApiError{Code: http.StatusNotFound, Message: "Template not found"}
	}
	return web.ApiResponse[models.TemplateAliasResponse]{Code: http.StatusOK, Body: models.TemplateAliasResponse{TemplateID: alias, Public: false}}, nil
}

// DeleteTemplate deletes a named template group or a legacy checkpoint.
func (sc *Controller) DeleteTemplate(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	var response web.ApiResponse[struct{}]
	templateID := r.PathValue("templateID")
	ctx := r.Context()
	log := klog.FromContext(ctx)
	log.Info("delete template request received", "templateID", templateID)

	user := GetUserFromContext(ctx)
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}

	namespace := sc.getNamespaceOfUser(user)
	// Only untagged references and :default can delete catalog entries.
	// Keep other references intact for legacy checkpoint lookup.
	if catalogName, tag, apiErr := templateRef(templateID); apiErr == nil && tag == "" {
		buildNamespace := sc.templateNamespace(user)
		handled, err := sc.manager.DeleteCatalogTemplate(ctx, namespace, buildNamespace, catalogName)
		if err != nil {
			return response, templateAPIError(r, buildNamespace, catalogName, err)
		}
		if handled {
			return web.ApiResponse[struct{}]{Code: http.StatusNoContent, EmptyBody: true}, nil
		}
	}
	isSandboxSetTemplate, err := sc.manager.HasPool(ctx, infra.HasPoolOptions{
		Namespace: namespace,
		Name:      templateID,
	})
	if err != nil {
		log.Error(err, "failed to check template existence", "templateID", templateID)
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: templateLookupErrorMessage}
	}
	if isSandboxSetTemplate {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "Deleting SandboxSet-backed templates through the E2B API is not supported"}
	}

	if err := sc.manager.DeleteCheckpoint(ctx, user.ID.String(), infra.DeleteCheckpointOptions{
		Namespace:    namespace,
		CheckpointID: templateID,
	}); err != nil {
		log.Error(err, "failed to delete template", "templateID", templateID)
		// Legacy deletion also succeeds when the checkpoint is missing or inaccessible.
		if code := errors.GetErrCode(err); code != errors.ErrorNotFound && code != errors.ErrorNotAllowed {
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: "Failed to delete template"}
		}
	} else {
		log.Info("template deleted", "templateID", templateID)
	}
	return web.ApiResponse[struct{}]{Code: http.StatusNoContent}, nil
}

// A shared pool advertises one build and no spawn accounting. V1 exposes
// deletion directly, while V2 uses the SDK's waiting status.
func legacyTemplateInfo(tmpl infra.TemplateInfo, v2 bool) *models.TemplateInfo {
	info := newTemplateInfo(tmpl)
	info.Namespace = tmpl.Namespace
	info.BuildID = uuid.NewSHA1(uuid.NameSpaceURL, []byte("sandboxset/"+tmpl.Namespace+"/"+tmpl.Name)).String()
	info.Public = true
	info.Aliases = []string{tmpl.Name}
	info.BuildCount = 1
	info.EnvdVersion = legacyTemplateEnvdVersion
	info.BuildStatus = buildStatusReady
	if tmpl.Terminating {
		info.BuildStatus = "deleting"
		if v2 {
			info.BuildStatus = buildStatusWaiting
		}
	}
	return info
}

func templateDetail(info *models.TemplateInfo, builds []infra.TemplateBuild, limit int, token string) web.ApiResponse[*models.Template] {
	page, next := templateBuildPage(builds, info, nil, buildHistoryFilter{}, limit, token)
	detail := &models.Template{TemplateInfo: *info, Builds: make([]models.TemplateBuildV2, len(page))}
	for i := range page {
		detail.Builds[i] = page[i].TemplateBuildV2
		if len(builds) == 0 {
			detail.Builds[i].FinishedAt = &info.CreatedAt
		}
	}
	return web.ApiResponse[*models.Template]{Code: http.StatusOK, Body: detail, Headers: templatePageHeaders(next)}
}

func listedTemplateInfo(tmpl sandboxmanager.TemplateInfo, v2 bool) *models.TemplateInfo {
	// Both E2B list schemas require a Build ID.
	if tmpl.Catalog == nil {
		return nil
	}
	info := catalogGroupInfo(*tmpl.Catalog)
	if !v2 {
		info.BuildStatus = catalogBuildStatus(tmpl.Catalog.Build)
	}
	return info
}

func catalogGroupInfo(group infra.TemplateBuildGroup) *models.TemplateInfo {
	info := catalogTemplateInfo(group.Build, group.BuildCount)
	info.Namespace = group.Build.Namespace
	info.BuildStatus = catalogBuildStatus(group.LatestBuild)
	info.CreatedAt = group.CreatedAt
	info.UpdatedAt = catalogBuildUpdatedAt(group.LatestBuild)
	return info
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

func catalogTemplateInfo(build infra.TemplateBuild, count int) *models.TemplateInfo {
	info := newTemplateInfo(sandboxmanager.TemplateFromBuild(build))
	info.BuildID = build.BuildID
	info.Aliases = []string{}
	info.BuildCount = count
	info.EnvdVersion = envdVersion
	info.BuildStatus = catalogBuildStatus(build)
	return info
}

// E2B reports one size per template. Resolve each unit independently before
// summing, then round once and apply the bounds of the response fields.
func newTemplateInfo(tmpl infra.TemplateInfo) *models.TemplateInfo {
	var cpuMilli, memoryBytes, diskBytes int64
	for _, unit := range tmpl.Resources {
		cpuMilli = addTemplateAmount(cpuMilli, unit.Limits.CPUMilli, unit.Requests.CPUMilli)
		memoryBytes = addTemplateAmount(memoryBytes, unit.Limits.MemoryBytes, unit.Requests.MemoryBytes)
		diskBytes = addTemplateAmount(diskBytes, unit.Limits.DiskBytes, unit.Requests.DiskBytes)
	}
	return &models.TemplateInfo{
		TemplateID: tmpl.Name, Names: []string{tmpl.Name},
		CreatedAt: tmpl.CreatedAt, UpdatedAt: tmpl.CreatedAt,
		CPUCount:   templateSize(cpuMilli, 1000, 1),
		MemoryMB:   templateSize(memoryBytes, 1<<20, 128),
		DiskSizeMB: templateSize(diskBytes, 1<<20, 0),
	}
}

func addTemplateAmount(total, limit, request int64) int64 {
	amount := cmp.Or(limit, request)
	return total + min(amount, math.MaxInt64-total)
}

func templateSize(total, unit, minimum int64) int {
	// Clamp before rounding so adding the partial unit cannot overflow.
	total = min(total, math.MaxInt32*unit)
	return int(max((total+unit-1)/unit, minimum))
}

func catalogBuildStatus(build infra.TemplateBuild) string {
	switch build.State {
	case templatebuild.Failed:
		return buildStatusError
	case templatebuild.Pending:
		return buildStatusWaiting
	case templatebuild.Ready:
		return buildStatusReady
	default:
		return "building"
	}
}

type buildHistoryFilter struct {
	statuses []string
	tags     []string
}

func parseBuildHistoryFilter(values url.Values) (buildHistoryFilter, *web.ApiError) {
	var filter buildHistoryFilter
	if values.Has("statuses") {
		filter.statuses = strings.Split(values.Get("statuses"), ",")
		for _, status := range filter.statuses {
			if !slices.Contains([]string{"building", buildStatusWaiting, buildStatusReady, buildStatusError}, status) {
				return buildHistoryFilter{}, badRequest("invalid build status %q", status)
			}
		}
	}
	if values.Has("tags") {
		filter.tags = strings.Split(values.Get("tags"), ",")
		if len(filter.tags) > 100 {
			return buildHistoryFilter{}, badRequest("tags filter accepts at most 100 values")
		}
		for index, value := range filter.tags {
			tag, apiErr := parseTemplateTag(value)
			if apiErr != nil {
				return buildHistoryFilter{}, apiErr
			}
			filter.tags[index] = tag
		}
	}
	return filter, nil
}

func (f buildHistoryFilter) matches(build models.TemplateBuildWithTags) bool {
	if len(f.statuses) > 0 && !slices.Contains(f.statuses, build.Status) {
		return false
	}
	for _, tag := range f.tags {
		if slices.Contains(build.Tags, tag) {
			return true
		}
	}
	return len(f.tags) == 0
}

func (sc *Controller) ListTemplateBuilds(r *http.Request) (web.ApiResponse[[]models.TemplateBuildWithTags], *web.ApiError) {
	var response web.ApiResponse[[]models.TemplateBuildWithTags]
	values, limit, apiErr := parseTemplatePage(r.URL.RawQuery, "statuses", "tags")
	if apiErr != nil {
		return response, apiErr
	}
	filter, apiErr := parseBuildHistoryFilter(values)
	if apiErr != nil {
		return response, apiErr
	}
	entry, legacy, apiErr := sc.templateHistory(r)
	if apiErr != nil {
		return response, apiErr
	}
	var builds []infra.TemplateBuild
	if entry != nil {
		builds = entry.Builds
	}
	// Resolve tag ownership across the entire group before filtering or paging.
	tagsByBuild := sandboxmanager.EffectiveTemplateTags(builds)
	page, token := templateBuildPage(builds, legacy, tagsByBuild, filter, limit, values.Get(nextTokenQuery))
	return web.ApiResponse[[]models.TemplateBuildWithTags]{Code: http.StatusOK, Body: page, Headers: templatePageHeaders(token)}, nil
}

func templateBuildPage(builds []infra.TemplateBuild, fallback *models.TemplateInfo,
	tagsByBuild map[string][]string, filter buildHistoryFilter, limit int, token string,
) ([]models.TemplateBuildWithTags, string) {
	items := make([]models.TemplateBuildWithTags, 0, len(builds))
	// Only legacy pools have no Build records. Their summary supplies one synthetic Build.
	if len(builds) == 0 {
		build := *templateBuildV2(fallback, nil)
		held := []string{}
		if build.Status == buildStatusReady {
			held = append(held, defaultTag)
		}
		items = append(items, models.TemplateBuildWithTags{TemplateBuildV2: build, Tags: held})
	}
	for _, build := range builds {
		held := tagsByBuild[build.BuildID]
		if held == nil {
			held = []string{}
		}
		slices.Sort(held)
		items = append(items, models.TemplateBuildWithTags{TemplateBuildV2: *templateBuildV2(catalogTemplateInfo(build, 1), build.FinishedAt), Tags: held})
	}
	p := pagination.Paginator[models.TemplateBuildWithTags]{
		Limit: limit, NextToken: token,
		GetKey:       func(build models.TemplateBuildWithTags) string { return newestFirstKey(build.CreatedAt) },
		GetUniqueKey: func(build models.TemplateBuildWithTags) string { return build.BuildID },
		Filter:       filter.matches,
	}
	return p.Apply(items)
}

// Reverse the timestamp key because the shared paginator sorts ascending.
func newestFirstKey(created time.Time) string {
	return fmt.Sprintf("%016x", ^(uint64(created.UnixNano()) ^ (uint64(1) << 63)))
}

func parseTemplatePage(raw string, filters ...string) (url.Values, int, *web.ApiError) {
	values, apiErr := parseTemplateQuery(raw, "template list", append([]string{limitQuery, nextTokenQuery}, filters...)...)
	if apiErr != nil {
		return nil, 0, apiErr
	}
	if token := values.Get(nextTokenQuery); token != "" && !pagination.ValidStableToken(token) {
		return nil, 0, badRequest("invalid nextToken")
	}
	if !values.Has(limitQuery) {
		return values, templatePageLimit, nil
	}
	limit, apiErr := templateQueryLimit(values, limitQuery, 0, templatePageLimit)
	return values, limit, apiErr
}

func templateQueryLimit(values url.Values, name string, fallback, maximum int) (int, *web.ApiError) {
	raw := values.Get(name)
	if raw == "" && fallback > 0 {
		return fallback, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maximum {
		return 0, badRequest("%s must be between 1 and %d", name, maximum)
	}
	return limit, nil
}

func templatePageHeaders(token string) map[string]string {
	if token == "" {
		return nil
	}
	return map[string]string{"X-Next-Token": token}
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

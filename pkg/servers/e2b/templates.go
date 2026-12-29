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

func (sc *Controller) listTemplates(r *http.Request, v2 bool) (web.ApiResponse[[]*models.TemplateInfo], *web.ApiError) {
	var response web.ApiResponse[[]*models.TemplateInfo]
	log := klog.FromContext(r.Context())
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgUserNotFound}
	}
	namespace := sc.getNamespaceOfUser(user)
	log.Info("will list templates", "user", user.Name, "userID", user.ID, "namespace", namespace)

	templates, err := sc.manager.ListTemplates(r.Context(), namespace)
	if err != nil {
		if errors.GetErrCode(err) == errors.ErrorUnavailable {
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgTemplateCacheUnavailable}
		}
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: fmt.Sprintf("Failed to list templates: %v", err)}
	}

	buildNamespace := sc.templateNamespace(user)
	entries, err := sc.manager.ListTemplateCatalog(r.Context(), buildNamespace)
	if err != nil {
		return response, templateAPIError(r, buildNamespace, "", err)
	}
	response.Code = http.StatusOK
	response.Body = make([]*models.TemplateInfo, 0, len(templates)+len(entries))
	for _, template := range templates {
		response.Body = append(response.Body, legacyTemplateInfo(template, v2))
	}
	for _, entry := range entries {
		info := catalogTemplateInfo(entry.Build, entry.BuildCount)
		if v2 {
			info.Namespace = entry.Build.Namespace
			info.BuildStatus = catalogBuildStatus(entry.LatestBuild)
			info.CreatedAt = entry.CreatedAt
			info.UpdatedAt = catalogBuildUpdatedAt(entry.LatestBuild)
		}
		response.Body = append(response.Body, info)
	}
	return response, nil
}

// GetTemplate returns a specific template by ID
func (sc *Controller) GetTemplate(r *http.Request) (web.ApiResponse[*models.Template], *web.ApiError) {
	var response web.ApiResponse[*models.Template]
	log := klog.FromContext(r.Context())
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgUserNotFound}
	}

	templateID := r.PathValue("templateID")
	namespace := sc.getNamespaceOfUser(user)
	log.Info("will get template", "user", user.Name, "userID", user.ID, "templateID", templateID, "namespace", namespace)
	// Legacy pool names that are not template names keep the existing lookup.
	if catalogName, apiErr := templateName(templateID); apiErr == nil {
		buildNamespace := sc.templateNamespace(user)
		build, err := sc.manager.ResolveTemplateBuild(r.Context(), buildNamespace, catalogName)
		if err != nil {
			if errors.GetErrCode(err) == errors.ErrorUnavailable {
				return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgTemplateCacheUnavailable}
			}
			return response, templateAPIError(r, buildNamespace, catalogName, err)
		}
		if build != nil {
			return web.ApiResponse[*models.Template]{Code: http.StatusOK, Body: templateDetail(catalogTemplateInfo(*build, 1), time.Time{})}, nil
		}
	}

	template, err := sc.manager.GetTemplate(r.Context(), namespace, templateID)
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

	response.Code = http.StatusOK
	response.Body = templateDetail(legacyTemplateInfo(template, false), template.CreatedAt)
	return response, nil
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
	var entry *infra.TemplateEntry
	if _, apiErr := templateName(name); apiErr == nil {
		var err error
		buildNamespace := sc.templateNamespace(user)
		entry, err = sc.manager.GetCatalogEntry(ctx, namespace, buildNamespace, name)
		if err != nil {
			return response, templateAPIError(r, buildNamespace, name, err)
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
			body.DefaultBuild = templateBuildV2(catalogTemplateInfo(entry.Build, entry.BuildCount), entry.Build.FinishedAt)
		}
	}
	return web.ApiResponse[models.TemplateV2]{Code: http.StatusOK, Body: body}, nil
}

// GetTemplateAlias answers existence independently of Build readiness.
func (sc *Controller) GetTemplateAlias(r *http.Request) (web.ApiResponse[models.TemplateAliasResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateAliasResponse]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	alias := r.PathValue("alias")
	var exists bool
	var err error
	if id, apiErr := templateName(alias); apiErr == nil {
		alias = id
		namespace := sc.templateNamespace(user)
		exists, err = sc.manager.TemplateExists(r.Context(), namespace, id)
		if err != nil {
			return response, templateAPIError(r, namespace, id, err)
		}
	}
	if !exists {
		exists, err = sc.manager.HasTemplate(r.Context(), infra.HasTemplateOptions{Namespace: sc.getNamespaceOfUser(user), Name: alias})
		if err != nil {
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: templateLookupErrorMessage}
		}
	}
	if !exists {
		return response, &web.ApiError{Code: http.StatusNotFound, Message: "Template not found"}
	}
	return web.ApiResponse[models.TemplateAliasResponse]{Code: http.StatusOK, Body: models.TemplateAliasResponse{TemplateID: alias, Public: false}}, nil
}

// DeleteTemplate deletes a template (checkpoint and its associated sandbox template)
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
	if catalogID, apiErr := templateName(templateID); apiErr == nil {
		buildNamespace := sc.templateNamespace(user)
		handled, err := sc.manager.DeleteCatalogTemplate(ctx, namespace, buildNamespace, catalogID)
		if err != nil {
			return response, templateAPIError(r, buildNamespace, catalogID, err)
		}
		if handled {
			return web.ApiResponse[struct{}]{Code: http.StatusNoContent, EmptyBody: true}, nil
		}
	}
	isSandboxSetTemplate, err := sc.manager.HasTemplate(ctx, infra.HasTemplateOptions{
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
	info.BuildID = tmpl.Name
	info.Public = true
	info.Aliases = []string{tmpl.Name}
	info.BuildCount = 1
	info.EnvdVersion = legacyTemplateEnvdVersion
	info.BuildStatus = buildStatusReady
	if v2 {
		info.Namespace = tmpl.Namespace
	}
	if tmpl.Terminating {
		info.BuildStatus = "deleting"
		if v2 {
			info.BuildStatus = buildStatusWaiting
		}
	}
	return info
}

// V1 uses the pool creation time as its finish time and leaves it zero for Builds.
func templateDetail(info *models.TemplateInfo, finishedAt time.Time) *models.Template {
	return &models.Template{
		TemplateID: info.TemplateID, Public: info.Public, Aliases: info.Aliases, Names: info.Names,
		CreatedAt: info.CreatedAt, UpdatedAt: info.UpdatedAt,
		Builds: []models.Build{{
			BuildID: info.BuildID, Status: info.BuildStatus, EnvdVersion: info.EnvdVersion,
			CPUCount: info.CPUCount, MemoryMB: info.MemoryMB, DiskSizeMB: info.DiskSizeMB,
			CreatedAt: info.CreatedAt, UpdatedAt: info.UpdatedAt, FinishedAt: finishedAt,
		}},
	}
}

func catalogBuildUpdatedAt(build infra.TemplateBuild) time.Time {
	return ptr.Deref(build.FinishedAt, build.CreatedAt)
}

func templateBuildV2(info *models.TemplateInfo, finishedAt *time.Time) *models.TemplateBuildV2 {
	// E2B requires a UUID here, while build operations use the original ID.
	const prefix = "https://github.com/openkruise/agents/e2b/template-build/"
	buildID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(prefix+info.BuildID))
	return &models.TemplateBuildV2{
		BuildID: buildID.String(), Status: info.BuildStatus, EnvdVersion: info.EnvdVersion,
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

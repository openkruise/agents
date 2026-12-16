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
	"time"

	"k8s.io/klog/v2"

	"github.com/openkruise/agents/api/v1alpha1"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
)

// Keep the version previously advertised for legacy pools and checkpoints.
const (
	legacyTemplateEnvdVersion   = "0.1.1"
	msgTemplateCacheUnavailable = "Cache not available"
)

// ListTemplates returns a list of all templates
func (sc *Controller) ListTemplates(r *http.Request) (web.ApiResponse[[]*models.TemplateInfo], *web.ApiError) {
	return sc.listTemplates(r, false)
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
		if !entry.Build.ProjectionValid {
			log.Info("skipping template that cannot be represented in E2B", "namespace", entry.Build.Namespace, "template", entry.Build.Name, "buildID", entry.Build.BuildID)
			continue
		}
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
		build, err := sc.manager.ResolveTemplateBuild(r.Context(), namespace, sandboxmanager.ResolveTemplateBuildOptions{
			Namespace: sc.templateNamespace(user), Name: catalogName,
		})
		if err != nil {
			if errors.GetErrCode(err) == errors.ErrorUnavailable {
				return response, &web.ApiError{Code: http.StatusInternalServerError, Message: msgTemplateCacheUnavailable}
			}
			return response, templateAPIError(r, sc.templateNamespace(user), catalogName, err)
		}
		if build != nil {
			if !build.ProjectionValid {
				return response, badRequest("template build %s cannot be represented: one business container with whole CPU and MiB requests equal to limits is required", build.BuildID)
			}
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
		handled, err := sc.manager.DeleteCatalogTemplate(ctx, namespace, sc.templateNamespace(user), catalogID)
		if err != nil {
			return response, templateAPIError(r, sc.templateNamespace(user), catalogID, err)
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
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: "Failed to check template"}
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
	info := &models.TemplateInfo{
		TemplateID: tmpl.Name, BuildID: tmpl.Name, Public: true,
		Aliases: []string{tmpl.Name}, Names: []string{tmpl.Name}, BuildCount: 1,
		CPUCount: int(e2bCPUCount(tmpl.CPUMilli)), MemoryMB: int(tmpl.MemoryMB), DiskSizeMB: int(tmpl.DiskSizeMB),
		CreatedAt: tmpl.CreatedAt, UpdatedAt: tmpl.CreatedAt,
		EnvdVersion: legacyTemplateEnvdVersion, BuildStatus: buildStatusReady,
	}
	if tmpl.Terminating {
		info.BuildStatus = "deleting"
	}
	if v2 {
		info.Namespace = tmpl.Namespace
		if tmpl.Terminating {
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
			return response, &web.ApiError{Code: http.StatusInternalServerError, Message: "Failed to check template"}
		}
	}
	if !exists {
		return response, &web.ApiError{Code: http.StatusNotFound, Message: "Template not found"}
	}
	return web.ApiResponse[models.TemplateAliasResponse]{Code: http.StatusOK, Body: models.TemplateAliasResponse{TemplateID: alias, Public: false}}, nil
}

func catalogTemplateInfo(build infra.TemplateBuild, count int) *models.TemplateInfo {
	cpu, memory, disk := e2bResource(build.Resources)
	// Built templates are never published, so public stays false.
	return &models.TemplateInfo{
		TemplateID: build.Name, BuildID: build.BuildID, Public: false,
		Aliases: []string{}, Names: []string{build.Name}, BuildCount: count,
		CPUCount: int(cpu), MemoryMB: int(memory), DiskSizeMB: int(disk),
		CreatedAt: build.CreatedAt, UpdatedAt: build.CreatedAt,
		BuildStatus: catalogBuildStatus(build), EnvdVersion: envdVersion,
	}
}

func catalogBuildStatus(build infra.TemplateBuild) string {
	switch {
	case build.Phase == string(v1alpha1.SandboxTemplatePhaseFailed):
		return buildStatusError
	case !build.Submitted, build.Phase == "", build.Phase == string(v1alpha1.SandboxTemplatePhasePending):
		return buildStatusWaiting
	case build.Phase == string(v1alpha1.SandboxTemplatePhaseReady):
		return buildStatusReady
	default:
		return "building"
	}
}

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
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils"
)

const maxTemplateRequestBytes = 1 << 20

const (
	msgUserNotFound = "User not found"
	httpsScheme     = "https"
	// buildStatusError is the E2B build status reported for a failed build.
	buildStatusError = "error"
	// buildStatusWaiting and buildStatusReady are the other E2B build statuses.
	buildStatusWaiting = "waiting"
	buildStatusReady   = "ready"
	limitQuery         = "limit"
	nextTokenQuery     = "nextToken"
	defaultTag         = "default"
	// envdVersion is a wire-shape placeholder: the E2B contract carries it as
	// template and sandbox metadata, but the build pipeline records no real
	// runtime version, and nothing on this side reads the value.
	envdVersion = "0.2.10"
)

func (sc *Controller) ReserveTemplate(r *http.Request) (web.ApiResponse[models.TemplateRequestResponseV3], *web.ApiError) {
	var response web.ApiResponse[models.TemplateRequestResponseV3]
	namespace, runtimes, _, apiErr := sc.templateBuildRequest(r)
	if apiErr != nil {
		return response, apiErr
	}
	var request models.TemplateBuildRequestV3
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	name, apiErr := templateName(request.Name)
	if apiErr != nil {
		return response, apiErr
	}
	if request.Alias != "" || request.TeamID != "" || request.MinFreeDiskMB != nil {
		return response, badRequest("alias, teamID, and minFreeDiskMb are not supported")
	}
	if len(request.Tags) > 1 || len(request.Tags) == 1 && request.Tags[0] != defaultTag {
		return response, badRequest("only the default tag is supported")
	}
	cpu, memory := ptr.Deref(request.CPUCount, 1), ptr.Deref(request.MemoryMB, 1024)
	if cpu <= 0 || memory <= 0 {
		return response, badRequest("cpuCount and memoryMB must be positive integers")
	}
	buildID, err := sc.manager.CreateTemplateBuild(r.Context(), infra.CreateTemplateBuildOptions{
		Namespace: namespace, Name: name, CPUCount: int64(cpu), MemoryMB: int64(memory), Runtimes: runtimes,
	})
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	return web.ApiResponse[models.TemplateRequestResponseV3]{Code: http.StatusAccepted, Body: models.TemplateRequestResponseV3{
		TemplateID: name, BuildID: buildID, Public: false, Names: []string{name}, Tags: []string{defaultTag}, Aliases: []string{},
	}}, nil
}

func (sc *Controller) GetTemplateFileUpload(r *http.Request) (web.ApiResponse[models.TemplateBuildFileUpload], *web.ApiError) {
	var response web.ApiResponse[models.TemplateBuildFileUpload]
	namespace, _, _, apiErr := sc.templateBuildRequest(r)
	if apiErr != nil {
		return response, apiErr
	}
	name, apiErr := templateName(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	hash := r.PathValue("hash")
	if !sandboxtemplate.ValidFilesHash(hash) || r.URL.RawQuery != "" {
		return response, badRequest("files hash must contain 64 lowercase hexadecimal characters and query parameters are not supported")
	}
	domain, apiErr := sc.resolveSandboxDomain(r)
	if apiErr != nil {
		return response, apiErr
	}
	scheme := "http"
	if r.TLS != nil || r.URL.Scheme == httpsScheme {
		scheme = httpsScheme
	}
	if values := r.Header.Values("X-Forwarded-Proto"); len(values) > 0 {
		if len(values) != 1 || values[0] != "http" && values[0] != httpsScheme {
			return response, badRequest("X-Forwarded-Proto must contain one HTTP scheme")
		}
		scheme = values[0]
	}
	sandboxID, accessToken, err := sc.manager.PrepareTemplateUpload(r.Context(), namespace, name)
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	address := sc.adapter.ChooseAdapter(r.URL.Path).GetSandboxAddress(domain, sandboxID, utils.RuntimePort)
	endpoint, err := url.Parse(scheme + "://" + address + "/files")
	if err != nil {
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: "Cannot resolve upload address"}
	}
	endpoint.RawQuery = url.Values{"build-upload": {hash}}.Encode()
	return web.ApiResponse[models.TemplateBuildFileUpload]{
		Code: http.StatusCreated, Headers: map[string]string{"Cache-Control": "no-store"},
		Body: models.TemplateBuildFileUpload{Present: false, URL: endpoint.String(), Headers: map[string]string{"X-Access-Token": accessToken}},
	}, nil
}

func (sc *Controller) SubmitTemplate(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	var response web.ApiResponse[struct{}]
	namespace, runtimes, acceleration, apiErr := sc.templateBuildRequest(r)
	if apiErr != nil {
		return response, apiErr
	}
	name, apiErr := templateName(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	var request models.TemplateBuildStartV2
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	recipe, apiErr := convertBuildRecipe(request)
	if apiErr != nil {
		return response, apiErr
	}
	if err := sc.manager.SubmitTemplateBuild(r.Context(), infra.SubmitTemplateBuildOptions{
		Namespace: namespace, Name: name, BuildID: r.PathValue("buildID"),
		Image: recipe.Image, Steps: recipe.Steps, AccelerateArtifacts: acceleration, Runtimes: runtimes,
	}); err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	return web.ApiResponse[struct{}]{Code: http.StatusAccepted, EmptyBody: true}, nil
}

func (sc *Controller) GetTemplateBuildStatus(r *http.Request) (web.ApiResponse[models.TemplateBuildInfo], *web.ApiError) {
	var response web.ApiResponse[models.TemplateBuildInfo]
	namespace, _, _, apiErr := sc.templateBuildRequest(r)
	if apiErr != nil {
		return response, apiErr
	}
	progress, apiErr := templateStatusQuery(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	name, apiErr := templateName(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	buildID := r.PathValue("buildID")
	build, err := sc.manager.GetTemplateBuild(r.Context(), infra.GetTemplateBuildOptions{
		Namespace: namespace, Name: name, BuildID: buildID,
	})
	if err != nil {
		return response, templateAPIError(r, namespace, name, err)
	}
	body := models.TemplateBuildInfo{TemplateID: name, BuildID: build.BuildID, Status: catalogBuildStatus(build), Logs: []string{}, LogEntries: []models.TemplateBuildLogEntry{}}
	if body.Status == buildStatusError {
		body.Reason = &models.TemplateBuildFailReason{Message: build.Message, LogEntries: []models.TemplateBuildLogEntry{}}
	} else if progress && build.Message != "" && !build.LastTransitionTime.IsZero() {
		body.LogEntries = append(body.LogEntries, models.TemplateBuildLogEntry{
			Level: "info", Message: build.Message, Timestamp: build.LastTransitionTime.UTC(),
		})
	}
	return web.ApiResponse[models.TemplateBuildInfo]{Code: http.StatusOK, Body: body}, nil
}

func (sc *Controller) templateBuildRequest(r *http.Request) (namespace string, runtimes []string, acceleration bool, apiErr *web.ApiError) {
	user := GetUserFromContext(r.Context())
	if user == nil {
		return "", nil, false, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	runtimes, acceleration, apiErr = templateBuildHeaders(r)
	return sc.templateNamespace(user), runtimes, acceleration, apiErr
}

func (sc *Controller) templateNamespace(user *models.CreatedTeamAPIKey) string {
	if namespace := sc.getNamespaceOfUser(user); namespace != "" {
		return namespace
	}
	if sc.mgrOpts.SystemNamespace != "" {
		return sc.mgrOpts.SystemNamespace
	}
	return utils.DefaultSandboxDeployNamespace
}

// templateRef validates a template reference: a DNS-label name other than
// the reserved "tags" and "aliases", plus one optional free-form tag.
func templateRef(value string) (name, tag string, apiErr *web.ApiError) {
	name, tag, hasTag := strings.Cut(value, ":")
	if hasTag && tag == "" {
		return "", "", badRequest("template tag must not be empty")
	}
	if tag == defaultTag {
		tag = ""
	}
	if name == "tags" || name == "aliases" || len(validation.IsDNS1123Label(name)) > 0 {
		return "", "", badRequest("template name must be a DNS label other than tags and aliases")
	}
	return name, tag, nil
}

// templateName accepts an unqualified name or the implicit default tag.
func templateName(value string) (string, *web.ApiError) {
	name, tag, apiErr := templateRef(value)
	if apiErr == nil && tag != "" {
		return "", badRequest("only the default tag is supported")
	}
	return name, apiErr
}

func templateBuildHeaders(r *http.Request) ([]string, bool, *web.ApiError) {
	var runtimes []string
	var acceleration bool
	for key, values := range r.Header {
		name := strings.ToLower(key)
		if !strings.HasPrefix(name, "x-e2b-kruise-") {
			continue
		}
		if len(values) != 1 {
			return nil, false, badRequest("header %s must occur once", name)
		}
		switch name {
		case "x-e2b-kruise-runtime":
			if len(validation.IsDNS1123Subdomain(values[0])) > 0 {
				return nil, false, badRequest("x-e2b-kruise-runtime must name a runtime")
			}
			runtimes = []string{values[0]}
		case "x-e2b-kruise-image-acceleration":
			acceleration = values[0] == "true"
			if !acceleration && values[0] != "false" {
				return nil, false, badRequest("x-e2b-kruise-image-acceleration must be true or false")
			}
		default:
			return nil, false, badRequest("header %s is not supported", name)
		}
	}
	return runtimes, acceleration, nil
}

func decodeTemplateRequest(r *http.Request, target any) *web.ApiError {
	reader := &io.LimitedReader{R: r.Body, N: maxTemplateRequestBytes + 1}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return badRequest("invalid template request: %v", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return badRequest("template request must contain exactly one JSON object")
	}
	if reader.N <= 0 {
		return badRequest("template request exceeds the size limit")
	}
	return nil
}

// The current Build condition is a single info entry at offset zero.
// The SDK advances logsOffset after every returned entry, including on its final poll.
func templateStatusQuery(raw string) (bool, *web.ApiError) {
	query, apiErr := parseTemplateQuery(raw, "build status", "level", "logsOffset", limitQuery)
	if apiErr != nil {
		return false, apiErr
	}
	progress := true
	for name, values := range query {
		if name == "level" {
			switch values[0] {
			case "debug", "info":
			case "warn", "error":
				progress = false
			default:
				return false, badRequest("level must be debug, info, warn, or error")
			}
			continue
		}
		value, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil {
			return false, badRequest("query %s must be an integer", name)
		}
		if name == "logsOffset" {
			if value < 0 {
				return false, badRequest("logsOffset must not be negative")
			}
			progress = progress && value == 0
		} else {
			if value < 0 || value > 100 {
				return false, badRequest("limit must be between 0 and 100")
			}
			progress = progress && value > 0
		}
	}
	return progress, nil
}

func templateAPIError(r *http.Request, namespace, name string, err error) *web.ApiError {
	code, message := http.StatusInternalServerError, "template operation failed"
	switch managererrors.GetErrCode(err) {
	case managererrors.ErrorBadRequest:
		code, message = http.StatusBadRequest, err.Error()
	case managererrors.ErrorConflict:
		code, message = http.StatusConflict, err.Error()
	case managererrors.ErrorNotFound:
		code, message = http.StatusNotFound, err.Error()
	case managererrors.ErrorNotAllowed:
		code = http.StatusForbidden
	case managererrors.ErrorUnavailable:
		code, message = http.StatusServiceUnavailable, "template service temporarily unavailable"
		if errors.Is(err, managererrors.ErrTemplateCacheUnavailable) {
			message = "template cache unavailable"
		}
	}
	if code >= http.StatusInternalServerError {
		if errors.Is(err, context.DeadlineExceeded) {
			message = "template operation timed out"
		}
		klog.FromContext(r.Context()).Error(err, "template operation failed", "statusCode", code,
			"namespace", namespace, "template", name, "buildID", r.PathValue("buildID"))
	}
	return &web.ApiError{Code: code, Message: message}
}

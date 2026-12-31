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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/templatebuild"
)

const (
	customTemplatesPath   = "/v1/templates"
	customTemplateBackend = "k8s"
)

// The custom API has its own listener and does not inherit E2B route prefixes.
func (sc *Controller) customTemplateHandler() http.Handler {
	mux := http.NewServeMux()
	web.RegisterRoute(mux.Handle, http.MethodPost, customTemplatesPath, sc.createCustomTemplate, sc.CheckBusinessReady, sc.CheckApiKey)
	web.RegisterRoute(mux.Handle, http.MethodGet, customTemplatesPath, sc.listCustomTemplates, sc.CheckBusinessReady, sc.CheckApiKey)
	web.RegisterRoute(mux.Handle, http.MethodGet, customTemplatesPath+"/{name}", sc.getCustomTemplate, sc.CheckBusinessReady, sc.CheckApiKey)
	web.RegisterRoute(mux.Handle, http.MethodDelete, customTemplatesPath+"/{name}", sc.deleteCustomTemplate, sc.CheckBusinessReady, sc.CheckApiKey)
	return sc.activity.wrap(mux)
}

// An omitted selector uses the deployment default. Explicit selectors must
// be valid on their own, even if a later JSON field would overwrite them.
type customTemplateBackendSelector string

func (b *customTemplateBackendSelector) UnmarshalJSON(data []byte) error {
	if *b != "" {
		return errors.New("duplicate template backend")
	}
	if err := json.Unmarshal(data, (*string)(b)); err != nil {
		return fmt.Errorf("invalid template backend: %w", err)
	}
	if *b != customTemplateBackend {
		return fmt.Errorf("unsupported template backend %q", *b)
	}
	return nil
}

type customTemplateRequest struct {
	Name     string                        `json:"name"`
	Backend  customTemplateBackendSelector `json:"backend,omitempty"`
	Metadata struct {
		Labels      map[string]string `json:"labels,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata,omitempty"`
	Spec    json.RawMessage `json:"spec"`
	Options struct {
		Checkpoint bool `json:"checkpoint,omitempty"`
		ImageCache bool `json:"imageCache,omitempty"`
	} `json:"options,omitempty"`
}

type customTemplate struct {
	Name       string `json:"name"`
	TemplateID string `json:"templateId"`
	Backend    string `json:"backend"`
	Status     string `json:"status"`
	Message    string `json:"message,omitempty"`
}

func customTemplateSummary(info sandboxmanager.TemplateInfo) customTemplate {
	t := customTemplate{Name: info.Name, TemplateID: info.Name, Backend: customTemplateBackend}
	// Backend condition messages can contain internal diagnostics.
	switch info.State {
	case templatebuild.Pending:
		t.Status = "Pending"
	case templatebuild.Running:
		t.Status = "Building"
	case templatebuild.Ready:
		if info.Deliverable {
			t.Status = "Ready"
		} else {
			t.Status, t.Message = "Failed", "Template has no deliverable build."
		}
	case templatebuild.Failed:
		t.Status, t.Message = "Failed", "Template build failed."
	default:
		t.Status = "Unknown"
	}
	return t
}

func customTemplateName(name string) (string, *web.ApiError) {
	if strings.Contains(name, ":") {
		return "", badRequest("template names must not contain a tag")
	}
	name, _, apiErr := templateRef(name)
	return name, apiErr
}

// Only the configured Kubernetes backend is available. Reject other selectors
// rather than silently performing an operation in the wrong backend.
func (sc *Controller) customTemplateScope(r *http.Request) (string, *web.ApiError) {
	user := GetUserFromContext(r.Context())
	if user == nil || user == AnonymousUser {
		return "", &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	if r.URL.RawQuery == "" {
		return sc.templateNamespace(user), nil
	}
	if r.Method == http.MethodPost {
		return "", badRequest("unsupported template query")
	}
	query, apiErr := parseTemplateQuery(r.URL.RawQuery, "template", "backend")
	if apiErr != nil {
		return "", apiErr
	}
	if query.Get("backend") != customTemplateBackend {
		return "", badRequest("unsupported template backend %q", query.Get("backend"))
	}
	return sc.templateNamespace(user), nil
}

func (sc *Controller) createCustomTemplate(r *http.Request) (web.ApiResponse[customTemplate], *web.ApiError) {
	var response web.ApiResponse[customTemplate]
	ns, apiErr := sc.customTemplateScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	var request customTemplateRequest
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	name, apiErr := customTemplateName(request.Name)
	if apiErr != nil {
		return response, apiErr
	}
	if request.Options.Checkpoint || request.Options.ImageCache {
		return response, badRequest("options.checkpoint and options.imageCache are unsupported for static templates")
	}
	poolNamespace := sc.getNamespaceOfUser(GetUserFromContext(r.Context()))
	info, err := sc.manager.CreateTemplate(r.Context(), poolNamespace, ns, name, sandboxmanager.TemplateDefinition{
		Labels: request.Metadata.Labels, Annotations: request.Metadata.Annotations, PodWorkloadV1: request.Spec,
	})
	if err != nil {
		return response, templateAPIError(r, ns, name, err)
	}
	response.Code = http.StatusCreated
	response.Body = customTemplateSummary(info)
	response.Headers = map[string]string{"Location": customTemplatesPath + "/" + url.PathEscape(response.Body.TemplateID)}
	return response, nil
}

func (sc *Controller) listCustomTemplates(r *http.Request) (web.ApiResponse[[]customTemplate], *web.ApiError) {
	var response web.ApiResponse[[]customTemplate]
	ns, apiErr := sc.customTemplateScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	templates, err := sc.manager.ListTemplates(r.Context(), ns)
	if err != nil {
		return response, templateAPIError(r, ns, "", err)
	}
	response.Body = make([]customTemplate, len(templates))
	for idx, info := range templates {
		response.Body[idx] = customTemplateSummary(info)
	}
	response.Code = http.StatusOK
	return response, nil
}

func (sc *Controller) getCustomTemplate(r *http.Request) (web.ApiResponse[customTemplate], *web.ApiError) {
	var response web.ApiResponse[customTemplate]
	ns, apiErr := sc.customTemplateScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	name, apiErr := customTemplateName(r.PathValue("name"))
	if apiErr != nil {
		return response, apiErr
	}
	info, err := sc.manager.GetTemplate(r.Context(), ns, name)
	if err != nil {
		return response, templateAPIError(r, ns, name, err)
	}
	response.Code = http.StatusOK
	response.Body = customTemplateSummary(info)
	return response, nil
}

func (sc *Controller) deleteCustomTemplate(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	var response web.ApiResponse[struct{}]
	ns, apiErr := sc.customTemplateScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	name, apiErr := customTemplateName(r.PathValue("name"))
	if apiErr != nil {
		return response, apiErr
	}
	if err := sc.manager.DeleteTemplate(r.Context(), ns, name); err != nil {
		return response, templateAPIError(r, ns, name, err)
	}
	response.Code = http.StatusNoContent
	return response, nil
}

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
	"k8s.io/apimachinery/pkg/types"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/cache/controllers"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/utils"
)

func TestTemplateBuildValidation(t *testing.T) {
	t.Run("headers", func(t *testing.T) {
		tests := []struct {
			name                  string
			headers               http.Header
			runtime               string
			acceleration, invalid bool
		}{
			{name: "empty"}, {name: "ordinary ignored", headers: http.Header{"Content-Type": []string{"application/json"}}}, {name: "runtime", headers: http.Header{"X-E2b-Kruise-Runtime": []string{"custom.example"}}, runtime: "custom.example"}, {name: "acceleration true", headers: http.Header{"X-E2b-Kruise-Image-Acceleration": []string{"true"}}, acceleration: true}, {name: "acceleration false", headers: http.Header{"X-E2b-Kruise-Image-Acceleration": []string{"false"}}}, {name: "runtime invalid", headers: http.Header{"X-E2b-Kruise-Runtime": []string{"INVALID"}}, invalid: true}, {name: "boolean invalid", headers: http.Header{"X-E2b-Kruise-Image-Acceleration": []string{"1"}}, invalid: true}, {name: "unsupported", headers: http.Header{"X-E2b-Kruise-Unknown": []string{"1"}}, invalid: true}, {name: "duplicate", headers: http.Header{"X-E2b-Kruise-Runtime": []string{"custom", "custom"}}, invalid: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				r.Header = tt.headers
				rt, acc, err := templateBuildHeaders(r)
				if tt.invalid {
					require.NotNil(t, err)
					assert.Equal(t, 400, err.Code)
				} else {
					require.Nil(t, err)
					assert.Equal(t, tt.acceleration, acc)
					if tt.runtime != "" {
						assert.Equal(t, []string{tt.runtime}, rt)
					} else {
						assert.Empty(t, rt)
					}
				}
			})
		}
	})
	t.Run("names", func(t *testing.T) {
		for _, tt := range []struct{ value, want string }{{"app", "app"}, {"app:default", "app"}, {"tags", ""}, {"aliases", ""}, {"INVALID", ""}, {"app:latest", ""}, {"app:", ""}, {"", ""}, {strings.Repeat("a", 64), ""}} {
			t.Run(tt.value, func(t *testing.T) {
				got, err := templateName(tt.value)
				if tt.want == "" {
					require.NotNil(t, err)
					assert.Equal(t, 400, err.Code)
				} else {
					require.Nil(t, err)
					assert.Equal(t, tt.want, got)
				}
			})
		}
	})
	t.Run("queries", func(t *testing.T) {
		for _, tt := range []struct {
			raw   string
			valid bool
		}{{"", true}, {"level=debug&logsOffset=0&limit=100", true}, {"level=info&limit=0", true}, {"level=warn", true}, {"level=error", true}, {"level=trace", false}, {"limit=101", false}, {"limit=-1", false}, {"limit=no", false}, {"logsOffset=-1", false}, {"other=1", false}, {"limit=1&limit=2", false}, {"x=%zz", false}, {"limit=9223372036854775808", false}} {
			t.Run(tt.raw, func(t *testing.T) {
				err := templateStatusQuery(tt.raw)
				if tt.valid {
					assert.Nil(t, err)
				} else {
					require.NotNil(t, err)
					assert.Equal(t, 400, err.Code)
				}
			})
		}
	})
	t.Run("decode", func(t *testing.T) {
		for _, tt := range []struct{ name, body, message string }{{"object", `{"name":"app"}`, ""}, {"unknown", `{"name":"app","unknown":1}`, "invalid template request"}, {"empty", "", "invalid template request"}, {"array", "[]", "invalid template request"}, {"truncated", `{"name":`, "invalid template request"}, {"multiple", `{"name":"app"} {}`, "exactly one"}, {"trailing", `{"name":"app"} !`, "exactly one"}, {"size limit", `{"name":"app"}` + strings.Repeat(" ", maxTemplateRequestBytes), "size limit"}} {
			t.Run(tt.name, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
				var target models.TemplateBuildRequestV3
				err := decodeTemplateRequest(r, &target)
				if tt.message == "" {
					require.Nil(t, err)
					assert.Equal(t, "app", target.Name)
				} else {
					require.NotNil(t, err)
					assert.Contains(t, err.Message, tt.message)
				}
			})
		}
	})
	for _, tt := range []struct{ team, system, want string }{{"team-a", "system", "team-a"}, {models.AdminTeamName, "system", "system"}, {models.AdminTeamName, "", utils.DefaultSandboxDeployNamespace}} {
		sc := &Controller{mgrOpts: config.SandboxManagerOptions{SystemNamespace: tt.system}}
		u := adminTestUser()
		u.Team = &models.Team{Name: tt.team}
		assert.Equal(t, tt.want, sc.templateNamespace(u))
	}
}

func TestTemplateBuildHandlerRejections(t *testing.T) {
	sc, _, cleanup := Setup(t)
	defer cleanup()
	for _, handler := range []string{"reserve", "submit", "status"} {
		t.Run(handler+" unauthorized", func(t *testing.T) {
			r := NewRequest(t, nil, map[string]any{}, map[string]string{"templateID": "app", "buildID": "missing"}, nil)
			switch handler {
			case "reserve":
				_, e := sc.ReserveTemplate(r)
				require.NotNil(t, e)
				assert.Equal(t, 401, e.Code)
			case "submit":
				_, e := sc.SubmitTemplate(r)
				require.NotNil(t, e)
				assert.Equal(t, 401, e.Code)
			case "status":
				_, e := sc.GetTemplateBuildStatus(r)
				require.NotNil(t, e)
				assert.Equal(t, 401, e.Code)
			}
		})
	}
	for _, tt := range []struct {
		name string
		body map[string]any
	}{{"alias", map[string]any{"name": "app", "alias": "alias"}}, {"teamID", map[string]any{"name": "app", "teamID": "team"}}, {"disk", map[string]any{"name": "app", "minFreeDiskMb": 1}}, {"tag", map[string]any{"name": "app", "tags": []string{"latest"}}}, {"tags", map[string]any{"name": "app", "tags": []string{"default", "default"}}}, {"zero cpu", map[string]any{"name": "app", "cpuCount": 0}}, {"negative memory", map[string]any{"name": "app", "memoryMB": -1}}, {"memory overflow", map[string]any{"name": "app", "memoryMB": int64(1 << 43)}}, {"invalid name", map[string]any{"name": "tags"}}, {"reserved aliases name", map[string]any{"name": "aliases"}}, {"unknown", map[string]any{"name": "app", "unknown": true}}} {
		t.Run("reserve "+tt.name, func(t *testing.T) {
			_, e := sc.ReserveTemplate(NewRequest(t, nil, tt.body, nil, adminTestUser()))
			require.NotNil(t, e)
			assert.Equal(t, 400, e.Code)
		})
	}
	for _, tt := range []struct {
		name string
		body map[string]any
	}{{"from template", map[string]any{"fromTemplate": "base"}}, {"start", map[string]any{"fromImage": "busybox:1", "startCmd": "start"}}, {"ready", map[string]any{"fromImage": "busybox:1", "readyCmd": "ready"}}, {"no base", map[string]any{}}, {"unknown", map[string]any{"unknown": 1}}, {"bad step", map[string]any{"fromImage": "busybox:1", "steps": []map[string]any{{"type": "UNKNOWN"}}}}} {
		t.Run("submit "+tt.name, func(t *testing.T) {
			_, e := sc.SubmitTemplate(NewRequest(t, nil, tt.body, map[string]string{"templateID": "app", "buildID": "missing"}, adminTestUser()))
			require.NotNil(t, e)
			assert.Equal(t, 400, e.Code)
		})
	}
	for _, handler := range []string{"reserve", "submit", "status"} {
		t.Run(handler+" bad header", func(t *testing.T) {
			r := NewRequest(t, nil, map[string]any{"name": "app"}, map[string]string{"templateID": "app", "buildID": "missing"}, adminTestUser())
			r.Header.Set("X-E2b-Kruise-Unknown", "true")
			switch handler {
			case "reserve":
				_, e := sc.ReserveTemplate(r)
				require.NotNil(t, e)
				assert.Equal(t, 400, e.Code)
			case "submit":
				_, e := sc.SubmitTemplate(r)
				require.NotNil(t, e)
				assert.Equal(t, 400, e.Code)
			case "status":
				_, e := sc.GetTemplateBuildStatus(r)
				require.NotNil(t, e)
				assert.Equal(t, 400, e.Code)
			}
		})
	}
	for _, tt := range []struct{ name, template, query string }{{"status name", "tags", ""}, {"status query", "app", "limit=101"}, {"status missing", "app", ""}} {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRequest(t, nil, nil, map[string]string{"templateID": tt.template, "buildID": "missing"}, adminTestUser())
			r.URL.RawQuery = tt.query
			_, e := sc.GetTemplateBuildStatus(r)
			require.NotNil(t, e)
			if tt.name == "status missing" {
				assert.Equal(t, 404, e.Code)
			} else {
				assert.Equal(t, 400, e.Code)
			}
		})
	}
}

func TestTemplateBuildRoutesAndLifecycle(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		t.Run(prefix, func(t *testing.T) {
			invoke := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, prefix+path, strings.NewReader(body))
				r.Header.Set(models.HeaderApiKey, InitKey)
				w := httptest.NewRecorder()
				sc.mux.ServeHTTP(w, r)
				return w
			}
			w := invoke(http.MethodPost, "/v3/templates", `{"name":"app:default","tags":["default"]}`)
			require.Equal(t, 202, w.Code, w.Body.String())
			var reservation models.TemplateRequestResponseV3
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reservation))
			assert.Equal(t, "app", reservation.TemplateID)
			assert.NotEqual(t, reservation.TemplateID, reservation.BuildID)
			assert.False(t, reservation.Public)
			assert.Equal(t, []string{"app"}, reservation.Names)
			assert.Equal(t, []string{"default"}, reservation.Tags)
			assert.NotNil(t, reservation.Aliases)
			assert.Empty(t, reservation.Aliases)
			id := reservation.BuildID
			key := client.ObjectKey{Namespace: "sandbox-system", Name: id}
			v := &v1alpha1.SandboxTemplate{}
			require.NoError(t, c.Get(t.Context(), key, v))
			assert.Equal(t, int64(1), v.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().Value())
			assert.Equal(t, int64(1024*1024*1024), v.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Value())
			statusPath := "/templates/app/builds/" + id + "/status"
			w = invoke(http.MethodGet, statusPath, "")
			require.Equal(t, 200, w.Code, w.Body.String())
			var status models.TemplateBuildInfo
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
			assert.Equal(t, "waiting", status.Status)
			w = invoke(http.MethodPost, "/v2/templates/app/builds/"+id, `{"fromImage":"busybox:1.37"}`)
			require.Equal(t, 202, w.Code, w.Body.String())
			assert.Zero(t, w.Body.Len())
			require.NoError(t, c.Get(t.Context(), key, v))
			assert.Equal(t, "busybox:1.37", v.Spec.Template.Spec.Containers[0].Image)
			w = invoke(http.MethodPost, "/v2/templates/app/builds/"+id, `{"fromImage":"busybox:1.37"}`)
			require.Equal(t, 202, w.Code, w.Body.String())
			assert.Zero(t, w.Body.Len())
			w = invoke(http.MethodPost, "/v2/templates/app/builds/"+id, `{"fromImage":"busybox:other"}`)
			assert.Equal(t, 409, w.Code)
			w = invoke(http.MethodPost, "/v2/templates/"+id+"/builds/"+id, `{"fromImage":"busybox:1.37"}`)
			assert.Equal(t, 404, w.Code, "a buildID in the templateID slot is not a template name")
			for _, tt := range []struct {
				phase v1alpha1.SandboxTemplateBuildPhase
				stale bool
				want  string
			}{{v1alpha1.SandboxTemplatePhasePending, false, "waiting"}, {v1alpha1.SandboxTemplatePhaseBuilding, false, "building"}, {v1alpha1.SandboxTemplatePhaseReady, false, "ready"}, {v1alpha1.SandboxTemplatePhaseFailed, false, "error"}, {v1alpha1.SandboxTemplatePhaseReady, true, "waiting"}} {
				require.NoError(t, c.Get(t.Context(), key, v))
				v.Status.Phase = tt.phase
				v.Status.ObservedGeneration = v.Generation
				if tt.stale {
					v.Status.ObservedGeneration = v.Generation - 1
				}
				v.Status.Conditions = []metav1.Condition{{Type: v1alpha1.SandboxTemplateConditionBuildReady, Message: "build diagnostic"}}
				require.NoError(t, c.Status().Update(t.Context(), v))
				w = invoke(http.MethodGet, statusPath+"?level=info&logsOffset=0&limit=100", "")
				require.Equal(t, 200, w.Code, w.Body.String())
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
				assert.Equal(t, tt.want, status.Status)
				assert.NotNil(t, status.Logs)
				assert.NotNil(t, status.LogEntries)
				if tt.want == "error" {
					require.NotNil(t, status.Reason)
					assert.Equal(t, "build diagnostic", status.Reason.Message)
				}
				status = models.TemplateBuildInfo{}
			}
		})
	}
}

func TestTemplateBuildSupersession(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	reserve := func() models.TemplateRequestResponseV3 {
		r := NewRequest(t, nil, map[string]any{"name": "app"}, nil, adminTestUser())
		resp, e := sc.ReserveTemplate(r)
		require.Nil(t, e)
		require.Equal(t, 202, resp.Code)
		assert.Equal(t, "app", resp.Body.TemplateID)
		return resp.Body
	}
	const namespace = "sandbox-system"
	first := reserve()
	second := reserve()
	require.NotEqual(t, first.BuildID, second.BuildID)
	status := func(buildID string) models.TemplateBuildInfo {
		r := NewRequest(t, nil, nil, map[string]string{"templateID": "app", "buildID": buildID}, adminTestUser())
		resp, e := sc.GetTemplateBuildStatus(r)
		require.Nil(t, e)
		return resp.Body
	}
	assert.Equal(t, "waiting", status(first.BuildID).Status, "same-second Drafts must not be superseded")
	// Fake Kubernetes does not set creation timestamps. Reconcile again after
	// supplying the ordering that would be observed for a later reservation.
	var newer v1alpha1.SandboxTemplate
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: second.BuildID}, &newer))
	newer.CreationTimestamp = metav1.NewTime(time.Unix(200, 0))
	require.NoError(t, c.Update(t.Context(), &newer))
	require.NoError(t, sc.manager.GetInfra().SupersedeTemplateBuilds(t.Context(), infra.SupersedeTemplateBuildsOptions{
		Namespace: namespace, Name: second.TemplateID, KeepBuildID: second.BuildID,
	}))
	// Supersession deletes the superseded Draft: both its build status and a
	// late submission report not found.
	r := NewRequest(t, nil, nil, map[string]string{"templateID": "app", "buildID": first.BuildID}, adminTestUser())
	_, e := sc.GetTemplateBuildStatus(r)
	require.NotNil(t, e)
	assert.Equal(t, 404, e.Code)
	assert.Equal(t, "waiting", status(second.BuildID).Status)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37"}, map[string]string{"templateID": "app", "buildID": first.BuildID}, adminTestUser())
	_, e = sc.SubmitTemplate(r)
	require.NotNil(t, e)
	assert.Equal(t, 404, e.Code)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37"}, map[string]string{"templateID": "app", "buildID": second.BuildID}, adminTestUser())
	submitted, e := sc.SubmitTemplate(r)
	require.Nil(t, e)
	assert.Equal(t, 202, submitted.Code)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: first.BuildID}, &v1alpha1.SandboxTemplate{})))
}

func TestTemplateBuildCustomResourcesAndRecipe(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	r := NewRequest(t, nil, map[string]any{"name": "custom", "cpuCount": 2, "memoryMB": 2048}, nil, adminTestUser())
	r.Header.Set("X-E2b-Kruise-Runtime", "custom-runtime")
	resp, e := sc.ReserveTemplate(r)
	require.Nil(t, e)
	require.Equal(t, 202, resp.Code)
	id := resp.Body.BuildID
	key := client.ObjectKey{Namespace: "sandbox-system", Name: id}
	v := &v1alpha1.SandboxTemplate{}
	require.NoError(t, c.Get(t.Context(), key, v))
	assert.Equal(t, int64(2), v.Spec.Template.Spec.Containers[0].Resources.Limits.Cpu().Value())
	assert.Equal(t, int64(2048*1024*1024), v.Spec.Template.Spec.Containers[0].Resources.Limits.Memory().Value())
	assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom-runtime"}}, v.Spec.Runtimes)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37", "steps": []map[string]any{{"type": "RUN", "args": []string{"touch /built"}}}}, map[string]string{"templateID": "custom", "buildID": id}, adminTestUser())
	r.Header.Set("X-E2b-Kruise-Image-Acceleration", "true")
	r.Header.Set("X-E2b-Kruise-Runtime", "custom-runtime")
	submitted, e := sc.SubmitTemplate(r)
	require.Nil(t, e)
	assert.Equal(t, 202, submitted.Code)
	assert.True(t, submitted.EmptyBody)
	require.NoError(t, c.Get(t.Context(), key, v))
	require.NotNil(t, v.Spec.BuildOptions)
	require.NotNil(t, v.Spec.Checkpoint)
	assert.True(t, v.Spec.Checkpoint.Enable)
	require.NotNil(t, v.Spec.ArtifactsAcceleration)
	assert.True(t, v.Spec.ArtifactsAcceleration.Enable)
	require.Len(t, v.Spec.BuildOptions.Steps, 1)
	assert.Equal(t, "touch /built", v.Spec.BuildOptions.Steps[0].Command.Command)
	assert.Equal(t, []string{v1alpha1.PersistentContentFilesystem}, v.Spec.PersistentContents)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37"}, map[string]string{"templateID": "tags", "buildID": id}, adminTestUser())
	_, e = sc.SubmitTemplate(r)
	require.NotNil(t, e)
	assert.Equal(t, 400, e.Code)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37"}, map[string]string{"templateID": "other", "buildID": id}, adminTestUser())
	_, e = sc.SubmitTemplate(r)
	require.NotNil(t, e)
	assert.Equal(t, 404, e.Code)
}

func TestTemplateBuildAPIError(t *testing.T) {
	for _, tt := range []struct {
		code   managererrors.ErrorCode
		status int
		expose bool
	}{{managererrors.ErrorBadRequest, 400, true}, {managererrors.ErrorConflict, 409, true}, {managererrors.ErrorNotFound, 404, true}, {managererrors.ErrorNotAllowed, 403, false}, {managererrors.ErrorUnavailable, 503, false}, {managererrors.ErrorInternal, 500, false}, {managererrors.ErrorUnknown, 500, false}} {
		t.Run(string(tt.code), func(t *testing.T) {
			err := managererrors.NewError(tt.code, "private diagnostic")
			api := templateAPIError(t.Context(), err)
			assert.Equal(t, tt.status, api.Code)
			if tt.expose {
				assert.Equal(t, err.Error(), api.Message)
			} else {
				assert.Equal(t, "template operation failed", api.Message)
			}
		})
	}
	assert.Equal(t, 500, templateAPIError(t.Context(), errors.New("untyped")).Code)
}

func TestTemplateBuildCreateDispatch(t *testing.T) {
	var initRequests []config.InitRuntimeOptions
	var initMu sync.Mutex
	snapshotInit := func() []config.InitRuntimeOptions {
		initMu.Lock()
		defer initMu.Unlock()
		return append([]config.InitRuntimeOptions(nil), initRequests...)
	}
	runtimeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var opts config.InitRuntimeOptions
		if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
			w.WriteHeader(400)
			return
		}
		initMu.Lock()
		initRequests = append(initRequests, opts)
		initMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer runtimeServer.Close()
	var mockMu sync.Mutex
	var currentMock *controllers.MockManager
	original := sandboxcr.DefaultCreateSandbox
	claimOriginal := claim.DefaultCreateSandbox
	createStub := func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if sbx.Name == "" {
			sbx.Name = sbx.GenerateName + uuid.NewString()[:8]
		}
		sbx.UID = types.UID(uuid.NewString())
		sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = runtimeServer.URL
		created, err := original(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning, ObservedGeneration: created.Generation, Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}, PodInfo: v1alpha1.PodInfo{PodIP: "1.2.3.4"}}
		if err := c.Status().Update(ctx, created); err != nil {
			return nil, err
		}
		// The ready wait resolves through the mock wait simulation; the
		// sandbox is created mid-request, so register it from here.
		mockMu.Lock()
		mock := currentMock
		mockMu.Unlock()
		if mock != nil {
			mock.AddWaitReconcileKey(created)
		}
		return created, nil
	}
	sandboxcr.DefaultCreateSandbox = createStub
	claim.DefaultCreateSandbox = createStub
	t.Cleanup(func() {
		sandboxcr.DefaultCreateSandbox = original
		claim.DefaultCreateSandbox = claimOriginal
	})
	tests := []struct {
		name                                    string
		captured, pin, pending, ambiguous, skip bool
		status                                  int
	}{
		{name: "static latest", status: 201}, {name: "static pinned", pin: true, status: 201}, {name: "capture", captured: true, status: 201}, {name: "capture skip init", captured: true, skip: true, status: 201}, {name: "not ready", pending: true, status: 400}, {name: "ambiguous", ambiguous: true, status: 409},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc, c, cleanup := Setup(t)
			defer cleanup()
			mockMu.Lock()
			currentMock = sc.manager.GetInfra().GetCache().(*cachetest.Cache).GetMockManager()
			mockMu.Unlock()
			v := &v1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "sandbox-system", Name: "st-01234567890123456789", UID: "version-uid", CreationTimestamp: metav1.NewTime(time.Unix(100, 0)), Labels: map[string]string{v1alpha1.LabelTemplateName: "app", "scope": "manager"}}, Spec: v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "business", Image: "busybox:1.37"}}}}}, Status: v1alpha1.SandboxTemplateStatus{Phase: v1alpha1.SandboxTemplatePhaseReady}}
			if tt.pending {
				v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
			}
			if tt.captured {
				v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
			}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			if tt.captured {
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "cp-id"}}
				require.NoError(t, c.Create(t.Context(), cp))
				require.NoError(t, c.Status().Update(t.Context(), cp))
			}
			if tt.ambiguous {
				require.NoError(t, c.Create(t.Context(), &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Namespace: "sandbox-system", Name: "app"}}))
				require.Eventually(t, func() bool {
					has, err := sc.manager.GetInfra().HasTemplate(t.Context(), infra.HasTemplateOptions{Name: "app"})
					return err == nil && has
				}, time.Second, 5*time.Millisecond)
			}
			id := "app:default"
			if tt.pin {
				id = v.Name
			}
			metadata := map[string]string{}
			if tt.skip {
				metadata[models.ExtensionKeySkipInitRuntime] = v1alpha1.True
			}
			before := len(snapshotInit())
			resp, e := sc.CreateSandbox(NewRequest(t, nil, map[string]any{
				"templateID":            id,
				"envVars":               map[string]string{"NEW": "value"},
				"metadata":              metadata,
				"allow_internet_access": false,
			}, nil, adminTestUser()))
			if tt.status != 201 {
				require.NotNil(t, e)
				assert.Equal(t, tt.status, e.Code)
				return
			}
			require.Nil(t, e)
			require.Equal(t, 201, resp.Code)
			stored := GetSandbox(t, resp.Body.SandboxID, c)
			assert.Equal(t, "sandbox-system", stored.Namespace)
			assert.Equal(t, "app", stored.Labels[v1alpha1.LabelSandboxTemplate])
			assert.Equal(t, v1alpha1.False, stored.Labels[v1alpha1.LabelAllowInternetAccess])
			assert.Equal(t, "manager", stored.Labels["scope"])
			assert.Empty(t, stored.OwnerReferences)
			assert.NotContains(t, stored.Labels, v1alpha1.LabelTemplateName)
			assert.True(t, strings.HasPrefix(stored.Name, "sbx-01234567890123456789-"))
			if tt.captured {
				assert.Equal(t, "cp-id", stored.Annotations[v1alpha1.AnnotationRestoreFrom])
			} else {
				assert.NotContains(t, stored.Annotations, v1alpha1.AnnotationRestoreFrom)
			}
			requests := snapshotInit()
			if !tt.skip {
				require.Len(t, requests, before+1)
				assert.False(t, requests[before].ReInit)
				assert.Equal(t, map[string]string{"NEW": "value"}, requests[before].EnvVars)
				assert.NotEmpty(t, requests[before].AccessToken)
				assert.Equal(t, requests[before].AccessToken, resp.Body.EnvdAccessToken)
			} else {
				assert.Len(t, requests, before)
			}
		})
	}
}

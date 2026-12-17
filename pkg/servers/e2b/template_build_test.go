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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/cache/controllers"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils"
	testutils "github.com/openkruise/agents/test/utils"
)

func setupTemplateAPI(t *testing.T) (*Controller, client.Client) {
	t.Helper()
	sc, c, cleanup := Setup(t)
	t.Cleanup(cleanup)
	return sc, c
}

func assertTemplateError(t *testing.T, err *web.ApiError, code int) {
	t.Helper()
	require.NotNil(t, err)
	assert.Equal(t, code, err.Code)
}

func serveTemplateRequest(mux http.Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set(models.HeaderApiKey, InitKey)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func TestTemplateBuildValidation(t *testing.T) {
	t.Run("headers", func(t *testing.T) {
		tests := []struct {
			name                  string
			headers               http.Header
			runtimes              []string
			acceleration, invalid bool
		}{
			{name: "empty"},
			{name: "ordinary ignored", headers: http.Header{"Content-Type": {"application/json"}}},
			{name: "runtime", headers: http.Header{"X-E2b-Kruise-Runtime": {"custom.example"}}, runtimes: []string{"custom.example"}},
			{name: "acceleration true", headers: http.Header{"X-E2b-Kruise-Image-Acceleration": {"true"}}, acceleration: true},
			{name: "acceleration false", headers: http.Header{"X-E2b-Kruise-Image-Acceleration": {"false"}}},
			{name: "runtime invalid", headers: http.Header{"X-E2b-Kruise-Runtime": {"INVALID"}}, invalid: true},
			{name: "boolean invalid", headers: http.Header{"X-E2b-Kruise-Image-Acceleration": {"1"}}, invalid: true},
			{name: "unsupported", headers: http.Header{"X-E2b-Kruise-Unknown": {"1"}}, invalid: true},
			{name: "duplicate", headers: http.Header{"X-E2b-Kruise-Runtime": {"custom", "custom"}}, invalid: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				r.Header = tt.headers
				rt, acc, err := templateBuildHeaders(r)
				if tt.invalid {
					assertTemplateError(t, err, 400)
				} else {
					require.Nil(t, err)
					assert.Equal(t, tt.acceleration, acc)
					assert.Equal(t, tt.runtimes, rt)
				}
			})
		}
	})
	t.Run("names", func(t *testing.T) {
		for _, tt := range []struct{ value, want string }{{"app", "app"}, {"app:default", "app"}, {"tags", ""}, {"aliases", ""}, {"INVALID", ""}, {"app:latest", ""}, {"app:", ""}, {"", ""}, {strings.Repeat("a", 64), ""}} {
			t.Run(tt.value, func(t *testing.T) {
				got, err := templateName(tt.value)
				if tt.want == "" {
					assertTemplateError(t, err, 400)
				} else {
					require.Nil(t, err)
					assert.Equal(t, tt.want, got)
				}
			})
		}
	})
	t.Run("queries", func(t *testing.T) {
		for _, raw := range []string{"level=trace", "limit=101", "limit=-1", "limit=no", "logsOffset=-1", "other=1", "limit=1&limit=2", "x=%zz", "limit=9223372036854775808"} {
			t.Run(raw, func(t *testing.T) {
				_, err := templateStatusQuery(raw)
				assertTemplateError(t, err, 400)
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
	sc, _ := setupTemplateAPI(t)
	path := map[string]string{"templateID": "app", "buildID": "missing"}
	checkHeaders := func(r *http.Request, code int, message string) {
		t.Helper()
		_, reserve := sc.ReserveTemplate(r)
		_, submit := sc.SubmitTemplate(r)
		_, status := sc.GetTemplateBuildStatus(r)
		_, upload := sc.GetTemplateFileUpload(r)
		for name, err := range map[string]*web.ApiError{"reserve": reserve, "submit": submit, "status": status, "upload": upload} {
			require.NotNil(t, err, name)
			assert.Equal(t, code, err.Code, name)
			assert.Equal(t, message, err.Message, name)
		}
	}
	checkHeaders(NewRequest(t, nil, nil, path, nil), http.StatusUnauthorized, msgUserNotFound)
	r := NewRequest(t, nil, nil, path, adminTestUser())
	r.Header.Set("X-E2b-Kruise-Unknown", "true")
	checkHeaders(r, http.StatusBadRequest, "header x-e2b-kruise-unknown is not supported")
	for _, tt := range []struct {
		name string
		body map[string]any
	}{{"alias", map[string]any{"name": "app", "alias": "alias"}}, {"teamID", map[string]any{"name": "app", "teamID": "team"}}, {"disk", map[string]any{"name": "app", "minFreeDiskMb": 1}}, {"tag", map[string]any{"name": "app", "tags": []string{"latest"}}}, {"tags", map[string]any{"name": "app", "tags": []string{"default", "default"}}}, {"zero cpu", map[string]any{"name": "app", "cpuCount": 0}}, {"negative memory", map[string]any{"name": "app", "memoryMB": -1}}, {"memory overflow", map[string]any{"name": "app", "memoryMB": int64(1 << 43)}}, {"invalid name", map[string]any{"name": "tags"}}, {"reserved aliases name", map[string]any{"name": "aliases"}}, {"unknown", map[string]any{"name": "app", "unknown": true}}} {
		t.Run("reserve "+tt.name, func(t *testing.T) {
			_, e := sc.ReserveTemplate(NewRequest(t, nil, tt.body, nil, adminTestUser()))
			assertTemplateError(t, e, 400)
		})
	}
	for _, tt := range []struct {
		name string
		body map[string]any
	}{{"from template", map[string]any{"fromTemplate": "base"}}, {"start", map[string]any{"fromImage": "busybox:1", "startCmd": "start"}}, {"ready", map[string]any{"fromImage": "busybox:1", "readyCmd": "ready"}}, {"no base", map[string]any{}}, {"unknown", map[string]any{"unknown": 1}}, {"bad step", map[string]any{"fromImage": "busybox:1", "steps": []map[string]any{{"type": "UNKNOWN"}}}}} {
		t.Run("submit "+tt.name, func(t *testing.T) {
			_, e := sc.SubmitTemplate(NewRequest(t, nil, tt.body, path, adminTestUser()))
			assertTemplateError(t, e, 400)
		})
	}
	for _, tt := range []struct {
		name, template, query string
		code                  int
	}{{"status name", "tags", "", http.StatusBadRequest}, {"status query", "app", "limit=101", http.StatusBadRequest}, {"status missing", "app", "", http.StatusNotFound}} {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRequest(t, nil, nil, map[string]string{"templateID": tt.template, "buildID": "missing"}, adminTestUser())
			r.URL.RawQuery = tt.query
			_, e := sc.GetTemplateBuildStatus(r)
			assertTemplateError(t, e, tt.code)
		})
	}
}

func TestTemplateBuildRoutesAndLifecycle(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		t.Run(prefix, func(t *testing.T) {
			invoke := func(method, path, body string) *httptest.ResponseRecorder {
				return serveTemplateRequest(sc.mux, method, prefix+path, body)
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
			w = invoke(http.MethodPost, "/v2/templates/app/builds/st-short", `{"fromImage":"busybox:1.37"}`)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			w = invoke(http.MethodGet, "/templates/app/builds/st-short/status", "")
			assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			w = invoke(http.MethodGet, "/templates/app/builds/st-00000000000000000000/status", "")
			assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			statusPath := "/templates/app/builds/" + id + "/status"
			w = invoke(http.MethodGet, statusPath, "")
			require.Equal(t, 200, w.Code, w.Body.String())
			var status models.TemplateBuildInfo
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
			assert.Equal(t, "waiting", status.Status)
			for range 2 { // Identical retries are idempotent.
				w = invoke(http.MethodPost, "/v2/templates/app/builds/"+id, `{"fromImage":"busybox:1.37"}`)
				require.Equal(t, 202, w.Code, w.Body.String())
				assert.Zero(t, w.Body.Len())
			}
			require.NoError(t, c.Get(t.Context(), key, v))
			assert.Equal(t, "busybox:1.37", v.Spec.Template.Spec.Containers[0].Image)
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
				transition := time.Unix(1700000000, 0).UTC()
				v.Status.Conditions = []metav1.Condition{{
					Type: v1alpha1.SandboxTemplateConditionBuildReady, Message: "build diagnostic",
					LastTransitionTime: metav1.NewTime(transition),
				}}
				require.NoError(t, c.Status().Update(t.Context(), v))
				w = invoke(http.MethodGet, statusPath+"?level=info&logsOffset=0&limit=100", "")
				require.Equal(t, 200, w.Code, w.Body.String())
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
				assert.Equal(t, tt.want, status.Status)
				assert.Equal(t, []string{}, status.Logs)
				if tt.stale || tt.want == "error" {
					assert.Equal(t, []models.TemplateBuildLogEntry{}, status.LogEntries)
				} else {
					assert.Equal(t, []models.TemplateBuildLogEntry{{Level: "info", Message: "build diagnostic", Timestamp: transition}}, status.LogEntries)
				}
				if tt.want == "building" {
					for _, query := range []string{"limit=0", "logsOffset=1", "level=warn", "level=error"} {
						w = invoke(http.MethodGet, statusPath+"?"+query, "")
						require.Equal(t, http.StatusOK, w.Code)
						require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
						assert.Equal(t, []models.TemplateBuildLogEntry{}, status.LogEntries, query)
					}
				}
				if tt.want == "error" {
					require.NotNil(t, status.Reason)
					assert.Equal(t, "build diagnostic", status.Reason.Message)
				}
				status = models.TemplateBuildInfo{}
			}
		})
	}
}

func TestTemplateBuildCustomResourcesAndRecipe(t *testing.T) {
	sc, c := setupTemplateAPI(t)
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
	require.NotNil(t, v.Spec.ArtifactsAcceleration)
	assert.True(t, v.Spec.ArtifactsAcceleration.Enable)
	require.Len(t, v.Spec.BuildOptions.Steps, 1)
	assert.Equal(t, "touch /built", v.Spec.BuildOptions.Steps[0].Command.Command)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37"}, map[string]string{"templateID": "tags", "buildID": id}, adminTestUser())
	_, e = sc.SubmitTemplate(r)
	assertTemplateError(t, e, 400)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37"}, map[string]string{"templateID": "other", "buildID": id}, adminTestUser())
	_, e = sc.SubmitTemplate(r)
	assertTemplateError(t, e, 404)
}

func TestTemplateBuildAPIError(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, tt := range []struct {
		code   managererrors.ErrorCode
		status int
		expose bool
	}{{managererrors.ErrorBadRequest, 400, true}, {managererrors.ErrorConflict, 409, true}, {managererrors.ErrorNotFound, 404, true}, {managererrors.ErrorNotAllowed, 403, false}, {managererrors.ErrorUnavailable, 503, false}, {managererrors.ErrorInternal, 500, false}, {managererrors.ErrorUnknown, 500, false}} {
		t.Run(string(tt.code), func(t *testing.T) {
			err := managererrors.NewError(tt.code, "private diagnostic")
			api := templateAPIError(r, "default", "app", err)
			assert.Equal(t, tt.status, api.Code)
			if tt.expose {
				assert.Equal(t, err.Error(), api.Message)
			} else if tt.status == http.StatusServiceUnavailable {
				assert.Equal(t, "template service temporarily unavailable", api.Message)
			} else {
				assert.Equal(t, "template operation failed", api.Message)
			}
		})
	}
	assert.Equal(t, 500, templateAPIError(r, "default", "app", errors.New("untyped")).Code)
	assert.Equal(t, "template cache unavailable", templateAPIError(r, "default", "app", managererrors.ErrTemplateCacheUnavailable).Message)
	var line string
	logger := funcr.NewJSON(func(msg string) { line = msg }, funcr.Options{})
	r = r.WithContext(klog.NewContext(t.Context(), logger))
	r.SetPathValue("buildID", "st-example")
	timeout := managererrors.WrapError(managererrors.ErrorUnavailable, context.DeadlineExceeded, "private diagnostic")
	assert.Equal(t, "template operation timed out", templateAPIError(r, "default", "app", timeout).Message)
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(line), &fields))
	assert.Equal(t, "default", fields["namespace"])
	assert.Equal(t, "app", fields["template"])
	assert.Equal(t, "st-example", fields["buildID"])
}

func TestTemplateBuildCreateDispatch(t *testing.T) {
	runtimeURL, snapshotInit := testutils.NewInitRecorder(t, nil)
	var mockMu sync.Mutex
	var currentMock *controllers.MockManager
	original := sandboxcr.DefaultCreateSandbox
	claimOriginal := claim.DefaultCreateSandbox
	createStub := func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if sbx.Name == "" {
			sbx.Name = sbx.GenerateName + uuid.NewString()[:8]
		}
		sbx.UID = types.UID(uuid.NewString())
		sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = runtimeURL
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
			sc, c, cleanup := setupWithInfraCache(t, nil, false, func(p infracache.Provider) infracache.Provider {
				mockMu.Lock()
				currentMock = p.(*cachetest.Cache).GetMockManager()
				mockMu.Unlock()
				return cachetest.InterceptClient(p, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*v1alpha1.SandboxTemplate); ok {
							return errors.New("delivery must only read the source Build")
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			})
			t.Cleanup(cleanup)
			v := newCatalogFixture(t, c, "sandbox-system", "app", "st-01234567890123456789", v1alpha1.SandboxTemplatePhaseReady, 100, func(v *v1alpha1.SandboxTemplate) {
				v.Labels["scope"] = "manager"
				if tt.pending {
					v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
				}
				if tt.captured {
					v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
				}
			})
			if tt.captured {
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "cp-id"}}
				require.NoError(t, c.Create(t.Context(), cp))
				require.NoError(t, c.Status().Update(t.Context(), cp))
			}
			if tt.ambiguous {
				defer CreateSandboxPool(t, sc, "app", 0, CreateSandboxPoolOptions{Namespace: v.Namespace})()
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
				assertTemplateError(t, e, tt.status)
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
				assert.NotContains(t, stored.Annotations, v1alpha1.AnnotationInitRuntimeRequest)
				route, err := sandboxroute.RouteFromSandbox(stored)
				require.NoError(t, err)
				require.NotEmpty(t, route.AccessToken)
				assert.Equal(t, route.AccessToken, resp.Body.EnvdAccessToken)
			}
		})
	}
}

func TestTemplateUploadSDKUserFlow(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	const host = "http://api.example.com"
	w := serveTemplateRequest(sc.mux, http.MethodPost, host+"/v3/templates", `{"name":"upload-app"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	var reservation models.TemplateRequestResponseV3
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reservation))
	v := &v1alpha1.SandboxTemplate{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "sandbox-system", Name: reservation.BuildID}, v))
	runtimeURL, requests := testutils.NewInitRecorder(t, nil)
	box := testutils.CreateBuildWorker(t, c, v, runtimeURL)
	hash := strings.Repeat("a", 64)
	probe := "/templates/upload-app/files/" + hash

	// Reuse one reservation across adapters and transports. Every probe must
	// advertise the same initialized worker, including anonymous admin requests.
	anon := NewController(ControllerOptions{Domain: sc.domain, Port: TestServerPort, Manager: sc.mgrOpts})
	anon.manager = sc.manager
	anon.registerRoutes()
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		address := sc.adapter.ChooseAdapter(prefix+probe).GetSandboxAddress("example.com", box.Namespace+"--"+box.Name, utils.RuntimePort)
		for _, tt := range []struct {
			name, scheme, forwarded string
			anonymous               bool
		}{
			{"http", "http", "http", false},
			{"forwarded", "http", "https", false},
			{"direct TLS", "https", "", false},
			{"anonymous", "http", "", true},
		} {
			t.Run(tt.name+prefix, func(t *testing.T) {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.scheme+"://api.example.com"+prefix+probe, nil)
				if tt.forwarded != "" {
					r.Header.Set("X-Forwarded-Proto", tt.forwarded)
				}
				mux := sc.mux
				if tt.anonymous {
					mux = anon.mux
				} else {
					r.Header.Set(models.HeaderApiKey, InitKey)
				}
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, r)
				require.Equal(t, http.StatusCreated, rec.Code)
				var upload models.TemplateBuildFileUpload
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &upload))
				assert.False(t, upload.Present)
				assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
				assert.Len(t, upload.Headers, 1)
				token := upload.Headers["X-Access-Token"]
				saved := requests()
				require.NotEmpty(t, saved)
				assert.True(t, token != "" && token == saved[0].AccessToken && token == saved[len(saved)-1].AccessToken, "probe must reuse the initialized token")
				assert.True(t, upload.URL == cmp.Or(tt.forwarded, tt.scheme)+"://"+address+"/files?build-upload="+hash, "unexpected upload URL or leaked credential")
			})
		}
	}

	require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other-team"}}))
	w = serveTemplateRequest(sc.mux, http.MethodPost, host+"/api-keys", `{"name":"upload-test","teamName":"other-team"}`)
	require.Equal(t, http.StatusCreated, w.Code)
	var other models.CreatedTeamAPIKey
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &other))
	require.NotEmpty(t, other.Key)
	refreshKeyStorageForTest(t, sc)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, host+probe, nil)
	r.Header.Set(models.HeaderApiKey, other.Key)
	w = httptest.NewRecorder()
	sc.mux.ServeHTTP(w, r)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.NotContains(t, w.Body.String(), "X-Access-Token")

	body := fmt.Sprintf(`{"fromImage":"busybox:1.37","steps":[{"type":"COPY","args":["src","/app/"],"filesHash":"%s","forceUpload":true}]}`, hash)
	w = serveTemplateRequest(sc.mux, http.MethodPost, host+"/v2/templates/upload-app/builds/"+v.Name, body)
	require.Equal(t, http.StatusAccepted, w.Code)
	assert.Empty(t, w.Body.String())
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	require.NotNil(t, v.Spec.BuildOptions)
	require.Len(t, v.Spec.BuildOptions.Steps, 1)
	require.NotNil(t, v.Spec.BuildOptions.Steps[0].Copy)
	assert.Equal(t, hash, v.Spec.BuildOptions.Steps[0].Copy.FilesHash)
	w = serveTemplateRequest(sc.mux, http.MethodGet, host+probe, "")
	assert.Equal(t, http.StatusConflict, w.Code, "submission must close the upload probe")
}

func TestTemplateUploadRouteValidation(t *testing.T) {
	sc, _ := setupTemplateAPI(t)
	hash := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, path, key string
		forwarded       []string
		code            int
	}{
		{"unauthenticated", "app/files/" + hash, "", nil, 401},
		{"invalid API key", "app/files/" + hash, "invalid-test-key", nil, 401},
		{"invalid template", "INVALID/files/" + hash, InitKey, nil, 400},
		{"invalid hash", "app/files/abc", InitKey, nil, 400},
		{"query forbidden", "app/files/" + hash + "?force=true", InitKey, nil, 400},
		{"invalid scheme", "app/files/" + hash, InitKey, []string{"ftp"}, 400},
		{"forwarded list", "app/files/" + hash, InitKey, []string{"https,http"}, 400},
		{"duplicate scheme", "app/files/" + hash, InitKey, []string{"https", "https"}, 400},
		{"unknown template", "app/files/" + hash, InitKey, nil, 404},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.example.com/templates/"+tt.path, nil)
			if tt.key != "" {
				r.Header.Set(models.HeaderApiKey, tt.key)
			}
			for _, scheme := range tt.forwarded {
				r.Header.Add("X-Forwarded-Proto", scheme)
			}
			w := httptest.NewRecorder()
			sc.mux.ServeHTTP(w, r)
			assert.Equal(t, tt.code, w.Code)
			assert.NotContains(t, w.Body.String(), "signature")
		})
	}
}

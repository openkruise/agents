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
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/lifecycle/pool"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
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
			{name: "acceleration true", headers: http.Header{"X-E2b-Kruise-Artifacts-Acceleration": {"true"}}, acceleration: true},
			{name: "acceleration false", headers: http.Header{"X-E2b-Kruise-Artifacts-Acceleration": {"false"}}},
			{name: "duplicate acceleration", headers: http.Header{"X-E2b-Kruise-Artifacts-Acceleration": {"true", "false"}}, invalid: true},
			{name: "runtime invalid", headers: http.Header{"X-E2b-Kruise-Runtime": {"INVALID"}}, invalid: true},
			{name: "boolean invalid", headers: http.Header{"X-E2b-Kruise-Artifacts-Acceleration": {"1"}}, invalid: true},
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
		longest := strings.Repeat("a", 61) + "_b"
		for _, tt := range []struct{ value, want string }{
			{"app", "app"}, {"app:default", "app"}, {"app:latest", "app"},
			{" My-App ", "my-app"}, {" MY-APP :Release", "my-app"},
			{" My_App :Release", "my_app"}, {"a__b", "a__b"}, {longest, longest},
			{"tags", ""}, {"aliases", ""}, {" Tags ", ""}, {"ALIASES", ""},
			{"_app", ""}, {"app_", ""}, {"a.b", ""}, {"a b", ""}, {"   ", ""},
			{"app:", ""}, {"", ""}, {longest + "x", ""},
		} {
			t.Run(tt.value, func(t *testing.T) {
				got, _, err := templateRef(tt.value)
				if tt.want == "" {
					assertTemplateError(t, err, 400)
				} else {
					require.Nil(t, err)
					assert.Equal(t, tt.want, got)
				}
			})
		}
	})
	t.Run("tag write sizes", func(t *testing.T) {
		longTag := strings.Repeat("x", 65)
		tags := []string{longTag}
		for index := range 100 {
			tags = append(tags, fmt.Sprintf("v%d", index))
		}
		got, err := templateWriteTags(tags, false)
		require.Nil(t, err)
		assert.Len(t, got, 101)
		assert.Contains(t, got, longTag)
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
	}{{"alias", map[string]any{"name": "app", "alias": "alias"}}, {"teamID", map[string]any{"name": "app", "teamID": "team"}}, {"disk", map[string]any{"name": "app", "minFreeDiskMb": 1}}, {"empty name tag", map[string]any{"name": "app:"}}, {"empty tag", map[string]any{"name": "app", "tags": []string{"latest", ""}}}, {"zero cpu", map[string]any{"name": "app", "cpuCount": 0}}, {"below minimum", map[string]any{"name": "app", "memoryMB": 127}}, {"negative memory", map[string]any{"name": "app", "memoryMB": -1}}, {"memory overflow", map[string]any{"name": "app", "memoryMB": int64(1 << 43)}}, {"invalid name", map[string]any{"name": "tags"}}, {"reserved aliases name", map[string]any{"name": "aliases"}}, {"unknown", map[string]any{"name": "app", "unknown": true}}} {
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
			w := invoke(http.MethodPost, "/v3/templates", `{"name":" My_App :default","tags":["default"]}`)
			require.Equal(t, 202, w.Code, w.Body.String())
			var reservation models.TemplateRequestResponseV3
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reservation))
			assert.Equal(t, "my_app", reservation.TemplateID)
			assert.NotEqual(t, reservation.TemplateID, reservation.BuildID)
			assert.False(t, reservation.Public)
			assert.Equal(t, []string{"my_app"}, reservation.Names)
			assert.Equal(t, []string{"default"}, reservation.Tags)
			assert.NotNil(t, reservation.Aliases)
			assert.Empty(t, reservation.Aliases)
			id := reservation.BuildID
			buildUUID, err := uuid.Parse(id)
			require.NoError(t, err)
			require.Equal(t, uuid.Version(4), buildUUID.Version())
			require.Equal(t, id, buildUUID.String())
			key := client.ObjectKey{Namespace: "sandbox-system", Name: "st-" + id}
			v := &v1alpha1.SandboxTemplate{}
			require.NoError(t, c.Get(t.Context(), key, v))
			assert.Equal(t, int64(1), v.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().Value())
			assert.Equal(t, int64(1024*1024*1024), v.Spec.Template.Spec.Containers[0].Resources.Requests.Memory().Value())
			w = invoke(http.MethodPost, "/v2/templates/my_app/builds/st-short", `{"fromImage":"busybox:1.37"}`)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			w = invoke(http.MethodGet, "/templates/my_app/builds/st-short/status", "")
			assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			w = invoke(http.MethodGet, "/templates/my_app/builds/"+key.Name+"/status", "")
			assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			statusPath := "/templates/%20MY_APP%20/builds/" + id + "/status"
			w = invoke(http.MethodGet, statusPath, "")
			require.Equal(t, 200, w.Code, w.Body.String())
			var status models.TemplateBuildInfo
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
			assert.Equal(t, id, status.BuildID)
			assert.Equal(t, "waiting", status.Status)
			for range 2 { // Identical retries are idempotent.
				w = invoke(http.MethodPost, "/v2/templates/%20My_App/builds/"+id, `{"fromImage":"busybox:1.37"}`)
				require.Equal(t, 202, w.Code, w.Body.String())
				assert.Zero(t, w.Body.Len())
			}
			require.NoError(t, c.Get(t.Context(), key, v))
			assert.Equal(t, "busybox:1.37", v.Spec.Template.Spec.Containers[0].Image)
			w = invoke(http.MethodPost, "/v2/templates/my_app/builds/"+id, `{"fromImage":"busybox:other"}`)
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
				assert.Equal(t, id, status.BuildID)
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
	key := client.ObjectKey{Namespace: "sandbox-system", Name: "st-" + id}
	v := &v1alpha1.SandboxTemplate{}
	require.NoError(t, c.Get(t.Context(), key, v))
	assert.Equal(t, int64(2), v.Spec.Template.Spec.Containers[0].Resources.Limits.Cpu().Value())
	assert.Equal(t, int64(2048*1024*1024), v.Spec.Template.Spec.Containers[0].Resources.Limits.Memory().Value())
	assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom-runtime"}}, v.Spec.Runtimes)
	r = NewRequest(t, nil, map[string]any{"fromImage": "busybox:1.37", "steps": []map[string]any{{"type": "RUN", "args": []string{"touch /built"}}}}, map[string]string{"templateID": "custom", "buildID": id}, adminTestUser())
	r.Header.Set("X-E2b-Kruise-Artifacts-Acceleration", "true")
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

func createWarmBuildSandbox(t *testing.T, c client.Client, version *v1alpha1.SandboxTemplate, scenario string) *v1alpha1.Sandbox {
	t.Helper()
	ctx := t.Context()
	ref := version.DeepCopy()
	siblingID := testutils.TemplateBuildID(1)
	switch scenario {
	case "sibling", "switched", "tagged":
		ref = newCatalogFixture(t, c, version.Namespace, "app", siblingID, v1alpha1.SandboxTemplatePhaseReady, 50, func(v *v1alpha1.SandboxTemplate) {
			v.Labels["scope"] = version.Labels["scope"]
			v.Spec = *version.Spec.DeepCopy()
			if scenario == "tagged" {
				// Only the older image has warm stock. A lookup by default must miss it.
				v.Spec.Template.Spec.Containers[0].Image = "different:v1"
				withTagAnnotation(`{"prod":"2026-12-08T10:00:00Z"}`)(v)
			}
		})
	case "group":
		ref.Name = "st-" + siblingID
		ref.Labels[v1alpha1.LabelTemplateName] = "other"
	case "runtime":
		ref.Spec.Runtimes = nil
	case "deferred":
		ref.Spec.StartupMode = v1alpha1.StartupModeDeferred
	case "immediate":
		ref.Spec.StartupMode = v1alpha1.StartupModeImmediate
	}
	set := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: version.Namespace, Name: "warm-app", UID: "pool-uid"},
		Spec: v1alpha1.SandboxSetSpec{
			Replicas: 1, TemplateRef: &v1alpha1.SandboxTemplateRef{Name: ref.Name},
			Runtimes: ref.Spec.Runtimes, StartupMode: ref.Spec.StartupMode,
		},
	}
	warm := pool.NewSandboxFromSandboxSet(set, ref)
	revision, err := pool.RevisionHash(&ref.Spec)
	require.NoError(t, err)
	warm.Labels[v1alpha1.LabelTemplateHash] = revision

	// The pool can change while its old stock remains in the index.
	set.Status = v1alpha1.SandboxSetStatus{CurrentRevision: ref.Name, UpdateRevision: revision}
	switch scenario {
	case "switched":
		set.Spec.TemplateRef.Name = version.Name
	case "cross-name":
		other := newCatalogFixture(t, c, version.Namespace, "other", siblingID, v1alpha1.SandboxTemplatePhaseReady, 50,
			func(v *v1alpha1.SandboxTemplate) { v.Spec = version.Spec })
		set.Spec.TemplateRef.Name = other.Name
	case "missing":
		set.Spec.TemplateRef.Name = "st-" + siblingID
	case "revision":
		set.Status.UpdateRevision = "new-revision"
	case "deleting":
		set.Finalizers = []string{"test.kruise.io/hold"}
	}
	require.NoError(t, c.Create(ctx, set))
	require.NoError(t, c.Status().Update(ctx, set))
	warm.CreationTimestamp = metav1.Now()
	warm.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(set, v1alpha1.SandboxSetControllerKind)}
	switch scenario {
	case "replaced":
		warm.OwnerReferences[0].UID = "old-pool-uid"
	case "deleting":
		require.NoError(t, c.Delete(ctx, set))
	case "locked":
		warm.Annotations[v1alpha1.AnnotationLock] = "other"
	}
	require.NoError(t, c.Create(ctx, warm))
	if scenario == "pending" {
		warm.Status.Phase = v1alpha1.SandboxPending
		require.NoError(t, c.Status().Update(ctx, warm))
	}
	return warm
}

func TestTemplateBuildCreateDispatch(t *testing.T) {
	runtimeURL, snapshotInit := testutils.NewInitRecorder(t, nil)
	pinned, uuidName := testutils.TemplateBuildID(7), testutils.TemplateBuildID(8)
	tests := []struct {
		name, ref, group, warm, wantVersion       string
		captured, pending, withPool, skip, custom bool
		mode                                      v1alpha1.StartupMode
		wantHot                                   bool
	}{
		{name: "static latest", ref: "app"},
		{name: "custom multi-container", ref: "app", custom: true},
		{name: "static pinned", ref: "app:" + pinned},
		{name: "UUID name matches another Build ID", ref: uuidName, group: uuidName},
		{name: "pinned under UUID name", ref: uuidName + ":" + pinned, group: uuidName},
		{name: "capture", ref: "app", captured: true},
		{name: "capture skip init", ref: "app", captured: true, skip: true},
		{name: "not ready", ref: "app", pending: true},
		{name: "static build with existing pool", ref: "app", withPool: true},
		{name: "tag takes warm build", ref: " APP : PrOd ", warm: "tagged", wantHot: true, wantVersion: "st-" + testutils.TemplateBuildID(1)},
		{name: "default skips the older tagged image", ref: "app: DeFaUlT ", warm: "tagged"},
		{name: "pinned takes warm build", ref: "app:" + pinned, warm: "ready", wantHot: true},
		{name: "locked stock falls back to build", ref: "app", warm: "locked"},
		{name: "pending stock falls back to build", ref: "app", warm: "pending"},
		{name: "incompatible pool falls back to build", ref: "app", warm: "runtime"},
		{name: "missing pool target falls back", ref: "app", warm: "missing"},
		{name: "recreated pool rejects stock owned by the old UID", ref: "app", warm: "replaced"},
		{name: "deleting pool rejects warm stock", ref: "app", warm: "deleting"},
		{name: "pool update revision no longer matches stock", ref: "app", warm: "revision"},
		{name: "pool switched to another template with the same revision", ref: "app", warm: "cross-name"},
		{name: "pinned build shares stock with a sibling", ref: "app:" + pinned, warm: "sibling", wantHot: true},
		{name: "pool switched to equivalent build before status sync", ref: "app", warm: "switched", wantHot: true},
		{name: "different group falls back", ref: "app", warm: "group"},
		{name: "immediate skips deferred stock", ref: "app", warm: "deferred"},
		{name: "deferred skips immediate stock", ref: "app", mode: v1alpha1.StartupModeDeferred, warm: "immediate"},
		{name: "deferred takes deferred stock", ref: "app", mode: v1alpha1.StartupModeDeferred, warm: "ready", wantHot: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			quotaManager := &fakeQuotaManager{}
			sc, c, cleanup := setupWithInfraCache(t, quotaManager, false, func(p infracache.Provider) infracache.Provider {
				return cachetest.InterceptClient(p, interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						sbx, ok := obj.(*v1alpha1.Sandbox)
						if !ok {
							return c.Create(ctx, obj, opts...)
						}
						if sbx.Name == "" {
							sbx.Name = sbx.GenerateName + uuid.NewString()[:8]
						}
						sbx.UID = types.UID(uuid.NewString())
						sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = runtimeURL
						if err := c.Create(ctx, sbx, opts...); err != nil {
							return err
						}
						sbx.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning, ObservedGeneration: sbx.Generation, Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}, PodInfo: v1alpha1.PodInfo{PodIP: "1.2.3.4"}}
						return c.Status().Update(ctx, sbx)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*v1alpha1.SandboxTemplate); ok {
							return errors.New("delivery must only read the source Build")
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			})
			t.Cleanup(cleanup)
			group := cmp.Or(tt.group, "app")
			if group == uuidName {
				newCatalogFixture(t, c, "sandbox-system", "other", uuidName, v1alpha1.SandboxTemplatePhaseReady, 200, nil)
			}
			var v *v1alpha1.SandboxTemplate
			user := adminTestUser()
			if tt.custom {
				user.QuotaSpec = quotaSpecForAPIKeyTest(2)
				resources := corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("750m"),
					corev1.ResourceMemory: resource.MustParse("256.5Mi"),
				}}
				response, apiErr := sc.createCustomTemplate(NewRequest(t, nil, map[string]any{
					"name": "app", "backend": "k8s",
					"metadata": map[string]any{"labels": map[string]string{"scope": "manager"}},
					"spec": corev1.PodSpec{Containers: []corev1.Container{
						{Name: "app", Image: "app:v1", Resources: resources},
						{Name: "side", Image: "side:v1", Resources: resources},
					}},
				}, nil, user))
				require.Nil(t, apiErr)
				require.Equal(t, tt.ref, response.Body.TemplateID)
				var versions v1alpha1.SandboxTemplateList
				require.NoError(t, c.List(t.Context(), &versions))
				require.Len(t, versions.Items, 1)
				v = &versions.Items[0]
				v.Status.Phase = v1alpha1.SandboxTemplatePhaseReady
				v.Status.ObservedGeneration = v.Generation
				require.NoError(t, c.Status().Update(t.Context(), v))

				// E2B rounds the total. Admission rounds memory per container.
				list, apiErr := sc.ListTemplates(NewRequest(t, nil, nil, nil, user))
				require.Nil(t, apiErr)
				require.Len(t, list.Body, 1)
				assert.Equal(t, 2, list.Body[0].CPUCount)
				assert.Equal(t, 513, list.Body[0].MemoryMB)
				assert.Zero(t, quotaManager.acquireCalls.Load())
			} else {
				v = newCatalogFixture(t, c, "sandbox-system", group, pinned, v1alpha1.SandboxTemplatePhaseReady, 100, func(v *v1alpha1.SandboxTemplate) {
					v.Labels["scope"] = "manager"
					v.Spec.Backend = v1alpha1.SandboxTemplateBackendKubernetes
					v.Spec.StartupMode = cmp.Or(tt.mode, v1alpha1.StartupModeImmediate)
					v.Spec.Template.Labels = map[string]string{"app": "python", "scope": "pod"}
					v.Spec.Template.Annotations = map[string]string{"source": "recipe"}
					v.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}
					if tt.pending {
						v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
					}
					if tt.captured {
						v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
					}
				})
			}
			if tt.captured {
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "cp-id"}}
				require.NoError(t, c.Create(t.Context(), cp))
				require.NoError(t, c.Status().Update(t.Context(), cp))
			}
			if tt.withPool {
				defer CreateSandboxPool(t, sc, "app", 0, CreateSandboxPoolOptions{Namespace: v.Namespace})()
			}
			var warm *v1alpha1.Sandbox
			if tt.warm != "" {
				warm = createWarmBuildSandbox(t, getTestCRClient(sc), v, tt.warm)
			}
			metadata := map[string]string{"project": "test", models.E2BLabelPrefix + "team": "dev"}
			if tt.skip {
				metadata[models.ExtensionKeySkipInitRuntime] = v1alpha1.True
			}
			before := len(snapshotInit())
			resp, e := sc.CreateSandbox(NewRequest(t, nil, map[string]any{
				"templateID":            tt.ref,
				"envVars":               map[string]string{"NEW": "value"},
				"metadata":              metadata,
				"allow_internet_access": false,
			}, nil, user))
			if tt.pending {
				assertTemplateError(t, e, http.StatusBadRequest)
				return
			}
			require.Nil(t, e)
			require.Equal(t, 201, resp.Code)
			assert.Equal(t, group, resp.Body.TemplateID)
			stored := GetSandbox(t, resp.Body.SandboxID, c)
			assert.Equal(t, "sandbox-system", stored.Namespace)
			assert.Equal(t, group, stored.Labels[v1alpha1.LabelSandboxTemplate])
			assert.Equal(t, v1alpha1.False, stored.Labels[v1alpha1.LabelAllowInternetAccess])
			assert.Equal(t, v.Spec.StartupMode, stored.Spec.StartupMode)
			assert.Equal(t, "manager", stored.Labels["scope"])
			if tt.custom {
				require.Len(t, stored.Spec.Template.Spec.Containers, 2)
				assert.Equal(t, "side:v1", stored.Spec.Template.Spec.Containers[1].Image)
				require.Equal(t, int64(1), quotaManager.acquireCalls.Load())
				assert.Equal(t, int64(1500), quotaManager.lastAcquire.Footprint[quotaspec.DimLimitsCPU])
				assert.Equal(t, int64(514), quotaManager.lastAcquire.Footprint[quotaspec.DimLimitsMemory])
			} else {
				assert.Equal(t, "python", stored.Labels["app"])
				assert.Equal(t, "recipe", stored.Annotations["source"])
			}
			assert.Equal(t, group, stored.Annotations[v1alpha1.AnnotationTemplateName])
			assert.Equal(t, cmp.Or(tt.wantVersion, v.Name), stored.Annotations[v1alpha1.AnnotationSandboxTemplate])
			assert.Equal(t, v1alpha1.SandboxSourceE2B, stored.Labels[v1alpha1.LabelSandboxSource])
			assert.Equal(t, "test", stored.Annotations["project"])
			assert.Equal(t, "dev", stored.Labels["team"])
			assert.Equal(t, "dev", stored.Spec.Template.Labels["team"])
			assert.Empty(t, stored.OwnerReferences)
			assert.NotContains(t, stored.Labels, v1alpha1.LabelTemplateName)
			if tt.wantHot {
				assert.Equal(t, warm.UID, stored.UID)
				assert.Equal(t, warm.Labels[v1alpha1.LabelSandboxTemplate], stored.Spec.Template.Labels[v1alpha1.LabelSandboxTemplate])
				assert.Equal(t, v1alpha1.ClaimMethodHotStart, stored.Labels[v1alpha1.LabelSandboxClaimMethod])
			} else {
				assert.Equal(t, v.Name, stored.Spec.Template.Labels[v1alpha1.LabelSandboxTemplate])
				assert.NotContains(t, stored.Labels, v1alpha1.LabelSandboxPool)
				assert.NotContains(t, stored.Spec.Template.Labels, v1alpha1.LabelSandboxPool)
				prefix := strings.ReplaceAll(strings.TrimPrefix(v.Name, "st-"), "-", "")[:20]
				assert.True(t, strings.HasPrefix(stored.Name, "sbx-"+prefix+"-"))
				assert.LessOrEqual(t, len("49983-"+stored.Namespace+"--"+stored.Name), 63)
				if !tt.captured {
					assert.Equal(t, v1alpha1.ClaimMethodColdStart, stored.Labels[v1alpha1.LabelSandboxClaimMethod])
				}
			}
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
				route, err := crroute.FromSandbox(stored)
				require.NoError(t, err)
				require.NotEmpty(t, route.AccessToken)
				assert.Equal(t, route.AccessToken, resp.Body.EnvdAccessToken)
			}
		})
	}
}

func TestTemplateUploadSDKUserFlow(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	// A namespace-qualified worker ID would exceed the native DNS label limit.
	sc.mgrOpts.SystemNamespace = "development-team-a"
	const host = "http://api.example.com"
	w := serveTemplateRequest(sc.mux, http.MethodPost, host+"/v3/templates", `{"name":"upload-app"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	var reservation models.TemplateRequestResponseV3
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reservation))
	v := &v1alpha1.SandboxTemplate{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: sc.mgrOpts.SystemNamespace, Name: "st-" + reservation.BuildID}, v))
	runtimeURL, requests := testutils.NewInitRecorder(t, nil)
	testutils.CreateBuildWorker(t, c, v, runtimeURL)
	hash := strings.Repeat("a", 64)
	probe := "/templates/%20Upload-App%20/files/" + hash

	// Reuse one reservation across adapters and transports. Every probe must
	// advertise the same initialized worker, including anonymous admin requests.
	anon := NewController(ControllerOptions{Domain: sc.domain, Port: TestServerPort, Manager: sc.mgrOpts})
	anon.manager = sc.manager
	anon.registerRoutes()
	for _, route := range []struct{ prefix, address string }{
		{"", "49983-" + reservation.BuildID + ".example.com"},
		{"/kruise/api", "example.com/kruise/" + reservation.BuildID + "/49983"},
	} {
		for _, tt := range []struct {
			name, scheme, forwarded string
			anonymous               bool
		}{
			{"http", "http", "http", false},
			{"forwarded", "http", "https", false},
			{"direct TLS", "https", "", false},
			{"anonymous", "http", "", true},
		} {
			t.Run(tt.name+route.prefix, func(t *testing.T) {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.scheme+"://api.example.com"+route.prefix+probe, nil)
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
				assert.True(t, upload.URL == cmp.Or(tt.forwarded, tt.scheme)+"://"+route.address+"/files?build-upload="+hash, "unexpected upload URL or leaked credential")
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
	w = serveTemplateRequest(sc.mux, http.MethodPost, host+"/v2/templates/upload-app/builds/"+reservation.BuildID, body)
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
		{"invalid template", "invalid%20name/files/" + hash, InitKey, nil, 400},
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

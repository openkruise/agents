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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/utils"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func TestBuildRecipeUploadCopy(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name                 string
		args                 []string
		cwd, user, filesHash string
		dest, copyUser       string
		mode                 *int32
		invalid              bool
	}{
		{name: "absolute", args: []string{"src", "/app"}, dest: "/app"},
		{name: "cwd relative", args: []string{"src", "sub"}, cwd: "/app", dest: "/app/sub"},
		{name: "relative at root", args: []string{"src", "sub"}, dest: "/sub"},
		{name: "relative trailing slash", args: []string{"src", "sub/"}, cwd: "/app", dest: "/app/sub/"},
		{name: "absolute trailing slash", args: []string{"src", "/app/"}, dest: "/app/"},
		{name: "root destination", args: []string{"src", "/"}, dest: "/"},
		{name: "root relative slash", args: []string{"src", "./"}, dest: "/"},
		{name: "parent destination", args: []string{"src", "../out/"}, cwd: "/app", dest: "/out/"},
		{name: "user cursor", args: []string{"src", "/app"}, user: "agent", dest: "/app", copyUser: "agent"},
		{name: "user override", args: []string{"src", "/app", "root"}, user: "agent", dest: "/app", copyUser: "root"},
		{name: "empty user fallback", args: []string{"src", "/app", ""}, user: "agent", dest: "/app", copyUser: "agent"},
		{name: "mode zero", args: []string{"src", "/app", "", "0000"}, dest: "/app", mode: copyMode(0)},
		{name: "mode full", args: []string{"src", "/app", "root", "07777"}, dest: "/app", copyUser: "root", mode: copyMode(07777)},
		{name: "mode omitted", args: []string{"src", "/app", "", ""}, dest: "/app"},
		{name: "glob prefix", args: []string{"./src/**/*.py", "/app/"}, dest: "/app/"},
		{name: "dot source", args: []string{".", "/app"}, dest: "/app"},
		{name: "empty source", args: []string{"", "/app"}, invalid: true},
		{name: "absolute source", args: []string{"/src", "/app"}, invalid: true},
		{name: "parent source", args: []string{"..", "/app"}, invalid: true},
		{name: "escaping source", args: []string{"src/../../outside", "/app"}, invalid: true},
		{name: "escaping glob prefix", args: []string{"../*.py", "/app"}, invalid: true},
		{name: "empty destination", args: []string{"src", ""}, invalid: true},
		{name: "one arg", args: []string{"src"}, invalid: true},
		{name: "extra arg", args: []string{"src", "/app", "", "0755", "extra"}, invalid: true},
		{name: "invalid octal", args: []string{"src", "/app", "", "0888"}, invalid: true},
		{name: "mode out of range", args: []string{"src", "/app", "", "10000"}, invalid: true},
		{name: "negative mode", args: []string{"src", "/app", "", "-1"}, invalid: true},
		{name: "invalid hash", args: []string{"src", "/app"}, filesHash: strings.Repeat("A", 64), invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			filesHash := hash
			if tt.filesHash != "" {
				filesHash = tt.filesHash
			}
			req := models.TemplateBuildStartV2{FromImage: strPtr("busybox:1.37"), Force: true}
			if tt.cwd != "" {
				req.Steps = append(req.Steps, models.TemplateStep{Type: "WORKDIR", Args: []string{tt.cwd}})
			}
			if tt.user != "" {
				req.Steps = append(req.Steps, models.TemplateStep{Type: "USER", Args: []string{tt.user}})
			}
			req.Steps = append(req.Steps, models.TemplateStep{Type: "COPY", Args: tt.args, FilesHash: filesHash, Force: true, ForceUpload: true}, runStep("echo next"))
			converted, apiErr := convertBuildRecipe(req)
			if tt.invalid {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.Code)
				assert.Nil(t, converted)
				return
			}
			require.Nil(t, apiErr)
			require.Len(t, converted.BuildOptions.Steps, 2)
			assert.Equal(t, &api.TemplateBuildCopy{Src: tt.args[0], Dest: tt.dest, User: tt.copyUser, FilesHash: hash, Mode: tt.mode}, converted.BuildOptions.Steps[0].Copy)
			assert.Equal(t, tt.user, converted.BuildOptions.Steps[1].Command.User, "COPY override must not change the user cursor")
		})
	}
}

func copyMode(mode int32) *int32 { return &mode }

func TestBuildRecipeUploadEnvironmentSize(t *testing.T) {
	for _, tt := range []struct {
		name, key, value string
		keys, runs       int
		invalid          bool
	}{
		{name: "many valid keys", keys: 300, runs: 2},
		{name: "empty key", key: "", value: "value", runs: 1, invalid: true},
		{name: "equals in key", key: "A=B", value: "value", runs: 1, invalid: true},
		{name: "slash in key", key: "A/B", value: "value", runs: 1, invalid: true},
		{name: "valid boundary key", key: "_A.1-B", value: "value", runs: 2},
		{name: "expanded input too large", key: "DATA", value: strings.Repeat("a", maxTemplateRequestBytes/3), runs: 4, invalid: true},
		{name: "JSON escaping expands input", key: "DATA", value: strings.Repeat("\x00", maxTemplateRequestBytes/5), runs: 1, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{tt.key, tt.value}
			if tt.keys > 0 {
				args = nil
				for i := 0; i < tt.keys; i++ {
					args = append(args, fmt.Sprintf("KEY_%d", i), "value")
				}
			}
			req := models.TemplateBuildStartV2{FromImage: strPtr("busybox:1.37"), Steps: []models.TemplateStep{{Type: "ENV", Args: args}}}
			for i := 0; i < tt.runs; i++ {
				req.Steps = append(req.Steps, runStep("echo snapshot"))
			}
			converted, apiErr := convertBuildRecipe(req)
			if tt.invalid {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.Code)
				assert.Nil(t, converted)
				return
			}
			require.Nil(t, apiErr)
			require.Len(t, converted.BuildOptions.Steps, tt.runs)
			key := args[0]
			converted.BuildOptions.Steps[0].Command.Env[key] = "changed"
			assert.Equal(t, args[1], converted.BuildOptions.Steps[1].Command.Env[key])
			assert.Equal(t, args[1], req.Steps[0].Args[1])
		})
	}
}

// This fixture captures guest upload traffic only; it does not validate the
// gateway or extraction and is not an end-to-end infrastructure test.
func TestTemplateUploadSDKUserFlow(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, prefix, scheme string
		directTLS            bool
	}{
		{name: "native", scheme: "http"}, {name: "native forwarded HTTPS", scheme: "https"},
		{name: "customized", prefix: adapters.CustomPrefix + "/api", scheme: "http"},
		{name: "customized forwarded HTTPS", prefix: adapters.CustomPrefix + "/api", scheme: "https"},
		{name: "native direct HTTPS", scheme: "https", directTLS: true},
		{name: "customized direct HTTPS", prefix: adapters.CustomPrefix + "/api", scheme: "https", directTLS: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc, _, cleanup := Setup(t)
			defer cleanup()
			c := getTestCRClient(sc)
			var mu sync.Mutex
			var tokens []string
			var guestPayload []byte
			runtimeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/init" {
					var opts runtimeconfig.InitRuntimeOptions
					if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					tokens = append(tokens, opts.AccessToken)
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Path != "/files" || r.Method != http.MethodPost {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if err := r.ParseMultipartForm(1024); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer r.MultipartForm.RemoveAll()
				file, _, err := r.FormFile("file")
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer file.Close()
				data, err := io.ReadAll(file)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				if len(tokens) == 0 || r.Header.Get("X-Access-Token") != tokens[0] {
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				guestPayload = data
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}))
			defer runtimeServer.Close()
			invoke := func(method, path, body string) *httptest.ResponseRecorder {
				requestScheme := "http"
				if tt.directTLS {
					requestScheme = "https"
				}
				r := httptest.NewRequest(method, requestScheme+"://api.example.com"+tt.prefix+path, strings.NewReader(body))
				r.Header.Set(models.HeaderApiKey, InitKey)
				if !tt.directTLS {
					r.Header.Set("X-Forwarded-Proto", tt.scheme)
				}
				ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				defer cancel()
				w := httptest.NewRecorder()
				sc.mux.ServeHTTP(w, r.WithContext(ctx))
				return w
			}
			w := invoke(http.MethodPost, "/v3/templates", `{"name":"upload-app","tags":["default"]}`)
			require.Equal(t, http.StatusAccepted, w.Code)
			var reservation models.TemplateRequestResponseV3
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reservation))
			require.NotEmpty(t, reservation.BuildID)
			require.Equal(t, "upload-app", reservation.TemplateID)
			key := client.ObjectKey{Namespace: "sandbox-system", Name: reservation.BuildID}
			v := &api.SandboxTemplate{}
			require.NoError(t, c.Get(t.Context(), key, v))
			// Fake Kubernetes does not assign UIDs; populate the identities the real
			// API server and sandbox controller provide before the runtime becomes ready.
			v.UID = types.UID(uuid.NewString())
			require.NoError(t, c.Update(t.Context(), v))
			// The fake cache does not run the build controller. Model its Sandbox
			// materialization and Initializing status before the upload probe.
			box := &api.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       key.Namespace,
					Name:            key.Name,
					UID:             types.UID(uuid.NewString()),
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, api.SandboxTemplateControllerKind)},
					Annotations:     map[string]string{api.AnnotationRuntimeURL: runtimeServer.URL},
				},
				Spec: api.SandboxSpec{
					Runtimes: v.Spec.Runtimes,
					EmbeddedSandboxTemplate: api.EmbeddedSandboxTemplate{
						Template: v.Spec.Template.DeepCopy(),
					},
				},
			}
			box.Spec.Template.Spec.Containers[0].Image = "registry.example/pause:v1"
			require.NoError(t, c.Create(t.Context(), box))
			v.Status.Phase = api.SandboxTemplatePhaseInitializing
			v.Status.ObservedGeneration = v.Generation
			require.NoError(t, c.Status().Update(t.Context(), v))
			box.Status = api.SandboxStatus{Phase: api.SandboxRunning, ObservedGeneration: box.Generation, Conditions: []metav1.Condition{{Type: string(api.SandboxConditionReady), Status: metav1.ConditionTrue}}, PodInfo: api.PodInfo{PodUID: types.UID(uuid.NewString()), PodIP: "127.0.0.1"}}
			require.NoError(t, c.Status().Update(t.Context(), box))
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: box.Status.PodInfo.PodUID, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, api.GroupVersion.WithKind("Sandbox"))}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			require.NoError(t, c.Create(t.Context(), pod))
			recipe := models.TemplateBuildStartV2{FromImage: strPtr("busybox:1.37"), Steps: []models.TemplateStep{{Type: "COPY", Args: []string{"./src/**/*.py", "/app/", "", "0000"}, FilesHash: hash, ForceUpload: true}}}
			encoded, err := json.Marshal(recipe)
			require.NoError(t, err)
			probe := "/templates/" + reservation.TemplateID + "/files/" + recipe.Steps[0].FilesHash
			_, pattern := sc.mux.Handler(httptest.NewRequest(http.MethodGet, tt.prefix+probe, nil))
			require.NotEmpty(t, pattern, "upload must be registered by the production router")
			w = invoke(http.MethodGet, probe, "")
			require.Equal(t, http.StatusCreated, w.Code)
			var upload models.TemplateBuildFileUpload
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &upload))
			assert.False(t, upload.Present)
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			require.NoError(t, c.Get(t.Context(), key, box))
			token := utils.GetAccessToken(box)
			require.NotEmpty(t, token)
			assert.Len(t, upload.Headers, 1)
			assert.True(t, upload.Headers["X-Access-Token"] == token, "probe must return the initialized runtime token")

			require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other-team"}}))
			otherKeyRequest := httptest.NewRequest(http.MethodPost, "http://api.example.com/api-keys", strings.NewReader(`{"name":"upload-test","teamName":"other-team"}`))
			otherKeyRequest.Header.Set(models.HeaderApiKey, InitKey)
			otherKeyResponse := httptest.NewRecorder()
			sc.mux.ServeHTTP(otherKeyResponse, otherKeyRequest.WithContext(t.Context()))
			require.Equal(t, http.StatusCreated, otherKeyResponse.Code, otherKeyResponse.Body.String())
			var otherKey models.CreatedTeamAPIKey
			require.NoError(t, json.Unmarshal(otherKeyResponse.Body.Bytes(), &otherKey))
			require.NotEmpty(t, otherKey.Key)
			refreshKeyStorageForTest(t, sc)
			otherProbe := httptest.NewRequest(http.MethodGet, "http://api.example.com"+tt.prefix+probe, nil)
			otherProbe.Header.Set(models.HeaderApiKey, otherKey.Key)
			otherProbeResponse := httptest.NewRecorder()
			sc.mux.ServeHTTP(otherProbeResponse, otherProbe.WithContext(t.Context()))
			assert.Equal(t, http.StatusNotFound, otherProbeResponse.Code)
			assert.NotContains(t, otherProbeResponse.Body.String(), "X-Access-Token")
			endpoint, err := url.Parse(upload.URL)
			require.NoError(t, err)
			assert.Equal(t, tt.scheme, endpoint.Scheme)
			address := sc.adapter.ChooseAdapter(tt.prefix+probe).GetSandboxAddress("example.com", box.Namespace+"--"+box.Name, utils.RuntimePort)
			assert.Equal(t, tt.scheme+"://"+address+"/files", strings.Split(upload.URL, "?")[0])
			assert.Equal(t, url.Values{"build-upload": {hash}}, endpoint.Query())
			assert.NotContains(t, upload.URL, InitKey)
			assert.False(t, strings.Contains(upload.URL, token), "raw token must not be in the URL")
			assert.False(t, strings.Contains(upload.URL, string(box.UID)), "internal UID must not be disclosed")
			w = invoke(http.MethodGet, probe, "")
			require.Equal(t, http.StatusCreated, w.Code)
			require.NoError(t, c.Get(t.Context(), key, box))
			assert.True(t, utils.GetAccessToken(box) == token, "repeat probe must preserve the token")
			var repeated models.TemplateBuildFileUpload
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &repeated))
			assert.True(t, repeated.Headers["X-Access-Token"] == token, "repeat response must return the same token")
			var multipartBody bytes.Buffer
			writer := multipart.NewWriter(&multipartBody)
			part, err := writer.CreateFormFile("file", "archive.tar.gz")
			require.NoError(t, err)
			_, err = part.Write([]byte("captured-sdk-archive"))
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			// Route the upload URL's query to the capturing guest server; no gateway
			// authorization or archive extraction is simulated here.
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, runtimeServer.URL+"/files?"+endpoint.RawQuery, &multipartBody)
			require.NoError(t, err)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			for name, value := range upload.Headers {
				request.Header.Set(name, value)
			}
			guestResponse, err := runtimeServer.Client().Do(request)
			require.NoError(t, err)
			require.NoError(t, guestResponse.Body.Close())
			require.Equal(t, http.StatusNoContent, guestResponse.StatusCode)
			w = invoke(http.MethodPost, "/v2/templates/"+reservation.TemplateID+"/builds/"+reservation.BuildID, string(encoded))
			require.Equal(t, http.StatusAccepted, w.Code)
			assert.Empty(t, w.Body.Bytes())
			require.NoError(t, c.Get(t.Context(), key, v))
			require.NotNil(t, v.Spec.BuildOptions)
			require.Len(t, v.Spec.BuildOptions.Steps, 1)
			assert.Equal(t, &api.TemplateBuildCopy{Src: "./src/**/*.py", Dest: "/app/", FilesHash: hash, Mode: copyMode(0)}, v.Spec.BuildOptions.Steps[0].Copy)
			require.NotNil(t, v.Spec.Checkpoint)
			assert.True(t, v.Spec.Checkpoint.Enable)
			assert.Equal(t, []string{api.PersistentContentFilesystem}, v.Spec.PersistentContents)
			w = invoke(http.MethodGet, probe, "")
			assert.Equal(t, http.StatusConflict, w.Code, "submitted builds must reject new upload probes")
			mu.Lock()
			savedTokens := append([]string(nil), tokens...)
			payload := append([]byte(nil), guestPayload...)
			mu.Unlock()
			require.Len(t, savedTokens, 2)
			assert.True(t, savedTokens[0] == savedTokens[1], "init must remain bound to the original token")
			assert.Equal(t, []byte("captured-sdk-archive"), payload)
		})
	}
}

func TestTemplateUploadRouteValidation(t *testing.T) {
	sc, _, cleanup := Setup(t)
	defer cleanup()
	hash := strings.Repeat("a", 64)
	for _, tt := range []struct {
		name, id, hash, query, scheme, key string
		duplicateScheme                    bool
		code                               int
	}{
		{name: "unauthenticated", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: hash, code: 401},
		{name: "invalid API key", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: hash, key: "invalid-test-key", code: 401},
		{name: "invalid template", id: "INVALID", hash: hash, key: InitKey, code: 400},
		{name: "reserved template name", id: "tags", hash: hash, key: InitKey, code: 400},
		{name: "upper hash", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: strings.Repeat("A", 64), key: InitKey, code: 400},
		{name: "short hash", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: "abc", key: InitKey, code: 400},
		{name: "query forbidden", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: hash, query: "?force=true", key: InitKey, code: 400},
		{name: "invalid forwarded scheme", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: hash, scheme: "ftp", key: InitKey, code: 400},
		{name: "forwarded list", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: hash, scheme: "https,http", key: InitKey, code: 400},
		{name: "duplicate forwarded scheme", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: hash, scheme: "https", duplicateScheme: true, key: InitKey, code: 400},
		{name: "unknown template", id: "app", hash: hash, key: InitKey, code: 404},
		{name: "unknown build-shaped template name", id: "st-aaaaaaaaaaaaaaaaaaaa", hash: hash, key: InitKey, code: 404},
	} {
		for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
			t.Run(tt.name+prefix, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodGet, "http://api.example.com"+prefix+"/templates/"+tt.id+"/files/"+tt.hash+tt.query, nil)
				if tt.key != "" {
					r.Header.Set(models.HeaderApiKey, tt.key)
				}
				if tt.scheme != "" {
					r.Header.Set("X-Forwarded-Proto", tt.scheme)
				}
				if tt.duplicateScheme {
					r.Header.Add("X-Forwarded-Proto", "https")
				}
				w := httptest.NewRecorder()
				sc.mux.ServeHTTP(w, r)
				assert.Equal(t, tt.code, w.Code)
				assert.NotContains(t, w.Body.String(), "signature")
			})
		}
	}
}

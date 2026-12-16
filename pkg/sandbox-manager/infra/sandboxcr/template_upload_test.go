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

package sandboxcr

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func uploadTestObjects() (*api.SandboxTemplate, *api.Sandbox, *corev1.Pod) {
	version := readyBuildVersion()
	version.Spec.Template.Spec.Containers[0].Image = ""
	version.Status = api.SandboxTemplateStatus{}
	version.Annotations = map[string]string{sandboxtemplate.ExecutionIdentityAnnotation: `{"containerID":"original-container"}`}
	box := createTestSandbox(version.Name, "", api.SandboxRunning, true)
	delete(box.Labels, api.LabelSandboxIsClaimed)
	box.UID = "original-sandbox"
	box.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(version, api.SandboxTemplateControllerKind)}
	box.Status.PodInfo = api.PodInfo{PodIP: "127.0.0.1", PodUID: "original-pod"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: box.Namespace, Name: box.Name, UID: box.Status.PodInfo.PodUID,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, api.GroupVersion.WithKind("Sandbox"))}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"}}
	return version, box, pod
}

func createUploadTestObjects(t *testing.T, c client.Client, version *api.SandboxTemplate, box *api.Sandbox, pod *corev1.Pod) {
	t.Helper()
	deletingVersion, deletingBox, deletingPod := version.DeletionTimestamp != nil, box.DeletionTimestamp != nil, pod.DeletionTimestamp != nil
	require.NoError(t, c.Create(t.Context(), version))
	require.NoError(t, c.Create(t.Context(), box))
	require.NoError(t, c.Status().Update(t.Context(), box))
	require.NoError(t, c.Create(t.Context(), pod))
	require.NoError(t, c.Status().Update(t.Context(), pod))
	// Like the API server, the fake client clears deletionTimestamp on create.
	// Delete with a finalizer to establish an actual terminating object.
	for _, entry := range []struct {
		object   client.Object
		deleting bool
	}{
		{version, deletingVersion}, {box, deletingBox}, {pod, deletingPod},
	} {
		if entry.deleting {
			require.NoError(t, c.Delete(t.Context(), entry.object))
		}
	}
}

func TestSelectTemplateUploadDraft(t *testing.T) {
	draft := draftSibling("draft", 100, nil)
	submitted := draft.DeepCopy()
	submitted.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
	failed := draft.DeepCopy()
	failed.Status.Phase = api.SandboxTemplatePhaseFailed
	for _, tt := range []struct {
		name, message string
		versions      []api.SandboxTemplate
	}{
		{name: "submitted with draft status", message: "no active upload Draft", versions: []api.SandboxTemplate{*submitted}},
		{name: "failed", message: "no active upload Draft", versions: []api.SandboxTemplate{*failed}},
		{name: "same-second drafts", message: "multiple active Drafts", versions: []api.SandboxTemplate{*draft, *draftSibling("other", 100, nil)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			selected, err := selectTemplateUploadDraft(tt.versions, "app")
			assert.Nil(t, selected)
			require.ErrorContains(t, err, tt.message)
			assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
		})
	}
}

func TestTemplateUploadInitialize(t *testing.T) {
	for _, tt := range []struct {
		name          string
		conflicts     int
		runtimeStatus int
		mutate        func(*api.SandboxTemplate, *api.Sandbox, *corev1.Pod, *infra.TemplateBuild)
		afterInit     string
		code          managererrors.ErrorCode
	}{
		{name: "golden"}, {name: "patch conflict retries", conflicts: 1},
		{name: "sandbox patch conflict retries", conflicts: 1},
		{name: "existing token", mutate: func(_ *api.SandboxTemplate, b *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			b.Annotations[api.AnnotationRuntimeAccessToken] = "existing-test-token"
		}},
		{name: "wrong version UID", mutate: func(_ *api.SandboxTemplate, _ *api.Sandbox, _ *corev1.Pod, b *infra.TemplateBuild) {
			b.UID = "replacement"
		}, code: managererrors.ErrorConflict},
		{name: "wrong template name", mutate: func(_ *api.SandboxTemplate, _ *api.Sandbox, _ *corev1.Pod, b *infra.TemplateBuild) { b.Name = "other" }, code: managererrors.ErrorNotFound},
		{name: "wrong sandbox owner", mutate: func(_ *api.SandboxTemplate, b *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			b.OwnerReferences[0].UID = "replacement"
		}, code: managererrors.ErrorConflict},
		{name: "wrong pod owner", mutate: func(_ *api.SandboxTemplate, _ *api.Sandbox, p *corev1.Pod, _ *infra.TemplateBuild) {
			p.OwnerReferences[0].UID = "replacement"
		}, code: managererrors.ErrorConflict},
		{name: "replacement pod before probe", mutate: func(v *api.SandboxTemplate, _ *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			v.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"podUID":"old-pod"}`
		}, code: managererrors.ErrorConflict},
		{name: "replacement sandbox before probe", mutate: func(v *api.SandboxTemplate, _ *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			v.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"sandboxUID":"old-sandbox"}`
		}, code: managererrors.ErrorConflict},
		{name: "submitted", mutate: func(v *api.SandboxTemplate, _ *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			v.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
		}, code: managererrors.ErrorConflict},
		{name: "deleting version", mutate: func(v *api.SandboxTemplate, _ *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			now := metav1.Now()
			v.DeletionTimestamp, v.Finalizers = &now, []string{"keep"}
		}, code: managererrors.ErrorNotFound},
		{name: "deleting sandbox", mutate: func(_ *api.SandboxTemplate, b *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			now := metav1.Now()
			b.DeletionTimestamp, b.Finalizers = &now, []string{"keep"}
		}, code: managererrors.ErrorConflict},
		{name: "deleting pod", mutate: func(_ *api.SandboxTemplate, _ *api.Sandbox, p *corev1.Pod, _ *infra.TemplateBuild) {
			now := metav1.Now()
			p.DeletionTimestamp, p.Finalizers = &now, []string{"keep"}
		}, code: managererrors.ErrorConflict},
		{name: "failed pod", mutate: func(_ *api.SandboxTemplate, _ *api.Sandbox, p *corev1.Pod, _ *infra.TemplateBuild) {
			p.Status.Phase = corev1.PodFailed
		}, code: managererrors.ErrorConflict},
		{name: "succeeded pod", mutate: func(_ *api.SandboxTemplate, _ *api.Sandbox, p *corev1.Pod, _ *infra.TemplateBuild) {
			p.Status.Phase = corev1.PodSucceeded
		}, code: managererrors.ErrorConflict},
		{name: "runtime rejects token", runtimeStatus: http.StatusUnauthorized, code: managererrors.ErrorUnavailable},
		{name: "runtime server failure", runtimeStatus: http.StatusServiceUnavailable, code: managererrors.ErrorUnavailable},
		{name: "TLS requires bundle", mutate: func(_ *api.SandboxTemplate, b *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			b.Annotations[api.AnnotationRuntimeTLSPort] = "49984"
		}, code: managererrors.ErrorUnavailable},
		{name: "invalid TLS stamp", mutate: func(_ *api.SandboxTemplate, b *api.Sandbox, _ *corev1.Pod, _ *infra.TemplateBuild) {
			b.Annotations[api.AnnotationRuntimeTLSPort] = "70000"
		}, code: managererrors.ErrorUnavailable},
		{name: "post init pod replacement", afterInit: "pod", code: managererrors.ErrorConflict},
		{name: "post init pod owner changed", afterInit: "pod-owner", code: managererrors.ErrorConflict},
		{name: "post init sandbox replacement", afterInit: "sandbox", code: managererrors.ErrorConflict},
		{name: "post init submission", afterInit: "submit", code: managererrors.ErrorConflict},
		{name: "post init supersession", afterInit: "supersede", code: managererrors.ErrorConflict},
		{name: "newer reservation during init", afterInit: "newer", code: managererrors.ErrorConflict},
		{name: "same-second reservation during init", afterInit: "same-second", code: managererrors.ErrorConflict},
		{name: "stale token", afterInit: "token", code: managererrors.ErrorUnavailable},
		{name: "post init version replacement", afterInit: "version", code: managererrors.ErrorConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v, box, pod := uploadTestObjects()
			build := templateBuildFromVersion(v)
			if tt.mutate != nil {
				tt.mutate(v, box, pod, &build)
			}
			var mu sync.Mutex
			var requests []runtimeconfig.InitRuntimeOptions
			var handlerErr error
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var opts runtimeconfig.InitRuntimeOptions
				err := json.NewDecoder(r.Body).Decode(&opts)
				if r.Method != http.MethodPost || r.URL.Path != "/init" {
					err = errors.New("unexpected runtime endpoint")
				}
				mu.Lock()
				requests = append(requests, opts)
				if err != nil {
					handlerErr = err
				}
				mu.Unlock()
				if tt.afterInit != "" {
					key := client.ObjectKeyFromObject(box)
					switch tt.afterInit {
					case "pod":
						current := &corev1.Pod{}
						err = c.Get(r.Context(), key, current)
						if err == nil {
							err = c.Delete(r.Context(), current)
						}
						if err == nil {
							replacement := pod.DeepCopy()
							replacement.UID = "replacement-pod"
							replacement.ResourceVersion = ""
							err = c.Create(r.Context(), replacement)
						}
					case "pod-owner":
						current := &corev1.Pod{}
						err = c.Get(r.Context(), key, current)
						if err == nil {
							current.OwnerReferences[0].UID = "replacement-owner"
							err = c.Update(r.Context(), current)
						}
					case "newer", "same-second":
						created := v.CreationTimestamp.Unix()
						if tt.afterInit == "newer" {
							created++
						}
						err = c.Create(r.Context(), draftSibling("st-other-reservation", created, nil))
					case "sandbox", "token":
						current := &api.Sandbox{}
						err = c.Get(r.Context(), key, current)
						if err == nil {
							if tt.afterInit == "token" {
								current.Annotations[api.AnnotationRuntimeAccessToken] = "other-test-token"
							} else {
								current.UID = "replacement-sandbox"
							}
							err = c.Update(r.Context(), current)
						}
					default:
						current := &api.SandboxTemplate{}
						err = c.Get(r.Context(), key, current)
						if err == nil {
							switch tt.afterInit {
							case "submit":
								current.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
							case "supersede":
								current.Status.Phase = api.SandboxTemplatePhaseFailed
								current.Status.ObservedGeneration = current.Generation
							case "version":
								current.UID = "replacement-version"
							}
							if tt.afterInit == "supersede" {
								err = c.Status().Update(r.Context(), current)
							} else {
								err = c.Update(r.Context(), current)
							}
						}
					}
					mu.Lock()
					if err != nil {
						handlerErr = err
					}
					mu.Unlock()
				}
				status := tt.runtimeStatus
				if status == 0 {
					status = http.StatusNoContent
				}
				w.WriteHeader(status)
			}))
			defer server.Close()
			box.Annotations[api.AnnotationRuntimeURL] = server.URL
			createUploadTestObjects(t, c, v, box, pod)
			patches := 0
			if tt.conflicts > 0 {
				i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if tt.name == "sandbox patch conflict retries" {
							if _, ok := obj.(*api.Sandbox); !ok {
								return c.Patch(ctx, obj, patch, opts...)
							}
						}
						patches++
						if patches <= tt.conflicts {
							return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, obj.GetName(), errors.New("concurrent patch"))
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			result, err := i.initializeBuildUpload(ctx, build, "new-test-token")
			mu.Lock()
			saved := append([]runtimeconfig.InitRuntimeOptions(nil), requests...)
			runtimeErr := handlerErr
			mu.Unlock()
			require.NoError(t, runtimeErr)
			if tt.code != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.Nil(t, result)
				if tt.name == "failed pod" || tt.name == "succeeded pod" {
					assert.Empty(t, saved, "terminal Pods must be rejected before runtime initialization")
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
					assert.JSONEq(t, `{"containerID":"original-container"}`, v.Annotations[sandboxtemplate.ExecutionIdentityAnnotation], "terminal Pods must not bind an execution identity")
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, saved, 1)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			token := utils.GetAccessToken(box)
			assert.NotEmpty(t, token)
			assert.True(t, saved[0].AccessToken == token, "runtime body must carry the persisted token")
			assert.False(t, saved[0].ReInit)
			assert.NotContains(t, box.Labels, api.LabelSandboxIsClaimed)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			identity, err := parseUploadIdentity(v)
			require.NoError(t, err)
			assert.Equal(t, "original-container", identity["containerID"])
			assert.Equal(t, string(box.UID), identity["sandboxUID"])
			assert.Equal(t, string(pod.UID), identity["podUID"])
			var init runtimeconfig.InitRuntimeOptions
			require.NoError(t, json.Unmarshal([]byte(box.Annotations[api.AnnotationInitRuntimeRequest]), &init))
			assert.True(t, init.AccessToken == token, "init annotation must carry the persisted token")
			route, err := result.GetRoute(ctx)
			require.NoError(t, err)
			assert.True(t, route.AccessToken == token, "route must carry the persisted token")
			assert.Equal(t, box.UID, route.UID)
			if tt.conflicts > 0 {
				assert.Greater(t, patches, tt.conflicts)
			}
		})
	}
}

func TestTemplateUploadIdentityJSON(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		invalid   bool
	}{
		{"absent", "", false}, {"empty object", `{}`, false}, {"complete", `{"sandboxUID":"s","podUID":"p","containerID":"c"}`, false},
		{"null", `null`, true}, {"array", `[]`, true}, {"number", `42`, true}, {"string", `"identity"`, true},
		{"malformed", `{`, true}, {"non string identity", `{"podUID":42}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := readyBuildVersion()
			v.Annotations = map[string]string{sandboxtemplate.ExecutionIdentityAnnotation: tt.raw}
			identity, err := parseUploadIdentity(v)
			if tt.invalid {
				assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
				assert.Nil(t, identity)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, identity)
			}
		})
	}
}

func TestTemplateUploadCancellationAndFence(t *testing.T) {
	for _, tt := range []struct {
		name                           string
		pending, canceled, fence       bool
		refresh, replacedPod           bool
		missingSandbox, missingVersion bool
		recordedIdentity               bool
		code                           managererrors.ErrorCode
	}{
		{name: "canceled", canceled: true, code: managererrors.ErrorUnavailable},
		{name: "pending deadline", pending: true, code: managererrors.ErrorUnavailable},
		{name: "unmaterialized sandbox deadline", missingSandbox: true, code: managererrors.ErrorUnavailable},
		{name: "recorded sandbox missing", missingSandbox: true, recordedIdentity: true, code: managererrors.ErrorConflict},
		{name: "version removed", missingVersion: true, code: managererrors.ErrorNotFound},
		{name: "final fence conflict", fence: true, code: managererrors.ErrorConflict},
		{name: "use latest draft revision for final fence", refresh: true},
		{name: "reject a changed Pod at final fence", refresh: true, replacedPod: true, code: managererrors.ErrorConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v, box, pod := uploadTestObjects()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			defer server.Close()
			box.Annotations[api.AnnotationRuntimeURL] = server.URL
			if tt.pending {
				box.Status.Conditions = nil
			}
			if tt.recordedIdentity {
				v.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"sandboxUID":"original-sandbox","podUID":"original-pod"}`
			}
			createUploadTestObjects(t, c, v, box, pod)
			if tt.missingSandbox {
				require.NoError(t, c.Delete(t.Context(), box))
			}
			if tt.missingVersion {
				require.NoError(t, c.Delete(t.Context(), v))
			}
			if tt.refresh {
				i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*api.SandboxTemplateList); ok {
							current := &api.SandboxTemplate{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(v), current); err != nil {
								return err
							}
							current.Annotations["revision"] = "new"
							if tt.replacedPod {
								current.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"sandboxUID":"original-sandbox","podUID":"replacement"}`
							}
							if err := c.Update(ctx, current); err != nil {
								return err
							}
						}
						return c.List(ctx, list, opts...)
					},
				})}
			}
			if tt.fence {
				i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						data, err := patch.Data(obj)
						if err != nil {
							return err
						}
						if _, ok := obj.(*api.SandboxTemplate); ok {
							var fields map[string]any
							if err := json.Unmarshal(data, &fields); err != nil {
								return err
							}
							metadata, _ := fields["metadata"].(map[string]any)
							if len(metadata) == 1 && metadata["resourceVersion"] != nil {
								return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, errors.New("concurrent submission"))
							}
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})}
			}
			timeout := 150 * time.Millisecond
			if tt.missingVersion {
				timeout = 2 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			if tt.canceled {
				cancel()
			}
			_, err := i.initializeBuildUpload(ctx, templateBuildFromVersion(v), "test-token")
			if tt.code == "" {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			if tt.code == managererrors.ErrorUnavailable {
				require.Error(t, ctx.Err())
				assert.ErrorIs(t, err, ctx.Err())
			}
		})
	}
}

func TestTemplateUploadConcurrentProbes(t *testing.T) {
	i, c := NewTestInfra(t)
	v, box, pod := uploadTestObjects()
	var mu sync.Mutex
	var tokens []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var opts runtimeconfig.InitRuntimeOptions
		if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		tokens = append(tokens, opts.AccessToken)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	box.Annotations[api.AnnotationRuntimeURL] = server.URL
	createUploadTestObjects(t, c, v, box, pod)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := make(chan struct{})
	errs := make(chan error, 2)
	build := templateBuildFromVersion(v)
	for _, token := range []string{"first-test-token", "second-test-token"} {
		go func() {
			<-start
			_, err := i.initializeBuildUpload(ctx, build, token)
			errs <- err
		}()
	}
	close(start)
	for range 2 {
		assert.NoError(t, <-errs)
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	mu.Lock()
	saved := append([]string(nil), tokens...)
	mu.Unlock()
	require.Len(t, saved, 2)
	assert.True(t, saved[0] == saved[1] && saved[0] == utils.GetAccessToken(box), "concurrent probes must converge on one persisted token")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	identity, err := parseUploadIdentity(v)
	require.NoError(t, err)
	assert.Equal(t, string(box.UID), identity["sandboxUID"])
	assert.Equal(t, string(pod.UID), identity["podUID"])
}

func TestTemplateUploadRuntimeTLS(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{runtime.RuntimeServerSNI},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, publicKey, privateKey)
	require.NoError(t, err)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	for _, stamped := range []bool{true, false} {
		t.Run(strconv.FormatBool(stamped), func(t *testing.T) {
			i, c := NewTestInfra(t)
			v, box, pod := uploadTestObjects()
			var mu sync.Mutex
			var gotTLS bool
			var gotServerName string
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotTLS = r.TLS != nil
				if r.TLS != nil {
					gotServerName = r.TLS.ServerName
				}
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			})
			var server *httptest.Server
			if stamped {
				server = httptest.NewUnstartedServer(handler)
				server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: privateKey}}}
				server.StartTLS()
			} else {
				server = httptest.NewServer(handler)
			}
			defer server.Close()
			i.RuntimeTLSBundle = &runtime.TLSBundle{CABundle: ca}
			box.Annotations[api.AnnotationRuntimeURL] = server.URL
			if stamped {
				ip, port, err := net.SplitHostPort(server.Listener.Addr().String())
				require.NoError(t, err)
				box.Status.PodInfo.PodIP = ip
				box.Annotations[api.AnnotationRuntimeTLSPort] = port
				// A TLS stamp must override even a stale plaintext runtime URL.
				box.Annotations[api.AnnotationRuntimeURL] = "http://unreachable.invalid"
			}
			createUploadTestObjects(t, c, v, box, pod)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := i.initializeBuildUpload(ctx, templateBuildFromVersion(v), "tls-test-token")
			require.NoError(t, err)
			mu.Lock()
			tlsObserved, name := gotTLS, gotServerName
			mu.Unlock()
			assert.Equal(t, stamped, tlsObserved, "a bundle alone must not upgrade an unstamped sandbox")
			if stamped {
				assert.Equal(t, runtime.RuntimeServerSNI, name)
			}
		})
	}
}

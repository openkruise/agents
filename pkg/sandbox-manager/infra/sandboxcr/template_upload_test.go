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
	"cmp"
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
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
	testutils "github.com/openkruise/agents/test/utils"
)

func uploadTestObjects() (*api.SandboxTemplate, *api.Sandbox) {
	version := readyBuildVersion()
	version.Spec.Template.Spec.Containers[0].Image = ""
	version.Status = api.SandboxTemplateStatus{}
	version.Annotations = map[string]string{sandboxtemplate.ExecutionIdentityAnnotation: `{"containerID":"original-container"}`}
	box := createTestSandbox(version.Name, "", api.SandboxRunning, true)
	delete(box.Labels, api.LabelSandboxIsClaimed)
	box.UID = "original-sandbox"
	box.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(version, api.SandboxTemplateControllerKind)}
	box.Status.PodInfo = api.PodInfo{PodIP: "127.0.0.1", PodUID: "original-pod"}
	return version, box
}

func createUploadTestObjects(t *testing.T, c client.Client, version *api.SandboxTemplate, box *api.Sandbox) {
	t.Helper()
	for _, obj := range []client.Object{version, box} {
		// Create clears deletionTimestamp. Delete with a finalizer to enter termination.
		deleting := obj.GetDeletionTimestamp() != nil
		require.NoError(t, c.Create(t.Context(), obj))
		if obj != version {
			require.NoError(t, c.Status().Update(t.Context(), obj))
		}
		if deleting {
			require.NoError(t, c.Delete(t.Context(), obj))
		}
	}
}

func TestSelectTemplateUploadDraft(t *testing.T) {
	draft := draftVersion("draft", 100)
	submitted := draftVersion("submitted", 200)
	submitted.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
	deleting := draftVersion("deleting", 200)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	failed := draftVersion("failed", 200)
	failed.Status.Phase = api.SandboxTemplatePhaseFailed
	for _, tt := range []struct {
		name, message       string
		retryAfterCacheSync bool
		versions            []api.SandboxTemplate
	}{
		{name: "submitted with draft status", retryAfterCacheSync: true, message: "no active upload Draft", versions: []api.SandboxTemplate{*draft, *submitted}},
		{name: "latest deleting", message: "no active upload Draft", versions: []api.SandboxTemplate{*deleting, *draft}},
		{name: "failed", message: "no active upload Draft", versions: []api.SandboxTemplate{*draft, *failed}},
		{name: "same-second drafts", message: "multiple active Drafts", versions: []api.SandboxTemplate{*draft, *draftVersion("other", 100)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			selected, retryAfterCacheSync, err := selectTemplateUploadDraft(tt.versions, "app")
			assert.Equal(t, tt.retryAfterCacheSync, retryAfterCacheSync)
			assert.Nil(t, selected)
			require.ErrorContains(t, err, tt.message)
			assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
		})
	}
}

func TestTemplateUploadAfterReadyBuild(t *testing.T) {
	i, c := NewTestInfra(t)
	draft, box := uploadTestObjects()
	previous := readyBuildVersion()
	previous.Name, previous.UID = "previous", "previous-uid"
	previous.CreationTimestamp.Time = draft.CreationTimestamp.Add(-time.Minute)
	createBuildObject(t, c, previous)

	_, err := i.PrepareBuildSandboxForUpload(t.Context(), previous.Namespace, "app", "test-token")
	require.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))

	box.Annotations[api.AnnotationRuntimeURL], _ = testutils.NewInitRecorder(t, nil)
	createUploadTestObjects(t, c, draft, box)
	first := true
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if first {
			first = false
			list.(*api.SandboxTemplateList).Items = []api.SandboxTemplate{*previous}
			return nil
		}
		return c.List(ctx, list, opts...)
	}})
	route, err := i.PrepareBuildSandboxForUpload(t.Context(), draft.Namespace, "app", "test-token")
	require.NoError(t, err)
	require.Equal(t, draft.Name, route.Name)
}

func TestTemplateUploadWithStaleCache(t *testing.T) {
	i, c := NewTestInfra(t)
	draft, box := uploadTestObjects()
	box.Annotations[api.AnnotationRuntimeURL], _ = testutils.NewInitRecorder(t, nil)
	createUploadTestObjects(t, c, draft, box)

	// Both writes succeed, but the informer still returns the pre-patch objects.
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			list.(*api.SandboxTemplateList).Items = []api.SandboxTemplate{*draft}
			return nil
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if worker, ok := obj.(*api.Sandbox); ok {
				box.DeepCopyInto(worker)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	route, err := i.PrepareBuildSandboxForUpload(t.Context(), draft.Namespace, "app", "test-token")
	require.NoError(t, err)
	var saved api.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), &saved))
	require.NotEqual(t, box.ResourceVersion, saved.ResourceVersion)
	assert.Equal(t, saved.ResourceVersion, route.ResourceVersion)
	assert.True(t, route.AccessToken != "" && route.AccessToken == sandboxobservation.AccessToken(&saved))
}

func TestTemplateUploadInitialize(t *testing.T) {
	type probe struct {
		version *api.SandboxTemplate
		box     *api.Sandbox
		draft   *api.SandboxTemplate
	}
	deleting := func(obj client.Object) {
		now := metav1.Now()
		obj.SetDeletionTimestamp(&now)
		obj.SetFinalizers([]string{"keep"})
	}
	for _, tt := range []struct {
		name            string
		conflicts       int
		sandboxConflict bool
		runtimeStatus   int
		mutate          func(probe)
		code            managererrors.ErrorCode
	}{
		{name: "golden"},
		{name: "patch conflict retries", conflicts: 1},
		{name: "sandbox patch conflict retries", conflicts: 1, sandboxConflict: true},
		{name: "existing token", mutate: func(p probe) { p.box.Annotations[api.AnnotationRuntimeAccessToken] = "existing-test-token" }},
		{name: "wrong version UID", mutate: func(p probe) { p.draft.UID = "replacement" }, code: managererrors.ErrorConflict},
		{name: "wrong template name", mutate: func(p probe) { p.draft.Labels[api.LabelTemplateName] = "other" }, code: managererrors.ErrorNotFound},
		{name: "wrong sandbox owner", mutate: func(p probe) { p.box.OwnerReferences[0].UID = "replacement" }, code: managererrors.ErrorConflict},
		{name: "replacement pod before probe", mutate: func(p probe) {
			p.version.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"podUID":"old-pod"}`
		}, code: managererrors.ErrorConflict},
		{name: "replacement sandbox before probe", mutate: func(p probe) {
			p.version.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"sandboxUID":"old-sandbox"}`
		}, code: managererrors.ErrorConflict},
		{name: "submitted", mutate: func(p probe) { p.version.Spec.Template.Spec.Containers[0].Image = "busybox:1.37" }, code: managererrors.ErrorConflict},
		{name: "deleting version", mutate: func(p probe) { deleting(p.version) }, code: managererrors.ErrorNotFound},
		{name: "deleting sandbox", mutate: func(p probe) { deleting(p.box) }, code: managererrors.ErrorConflict},
		{name: "runtime rejects token", runtimeStatus: http.StatusUnauthorized, code: managererrors.ErrorUnavailable},
		{name: "runtime server failure", runtimeStatus: http.StatusServiceUnavailable, code: managererrors.ErrorUnavailable},
		{name: "TLS requires bundle", mutate: func(p probe) { p.box.Annotations[api.AnnotationRuntimeTLSPort] = "49984" }, code: managererrors.ErrorUnavailable},
		{name: "invalid TLS stamp", mutate: func(p probe) { p.box.Annotations[api.AnnotationRuntimeTLSPort] = "70000" }, code: managererrors.ErrorUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v, box := uploadTestObjects()
			draft := v.DeepCopy()
			if tt.mutate != nil {
				tt.mutate(probe{v, box, draft})
			}
			runtimeURL, initRequests := testutils.NewInitRecorder(t, func(context.Context) int {
				return cmp.Or(tt.runtimeStatus, http.StatusNoContent)
			})
			box.Annotations[api.AnnotationRuntimeURL] = runtimeURL
			createUploadTestObjects(t, c, v, box)
			patches := 0
			if tt.conflicts > 0 {
				i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, sandbox := obj.(*api.Sandbox); tt.sandboxConflict && !sandbox {
							return c.Patch(ctx, obj, patch, opts...)
						}
						patches++
						if patches <= tt.conflicts {
							return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, obj.GetName(), errors.New("concurrent patch"))
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			route, err := i.initializeBuildUpload(ctx, draft, "new-test-token")
			requests := initRequests()
			if tt.code != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.Nil(t, route)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, route)
			require.Equal(t, 1, len(requests))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			token := sandboxobservation.AccessToken(box)
			assert.NotEmpty(t, token)
			assert.True(t, requests[0].AccessToken == token, "runtime body must carry the persisted token")
			assert.False(t, requests[0].ReInit)
			assert.NotContains(t, box.Labels, api.LabelSandboxIsClaimed)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			identity, err := parseUploadIdentity(v)
			require.NoError(t, err)
			assert.Equal(t, "original-container", identity["containerID"])
			assert.Equal(t, string(box.UID), identity["sandboxUID"])
			assert.Equal(t, string(box.Status.PodInfo.PodUID), identity["podUID"])
			var init runtimeconfig.InitRuntimeOptions
			require.NoError(t, json.Unmarshal([]byte(box.Annotations[api.AnnotationInitRuntimeRequest]), &init))
			assert.True(t, init.AccessToken == token, "init annotation must carry the persisted token")
			assert.True(t, route.AccessToken == token, "route must carry the persisted token")
			assert.Equal(t, box.UID, route.UID)
			if tt.conflicts > 0 {
				assert.Greater(t, patches, tt.conflicts)
			}
		})
	}
}

func TestTemplateUploadChangesDuringInit(t *testing.T) {
	type worker struct {
		ctx    context.Context
		client client.Client
		draft  *api.SandboxTemplate
		box    *api.Sandbox
	}
	reserve := func(secondsAfter int64, image string) func(worker) error {
		return func(w worker) error {
			sibling := draftVersion("st-other-reservation", w.draft.CreationTimestamp.Unix()+secondsAfter)
			sibling.Spec.Template.Spec.Containers[0].Image = image
			return w.client.Create(w.ctx, sibling)
		}
	}
	for _, tt := range []struct {
		name   string
		change func(worker) error
		code   managererrors.ErrorCode
	}{
		{"replace Pod in Sandbox status", func(w worker) error {
			w.box.Status.PodInfo.PodUID = "replacement-pod"
			return w.client.Status().Update(w.ctx, w.box)
		}, managererrors.ErrorConflict},
		{"replace Sandbox", func(w worker) error {
			w.box.UID = "replacement-sandbox"
			return w.client.Update(w.ctx, w.box)
		}, managererrors.ErrorConflict},
		{"change runtime token", func(w worker) error {
			w.box.Annotations[api.AnnotationRuntimeAccessToken] = "other-test-token"
			return w.client.Update(w.ctx, w.box)
		}, managererrors.ErrorUnavailable},
		{"worker marked as SessionService member", func(w worker) error {
			w.box.Labels = map[string]string{sessionbinding.SessionServiceUIDLabel: "session"}
			return w.client.Update(w.ctx, w.box)
		}, managererrors.ErrorConflict},
		{"clear runtime token", func(w worker) error {
			delete(w.box.Annotations, api.AnnotationRuntimeAccessToken)
			return w.client.Update(w.ctx, w.box)
		}, managererrors.ErrorUnavailable},
		{"delete Draft", func(w worker) error { return w.client.Delete(w.ctx, w.draft) }, managererrors.ErrorNotFound},
		{"submit Draft", func(w worker) error {
			w.draft.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
			return w.client.Update(w.ctx, w.draft)
		}, managererrors.ErrorConflict},
		{"fail Draft", func(w worker) error {
			w.draft.Status.Phase = api.SandboxTemplatePhaseFailed
			w.draft.Status.ObservedGeneration = w.draft.Generation
			return w.client.Status().Update(w.ctx, w.draft)
		}, managererrors.ErrorConflict},
		{"replace Version", func(w worker) error {
			w.draft.UID = "replacement-version"
			return w.client.Update(w.ctx, w.draft)
		}, managererrors.ErrorConflict},
		{"reserve newer Draft", reserve(1, ""), managererrors.ErrorConflict},
		{"reserve newer submitted Build", reserve(1, "busybox:1.37"), managererrors.ErrorConflict},
		{"reserve Draft at same timestamp", reserve(0, ""), managererrors.ErrorConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v, box := uploadTestObjects()
			runtimeURL, requests := testutils.NewInitRecorder(t, func(ctx context.Context) int {
				// Load the objects after the upload identity and token have been persisted.
				w := worker{ctx: ctx, client: c, draft: v.DeepCopy(), box: box.DeepCopy()}
				for _, obj := range []client.Object{w.draft, w.box} {
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !assert.NoError(t, err) {
						return http.StatusInternalServerError
					}
				}
				if !assert.NoError(t, tt.change(w)) {
					return http.StatusInternalServerError
				}
				return http.StatusNoContent
			})
			box.Annotations[api.AnnotationRuntimeURL] = runtimeURL
			createUploadTestObjects(t, c, v, box)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			result, err := i.initializeBuildUpload(ctx, v, "new-test-token")
			require.Len(t, requests(), 1)
			require.Equal(t, tt.code, managererrors.GetErrCode(err))
			require.Nil(t, result)
		})
	}
}

func TestTemplateUploadIdentityJSON(t *testing.T) {
	v := readyBuildVersion()
	for _, raw := range []string{"", `{}`, `{"sandboxUID":"s","podUID":"p","containerID":"c"}`} {
		v.Annotations = map[string]string{sandboxtemplate.ExecutionIdentityAnnotation: raw}
		identity, err := parseUploadIdentity(v)
		require.NoError(t, err, raw)
		assert.NotNil(t, identity, raw)
	}
	for _, raw := range []string{`null`, `[]`, `42`, `"identity"`, `{`, `{"podUID":42}`} {
		v.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = raw
		identity, err := parseUploadIdentity(v)
		assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err), raw)
		assert.Nil(t, identity, raw)
	}
}

func TestTemplateUploadCancellationAndIdentity(t *testing.T) {
	for _, tt := range []struct {
		name                           string
		pending                        string
		canceled, replacedPod          bool
		missingSandbox, missingVersion bool
		recordedIdentity               bool
		diagnosticErr                  error
		code                           managererrors.ErrorCode
	}{
		{name: "canceled", canceled: true, code: managererrors.ErrorUnavailable},
		{name: "pending deadline", pending: "ImagePullBackOff", code: managererrors.ErrorUnavailable},
		{name: "diagnostic lookup fails after timeout", missingSandbox: true, diagnosticErr: errors.New("cache read failed"), code: managererrors.ErrorUnavailable},
		{name: "unscheduled deadline", pending: "Unschedulable", code: managererrors.ErrorUnavailable},
		{name: "unmaterialized sandbox deadline", missingSandbox: true, code: managererrors.ErrorUnavailable},
		{name: "recorded sandbox missing", missingSandbox: true, recordedIdentity: true, code: managererrors.ErrorConflict},
		{name: "version removed", missingVersion: true, code: managererrors.ErrorNotFound},
		{name: "changed Pod in final Draft lookup", replacedPod: true, code: managererrors.ErrorConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v, box := uploadTestObjects()
			runtimeURL, _ := testutils.NewInitRecorder(t, nil)
			box.Annotations[api.AnnotationRuntimeURL] = runtimeURL
			if tt.pending != "" {
				box.Status.Conditions = nil
				box.Status.PodInfo = api.PodInfo{Name: "bound-pod"}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
					Name: box.Status.PodInfo.Name, Namespace: box.Namespace,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, api.GroupVersion.WithKind("Sandbox"))},
				}}
				pod.Status.Phase = corev1.PodPending
				if tt.pending == "Unschedulable" {
					pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: tt.pending}}
				} else {
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: tt.pending, Message: "private registry detail"}},
					}}
				}
				require.NoError(t, c.Create(t.Context(), pod))
				require.NoError(t, c.Status().Update(t.Context(), pod))
			}
			if tt.recordedIdentity {
				v.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"sandboxUID":"original-sandbox","podUID":"original-pod"}`
			}
			createUploadTestObjects(t, c, v, box)
			if tt.missingSandbox {
				require.NoError(t, c.Delete(t.Context(), box))
			}
			if tt.missingVersion {
				require.NoError(t, c.Delete(t.Context(), v))
				reads := 0
				i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*api.SandboxTemplate); ok {
						reads++
					}
					return c.Get(ctx, key, obj, opts...)
				}})
				t.Cleanup(func() { assert.Equal(t, 1, reads, "an observed Draft must not wait for propagation again") })
			}
			if tt.replacedPod {
				i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						versions := list.(*api.SandboxTemplateList)
						require.Len(t, versions.Items, 1)
						versions.Items[0].Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = `{"sandboxUID":"original-sandbox","podUID":"replacement"}`
						return nil
					},
				})
			}
			timeout := 2 * time.Second
			if tt.code == managererrors.ErrorUnavailable {
				timeout = 150 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			if tt.diagnosticErr != nil {
				i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{Get: func(readCtx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if ctx.Err() != nil {
						return tt.diagnosticErr
					}
					return c.Get(readCtx, key, obj, opts...)
				}})
			}
			if tt.canceled {
				cancel()
			}
			_, err := i.initializeBuildUpload(ctx, v, "test-token")
			assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			if tt.code == managererrors.ErrorUnavailable {
				require.Error(t, ctx.Err())
				assert.ErrorIs(t, err, ctx.Err())
				if tt.pending != "" {
					assert.ErrorContains(t, err, "Pending")
					assert.ErrorContains(t, err, tt.pending)
					assert.NotContains(t, err.Error(), "private registry detail")
				}
				if tt.diagnosticErr != nil {
					assert.ErrorIs(t, err, tt.diagnosticErr)
				} else if tt.missingSandbox {
					assert.ErrorContains(t, err, "Sandbox not created")
				}
			}
		})
	}
}

func TestTemplateUploadWaitForWorker(t *testing.T) {
	for _, tt := range []struct {
		name             string
		failed           bool
		submitDuringWait bool
	}{
		{name: "ready sandbox without a Pod cache entry"},
		{name: "definitive startup failure", failed: true},
		{name: "Draft submitted during wait preserves timeout", submitDuringWait: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cache, c, err := cachetest.NewTestCacheWithSandboxStatusNotifications(t)
				require.NoError(t, err)
				v, box := uploadTestObjects()
				require.NoError(t, c.Create(t.Context(), v))
				s := &templateUploadSandbox{infra: &Infra{Cache: cache}, key: client.ObjectKeyFromObject(v), templateName: "app", buildUID: v.UID}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- s.waitForReadySandbox(ctx) }()
				synctest.Wait()
				require.Empty(t, done)
				if tt.submitDuringWait {
					v.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
					require.NoError(t, c.Update(ctx, v))
					err := <-done
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.ErrorContains(t, err, "Sandbox not created")
					return
				}
				require.NoError(t, c.Create(ctx, box))
				if tt.failed {
					box.Status.Conditions[0].Status = metav1.ConditionFalse
					box.Status.Conditions[0].Reason = api.SandboxReadyReasonStartContainerFailed
				}
				require.NoError(t, c.Status().Update(ctx, box))
				synctest.Wait()
				require.Len(t, done, 1, "the Sandbox event should wake the upload immediately")
				if tt.failed {
					require.ErrorContains(t, <-done, api.SandboxReadyReasonStartContainerFailed)
				} else {
					require.NoError(t, <-done)
					require.Equal(t, box.Status.PodInfo.PodUID, s.podUID)
				}
			})
		})
	}
}

func TestTemplateUploadConcurrentProbes(t *testing.T) {
	i, c := NewTestInfra(t)
	v, box := uploadTestObjects()
	runtimeURL, requests := testutils.NewInitRecorder(t, nil)
	box.Annotations[api.AnnotationRuntimeURL] = runtimeURL
	createUploadTestObjects(t, c, v, box)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := make(chan struct{})
	errs := make(chan error, 2)
	draft := v.DeepCopy()
	for _, token := range []string{"first-test-token", "second-test-token"} {
		go func() {
			<-start
			_, err := i.initializeBuildUpload(ctx, draft, token)
			errs <- err
		}()
	}
	close(start)
	for range 2 {
		assert.NoError(t, <-errs)
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	saved := requests()
	require.Equal(t, 2, len(saved))
	assert.True(t, saved[0].AccessToken == saved[1].AccessToken && saved[0].AccessToken == sandboxobservation.AccessToken(box), "concurrent probes must converge on one persisted token")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	identity, err := parseUploadIdentity(v)
	require.NoError(t, err)
	assert.Equal(t, string(box.UID), identity["sandboxUID"])
	assert.Equal(t, string(box.Status.PodInfo.PodUID), identity["podUID"])

	// Once identity and token are bound, another probe requires only reads.
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return errors.New("a repeat upload probe must not patch the Build or Sandbox")
		},
	})
	_, err = i.initializeBuildUpload(ctx, draft, "unused-new-token")
	require.NoError(t, err)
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
			v, box := uploadTestObjects()
			var called atomic.Bool
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Store(true)
				assert.Equal(t, stamped, r.TLS != nil, "a bundle alone must not upgrade an unstamped sandbox")
				if stamped && r.TLS != nil {
					assert.Equal(t, runtime.RuntimeServerSNI, r.TLS.ServerName)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			if stamped {
				server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: privateKey}}}
				server.StartTLS()
			} else {
				server.Start()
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
			createUploadTestObjects(t, c, v, box)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := i.initializeBuildUpload(ctx, v, "tls-test-token")
			require.NoError(t, err)
			assert.True(t, called.Load(), "runtime must receive the initialization request")
		})
	}
}

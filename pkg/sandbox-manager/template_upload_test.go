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

package sandbox_manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func TestPrepareTemplateUpload(t *testing.T) {
	for _, tt := range []struct {
		name                          string
		submitted, failed, sameSecond bool
		initializing                  bool
		canceled                      bool
		code                          managererrors.ErrorCode
	}{
		{name: "newest same-name Draft owns the upload"},
		{name: "initializing Draft owns the upload", initializing: true},
		{name: "submitted", submitted: true, code: managererrors.ErrorConflict},
		{name: "failed", failed: true, code: managererrors.ErrorConflict},
		{name: "same-second drafts are ambiguous", sameSecond: true, code: managererrors.ErrorConflict},
		{name: "canceled", canceled: true, code: managererrors.ErrorUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			var mu sync.Mutex
			var initTokens []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var opts runtimeconfig.InitRuntimeOptions
				if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				initTokens = append(initTokens, opts.AccessToken)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			createBuild := func(id string, created int64) *api.Sandbox {
				v := &api.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: id, UID: types.UID(id + "-version"), Labels: map[string]string{api.LabelTemplateName: "app"}, Annotations: map[string]string{}}, Spec: api.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: sandboxtemplate.BuildContainerName}}}}}}
				v.CreationTimestamp = metav1.NewTime(time.Unix(created, 0))
				if tt.submitted {
					v.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
				}
				require.NoError(t, c.Create(t.Context(), v))
				if tt.failed || tt.initializing {
					v.Status.Phase = api.SandboxTemplatePhaseInitializing
					if tt.failed {
						v.Status.Phase = api.SandboxTemplatePhaseFailed
					}
					v.Status.ObservedGeneration = v.Generation
					require.NoError(t, c.Status().Update(t.Context(), v))
				}
				box := &api.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: id, UID: types.UID(id + "-sandbox"), OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, api.SandboxTemplateControllerKind)}, Annotations: map[string]string{api.AnnotationRuntimeURL: server.URL}}, Status: api.SandboxStatus{Phase: api.SandboxRunning, Conditions: []metav1.Condition{{Type: string(api.SandboxConditionReady), Status: metav1.ConditionTrue}}, PodInfo: api.PodInfo{PodIP: "127.0.0.1", PodUID: types.UID(id + "-pod")}}}
				require.NoError(t, c.Create(t.Context(), box))
				require.NoError(t, c.Status().Update(t.Context(), box))
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: id, UID: box.Status.PodInfo.PodUID, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, api.GroupVersion.WithKind("Sandbox"))}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
				require.NoError(t, c.Create(t.Context(), pod))
				return box
			}
			const firstID, secondID = "st-aaaaaaaaaaaaaaaaaaaa", "st-bbbbbbbbbbbbbbbbbbbb"
			firstBox := createBuild(firstID, 100)
			if tt.sameSecond {
				createBuild(secondID, 100)
			}
			if tt.code == "" {
				// The newer reservation of the same name in another namespace is not a candidate.
				require.NoError(t, c.Create(t.Context(), &api.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{
					Namespace: "other", Name: firstID, CreationTimestamp: metav1.NewTime(time.Unix(300, 0)),
					Labels: map[string]string{api.LabelTemplateName: "app"},
				}}))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if tt.canceled {
				cancel()
			}
			first, firstToken, err := m.PrepareTemplateUpload(ctx, "default", "app")
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.Empty(t, first)
				assert.Empty(t, firstToken)
				return
			}
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(firstBox), firstBox))
			token := utils.GetAccessToken(firstBox)
			require.NotEmpty(t, token)
			assert.True(t, firstToken == token, "probe must return the initialized token")
			assert.Equal(t, firstBox.Namespace+"--"+firstBox.Name, first)
			route, ok := m.proxy.LoadRoute(first)
			require.True(t, ok)
			assert.True(t, route.TemplateBuild)
			assert.True(t, route.AccessToken == token, "published route must use the initialized token")
			again, againToken, err := m.PrepareTemplateUpload(ctx, "default", "app")
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(firstBox), firstBox))
			assert.True(t, utils.GetAccessToken(firstBox) == token, "repeat probes must keep the original token")
			assert.Equal(t, first, again)
			assert.True(t, againToken == firstToken, "repeat probes must return the same token")
			secondBox := createBuild(secondID, 200)
			second, secondToken, err := m.PrepareTemplateUpload(ctx, "default", "app")
			require.NoError(t, err)
			assert.NotEqual(t, first, second)
			assert.Equal(t, secondBox.Namespace+"--"+secondBox.Name, second)
			assert.True(t, secondToken != "" && secondToken != firstToken, "a different Build must return its own token")
			mu.Lock()
			saved := append([]string(nil), initTokens...)
			mu.Unlock()
			require.Len(t, saved, 3)
			assert.True(t, saved[0] == saved[1], "repeat init requests must use the same token")
			assert.True(t, saved[0] != saved[2], "different builds must not share runtime tokens")
		})
	}
}

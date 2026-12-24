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

package filter

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/envoyproxy/envoy/contrib/golang/common/go/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agents "github.com/openkruise/agents/api/v1alpha1"
	controller "github.com/openkruise/agents/pkg/controller/sessionservice"
	"github.com/openkruise/agents/pkg/identity"
	serving "github.com/openkruise/agents/pkg/sandbox-gateway/sessionservice"
	"github.com/openkruise/agents/pkg/sandboxroute"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/sessionservice/kubernetes"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

func newTestSessionServiceFilter(cfg *Config) (*sessionServiceFilter, *mockFilterCallbackHandler) {
	callbacks := newMockFilterCallbackHandler()
	return &sessionServiceFilter{callbacks: callbacks, config: cfg, authority: "svc-49983-550e8400-e29b-41d4-a716-446655440000.example.com"}, callbacks
}

type servingResponseHeader struct{ mockRequestHeaderMap }

const serviceToken = "9e1cdf43-14c3-4ffe-bbcb-935e56f278fc"

func (h *servingResponseHeader) Status() (int, bool) { return 500, true }

func localSessionServiceFixture(t *testing.T, memberJWT bool, hooks interceptor.Funcs, sessionIDs ...string) *serving.Service {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, agents.AddToScheme(scheme))
	parent := &agents.SessionService{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "demo", UID: "550e8400-e29b-41d4-a716-446655440000"}, Spec: agents.SessionServiceSpec{Ports: []int32{8080, 49983}}}
	box := &agents.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "sandbox-a", UID: "sandbox-uid", Labels: map[string]string{sessionbinding.SessionServiceUIDLabel: "550e8400-e29b-41d4-a716-446655440000"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, agents.GroupVersion.WithKind("SessionService"))}}, Status: agents.SandboxStatus{Phase: agents.SandboxRunning, PodInfo: agents.PodInfo{PodIP: "::1"}, Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}}}
	parent.Annotations = map[string]string{sessionbinding.AccessTokenAnnotation: serviceToken}
	box.Annotations = map[string]string{agents.AnnotationRuntimeAccessToken: "runtime-secret"}
	if memberJWT {
		box.Annotations[identity.AnnotationEnableJwtAuth] = agents.True
	}
	records := sessionbinding.Bindings{}
	for _, id := range sessionIDs {
		records[id] = sessionbinding.Record{CreatedAt: "2026-11-10T00:00:00Z"}
	}
	var err error
	box.Annotations, err = sessionbinding.Encode(box.Annotations, records)
	require.NoError(t, err)
	c := fake.NewClientBuilder().WithScheme(scheme).WithIndex(&agents.SessionService{}, kubernetes.SessionServiceUIDIndex, func(obj client.Object) []string { return []string{string(obj.GetUID())} }).WithObjects(parent, box).WithInterceptorFuncs(hooks).Build()
	service := serving.NewService()
	require.NoError(t, service.Configure(kubernetes.NewStore(c, func() bool { return true })))
	return service
}

// repeatedSessionHeader models separate header lines, which a map cannot retain.
type repeatedSessionHeader struct{ api.RequestHeaderMap }

func (h repeatedSessionHeader) Range(fn func(string, string) bool) {
	h.RequestHeaderMap.Range(fn)
	fn(serving.SessionHeader, "Ab_9012345678901234567")
}

func TestSessionServiceAsyncRouteAndResponse(t *testing.T) {
	const known = "Ab_9012345678901234567"
	for _, tt := range []struct {
		name, supplied           string
		present, seed, duplicate bool
		cookies                  []string
		forceNew                 bool
		status                   int
		clearCookie, unavailable bool
		missingParent            bool
		memberJWT                bool
		notReady                 bool
		memberRead               string
		tokens                   []string
	}{
		{name: "missing TA on create", tokens: []string{}, status: 401},
		{name: "authenticate before invalid session", tokens: []string{}, present: true, supplied: "short", status: 401},
		{name: "authenticate before duplicate session", tokens: []string{}, present: true, supplied: known, duplicate: true, status: 401},
		{name: "empty TA on reuse", tokens: []string{""}, supplied: known, present: true, seed: true, status: 401},
		{name: "wrong TA on create", tokens: []string{"wrong"}, status: 401},
		{name: "another service TA with header", tokens: []string{"70cfff2d-0360-467f-9f3c-e9f88be4a922"}, supplied: known, present: true, seed: true, status: 401},
		{name: "missing TA with cookie", tokens: []string{}, cookies: []string{sessionCookieName + "=" + known}, seed: true, status: 401},
		{name: "repeated TA with cookie", tokens: []string{serviceToken, serviceToken}, cookies: []string{sessionCookieName + "=" + known}, seed: true, status: 401},
		{name: "merged TA on create", tokens: []string{serviceToken + "," + serviceToken}, status: 401},
		{name: "member missing token", supplied: known, present: true, seed: true, memberRead: "no token", status: 502},
		{name: "legacy envd token is not a service member token", supplied: known, present: true, seed: true, memberRead: "legacy token", status: 502},
		{name: "member reuses TA", supplied: known, present: true, seed: true, memberRead: "same token", status: 502},
		{name: "absent creates"},
		{name: "empty creates", present: true},
		{name: "known session on JWT member", supplied: known, present: true, seed: true, memberJWT: true},
		{name: "unknown", supplied: known, present: true, status: 404},
		{name: "short", supplied: "Ab_9", present: true, status: 400},
		{name: "whitespace", supplied: " " + known, present: true, status: 400},
		{name: "duplicate", supplied: known, present: true, duplicate: true, status: 400},
		{name: "unknown cookie clears", cookies: []string{"kruise-agent-session-id=" + known}, status: 404, clearCookie: true},
		{name: "unknown header preserves cookie", supplied: known, present: true, cookies: []string{"kruise-agent-session-id=" + known}, status: 404},
		{name: "missing parent preserves cookie", cookies: []string{"kruise-agent-session-id=" + known}, missingParent: true, status: 401},
		{name: "unavailable preserves cookie", cookies: []string{"kruise-agent-session-id=" + known}, unavailable: true, status: 503},
		{name: "bound not ready preserves cookie", cookies: []string{"kruise-agent-session-id=" + known}, seed: true, notReady: true, status: 502},
		{name: "new session has no healthy member", notReady: true, status: 502},
		{name: "missing runtime member preserves cookie", cookies: []string{"kruise-agent-session-id=" + known}, seed: true, memberRead: "missing", status: 502},
		{name: "replaced runtime member preserves cookie", cookies: []string{"kruise-agent-session-id=" + known}, seed: true, memberRead: "replaced", status: 502},
		{name: "runtime member read failure preserves cookie", cookies: []string{"kruise-agent-session-id=" + known}, seed: true, memberRead: "failed", status: 503},
		{name: "runtime credential changes after admission", supplied: known, present: true, seed: true, memberRead: "parent rotated", status: 503},
		{name: "runtime credential parent disappears", cookies: []string{"kruise-agent-session-id=" + known}, seed: true, memberRead: "parent missing", status: 404},
		{name: "runtime credential parent read fails", cookies: []string{"kruise-agent-session-id=" + known}, seed: true, memberRead: "parent failed", status: 503},
		{name: "runtime credential parent is replaced", cookies: []string{"kruise-agent-session-id=" + known}, seed: true, memberRead: "parent replaced", status: 404},
		{name: "JWT runtime member namespace changed", supplied: known, present: true, seed: true, memberJWT: true, memberRead: "wrong namespace", status: 502},
		{name: "JWT runtime member name changed", supplied: known, present: true, seed: true, memberJWT: true, memberRead: "wrong name", status: 502},
		{name: "JWT runtime member UID label changed", supplied: known, present: true, seed: true, memberJWT: true, memberRead: "wrong UID label", status: 502},
		{name: "JWT runtime member owner UID changed", supplied: known, present: true, seed: true, memberJWT: true, memberRead: "wrong owner UID", status: 502},
		{name: "cookie reused", cookies: []string{"kruise-agent-session-id=" + known}, seed: true},
		{name: "invalid cookie creates", cookies: []string{"kruise-agent-session-id=short"}},
		{name: "malformed cookie creates", cookies: []string{`kruise-agent-session-id="unterminated`}},
		{name: "header overrides cookie", supplied: known, present: true, seed: true, cookies: []string{"kruise-agent-session-id=Cd_9012345678901234567"}},
		{name: "empty header overrides cookie", present: true, seed: true, forceNew: true, cookies: []string{"kruise-agent-session-id=" + known}},
		{name: "invalid header overrides cookie", supplied: "short", present: true, cookies: []string{"kruise-agent-session-id=" + known}, status: 400},
		{name: "duplicate header with cookie", supplied: known, present: true, duplicate: true, cookies: []string{"kruise-agent-session-id=" + known}, status: 400},
		{name: "multiple cookie lines", cookies: []string{"theme=dark", "kruise-agent-session-id=" + known + "; other=value"}, seed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useTestRegistry(t).SetReady(true) // SessionService members need no public Sandbox route.
			cfg := DefaultConfig()
			cfg.EnableRuntimeMTLS = true
			cfg.EnableAuth = true
			cfg.EnableJWTAuth = tt.memberJWT
			cb := newMockFilterCallbackHandler()
			filterConfig := NewFilterConfig(cfg)
			patches := 0
			var persisted sessionbinding.Bindings
			hooks := interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				var current agents.Sandbox
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
					return err
				}
				var err error
				persisted, err = sessionbinding.Decode(current.Annotations)
				return err
			}}
			if tt.notReady {
				hooks.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := c.List(ctx, list, opts...); err != nil {
						return err
					}
					if members, ok := list.(*agents.SandboxList); ok {
						for i := range members.Items {
							members.Items[i].Status.Conditions = nil
						}
					}
					return nil
				}
			}
			if tt.memberRead != "" {
				parentReads := 0
				hooks.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if parent, ok := obj.(*agents.SessionService); ok {
						parentReads++
						if parentReads == 2 { // The first keyed read is the allocation snapshot.
							switch tt.memberRead {
							case "parent rotated":
								parent.Annotations[sessionbinding.AccessTokenAnnotation] = "70cfff2d-0360-467f-9f3c-e9f88be4a922"
							case "parent missing":
								return apierrors.NewNotFound(agents.GroupVersion.WithResource("sessionservices").GroupResource(), key.Name)
							case "parent failed":
								return fmt.Errorf("parent read failed")
							case "parent replaced":
								parent.UID = "replacement"
							}
						}
					}
					if box, ok := obj.(*agents.Sandbox); ok {
						switch tt.memberRead {
						case "no token":
							delete(box.Annotations, agents.AnnotationRuntimeAccessToken)
						case "legacy token":
							delete(box.Annotations, agents.AnnotationRuntimeAccessToken)
							box.Annotations[agents.AnnotationEnvdAccessToken] = "legacy-envd-token"
						case "same token":
							box.Annotations[agents.AnnotationRuntimeAccessToken] = serviceToken
						case "missing":
							return apierrors.NewNotFound(agents.GroupVersion.WithResource("sandboxes").GroupResource(), key.Name)
						case "replaced":
							box.UID = "other"
						case "wrong namespace":
							box.Namespace = "other"
						case "wrong name":
							box.Name = "other"
						case "wrong UID label":
							box.Labels[sessionbinding.SessionServiceUIDLabel] = "other"
						case "wrong owner UID":
							box.OwnerReferences[0].UID = "other"
						case "failed":
							return fmt.Errorf("member read failed")
						}
					}
					return nil
				}
			}
			var seed []string
			if tt.seed {
				seed = []string{known}
			}
			filterConfig.servingService = localSessionServiceFixture(t, tt.memberJWT, hooks, seed...)
			if tt.unavailable {
				filterConfig.servingService = serving.NewService()
			}
			filter := FilterFactory(filterConfig, cb)
			cb.decoderCallbacks.done = make(chan struct{}, 1)
			header := newHostHeader("svc-49983-550e8400-e29b-41d4-a716-446655440000.example.com")
			if tt.missingParent {
				header = newHostHeader("svc-49983-650e8400-e29b-41d4-a716-446655440000.example.com")
			}
			if tt.tokens == nil {
				header.Set(accessTokenHeader, serviceToken)
			}
			for _, token := range tt.tokens {
				header.Add(accessTokenHeader, token)
			}
			if tt.present {
				header.Set(serving.SessionHeader, tt.supplied)
			}
			for _, cookie := range tt.cookies {
				header.Add("cookie", cookie)
			}
			var request api.RequestHeaderMap = header
			if tt.duplicate {
				request = repeatedSessionHeader{header}
			}
			outcome := filter.DecodeHeaders(request, true)
			f := filter.(*routingFilter).StreamFilter.(*sessionServiceFilter)
			require.Equal(t, api.Running, outcome)
			select {
			case <-cb.decoderCallbacks.done:
			case <-time.After(3 * time.Second):
				t.Fatal("no async completion")
			}
			if tt.status != 0 {
				require.Equal(t, tt.status, cb.decoderCallbacks.replyStatusCode)
				require.False(t, cb.decoderCallbacks.continueCalled)
				require.Empty(t, cb.streamInfo.dynamicMetadata.data)
				require.NotContains(t, cb.decoderCallbacks.replyBody, serviceToken)
				require.Zero(t, patches)
				require.Empty(t, f.servingSession)
				require.Equal(t, []string{"no-store"}, cb.decoderCallbacks.replyHeaders["cache-control"])
				require.NotContains(t, cb.decoderCallbacks.replyHeaders, serving.SessionHeader)
				if tt.clearCookie {
					parsed := (&http.Response{Header: http.Header{"Set-Cookie": cb.decoderCallbacks.replyHeaders["set-cookie"]}}).Cookies()
					require.Len(t, parsed, 1)
					assert.Equal(t, sessionCookieName, parsed[0].Name)
					assert.Empty(t, parsed[0].Value)
					assert.Equal(t, "/", parsed[0].Path)
					assert.Empty(t, parsed[0].Domain)
					assert.Equal(t, -1, parsed[0].MaxAge)
				} else {
					require.NotContains(t, cb.decoderCallbacks.replyHeaders, "set-cookie")
				}
				response := &servingResponseHeader{*newMockRequestHeaderMap()}
				response.Set("set-cookie", "business=keep; Path=/")
				require.Equal(t, api.Continue, filter.EncodeHeaders(response, true))
				require.Equal(t, []string{"business=keep; Path=/"}, response.Values("set-cookie"))
				return
			}
			require.True(t, cb.decoderCallbacks.continueCalled)
			require.False(t, cb.decoderCallbacks.sendLocalReplyCalled)
			assert.Equal(t, "[::1]:49983", cb.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]["host"])
			assert.Equal(t, true, cb.streamInfo.dynamicMetadata.data[runtimeMTLSMetadataNamespace][runtimeMTLSMetadataKey])
			assert.Equal(t, 1, cb.clearRouteCalls)
			assert.Equal(t, []string{"runtime-secret"}, header.Values(accessTokenHeader))
			confirmed, _ := header.Get(serving.SessionHeader)
			require.True(t, sessionbinding.ValidSessionID(confirmed))
			if tt.seed && !tt.forceNew {
				assert.Equal(t, known, confirmed)
				assert.Zero(t, patches)
			} else {
				assert.Equal(t, 1, patches)
				assert.Contains(t, persisted, confirmed)
				if tt.forceNew {
					assert.NotEqual(t, known, confirmed)
				}
			}
			assert.Equal(t, confirmed, f.servingSession)
			response := &servingResponseHeader{*newMockRequestHeaderMap()}
			// An upstream 404 is not a missing Session and must retain affinity.
			response.Set(":status", "404")
			response.Set(serving.SessionHeader, "workload-value")
			response.Set("cache-control", "public, max-age=600")
			response.Set("set-cookie", "business=keep; Path=/")
			require.Equal(t, api.Continue, filter.EncodeHeaders(response, true))
			value, _ := response.Get(serving.SessionHeader)
			assert.Equal(t, confirmed, value)
			cacheControl, _ := response.Get("cache-control")
			assert.Equal(t, "no-store", cacheControl)
			require.Equal(t, []string{"business=keep; Path=/", "kruise-agent-session-id=" + confirmed + "; Path=/; HttpOnly; SameSite=Lax"}, response.Values("set-cookie"))
			parsed := (&http.Response{Header: http.Header{"Set-Cookie": response.Values("set-cookie")}}).Cookies()
			require.Len(t, parsed, 2)
			cookie := parsed[1]
			assert.Equal(t, confirmed, cookie.Value)
			assert.Equal(t, "/", cookie.Path)
			assert.True(t, cookie.HttpOnly)
			assert.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
			assert.False(t, cookie.Secure)
			assert.Empty(t, cookie.Domain)
			assert.Zero(t, cookie.MaxAge)
			assert.True(t, cookie.Expires.IsZero())
			assert.NotContains(t, response.GetAllHeaders(), DefaultTrafficAccessTokenHeader)
		})
	}
}

func TestSessionServiceAsyncDestroyCancels(t *testing.T) {
	activateTestRegistry(useTestRegistry(t))
	started := make(chan struct{})
	canceled := make(chan struct{})
	var once sync.Once
	service := localSessionServiceFixture(t, false, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*agents.SandboxList); ok {
			once.Do(func() { close(started) })
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		}
		return c.List(ctx, list, opts...)
	}})
	config := NewFilterConfig(DefaultConfig())
	config.servingService = service
	cb := newMockFilterCallbackHandler()
	filter := FilterFactory(config, cb)
	t.Cleanup(func() { filter.OnDestroy(api.Normal) })
	require.Equal(t, api.Running, filter.DecodeHeaders(newHostHeader("svc-8080-550e8400-e29b-41d4-a716-446655440000.example.com"), true))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("allocation did not start")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { filter.OnDestroy(api.Normal) })
	}
	wg.Wait()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("allocation did not stop")
	}
	assert.Empty(t, cb.streamInfo.dynamicMetadata.data)
	assert.False(t, cb.decoderCallbacks.continueCalled)
	assert.False(t, cb.decoderCallbacks.sendLocalReplyCalled)
}

func TestSessionServiceDestroyedBeforeMetadata(t *testing.T) {
	f, cb := newTestSessionServiceFilter(DefaultConfig())
	require.True(t, f.beginCompletion())
	f.OnDestroy(api.Normal)

	prepare := func() { t.Error("credential callback ran after OnDestroy") }
	assert.False(t, f.setUpstreamMetadata(sandboxroute.Route{IP: "127.0.0.1"}, 49983, prepare))
	assert.Empty(t, cb.streamInfo.dynamicMetadata.data)
	assert.False(t, f.claimPreparedCompletion())
}

func TestSessionServiceCompletionRace(t *testing.T) {
	for range 30 {
		f, cb := newTestSessionServiceFilter(DefaultConfig())
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { f.completeWithContinue(sandboxroute.Route{IP: "127.0.0.1"}, 8080, nil) })
		}
		wg.Go(func() { f.OnDestroy(api.Normal) })
		wg.Wait()
		assert.False(t, cb.decoderCallbacks.sendLocalReplyCalled)
		f.mu.Lock()
		assert.True(t, f.destroyed)
		f.mu.Unlock()
	}
}

func TestSessionServiceForwardedAccessToken(t *testing.T) {
	const known = "Ab_9012345678901234567"
	const callerToken = "caller-token"
	for _, tt := range []struct {
		name    string
		port    int
		want    string
		wantSet bool
		missing bool
		legacy  bool
		rotate  bool
	}{
		{name: "business port keeps caller token", port: 8080, want: callerToken, wantSet: true},
		{name: "runtime ignores service token rotation without auth", port: 49983, rotate: true, want: "runtime-secret", wantSet: true},
		{name: "runtime replaces caller token", port: 49983, want: "runtime-secret", wantSet: true},
		{name: "runtime without a credential drops caller token", port: 49983, missing: true},
		{name: "runtime retains legacy envd fallback without auth", port: 49983, legacy: true, want: "legacy-envd-token", wantSet: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hooks := interceptor.Funcs{}
			if tt.rotate || tt.missing || tt.legacy {
				parentReads := 0
				hooks.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if parent, ok := obj.(*agents.SessionService); ok && tt.rotate {
						parentReads++
						if parentReads == 2 {
							parent.Annotations[sessionbinding.AccessTokenAnnotation] = "70cfff2d-0360-467f-9f3c-e9f88be4a922"
						}
					}
					if box, ok := obj.(*agents.Sandbox); ok && (tt.missing || tt.legacy) {
						delete(box.Annotations, agents.AnnotationRuntimeAccessToken)
						if tt.legacy {
							box.Annotations[agents.AnnotationEnvdAccessToken] = "legacy-envd-token"
						}
					}
					return nil
				}
			}
			activateTestRegistry(useTestRegistry(t))
			cfg := NewFilterConfig(DefaultConfig())
			cfg.servingService = localSessionServiceFixture(t, false, hooks, known)
			cb := newMockFilterCallbackHandler()
			cb.decoderCallbacks.done = make(chan struct{}, 1)
			filter := FilterFactory(cfg, cb)
			defer filter.OnDestroy(api.Normal)
			header := newHostHeader(fmt.Sprintf("svc-%d-550e8400-e29b-41d4-a716-446655440000.example.com", tt.port))
			header.Set(serving.SessionHeader, known)
			header.Set(accessTokenHeader, callerToken)
			require.Equal(t, api.Running, filter.DecodeHeaders(header, true))
			select {
			case <-cb.decoderCallbacks.done:
			case <-time.After(3 * time.Second):
				t.Fatal("no SessionService response")
			}
			require.True(t, cb.decoderCallbacks.continueCalled)
			value, ok := header.Get(accessTokenHeader)
			assert.Equal(t, tt.wantSet, ok)
			assert.Equal(t, tt.want, value)
		})
	}
}

func TestSessionServiceRuntimeCredentialMemberChanged(t *testing.T) {
	for _, target := range []string{"ip", "ownership", "paused"} {
		t.Run(target, func(t *testing.T) {
			hooks := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if box, ok := obj.(*agents.Sandbox); ok {
					switch target {
					case "ip":
						box.Status.PodInfo.PodIP = "127.0.0.1"
					case "ownership":
						box.OwnerReferences = nil
					case "paused":
						box.Spec.Paused = true
					}
				}
				return nil
			}}
			const known = "Ab_9012345678901234567"
			service := localSessionServiceFixture(t, false, hooks, known)
			req := serving.Request{UID: "550e8400-e29b-41d4-a716-446655440000", SessionID: known, Port: 49983}
			_, err := service.ResolveRoute(t.Context(), req)
			require.ErrorIs(t, err, serving.ErrBoundSandboxUnavailable)
			req.Port, req.EnableAuth, req.AccessToken = 8080, true, serviceToken
			_, err = service.ResolveRoute(t.Context(), req)
			require.ErrorIs(t, err, serving.ErrBoundSandboxUnavailable)
			req.EnableAuth = false
			result, err := service.ResolveRoute(t.Context(), req)
			require.NoError(t, err, "business ports do not need the credential lookup")
			assert.Empty(t, result.RuntimeToken)
		})
	}
}

func TestMalformedSessionServiceAuthorityCannotFallThrough(t *testing.T) {
	for _, host := range []string{"svc-8080-demo.example.com", "svc-8080-550e8400-e29b-41d4-a716-446655440000..com", "svc-no-port.example.com", "svc-8080-demo_bad.example.com"} {
		t.Run(host, func(t *testing.T) {
			activateTestRegistry(useTestRegistry(t))
			cfg := DefaultConfig()
			cfg.EnableAuth = false
			cfg.EnableJWTAuth = false
			f, cb := newTestSessionServiceFilter(cfg)
			f.authority = host
			h := newHostHeader(host)
			h.Set(serving.SessionHeader, "session")
			require.Equal(t, api.LocalReply, f.DecodeHeaders(h, true))
			require.Equal(t, 400, cb.decoderCallbacks.replyStatusCode)
		})
	}
}

// Exercise the HTTP entrypoint budget, not only the allocator's child context.
func TestSessionServiceFactoryWaitsForControllerRebinding(t *testing.T) {
	const sid = "Ab_9012345678901234567"
	reg := useTestRegistry(t)
	scheme := runtime.NewScheme()
	require.NoError(t, agents.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	replicas := int32(2)
	parent := &agents.SessionService{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "demo", UID: "550e8400-e29b-41d4-a716-446655440000", Generation: 1}, Spec: agents.SessionServiceSpec{
		Replicas: &replicas, Ports: []int32{8080, 49983}, SessionPolicy: agents.SessionServiceSessionPolicy{Affinity: "BestEffort"},
		SandboxTemplateSpec: agents.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example:latest"}}}}},
	}}
	source := &agents.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "source", UID: "source-uid", Labels: map[string]string{sessionbinding.SessionServiceUIDLabel: string(parent.UID)}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, agents.GroupVersion.WithKind("SessionService"))}}, Status: agents.SandboxStatus{Phase: agents.SandboxRunning, PodInfo: agents.PodInfo{PodIP: "10.0.0.1"}}}
	source.Finalizers = []string{sessionbinding.SessionRetentionFinalizer}
	record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z"}
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{sid: record})
	require.NoError(t, err)
	source.Annotations[agents.AnnotationRuntimeAccessToken] = "member-one"
	source.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
	target := source.DeepCopy()
	target.Name, target.UID = "target", "target-uid"
	target.Annotations = map[string]string{agents.AnnotationRuntimeAccessToken: "member-two"}
	target.Status.PodInfo.PodIP = "10.0.0.2"
	c := fake.NewClientBuilder().WithScheme(scheme).WithIndex(&agents.SessionService{}, kubernetes.SessionServiceUIDIndex, func(obj client.Object) []string { return []string{string(obj.GetUID())} }).WithStatusSubresource(parent).WithObjects(parent).
		WithIndex(&agents.Sandbox{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithIndex(&appsv1.ControllerRevision{}, "sessionServiceUID", func(obj client.Object) []string {
			return []string{obj.GetLabels()[sessionbinding.SessionServiceUIDLabel]}
		}).Build()
	// Bootstrap the real Revision so migration does not also start a rollout
	// of unlabeled test members when capacity reconciliation continues.
	replicas = 0
	require.NoError(t, c.Update(t.Context(), parent))
	_, err = controller.NewReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	replicas = 2
	parent.Spec.Replicas = &replicas
	require.NoError(t, c.Update(t.Context(), parent))
	source.Labels[sessionbinding.SessionServiceRevisionLabel] = parent.Status.UpdateRevision
	target.Labels[sessionbinding.SessionServiceRevisionLabel] = parent.Status.UpdateRevision
	require.NoError(t, c.Create(t.Context(), source))
	require.NoError(t, c.Create(t.Context(), target))
	t.Cleanup(func() {
		expectations.ResourceVersionExpectationDelete(source)
		expectations.ResourceVersionExpectationDelete(target)
	})
	service := serving.NewService()
	require.NoError(t, service.Configure(kubernetes.NewStore(c, func() bool { return true })))
	ta := parent.Annotations[sessionbinding.AccessTokenAnnotation]
	require.NotEmpty(t, ta)
	cfg := NewFilterConfig(DefaultConfig())
	cfg.EnableAuth = true
	cfg.servingService = service
	checkPorts := func(member *agents.Sandbox) {
		t.Helper()
		id := "test--" + member.Name
		token := member.Annotations[agents.AnnotationRuntimeAccessToken]
		putTestRoute(t, reg, id, sandboxroute.Route{UID: member.UID, Namespace: member.Namespace, Name: member.Name,
			IP: member.Status.PodInfo.PodIP, State: "running", AccessToken: token})
		for _, port := range []string{"8080", "49983"} {
			direct := newSandboxHeader(id)
			direct.Set(cfg.GetSandboxPortHeader(), port)
			direct.Set(accessTokenHeader, token)
			callbacks := newMockFilterCallbackHandler()
			require.Equal(t, api.Continue, FilterFactory(cfg, callbacks).DecodeHeaders(direct, true))
			wantHost := member.Status.PodInfo.PodIP + ":" + port
			require.Equal(t, wantHost, callbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]["host"])
			require.Equal(t, []string{token}, direct.Values(accessTokenHeader))

			request := newHostHeader("svc-" + port + "-" + string(parent.UID) + ".example.com")
			request.Set(serving.SessionHeader, sid)
			request.Set(accessTokenHeader, ta)
			callbacks = newMockFilterCallbackHandler()
			callbacks.decoderCallbacks.done = make(chan struct{}, 1)
			filter := FilterFactory(cfg, callbacks)
			require.Equal(t, api.Running, filter.DecodeHeaders(request, true))
			select {
			case <-callbacks.decoderCallbacks.done:
			case <-time.After(3 * time.Second):
				t.Fatal("no SessionService response")
			}
			filter.OnDestroy(api.Normal)
			require.True(t, callbacks.decoderCallbacks.continueCalled)
			require.Equal(t, wantHost, callbacks.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]["host"])
			require.Equal(t, []string{token}, request.Values(accessTokenHeader))
			require.Equal(t, []string{sid}, request.Values(serving.SessionHeader))
		}
	}
	checkPorts(source)
	record.Phase = sessionbinding.Moving
	source.Annotations, err = sessionbinding.Encode(source.Annotations, sessionbinding.Bindings{sid: record})
	require.NoError(t, err)
	source.Status.Conditions = nil
	require.NoError(t, c.Update(t.Context(), source))
	cb := newMockFilterCallbackHandler()
	cb.decoderCallbacks.done = make(chan struct{}, 1)
	filter := FilterFactory(cfg, cb)
	defer filter.OnDestroy(api.Normal)
	header := newHostHeader("svc-8080-550e8400-e29b-41d4-a716-446655440000.example.com")
	header.Set(serving.SessionHeader, sid)
	header.Set(accessTokenHeader, ta)
	started := time.Now()
	require.Equal(t, api.Running, filter.DecodeHeaders(header, true))
	// Keep the same request pending beyond the former outer two-second timeout.
	timer := time.NewTimer(2200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-cb.decoderCallbacks.done:
		t.Fatal("HTTP filter completed before the controller advanced the migration")
	case <-timer.C:
	}
	// One reconcile completes the migration using the matching Revision members.
	_, err = controller.NewReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
	require.NoError(t, err)
	select {
	case <-cb.decoderCallbacks.done:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP filter did not resume after controller migration")
	}
	require.True(t, cb.decoderCallbacks.continueCalled)
	require.False(t, cb.decoderCallbacks.sendLocalReplyCalled)
	require.Less(t, time.Since(started), 10*time.Second)
	require.Equal(t, "10.0.0.2:8080", cb.streamInfo.dynamicMetadata.data["envoy.lb.original_dst"]["host"])
	require.Equal(t, []string{"member-two"}, header.Values(accessTokenHeader))
	checkPorts(target)
	actual, _ := header.Get(serving.SessionHeader)
	require.Equal(t, sid, actual)
	var current agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), &current))
	records, err := sessionbinding.Decode(current.Annotations)
	require.NoError(t, err)
	require.Equal(t, sessionbinding.Record{CreatedAt: record.CreatedAt}, records[sid])
}

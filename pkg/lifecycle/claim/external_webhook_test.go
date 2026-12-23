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

package claim

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/externalhook"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

type fakeGateApprover struct {
	err    error
	called int
	got    *v1alpha1.Sandbox
}

func (f *fakeGateApprover) Approve(_ context.Context, sbx *v1alpha1.Sandbox) error {
	f.called++
	f.got = sbx
	return f.err
}

type reservingGateApprover struct {
	reserveCtx      context.Context
	reserveErr      error
	releaseErr      error
	released        int
	approveCalls    int
	approveReserved bool
}

func (f *reservingGateApprover) Reserve(ctx context.Context) (context.Context, func(), error) {
	if f.reserveErr != nil {
		return ctx, nil, f.reserveErr
	}
	f.reserveCtx = context.WithValue(ctx, "reserved", true)
	return f.reserveCtx, func() { f.released++ }, nil
}

func (f *reservingGateApprover) Approve(ctx context.Context, _ *v1alpha1.Sandbox) error {
	f.approveCalls++
	f.approveReserved = ctx.Value("reserved") == true
	return nil
}

func newArmedSandbox(name, namespace string) *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Annotations: map[string]string{
				v1alpha1.AnnotationExternalSandboxWebhook: "true",
			},
		},
	}
}

func setupWebhookClaimPool(t *testing.T, template string, sbx *v1alpha1.Sandbox) (*claimTestInfra, client.Client) {
	t.Helper()
	testInfra, c := newClaimTestInfra(t)
	controller := true
	sbs := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: template, Namespace: "default", UID: types.UID("gate-sbs-uid")},
	}
	require.NoError(t, c.Create(t.Context(), sbs))

	sbx.Namespace = "default"
	sbx.CreationTimestamp = metav1.Now()
	sbx.Labels = map[string]string{v1alpha1.LabelSandboxTemplate: template}
	sbx.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(),
		Kind:       "SandboxSet",
		Name:       template,
		UID:        sbs.UID,
		Controller: &controller,
	}}
	sbx.Status = v1alpha1.SandboxStatus{
		Phase: v1alpha1.SandboxRunning,
		Conditions: []metav1.Condition{{
			Type:   string(v1alpha1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}},
		PodInfo: v1alpha1.PodInfo{PodIP: "10.0.0.1"},
	}
	CreateSandboxWithStatus(t, c, sbx)
	require.Eventually(t, func() bool {
		objs, err := testInfra.Cache.ListSandboxesInPool(t.Context(), infracache.ListSandboxesInPoolOptions{
			Namespace: "default",
			Pool:      template,
		})
		return err == nil && len(objs) == 1
	}, 2*time.Second, 10*time.Millisecond)
	return testInfra, c
}

func TestTryClaimSandbox_ExternalWebhookMisconfigured(t *testing.T) {
	externalhook.Register(nil)
	t.Cleanup(func() { externalhook.Register(nil) })

	const template = "gate-template"
	sbx := newArmedSandbox("armed-pool-sandbox", "default")
	testInfra, c := setupWebhookClaimPool(t, template, sbx)

	opts, err := ValidateAndInitClaimOptions(Options{
		Namespace: "default",
		User:      "test-user",
		Template:  template,
	})
	require.NoError(t, err)

	claimed, _, err := TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, make(chan struct{}, 1), nil)
	require.Error(t, err)
	assert.Nil(t, claimed)
	assert.ErrorIs(t, err, externalhook.ErrMisconfigured)
	var retriable RetriableError
	assert.False(t, errors.As(err, &retriable), "missing approver is a terminal configuration error")

	unchanged := &v1alpha1.Sandbox{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sbx), unchanged))
	assert.Empty(t, unchanged.Annotations[v1alpha1.AnnotationLock])
	assert.NotEqual(t, v1alpha1.True, unchanged.Labels[v1alpha1.LabelSandboxIsClaimed])
}

func TestTryClaimSandbox_ExternalWebhookClaimArmedMisconfigured(t *testing.T) {
	externalhook.Register(nil)
	t.Cleanup(func() { externalhook.Register(nil) })

	const template = "gate-template"
	sbx := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "unarmed-pool-sandbox"}}
	testInfra, c := setupWebhookClaimPool(t, template, sbx)

	modified := false
	opts, err := ValidateAndInitClaimOptions(Options{
		Namespace: "default",
		User:      "test-user",
		Template:  template,
		Claim: &v1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim-armed", Namespace: "default"},
			Spec: v1alpha1.SandboxClaimSpec{Annotations: map[string]string{
				v1alpha1.AnnotationExternalSandboxWebhook: "true",
			}},
		},
		Modifier: func(Handle) error {
			modified = true
			return nil
		},
	})
	require.NoError(t, err)

	claimed, _, err := TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, make(chan struct{}, 1), nil)
	require.Error(t, err)
	assert.Nil(t, claimed)
	assert.ErrorIs(t, err, externalhook.ErrMisconfigured)
	assert.False(t, modified, "claim-armed fail-fast must happen before the modifier")
	var retriable RetriableError
	assert.False(t, errors.As(err, &retriable), "missing approver is a terminal configuration error")

	unchanged := &v1alpha1.Sandbox{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sbx), unchanged))
	assert.Empty(t, unchanged.Annotations[v1alpha1.AnnotationLock])
	assert.NotEqual(t, v1alpha1.True, unchanged.Labels[v1alpha1.LabelSandboxIsClaimed])
}

func TestTryClaimSandbox_ExternalWebhookMergedMetadataPreLock(t *testing.T) {
	externalhook.Register(&fakeGateApprover{})
	t.Cleanup(func() { externalhook.Register(nil) })
	externalhook.RegisterMetadataValidator(func(annotations, labels map[string]string) error {
		if annotations["network.agents.alibabacloud.com/bad"] != "" || labels["network.agents.alibabacloud.com/bad"] != "" {
			return fmt.Errorf("bad gate parameters")
		}
		return nil
	})
	t.Cleanup(func() { externalhook.RegisterMetadataValidator(nil) })

	const template = "gate-template"
	sbx := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name:        "pool-sandbox-with-params",
		Annotations: map[string]string{"network.agents.alibabacloud.com/existing": "ok"},
	}}
	testInfra, c := setupWebhookClaimPool(t, template, sbx)

	modified := false
	opts, err := ValidateAndInitClaimOptions(Options{
		Namespace: "default",
		User:      "test-user",
		Template:  template,
		Claim: &v1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim-armed-bad-params", Namespace: "default"},
			Spec: v1alpha1.SandboxClaimSpec{
				Annotations: map[string]string{
					v1alpha1.AnnotationExternalSandboxWebhook: "true",
					"network.agents.alibabacloud.com/bad":     "x",
				},
			},
		},
		Modifier: func(Handle) error {
			modified = true
			return nil
		},
	})
	require.NoError(t, err)

	claimed, _, err := TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, make(chan struct{}, 1), nil)
	require.Error(t, err)
	assert.Nil(t, claimed)
	assert.ErrorIs(t, err, externalhook.ErrInvalidMetadata)
	assert.False(t, errors.Is(err, externalhook.ErrMisconfigured))
	assert.Contains(t, err.Error(), "invalid external webhook metadata")
	assert.False(t, modified, "invalid merged metadata must fail before the modifier")

	unchanged := &v1alpha1.Sandbox{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sbx), unchanged))
	assert.Empty(t, unchanged.Annotations[v1alpha1.AnnotationLock])
	assert.NotEqual(t, v1alpha1.True, unchanged.Labels[v1alpha1.LabelSandboxIsClaimed])
}

func TestTryClaimSandbox_ExternalWebhookPreLockReservation(t *testing.T) {
	t.Cleanup(func() { externalhook.Register(nil) })
	const template = "gate-template"

	t.Run("capacity error fails retriably before lock and preserves pool instance", func(t *testing.T) {
		busy := errors.New("in-flight limit reached")
		ra := &reservingGateApprover{reserveErr: busy}
		externalhook.Register(ra)
		sbx := newArmedSandbox("pool-sandbox-busy", "default")
		testInfra, c := setupWebhookClaimPool(t, template, sbx)

		modified := false
		opts, err := ValidateAndInitClaimOptions(Options{
			Namespace: "default",
			User:      "test-user",
			Template:  template,
			Modifier: func(Handle) error {
				modified = true
				return nil
			},
		})
		require.NoError(t, err)
		claimed, _, err := TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, make(chan struct{}, 1), nil)
		require.Error(t, err)
		assert.Nil(t, claimed)
		var retriable RetriableError
		require.ErrorAs(t, err, &retriable)
		assert.ErrorIs(t, err, busy)
		assert.False(t, modified, "capacity failure must abort before locking or mutating the sandbox")
		assert.Zero(t, ra.approveCalls)
		assert.Zero(t, ra.released)

		unchanged := &v1alpha1.Sandbox{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sbx), unchanged))
		assert.Empty(t, unchanged.Annotations[v1alpha1.AnnotationLock])
		assert.NotEqual(t, v1alpha1.True, unchanged.Labels[v1alpha1.LabelSandboxIsClaimed])
	})

	t.Run("successful reservation is passed to Approve and released after the attempt", func(t *testing.T) {
		ra := &reservingGateApprover{}
		externalhook.Register(ra)
		sbx := newArmedSandbox("pool-sandbox-reserved", "default")
		testInfra, _ := setupWebhookClaimPool(t, template, sbx)

		opts, err := ValidateAndInitClaimOptions(Options{
			Namespace: "default",
			User:      "test-user",
			Template:  template,
		})
		require.NoError(t, err)
		claimed, _, err := TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, make(chan struct{}, 1), nil)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Equal(t, 1, ra.approveCalls)
		assert.True(t, ra.approveReserved)
		assert.Equal(t, 1, ra.released)
	})
}

func TestTryClaimSandbox_TemplateArmedRevisionRollout(t *testing.T) {
	const template = "gate-template"
	setup := func(t *testing.T, revision string, armed bool) (*claimTestInfra, client.Client, *v1alpha1.Sandbox) {
		t.Helper()
		testInfra, c := newClaimTestInfra(t)
		controller := true
		sbs := &v1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{Name: template, Namespace: "default", UID: types.UID("gate-sbs-uid")},
			Spec: v1alpha1.SandboxSetSpec{EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					v1alpha1.AnnotationExternalSandboxWebhook: "true",
				}}},
			}},
		}
		require.NoError(t, c.Create(t.Context(), sbs))
		sbs.Status.UpdateRevision = "new-rev"
		require.NoError(t, c.Status().Update(t.Context(), sbs))

		sbx := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
			Name:              "pool-sandbox",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Labels: map[string]string{
				v1alpha1.LabelSandboxTemplate: template,
				v1alpha1.LabelTemplateHash:    revision,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       "SandboxSet",
				Name:       template,
				UID:        sbs.UID,
				Controller: &controller,
			}},
		}}
		if armed {
			sbx.Annotations = map[string]string{v1alpha1.AnnotationExternalSandboxWebhook: "true"}
		}
		sbx.Status = v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{
				Type:   string(v1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}},
			PodInfo: v1alpha1.PodInfo{PodIP: "10.0.0.1"},
		}
		CreateSandboxWithStatus(t, c, sbx)
		require.Eventually(t, func() bool {
			objs, err := testInfra.Cache.ListSandboxesInPool(t.Context(), infracache.ListSandboxesInPoolOptions{
				Namespace: "default",
				Pool:      template,
			})
			return err == nil && len(objs) == 1
		}, 2*time.Second, 10*time.Millisecond)
		return testInfra, c, sbx
	}

	t.Run("old revision candidate without trigger is claimed ungated", func(t *testing.T) {
		fa := &fakeGateApprover{}
		externalhook.Register(fa)
		t.Cleanup(func() { externalhook.Register(nil) })
		testInfra, _, _ := setup(t, "old-rev", false)
		opts, err := ValidateAndInitClaimOptions(Options{Namespace: "default", User: "test-user", Template: template})
		require.NoError(t, err)

		claimed, _, err := TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, make(chan struct{}, 1), nil)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		assert.Zero(t, fa.called, "old-revision candidate follows its own metadata, not the live template")
		assert.Empty(t, claimed.Annotations[v1alpha1.AnnotationExternalSandboxWebhook])
	})

	t.Run("new revision candidate with trigger is gated", func(t *testing.T) {
		externalhook.Register(nil)
		t.Cleanup(func() { externalhook.Register(nil) })
		testInfra, c, sbx := setup(t, "new-rev", true)
		opts, err := ValidateAndInitClaimOptions(Options{Namespace: "default", User: "test-user", Template: template})
		require.NoError(t, err)

		claimed, _, err := TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, make(chan struct{}, 1), nil)
		require.Error(t, err)
		assert.Nil(t, claimed)
		assert.ErrorIs(t, err, externalhook.ErrMisconfigured)
		unchanged := &v1alpha1.Sandbox{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sbx), unchanged))
		assert.Empty(t, unchanged.Annotations[v1alpha1.AnnotationLock])
		assert.NotEqual(t, v1alpha1.True, unchanged.Labels[v1alpha1.LabelSandboxIsClaimed])
	})
}

func TestRunClaimPostProcesses_ExternalWebhookGate(t *testing.T) {
	externalhook.Register(nil)
	t.Cleanup(func() { externalhook.Register(nil) })

	t.Run("armed without registered approver fails terminally", func(t *testing.T) {
		err := RunClaimPostProcesses(t.Context(), &Sandbox{Sandbox: newArmedSandbox("test-sandbox", "default")},
			LockTypeUpdate, Options{}, nil, &Metrics{})
		require.Error(t, err)
		assert.ErrorIs(t, err, externalhook.ErrMisconfigured)
		var retriable RetriableError
		assert.False(t, errors.As(err, &retriable), "misconfiguration must not be retriable")
	})

	t.Run("approval failure blocks the claim and is retriable", func(t *testing.T) {
		decline := errors.New("transient approval failure")
		externalhook.Register(&fakeGateApprover{err: decline})
		t.Cleanup(func() { externalhook.Register(nil) })

		err := RunClaimPostProcesses(t.Context(), &Sandbox{Sandbox: newArmedSandbox("test-sandbox", "default")},
			LockTypeUpdate, Options{}, nil, &Metrics{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), decline.Error())
		var retriable RetriableError
		assert.True(t, errors.As(err, &retriable), "transient approval failure must stay retriable")
	})

	t.Run("explicit webhook rejection is terminal", func(t *testing.T) {
		externalhook.Register(&fakeGateApprover{err: fmt.Errorf("%w: declined", externalhook.ErrRejected)})
		t.Cleanup(func() { externalhook.Register(nil) })

		err := RunClaimPostProcesses(t.Context(), &Sandbox{Sandbox: newArmedSandbox("test-sandbox", "default")},
			LockTypeUpdate, Options{}, nil, &Metrics{})
		require.Error(t, err)
		assert.ErrorIs(t, err, externalhook.ErrRejected)
		var retriable RetriableError
		assert.False(t, errors.As(err, &retriable), "explicit rejection must not be retriable")
	})

	t.Run("approved sandbox proceeds", func(t *testing.T) {
		fa := &fakeGateApprover{}
		externalhook.Register(fa)
		t.Cleanup(func() { externalhook.Register(nil) })

		sbx := &Sandbox{Sandbox: newArmedSandbox("test-sandbox", "default")}
		require.NoError(t, RunClaimPostProcesses(t.Context(), sbx, LockTypeUpdate, Options{}, nil, &Metrics{}))
		assert.Equal(t, 1, fa.called)
		assert.Same(t, sbx.Sandbox, fa.got)
	})

	t.Run("approval blocks runtime init before access token delivery", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		decline := errors.New("denied before runtime init")
		externalhook.Register(&fakeGateApprover{err: decline})
		t.Cleanup(func() { externalhook.Register(nil) })

		sbx := newArmedSandbox("test-sandbox", "default")
		sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = srv.URL
		sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = "secret-token"
		opts := Options{InitRuntime: &runtimeconfig.InitRuntimeOptions{AccessToken: "secret-token"}}

		err := RunClaimPostProcesses(t.Context(), &Sandbox{Sandbox: sbx}, LockTypeUpdate, opts, nil, &Metrics{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), decline.Error())
		assert.Zero(t, hits.Load(), "runtime init /init must not be called before approval")
	})
}

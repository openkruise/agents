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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/externalhook"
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

func TestTryClaimSandbox_ExternalWebhookMisconfigured(t *testing.T) {
	externalhook.Register(nil)
	t.Cleanup(func() { externalhook.Register(nil) })

	testInfra, c := newClaimTestInfra(t)
	const template = "gate-template"
	controller := true
	sbs := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: template, Namespace: "default", UID: types.UID("gate-sbs-uid")},
	}
	require.NoError(t, c.Create(t.Context(), sbs))

	sbx := newArmedSandbox("armed-pool-sandbox", "default")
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
		decline := errors.New("denied by external system")
		externalhook.Register(&fakeGateApprover{err: decline})
		t.Cleanup(func() { externalhook.Register(nil) })

		err := RunClaimPostProcesses(t.Context(), &Sandbox{Sandbox: newArmedSandbox("test-sandbox", "default")},
			LockTypeUpdate, Options{}, nil, &Metrics{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), decline.Error())
		var retriable RetriableError
		assert.True(t, errors.As(err, &retriable), "approval failure must stay retriable")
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
}

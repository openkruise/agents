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

package cachetest

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestSandboxSetLookupDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, err := NewTestCache(t, &agentsv1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{Name: "template", Namespace: "team-a"},
		})
		require.NoError(t, err)
		start := time.Now()
		got, err := c.PickSandboxSet(t.Context(), cache.PickSandboxSetOptions{Name: "template"})
		require.NoError(t, err)
		require.Equal(t, "team-a", got.Namespace)
		for _, opts := range []cache.PickSandboxSetOptions{
			{Namespace: "team-b", Name: "template"},
			{Namespace: "team-a", Name: "missing"},
		} {
			_, err := c.PickSandboxSet(t.Context(), opts)
			require.ErrorIs(t, err, cache.ErrSandboxSetNotFound)
			require.ErrorContains(t, err, "not found in cache")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = c.PickSandboxSet(ctx, cache.PickSandboxSetOptions{Name: "template"})
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, time.Since(start), "fake reads must not wait for informer propagation")
	})
}

func TestNewTestCacheRejectsStaleUpdates(t *testing.T) {
	_, client, err := NewTestCache(t)
	require.NoError(t, err)
	ctx := t.Context()
	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "concurrent-timeout"},
	}
	require.NoError(t, client.Create(ctx, sandbox))
	stale := sandbox.DeepCopy()
	now := time.Now().UTC().Truncate(time.Second)
	sandbox.Spec.ShutdownTime = &metav1.Time{Time: now.Add(900 * time.Second)}
	require.NoError(t, client.Update(ctx, sandbox))

	stale.Spec.ShutdownTime = &metav1.Time{Time: now.Add(300 * time.Second)}
	err = client.Update(ctx, stale)
	assert.True(t, apierrors.IsConflict(err), "stale update must conflict, got %v", err)

	stored := &agentsv1alpha1.Sandbox{}
	require.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}, stored))
	assert.Equal(t, sandbox.Spec.ShutdownTime, stored.Spec.ShutdownTime)
}

func TestSandboxStatusNotifications(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache, client, err := NewTestCacheWithSandboxStatusNotifications(t)
		require.NoError(t, err)

		newSandbox := func(namespace string) *agentsv1alpha1.Sandbox {
			t.Helper()
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sandbox"},
				Spec:       agentsv1alpha1.SandboxSpec{Paused: true},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPaused,
					Conditions: []metav1.Condition{
						{Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue},
					},
				},
			}
			require.NoError(t, client.Create(t.Context(), sandbox))
			return sandbox
		}
		startWait := func(ctx context.Context, sandbox *agentsv1alpha1.Sandbox) <-chan error {
			t.Helper()
			task, err := cache.NewSandboxResumeTask(ctx, sandbox)
			require.NoError(t, err)
			result := make(chan error, 1)
			go func() { result <- task.Wait(time.Second) }()
			return result
		}

		sandbox := newSandbox("target")
		otherSandbox := newSandbox("other")
		cancelCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := startWait(cancelCtx, sandbox.DeepCopy())
		first := startWait(t.Context(), sandbox.DeepCopy())
		second := startWait(t.Context(), sandbox.DeepCopy())
		other := startWait(t.Context(), otherSandbox)
		synctest.Wait()

		sandbox.Spec.Paused = false
		require.NoError(t, client.Update(t.Context(), sandbox))
		sandbox.Status.Phase = agentsv1alpha1.SandboxResuming
		require.NoError(t, client.Status().Update(t.Context(), sandbox))
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)
		synctest.Wait()
		require.Empty(t, first, "resume intent must not satisfy readiness")
		require.Empty(t, second)

		sandbox.Status.Phase = agentsv1alpha1.SandboxRunning
		sandbox.Status.Conditions = []metav1.Condition{
			{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
		}
		conflicting := sandbox.DeepCopy()
		conflicting.ResourceVersion = "99999999"
		require.True(t, apierrors.IsConflict(client.Status().Update(t.Context(), conflicting)))
		synctest.Wait()
		require.Empty(t, first, "a failed status write must not reach waiters")
		require.Empty(t, second)

		require.NoError(t, client.Status().Update(t.Context(), sandbox))
		require.NoError(t, <-first)
		require.NoError(t, <-second)
		require.NoError(t, <-startWait(t.Context(), sandbox))
		synctest.Wait()
		require.Empty(t, other, "the same name in another namespace is a different Sandbox")
		var timeoutErr *cacheutils.WaitNotSatisfiedError
		require.ErrorAs(t, <-other, &timeoutErr)
	})
}

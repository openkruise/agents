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

package cache

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newIndexedLookupTestCache(t *testing.T, list interceptor.Funcs) (*Cache, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	store := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.SandboxSet{}, IndexTemplateID, func(obj client.Object) []string {
			return []string{obj.GetName()}
		}).WithIndex(&agentsv1alpha1.Checkpoint{}, IndexCheckpointID, func(obj client.Object) []string {
		return []string{obj.(*agentsv1alpha1.Checkpoint).Status.CheckpointId}
	}).Build()
	apiCalls := 0
	apiReader := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			apiCalls++
			return errors.New("unexpected APIReader Get")
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			apiCalls++
			return errors.New("unexpected APIReader List")
		},
	})
	t.Cleanup(func() { require.Zero(t, apiCalls, "lookup must only read the informer client") })
	return &Cache{client: interceptor.NewClient(store, list), reader: apiReader}, store
}

func TestGetCheckpointIndependentCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		started := make(chan struct{})
		c, _ := newIndexedLookupTestCache(t, interceptor.Funcs{
			List: func(ctx context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
				calls++
				if calls == 1 {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				}
				list.(*agentsv1alpha1.CheckpointList).Items = []agentsv1alpha1.Checkpoint{{
					ObjectMeta: metav1.ObjectMeta{Name: "checkpoint", Namespace: "team-a"},
					Status:     agentsv1alpha1.CheckpointStatus{CheckpointId: "snapshot"},
				}}
				return nil
			},
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := GetCheckpointOptions{Namespace: "team-a", CheckpointID: "snapshot"}
		first := make(chan error, 1)
		go func() { _, err := c.GetCheckpoint(ctx, opts); first <- err }()
		<-started
		synctest.Wait()
		got, err := c.GetCheckpoint(t.Context(), opts)
		require.NoError(t, err)
		require.Equal(t, "checkpoint", got.Name)
		cancel()
		require.ErrorIs(t, <-first, context.Canceled)
		require.Equal(t, 2, calls)
	})
}

func TestCacheLookupWait(t *testing.T) {
	readFailure := errors.New("informer read failed")
	for _, tt := range []struct {
		name string
		// kind restricts shared-window mechanics cases to one lookup.
		kind      string
		noWait    bool
		visibleAt time.Duration
		namespace string
		deadline  time.Duration
		readErr   error
		errorAt   time.Duration
		wantErr   error
		wantMiss  bool
		duration  time.Duration
		finish    func(context.CancelFunc) error
	}{
		{name: "already visible", duration: 0},
		{name: "immediate miss", noWait: true, visibleAt: -1, wantMiss: true},
		{name: "immediate read failure", noWait: true, readErr: readFailure, wantErr: readFailure},
		{name: "cancel during immediate read", noWait: true, finish: func(cancel context.CancelFunc) error { cancel(); return nil }, wantErr: context.Canceled},
		{name: "delayed visibility", visibleAt: 1050 * time.Millisecond, duration: 1100 * time.Millisecond},
		{name: "last part of window", kind: "template", visibleAt: 4950 * time.Millisecond, duration: 5 * time.Second, finish: func(context.CancelFunc) error { return nil }},
		{name: "already expired", kind: "template", deadline: -1, wantErr: context.DeadlineExceeded},
		{name: "final read error", kind: "template", visibleAt: -1, wantErr: readFailure, duration: 5 * time.Second, finish: func(context.CancelFunc) error { return readFailure }},
		{name: "cancel during final read", kind: "template", visibleAt: -1, wantErr: context.Canceled, duration: 5 * time.Second, finish: func(cancel context.CancelFunc) error { cancel(); return nil }},
		{name: "other namespace stays invisible", namespace: "team-b", wantMiss: true, duration: 5 * time.Second},
		{name: "parent deadline", kind: "template", visibleAt: -1, deadline: 350 * time.Millisecond, wantErr: context.DeadlineExceeded, duration: 350 * time.Millisecond},
		{name: "read error during wait", kind: "template", visibleAt: -1, errorAt: 250 * time.Millisecond, readErr: readFailure, wantErr: readFailure, duration: 300 * time.Millisecond},
		{name: "read deadline is not a cache miss", kind: "template", readErr: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
	} {
		kinds := []string{"template", "checkpoint"}
		if tt.kind != "" {
			kinds = []string{tt.kind}
		}
		for _, kind := range kinds {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					calls := 0
					start := time.Now()
					parentCtx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var obj client.Object = &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "template", Namespace: "team-a"}}
					missErr := ErrSandboxSetNotFound
					missMessage := "sandboxset not found in cache: template"
					if kind == "checkpoint" {
						obj = &agentsv1alpha1.Checkpoint{
							ObjectMeta: metav1.ObjectMeta{Name: "checkpoint", Namespace: "team-a"},
							Status:     agentsv1alpha1.CheckpointStatus{CheckpointId: "template"},
						}
						missErr = ErrCheckpointNotFound
						missMessage = "checkpoint not found in cache: checkpoint template not found in cache"
					}
					if tt.namespace != "" {
						obj.SetNamespace(tt.namespace)
					}
					c, store := newIndexedLookupTestCache(t, interceptor.Funcs{
						List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							calls++
							// Immediate and final checks use the caller context.
							if tt.finish != nil {
								if ctx != parentCtx {
									return inner.List(ctx, list, opts...)
								}
								if err := tt.finish(cancel); err != nil {
									return err
								}
							}
							if tt.deadline > 0 {
								<-ctx.Done()
								return ctx.Err()
							}
							if tt.readErr != nil && time.Since(start) >= tt.errorAt {
								return tt.readErr
							}
							if tt.visibleAt > 0 && time.Since(start) >= tt.visibleAt {
								require.NoError(t, inner.Create(ctx, obj))
							}
							return inner.List(ctx, list, opts...)
						},
					})
					if tt.visibleAt == 0 {
						require.NoError(t, store.Create(t.Context(), obj))
					}
					ctx := parentCtx
					if tt.deadline != 0 {
						var stop context.CancelFunc
						ctx, stop = context.WithTimeout(ctx, tt.deadline)
						defer stop()
					}
					var got client.Object
					var err error
					if kind == "checkpoint" {
						got, err = c.GetCheckpoint(ctx, GetCheckpointOptions{Namespace: "team-a", CheckpointID: "template", NoWait: tt.noWait})
					} else {
						got, err = c.PickSandboxSet(ctx, PickSandboxSetOptions{Namespace: "team-a", Name: "template", NoWait: tt.noWait})
					}
					if tt.wantErr != nil {
						require.ErrorIs(t, err, tt.wantErr)
						require.Nil(t, got)
					} else if tt.wantMiss {
						require.ErrorIs(t, err, missErr)
						require.EqualError(t, err, missMessage)
						require.Nil(t, got)
					} else {
						require.NoError(t, err)
						require.Equal(t, "team-a", got.GetNamespace())
						require.Equal(t, obj.GetName(), got.GetName())
					}
					require.Equal(t, tt.duration, time.Since(start))
					if tt.deadline < 0 {
						require.Zero(t, calls)
					} else if tt.duration == 0 {
						require.Equal(t, 1, calls)
					}
				})
			})
		}
	}
}

func TestPickSandboxSetIndependentCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, store := newIndexedLookupTestCache(t, interceptor.Funcs{})
		opts := PickSandboxSetOptions{Name: "template"}
		firstCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := make(chan error, 1)
		second := make(chan error, 1)
		go func() { _, err := c.PickSandboxSet(firstCtx, opts); first <- err }()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		var secondGot *agentsv1alpha1.SandboxSet
		go func() {
			var err error
			secondGot, err = c.PickSandboxSet(t.Context(), opts)
			second <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-first, context.Canceled)
		select {
		case err := <-second:
			t.Fatalf("second caller stopped with the first caller: %v", err)
		default:
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case err := <-second:
			t.Fatalf("second caller inherited the first caller's window: %v", err)
		default:
		}
		time.Sleep(time.Second)
		require.NoError(t, store.Create(t.Context(), &agentsv1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{Name: "template", Namespace: "team-b"},
		}))
		require.NoError(t, <-second)
		require.NotNil(t, secondGot)
		require.Equal(t, "team-b", secondGot.Namespace)
	})
}

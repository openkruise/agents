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

package sessionservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clientrecord "k8s.io/client-go/tools/record"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agents "github.com/openkruise/agents/api/v1alpha1"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
)

func TestConflictRejudgesFreshSnapshot(t *testing.T) {
	parent := serving(0)
	sbx := member(parent, "member")
	s := testScheme(t)
	attempts := 0
	c := indexedClientBuilder(s).WithStatusSubresource(parent).WithObjects(parent, sbx).WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		attempts++
		if attempts > 1 {
			return c.Delete(ctx, obj, opts...)
		}
		var fresh agents.Sandbox
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &fresh); err != nil {
			return err
		}
		fresh.Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-03T10:00:00Z"}}`}
		if err := c.Update(ctx, &fresh); err != nil {
			return err
		}
		return apierrors.NewConflict(agents.Resource("sandboxes"), obj.GetName(), fmt.Errorf("binding won"))
	}}).Build()
	r := NewReconciler(c)
	reconcile(t, r, parent) // Replica stage marks draining before the Session stage can delete.
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
	require.True(t, apierrors.IsConflict(err), "conflicts must reach the work queue: %v", err)
	require.Zero(t, result.RequeueAfter, "conditional DELETE errors use the rate-limited retry")
	reconcile(t, r, parent)
	require.Equal(t, 1, attempts, "a fresh binding must prevent retrying DELETE")
	var retained agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sbx), &retained))
	require.True(t, retained.DeletionTimestamp.IsZero())
	require.True(t, hasSessionRetention(&retained))
	records, err := sessionbinding.Decode(retained.Annotations)
	require.NoError(t, err)
	require.Len(t, records, 1, "the concurrent binding must survive the conflict")
	retained.Annotations, err = sessionbinding.Encode(retained.Annotations, sessionbinding.Bindings{})
	require.NoError(t, err)
	require.NoError(t, c.Update(t.Context(), &retained))
	reconcile(t, r, parent)
	require.Equal(t, 2, attempts, "retry DELETE only after the fresh binding clears")
}

func TestExpireBindings(t *testing.T) {
	now := time.Date(2026, 11, 19, 1, 0, 0, 0, time.UTC)
	for _, mode := range []string{"disabled", "before deadline", "near deadline", "at deadline", "moving", "foreign", "conflict", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
			box := member(parent, "source")
			record := sessionbinding.Record{CreatedAt: "2026-11-19T00:00:00Z"}
			decisionTime := now
			if mode == "disabled" {
				parent.Spec.SessionPolicy.ExpireAfterCreation = ""
			}
			if mode == "before deadline" {
				record.CreatedAt = "2026-11-19T00:30:00Z"
			}
			if mode == "near deadline" {
				decisionTime = now.Add(-time.Millisecond)
			}
			if mode == "moving" {
				record.Phase = sessionbinding.Moving
				record.TargetSandboxUID = "unavailable-target"
			}
			if mode == "foreign" {
				box.OwnerReferences[0].UID = "foreign"
			}
			var err error
			box.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{"000000000000000session": record})
			if err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, box).Build()
			var snapshot agents.SandboxList
			if err := c.List(t.Context(), &snapshot); err != nil {
				t.Fatal(err)
			}
			original := snapshot.DeepCopy()
			if mode == "conflict" {
				current := box.DeepCopy()
				current.Annotations["example.com/concurrent"] = "preserved"
				if err := c.Update(t.Context(), current); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			bindings := collectOwnedBindings(ctx, parent, snapshot.Items)
			next, err := NewReconciler(c).expireBindings(ctx, parent, snapshot.Items, bindings, decisionTime)
			if mode == "canceled" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation: %v", err)
				}
				require.Equal(t, original.Items, snapshot.Items)
				return
			}
			if mode == "conflict" {
				require.True(t, apierrors.IsConflict(err), "expiry conflict must reach the caller: %v", err)
			} else if err != nil {
				t.Fatal(err)
			}
			var current agents.Sandbox
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
				t.Fatal(err)
			}
			records, err := sessionbinding.Decode(current.Annotations)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "foreign" {
				require.NotContains(t, bindings, &snapshot.Items[0])
			} else {
				require.Equal(t, records, bindings[&snapshot.Items[0]])
			}
			wantRemoved := mode == "at deadline" || mode == "moving"
			if (len(records) == 0) != wantRemoved {
				t.Fatalf("records=%v wantRemoved=%v", records, wantRemoved)
			}
			if wantRemoved {
				require.Equal(t, current, snapshot.Items[0], "advance the snapshot with the full Patch response")
				require.NotEqual(t, original.Items[0].ResourceVersion, snapshot.Items[0].ResourceVersion)
			} else {
				require.Equal(t, original.Items, snapshot.Items, "unsuccessful or unnecessary writes must not change the snapshot")
			}
			if mode == "before deadline" && !next.Equal(now.Add(30*time.Minute)) {
				t.Fatalf("next=%v", next)
			}
			if mode == "near deadline" {
				require.Equal(t, now, next, "expiry must keep an earlier deadline")
			}
			if mode == "conflict" && (!next.IsZero() || current.Annotations["example.com/concurrent"] != "preserved") {
				t.Fatalf("stale snapshot was replayed: %+v next=%v", current.Annotations, next)
			}
		})
	}
}

func TestExpiryStageUpdatesMemberSnapshot(t *testing.T) {
	parent := serving(0)
	parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
	box := member(parent, "source")
	var err error
	box.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{"000000000000000session": {CreatedAt: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339), Phase: sessionbinding.Moving}})
	if err != nil {
		t.Fatal(err)
	}
	c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent, box).Build()
	reconcile(t, NewReconciler(c), parent)
	var current agents.Sandbox
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
		t.Fatal(err)
	}
	require.True(t, current.DeletionTimestamp.IsZero(), "the replica stage must only mark draining")
	require.Equal(t, stateDraining, current.Annotations[sessionbinding.StateAnnotation], "state PATCH must use the post-expiry resourceVersion")
	records, err := sessionbinding.Decode(current.Annotations)
	if err != nil || len(records) != 0 {
		t.Fatalf("expired Moving binding retained: %v %v", records, err)
	}
}

func TestExpiryFreesMigrationCapacityWithoutChangingCache(t *testing.T) {
	parent := serving(2)
	parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
	limit := int32(1)
	parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
	source, target := member(parent, "source"), member(parent, "target")
	readyRetentionMember(source)
	readyRetentionMember(target)
	const id = "000000000000000session"
	now := time.Now().UTC()
	record := sessionbinding.Record{CreatedAt: now.Format(time.RFC3339), Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID)}
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
	require.NoError(t, err)
	target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{
		"000000000000000expired": {CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)},
	})
	require.NoError(t, err)
	// Simulate an informer list sharing objects and remaining stale after writes.
	cached := agents.SandboxList{Items: []agents.Sandbox{*source, *target}}
	original := cached.DeepCopy()
	c := indexedClientBuilder(testScheme(t)).
		WithStatusSubresource(parent).WithObjects(parent, source, target).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if members, ok := list.(*agents.SandboxList); ok {
				*members = cached
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	reconcile(t, NewReconciler(c), parent)
	require.Equal(t, original, &cached, "successful writes must not mutate informer objects")
	for _, box := range []*agents.Sandbox{source, target} {
		var current agents.Sandbox
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), &current))
		records, err := sessionbinding.Decode(current.Annotations)
		require.NoError(t, err)
		if box == source {
			require.Empty(t, records, "migration must finish in the same reconciliation as expiry")
		} else {
			require.Equal(t, sessionbinding.Bindings{id: {CreatedAt: record.CreatedAt}}, records)
		}
	}
}

func TestExpiryIndependentMembers(t *testing.T) {
	for _, failure := range []string{"conflict", "patch error", "committed timeout", "malformed"} {
		t.Run(failure, func(t *testing.T) {
			parent := serving(2)
			parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
			failed, healthy := member(parent, "a-failed"), member(parent, "b-healthy")
			for _, box := range []*agents.Sandbox{failed, healthy} {
				var err error
				box.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{"000000000000000session": {CreatedAt: "2026-11-19T00:00:00Z"}})
				if err != nil {
					t.Fatal(err)
				}
			}
			if failure == "malformed" {
				failed.Annotations[sessionbinding.BindingsAnnotation] = "invalid"
			}
			original := failed.Annotations[sessionbinding.BindingsAnnotation]
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, failed, healthy).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetName() == failed.Name {
					if failure == "conflict" {
						return apierrors.NewConflict(agents.GroupVersion.WithResource("sandboxes").GroupResource(), failed.Name, errors.New("concurrent write"))
					}
					if failure == "committed timeout" {
						require.NoError(t, c.Patch(ctx, obj, patch, opts...))
						return context.DeadlineExceeded
					}
					return errors.New("write unavailable")
				}
				return c.Patch(ctx, obj, patch, opts...)
			}}).Build()
			var snapshot agents.SandboxList
			if err := c.List(t.Context(), &snapshot); err != nil {
				t.Fatal(err)
			}
			bindings := collectOwnedBindings(t.Context(), parent, snapshot.Items)
			_, err := NewReconciler(c).expireBindings(t.Context(), parent, snapshot.Items, bindings, time.Date(2026, 11, 19, 1, 0, 0, 0, time.UTC))
			if (err != nil) != (failure != "malformed") {
				t.Fatalf("unexpected expiry error: %v", err)
			}
			for _, box := range []*agents.Sandbox{failed, healthy} {
				var current agents.Sandbox
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &current); err != nil {
					t.Fatal(err)
				}
				if box == failed {
					if failure == "committed timeout" {
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.Equal(t, "{}", current.Annotations[sessionbinding.BindingsAnnotation])
						for i := range snapshot.Items {
							if snapshot.Items[i].UID == failed.UID {
								require.Equal(t, original, snapshot.Items[i].Annotations[sessionbinding.BindingsAnnotation])
								require.Len(t, bindings[&snapshot.Items[i]], 1)
							}
						}
					} else if current.Annotations[sessionbinding.BindingsAnnotation] != original {
						t.Fatal("failed member overwritten")
					}
				} else {
					records, err := sessionbinding.Decode(current.Annotations)
					if err != nil || len(records) != 0 {
						t.Fatalf("independent member not cleaned: %v %v", records, err)
					}
				}
			}
		})
	}
}

func TestMovingPatchConflictDoesNotStartMigration(t *testing.T) {
	parent := serving(1)
	parent.Spec.SessionPolicy.Affinity = bestEffortAffinity
	source, target := member(parent, "source"), member(parent, "target")
	readyRetentionMember(target)
	original := sessionbinding.Bindings{"000000000000000session": {CreatedAt: "2026-11-18T10:00:00Z"}}
	var err error
	source.Annotations, err = sessionbinding.Encode(map[string]string{sessionbinding.StateAnnotation: stateDraining}, original)
	require.NoError(t, err)
	var writes []string
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(source, target).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			writes = append(writes, obj.GetName())
			if len(writes) == 1 {
				return apierrors.NewConflict(agents.Resource("sandboxes"), obj.GetName(), errors.New("source changed"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}).Build()
	var members agents.SandboxList
	require.NoError(t, c.List(t.Context(), &members))
	_, changed, err := NewReconciler(c).reconcileSessions(t.Context(), parent, members.Items, &parent.Status)
	require.True(t, apierrors.IsConflict(err))
	require.False(t, changed)
	require.Equal(t, []string{source.Name}, writes, "an unconfirmed Moving phase cannot authorize a migration")
}

func TestExpirySchedulesDeadline(t *testing.T) {
	for _, mode := range []string{"future only", "cleanup with future", "blocked migration with future", "conflict", "missing", "strict draining with future", "strict draining without expiry"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.ExpireAfterCreation = "1h"
			strictDrain := strings.HasPrefix(mode, "strict draining")
			if strictDrain {
				parent.Spec.SessionPolicy.Affinity = strictAffinity
			}
			if mode == "strict draining without expiry" {
				parent.Spec.SessionPolicy.ExpireAfterCreation = ""
			}
			box := member(parent, "source")
			box.Status.Phase = agents.SandboxRunning
			now := time.Now().UTC()
			records := sessionbinding.Bindings{"000000000000000session": {CreatedAt: now.Format(time.RFC3339)}}
			if mode == "blocked migration with future" {
				record := records["000000000000000session"]
				record.Phase = sessionbinding.Moving
				records["000000000000000session"] = record
			} else if mode != "future only" && !strictDrain {
				records["000000000000000expired"] = sessionbinding.Record{CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)}
			}
			var err error
			box.Annotations, err = sessionbinding.Encode(nil, records)
			require.NoError(t, err)
			if strictDrain {
				box.Annotations[sessionbinding.StateAnnotation] = stateDraining
			}
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, box).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, member := obj.(*agents.Sandbox); member {
						if mode == "conflict" {
							return apierrors.NewConflict(agents.Resource("sandboxes"), box.Name, errors.New("concurrent write"))
						}
						if mode == "missing" {
							return apierrors.NewNotFound(agents.Resource("sandboxes"), box.Name)
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			result, err := NewReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			if mode == "conflict" || mode == "missing" {
				require.Error(t, err)
				require.Zero(t, result.RequeueAfter, "the next expiry is an hour away; back off failed writes")
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
				blocked := meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked")
				require.NotNil(t, blocked)
				require.Contains(t, blocked.Message, box.Name)
				if mode == "conflict" {
					require.Contains(t, blocked.Message, "concurrent write")
				} else {
					require.Contains(t, blocked.Message, "not found")
				}
				return
			}
			require.NoError(t, err)
			if mode == "strict draining without expiry" {
				require.Zero(t, result.RequeueAfter, "Strict waits for binding events when no TTL is configured")
				return
			}
			if result.RequeueAfter <= 59*time.Minute || result.RequeueAfter > time.Hour {
				t.Fatalf("expiry deadline shortened: %v", result)
			}
		})
	}
}

func TestManualDeletionRetainsBindingsAndRefillsReplicas(t *testing.T) {
	for _, affinity := range []string{bestEffortAffinity, strictAffinity} {
		for _, malformed := range []bool{false, true} {
			name := affinity + "/valid"
			if malformed {
				name = affinity + "/malformed"
			}
			t.Run(name, func(t *testing.T) {
				parent := serving(2)
				parent.Spec.SessionPolicy.Affinity = affinity
				source := member(parent, "manually-deleted")
				now := metav1.Now()
				source.DeletionTimestamp = &now
				const id = "000000000000000000000s"
				record := sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339)}
				var err error
				source.Annotations, err = sessionbinding.Encode(map[string]string{"example.com/keep": "yes"}, sessionbinding.Bindings{id: record})
				require.NoError(t, err)
				if malformed {
					source.Annotations[sessionbinding.BindingsAnnotation] = "invalid-bindings"
				}
				raw := source.Annotations[sessionbinding.BindingsAnnotation]
				c := indexedClientBuilder(testScheme(t)).
					WithStatusSubresource(parent).WithObjects(parent, source).
					WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == source.Name {
							// DELETE itself is retirement intent; no additional annotation is needed.
							data, err := patch.Data(obj)
							require.NoError(t, err)
							var payload struct {
								Metadata struct {
									Annotations map[string]string `json:"annotations"`
								} `json:"metadata"`
							}
							require.NoError(t, json.Unmarshal(data, &payload))
							require.NotContains(t, payload.Metadata.Annotations, sessionbinding.StateAnnotation)
						}
						return c.Patch(ctx, obj, patch, opts...)
					}}).Build()
				_, err = NewReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
				if malformed {
					require.ErrorContains(t, err, source.Name)
				} else {
					require.NoError(t, err)
				}
				var retained agents.Sandbox
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &retained))
				require.NotContains(t, retained.Annotations, sessionbinding.StateAnnotation, "manual DELETE must not require a planned-drain marker")
				require.True(t, hasSessionRetention(&retained), "an unresolved binding must retain the deletion finalizer")
				require.Equal(t, "yes", retained.Annotations["example.com/keep"])
				if malformed {
					require.Equal(t, raw, retained.Annotations[sessionbinding.BindingsAnnotation])
				} else {
					records, err := sessionbinding.Decode(retained.Annotations)
					require.NoError(t, err)
					if affinity == bestEffortAffinity {
						record.Phase = sessionbinding.Moving
					}
					require.Equal(t, sessionbinding.Bindings{id: record}, records)
				}
				var members agents.SandboxList
				require.NoError(t, c.List(t.Context(), &members))
				require.Len(t, members.Items, 3, "Session maintenance, including invalid bindings, must not block independent replica refill")
			})
		}
	}
}

func TestDeletingMemberAtAnnotationLimitReleasesRetention(t *testing.T) {
	parent := serving(0)
	source := member(parent, "full-annotations")
	now := metav1.Now()
	source.DeletionTimestamp = &now
	source.Finalizers = append(source.Finalizers, "test/hold")
	const paddingKey = "example.com/padding"
	source.Annotations = map[string]string{sessionbinding.BindingsAnnotation: "{}"}
	padding := sessionbinding.MaxAnnotationBytes - len(sessionbinding.BindingsAnnotation) - len("{}") - len(paddingKey)
	source.Annotations[paddingKey] = strings.Repeat("x", padding)
	original := source.DeepCopy()
	c := indexedClientBuilder(testScheme(t)).
		WithStatusSubresource(parent).WithObjects(parent, source).Build()
	reconcile(t, NewReconciler(c), parent)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
	require.False(t, hasSessionRetention(source), "an empty deleting member must release retention without annotation headroom")
	require.Equal(t, original.Annotations, source.Annotations)
	require.Equal(t, []string{"test/hold"}, source.Finalizers)
}

func TestDrainingMemberDeletesWhenBindingsClear(t *testing.T) {
	for _, affinity := range []string{bestEffortAffinity, strictAffinity} {
		t.Run(affinity, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = affinity
			source := member(parent, "source")
			const id = "000000000000000000000s"
			record := sessionbinding.Record{CreatedAt: "2026-11-18T10:00:00Z"}
			if affinity == bestEffortAffinity {
				record.Phase = sessionbinding.Moving
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(map[string]string{sessionbinding.StateAnnotation: stateDraining}, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			deletes := 0
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, source).
				WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					require.Equal(t, source.Name, obj.GetName())
					options := &client.DeleteOptions{}
					options.ApplyOptions(opts)
					require.NotNil(t, options.Preconditions)
					require.Equal(t, source.UID, *options.Preconditions.UID)
					require.Equal(t, source.ResourceVersion, *options.Preconditions.ResourceVersion)
					return c.Delete(ctx, obj, opts...)
				}}).Build()
			recorder := clientrecord.NewFakeRecorder(10)
			r := NewReconciler(c)
			r.recorder = recorder
			reconcile(t, r, parent)
			require.Len(t, recorder.Events, 1)
			require.Contains(t, <-recorder.Events, "Warning DrainBlocked")
			require.Zero(t, deletes, "unconfirmed BestEffort migration or live Strict binding must block DELETE")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
			require.True(t, source.DeletionTimestamp.IsZero())
			records, err := sessionbinding.Decode(source.Annotations)
			require.NoError(t, err)
			require.Equal(t, record, records[id])

			source.Annotations, err = sessionbinding.Encode(source.Annotations, sessionbinding.Bindings{})
			require.NoError(t, err)
			require.NoError(t, c.Update(t.Context(), source))
			reconcile(t, r, parent)
			require.Len(t, recorder.Events, 1)
			require.Contains(t, <-recorder.Events, "Normal MemberRetired")
			require.Equal(t, 1, deletes, "observing empty bindings must issue DELETE in this reconcile without a clock advance")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), source))
			require.False(t, source.DeletionTimestamp.IsZero())
			require.Equal(t, stateDraining, source.Annotations[sessionbinding.StateAnnotation])
		})
	}
}

func TestTerminalMemberCleanup(t *testing.T) {
	const id = "000000000000000session"
	bound := func(createdAt time.Time) string {
		return fmt.Sprintf(`{%q:{"createdAt":%q}}`, id, createdAt.UTC().Format(time.RFC3339))
	}
	for _, tt := range []struct {
		name     string
		phase    agents.SandboxPhase
		bindings string
		expire   string
		replicas int32
		wantKept bool
	}{
		{name: "failed", phase: agents.SandboxFailed, bindings: "{}", replicas: 1},
		{name: "succeeded", phase: agents.SandboxSucceeded, bindings: "{}", replicas: 1},
		{name: "scaled to zero", phase: agents.SandboxFailed, bindings: "{}"},
		{name: "bound", phase: agents.SandboxFailed, bindings: bound(time.Now()), replicas: 1, wantKept: true},
		{name: "expired binding", phase: agents.SandboxFailed, bindings: bound(time.Now().Add(-2 * time.Hour)), expire: "1h", replicas: 1},
		{name: "malformed bindings", phase: agents.SandboxFailed, bindings: "{", replicas: 1, wantKept: true},
		{name: "not terminal", phase: agents.SandboxPending, bindings: "{}", replicas: 1, wantKept: true},
	} {
		for _, affinity := range []string{bestEffortAffinity, strictAffinity} {
			t.Run(tt.name+"/"+affinity, func(t *testing.T) {
				parent := serving(tt.replicas)
				parent.Spec.SessionPolicy.Affinity = affinity
				parent.Spec.SessionPolicy.ExpireAfterCreation = tt.expire
				box := member(parent, "source")
				box.Finalizers = []string{sessionbinding.SessionRetentionFinalizer}
				box.Status.Phase = tt.phase
				box.Annotations = map[string]string{sessionbinding.BindingsAnnotation: tt.bindings}
				c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent, box).Build()
				r := NewReconciler(c)
				for range 4 {
					reconcile(t, r, parent)
				}
				err := c.Get(t.Context(), client.ObjectKeyFromObject(box), &agents.Sandbox{})
				if tt.wantKept {
					require.NoError(t, err)
				} else {
					require.True(t, apierrors.IsNotFound(err), "terminal member was not deleted: %v", err)
				}
				var members agents.SandboxList
				require.NoError(t, c.List(t.Context(), &members))
				live := int32(0)
				for i := range members.Items {
					if effectiveMember(parent, &members.Items[i]) {
						live++
					}
				}
				require.Equal(t, tt.replicas, live)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
				require.Nil(t, meta.FindStatusCondition(parent.Status.Conditions, agents.SessionServiceConditionDrainBlocked))
			})
		}
	}
}

func TestTerminalMemberDeleteKeepsConcurrentBinding(t *testing.T) {
	parent := serving(1)
	box := member(parent, "source")
	box.Status.Phase = agents.SandboxFailed
	c := indexedClientBuilder(testScheme(t)).WithObjects(parent, box).Build()
	var stale agents.SandboxList
	require.NoError(t, c.List(t.Context(), &stale))
	// Another writer binds a Session after the controller took its snapshot.
	var current agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), &current))
	var err error
	current.Annotations, err = sessionbinding.Encode(current.Annotations, sessionbinding.Bindings{
		"000000000000000session": {CreatedAt: "2026-11-18T10:00:00Z"},
	})
	require.NoError(t, err)
	require.NoError(t, c.Update(t.Context(), &current))

	_, _, err = NewReconciler(c).finishRetiringMembers(t.Context(), parent, stale.Items, nil)
	require.True(t, apierrors.IsConflict(err), "stale delete must conflict: %v", err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), &current))
	require.True(t, current.DeletionTimestamp.IsZero())
}

func TestDrainFailureDoesNotBlockOtherMembers(t *testing.T) {
	parent := serving(1)
	broken, healthy := member(parent, "broken"), member(parent, "healthy")
	broken.Annotations = map[string]string{
		sessionbinding.StateAnnotation:    stateDraining,
		sessionbinding.BindingsAnnotation: "invalid-bindings",
	}
	healthy.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(parent, broken, healthy).Build()
	_, _, err := NewReconciler(c).finishRetiringMembers(t.Context(), parent, []agents.Sandbox{*broken, *healthy}, nil)
	require.ErrorContains(t, err, broken.Name)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(broken), broken))
	require.True(t, broken.DeletionTimestamp.IsZero())
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(healthy), healthy))
	require.False(t, healthy.DeletionTimestamp.IsZero(), "another member's invalid bindings must not block conditional DELETE")
	require.Equal(t, stateDraining, healthy.Annotations[sessionbinding.StateAnnotation])
}

func TestDeletingBestEffortMemberMigratesBeforeFinalizerRelease(t *testing.T) {
	parent := serving(1)
	source, target := member(parent, "source"), member(parent, "target")
	readyRetentionMember(target)
	// The source Pod may already be gone; migration only needs the retained CR.
	const id = "000000000000000000000s"
	const createdAt = "2026-11-18T10:00:00Z"
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {CreatedAt: createdAt}})
	require.NoError(t, err)
	now := metav1.Now()
	source.DeletionTimestamp = &now
	c := indexedClientBuilder(testScheme(t)).
		WithStatusSubresource(parent).WithObjects(parent, source, target).Build()
	r := NewReconciler(c)

	require.Equal(t, writeObservationBackstop, reconcile(t, r, parent).RequeueAfter)
	var currentSource agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &currentSource))
	sourceRecords, err := sessionbinding.Decode(currentSource.Annotations)
	require.NoError(t, err)
	require.Empty(t, sourceRecords, "Session processing can journal and migrate in one reconcile")
	require.True(t, hasSessionRetention(&currentSource), "migration must finish before releasing retention")
	var currentTarget agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), &currentTarget))
	records, err := sessionbinding.Decode(currentTarget.Annotations)
	if err != nil || records[id] != (sessionbinding.Record{CreatedAt: createdAt}) {
		t.Fatalf("target binding=%v err=%v", records, err)
	}
	// No watch events are delivered by the fake client. The scheduled pass observes the empty source and releases it.
	require.Equal(t, writeObservationBackstop, reconcile(t, r, parent).RequeueAfter)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{})))
}

func TestDeletingMemberRetentionWaitsForCapacityOrExpiry(t *testing.T) {
	for _, mode := range []string{"full target", "no surviving target"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(1)
			limit := int32(1)
			parent.Spec.SessionPolicy.MaxSessionsPerSandbox = &limit
			if mode == "no surviving target" {
				*parent.Spec.Replicas = 0
			}
			source := member(parent, "source")
			now := metav1.Now()
			source.DeletionTimestamp = &now
			const id = "000000000000000000000s"
			record := sessionbinding.Record{CreatedAt: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			target := member(parent, "target")
			readyRetentionMember(target)
			target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{"000000000000000000000t": record})
			require.NoError(t, err)
			objects := []client.Object{parent, source}
			if mode == "full target" {
				objects = append(objects, target)
			}
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(objects...).Build()
			r := NewReconciler(c)
			recorder := clientrecord.NewFakeRecorder(16)
			r.recorder = recorder
			for range 3 {
				reconcile(t, r, parent)
			}
			var retained agents.Sandbox
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &retained))
			records, err := sessionbinding.Decode(retained.Annotations)
			require.NoError(t, err)
			require.Equal(t, sessionbinding.Moving, records[id].Phase)
			require.True(t, hasSessionRetention(&retained))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			blocked := meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked")
			require.NotNil(t, blocked)
			cause := "no Ready migration target"
			if mode == "full target" {
				cause = "Ready migration targets have no free session slots"
			}
			require.Contains(t, blocked.Message, source.Name)
			require.Contains(t, blocked.Message, cause)
			require.Len(t, recorder.Events, 1)
			require.Equal(t, "Warning DrainBlocked "+blocked.Reason+": "+blocked.Message, <-recorder.Events)
			// A persisted older timestamp makes this independent of wall-clock precision.
			blocked.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
			require.NoError(t, c.Status().Update(t.Context(), parent))
			transition := blocked.LastTransitionTime
			require.Zero(t, reconcile(t, r, parent).RequeueAfter, "capacity changes wake blocked migration through the member watch")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			require.Equal(t, transition, meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked").LastTransitionTime)

			if mode == "full target" {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
				target.Annotations, err = sessionbinding.Encode(target.Annotations, nil)
				require.NoError(t, err)
				require.NoError(t, c.Update(t.Context(), target))
			} else {
				parent.Spec.SessionPolicy.ExpireAfterCreation = time.Hour.String()
				require.NoError(t, c.Update(t.Context(), parent))
			}
			// Restart discards local state; persisted records and finalizers resume progress.
			r = NewReconciler(c)
			r.recorder = recorder
			for range 4 {
				reconcile(t, r, parent)
			}
			require.Len(t, recorder.Events, 1)
			require.Contains(t, <-recorder.Events, "Normal RetentionReleased")
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{})))
			if mode == "full target" {
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
				records, err = sessionbinding.Decode(target.Annotations)
				require.NoError(t, err)
				require.Equal(t, record, records[id])
			}
		})
	}
}

func TestDrainWarningFollowsCommittedTransitions(t *testing.T) {
	parent := serving(1)
	c := indexedClientBuilder(testScheme(t)).WithStatusSubresource(parent).WithObjects(parent).Build()
	r := NewReconciler(c)
	recorder := clientrecord.NewFakeRecorder(16)
	r.recorder = recorder
	apply := func(names []string, waits map[string]string, failure error, wantEvent bool) {
		t.Helper()
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
		status := parent.Status.DeepCopy()
		updateDrainCondition(parent, status, names, waits, failure)
		require.NoError(t, r.updateStatus(t.Context(), parent, status))
		if wantEvent {
			require.Len(t, recorder.Events, 1)
			require.Contains(t, <-recorder.Events, "Warning DrainBlocked")
		}
		require.Empty(t, recorder.Events)
	}
	apply([]string{"a"}, map[string]string{"a": "no Ready target"}, nil, true)
	apply([]string{"b", "a"}, map[string]string{"a": "no Ready target", "b": "no Ready target"}, nil, false)
	apply([]string{"a"}, map[string]string{"a": "target full"}, nil, true)
	apply(nil, nil, errors.New("write conflict"), true)
	apply(nil, nil, errors.New("write conflict"), false)
	apply(nil, nil, nil, false)

	// A writer using the old parent RV cannot announce a new transition.
	status := parent.Status.DeepCopy()
	setDrainBlocked(status, parent, agents.SessionServiceDrainReasonExpiryPending, "waiting for release")
	require.True(t, apierrors.IsConflict(r.updateStatus(t.Context(), parent, status)))
	require.Empty(t, recorder.Events)
	apply([]string{"a"}, map[string]string{"a": "target full"}, nil, true)
}

func TestDrainBlockedConditionIgnoresMemberOrder(t *testing.T) {
	for _, affinity := range []string{strictAffinity, bestEffortAffinity} {
		t.Run(affinity, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = affinity
			a, b, c, d := member(parent, "a"), member(parent, "b"), member(parent, "c"), member(parent, "d")
			for _, box := range []*agents.Sandbox{a, b, c, d} {
				box.Annotations = map[string]string{sessionbinding.StateAnnotation: stateDraining,
					sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-19T00:00:00Z"}}`}
			}
			r := NewReconciler(fake.NewClientBuilder().WithScheme(testScheme(t)).Build())
			status := &agents.SessionServiceStatus{}
			for i, boxes := range [][]agents.Sandbox{{*a, *b, *c, *d}, {*d, *c, *b, *a}} {
				previous := status.DeepCopy()
				names, changed, err := r.finishRetiringMembers(t.Context(), parent, boxes, nil)
				updateDrainCondition(parent, status, names, nil, err)
				require.NoError(t, err)
				require.False(t, changed)
				blocked := meta.FindStatusCondition(status.Conditions, agents.SessionServiceConditionDrainBlocked)
				require.NotNil(t, blocked)
				require.Contains(t, blocked.Message, ": 4 (a, b, c)")
				if i > 0 {
					require.Equal(t, previous, status)
				}
			}
		})
	}
}

func TestDrainConditionClearsWhenRetentionIsReleased(t *testing.T) {
	parent := serving(0)
	blocked := metav1.Condition{
		Type: "DrainBlocked", Status: metav1.ConditionTrue,
		Reason: "SessionMigrationPending", Message: "waiting for Session migration",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second)),
	}
	parent.Status.Conditions = []metav1.Condition{blocked}
	box := member(parent, "source")
	box.Finalizers = append(box.Finalizers, "test/retain")
	now := metav1.Now()
	box.DeletionTimestamp = &now
	c := indexedClientBuilder(testScheme(t)).
		WithStatusSubresource(parent).WithObjects(parent, box).Build()
	r := NewReconciler(c)

	// Empty bindings no longer block retirement once retention is released.
	require.Equal(t, writeObservationBackstop, reconcile(t, r, parent).RequeueAfter)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	condition := meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked")
	require.Nil(t, condition)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	require.False(t, hasSessionRetention(box))
	require.False(t, box.DeletionTimestamp.IsZero())

	// The next observation confirms retention is gone, even if another finalizer remains.
	require.Zero(t, reconcile(t, r, parent).RequeueAfter)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	require.Nil(t, meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked"))
}

func TestMemberFinalizerErrorDoesNotBlockReplicaIntentAndRetries(t *testing.T) {
	for _, mode := range []string{"conflict", "concurrent binding", "missing", "unknown", "partial success", "committed response lost"} {
		t.Run(mode, func(t *testing.T) {
			parent := serving(0)
			failed, live := member(parent, "b-failed"), member(parent, "c-live")
			now := metav1.Now()
			failed.DeletionTimestamp = &now
			failure := errors.New("finalizer response lost")
			var writeErr error = failure
			if mode == "conflict" {
				writeErr = apierrors.NewConflict(agents.Resource("sandboxes"), failed.Name, failure)
			} else if mode == "missing" {
				writeErr = apierrors.NewNotFound(agents.Resource("sandboxes"), failed.Name)
			}
			objects := []client.Object{parent, failed, live}
			if mode == "partial success" {
				completed := member(parent, "a-completed")
				completed.DeletionTimestamp = &now
				objects = append(objects, completed)
			}
			inject := true
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if inject && obj.GetName() == failed.Name {
						if mode == "concurrent binding" {
							if err := c.Get(ctx, client.ObjectKeyFromObject(failed), failed); err != nil {
								return err
							}
							failed.Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-18T10:00:00Z"}}`}
							if err := c.Update(ctx, failed); err != nil {
								return err
							}
							return c.Patch(ctx, obj, patch, opts...)
						}
						if mode == "committed response lost" {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
						}
						return writeErr
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := NewReconciler(c)
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			if mode == "concurrent binding" {
				require.True(t, apierrors.IsConflict(err))
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(failed), failed))
				records, err := sessionbinding.Decode(failed.Annotations)
				require.NoError(t, err)
				require.Len(t, records, 1)
				require.True(t, hasSessionRetention(failed))
				// Invalidate the concurrent binding before retrying the release.
				failed.Annotations[sessionbinding.BindingsAnnotation] = "{}"
				require.NoError(t, c.Update(t.Context(), failed))
			} else if mode == "missing" {
				require.NoError(t, err, "already-missing members need no retention retry")
				require.Equal(t, writeObservationBackstop, result.RequeueAfter)
			} else {
				require.ErrorIs(t, err, writeErr)
			}
			if mode != "missing" {
				require.Zero(t, result.RequeueAfter)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live))
			require.True(t, live.DeletionTimestamp.IsZero(), "replica decisions must not issue DELETE")
			require.Equal(t, stateDraining, live.Annotations[sessionbinding.StateAnnotation], "finalizer failure must not block independent retirement intent")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			require.Equal(t, int32(1), parent.Status.Replicas, "status must still be updated")
			if mode != "missing" {
				blocked := meta.FindStatusCondition(parent.Status.Conditions, "DrainBlocked")
				require.NotNil(t, blocked)
				require.Contains(t, blocked.Message, failed.Name)
				if mode != "concurrent binding" {
					require.Contains(t, blocked.Message, writeErr.Error())
				}
			}
			if mode == "partial success" {
				err := c.Get(t.Context(), client.ObjectKey{Namespace: parent.Namespace, Name: "a-completed"}, &agents.Sandbox{})
				require.True(t, apierrors.IsNotFound(err), "successful finalizer releases must be preserved")
			}
			inject = false
			reconcile(t, r, parent)
			err = c.Get(t.Context(), client.ObjectKeyFromObject(failed), &agents.Sandbox{})
			require.True(t, apierrors.IsNotFound(err), "retry must finish without replaying successful releases")
		})
	}
}

func TestStrictDeletingMemberWaitsForSessionInvalidation(t *testing.T) {
	for _, resolution := range []string{"expiry", "explicit invalidation", "moving binding expiry"} {
		t.Run(resolution, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = "Strict"
			parent.Spec.SessionPolicy.ExpireAfterCreation = time.Hour.String()
			source := member(parent, "source")
			readyRetentionMember(source)
			target := member(parent, "target")
			readyRetentionMember(target)
			const id = "000000000000000000000s"
			record := sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339)}
			if resolution == "moving binding expiry" {
				record.Phase = sessionbinding.Moving
				record.TargetSandboxUID = string(target.UID)
			}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			now := metav1.Now()
			source.DeletionTimestamp = &now
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, source, target).Build()
			r := NewReconciler(c)

			for range 3 {
				reconcile(t, r, parent)
			}
			var current agents.Sandbox
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &current))
			records, err := sessionbinding.Decode(current.Annotations)
			if err != nil || records[id] != record || !hasSessionRetention(&current) {
				t.Fatalf("Strict deletion changed or released a live binding: records=%v finalizers=%v err=%v", records, current.Finalizers, err)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), target))
			targetRecords, err := sessionbinding.Decode(target.Annotations)
			require.NoError(t, err)
			require.Empty(t, targetRecords, "Strict must not migrate to an eligible target")
			var currentParent agents.SessionService
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), &currentParent))
			blocked := meta.FindStatusCondition(currentParent.Status.Conditions, "DrainBlocked")
			if blocked == nil {
				t.Fatal("Strict deletion did not report its expiry wait")
			}
			transition := blocked.LastTransitionTime
			reconcile(t, r, parent)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), &currentParent))
			if next := meta.FindStatusCondition(currentParent.Status.Conditions, "DrainBlocked"); next == nil || !next.LastTransitionTime.Equal(&transition) {
				t.Fatalf("unchanged block reset its transition time: before=%v after=%v", transition, next)
			}
			if resolution != "explicit invalidation" {
				records[id] = sessionbinding.Record{CreatedAt: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)}
			} else {
				delete(records, id)
			}
			current.Annotations, err = sessionbinding.Encode(current.Annotations, records)
			require.NoError(t, err)
			require.NoError(t, c.Update(t.Context(), &current))
			for range 3 {
				reconcile(t, r, parent)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{}); !apierrors.IsNotFound(err) {
				t.Fatalf("resolved Strict member retained: %v", err)
			}
		})
	}
}

func TestStrictRetiringDuplicateRetainsBindingUntilExpiry(t *testing.T) {
	for _, state := range []string{"deleting", "draining"} {
		t.Run(state, func(t *testing.T) {
			parent := serving(1)
			parent.Spec.SessionPolicy.Affinity = "Strict"
			source, target := member(parent, "source"), member(parent, "target")
			readyRetentionMember(source)
			readyRetentionMember(target)
			if state == "deleting" {
				now := metav1.Now()
				source.DeletionTimestamp = &now
			}
			const id = "000000000000000000000s"
			record := sessionbinding.Record{CreatedAt: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			if state == "draining" {
				source.Annotations[sessionbinding.StateAnnotation] = stateDraining
			}
			require.NoError(t, err)
			target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			c := indexedClientBuilder(testScheme(t)).
				WithStatusSubresource(parent).WithObjects(parent, source, target).Build()
			r := NewReconciler(c)
			for range 3 {
				reconcile(t, r, parent)
			}
			var retained agents.Sandbox
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &retained))
			records, err := sessionbinding.Decode(retained.Annotations)
			require.NoError(t, err)
			require.Equal(t, record, records[id], "duplicate repair must not invalidate a Strict source")
			require.True(t, hasSessionRetention(&retained))

			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			parent.Spec.SessionPolicy.ExpireAfterCreation = time.Hour.String()
			require.NoError(t, c.Update(t.Context(), parent))
			for range 4 {
				reconcile(t, r, parent)
			}
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{})))
		})
	}
}

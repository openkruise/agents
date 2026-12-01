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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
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

func readyRetentionMember(box *agents.Sandbox) {
	box.Status.Phase = agents.SandboxRunning
	box.Status.PodInfo.PodIP = "10.0.0.2"
	box.Status.Conditions = []metav1.Condition{{Type: string(agents.SandboxConditionReady), Status: metav1.ConditionTrue}}
}

func TestDeletingBestEffortMemberMigratesBeforeFinalizerRelease(t *testing.T) {
	parent := serving(1)
	source, target := member(parent, "source"), member(parent, "target")
	readyRetentionMember(target)
	// The source Pod may already be gone; migration only needs the retained CR.
	source.Status = agents.SandboxStatus{Phase: agents.SandboxTerminating}
	const id = "000000000000000000000s"
	const createdAt = "2026-11-18T10:00:00Z"
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {CreatedAt: createdAt}})
	require.NoError(t, err)
	now := metav1.Now()
	source.DeletionTimestamp = &now
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
		WithStatusSubresource(parent).WithObjects(parent, source, target).Build()
	r := NewReconciler(c)

	require.Equal(t, fastObservationDelay, reconcile(t, r, parent).RequeueAfter)
	var currentSource agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &currentSource))
	records, err := sessionbinding.Decode(currentSource.Annotations)
	if err != nil || records[id].Phase != sessionbinding.Moving || !hasSessionRetention(&currentSource) {
		t.Fatalf("deleting source was not retained with a migration journal: records=%v finalizers=%v err=%v", records, currentSource.Finalizers, err)
	}

	require.Equal(t, fastObservationDelay, reconcile(t, r, parent).RequeueAfter)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(source), &currentSource))
	sourceRecords, err := sessionbinding.Decode(currentSource.Annotations)
	require.NoError(t, err)
	require.Empty(t, sourceRecords)
	require.True(t, hasSessionRetention(&currentSource), "migration must finish before releasing retention")
	var currentTarget agents.Sandbox
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(target), &currentTarget))
	records, err = sessionbinding.Decode(currentTarget.Annotations)
	if err != nil || records[id] != (sessionbinding.Record{CreatedAt: createdAt}) {
		t.Fatalf("target binding=%v err=%v", records, err)
	}
	require.Equal(t, fastObservationDelay, reconcile(t, r, parent).RequeueAfter)
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{})))
}

func TestConfirmedTargetCompletesMigrationAfterBecomingNotReady(t *testing.T) {
	parent := serving(1)
	source, target := member(parent, "source"), member(parent, "target")
	readyRetentionMember(source)
	readyRetentionMember(target)
	const id = "000000000000000000000s"
	const createdAt = "2026-11-18T10:00:00Z"
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {
		CreatedAt: createdAt, Phase: sessionbinding.Moving, TargetSandboxUID: string(target.UID),
	}})
	require.NoError(t, err)
	target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: {CreatedAt: createdAt}})
	require.NoError(t, err)
	now := metav1.Now()
	source.DeletionTimestamp = &now
	target.Status.Conditions = nil
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
		WithStatusSubresource(parent).WithObjects(parent, source, target).Build()

	for range 3 {
		reconcile(t, NewReconciler(c), parent)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{}); !apierrors.IsNotFound(err) {
		t.Fatalf("confirmed NotReady target did not release source: %v", err)
	}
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
			source.Status = agents.SandboxStatus{Phase: agents.SandboxTerminating}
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
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
				WithStatusSubresource(parent).WithObjects(objects...).Build()
			r := NewReconciler(c)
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
			blocked := meta.FindStatusCondition(parent.Status.Conditions, "ScaleDownBlocked")
			require.NotNil(t, blocked)
			// A persisted older timestamp makes this independent of wall-clock precision.
			blocked.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
			require.NoError(t, c.Status().Update(t.Context(), parent))
			transition := blocked.LastTransitionTime
			require.Equal(t, slowObservationDelay, reconcile(t, r, parent).RequeueAfter)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			require.Equal(t, transition, meta.FindStatusCondition(parent.Status.Conditions, "ScaleDownBlocked").LastTransitionTime)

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
			for range 4 {
				reconcile(t, r, parent)
			}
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

func TestDeletionConditionWaitsForFinalizerObservation(t *testing.T) {
	parent := serving(0)
	blocked := metav1.Condition{
		Type: "ScaleDownBlocked", Status: metav1.ConditionTrue,
		Reason: "SessionMigrationPending", Message: "waiting for Session migration",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second)),
	}
	parent.Status.Conditions = []metav1.Condition{blocked}
	box := member(parent, "source")
	box.Finalizers = append(box.Finalizers, "test/retain")
	now := metav1.Now()
	box.DeletionTimestamp = &now
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
		WithStatusSubresource(parent).WithObjects(parent, box).Build()
	r := NewReconciler(c)

	// Empty bindings do not clear the condition while retention is still observed.
	require.Equal(t, fastObservationDelay, reconcile(t, r, parent).RequeueAfter)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	condition := meta.FindStatusCondition(parent.Status.Conditions, "ScaleDownBlocked")
	require.NotNil(t, condition)
	require.Equal(t, blocked, *condition)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	require.False(t, hasSessionRetention(box))
	require.False(t, box.DeletionTimestamp.IsZero())

	// The next observation confirms retention is gone, even if another finalizer remains.
	require.Zero(t, reconcile(t, r, parent).RequeueAfter)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
	require.Nil(t, meta.FindStatusCondition(parent.Status.Conditions, "ScaleDownBlocked"))
}

func TestMemberFinalizerErrorStopsReconcileAndRetries(t *testing.T) {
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
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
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
				require.True(t, apierrors.IsConflict(err), "concurrent binding must prevent finalizer release: %v", err)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(failed), failed))
				records, err := sessionbinding.Decode(failed.Annotations)
				require.NoError(t, err)
				require.Len(t, records, 1)
				require.True(t, hasSessionRetention(failed))
				// Invalidate the concurrent binding before retrying the release.
				failed.Annotations[sessionbinding.BindingsAnnotation] = "{}"
				require.NoError(t, c.Update(t.Context(), failed))
			} else {
				require.ErrorIs(t, err, writeErr)
			}
			require.Equal(t, ctrl.Result{}, result, "return errors for rate-limited retry")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live))
			require.True(t, live.DeletionTimestamp.IsZero(), "finalizer failure must stop capacity changes")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), parent))
			require.Equal(t, int32(1), parent.Status.Replicas, "status must still be updated")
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

func TestDeletingMemberUnknownTargetWriteRetainsFinalizer(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "unknown write without commit"
		if committed {
			name = "committed response lost"
		}
		t.Run(name, func(t *testing.T) {
			parent := serving(1)
			source, target := member(parent, "source"), member(parent, "target")
			source.Status = agents.SandboxStatus{Phase: agents.SandboxTerminating}
			readyRetentionMember(target)
			now := metav1.Now()
			source.DeletionTimestamp = &now
			const id = "000000000000000000000s"
			record := sessionbinding.Record{CreatedAt: time.Now().UTC().Format(time.RFC3339)}
			var err error
			source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
			require.NoError(t, err)
			base := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
				WithStatusSubresource(parent).WithObjects(parent, source, target).Build()
			r := NewReconciler(base)
			reconcile(t, r, parent)
			unknown := true
			c := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if unknown && obj.GetName() == target.Name {
					if committed {
						if err := underlying.Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
					}
					return context.DeadlineExceeded
				}
				return underlying.Patch(ctx, obj, patch, opts...)
			}})
			r = NewReconciler(c)
			_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			var retained agents.Sandbox
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(source), &retained))
			records, err := sessionbinding.Decode(retained.Annotations)
			require.NoError(t, err)
			require.Equal(t, sessionbinding.Moving, records[id].Phase)
			require.True(t, hasSessionRetention(&retained))
			unknown = false
			r = NewReconciler(c)
			for range 4 {
				reconcile(t, r, parent)
			}
			require.True(t, apierrors.IsNotFound(base.Get(t.Context(), client.ObjectKeyFromObject(source), &agents.Sandbox{})))
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(target), target))
			records, err = sessionbinding.Decode(target.Annotations)
			require.NoError(t, err)
			require.Equal(t, record, records[id])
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
			c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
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
			blocked := meta.FindStatusCondition(currentParent.Status.Conditions, "ScaleDownBlocked")
			if blocked == nil {
				t.Fatal("Strict deletion did not report its expiry wait")
			}
			transition := blocked.LastTransitionTime
			reconcile(t, r, parent)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(parent), &currentParent))
			if next := meta.FindStatusCondition(currentParent.Status.Conditions, "ScaleDownBlocked"); next == nil || !next.LastTransitionTime.Equal(&transition) {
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

func TestStrictDeletingDuplicateRetainsBindingUntilExpiry(t *testing.T) {
	parent := serving(1)
	parent.Spec.SessionPolicy.Affinity = "Strict"
	source, target := member(parent, "source"), member(parent, "target")
	readyRetentionMember(source)
	readyRetentionMember(target)
	now := metav1.Now()
	source.DeletionTimestamp = &now
	const id = "000000000000000000000s"
	record := sessionbinding.Record{CreatedAt: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)}
	var err error
	source.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
	require.NoError(t, err)
	target.Annotations, err = sessionbinding.Encode(nil, sessionbinding.Bindings{id: record})
	require.NoError(t, err)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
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
}

func TestParentDeletionAfterUnknownMemberCreate(t *testing.T) {
	parent := serving(1)
	base := fake.NewClientBuilder().WithScheme(testScheme(t)).WithIndex(&appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID).
		WithStatusSubresource(parent).WithObjects(parent).Build()
	lost := errors.New("member create response unknown")
	var childKey client.ObjectKey
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			if box, ok := obj.(*agents.Sandbox); ok {
				childKey = client.ObjectKeyFromObject(box)
				return lost
			}
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if boxes, ok := list.(*agents.SandboxList); ok {
				boxes.Items = nil
			}
			return nil
		},
	})
	r := NewReconciler(c)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	_, err := r.Reconcile(t.Context(), req)
	require.ErrorIs(t, err, lost)

	var child agents.Sandbox
	require.NoError(t, base.Get(t.Context(), childKey, &child))
	require.True(t, hasSessionRetention(&child), "the unknown committed Create must already be protected")

	require.NoError(t, base.Delete(t.Context(), parent))
	// SessionService has no parent finalizer: its owner reference delegates
	// collection to Kubernetes even when a just-created child is still hidden.
	require.True(t, apierrors.IsNotFound(base.Get(t.Context(), req.NamespacedName, &agents.SessionService{})))
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, base.Get(t.Context(), childKey, &child))
	require.True(t, hasSessionRetention(&child))
}

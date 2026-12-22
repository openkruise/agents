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

package sandbox

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

func newSandboxEventHandlerQueue(t *testing.T) workqueue.TypedRateLimitingInterface[reconcile.Request] {
	t.Helper()
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	t.Cleanup(q.ShutDown)
	return q
}

func TestSandboxEventHandler_Create(t *testing.T) {
	q := newSandboxEventHandlerQueue(t)
	sb := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sbx-create", Namespace: "ns-create"}}

	(&SandboxEventHandler{}).Create(context.Background(), event.TypedCreateEvent[client.Object]{Object: sb}, q)

	assert.Equal(t, 1, q.Len())
	item, _ := q.Get()
	assert.Equal(t, types.NamespacedName{Namespace: "ns-create", Name: "sbx-create"}, item.NamespacedName)
	q.Done(item)
}

func TestSandboxEventHandler_Update(t *testing.T) {
	q := newSandboxEventHandlerQueue(t)
	sb := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sbx-update", Namespace: "ns-update"}}

	(&SandboxEventHandler{}).Update(context.Background(), event.TypedUpdateEvent[client.Object]{ObjectNew: sb}, q)

	assert.Equal(t, 1, q.Len())
	item, _ := q.Get()
	assert.Equal(t, types.NamespacedName{Namespace: "ns-update", Name: "sbx-update"}, item.NamespacedName)
	q.Done(item)
}

func TestSandboxEventHandler_ReclaimPriority(t *testing.T) {
	q := priorityqueue.New[reconcile.Request]("")
	defer q.ShutDown()
	h := &SandboxEventHandler{}
	box := pausedReclaimSandbox()
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(box)}
	// A normal enqueue from For(Sandbox) must not mask the first wake.
	h.Create(t.Context(), event.CreateEvent{Object: reclaimTestSandbox("bulk")}, q)
	q.Add(req)
	h.Update(t.Context(), event.UpdateEvent{ObjectNew: box}, q)
	item, priority, _ := q.GetWithPriority()
	q.Done(item)
	require.Equal(t, req, item)
	require.Positive(t, priority)
	require.Equal(t, 1, q.Len())
	item, priority, _ = q.GetWithPriority()
	q.Done(item)
	require.Equal(t, "bulk", item.Name)
	require.Zero(t, priority)

	for _, tc := range []struct {
		name     string
		phase    agentsv1alpha1.SandboxPhase
		reason   string
		pending  agentsv1alpha1.SandboxConditionType
		wantHigh bool
	}{
		{"initial retry", agentsv1alpha1.SandboxResuming, agentsv1alpha1.SandboxResumeReasonCreatePod, "", true},
		{"adopting", agentsv1alpha1.SandboxResuming, agentsv1alpha1.SandboxResumeReasonReclaimAdopt, "", true},
		{"no stock", agentsv1alpha1.SandboxResuming, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, "", false},
		{"cold start", agentsv1alpha1.SandboxResuming, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, "", false},
		{"batch upgrade", agentsv1alpha1.SandboxUpgrading, agentsv1alpha1.SandboxResumeReasonReclaimAdopt, "", false},
		{"initializing", agentsv1alpha1.SandboxRunning, agentsv1alpha1.SandboxResumeReasonReclaimDrift, agentsv1alpha1.RuntimeInitialized, true},
		{"post resume", agentsv1alpha1.SandboxRunning, agentsv1alpha1.SandboxResumeReasonReclaimAdopt, agentsv1alpha1.SandboxConditionPostResumeHook, true},
		{"cold initialization", agentsv1alpha1.SandboxRunning, agentsv1alpha1.SandboxResumeReasonResumePod, agentsv1alpha1.RuntimeInitialized, false},
		{"delivered", agentsv1alpha1.SandboxRunning, agentsv1alpha1.SandboxResumeReasonReclaimAdopt, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resumed := metav1.Condition{Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionFalse, Reason: tc.reason}
			if tc.phase == agentsv1alpha1.SandboxRunning {
				resumed.Status = metav1.ConditionTrue
			}
			sb := box.DeepCopy()
			sb.Status.Phase = tc.phase
			sb.Status.Conditions = []metav1.Condition{resumed}
			if tc.pending != "" {
				sb.Status.Conditions = append(sb.Status.Conditions, metav1.Condition{Type: string(tc.pending), Status: metav1.ConditionFalse, Reason: "Pending"})
			}
			h.Create(t.Context(), event.CreateEvent{Object: sb}, q)
			require.Equal(t, 1, q.Len())
			key, got, _ := q.GetWithPriority()
			q.Done(key)
			assert.Equal(t, req, key)
			assert.Equal(t, tc.wantHigh, got > 0)
		})
	}
}

func TestSandboxEventHandler_Delete(t *testing.T) {
	tests := []struct {
		name            string
		trackStart      bool
		deleteTimestamp bool
		wantDuration    bool
		wantTotalIncr   float64
	}{
		{
			name:          "delete event records the deletion exactly once",
			trackStart:    true,
			wantDuration:  true,
			wantTotalIncr: 1,
		},
		{
			name:            "delete timestamp without preceding reconcile observes duration",
			deleteTimestamp: true,
			wantDuration:    true,
			wantTotalIncr:   1,
		},
		{
			name:          "delete without a tracked start counts but observes no duration",
			trackStart:    false,
			wantDuration:  false,
			wantTotalIncr: 1,
		},
	}

	base := time.Date(2026, time.October, 16, 12, 0, 0, 0, time.UTC)

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := "sbx-handler-ns"
			name := fmt.Sprintf("sbx-handler-%d", i)
			uid := types.UID("uid-" + name)
			key := sandboxLifecycleKey(ns, name, string(uid))
			t.Cleanup(func() { deletionStartTimes.Delete(key) })

			if tt.trackStart {
				// Simulate a reconcile that stored the deletion start time.
				deletionStartTimes.Store(key, base)
			}

			beforeCount := histogramSampleCount(t, sandboxDeleteDuration, ns)
			beforeTotal := counterValue(t, sandboxDeleteTotal, ns, "success")

			q := newSandboxEventHandlerQueue(t)
			sb := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: uid}}
			if tt.deleteTimestamp {
				stamp := metav1.NewTime(time.Now().Add(-time.Minute))
				sb.DeletionTimestamp = &stamp
			}
			(&SandboxEventHandler{}).Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: sb}, q)

			// The handler enqueues the deleted sandbox like the watch it replaced.
			assert.Equal(t, 1, q.Len())
			item, _ := q.Get()
			assert.Equal(t, types.NamespacedName{Namespace: ns, Name: name}, item.NamespacedName)
			q.Done(item)

			// One Delete event increments the counter exactly once.
			assert.Equal(t, tt.wantTotalIncr, counterValue(t, sandboxDeleteTotal, ns, "success")-beforeTotal,
				"sandbox_delete_total delta")

			afterCount := histogramSampleCount(t, sandboxDeleteDuration, ns)
			if tt.wantDuration {
				assert.Equal(t, beforeCount+1, afterCount, "deletion duration sample count")
			} else {
				assert.Equal(t, beforeCount, afterCount, "deletion duration sample count")
			}

			// The tracked start is consumed either way, so a replayed event cannot
			// observe the same deletion twice.
			_, stillExists := deletionStartTimes.Load(key)
			assert.False(t, stillExists, "deletionStartTimes entry should be consumed")
		})
	}
}

func TestSessionServiceDeletionHandler(t *testing.T) {
	for _, tc := range []struct {
		name        string
		event       string
		wasDeleting bool
		deleting    bool
		enqueue     bool
	}{
		{name: "create ignored", event: "create"},
		{name: "ordinary update ignored", event: "update"},
		{name: "deletion starts", event: "update", deleting: true, enqueue: true},
		{name: "already deleting update ignored", event: "update", wasDeleting: true, deleting: true},
		{name: "final delete", event: "delete", enqueue: true},
		{name: "generic ignored", event: "generic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			parent := &agentsv1alpha1.SessionService{ObjectMeta: metav1.ObjectMeta{
				Name: "service", Namespace: "test", UID: "service-uid", Finalizers: []string{"test/keep"},
			}}
			now := metav1.Now()
			old := parent.DeepCopy()
			if tc.wasDeleting {
				old.DeletionTimestamp = &now
			}
			if tc.deleting {
				parent.DeletionTimestamp = &now
			}
			active := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Name: "active", Namespace: parent.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, agentsv1alpha1.GroupVersion.WithKind("SessionService"))},
			}}
			retained := active.DeepCopy()
			retained.Name = "retained"
			retained.DeletionTimestamp = &now
			retained.Finalizers = []string{"test/keep", sessionbinding.SessionRetentionFinalizer}
			retained.Annotations = map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-29T00:00:00Z"}}`}
			otherOwner := active.DeepCopy()
			otherOwner.Name = "other-owner"
			otherOwner.OwnerReferences[0].UID = "other-service-uid"
			otherNamespace := active.DeepCopy()
			otherNamespace.Namespace = "other"
			objects := []client.Object{active, retained, otherOwner, otherNamespace}
			if tc.event != "delete" {
				objects = append(objects, parent)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithIndex(&agentsv1alpha1.Sandbox{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).Build()
			r := &SandboxReconciler{Client: c, controls: core.NewSandboxControl(core.SandboxControlArgs{Client: c})}
			h := r.sessionServiceDeletionHandler()
			q := newSandboxEventHandlerQueue(t)
			switch tc.event {
			case "create":
				h.Create(t.Context(), event.CreateEvent{Object: parent}, q)
			case "update":
				h.Update(t.Context(), event.UpdateEvent{ObjectOld: old, ObjectNew: parent}, q)
			case "delete":
				h.Delete(t.Context(), event.DeleteEvent{Object: parent}, q)
			case "generic":
				h.Generic(t.Context(), event.GenericEvent{Object: parent}, q)
			}
			if !tc.enqueue {
				require.Zero(t, q.Len())
				return
			}
			require.Equal(t, 2, q.Len())
			var enqueued []string
			for q.Len() > 0 {
				req, _ := q.Get()
				q.Done(req)
				enqueued = append(enqueued, req.Name)
				require.Equal(t, parent.Namespace, req.Namespace)
				if req.Name == retained.Name {
					// No Pod remains to generate another event. The parent's event
					// must reach the existing retention cleanup through Reconcile.
					_, err := r.Reconcile(t.Context(), req)
					require.NoError(t, err)
				}
			}
			require.ElementsMatch(t, []string{active.Name, retained.Name}, enqueued)
			var current agentsv1alpha1.Sandbox
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(retained), &current))
			require.Equal(t, []string{"test/keep"}, current.Finalizers)
			require.Equal(t, "{}", current.Annotations[sessionbinding.BindingsAnnotation])
		})
	}
}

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

	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

const reclaimWakePriority = 1

func enqueueSandbox(w workqueue.TypedRateLimitingInterface[reconcile.Request], box *agentsv1alpha1.Sandbox) {
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(box)}
	if q, ok := w.(priorityqueue.PriorityQueue[reconcile.Request]); ok && core.IsReclaimWake(box) {
		q.AddWithOpts(priorityqueue.AddOpts{Priority: ptr.To(reclaimWakePriority)}, req)
		return
	}
	w.Add(req)
}

// SandboxEventHandler watches Sandbox CRs. Create and Update enqueue the
// sandbox for reconciliation like handler.EnqueueRequestForObject would; Delete
// additionally records the completed deletion.
//
// The informer delivers the Delete event exactly once per object, which makes it
// the only once-per-Sandbox deletion signal: a NotFound reconcile, by contrast,
// also runs for Pod/Checkpoint events and leftover-pod creates, so counting
// deletions there over-counts.
type SandboxEventHandler struct{}

func (e *SandboxEventHandler) Create(_ context.Context, evt event.TypedCreateEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	enqueueSandbox(w, evt.Object.(*agentsv1alpha1.Sandbox))
}

func (e *SandboxEventHandler) Update(_ context.Context, evt event.TypedUpdateEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	enqueueSandbox(w, evt.ObjectNew.(*agentsv1alpha1.Sandbox))
}

func (e *SandboxEventHandler) Delete(_ context.Context, evt event.TypedDeleteEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// A missed delete that the informer only notices on relist is delivered as a
	// cache.DeletedFinalStateUnknown tombstone; controller-runtime unwraps it
	// before invoking handlers, so evt.Object is always the decoded Sandbox.
	recordSandboxDeleted(evt.Object)
	w.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(evt.Object)})
}

func (e *SandboxEventHandler) Generic(context.Context, event.TypedGenericEvent[client.Object], workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// sessionServiceDeletionHandler wakes retained members whose Pods may already
// be gone, leaving no member event to observe their service's deletion.
func (r *SandboxReconciler) sessionServiceDeletionHandler() handler.EventHandler {
	return handler.Funcs{
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero() {
				r.enqueueSessionServiceMembers(ctx, e.ObjectNew, q)
			}
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.enqueueSessionServiceMembers(ctx, e.Object, q)
		},
	}
}

func (r *SandboxReconciler) enqueueSessionServiceMembers(ctx context.Context, parent client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	var members agentsv1alpha1.SandboxList
	if err := r.List(ctx, &members, client.InNamespace(parent.GetNamespace()), client.MatchingFields{
		fieldindex.IndexNameForOwnerRefUID: string(parent.GetUID()),
	}); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list SessionService members", "sessionService", client.ObjectKeyFromObject(parent))
		return
	}
	// Include terminating members: GC does not restart their finalization.
	for i := range members.Items {
		q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&members.Items[i])})
	}
}

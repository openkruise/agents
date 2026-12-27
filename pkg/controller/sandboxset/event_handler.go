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

package sandboxset

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
)

type SandboxEventHandler struct{}

func (e *SandboxEventHandler) Create(_ context.Context, evt event.TypedCreateEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if req, ok := getSandboxSetController(evt.Object); ok {
		w.Add(req)
	}
}

func (e *SandboxEventHandler) Update(ctx context.Context, evt event.TypedUpdateEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if evt.ObjectOld == nil || evt.ObjectNew == nil {
		return
	}
	oldReq, oldOwned := getSandboxSetController(evt.ObjectOld)
	newReq, newOwned := getSandboxSetController(evt.ObjectNew)
	if !oldOwned && !newOwned {
		return
	}
	// Ownership changes (released by claim, or adopted back by recycle) must
	// requeue both sides, because the adopting write may not change the state
	// as seen from the owner side.
	if oldOwned != newOwned || oldReq != newReq {
		if oldOwned {
			w.Add(oldReq)
		}
		if newOwned {
			w.Add(newReq)
		}
	}
	oldSbx, ok := evt.ObjectOld.(*agentsv1alpha1.Sandbox)
	if !ok {
		return
	}
	newSbx, ok := evt.ObjectNew.(*agentsv1alpha1.Sandbox)
	if !ok {
		return
	}
	oldState, _ := utils.GetSandboxState(oldSbx)
	newState, _ := utils.GetSandboxState(newSbx)
	// A sandbox can stay creating while it enters or leaves Pending. Entering
	// Pending starts its pending deadline, and leaving Pending frees the startup
	// slot it occupies after a timeout.
	pendingChanged := (oldSbx.Status.Phase == agentsv1alpha1.SandboxPending) != (newSbx.Status.Phase == agentsv1alpha1.SandboxPending)
	if oldOwned && newOwned && oldReq == newReq &&
		(oldState != newState || pendingChanged || isStartupFailure(oldSbx) != isStartupFailure(newSbx)) {
		w.Add(oldReq)
	}
	if oldState == sandboxstate.Creating && newState == sandboxstate.Available {
		cond := sandboxobservation.Condition(&newSbx.Status, string(agentsv1alpha1.SandboxConditionReady))
		var afterReady, readyCost, totalCost time.Duration
		now := time.Now()
		if cond != nil {
			afterReady = now.Sub(cond.LastTransitionTime.Time)
			readyCost = cond.LastTransitionTime.Sub(newSbx.CreationTimestamp.Time)
			totalCost = now.Sub(newSbx.CreationTimestamp.Time)
		}
		logf.FromContext(ctx).Info("sandbox available", "sandbox", klog.KObj(newSbx), "now", now,
			"readyCost", readyCost, "watchedAfterReady", afterReady, "totalCost", totalCost)
	}
}

func (e *SandboxEventHandler) Delete(_ context.Context, evt event.TypedDeleteEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if req, ok := getSandboxSetController(evt.Object); ok {
		w.Add(req)
	}
}

func (e *SandboxEventHandler) Generic(context.Context, event.TypedGenericEvent[client.Object], workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func getSandboxSetController(obj metav1.Object) (reconcile.Request, bool) {
	if obj == nil {
		return reconcile.Request{}, false
	}
	controller := metav1.GetControllerOf(obj)
	if controller == nil {
		return reconcile.Request{}, false
	}

	groupVersion, err := schema.ParseGroupVersion(controller.APIVersion)
	if err != nil {
		return reconcile.Request{}, false
	}
	if controller.Kind != agentsv1alpha1.SandboxSetControllerKind.Kind || groupVersion.Group != agentsv1alpha1.SandboxSetControllerKind.GroupVersion().Group {
		return reconcile.Request{}, false
	}

	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Namespace: obj.GetNamespace(),
			Name:      controller.Name,
		},
	}
	return req, true
}

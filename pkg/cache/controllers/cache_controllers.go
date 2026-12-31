/*
Copyright 2025.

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

package controllers

import (
	"context"
	"sync"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// CustomReconcileHandler is a custom reconcile handler.
type CustomReconcileHandler[T client.Object] func(ctx context.Context, obj T, notFound bool) (ctrl.Result, error)

// CustomReconciler allows for multiple reconcile handlers to be added to a single controller.
type CustomReconciler[T client.Object] struct {
	client.Client
	Name      string
	Scheme    *runtime.Scheme
	handlers  []CustomReconcileHandler[T]
	NewObject func() T
}

func (c *CustomReconciler[T]) eventFilter() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(client.Object) bool { return len(c.handlers) != 0 })
}

func (c *CustomReconciler[T]) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = logs.NewContextFrom(ctx, "reconciler", c.Name, "request", req.String())
	log := klog.FromContext(ctx)

	if len(c.handlers) == 0 {
		return ctrl.Result{}, nil
	}

	obj := c.NewObject()
	var notFound bool
	err := c.Get(ctx, req.NamespacedName, obj)
	if err != nil {
		if errors.IsNotFound(err) {
			notFound = true
			obj.SetNamespace(req.Namespace)
			obj.SetName(req.Name)
		} else {
			log.Error(err, "failed to get SandboxSet")
			return ctrl.Result{}, err
		}
	}
	if !notFound {
		expectations.ResourceVersionExpectationObserve(obj)
	}
	for _, handler := range c.handlers {
		result, err := handler(ctx, obj, notFound)
		if err != nil {
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

// AddReconcileHandlers must be called before controller is started.
func (c *CustomReconciler[T]) AddReconcileHandlers(handler ...CustomReconcileHandler[T]) {
	c.handlers = append(c.handlers, handler...)
}

// WaitReconciler is a generic reconciler that checks wait hooks for a specific object type.
type WaitReconciler[T client.Object] struct {
	client.Client
	Name      string
	Scheme    *runtime.Scheme
	waitHooks *sync.Map // Key: waitHookKey (type-namespace-name), Value: *WaitEntry[T]
	NewObject func() T
}

// The informer has already updated its store. Observe writes even when
// nobody is waiting. A later waiter always reads once after registration.
func (r *WaitReconciler[T]) eventFilter() predicate.Predicate {
	hasWaiter := func(obj client.Object) bool {
		_, ok := r.loadWaitHook(cacheutils.WaitHookKey(obj))
		return ok
	}
	observe := func(obj client.Object) bool {
		expectations.ResourceVersionExpectationObserve(obj)
		return hasWaiter(obj)
	}
	filter := predicate.NewPredicateFuncs(observe)
	filter.UpdateFunc = func(e event.UpdateEvent) bool {
		// A relist can report a same-name replacement as an update.
		if e.ObjectOld.GetUID() != e.ObjectNew.GetUID() {
			expectations.ResourceVersionExpectationDelete(e.ObjectOld)
		}
		return observe(e.ObjectNew)
	}
	filter.DeleteFunc = func(e event.DeleteEvent) bool {
		expectations.ResourceVersionExpectationDelete(e.Object)
		return hasWaiter(e.Object)
	}
	return filter
}

func (r *WaitReconciler[T]) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	entry, ok := r.loadWaitHook(cacheutils.WaitHookKeyFromRequest[T](req))
	if !ok {
		return ctrl.Result{}, nil
	}
	ctx = logs.NewContextFrom(ctx, "reconciler", r.Name, "request", req.String())
	log := klog.FromContext(ctx)

	obj := r.NewObject()
	err := r.Get(ctx, req.NamespacedName, obj)
	if err != nil {
		if errors.IsNotFound(err) {
			log.V(logs.DebugLogLevel).Info("object not found, may have been deleted")
			entry.RequestRead()
		} else {
			log.Error(err, "failed to get object")
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	log.V(logs.DebugLogLevel).Info("object with wait hook changed", "resourceVersion", obj.GetResourceVersion())
	entry.Observe(obj)
	return ctrl.Result{}, nil
}

func (r *WaitReconciler[T]) loadWaitHook(key string) (*cacheutils.WaitEntry[T], bool) {
	if r.waitHooks == nil {
		return nil, false
	}
	value, ok := r.waitHooks.Load(key)
	if !ok {
		return nil, false
	}
	entry, ok := value.(*cacheutils.WaitEntry[T])
	if !ok {
		return nil, false
	}
	return entry, true
}

// CacheControllerHandlers holds references to the custom reconcilers
// so that external callers can register event handlers via AddEventHandler.
type CacheControllerHandlers struct {
	SandboxCustomReconciler    *CacheSandboxCustomReconciler
	SandboxSetCustomReconciler *CacheSandboxSetCustomReconciler
}

// SetupCacheControllersWithManager registers cache controllers with the given manager
// and returns a CacheControllerHandlers struct for registering custom event handlers.
// The waitHooks parameter is shared with the Cache instance.
// When sandboxOnly is true, only Sandbox-related controllers are registered
// (SandboxWaitReconciler and SandboxCustomReconciler); Checkpoint, PVC, and
// SandboxSet controllers are skipped.
func SetupCacheControllersWithManager(mgr manager.Manager, waitHooks *sync.Map, sandboxOnly bool) (*CacheControllerHandlers, error) {
	if err := AddCacheSandboxWaitReconciler(mgr, waitHooks); err != nil {
		return nil, err
	}
	if !sandboxOnly {
		if err := AddCacheCheckpointWaitReconciler(mgr, waitHooks); err != nil {
			return nil, err
		}
		if err := AddCachePVCWaitReconciler(mgr, waitHooks); err != nil {
			return nil, err
		}
	}
	sandboxCustomReconciler, err := AddCacheSandboxCustomReconciler(mgr)
	if err != nil {
		return nil, err
	}
	var sandboxSetCustomReconciler *CacheSandboxSetCustomReconciler
	if !sandboxOnly {
		sandboxSetCustomReconciler, err = AddCacheSandboxSetCustomReconciler(mgr)
		if err != nil {
			return nil, err
		}
	}
	return &CacheControllerHandlers{
		SandboxCustomReconciler:    sandboxCustomReconciler,
		SandboxSetCustomReconciler: sandboxSetCustomReconciler,
	}, nil
}

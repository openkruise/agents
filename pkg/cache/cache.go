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

package cache

import (
	"context"
	stderrors "errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/controllers"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// CacheScope configures informer filtering scope for the cache's controller
// manager. It is intentionally neutral — it must not depend on sandbox-manager
// — so that pkg/cache stays importable by the sandbox controller. Callers map
// their own options onto it at the call site.
type CacheScope struct {
	// SandboxNamespace scopes the Sandbox-family CR informers; empty means all
	// namespaces.
	SandboxNamespace string
	// SystemNamespace scopes the Secret/ConfigMap informers; empty disables them.
	SystemNamespace string
	// SandboxLabelSelector is an optional label selector applied to the
	// Sandbox-family CR informers.
	SandboxLabelSelector string
}

// watchErrorSettle is how long sandbox informer health stays conservative after
// a watch error. It is well under the anti-drift grace, so leaked-entry
// releases stay blocked during recovery without inventing extra hidden state.
const watchErrorSettle = 2 * time.Minute

type InformerHealth struct {
	synced         atomic.Bool
	lastWatchError atomic.Int64
}

func NewInformerHealth() *InformerHealth {
	return &InformerHealth{}
}

func (h *InformerHealth) MarkSynced() {
	if h == nil {
		return
	}
	h.synced.Store(true)
}

func (h *InformerHealth) RecordWatchError(_ context.Context, _ *toolscache.Reflector, err error) {
	if h == nil || err == nil {
		return
	}
	h.lastWatchError.Store(time.Now().UnixNano())
}

func (h *InformerHealth) Healthy() bool {
	if h == nil || !h.synced.Load() {
		return false
	}
	last := h.lastWatchError.Load()
	if last == 0 {
		return true
	}
	return time.Since(time.Unix(0, last)) >= watchErrorSettle
}

type sandboxEventRegistration struct {
	informer ctrlcache.Informer
	handle   toolscache.ResourceEventHandlerRegistration
	owner    *Cache
}

func (r *sandboxEventRegistration) HasSynced() bool {
	return r != nil && r.handle != nil && r.handle.HasSynced()
}

func (r *sandboxEventRegistration) Remove() error {
	if r == nil || r.informer == nil || r.handle == nil {
		return nil
	}
	if err := r.informer.RemoveEventHandler(r.handle); err != nil {
		return err
	}
	if r.owner != nil {
		r.owner.removeSandboxEventRegistration(r)
	}
	return nil
}

// Cache is a controller-runtime based cache that replaces the legacy informer-based Cache.
type Cache struct {
	client        ctrlclient.Client
	reader        ctrlclient.Reader
	mgr           ctrl.Manager
	waitHooks     *sync.Map
	cancelFunc    context.CancelFunc
	indexGetGroup singleflight.Group
	controllers   *controllers.CacheControllerHandlers
	health        *InformerHealth

	volumeInformers bool

	sandboxEventRegistrationMu sync.RWMutex
	sandboxEventRegistrations  map[SandboxEventHandlerRegistration]struct{}
}

// WithVolumeInformers enables eager PV and StorageClass informer startup for
// the volume API; without it those informers stay lazy.
func (c *Cache) WithVolumeInformers() *Cache {
	c.volumeInformers = true
	return c
}

// BuildCacheConfig returns the per-object informer filter map: Sandbox-family CRs and
// PVCs are scoped to scope.SandboxNamespace plus an optional label selector
// (TrafficPolicy only when its CRD is discovered), Secret and ConfigMap to
// scope.SystemNamespace (empty disables them), sandbox Pods to the created-by selector,
// while PV and StorageClass are cluster-scoped. It is shared by newControllerManager
// and cachetest.NewTestCache so tests see the same filtering as production.
func BuildCacheConfig(scope CacheScope) (map[ctrlclient.Object]ctrlcache.ByObject, error) {
	// Parse label selector if configured
	var labelSelector labels.Selector
	if scope.SandboxLabelSelector != "" {
		var err error
		labelSelector, err = labels.Parse(scope.SandboxLabelSelector)
		if err != nil {
			return nil, fmt.Errorf("failed to parse sandbox label selector %q: %w", scope.SandboxLabelSelector, err)
		}
	}

	// Configure per-object informer filtering.
	// Note: UnsafeDisableDeepCopy is set globally via DefaultUnsafeDisableDeepCopy
	// in controllerManagerCacheOptions, so per-object and per-call settings are
	// unnecessary.
	byObject := map[ctrlclient.Object]ctrlcache.ByObject{}

	// Custom resources: namespace + label filtering.
	customObjConfig := ctrlcache.ByObject{}
	if scope.SandboxNamespace != "" {
		customObjConfig.Namespaces = map[string]ctrlcache.Config{
			scope.SandboxNamespace: {},
		}
	}
	if labelSelector != nil {
		customObjConfig.Label = labelSelector
	}
	byObject[&agentsv1alpha1.Sandbox{}] = customObjConfig
	byObject[&agentsv1alpha1.SandboxSet{}] = customObjConfig
	byObject[&agentsv1alpha1.Checkpoint{}] = customObjConfig
	byObject[&agentsv1alpha1.SandboxTemplate{}] = customObjConfig
	// The TrafficPolicy CRD is optional: skip its informer when the CRD is
	// not discovered on the API server, otherwise the cache fails to resolve
	// the GVK and crashes the process at startup.
	if discoverGVK(trafficPolicyKind) {
		byObject[&agentsv1alpha1.TrafficPolicy{}] = customObjConfig
	}

	// System namespace resources
	if scope.SystemNamespace != "" {
		sysNsConfig := ctrlcache.ByObject{
			Namespaces: map[string]ctrlcache.Config{
				scope.SystemNamespace: {},
			},
		}
		byObject[&corev1.Secret{}] = sysNsConfig
		byObject[&corev1.ConfigMap{}] = sysNsConfig
	}

	// Cluster-scoped resources
	byObject[&corev1.PersistentVolume{}] = ctrlcache.ByObject{}
	byObject[&storagev1.StorageClass{}] = ctrlcache.ByObject{}

	// Namespace-scoped resources (sandbox namespace)
	byObject[&corev1.PersistentVolumeClaim{}] = customObjConfig

	// Sandbox pods, restricted to the ones the sandbox controller generated.
	// Pods are the largest object population in a cluster and sandbox-manager
	// only ever reads one to decide which identity label its TrafficPolicy
	// selects on. SandboxLabelSelector must not be reused here: it matches
	// Sandbox CRs, whose labels their pods do not carry.
	podConfig := ctrlcache.ByObject{
		Label: labels.Set{utils.PodLabelCreatedBy: utils.CreatedBySandbox}.AsSelector(),
	}
	if scope.SandboxNamespace != "" {
		podConfig.Namespaces = map[string]ctrlcache.Config{
			scope.SandboxNamespace: {},
		}
	}
	byObject[&corev1.Pod{}] = podConfig

	return byObject, nil
}

// NewControllerManagerWithHealth creates a controller-runtime manager together
// with the informer health gate used by cache-backed quota maintenance.
func NewControllerManagerWithHealth(cfg *rest.Config, scope CacheScope) (ctrl.Manager, *InformerHealth, error) {
	health := NewInformerHealth()
	mgr, err := newControllerManager(cfg, scope, health)
	if err != nil {
		return nil, nil, err
	}
	return mgr, health, nil
}

func newControllerManager(cfg *rest.Config, scope CacheScope, health *InformerHealth) (ctrl.Manager, error) {
	if cfg == nil {
		return nil, errors.NewBadRequest("rest config cannot be nil")
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(agentsv1alpha1.AddToScheme(scheme))

	byObject, err := BuildCacheConfig(scope)
	if err != nil {
		return nil, err
	}

	cacheOpts := controllerManagerCacheOptions(byObject, health)

	// Create manager with unnecessary features disabled
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cacheOpts,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "",
		LeaderElection:         false,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create controller manager: %w", err)
	}

	return mgr, nil
}

// EnableTemplateBuilds sets up template lookups and waits for sandbox-manager only.
func (c *Cache) EnableTemplateBuilds() error {
	idx := SandboxManagerTemplateIndex()
	if err := c.GetCache().IndexField(context.Background(), idx.Obj, idx.FieldName, idx.Extract); err != nil {
		return fmt.Errorf("index SandboxTemplates by name: %w", err)
	}
	return controllers.AddSandboxTemplateWaitReconciler(c.mgr, c.waitHooks)
}

// NewClaimCache shares the operator's informers and only adds pool lookups
// and Sandbox readiness waits. The operator owns manager startup.
func NewClaimCache(mgr ctrl.Manager) (*Cache, error) {
	for _, idx := range claimIndexes() {
		if err := mgr.GetCache().IndexField(context.Background(), idx.Obj, idx.FieldName, idx.Extract); err != nil {
			return nil, fmt.Errorf("index %T by %s: %w", idx.Obj, idx.FieldName, err)
		}
	}
	hooks := &sync.Map{}
	if err := controllers.AddCacheSandboxWaitReconciler(mgr, hooks); err != nil {
		return nil, fmt.Errorf("register Sandbox readiness waits: %w", err)
	}
	return &Cache{
		client: mgr.GetClient(), reader: mgr.GetAPIReader(), mgr: mgr,
		waitHooks: hooks, controllers: &controllers.CacheControllerHandlers{},
	}, nil
}

// NewCache creates a new Cache instance from a pre-configured controller manager.
// The metadata must have been returned by NewControllerManager.
// When sandboxOnly is true, only Sandbox-related controllers and indexes are
// registered (SandboxWaitReconciler, SandboxCustomReconciler, and Sandbox field
// indexes); Checkpoint, PVC, and SandboxSet controllers/indexes are skipped.
func NewCache(mgr ctrl.Manager, sandboxOnly bool) (*Cache, error) {
	return NewCacheWithHealth(mgr, nil, sandboxOnly)
}

// NewCacheWithHealth creates a cache backed by the given manager and informer
// health gate.
func NewCacheWithHealth(mgr ctrl.Manager, health *InformerHealth, sandboxOnly bool) (*Cache, error) {
	waitHooks := &sync.Map{}
	handlers, err := controllers.SetupCacheControllersWithManager(mgr, waitHooks, sandboxOnly)
	if err != nil {
		return nil, fmt.Errorf("failed to setup cache controllers: %w", err)
	}
	// Register field indexes
	if err := AddIndexesToCache(mgr.GetCache(), sandboxOnly); err != nil {
		return nil, fmt.Errorf("failed to add indexes to cache: %w", err)
	}

	return &Cache{
		client:      mgr.GetClient(),
		reader:      mgr.GetAPIReader(),
		mgr:         mgr,
		waitHooks:   waitHooks,
		controllers: handlers,
		health:      health,
	}, nil
}

// Run starts the controller manager and waits for cache and Sandbox event handler sync.
func (c *Cache) Run(ctx context.Context) error {
	log := klog.FromContext(ctx)
	mgrCtx, cancel := context.WithCancel(ctx)
	c.cancelFunc = cancel
	go func() {
		// It is possible that the mgr is already started in another goroutine
		if err := c.mgr.Start(mgrCtx); err != nil {
			log.Error(err, "controller manager exited with error")
			panic(fmt.Errorf("failed to start controller manager: %w", err))
		}
	}()
	cache := c.mgr.GetCache()
	if cache != nil {
		// Force informers with no watching controller to start eagerly. Left
		// alone they are created lazily on the first read — after this sync
		// gate — so that read blocks on a full list-and-sync, and a missing
		// RBAC grant would surface only then instead of as a startup failure.
		// Pods feed TrafficPolicy reconcile; PVs and StorageClasses feed the
		// volume API and are only pre-warmed when it is enabled.
		prewarm := []ctrlclient.Object{&corev1.Pod{}}
		if c.volumeInformers {
			prewarm = append(prewarm, &corev1.PersistentVolume{}, &storagev1.StorageClass{})
		}
		for _, obj := range prewarm {
			if _, err := cache.GetInformer(ctx, obj); err != nil {
				cancel()
				return fmt.Errorf("failed to start %T informer: %w", obj, err)
			}
		}
		if !cache.WaitForCacheSync(ctx) {
			cancel()
			return fmt.Errorf("timed out waiting for caches to sync")
		}
	}
	log.Info("informer caches synced, waiting for initial sandbox event handlers to sync")
	if !toolscache.WaitForCacheSync(ctx.Done(), c.sandboxEventHandlersSynced) {
		cancel()
		return fmt.Errorf("waiting for initial sandbox event handlers to sync: %w", ctx.Err())
	}
	if c.health != nil {
		c.health.MarkSynced()
	}
	log.Info("initial sandbox event handlers synced")
	return nil
}

// Stop shuts down the controller manager.
func (c *Cache) Stop(ctx context.Context) {
	log := klog.FromContext(ctx)
	if c.cancelFunc != nil {
		c.cancelFunc()
	}
	log.V(logs.DebugLogLevel).Info("Cache stopped")
}

func (c *Cache) GetClaimedSandbox(ctx context.Context, opts GetClaimedSandboxOptions) (*agentsv1alpha1.Sandbox, error) {
	list := &agentsv1alpha1.SandboxList{}
	if err := listObjectWithUserAndNamespace(ctx, c.client, list, "", opts.Namespace, ctrlclient.MatchingFields{IndexClaimedSandboxID: opts.SandboxID}, ctrlclient.Limit(2)); err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("%w: sandbox %s not found in cache", ErrSandboxNotFound, opts.SandboxID)
	}
	if len(list.Items) > 1 {
		return nil, fmt.Errorf("%w %s: duplicate reserved sandbox-id labels are unsupported", ErrSandboxIDAmbiguous, opts.SandboxID)
	}
	return &list.Items[0], nil
}

func (c *Cache) GetCheckpoint(ctx context.Context, opts GetCheckpointOptions) (*agentsv1alpha1.Checkpoint, error) {
	var result *agentsv1alpha1.Checkpoint
	found, err := lookupVisible(ctx, opts.NoWait, func(pollCtx context.Context) (bool, error) {
		list := &agentsv1alpha1.CheckpointList{}
		if err := listObjectWithUserAndNamespace(pollCtx, c.client, list, "", opts.Namespace, ctrlclient.MatchingFields{IndexCheckpointID: opts.CheckpointID}, ctrlclient.Limit(1)); err != nil {
			return false, err
		}
		if len(list.Items) == 0 {
			return false, nil
		}
		result = &list.Items[0]
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: checkpoint %s not found in cache", ErrCheckpointNotFound, opts.CheckpointID)
	}
	return result, nil
}

func lookupVisible(ctx context.Context, noWait bool, probe func(context.Context) (bool, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !noWait {
		pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		pollErr := wait.PollUntilContextCancel(pollCtx, 100*time.Millisecond, true, probe)
		switch {
		case ctx.Err() != nil:
			return false, ctx.Err()
		case pollErr == nil:
			return true, nil
		case !stderrors.Is(pollErr, pollCtx.Err()):
			return false, pollErr
		}
	}
	// Read once for NoWait, or make the final observation after the visibility window.
	found, err := probe(ctx)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return found, err
}

func (c *Cache) PickSandboxSet(ctx context.Context, opts PickSandboxSetOptions) (*agentsv1alpha1.SandboxSet, error) {
	var result *agentsv1alpha1.SandboxSet
	found, err := lookupVisible(ctx, opts.NoWait, func(pollCtx context.Context) (bool, error) {
		list := &agentsv1alpha1.SandboxSetList{}
		if err := listObjectWithUserAndNamespace(pollCtx, c.client, list, "", opts.Namespace, ctrlclient.MatchingFields{IndexTemplateID: opts.Name}); err != nil {
			return false, fmt.Errorf("failed to get sandboxset %s from cache: %w", opts.Name, err)
		}
		if len(list.Items) == 0 {
			return false, nil
		}
		result = &list.Items[0]
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrSandboxSetNotFound, opts.Name)
	}
	return result, nil
}

func listObjectWithUserAndNamespace[T ctrlclient.ObjectList](ctx context.Context, client ctrlclient.Client, list T, user, namespace string, listOpts ...ctrlclient.ListOption) error {
	if namespace != "" {
		listOpts = append(listOpts, ctrlclient.InNamespace(namespace))
	}
	if user != "" {
		listOpts = append(listOpts, ctrlclient.MatchingFields{IndexUser: user})
	}
	return client.List(ctx, list, listOpts...)
}

func (c *Cache) ListSandboxSets(ctx context.Context, opts ListSandboxSetsOptions) ([]*agentsv1alpha1.SandboxSet, error) {
	resultVal, err, _ := c.indexGetGroup.Do("sandboxsets:"+opts.Namespace, func() (any, error) {
		list := &agentsv1alpha1.SandboxSetList{}
		if err := listObjectWithUserAndNamespace(ctx, c.client, list, "", opts.Namespace); err != nil {
			return nil, err
		}
		result := make([]*agentsv1alpha1.SandboxSet, 0, len(list.Items))
		for i := range list.Items {
			result = append(result, &list.Items[i])
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	return resultVal.([]*agentsv1alpha1.SandboxSet), nil
}

func (c *Cache) ListSandboxes(ctx context.Context, opts ListSandboxesOptions) ([]*agentsv1alpha1.Sandbox, error) {
	list := &agentsv1alpha1.SandboxList{}
	if err := listObjectWithUserAndNamespace(ctx, c.client, list, opts.User, opts.Namespace); err != nil {
		return nil, err
	}
	result := make([]*agentsv1alpha1.Sandbox, 0, len(list.Items))
	for i := range list.Items {
		if sandboxobservation.IsReservedFailedSandbox(list.Items[i].Labels) {
			continue
		}
		result = append(result, &list.Items[i])
	}
	return result, nil
}

func (c *Cache) CountActiveSandboxes(ctx context.Context, opts ListSandboxesOptions) (int32, error) {
	list := &agentsv1alpha1.SandboxList{}
	if err := listObjectWithUserAndNamespace(ctx, c.client, list, opts.User, opts.Namespace); err != nil {
		return 0, err
	}
	var cnt int32
	for i := range list.Items {
		if sandboxobservation.IsReservedFailedSandbox(list.Items[i].Labels) {
			continue
		}
		// Count the instances the claim controller must not replace: one still
		// coming up (creating), one already serving (running, paused) and the
		// unclaimed pool stock (available) hold their slot; one past its shutdown
		// deadline (expired) or a terminal one (dead) leaves it to be refilled.
		// A claimed instance already running but not ready is provisioning and
		// does not hold a slot, unlike a pending one, which is creating.
		switch state, _ := utils.GetSandboxState(&list.Items[i]); state {
		case sandboxstate.Creating, sandboxstate.Available, sandboxstate.Running, sandboxstate.Paused:
			cnt++
		}
	}
	return cnt, nil
}

func (c *Cache) ListLiveSandboxesByOwner(ctx context.Context, owner string) ([]*agentsv1alpha1.Sandbox, error) {
	if owner == "" {
		return nil, nil
	}
	list := &agentsv1alpha1.SandboxList{}
	if err := c.client.List(ctx, list, ctrlclient.MatchingFields{IndexUser: owner}); err != nil {
		return nil, err
	}
	result := make([]*agentsv1alpha1.Sandbox, 0, len(list.Items))
	for i := range list.Items {
		sbx := &list.Items[i]
		if !utils.IsLiveForQuota(sbx) {
			continue
		}
		result = append(result, sbx)
	}
	return result, nil
}

func (c *Cache) ListCheckpoints(ctx context.Context, opts ListCheckpointsOptions) ([]*agentsv1alpha1.Checkpoint, error) {
	list := &agentsv1alpha1.CheckpointList{}
	if err := listObjectWithUserAndNamespace(ctx, c.client, list, opts.User, opts.Namespace); err != nil {
		return nil, err
	}
	result := make([]*agentsv1alpha1.Checkpoint, 0, len(list.Items))
	for i := range list.Items {
		result = append(result, &list.Items[i])
	}
	return result, nil
}

func (c *Cache) ListSandboxesInPool(ctx context.Context, opts ListSandboxesInPoolOptions) ([]*agentsv1alpha1.Sandbox, error) {
	resultVal, err, _ := c.indexGetGroup.Do("sandbox-pool:"+opts.Namespace+":"+opts.Pool, func() (any, error) {
		list := &agentsv1alpha1.SandboxList{}
		if err := listObjectWithUserAndNamespace(ctx, c.client, list, "", opts.Namespace, ctrlclient.MatchingFields{IndexSandboxPool: opts.Pool}); err != nil {
			return nil, err
		}
		result := make([]*agentsv1alpha1.Sandbox, 0, len(list.Items))
		for i := range list.Items {
			result = append(result, &list.Items[i])
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}
	return resultVal.([]*agentsv1alpha1.Sandbox), nil
}

// GetSandboxController returns the sandbox custom reconciler for external handler registration.
func (c *Cache) GetSandboxController() *controllers.CacheSandboxCustomReconciler {
	return c.controllers.SandboxCustomReconciler
}

// GetSandboxSetController returns the sandboxset custom reconciler for external handler registration.
func (c *Cache) GetSandboxSetController() *controllers.CacheSandboxSetCustomReconciler {
	return c.controllers.SandboxSetCustomReconciler
}

func (c *Cache) GetClient() ctrlclient.Client {
	return c.client
}

func (c *Cache) GetAPIReader() ctrlclient.Reader {
	return c.reader
}

func (c *Cache) GetCache() ctrlcache.Cache {
	return c.mgr.GetCache()
}

func (c *Cache) AddSandboxEventHandler(ctx context.Context, handler toolscache.ResourceEventHandler) (SandboxEventHandlerRegistration, error) {
	informer, err := c.GetCache().GetInformer(ctx, &agentsv1alpha1.Sandbox{})
	if err != nil {
		return nil, err
	}
	handle, err := informer.AddEventHandler(handler)
	if err != nil {
		return nil, err
	}
	reg := &sandboxEventRegistration{informer: informer, handle: handle, owner: c}
	c.sandboxEventRegistrationMu.Lock()
	if c.sandboxEventRegistrations == nil {
		c.sandboxEventRegistrations = make(map[SandboxEventHandlerRegistration]struct{})
	}
	c.sandboxEventRegistrations[reg] = struct{}{}
	c.sandboxEventRegistrationMu.Unlock()
	return reg, nil
}

func (c *Cache) removeSandboxEventRegistration(reg SandboxEventHandlerRegistration) {
	c.sandboxEventRegistrationMu.Lock()
	defer c.sandboxEventRegistrationMu.Unlock()
	delete(c.sandboxEventRegistrations, reg)
}

func (c *Cache) SandboxInformerHealthy() bool {
	if c == nil || c.health == nil || !c.health.Healthy() {
		return false
	}
	return c.sandboxEventHandlersSynced()
}

func (c *Cache) sandboxEventHandlersSynced() bool {
	c.sandboxEventRegistrationMu.RLock()
	defer c.sandboxEventRegistrationMu.RUnlock()
	for reg := range c.sandboxEventRegistrations {
		if !reg.HasSynced() {
			return false
		}
	}
	return true
}

// GetWaitHooks returns the internal waitHooks map used for wait simulation.
// This is only intended for test infrastructure use.
func (c *Cache) GetWaitHooks() *sync.Map {
	return c.waitHooks
}

// GetMockManager extracts the MockManager from a Cache created by NewTestCache.
// This is only intended for test use.
func (c *Cache) GetMockManager() *controllers.MockManager {
	mgr, ok := c.mgr.(*controllers.MockManager)
	if !ok {
		return nil
	}
	return mgr
}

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

// Package cachetest provides test utilities for constructing Cache instances
// with a fake client. It is intended exclusively for use in test code.
package cachetest

import (
	"context"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/controllers"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

// Cache combines the real cache's wait tasks with immediately consistent fake reads.
// known-limit: the fake client has no informer propagation delay. Use the embedded
// Cache with synctest when testing SandboxSet propagation waits and deadlines.
type Cache struct {
	*cache.Cache
}

func (c *Cache) PickSandboxSet(ctx context.Context, opts cache.PickSandboxSetOptions) (*agentsv1alpha1.SandboxSet, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	list := &agentsv1alpha1.SandboxSetList{}
	if err := c.GetClient().List(ctx, list, ctrlclient.InNamespace(opts.Namespace), ctrlclient.MatchingFields{cache.IndexTemplateID: opts.Name}); err != nil {
		return nil, fmt.Errorf("failed to get sandboxset %s from cache: %w", opts.Name, err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("%w: %s", cache.ErrSandboxSetNotFound, opts.Name)
	}
	return &list.Items[0], nil
}

type interceptedCache struct {
	cache.Provider
	client ctrlclient.Client
}

func (c interceptedCache) GetClient() ctrlclient.Client { return c.client }

// InterceptClient wraps direct GetClient calls, preserving the provider's other reads and wait hooks.
func InterceptClient(provider cache.Provider, funcs interceptor.Funcs) cache.Provider {
	c := provider.GetClient().(ctrlclient.WithWatch)
	return interceptedCache{Provider: provider, client: interceptor.NewClient(c, funcs)}
}

// NewTestCache creates a Cache with a fake client that preserves resourceVersion conflicts.
// It reuses BuildCacheConfig to ensure the fake client has the same informer filtering
// configuration as production. This allows tests to verify namespace and label selector behavior.
func NewTestCache(t *testing.T, initObjs ...ctrlclient.Object) (*Cache, ctrlclient.Client, error) {
	return newTestCache(t, false, initObjs...)
}

// NewTestCacheWithSandboxStatusNotifications replaces periodic wait simulation
// with notification on successful Sandbox status updates.
func NewTestCacheWithSandboxStatusNotifications(t *testing.T) (*Cache, ctrlclient.Client, error) {
	return newTestCache(t, true)
}

func newTestCache(t *testing.T, notifySandboxStatus bool, initObjs ...ctrlclient.Object) (*Cache, ctrlclient.Client, error) {
	t.Helper()
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(agentsv1alpha1.AddToScheme(scheme))

	// The fake client assigns resource versions but no UIDs. Policy updates
	// and conditional deletes require the identity of the created policy.
	hooks := interceptor.Funcs{
		Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
			if policy, ok := obj.(*agentsv1alpha1.TrafficPolicy); ok && policy.UID == "" {
				policy.UID = uuid.NewUUID()
			}
			return c.Create(ctx, obj, opts...)
		},
	}

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, idx := range append(cache.GetIndexFuncs(), cache.SandboxManagerTemplateIndex()) {
		builder = builder.WithIndex(idx.Obj, idx.FieldName, idx.Extract)
	}

	builder = builder.WithStatusSubresource(
		&agentsv1alpha1.Sandbox{},
		&agentsv1alpha1.SandboxSet{},
		&agentsv1alpha1.Checkpoint{},
		&agentsv1alpha1.SandboxClaim{},
		&agentsv1alpha1.SandboxTemplate{},
	)

	if len(initObjs) > 0 {
		builder = builder.WithObjects(initObjs...)
	}
	var c *cache.Cache
	if notifySandboxStatus {
		hooks.SubResourceUpdate = func(ctx context.Context, client ctrlclient.Client, name string, obj ctrlclient.Object, opts ...ctrlclient.SubResourceUpdateOption) error {
			if err := client.SubResource(name).Update(ctx, obj, opts...); err != nil {
				return err
			}
			if sandbox, ok := obj.(*agentsv1alpha1.Sandbox); ok && name == "status" {
				// Like the informer, deliver the persisted version to current
				// waiters. Later waiters read it on their first check.
				expectations.ResourceVersionExpectationObserve(sandbox)
				if entry, ok := c.GetWaitHooks().Load(cacheutils.WaitHookKey(sandbox)); ok {
					entry.(*cacheutils.WaitEntry[*agentsv1alpha1.Sandbox]).Observe(sandbox.DeepCopy())
				}
			}
			return nil
		}
	}
	fakeClient := builder.WithInterceptorFuncs(hooks).Build()
	mgrBuilder, err := controllers.NewMockManagerBuilder(t)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create mock manager builder: %w", err)
	}
	mgrBuilder.WithScheme(scheme).WithClient(fakeClient)
	if !notifySandboxStatus {
		mgrBuilder.WithWaitSimulation()
	}
	mgr := mgrBuilder.Build()

	health := cache.NewInformerHealth()
	c, err = cache.NewCacheWithHealth(mgr, health, false)
	if err != nil {
		return nil, nil, err
	}

	// Inject waitHooks into MockManager for wait simulation
	mgr.SetWaitHooks(c.GetWaitHooks())

	return &Cache{Cache: c}, fakeClient, nil
}

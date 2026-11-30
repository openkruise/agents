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

package sandbox_manager

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
)

const systemCacheSyncTimeout = 30 * time.Second

// SystemKubernetes supplies API-key storage, team namespace validation and
// short ID allocation independently of the Sandbox backend.
type SystemKubernetes struct {
	Client    client.Client
	APIReader client.Reader
	Cache     ctrlcache.Cache
}

// SystemKubernetes returns the dependencies assembled with this manager.
func (m *SandboxManager) SystemKubernetes() SystemKubernetes {
	return m.systemKube
}

func systemKubernetesFromCluster(kube cluster.Cluster) SystemKubernetes {
	return SystemKubernetes{
		Client:    kube.GetClient(),
		APIReader: kube.GetAPIReader(),
		Cache:     kube.GetCache(),
	}
}

func newSystemCluster(cfg *rest.Config, systemNamespace string) (cluster.Cluster, error) {
	// Use the standard Kubernetes scheme. The system namespace holds the key
	// Secret. The cache also handles cluster-scoped resources such as Namespace.
	return cluster.New(cfg, func(opts *cluster.Options) {
		opts.Cache.DefaultNamespaces = map[string]ctrlcache.Config{systemNamespace: {}}
		opts.MapperProvider = func(cfg *rest.Config, httpClient *http.Client) (meta.RESTMapper, error) {
			// REST mapper discovery does not use the informer's context.
			// Bound its requests without setting a deadline on cache watches.
			discoveryClient := *httpClient
			if discoveryClient.Timeout == 0 || discoveryClient.Timeout > systemCacheSyncTimeout {
				discoveryClient.Timeout = systemCacheSyncTimeout
			}
			return apiutil.NewDynamicRESTMapper(cfg, &discoveryClient)
		}
	})
}

func startSystemCluster(ctx context.Context, kube cluster.Cluster, cachedObjects ...client.Object) (context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cacheCtx, cancel := context.WithCancel(ctx)
	syncCtx, cancelSync := context.WithTimeout(cacheCtx, systemCacheSyncTimeout)
	defer cancelSync()
	exited := make(chan error, 1)
	go func() {
		exited <- runSystemCluster(cacheCtx, syncCtx, kube, cachedObjects)
		cancelSync()
	}()

	synced := kube.GetCache().WaitForCacheSync(syncCtx)
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, fmt.Errorf("sync system Kubernetes cache: %w", err)
	}
	select {
	case err := <-exited:
		cancel()
		return nil, systemClusterExitError(err)
	default:
	}
	if !synced {
		err := syncCtx.Err()
		cancel()
		if err != nil {
			return nil, fmt.Errorf("sync system Kubernetes cache: %w", err)
		}
		return nil, fmt.Errorf("system Kubernetes cache did not sync")
	}

	// Pick up any exit after the startup check, including one racing with sync.
	// Match the shared controller manager's fatal handling for a stopped cache.
	go func() {
		err := <-exited
		if cacheCtx.Err() == nil {
			err = systemClusterExitError(err)
			klog.FromContext(ctx).Error(err, "system Kubernetes cache stopped")
			panic(err)
		}
	}()
	return cancel, nil
}

func runSystemCluster(cacheCtx, syncCtx context.Context, kube cluster.Cluster, cachedObjects []client.Object) error {
	// Register before starting the cache so the sync gate includes every
	// required informer. Discovery can still be in flight when startup ends.
	cache := kube.GetCache()
	for _, obj := range cachedObjects {
		if err := syncCtx.Err(); err != nil {
			return err
		}
		if _, err := cache.GetInformer(syncCtx, obj); err != nil {
			return fmt.Errorf("register system Kubernetes informer for %T: %w", obj, err)
		}
	}
	if err := syncCtx.Err(); err != nil {
		return err
	}
	return kube.Start(cacheCtx)
}

func systemClusterExitError(err error) error {
	if err != nil {
		return fmt.Errorf("system Kubernetes cluster exited unexpectedly: %w", err)
	}
	return fmt.Errorf("system Kubernetes cluster exited unexpectedly")
}

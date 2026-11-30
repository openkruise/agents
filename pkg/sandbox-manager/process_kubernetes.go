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

	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
)

// ProcessKubernetes supplies API-key storage, team namespace validation and
// short ID allocation independently of the Sandbox backend.
type ProcessKubernetes struct {
	Client    client.Client
	APIReader client.Reader
	Cache     ctrlcache.Cache
}

// ProcessKubernetes returns the dependencies assembled with this manager.
func (m *SandboxManager) ProcessKubernetes() ProcessKubernetes {
	return m.processKube
}

func processKubernetesFromCluster(kube cluster.Cluster) ProcessKubernetes {
	return ProcessKubernetes{
		Client:    kube.GetClient(),
		APIReader: kube.GetAPIReader(),
		Cache:     kube.GetCache(),
	}
}

func newProcessCluster(cfg *rest.Config, systemNamespace string) (cluster.Cluster, error) {
	// Use the standard Kubernetes scheme. The system namespace holds the key
	// Secret. The cache also handles cluster-scoped resources such as Namespace.
	return cluster.New(cfg, func(opts *cluster.Options) {
		opts.Cache.DefaultNamespaces = map[string]ctrlcache.Config{systemNamespace: {}}
	})
}

func startProcessCluster(ctx context.Context, kube cluster.Cluster) (context.CancelFunc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cacheCtx, cancel := context.WithCancel(ctx)
	exited := make(chan error, 1)
	go func() {
		err := kube.Start(cacheCtx)
		exited <- err
		cancel()
		if err != nil {
			klog.FromContext(ctx).Error(err, "process Kubernetes cluster exited with error")
		}
	}()

	synced := kube.GetCache().WaitForCacheSync(cacheCtx)
	select {
	case err := <-exited:
		if err != nil {
			return nil, fmt.Errorf("start process Kubernetes cluster: %w", err)
		}
		if ctx.Err() == nil {
			return nil, fmt.Errorf("process Kubernetes cluster exited during startup")
		}
	default:
	}
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, fmt.Errorf("sync process Kubernetes cache: %w", err)
	}
	if !synced {
		cancel()
		return nil, fmt.Errorf("process Kubernetes cache did not sync")
	}
	return cancel, nil
}

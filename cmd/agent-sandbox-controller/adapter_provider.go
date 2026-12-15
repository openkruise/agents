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

package main

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/pkg/externalgate"
)

// externalSecretRefAllowLabel must be present on Secrets referenced by the
// external gate config; without it the reference is refused, mirroring the
// platform's external-secret-service convention.
const externalSecretRefAllowLabel = "agents.alibabacloud.com/allow-external-secret-service-ref"

// adapterStrategy implements externalgate.Strategy over the tenant-cluster
// client this controller already watches. Endpoint resolution therefore
// works across the meta/tenant split: the meta cluster never needs a
// concrete service address, only the tenant-side Endpoints the client reads.
type adapterStrategy struct {
	client client.Client
}

var _ externalgate.Strategy = (*adapterStrategy)(nil)

func (s *adapterStrategy) ResolveEndpoints(ctx context.Context, namespace, name string) ([]string, error) {
	var eps corev1.Endpoints
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &eps); err != nil {
		return nil, fmt.Errorf("get endpoints %s/%s: %w", namespace, name, err)
	}
	seen := make(map[string]struct{})
	var ips []string
	for i := range eps.Subsets {
		for j := range eps.Subsets[i].Addresses {
			ip := eps.Subsets[i].Addresses[j].IP
			if _, ok := seen[ip]; ok {
				continue
			}
			seen[ip] = struct{}{}
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		// v1 Endpoints can lag behind EndpointSlice-only implementations;
		// fall back to ready slices carrying the service-name label.
		return s.endpointSlices(ctx, namespace, name)
	}
	return ips, nil
}

func (s *adapterStrategy) endpointSlices(ctx context.Context, namespace, name string) ([]string, error) {
	var slices discoveryv1.EndpointSliceList
	if err := s.client.List(ctx, &slices, client.InNamespace(namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: name}); err != nil {
		return nil, fmt.Errorf("list endpoint slices for service %s/%s: %w", namespace, name, err)
	}
	seen := make(map[string]struct{})
	var ips []string
	for i := range slices.Items {
		slice := &slices.Items[i]
		for j := range slice.Endpoints {
			ep := &slice.Endpoints[j]
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
				continue
			}
			for _, ip := range ep.Addresses {
				if _, ok := seen[ip]; ok {
					continue
				}
				seen[ip] = struct{}{}
				ips = append(ips, ip)
			}
		}
	}
	return ips, nil
}

func (s *adapterStrategy) ConfigMapData(ctx context.Context, namespace, name, key string) (string, error) {
	var cm corev1.ConfigMap
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &cm); err != nil {
		return "", fmt.Errorf("get configmap %s/%s: %w", namespace, name, err)
	}
	raw, ok := cm.Data[key]
	if !ok {
		return "", fmt.Errorf("configmap %s/%s has no key %q", namespace, name, key)
	}
	return raw, nil
}

func (s *adapterStrategy) SecretData(ctx context.Context, namespace, name string) (map[string][]byte, error) {
	var secret corev1.Secret
	if err := s.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret); err != nil {
		return nil, fmt.Errorf("get secret %s/%s: %w", namespace, name, err)
	}
	if secret.Labels == nil || secret.Labels[externalSecretRefAllowLabel] != "true" {
		return nil, fmt.Errorf("secret %s/%s is not allowed for external service reference: missing %s=true label",
			namespace, name, externalSecretRefAllowLabel)
	}
	return secret.Data, nil
}

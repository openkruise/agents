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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openkruise/agents/pkg/externalhook"
)

func newStrategyClient(t *testing.T, objects ...interface{}) *adapterStrategy {
	t.Helper()
	builder := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme)
	for _, obj := range objects {
		switch o := obj.(type) {
		case *corev1.Endpoints:
			builder = builder.WithObjects(o)
		case *corev1.Secret:
			builder = builder.WithObjects(o)
		case *corev1.ConfigMap:
			builder = builder.WithObjects(o)
		case *discoveryv1.EndpointSlice:
			builder = builder.WithObjects(o)
		}
	}
	return &adapterStrategy{client: builder.Build()}
}

func TestAdapterStrategyResolveEndpoints(t *testing.T) {
	t.Run("endpoints subsets deduplicated", func(t *testing.T) {
		eps := &corev1.Endpoints{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "svc"},
			Subsets: []corev1.EndpointSubset{{
				Addresses: []corev1.EndpointAddress{
					{IP: "10.0.0.1"}, {IP: "10.0.0.2"}, {IP: "10.0.0.1"},
				},
			}},
		}
		s := newStrategyClient(t, eps)
		ips, err := s.ResolveEndpoints(t.Context(), "ns", "svc")
		require.NoError(t, err)
		assert.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, ips)
	})

	t.Run("falls back to ready endpoint slices", func(t *testing.T) {
		// An empty Endpoints object forces the EndpointSlice fallback.
		eps := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "svc"}}
		ready := true
		notReady := false
		slice := &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns",
				Name:      "svc-abc",
				Labels:    map[string]string{discoveryv1.LabelServiceName: "svc"},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{
				{Addresses: []string{"10.0.0.9"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
				{Addresses: []string{"10.0.0.8"}, Conditions: discoveryv1.EndpointConditions{Ready: &notReady}},
				{Addresses: []string{"10.0.0.9"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
				{Addresses: []string{"10.0.0.7"}},
			},
		}
		s := newStrategyClient(t, eps, slice)
		ips, err := s.ResolveEndpoints(t.Context(), "ns", "svc")
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"10.0.0.9", "10.0.0.7"}, ips)
	})

	t.Run("missing endpoints errors", func(t *testing.T) {
		s := newStrategyClient(t)
		_, err := s.ResolveEndpoints(t.Context(), "ns", "svc")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get endpoints")
	})
}

func TestAdapterStrategySecretData(t *testing.T) {
	t.Run("allowed secret returns data", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns",
				Name:      "allowed",
				Labels:    map[string]string{externalhook.ExternalSecretRefAllowLabel: "true"},
			},
			Data: map[string][]byte{"token": []byte("abc")},
		}
		s := newStrategyClient(t, secret)
		data, err := s.SecretData(t.Context(), "ns", "allowed")
		require.NoError(t, err)
		assert.Equal(t, []byte("abc"), data["token"])
	})

	t.Run("secret without allow label is refused", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "plain"},
			Data:       map[string][]byte{"token": []byte("abc")},
		}
		s := newStrategyClient(t, secret)
		_, err := s.SecretData(t.Context(), "ns", "plain")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not allowed for external service reference")
	})

	t.Run("missing secret errors", func(t *testing.T) {
		s := newStrategyClient(t)
		_, err := s.SecretData(t.Context(), "ns", "ghost")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get secret")
	})
}

func TestAdapterStrategyConfigMapData(t *testing.T) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "reg"},
		Data:       map[string]string{"adapters.yaml": "adapters: []"},
	}
	s := newStrategyClient(t, cm)

	raw, err := s.ConfigMapData(t.Context(), "ns", "reg", "adapters.yaml")
	require.NoError(t, err)
	assert.Equal(t, "adapters: []", raw)

	_, err = s.ConfigMapData(t.Context(), "ns", "reg", "other")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `has no key "other"`)

	_, err = s.ConfigMapData(t.Context(), "ns", "ghost", "adapters.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get configmap")
}

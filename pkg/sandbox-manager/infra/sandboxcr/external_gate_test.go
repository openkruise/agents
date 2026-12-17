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

package sandboxcr

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalgate"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
)

func newCloneGateTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "clone-gate-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "clone-gate-test-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	require.NoError(t, err)
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	require.NoError(t, err)
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER}),
	)
	require.NoError(t, err)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, caPEM
}

func TestCloneWaitExternalApproval(t *testing.T) {
	sbx := func(annotations map[string]string, labels map[string]string) *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "clone-1",
				Namespace:   "default",
				UID:         types.UID("uid-1"),
				Annotations: annotations,
				Labels:      labels,
			},
		}
	}
	log := klog.Background()

	t.Run("unarmed clone skips the gate", func(t *testing.T) {
		require.NoError(t, cloneWaitExternalApproval(t.Context(), log, nil, sbx(nil, nil)))
	})

	t.Run("trigger stamped clone with nil registry fails closed", func(t *testing.T) {
		err := cloneWaitExternalApproval(t.Context(), log, nil, sbx(map[string]string{
			agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
		}, nil))
		require.Error(t, err)
		assert.ErrorIs(t, err, externalgate.ErrRegistryNotConfigured)
	})

	t.Run("unknown adapter is reported as a configuration error", func(t *testing.T) {
		reg, err := externalgate.NewRegistry(nil, 1, time.Second, nil)
		require.NoError(t, err)
		err = cloneWaitExternalApproval(t.Context(), log, reg, sbx(map[string]string{
			agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
		}, nil))
		require.Error(t, err)
		assert.ErrorIs(t, err, externalgate.ErrAdapterNotFound)
	})

	t.Run("approved adapter lets the clone continue", func(t *testing.T) {
		var gotAuth string
		srv, caPEM := newCloneGateTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"code":0,"message":"success","approved":true}`))
		}))
		reg, err := externalgate.NewRegistry([]externalgate.Adapter{{
			Name:       externalgate.DefaultAdapterName,
			Endpoint:   srv.URL + "/api/v1/notify",
			CACertPEM:  caPEM,
			ServerName: "127.0.0.1",
			Timeout:    5 * time.Second,
		}}, 1, time.Second, nil)
		require.NoError(t, err)
		require.NoError(t, cloneWaitExternalApproval(t.Context(), log, reg, sbx(map[string]string{
			agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
		}, nil)))
		assert.Empty(t, gotAuth, "no token configured means no Authorization header")
	})

	t.Run("declined adapter blocks the clone with a retriable-shaped error", func(t *testing.T) {
		srv, caPEM := newCloneGateTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"code":40001,"message":"declined","approved":false}`))
		}))
		reg, err := externalgate.NewRegistry([]externalgate.Adapter{{
			Name:       externalgate.DefaultAdapterName,
			Endpoint:   srv.URL + "/api/v1/notify",
			CACertPEM:  caPEM,
			ServerName: "127.0.0.1",
			Timeout:    5 * time.Second,
		}}, 1, time.Second, nil)
		require.NoError(t, err)
		err = cloneWaitExternalApproval(t.Context(), log, reg, sbx(nil, map[string]string{
			agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
		}))
		require.Error(t, err)
		assert.ErrorIs(t, err, externalgate.ErrNotApproved)
	})
}

func TestGateCloneDeliveryClassification(t *testing.T) {
	log := klog.Background()
	armed := func() *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
			Name: "clone-1", Namespace: "default",
			Annotations: map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"},
		}}
	}

	t.Run("missing registry is terminal", func(t *testing.T) {
		err := gateCloneDelivery(t.Context(), log, nil, armed())
		require.Error(t, err)
		assert.True(t, errors.Is(err, externalgate.ErrRegistryNotConfigured))
		var retriable claim.RetriableError
		assert.False(t, errors.As(err, &retriable))
	})

	t.Run("unknown adapter is terminal", func(t *testing.T) {
		reg, err := externalgate.NewRegistry(nil, 1, time.Second, nil)
		require.NoError(t, err)
		err = gateCloneDelivery(t.Context(), log, reg, armed())
		require.Error(t, err)
		assert.True(t, errors.Is(err, externalgate.ErrAdapterNotFound))
		var retriable claim.RetriableError
		assert.False(t, errors.As(err, &retriable))
	})

	t.Run("approval failure is retriable", func(t *testing.T) {
		srv, caPEM := newCloneGateTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"code":40001,"message":"declined","approved":false}`))
		}))
		reg, err := externalgate.NewRegistry([]externalgate.Adapter{{
			Name:       externalgate.DefaultAdapterName,
			Endpoint:   srv.URL + "/api/v1/notify",
			CACertPEM:  caPEM,
			ServerName: "127.0.0.1",
			Timeout:    5 * time.Second,
		}}, 1, time.Second, nil)
		require.NoError(t, err)
		err = gateCloneDelivery(t.Context(), log, reg, armed())
		require.Error(t, err)
		var retriable claim.RetriableError
		assert.True(t, errors.As(err, &retriable), "declined approval must be retriable")
	})
}

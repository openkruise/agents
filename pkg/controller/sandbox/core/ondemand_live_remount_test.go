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

package core

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

func newOndemandMountTestServer(t *testing.T, status int, body string) (*httptest.Server, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ondemand-mount-test"},
		DNSNames:              []string{utilruntime.RuntimeServerSNI},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/storage/mounts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, caPEM
}

func TestInitializeFirstMountConditionOutcomes(t *testing.T) {
	tests := []struct {
		name                string
		mountStatus         int
		body                string
		wantTerminal        bool
		wantReason          string
		wantMessageContains string
		wantSettledHash     bool
	}{
		{
			name:                "initial mount success records OndemandVolumesMount Succeeded",
			mountStatus:         http.StatusOK,
			body:                `{"success":true}`,
			wantReason:          agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantMessageContains: ondemandMountConditionSucceededMessage,
			wantSettledHash:     true,
		},
		{
			name:                "initial mount 4xx failure records Failed with error detail",
			mountStatus:         http.StatusBadRequest,
			body:                `{"success":false,"message":"initial mount rejected"}`,
			wantTerminal:        true,
			wantReason:          agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed,
			wantMessageContains: "initial mount rejected",
			wantSettledHash:     true,
		},
		{
			name:                "initial mount 5xx failure records Failed without settling hash",
			mountStatus:         http.StatusInternalServerError,
			body:                `{"success":false,"message":"initial mount retry"}`,
			wantReason:          agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed,
			wantMessageContains: "initial mount retry",
			wantSettledHash:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, caPEM := newOndemandMountTestServer(t, tt.mountStatus, tt.body)
			podIP, portStr, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(t, err)
			tlsPort, err := strconv.Atoi(portStr)
			require.NoError(t, err)

			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

			mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-initial", MountPath: "/data/initial"}
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-initial-mount",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationRuntimeURL:     "https://example.com",
						agentsv1alpha1.AnnotationRuntimeTLSPort: strconv.Itoa(tlsPort),
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
			}
			box.Status.PodInfo.PodIP = podIP
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-initial"},
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: corev1.PersistentVolumeSource{
						CSI: &corev1.CSIPersistentVolumeSource{Driver: "test-initial-driver", VolumeHandle: "pv-initial"},
					},
				},
			}
			registry := storages.NewStorageProvider()
			registry.RegisterProvider("test-initial-driver", &storages.MountProvider{})
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, pv).Build()
			initializer := &defaultSandboxInitializer{
				client:          fc,
				apiReader:       fc,
				storageRegistry: registry,
				recorder:        record.NewFakeRecorder(20),
				tlsBundle:       &utilruntime.TLSBundle{CABundle: caPEM},
			}

			newStatus := box.Status.DeepCopy()
			err = initializer.initialize(t.Context(), box, newStatus, false)
			if tt.wantTerminal {
				require.Error(t, err)
				assert.True(t, isTerminalInitializationError(err), "unexpected classification: %v", err)
			} else if tt.mountStatus == http.StatusOK {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.False(t, isTerminalInitializationError(err), "unexpected terminal classification: %v", err)
			}

			initialCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
			require.NotNil(t, initialCond)
			assert.Equal(t, tt.wantReason, initialCond.Reason)
			assert.Contains(t, initialCond.Message, tt.wantMessageContains)
			assert.Nil(t, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend)),
				"first mount must not create the append condition")

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fc.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: box.Name}, updated))
			if tt.wantSettledHash {
				assert.Equal(t, ondemandHashFor(t, box.Spec.OndemandVolumesMount),
					updated.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash])
			} else {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIMountConfigHash)
			}
		})
	}
}

func TestLiveRemountTransientThenTerminalKeepsServingRuntime(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "live-remount-test"},
		DNSNames:              []string{utilruntime.RuntimeServerSNI},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	var mountHits atomic.Int32
	var terminalMode atomic.Bool
	mountSvr := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/storage/mounts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mountHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if !terminalMode.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"success":false,"message":"temporary failure"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"success":false,"message":"permanent rejection"}`))
	}))
	mountSvr.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}}}
	mountSvr.StartTLS()
	defer mountSvr.Close()
	podIP, portStr, err := net.SplitHostPort(mountSvr.Listener.Addr().String())
	require.NoError(t, err)
	tlsPort, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-live", MountPath: "/data/live"}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-live-remount",
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationRuntimeURL:     "https://example.com",
				agentsv1alpha1.AnnotationRuntimeTLSPort: strconv.Itoa(tlsPort),
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
	}
	box.Status.PodInfo.PodIP = podIP
	box.Status.Conditions = []metav1.Condition{
		ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
		{
			Type:   string(agentsv1alpha1.RuntimeInitialized),
			Status: metav1.ConditionTrue,
			Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
		},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-live"},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: "test-live-driver", VolumeHandle: "pv-live"},
			},
		},
	}
	registry := storages.NewStorageProvider()
	registry.RegisterProvider("test-live-driver", &storages.MountProvider{})
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, pv).Build()
	initializer := &defaultSandboxInitializer{
		client:          fc,
		apiReader:       fc,
		storageRegistry: registry,
		recorder:        record.NewFakeRecorder(20),
		tlsBundle:       &utilruntime.TLSBundle{CABundle: caPEM},
	}

	// Pass 1: live remount gets a transient 5xx; status must stay serving (True)
	// so the next pass keeps live-remount semantics.
	newStatus := box.Status.DeepCopy()
	err = initializer.initialize(t.Context(), box, newStatus, true)
	require.Error(t, err)
	initCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
	require.NotNil(t, initCond)
	assert.Equal(t, metav1.ConditionTrue, initCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded, initCond.Reason)
	assert.Contains(t, initCond.Message, "retry pending")

	appendCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend))
	require.NotNil(t, appendCond)
	assert.Equal(t, metav1.ConditionFalse, appendCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed, appendCond.Reason)
	assert.Contains(t, appendCond.Message, "temporary failure")

	// Simulate the status write after pass 1, then a second reconcile arming the
	// live-remount gate again.
	box.Status = *newStatus
	newStatus2 := box.Status.DeepCopy()
	assert.True(t, ResetOndemandMountForRemount(box, newStatus2))
	terminalMode.Store(true)

	// Pass 2: terminal 4xx must keep RuntimeInitialized True/Succeeded while
	// the append condition settles Failed with the runtime error detail.
	err = initializer.initialize(t.Context(), box, newStatus2, true)
	require.Error(t, err)
	var terminalErr *terminalInitializationError
	require.ErrorAs(t, err, &terminalErr)
	assert.True(t, terminalErr.keepInitialized)
	initCond = sandboxobservation.Condition(newStatus2, string(agentsv1alpha1.RuntimeInitialized))
	require.NotNil(t, initCond)
	assert.Equal(t, metav1.ConditionTrue, initCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded, initCond.Reason)
	appendCond = sandboxobservation.Condition(newStatus2, string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend))
	require.NotNil(t, appendCond)
	assert.Equal(t, metav1.ConditionFalse, appendCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed, appendCond.Reason)
	assert.Contains(t, appendCond.Message, "permanent rejection")
	initialCond := sandboxobservation.Condition(newStatus2, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, initialCond)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded, initialCond.Reason,
		"append failure must preserve initial mount result")
	assert.GreaterOrEqual(t, mountHits.Load(), int32(2))
}

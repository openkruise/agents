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

package sidecarutils

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	trafficproxy "github.com/openkruise/agents/pkg/utils/sidecarutils/traffic-proxy"
)

func TestInjectPodTemplateCSIAndRuntimeSidecar(t *testing.T) {
	tests := []struct {
		name                    string
		sandbox                 *agentsv1alpha1.Sandbox
		pod                     *corev1.Pod
		injectionConfigData     map[string]string
		userInjectionConfigData map[string]string
		expectError             bool
		errorContains           string
		expectInjection         bool
		expectRuntimeContainer  bool
		expectCSIContainer      bool
		expectRuntimeEnvCount   int
		expectCSIVolumeMounts   int
		expectEgressContainer   bool
		expectInitContainers    int // expected InitContainer count after injection
		expectContainers        int // expected Container count after injection
		initialContainerCount   int // base Container count before injection (default 1)
		// expected main container probes after runtime injection and any traffic-proxy rewrite
		expectMainStartupProbe  *corev1.Probe
		expectMainLivenessProbe *corev1.Probe
	}{
		{
			name: "no injection needed",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			expectInjection: false,
		},
		{
			name: "empty user override does not fall back to the default template",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime}},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx"}}},
			},
			injectionConfigData: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[{"name":"runtime-sidecar","image":"runtime:v1"}],"volume":[]}`,
			},
			userInjectionConfigData: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: ""},
			expectError:             true,
			errorContains:           "injection template agent-runtime not found",
		},
		{
			name: "missing configmaps still report a missing declared template",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime}},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx"}}},
			},
			expectError:   true,
			errorContains: "injection template agent-runtime not found",
		},
		{
			name: "inject runtime sidecar only",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectionConfigData: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [
							{"name": "RUNTIME_ENV", "value": "test"},
							{"name": "DEBUG", "value": "true"}
						],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
			},
			expectInjection:        true,
			expectRuntimeContainer: true,
			expectRuntimeEnvCount:  2,
		},
		{
			name: "inject csi sidecar only",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectionConfigData: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [
							{"name": "csi-volume", "mountPath": "/mnt/csi"},
							{"name": "data-volume", "mountPath": "/data"}
						]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [
						{"name": "csi-volume", "emptyDir": {}},
						{"name": "data-volume", "emptyDir": {}}
					]
				}`,
			},
			expectInjection:       true,
			expectCSIContainer:    true,
			expectCSIVolumeMounts: 2,
		},
		{
			name: "inject both runtime and csi sidecars",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectionConfigData: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [{"name": "RUNTIME", "value": "enabled"}],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
			},
			expectInjection:        true,
			expectRuntimeContainer: true,
			expectCSIContainer:     true,
			expectRuntimeEnvCount:  1,
			expectCSIVolumeMounts:  1,
		},
		{
			name: "inject traffic proxy sidecar only",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectionConfigData: map[string]string{
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {},
					"csiSidecar": [],
					"volume": [{"name": "egress-vol", "emptyDir": {}}],
					"initContainers": [{"name": "egress-init", "image": "egress-init:v1"}],
					"containers": [{"name": "egress-sidecar", "image": "egress:v1"}],
					"labels": {"egress": "enabled"},
					"annotations": {"traffic-proxy": "true"}
				}`,
			},
			// Note: InjectPodTemplateCSIAndRuntimeSidecar does not return early when only egress is enabled;
			// it proceeds with egress injection via doSidecarInjection.
			expectInjection:       true,
			expectEgressContainer: true,
			expectContainers:      2, // main + egress sidecar
		},
		{
			name: "inject traffic proxy with health probe rewrite - early return without CSI/runtime",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy,
						},
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.agents.kruise.io/health-probe-rewrite": "true",
						"networking.agents.kruise.io/sidecar-proxy":        "istio-proxy",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main",
							Image: "nginx",
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path: "/healthz",
										Port: intstr.FromInt(8080),
									},
								},
							},
						},
						{
							Name:  "istio-proxy",
							Image: "istio/proxyv2:latest",
						},
					},
				},
			},
			injectionConfigData: map[string]string{
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {},
					"csiSidecar": [],
					"volume": [],
					"initContainers": [],
					"containers": [],
					"labels": {},
					"annotations": {}
				}`,
			},
			// Egress injection proceeds but with empty config, so pod remains unchanged.
			expectInjection:       true,
			expectEgressContainer: false,
			initialContainerCount: 2, // main + istio-proxy
		},
		{
			name: "traffic proxy rewrites runtime-injected probes",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy,
						},
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.agents.kruise.io/health-probe-rewrite": "true",
						"networking.agents.kruise.io/sidecar-proxy":        "istio-proxy",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
						{Name: "istio-proxy", Image: "istio/proxyv2:latest"},
					},
				},
			},
			injectionConfigData: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"startupProbe": {"tcpSocket": {"port": 49983}, "periodSeconds": 1, "failureThreshold": 60},
						"livenessProbe": {"tcpSocket": {"port": 49983}, "periodSeconds": 10, "failureThreshold": 3}
					},
					"csiSidecar": [{"name": "runtime-sidecar", "image": "runtime:v1"}],
					"volume": []
				}`,
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{"mainContainer": {}}`,
			},
			// Runtime probes are injected before the traffic-proxy rewrite, so the
			// native tcpSocket probes reach the pilot agent instead of being accepted
			// by the intercepting proxy.
			expectInjection:        true,
			expectRuntimeContainer: true,
			initialContainerCount:  2, // main + istio-proxy
			expectMainStartupProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{Path: "/app-health/main/startupz", Port: intstr.FromInt32(15020)},
				},
				PeriodSeconds:    1,
				FailureThreshold: 60,
			},
			expectMainLivenessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{Path: "/app-health/main/livez", Port: intstr.FromInt32(15020)},
				},
				PeriodSeconds:    10,
				FailureThreshold: 3,
			},
		},
		{
			name: "inject all three: runtime, csi, and traffic proxy",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{},
					},
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectionConfigData: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {"env": [{"name": "RUNTIME", "value": "on"}], "volumeMounts": []},
					"csiSidecar": [{"name": "runtime-sidecar", "image": "runtime:v1"}],
					"volume": []
				}`,
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]},
					"csiSidecar": [{"name": "csi-sidecar", "image": "csi:v1"}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {},
					"csiSidecar": [],
					"volume": [{"name": "egress-vol", "emptyDir": {}}],
					"initContainers": [],
					"containers": [{"name": "egress-sidecar", "image": "egress:v1"}],
					"labels": {"egress": "enabled"},
					"annotations": {}
				}`,
			},
			expectInjection:        true,
			expectRuntimeContainer: true,
			expectCSIContainer:     true,
			expectEgressContainer:  true,
			expectRuntimeEnvCount:  1,
			expectCSIVolumeMounts:  1,
			expectInitContainers:   2, // runtime + csi sidecars
			expectContainers:       2, // main + egress container
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fake client with configmap if needed
			var objs []client.Object
			if tt.injectionConfigData != nil {
				cm := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      SandboxInjectionConfigName,
						Namespace: utils.DefaultSandboxDeployNamespace,
					},
					Data: tt.injectionConfigData,
				}
				objs = append(objs, cm)
			}
			if tt.userInjectionConfigData != nil {
				objs = append(objs, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      SandboxInjectionUserConfigName,
						Namespace: utils.DefaultSandboxDeployNamespace,
					},
					Data: tt.userInjectionConfigData,
				})
			}
			fakeClient := fake.NewClientBuilder().WithObjects(objs...).Build()
			ctx := context.Background()
			originalPod := tt.pod.DeepCopy()

			err := InjectSandboxRuntimes(ctx, tt.sandbox, tt.pod, fakeClient, RuntimeInjectionOptions{})
			if tt.expectError {
				if err == nil || !strings.Contains(err.Error(), tt.errorContains) {
					t.Fatalf("expected error containing %q, got %v", tt.errorContains, err)
				}
				if len(tt.pod.Spec.InitContainers) != 0 {
					t.Fatal("unexpected runtime injection after configuration error")
				}
				if !reflect.DeepEqual(tt.pod.Spec.Containers, originalPod.Spec.Containers) {
					t.Fatalf("unexpected container changes after configuration error: got %+v, want %+v",
						tt.pod.Spec.Containers, originalPod.Spec.Containers)
				}
				return
			}
			// Verify results
			if !tt.expectInjection {
				// Should return early without error
				if err != nil {
					t.Errorf("expected no error when no injection needed, got: %v", err)
				}
				// Pod template should not be modified
				initialContainers := 1
				if tt.initialContainerCount > 0 {
					initialContainers = tt.initialContainerCount
				}
				if len(tt.pod.Spec.Containers) != initialContainers {
					t.Errorf("expected %d containers (unchanged), got %d", initialContainers, len(tt.pod.Spec.Containers))
				}
				return
			}
			// Injection was expected
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// Count containers after injection
			runtimeContainerInjected := false
			csiContainerInjected := false
			// Check InitContainers for both runtime sidecar and csi sidecar (both are injected to InitContainers)
			// Use image to distinguish between pre-existing containers and injected containers
			for _, container := range tt.pod.Spec.InitContainers {
				// runtime sidecar injection uses image "runtime:v1"
				if container.Name == "runtime-sidecar" && container.Image == "runtime:v1" {
					runtimeContainerInjected = true
				}
				// csi sidecar injection uses image "csi:v1"
				if container.Name == "csi-sidecar" && container.Image == "csi:v1" {
					csiContainerInjected = true
				}
			}
			// Check main container in Containers
			mainContainerFound := false
			for _, container := range tt.pod.Spec.Containers {
				if container.Name == "main" {
					mainContainerFound = true
					// Check main container env count (from runtime injection)
					if tt.expectRuntimeEnvCount > 0 && len(container.Env) != tt.expectRuntimeEnvCount {
						t.Errorf("expected %d env vars in main container, got %d", tt.expectRuntimeEnvCount, len(container.Env))
					}
					// Check main container volume mounts (from csi injection)
					if tt.expectCSIVolumeMounts > 0 && len(container.VolumeMounts) != tt.expectCSIVolumeMounts {
						t.Errorf("expected %d volume mounts in main container, got %d", tt.expectCSIVolumeMounts, len(container.VolumeMounts))
					}
					// Check main container probes (from runtime injection)
					if !reflect.DeepEqual(container.StartupProbe, tt.expectMainStartupProbe) {
						t.Errorf("expected startup probe %v in main container, got %v", tt.expectMainStartupProbe, container.StartupProbe)
					}
					if !reflect.DeepEqual(container.LivenessProbe, tt.expectMainLivenessProbe) {
						t.Errorf("expected liveness probe %v in main container, got %v", tt.expectMainLivenessProbe, container.LivenessProbe)
					}
				}
			}
			// Verify expectations
			if tt.expectRuntimeContainer && !runtimeContainerInjected {
				t.Error("expected runtime sidecar container to be injected in InitContainers, but not found")
			}
			if tt.expectCSIContainer && !csiContainerInjected {
				t.Error("expected csi sidecar container to be injected in InitContainers, but not found")
			}
			// Main container should still exist
			if !mainContainerFound {
				t.Error("expected main container to still exist")
			}
			// Verify InitContainer and Container counts if specified
			if tt.expectInitContainers > 0 {
				if len(tt.pod.Spec.InitContainers) != tt.expectInitContainers {
					t.Errorf("expected %d InitContainers, got %d", tt.expectInitContainers, len(tt.pod.Spec.InitContainers))
				}
			}
			if tt.expectContainers > 0 {
				if len(tt.pod.Spec.Containers) != tt.expectContainers {
					t.Errorf("expected %d Containers, got %d", tt.expectContainers, len(tt.pod.Spec.Containers))
				}
			}
			// Count total containers (InitContainers + Containers)
			expectedTotal := 1
			if tt.initialContainerCount > 0 {
				expectedTotal = tt.initialContainerCount
			}
			if tt.expectRuntimeContainer {
				expectedTotal++
			}
			if tt.expectCSIContainer {
				expectedTotal++
			}
			if tt.expectEgressContainer {
				expectedTotal++
			}
			totalContainers := len(tt.pod.Spec.InitContainers) + len(tt.pod.Spec.Containers)
			if tt.expectInitContainers == 0 && tt.expectContainers == 0 {
				// Only verify total count when not explicitly checking init/container counts
				if totalContainers != expectedTotal {
					t.Errorf("expected %d total containers, got %d", expectedTotal, totalContainers)
				}
			}
		})
	}
}

func TestFetchInjectionConfiguration(t *testing.T) {
	ctx := context.Background()
	readErr := errors.New("config lookup failed")
	tests := []struct {
		name          string
		configMap     *corev1.ConfigMap
		userConfigMap *corev1.ConfigMap
		getError      error
		errorOnName   string
		expectedData  map[string]string
		expectError   bool
		errorContains string
	}{
		{
			name: "default config is used without user configmap",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{
					KEY_CSI_INJECTION_CONFIG:     `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
					KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
				},
			},
			expectedData: map[string]string{
				KEY_CSI_INJECTION_CONFIG:     `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
				KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
			},
			expectError: false,
		},
		{
			name: "user config overrides matching keys and falls back for missing keys",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{
					KEY_CSI_INJECTION_CONFIG:     `default-csi`,
					KEY_RUNTIME_INJECTION_CONFIG: `default-runtime`,
				},
			},
			userConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionUserConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{
					KEY_CSI_INJECTION_CONFIG:           `user-csi`,
					KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `user-traffic-proxy`,
				},
			},
			expectedData: map[string]string{
				KEY_CSI_INJECTION_CONFIG:           `user-csi`,
				KEY_RUNTIME_INJECTION_CONFIG:       `default-runtime`,
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `user-traffic-proxy`,
			},
		},
		{
			name: "user config is used when default configmap is absent",
			userConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionUserConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{
					KEY_RUNTIME_INJECTION_CONFIG: `user-runtime`,
				},
			},
			expectedData: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `user-runtime`,
			},
		},
		{
			name:          "configmap not found",
			configMap:     nil,
			getError:      nil,
			expectedData:  nil,
			expectError:   false,
			errorContains: "",
		},
		{
			name: "empty configmap data",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{},
			},
			expectedData: map[string]string{},
			expectError:  false,
		},
		{
			name: "nil data still records a present configmap",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
			},
			expectedData: map[string]string{},
		},
		{
			name: "both configmaps present without data",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
			},
			userConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionUserConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{},
			},
			expectedData: map[string]string{},
		},
		{
			name: "empty user value overrides a non-empty default",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: "default-runtime"},
			},
			userConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionUserConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: ""},
			},
			expectedData: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: ""},
		},
		{
			name: "equal user and default values still retain both sources",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: "same-runtime"},
			},
			userConfigMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionUserConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: "same-runtime"},
			},
			expectedData: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: "same-runtime"},
		},
		{
			name:          "default lookup error is propagated",
			getError:      readErr,
			errorOnName:   SandboxInjectionConfigName,
			expectError:   true,
			errorContains: "config lookup failed",
		},
		{
			name: "user lookup error discards partial default config",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{KEY_RUNTIME_INJECTION_CONFIG: "default-runtime"},
			},
			getError:      readErr,
			errorOnName:   SandboxInjectionUserConfigName,
			expectError:   true,
			errorContains: "config lookup failed",
		},
		{
			name: "configmap with partial data",
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      SandboxInjectionConfigName,
					Namespace: getTestNamespace(),
				},
				Data: map[string]string{
					KEY_CSI_INJECTION_CONFIG: `{"mainContainer":{"env":[{"name":"ENV1","value":"val1"}]},"csiSidecar":[],"volume":[]}`,
				},
			},
			expectedData: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{"mainContainer":{"env":[{"name":"ENV1","value":"val1"}]},"csiSidecar":[],"volume":[]}`,
			},
			expectError: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fake client
			initObjs := []client.Object{}
			if tt.configMap != nil {
				initObjs = append(initObjs, tt.configMap)
			}
			if tt.userConfigMap != nil {
				initObjs = append(initObjs, tt.userConfigMap)
			}
			var lookups []string
			fakeClient := fake.NewClientBuilder().
				WithObjects(initObjs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						lookups = append(lookups, key.Name)
						if key.Namespace != getTestNamespace() {
							t.Errorf("unexpected configuration namespace %q", key.Namespace)
						}
						if tt.getError != nil && key.Name == tt.errorOnName {
							return tt.getError
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						// Simulate a client returning shared map data, so the test
						// can detect a loader that fails to copy its source.
						cm := obj.(*corev1.ConfigMap)
						if key.Name == SandboxInjectionConfigName {
							cm.Data = tt.configMap.Data
						} else {
							cm.Data = tt.userConfigMap.Data
						}
						return nil
					},
				}).
				Build()
			// Call the function
			configs, err := fetchInjectionConfiguration(ctx, fakeClient)
			expectedLookups := []string{SandboxInjectionConfigName, SandboxInjectionUserConfigName}
			if tt.getError != nil && tt.errorOnName == SandboxInjectionConfigName {
				expectedLookups = expectedLookups[:1]
			}
			if strings.Join(lookups, ",") != strings.Join(expectedLookups, ",") {
				t.Errorf("configuration lookups = %v, want %v", lookups, expectedLookups)
			}
			// Verify results
			if tt.expectError {
				if err == nil {
					t.Error("expected error, got nil")
				} else if tt.errorContains != "" && !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("expected error to contain %q, got %q", tt.errorContains, err.Error())
				}
				if !errors.Is(err, tt.getError) {
					t.Errorf("expected original lookup error %v, got %v", tt.getError, err)
				}
				if configs.Default != nil || configs.User != nil {
					t.Error("expected zero-value sources on error, got partial data")
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				data := configs.Merged()
				if data == nil {
					t.Fatal("expected non-nil merged map")
				}
				// Compare map lengths first for better error messages
				if len(data) != len(tt.expectedData) {
					t.Errorf("expected data length %d, got %d", len(tt.expectedData), len(data))
				}
				// Then compare individual keys and values
				for key, expectedValue := range tt.expectedData {
					if actualValue, exists := data[key]; !exists {
						t.Errorf("expected key %q to exist in data", key)
					} else if actualValue != expectedValue {
						t.Errorf("for key %q: expected value %q, got %q", key, expectedValue, actualValue)
					}
				}

				// Each merge is independent of both sources and earlier results.
				data["test-only"] = "merged mutation"
				if !maps.Equal(configs.Merged(), tt.expectedData) {
					t.Error("merged result shares map data with its sources")
				}
				for _, source := range []struct {
					name   string
					config *corev1.ConfigMap
					data   map[string]string
				}{
					{"default", tt.configMap, configs.Default},
					{"user", tt.userConfigMap, configs.User},
				} {
					if source.config == nil {
						if source.data != nil {
							t.Errorf("%s source should be nil when ConfigMap is absent", source.name)
						}
						continue
					}
					if source.data == nil {
						t.Fatalf("%s source should be non-nil for a present ConfigMap", source.name)
					}
					if !maps.Equal(source.data, source.config.Data) {
						t.Errorf("%s source = %v, want %v", source.name, source.data, source.config.Data)
					}
					original := maps.Clone(source.config.Data)
					source.data["test-only"] = "source mutation"
					if !maps.Equal(source.config.Data, original) {
						t.Errorf("mutating %s source changed the client's ConfigMap", source.name)
					}
				}
			}
		})
	}
}

func TestDoSidecarInjection(t *testing.T) {
	tests := []struct {
		name                   string
		sandbox                *agentsv1alpha1.Sandbox
		pod                    *corev1.Pod
		injectConfigMap        map[string]string
		expectRuntimeContainer bool
		expectCSIContainer     bool
		expectMainEnvCount     int
		expectCSIVolumeCount   int
	}{
		{
			name: "runtime injection only",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [
							{"name": "RUNTIME_ENV", "value": "test"},
							{"name": "DEBUG", "value": "true"}
						],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
			},
			expectRuntimeContainer: true,
			expectMainEnvCount:     2,
		},
		{
			name: "csi injection only",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [
							{"name": "csi-volume", "mountPath": "/mnt/csi"}
						]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [
						{"name": "csi-volume", "emptyDir": {}}
					]
				}`,
			},
			expectCSIContainer:   true,
			expectCSIVolumeCount: 1,
		},
		{
			name: "both runtime and csi injection",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [{"name": "RUNTIME", "value": "enabled"}],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
			},
			expectRuntimeContainer: true,
			expectCSIContainer:     true,
			expectMainEnvCount:     1,
			expectCSIVolumeCount:   1,
		},
		{
			name: "no injection needed - no annotations",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectConfigMap: map[string]string{},
		},
		// Container name conflict test cases
		{
			name: "runtime sidecar name conflict with existing container - skip injection",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
						{Name: "runtime-sidecar", Image: "existing:v1"}, // conflict with runtime sidecar in Containers
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [{"name": "RUNTIME_ENV", "value": "test"}],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
			},
			expectRuntimeContainer: false, // should NOT inject due to conflict in Containers
			expectMainEnvCount:     0,
		},
		{
			name: "runtime sidecar name conflict with existing initContainer - skip injection",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "runtime-sidecar", Image: "existing-init:v1"}, // conflict in initContainers
					},
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [{"name": "RUNTIME_ENV", "value": "test"}],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
			},
			expectRuntimeContainer: false, // should NOT inject due to conflict in InitContainers
			expectMainEnvCount:     0,
		},
		{
			name: "csi sidecar name conflict with existing container - skip injection",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
						{Name: "csi-sidecar", Image: "existing-csi:v1"}, // conflict with csi sidecar in Containers
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [{"name": "csi-volume", "mountPath": "/mnt/csi"}]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [{"name": "csi-volume", "emptyDir": {}}]
				}`,
			},
			expectCSIContainer:   false, // should NOT inject due to conflict in Containers
			expectCSIVolumeCount: 0,
		},
		{
			name: "csi sidecar name conflict with existing initContainer - skip injection",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "csi-sidecar", Image: "existing-init-csi:v1"}, // conflict in initContainers
					},
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [{"name": "csi-volume", "mountPath": "/mnt/csi"}]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [{"name": "csi-volume", "emptyDir": {}}]
				}`,
			},
			expectCSIContainer:   false, // should NOT inject due to conflict in InitContainers
			expectCSIVolumeCount: 0,
		},
		{
			name: "both injections enabled but runtime conflicts in Containers - only csi injected",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
						{Name: "runtime-sidecar", Image: "existing:v1"}, // conflict with runtime sidecar
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [{"name": "RUNTIME", "value": "enabled"}],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
			},
			expectRuntimeContainer: false, // should NOT inject due to conflict
			expectCSIContainer:     true,  // should inject - no conflict
			expectMainEnvCount:     0,
			expectCSIVolumeCount:   1,
		},
		{
			name: "both injections enabled but csi conflicts in Containers - only runtime injected",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
						{Name: "csi-sidecar", Image: "existing-csi:v1"}, // conflict with csi sidecar
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [{"name": "RUNTIME", "value": "enabled"}],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
			},
			expectRuntimeContainer: true,  // should inject - no conflict
			expectCSIContainer:     false, // should NOT inject due to conflict
			expectMainEnvCount:     1,
			expectCSIVolumeCount:   0,
		},
		{
			name: "both injections enabled but both conflict in InitContainers - neither injected",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "runtime-sidecar", Image: "existing-init:v1"}, // conflict in initContainers
						{Name: "csi-sidecar", Image: "existing-init-csi:v1"}, // conflict in initContainers
					},
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"env": [{"name": "RUNTIME", "value": "enabled"}],
						"volumeMounts": []
					},
					"csiSidecar": [{
						"name": "runtime-sidecar",
						"image": "runtime:v1"
					}],
					"volume": []
				}`,
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"name": "",
						"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]
					},
					"csiSidecar": [{
						"name": "csi-sidecar",
						"image": "csi:v1"
					}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
			},
			expectRuntimeContainer: false, // should NOT inject due to conflict
			expectCSIContainer:     false, // should NOT inject due to conflict
			expectMainEnvCount:     0,
			expectCSIVolumeCount:   0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			// Call the function
			err := doSidecarInjection(ctx, tt.sandbox, tt.pod, tt.injectConfigMap)
			// Verify no error
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// Verify container injection - both runtime and csi sidecars are injected to InitContainers
			runtimeContainerInjected := false
			csiContainerInjected := false
			// Check InitContainers for both runtime sidecar and csi sidecar
			// Use image to distinguish between pre-existing containers (for conflict tests) and injected containers
			for _, container := range tt.pod.Spec.InitContainers {
				// runtime sidecar injection uses image "runtime:v1"
				if container.Name == "runtime-sidecar" && container.Image == "runtime:v1" {
					runtimeContainerInjected = true
				}
				// csi sidecar injection uses image "csi:v1"
				if container.Name == "csi-sidecar" && container.Image == "csi:v1" {
					csiContainerInjected = true
				}
			}
			// Check main container in Containers
			for _, container := range tt.pod.Spec.Containers {
				if container.Name == "main" {
					// Check main container env count
					if tt.expectMainEnvCount > 0 && len(container.Env) != tt.expectMainEnvCount {
						t.Errorf("expected %d env vars in main container, got %d", tt.expectMainEnvCount, len(container.Env))
					}
					// Check main container volume mounts
					if tt.expectCSIVolumeCount > 0 && len(container.VolumeMounts) != tt.expectCSIVolumeCount {
						t.Errorf("expected %d volume mounts in main container, got %d", tt.expectCSIVolumeCount, len(container.VolumeMounts))
					}
				}
			}
			// Verify sidecar containers
			if tt.expectRuntimeContainer && !runtimeContainerInjected {
				t.Error("expected runtime sidecar container to be injected in InitContainers, but not found")
			}
			if !tt.expectRuntimeContainer && runtimeContainerInjected {
				t.Error("expected NO runtime sidecar injection due to conflict, but injection occurred")
			}
			if tt.expectCSIContainer && !csiContainerInjected {
				t.Error("expected csi sidecar container to be injected in InitContainers, but not found")
			}
			if !tt.expectCSIContainer && csiContainerInjected {
				t.Error("expected NO csi sidecar injection due to conflict, but injection occurred")
			}
			// Verify volume injection
			if tt.expectCSIVolumeCount > 0 {
				actualVolumeCount := len(tt.pod.Spec.Volumes)
				if actualVolumeCount < tt.expectCSIVolumeCount {
					t.Errorf("expected at least %d volumes, got %d", tt.expectCSIVolumeCount, actualVolumeCount)
				}
			}
			// Main container should always exist
			mainContainerFound := false
			for _, container := range tt.pod.Spec.Containers {
				if container.Name == "main" {
					mainContainerFound = true
					break
				}
			}
			if !mainContainerFound {
				t.Error("expected main container to still exist")
			}
		})
	}
}

func TestInjectConflicts(t *testing.T) {
	tests := []struct {
		name          string
		pod           *corev1.Pod
		config        SidecarInjectConfig
		expectError   bool
		errorContains string
	}{
		{
			name: "no conflicts",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{{Name: "main", Image: "nginx"}},
					InitContainers: []corev1.Container{{Name: "init-main", Image: "busybox"}},
					Volumes:        []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
				},
			},
			config: SidecarInjectConfig{
				Containers:     []corev1.Container{{Name: "sidecar", Image: "proxy:v1"}},
				InitContainers: []corev1.Container{{Name: "init-sidecar", Image: "init:v1"}},
				Volumes:        []corev1.Volume{{Name: "sidecar-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			},
			expectError: false,
		},
		{
			name: "container name conflict",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			config: SidecarInjectConfig{
				Containers: []corev1.Container{{Name: "main", Image: "proxy:v1"}},
			},
			expectError:   true,
			errorContains: "inject conflicting with container: main",
		},
		{
			name: "init container name conflict",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{{Name: "main", Image: "nginx"}},
					InitContainers: []corev1.Container{{Name: "init-setup", Image: "busybox"}},
				},
			},
			config: SidecarInjectConfig{
				InitContainers: []corev1.Container{{Name: "init-setup", Image: "init:v1"}},
			},
			expectError:   true,
			errorContains: "inject conflicting with init container: init-setup",
		},
		{
			name: "volume name conflict",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
					Volumes:    []corev1.Volume{{Name: "shared-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
				},
			},
			config: SidecarInjectConfig{
				Volumes: []corev1.Volume{{Name: "shared-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			},
			expectError:   true,
			errorContains: "inject conflicting with volume: shared-data",
		},
		{
			name: "multiple conflicts - reports first init container conflict",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{{Name: "app", Image: "nginx"}},
					InitContainers: []corev1.Container{{Name: "init-app", Image: "busybox"}},
					Volumes:        []corev1.Volume{{Name: "vol-a", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
				},
			},
			config: SidecarInjectConfig{
				InitContainers: []corev1.Container{{Name: "init-app", Image: "init:v1"}},
				Containers:     []corev1.Container{{Name: "app", Image: "proxy:v1"}},
				Volumes:        []corev1.Volume{{Name: "vol-a", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			},
			expectError:   true,
			errorContains: "init container: init-app",
		},
		{
			name: "empty config - no conflicts",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			config:      SidecarInjectConfig{},
			expectError: false,
		},
		{
			name: "empty pod - no conflicts",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{},
			},
			config: SidecarInjectConfig{
				Containers:     []corev1.Container{{Name: "sidecar", Image: "proxy:v1"}},
				InitContainers: []corev1.Container{{Name: "init-sidecar", Image: "init:v1"}},
				Volumes:        []corev1.Volume{{Name: "vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkInjectionConflicts(tt.pod, tt.config)
			if tt.expectError {
				if err == nil {
					t.Fatalf("expected error but got nil")
				}
				if !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("expected error containing %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestDoSidecarInjectionConflicts(t *testing.T) {
	tests := []struct {
		name            string
		sandbox         *agentsv1alpha1.Sandbox
		pod             *corev1.Pod
		injectConfigMap map[string]string
		expectError     bool
		errorContains   string
	}{
		{
			name: "traffic-proxy container conflict returns error",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
						{Name: "istio-proxy", Image: "existing-proxy:v1"},
					},
				},
			},
			injectConfigMap: map[string]string{
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {"name": ""},
					"csiSidecar": [],
					"volume": [],
					"containers": [{"name": "istio-proxy", "image": "istio:v1"}]
				}`,
			},
			expectError:   true,
			errorContains: "istio-proxy",
		},
		{
			name: "traffic-proxy init container conflict returns error",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{{Name: "main", Image: "nginx"}},
					InitContainers: []corev1.Container{{Name: "istio-init", Image: "existing:v1"}},
				},
			},
			injectConfigMap: map[string]string{
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {"name": ""},
					"csiSidecar": [],
					"volume": [],
					"initContainers": [{"name": "istio-init", "image": "istio-init:v1"}],
					"containers": [{"name": "istio-proxy", "image": "istio:v1"}]
				}`,
			},
			expectError:   true,
			errorContains: "istio-init",
		},
		{
			name: "traffic-proxy no conflict succeeds and injects correctly",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.agents.kruise.io/health-probe-rewrite": "false",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			injectConfigMap: map[string]string{
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {"name": ""},
					"csiSidecar": [],
					"volume": [],
					"initContainers": [{"name": "istio-init", "image": "istio-init:v1"}],
					"containers": [{"name": "istio-proxy", "image": "istio:v1"}],
					"annotations": {"sidecar.istio.io/status": "injected"},
					"labels": {"app.mesh": "true"}
				}`,
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			err := doSidecarInjection(ctx, tt.sandbox, tt.pod, tt.injectConfigMap)
			if tt.expectError {
				if err == nil {
					t.Fatalf("expected error but got nil")
				}
				if !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("expected error containing %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				// Verify successful injection applied correctly
				if tt.name == "traffic-proxy no conflict succeeds and injects correctly" {
					if utils.FindContainer("istio-proxy", tt.pod.Spec.Containers) == nil {
						t.Error("expected istio-proxy container to be injected")
					}
					if utils.FindContainer("istio-init", tt.pod.Spec.InitContainers) == nil {
						t.Error("expected istio-init init container to be injected")
					}
					if tt.pod.Labels["app.mesh"] != "true" {
						t.Error("expected label app.mesh=true to be injected")
					}
					if tt.pod.Annotations["sidecar.istio.io/status"] != "injected" {
						t.Error("expected annotation sidecar.istio.io/status=injected to be injected")
					}
				}
			}
		})
	}
}

func TestDoSidecarInjectionVirtualInterfaces(t *testing.T) {
	const (
		dind        = trafficproxy.DinDAnnotation
		rerouteEnv  = "AGENTIO_REROUTE_VIRTUAL_INTERFACES"
		nativeEnv   = "AGENTIO_NATIVE_NFTABLES"
		preserveEnv = "AGENTIO_PRESERVE_VIRTUAL_INTERFACE_LOCAL_TRAFFIC"
		reroute     = trafficproxy.RerouteVirtualInterfacesAnnotation
		proxy       = `{"initContainers":[
			{"name":"` + trafficproxy.AgentioInitContainerName + `","args":["proxy-init","-i","*"]},
			{"name":"traffic-proxy","args":["proxy","ztunnel"]}
		]}`
		legacy = `{"initContainers":[{"name":"` + trafficproxy.AgentioInitContainerName + `","args":["istio-iptables"]}]}`
	)
	dindEnv := func(interfaces string) []corev1.EnvVar {
		return []corev1.EnvVar{
			{Name: rerouteEnv, Value: interfaces},
			{Name: nativeEnv, Value: "true"},
			{Name: preserveEnv, Value: "true"},
		}
	}
	tests := []struct {
		name        string
		annotations map[string]string
		template    string
		wantEnv     []corev1.EnvVar
		wantErr     string
	}{
		{
			name:     "no annotation keeps the template",
			template: proxy,
		},
		{
			name:        "DinD selects Docker bridges and preserves local TCP",
			annotations: map[string]string{dind: "true"},
			template:    proxy,
			wantEnv:     dindEnv("docker0,br-*"),
		},
		{
			name:        "DinD replaces template env and preserves explicit arguments",
			annotations: map[string]string{dind: "true", reroute: "docker0,lab-*"},
			template: `{"initContainers":[{"name":"agentio-init","args":["proxy-init","-k","tap0"],"env":[
				{"name":"AGENTIO_NATIVE_NFTABLES","value":"false"},
				{"name":"AGENTIO_REDIRECT_DNS","value":"true"},
				{"name":"AGENTIO_REROUTE_VIRTUAL_INTERFACES","value":"tap0"}
			]}]}`,
			wantEnv: []corev1.EnvVar{
				{Name: nativeEnv, Value: "true"},
				{Name: "AGENTIO_REDIRECT_DNS", Value: "true"},
				{Name: rerouteEnv, Value: "docker0,lab-*"},
				{Name: preserveEnv, Value: "true"},
			},
		},
		{
			name:        "DinD supports the plus suffix",
			annotations: map[string]string{dind: "true", reroute: "bridge+"},
			template:    proxy,
			wantEnv:     dindEnv("bridge+"),
		},
		{
			name:        "disabled DinD preserves the existing virtual interface behavior",
			annotations: map[string]string{dind: "false", reroute: "tap0"},
			template:    proxy,
			wantEnv:     []corev1.EnvVar{{Name: rerouteEnv, Value: "tap0"}},
		},
		{
			name:        "invalid DinD boolean",
			annotations: map[string]string{dind: "maybe"},
			template:    proxy,
			wantErr:     dind,
		},
		{
			name: "DinD ignores standalone Agentio injector annotations",
			annotations: map[string]string{
				dind: "true",
				"traffic.sidecar.agentio.kruise.io/native-nftables": "false",
				"sidecar.agentio.kruise.io/interception-mode":       "NONE",
			},
			template: proxy,
			wantEnv:  dindEnv("docker0,br-*"),
		},
		{
			name:        "DinD rejects an explicit empty interface list",
			annotations: map[string]string{dind: "true", reroute: ""},
			template:    proxy,
			wantErr:     reroute,
		},
		{
			name:        "DinD delegates wildcard syntax to proxy-init",
			annotations: map[string]string{dind: "true", reroute: "docker0,*"},
			template:    proxy,
			wantEnv:     dindEnv("docker0,*"),
		},
		{
			name:        "DinD leaves templates without agentio-init unchanged",
			annotations: map[string]string{dind: "true"},
			template:    `{"initContainers":[{"name":"istio-init","args":["istio-iptables"]}]}`,
		},
		{
			name:        "reroute sets only the interface list",
			annotations: map[string]string{reroute: "tap0,tap1"},
			template:    proxy,
			wantEnv:     []corev1.EnvVar{{Name: rerouteEnv, Value: "tap0,tap1"}},
		},
		{
			name:        "explicit empty reroute clears the interface list",
			annotations: map[string]string{reroute: ""},
			template:    proxy,
			wantEnv:     []corev1.EnvVar{{Name: rerouteEnv, Value: ""}},
		},
		{
			name:        "preserves interface prefixes, empty entries and a 15-byte name",
			annotations: map[string]string{reroute: "tap+,tap*,,eth0.1234567890"},
			template:    proxy,
			wantEnv:     []corev1.EnvVar{{Name: rerouteEnv, Value: "tap+,tap*,,eth0.1234567890"}},
		},
		{
			name:        "reports the invalid entry in a list",
			annotations: map[string]string{reroute: "tap0,bad/name"},
			template:    proxy,
			wantErr:     reroute + `: invalid virtual interface name "bad/name"`,
		},
		{
			name:        "rejects whitespace in the interface name",
			annotations: map[string]string{reroute: "tap 0"},
			template:    legacy,
			wantErr:     reroute + `: invalid virtual interface name "tap 0"`,
		},
		{
			name:        "limits names by bytes",
			annotations: map[string]string{reroute: "tap12345678901é"},
			template:    proxy,
			wantErr:     reroute + `: invalid virtual interface name "tap12345678901é"`,
		},
		{
			name:        "rejects a colon",
			annotations: map[string]string{reroute: "eth0:1"},
			template:    proxy,
			wantErr:     reroute + `: invalid virtual interface name "eth0:1"`,
		},
		{
			name:        "rejects dot",
			annotations: map[string]string{reroute: "."},
			template:    proxy,
			wantErr:     reroute + `: invalid virtual interface name "."`,
		},
		{
			name:        "rejects dot dot",
			annotations: map[string]string{reroute: ".."},
			template:    proxy,
			wantErr:     reroute + `: invalid virtual interface name ".."`,
		},
		{
			name: "Istio annotations leave the template unchanged",
			annotations: map[string]string{
				"istio.io/reroute-virtual-interfaces":         "tap1",
				"traffic.sidecar.istio.io/kubevirtInterfaces": "net0",
			},
			template: legacy,
		},
		{
			name:        "skips validation without agentio-init",
			annotations: map[string]string{reroute: "bad/name"},
			template:    `{"initContainers":[{"name":"istio-init","args":["istio-iptables"]}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{}
			sandbox.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: tt.annotations}}
			config := map[string]string{KEY_TRAFFIC_PROXY_INJECTION_CONFIG: tt.template}
			err := doSidecarInjection(t.Context(), sandbox, pod, config)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				if len(pod.Spec.InitContainers) != 0 {
					t.Error("traffic-proxy was injected despite an invalid interface")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := pod.Spec.InitContainers[0].Env; !reflect.DeepEqual(got, tt.wantEnv) {
				t.Errorf("init env = %v, want %v", got, tt.wantEnv)
			}
			template, err := parseInjectConfig(t.Context(), KEY_TRAFFIC_PROXY_INJECTION_CONFIG, config)
			if err != nil {
				t.Fatal(err)
			}
			for i, original := range template.InitContainers {
				got := pod.Spec.InitContainers[i]
				if !reflect.DeepEqual(got.Args, original.Args) {
					t.Errorf("%s args changed to %q", got.Name, got.Args)
				}
				if original.Name != trafficproxy.AgentioInitContainerName && !reflect.DeepEqual(got.Env, original.Env) {
					t.Errorf("%s env changed to %v", got.Name, got.Env)
				}
			}
		})
	}
}

func TestDoSidecarInjectionDuplicateRuntimes(t *testing.T) {
	tests := []struct {
		name                   string
		sandbox                *agentsv1alpha1.Sandbox
		pod                    *corev1.Pod
		injectConfigMap        map[string]string
		expectRuntimeContainer bool
		expectCSIContainer     bool
		expectEgressContainer  bool
		expectInitContainers   int
		expectContainers       int
	}{
		{
			name: "duplicate runtime names - only first runtime processed",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {"env": [{"name": "RUNTIME_ENV", "value": "test"}], "volumeMounts": []},
					"csiSidecar": [{"name": "runtime-sidecar", "image": "runtime:v1"}],
					"volume": []
				}`,
			},
			expectRuntimeContainer: true,
			expectInitContainers:   1, // only one runtime-sidecar, not duplicated
		},
		{
			name: "duplicate csi runtime names - only first csi processed",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			injectConfigMap: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]},
					"csiSidecar": [{"name": "csi-sidecar", "image": "csi:v1"}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
			},
			expectCSIContainer:   true,
			expectInitContainers: 1, // only one csi-sidecar despite 3 runtime entries
		},
		{
			name: "duplicate traffic-proxy runtime names - only first processed",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
						{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			injectConfigMap: map[string]string{
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {},
					"csiSidecar": [],
					"volume": [{"name": "egress-vol", "emptyDir": {}}],
					"initContainers": [],
					"containers": [{"name": "egress-sidecar", "image": "egress:v1"}],
					"labels": {"egress": "enabled"},
					"annotations": {}
				}`,
			},
			expectEgressContainer: true,
			expectContainers:      2, // main + egress sidecar
		},
		{
			name: "mixed unique and duplicate runtimes - order preserved, first wins",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime}, // duplicate, should skip
						{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount}, // duplicate, should skip
					},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			injectConfigMap: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {"env": [{"name": "RUNTIME", "value": "on"}], "volumeMounts": []},
					"csiSidecar": [{"name": "runtime-sidecar", "image": "runtime:v1"}],
					"volume": []
				}`,
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]},
					"csiSidecar": [{"name": "csi-sidecar", "image": "csi:v1"}],
					"volume": [{"name": "csi-vol", "emptyDir": {}}]
				}`,
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{
					"mainContainer": {},
					"csiSidecar": [],
					"volume": [{"name": "egress-vol", "emptyDir": {}}],
					"initContainers": [],
					"containers": [{"name": "egress-sidecar", "image": "egress:v1"}],
					"labels": {},
					"annotations": {}
				}`,
			},
			expectRuntimeContainer: true,
			expectCSIContainer:     true,
			expectEgressContainer:  true,
			expectInitContainers:   2, // runtime-sidecar + csi-sidecar (no duplicates)
			expectContainers:       2, // main + egress-sidecar
		},
		{
			name: "empty runtime list - no injection",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec:       agentsv1alpha1.SandboxSpec{},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			},
			injectConfigMap:  map[string]string{},
			expectContainers: 1, // unchanged
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			err := doSidecarInjection(ctx, tt.sandbox, tt.pod, tt.injectConfigMap)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			runtimeContainerInjected := false
			csiContainerInjected := false
			for _, container := range tt.pod.Spec.InitContainers {
				if container.Name == "runtime-sidecar" && container.Image == "runtime:v1" {
					runtimeContainerInjected = true
				}
				if container.Name == "csi-sidecar" && container.Image == "csi:v1" {
					csiContainerInjected = true
				}
			}
			egressContainerInjected := false
			for _, container := range tt.pod.Spec.Containers {
				if container.Name == "egress-sidecar" && container.Image == "egress:v1" {
					egressContainerInjected = true
				}
			}

			if tt.expectRuntimeContainer && !runtimeContainerInjected {
				t.Error("expected runtime sidecar to be injected, but not found")
			}
			if !tt.expectRuntimeContainer && runtimeContainerInjected {
				t.Error("expected NO runtime sidecar injection, but injection occurred")
			}
			if tt.expectCSIContainer && !csiContainerInjected {
				t.Error("expected csi sidecar to be injected, but not found")
			}
			if !tt.expectCSIContainer && csiContainerInjected {
				t.Error("expected NO csi sidecar injection, but injection occurred")
			}
			if tt.expectEgressContainer && !egressContainerInjected {
				t.Error("expected egress sidecar to be injected, but not found")
			}
			if !tt.expectEgressContainer && egressContainerInjected {
				t.Error("expected NO egress sidecar injection, but injection occurred")
			}

			if tt.expectInitContainers > 0 {
				if len(tt.pod.Spec.InitContainers) != tt.expectInitContainers {
					t.Errorf("expected %d InitContainers, got %d", tt.expectInitContainers, len(tt.pod.Spec.InitContainers))
				}
			}
			if tt.expectContainers > 0 {
				if len(tt.pod.Spec.Containers) != tt.expectContainers {
					t.Errorf("expected %d Containers, got %d", tt.expectContainers, len(tt.pod.Spec.Containers))
				}
			}
		})
	}
}

// TestDoSidecarInjection_FixedOrder verifies CSI-first startup regardless of runtime declaration order.
func TestDoSidecarInjection_FixedOrder(t *testing.T) {
	runtimeConfig := `{
		"mainContainer": {"env": [{"name": "RUNTIME", "value": "on"}], "volumeMounts": []},
		"csiSidecar": [{"name": "runtime-sidecar", "image": "runtime:v1"}],
		"volume": []
	}`
	csiConfig := `{
		"mainContainer": {"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]},
		"csiSidecar": [{"name": "csi-sidecar", "image": "csi:v1"}],
		"volume": [{"name": "csi-vol", "emptyDir": {}}]
	}`

	tests := []struct {
		name     string
		runtimes []agentsv1alpha1.RuntimeConfig
		// expectSidecars is the ordered subsequence of known sidecar
		// container names ("runtime-sidecar" / "csi-sidecar") that MUST
		// appear in pod.Spec.InitContainers after injection. Other
		// containers (e.g. the user "main" container) are ignored.
		expectSidecars []string
	}{
		{
			name: "normal order: agent-runtime then csi-mount",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
			},
			expectSidecars: []string{"csi-sidecar", "runtime-sidecar"},
		},
		{
			name: "reversed order: csi-mount then agent-runtime",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
			},
			expectSidecars: []string{"csi-sidecar", "runtime-sidecar"},
		},
		{
			name: "reversed order with traffic-proxy interleaved",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
				{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
			},
			expectSidecars: []string{"csi-sidecar", "runtime-sidecar"},
		},
		{
			// Phase 1 must skip the absent csi-mount runtime and only
			// inject runtime-sidecar; InitContainers list must remain
			// well-formed (no panic, no stray csi-sidecar entry).
			// Note: the symmetric "only csi-mount" combination is
			// intentionally NOT covered here because csi-mount alone
			// cannot work in production -- the CSI dynamic mount flow
			// is driven by the agent-runtime sidecar (envd), so a pod
			// declaring csi-mount without agent-runtime is an invalid
			// business state and must not be modeled as a happy-path
			// test case.
			name: "only agent-runtime declared (csi-mount absent)",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
			},
			expectSidecars: []string{"runtime-sidecar"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: tt.runtimes,
				},
			}
			pod := &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			}
			injectConfigMap := map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG:       runtimeConfig,
				KEY_CSI_INJECTION_CONFIG:           csiConfig,
				KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
			}

			err := doSidecarInjection(context.Background(), sandbox, pod, injectConfigMap)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Extract only the known sidecar names from InitContainers
			// while preserving their relative order, then compare with
			// the expected subsequence. This keeps the assertion robust
			// even when only one of the two built-in runtimes is present.
			knownSidecars := map[string]struct{}{
				"runtime-sidecar": {},
				"csi-sidecar":     {},
			}
			var got []string
			for _, c := range pod.Spec.InitContainers {
				if _, ok := knownSidecars[c.Name]; ok {
					got = append(got, c.Name)
				}
			}
			if len(got) != len(tt.expectSidecars) {
				t.Fatalf("expected sidecars %v, got %v (full InitContainers=%v)", tt.expectSidecars, got, initContainerNames(pod))
			}
			for i := range tt.expectSidecars {
				if got[i] != tt.expectSidecars[i] {
					t.Errorf("InitContainers sidecar at position %d: expected %q, got %q (full sequence=%v)", i, tt.expectSidecars[i], got[i], got)
				}
			}
		})
	}
}

// TestDoSidecarInjection_CSIAndRuntimeBeforeTrafficProxy verifies the complete
// legacy ordering: built-in runtimes inject their containers first in the fixed
// csi -> agent-runtime order, while remaining runtimes such as istio
// (traffic-proxy) and ztunnel keep their declaration order afterwards.
func TestDoSidecarInjection_CSIAndRuntimeBeforeTrafficProxy(t *testing.T) {
	runtimeConfig := `{
		"mainContainer": {"env": [{"name": "RUNTIME", "value": "on"}], "volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]},
		"csiSidecar": [{"name": "agent-runtime", "image": "runtime:v1", "volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]}],
		"volume": [{"name": "csi-vol", "emptyDir": {}}]
	}`
	csiConfig := `{
		"mainContainer": {"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]},
		"csiSidecar": [
			{"name": "csi-sidecar", "image": "csi:v1"},
			{"name": "csi-agent-sidecar", "image": "csi-agent:v1"}
		],
		"volume": [{"name": "csi-vol", "emptyDir": {}}]
	}`
	trafficProxyConfig := `{
		"initContainers": [{"name": "istio-init", "image": "istio-init:v1"}],
		"containers": [{"name": "istio-proxy", "image": "istio:v1"}]
	}`
	ztunnelConfig := `{
		"initContainers": [{"name": "ztunnel", "image": "ztunnel:v1"}],
		"containers": [{"name": "ztunnel-proxy", "image": "ztunnel:v1"}]
	}`

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: agentsv1alpha1.SandboxSpec{
			// Declaration order deliberately puts traffic-proxy and ztunnel
			// before the built-in runtimes.
			Runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
				{Name: "ztunnel"},
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
			},
		},
	}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
		},
	}
	injectConfigMap := map[string]string{
		KEY_RUNTIME_INJECTION_CONFIG:       runtimeConfig,
		KEY_CSI_INJECTION_CONFIG:           csiConfig,
		KEY_TRAFFIC_PROXY_INJECTION_CONFIG: trafficProxyConfig,
		"ztunnel":                          ztunnelConfig,
	}

	if err := doSidecarInjection(context.Background(), sandbox, pod, injectConfigMap); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantVolumes := []corev1.Volume{{Name: "csi-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	if !reflect.DeepEqual(pod.Spec.Volumes, wantVolumes) {
		t.Errorf("volumes = %v, want exactly one shared CSI/runtime volume", pod.Spec.Volumes)
	}
	wantMounts := []corev1.VolumeMount{{Name: "csi-vol", MountPath: "/csi"}}
	if !reflect.DeepEqual(pod.Spec.Containers[0].VolumeMounts, wantMounts) {
		t.Errorf("main container mounts = %v, want exactly one shared CSI/runtime mount", pod.Spec.Containers[0].VolumeMounts)
	}
	wantInit := []string{"csi-sidecar", "csi-agent-sidecar", "agent-runtime", "istio-init", "ztunnel"}
	if got := initContainerNames(pod); !reflect.DeepEqual(got, wantInit) {
		t.Errorf("InitContainers = %v, want %v", got, wantInit)
	}

	gotContainers := make([]string, 0, len(pod.Spec.Containers))
	for _, c := range pod.Spec.Containers {
		gotContainers = append(gotContainers, c.Name)
	}
	wantContainers := []string{"main", "istio-proxy", "ztunnel-proxy"}
	if !reflect.DeepEqual(gotContainers, wantContainers) {
		t.Errorf("Containers = %v, want %v", gotContainers, wantContainers)
	}
}

// initContainerNames is a tiny test helper that extracts ordered
// InitContainer names for richer error messages.
func initContainerNames(pod *corev1.Pod) []string {
	names := make([]string, 0, len(pod.Spec.InitContainers))
	for _, c := range pod.Spec.InitContainers {
		names = append(names, c.Name)
	}
	return names
}

// TestDoSidecarInjection_CAInjection covers the CA bundle Volume / VolumeMount
// / EnvVar block embedded at the tail of doSidecarInjection. It exercises the
// two-tier gating contract:
//   - SecurityIdentityProviderGate is the cluster-level kill switch.
//   - Per-spec CABundleSpec.EnabledFor predicate (bound at controller startup
//     via identity.BindCAEnabledFor) is the only place runtime-level gating
//     lives.
//
// The test does not assert on legacy sidecar/CSI injection, only on the
// gateway CA artefacts produced by identity.InjectAllCAVolumes /
// InjectAllCAIntoContainers, so the mainline runtime injection code paths are
// kept untouched.
func TestDoSidecarInjection_CAInjection(t *testing.T) {
	const (
		caVolumeName = "sandbox-gateway-ca"
		caMountPath  = "/etc/ssl/certs/agent-identity/gateway-ca.crt"
		caEnvName    = "SSL_CERT_FILE"
	)

	// Minimal traffic-proxy injection template so parseInjectConfig succeeds
	// when the sandbox declares the runtime; the body is intentionally empty
	// to keep the focus of this test on CA injection.
	trafficProxyTemplate := map[string]string{
		KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
	}

	tests := []struct {
		name               string
		featureGateEnabled bool
		withTrafficProxy   bool
		// enabledForBinding controls how the gateway CABundleSpec's EnabledFor
		// predicate is wired before the call. nil means "do not bind" (community
		// baseline default), which causes specEnabled to treat the spec as
		// always enabled.
		enabledForBinding identity.SandboxPredicate
		expectCAInjected  bool
	}{
		{
			name:               "gate disabled, traffic-proxy present, predicate matches - gate kills CA injection",
			featureGateEnabled: false,
			withTrafficProxy:   true,
			enabledForBinding: func(sbx *agentsv1alpha1.Sandbox) bool {
				return IsRuntimeEnabled(sbx, agentsv1alpha1.RuntimeConfigForInjectTrafficProxy)
			},
			expectCAInjected: false,
		},
		{
			name:               "gate enabled, traffic-proxy present, predicate matches - CA injected",
			featureGateEnabled: true,
			withTrafficProxy:   true,
			enabledForBinding: func(sbx *agentsv1alpha1.Sandbox) bool {
				return IsRuntimeEnabled(sbx, agentsv1alpha1.RuntimeConfigForInjectTrafficProxy)
			},
			expectCAInjected: true,
		},
		{
			name:               "gate enabled, traffic-proxy missing, predicate vetoes - skip CA",
			featureGateEnabled: true,
			withTrafficProxy:   false,
			enabledForBinding: func(sbx *agentsv1alpha1.Sandbox) bool {
				return IsRuntimeEnabled(sbx, agentsv1alpha1.RuntimeConfigForInjectTrafficProxy)
			},
			expectCAInjected: false,
		},
		{
			name:               "gate enabled, traffic-proxy present, predicate forced false - skip CA",
			featureGateEnabled: true,
			withTrafficProxy:   true,
			enabledForBinding:  func(_ *agentsv1alpha1.Sandbox) bool { return false },
			expectCAInjected:   false,
		},
		{
			name:               "gate enabled, predicate unbound (community baseline default) - CA injected",
			featureGateEnabled: true,
			withTrafficProxy:   false,
			enabledForBinding:  nil,
			expectCAInjected:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.featureGateEnabled {
				if err := utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=true"); err != nil {
					t.Fatalf("set feature gate: %v", err)
				}
				t.Cleanup(func() {
					_ = utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=false")
				})
			}
			// Bind (or explicitly unbind) the gateway spec's EnabledFor predicate
			// for this case, and always restore to nil on cleanup so subsequent
			// test cases (and tests in other files) are not contaminated.
			identity.BindCAEnabledFor(identity.GatewayCABundleName, tt.enabledForBinding)
			t.Cleanup(func() {
				identity.BindCAEnabledFor(identity.GatewayCABundleName, nil)
			})

			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
			}
			injectConfigMap := map[string]string{}
			if tt.withTrafficProxy {
				sandbox.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{
					{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
				}
				injectConfigMap = trafficProxyTemplate
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			}

			if err := doSidecarInjection(context.Background(), sandbox, pod, injectConfigMap); err != nil {
				t.Fatalf("doSidecarInjection unexpected error: %v", err)
			}

			hasVolume := false
			for _, v := range pod.Spec.Volumes {
				if v.Name == caVolumeName {
					hasVolume = true
					if v.Secret == nil || v.Secret.SecretName != identity.GatewayCASecretName {
						t.Errorf("CA volume must reference Secret %q via SecretVolumeSource, got %+v",
							identity.GatewayCASecretName, v.VolumeSource)
					}
					break
				}
			}
			if hasVolume != tt.expectCAInjected {
				t.Errorf("pod CA volume present: got %v, want %v", hasVolume, tt.expectCAInjected)
			}

			if len(pod.Spec.Containers) == 0 {
				t.Fatalf("main container missing after injection")
			}
			main := pod.Spec.Containers[0]

			hasMount := false
			for _, vm := range main.VolumeMounts {
				if vm.Name == caVolumeName {
					hasMount = true
					if vm.MountPath != caMountPath {
						t.Errorf("CA mount path: got %q, want %q", vm.MountPath, caMountPath)
					}
					break
				}
			}
			if hasMount != tt.expectCAInjected {
				t.Errorf("main container CA mount present: got %v, want %v", hasMount, tt.expectCAInjected)
			}

			hasEnv := false
			for _, ev := range main.Env {
				if ev.Name == caEnvName {
					hasEnv = true
					if ev.Value != caMountPath {
						t.Errorf("%s value: got %q, want %q", caEnvName, ev.Value, caMountPath)
					}
					break
				}
			}
			if hasEnv != tt.expectCAInjected {
				t.Errorf("main container %s env present: got %v, want %v", caEnvName, hasEnv, tt.expectCAInjected)
			}
		})
	}
}

func TestInjectCsiCustomFuseRuntime(t *testing.T) {
	csiCustomFuseConfig := `{
		"mainContainer": {
			"name": "",
			"volumeMounts": [{"name": "mount-root", "mountPath": "/run/csi/mount-root", "mountPropagation": "HostToContainer"}]
		},
		"csiSidecar": [
			{"name": "csi-customfuse-agent-sidecar", "image": "csi-customfuse-agent:v1", "args": ["--socket=/run/cnfs/customfuse-mounter.sock"], "restartPolicy": "Always", "securityContext": {"privileged": true}, "volumeMounts": [{"name": "mount-root", "mountPath": "/run/csi/mount-root", "mountPropagation": "Bidirectional"}]}
		],
		"volume": [{"name": "mount-root", "emptyDir": {}}]
	}`

	csiConfig := `{
		"mainContainer": {
			"name": "",
			"volumeMounts": [{"name": "mount-root", "mountPath": "/run/csi/mount-root", "mountPropagation": "HostToContainer"}]
		},
		"csiSidecar": [
			{"name": "csi-sidecar", "image": "csi-plugin:v1", "args": ["--driver=nas,oss,customfuse"]},
			{"name": "csi-agent-sidecar", "image": "csi-agent:v1", "args": ["--socket=/run/cnfs/alinas-mounter.sock"]}
		],
		"volume": [{"name": "mount-root", "emptyDir": {}}]
	}`

	csiCustomFuseConfigWithCsiSidecar := `{
		"mainContainer": {"name": "", "volumeMounts": [{"name": "mount-root", "mountPath": "/run/csi/mount-root", "mountPropagation": "HostToContainer"}]},
		"csiSidecar": [
			{"name": "csi-sidecar", "image": "customfuse-csi:v1", "args": ["--driver=customfuse"], "restartPolicy": "Always"},
			{"name": "csi-customfuse-agent-sidecar", "image": "csi-customfuse-agent:v1", "args": ["--socket=/run/cnfs/customfuse-mounter.sock"], "restartPolicy": "Always", "securityContext": {"privileged": true}, "volumeMounts": [{"name": "mount-root", "mountPath": "/run/csi/mount-root", "mountPropagation": "Bidirectional"}]}
		],
		"volume": [{"name": "mount-root", "emptyDir": {}}]
	}`

	tests := []struct {
		name                 string
		runtimes             []agentsv1alpha1.RuntimeConfig
		injectionConfigData  map[string]string
		userConfigData       map[string]string
		expectError          bool
		errorContains        string
		expectInitContainers []string
	}{
		{
			name: "only csi-customfuse, self-contained config",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiCustomFuse},
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
			},
			injectionConfigData: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{"name":"","volumeMounts":[]},"csiSidecar":[{"name":"agent-runtime","image":"runtime:v1"}],"volume":[]}`,
			},
			userConfigData: map[string]string{
				KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG: csiCustomFuseConfigWithCsiSidecar,
			},
			expectError:          false,
			expectInitContainers: []string{"csi-sidecar", "csi-customfuse-agent-sidecar", "agent-runtime"},
		},
		{
			name: "csi + csi-customfuse, no name overlap",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiCustomFuse},
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
			},
			injectionConfigData: map[string]string{
				KEY_CSI_INJECTION_CONFIG:     csiConfig,
				KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{"name":"","volumeMounts":[]},"csiSidecar":[{"name":"agent-runtime","image":"runtime:v1"}],"volume":[]}`,
			},
			userConfigData: map[string]string{
				KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG: csiCustomFuseConfig,
			},
			expectError:          false,
			expectInitContainers: []string{"csi-sidecar", "csi-agent-sidecar", "csi-customfuse-agent-sidecar", "agent-runtime"},
		},
		{
			name: "csi + csi-customfuse, csi-customfuse config includes csi-sidecar → error",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiCustomFuse},
				{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
			},
			injectionConfigData: map[string]string{
				KEY_CSI_INJECTION_CONFIG:     csiConfig,
				KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{"name":"","volumeMounts":[]},"csiSidecar":[{"name":"agent-runtime","image":"runtime:v1"}],"volume":[]}`,
			},
			userConfigData: map[string]string{
				KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG: csiCustomFuseConfigWithCsiSidecar,
			},
			expectError:   true,
			errorContains: `sidecar "csi-sidecar" conflicts`,
		},
		{
			name:           "misplaced init container",
			runtimes:       []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectCsiCustomFuse}},
			userConfigData: map[string]string{KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG: `{"initContainers":[{"name":"client"}]}`},
			expectError:    true, errorContains: `use csiSidecar`,
		}, {
			name:           "duplicate sidecars",
			runtimes:       []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectCsiCustomFuse}},
			userConfigData: map[string]string{KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG: `{"csiSidecar":[{"name":"client"},{"name":"client"}]}`},
			expectError:    true, errorContains: `sidecar "client" conflicts`,
		}, {
			name:           "conflicts with workload",
			runtimes:       []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectCsiCustomFuse}},
			userConfigData: map[string]string{KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG: `{"csiSidecar":[{"name":"main"}]}`},
			expectError:    true, errorContains: `sidecar "main" conflicts`,
		}, {
			name: "only csi-customfuse, no user config → error",
			runtimes: []agentsv1alpha1.RuntimeConfig{
				{Name: agentsv1alpha1.RuntimeConfigForInjectCsiCustomFuse},
			},
			injectionConfigData: map[string]string{},
			userConfigData:      nil,
			expectError:         true,
			errorContains:       "not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: tt.runtimes,
				},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "app:v1"},
					},
				},
			}

			mergedConfig := make(map[string]string)
			maps.Copy(mergedConfig, tt.injectionConfigData)
			if tt.userConfigData != nil {
				maps.Copy(mergedConfig, tt.userConfigData)
			}

			_, err := injectRuntimeSidecars(context.Background(), sandbox, pod, mergedConfig, nil)
			if tt.expectError {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.errorContains)
				}
				if !strings.Contains(err.Error(), tt.errorContains) {
					t.Fatalf("expected error containing %q, got %q", tt.errorContains, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			actualNames := make([]string, 0, len(pod.Spec.InitContainers))
			for _, ic := range pod.Spec.InitContainers {
				actualNames = append(actualNames, ic.Name)
			}
			if !reflect.DeepEqual(actualNames, tt.expectInitContainers) {
				t.Errorf("init containers: got %v, want %v", actualNames, tt.expectInitContainers)
			}

			// Both runtimes must share one volume and one workload mount path.
			if len(pod.Spec.Volumes) != 1 || pod.Spec.Volumes[0].Name != "mount-root" {
				t.Fatalf("expected one shared mount-root volume, got %v", pod.Spec.Volumes)
			}
			mounts := pod.Spec.Containers[0].VolumeMounts
			if len(mounts) != 1 || mounts[0].Name != "mount-root" || mounts[0].MountPath != "/run/csi/mount-root" {
				t.Fatalf("unexpected workload mounts: %v", mounts)
			}
			if mounts[0].MountPropagation == nil || *mounts[0].MountPropagation != corev1.MountPropagationHostToContainer {
				t.Errorf("workload mount must receive propagated mounts: %v", mounts[0])
			}
			var config SidecarInjectConfig
			if err := json.Unmarshal([]byte(tt.userConfigData[KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG]), &config); err != nil {
				t.Fatal(err)
			}
			// Preserve the custom client's command, privileges, restart policy,
			// and mount propagation rather than checking container names alone.
			for _, expected := range config.Sidecars {
				for _, actual := range pod.Spec.InitContainers {
					if actual.Name == expected.Name && !reflect.DeepEqual(actual, expected) {
						t.Errorf("sidecar %s changed during injection: got %+v, want %+v", expected.Name, actual, expected)
					}
				}
			}
		})
	}
}

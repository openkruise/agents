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

package cli

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kruiseappsv1alpha1 "github.com/openkruise/kruise-api/apps/v1alpha1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/client/clientset/versioned/fake"
)

func TestRestartSandbox(t *testing.T) {
	inlineSandbox := func() *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sbx",
				Namespace: "default",
			},
			Spec: agentsv1alpha1.SandboxSpec{
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							InitContainers: []corev1.Container{
								{Name: "init", Image: "busybox:1.0"},
							},
							Containers: []corev1.Container{
								{Name: "main", Image: "nginx:1.0"},
								{Name: "sidecar", Image: "envoy:1.0"},
							},
						},
					},
				},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
		}
	}

	tests := []struct {
		name                string
		sandboxName         string
		namespace           string
		containers          []string
		allContainers       bool
		failurePolicy       string
		seedSandboxes       []*agentsv1alpha1.Sandbox
		seedCRRs            []*kruiseappsv1alpha1.ContainerRecreateRequest
		expectError         string
		expectCreated       bool
		expectPodName       string
		expectContains      []string
		expectFailurePolicy string
	}{
		{
			name:                "restart specific container",
			sandboxName:         "test-sbx",
			namespace:           "default",
			containers:          []string{"main"},
			seedSandboxes:       []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectCreated:       true,
			expectContains:      []string{"main"},
			expectFailurePolicy: "Fail",
		},
		{
			name:        "restart targets the bound pod name",
			sandboxName: "test-sbx",
			namespace:   "default",
			containers:  []string{"main"},
			seedSandboxes: []*agentsv1alpha1.Sandbox{func() *agentsv1alpha1.Sandbox {
				sbx := inlineSandbox()
				sbx.Status.PodInfo.Name = "bound-pod"
				return sbx
			}()},
			expectCreated:       true,
			expectPodName:       "bound-pod",
			expectContains:      []string{"main"},
			expectFailurePolicy: "Fail",
		},
		{
			name:                "restart multiple containers",
			sandboxName:         "test-sbx",
			namespace:           "default",
			containers:          []string{"main", "sidecar"},
			seedSandboxes:       []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectCreated:       true,
			expectContains:      []string{"main", "sidecar"},
			expectFailurePolicy: "Fail",
		},
		{
			name:                "restart all containers with --all flag",
			sandboxName:         "test-sbx",
			namespace:           "default",
			allContainers:       true,
			seedSandboxes:       []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectCreated:       true,
			expectContains:      []string{"main", "sidecar"},
			expectFailurePolicy: "Fail",
		},
		{
			name:          "no flags returns error with available containers",
			sandboxName:   "test-sbx",
			namespace:     "default",
			seedSandboxes: []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectError:   "no containers specified",
		},
		{
			name:          "--all conflicts with -c",
			sandboxName:   "test-sbx",
			namespace:     "default",
			containers:    []string{"main"},
			allContainers: true,
			seedSandboxes: []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectError:   "--all cannot be used together with -c",
		},
		{
			name:          "container not found",
			sandboxName:   "test-sbx",
			namespace:     "default",
			containers:    []string{"nonexistent"},
			seedSandboxes: []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectError:   "container \"nonexistent\" not found",
		},
		{
			name:        "sandbox not found",
			sandboxName: "nonexistent",
			namespace:   "default",
			containers:  []string{"main"},
			expectError: "failed to get sandbox",
		},
		{
			name:        "sandbox not running",
			sandboxName: "pending-sbx",
			namespace:   "default",
			containers:  []string{"main"},
			seedSandboxes: []*agentsv1alpha1.Sandbox{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pending-sbx",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{
										{Name: "main", Image: "nginx:1.0"},
									},
								},
							},
						},
					},
					Status: agentsv1alpha1.SandboxStatus{
						Phase: agentsv1alpha1.SandboxPending,
					},
				},
			},
			expectError: "is not running",
		},
		{
			name:                "Ignore failure policy creates CRR with Ignore policy",
			sandboxName:         "test-sbx",
			namespace:           "default",
			containers:          []string{"main", "sidecar"},
			failurePolicy:       "Ignore",
			seedSandboxes:       []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectCreated:       true,
			expectContains:      []string{"main", "sidecar"},
			expectFailurePolicy: "Ignore",
		},
		{
			name:          "invalid failure policy returns error",
			sandboxName:   "test-sbx",
			namespace:     "default",
			containers:    []string{"main"},
			failurePolicy: "Retry",
			seedSandboxes: []*agentsv1alpha1.Sandbox{inlineSandbox()},
			expectError:   "invalid failure-policy",
		},
		{
			name:          "active CRR exists returns error",
			sandboxName:   "test-sbx",
			namespace:     "default",
			containers:    []string{"main"},
			seedSandboxes: []*agentsv1alpha1.Sandbox{inlineSandbox()},
			seedCRRs: []*kruiseappsv1alpha1.ContainerRecreateRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sbx-restart",
						Namespace: "default",
					},
					Spec: kruiseappsv1alpha1.ContainerRecreateRequestSpec{
						PodName: "test-sbx",
						Containers: []kruiseappsv1alpha1.ContainerRecreateRequestContainer{
							{Name: "main"},
						},
					},
					Status: kruiseappsv1alpha1.ContainerRecreateRequestStatus{
						Phase: kruiseappsv1alpha1.ContainerRecreateRequestRecreating,
					},
				},
			},
			expectError: "an active ContainerRecreateRequest",
		},
		{
			name:          "completed CRR is replaced by new CRR",
			sandboxName:   "test-sbx",
			namespace:     "default",
			containers:    []string{"main"},
			seedSandboxes: []*agentsv1alpha1.Sandbox{inlineSandbox()},
			seedCRRs: []*kruiseappsv1alpha1.ContainerRecreateRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sbx-restart",
						Namespace: "default",
					},
					Spec: kruiseappsv1alpha1.ContainerRecreateRequestSpec{
						PodName: "test-sbx",
						Containers: []kruiseappsv1alpha1.ContainerRecreateRequestContainer{
							{Name: "sidecar"},
						},
					},
					Status: kruiseappsv1alpha1.ContainerRecreateRequestStatus{
						Phase: kruiseappsv1alpha1.ContainerRecreateRequestCompleted,
					},
				},
			},
			expectCreated:       true,
			expectContains:      []string{"main"},
			expectFailurePolicy: "Fail",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agentsCS := fake.NewSimpleClientset()
			for _, sbx := range tt.seedSandboxes {
				_, err := agentsCS.ApiV1alpha1().Sandboxes(sbx.Namespace).Create(
					context.TODO(), sbx, metav1.CreateOptions{},
				)
				assert.NoError(t, err)
			}

			kruiseCS := newFakeKruiseClientset()
			for _, crr := range tt.seedCRRs {
				kruiseCS.AppsV1alpha1().ContainerRecreateRequests(crr.Namespace).Create(
					context.TODO(), crr, metav1.CreateOptions{},
				)
			}

			opts := &restartOptions{
				global: &GlobalOptions{
					Namespace: tt.namespace,
				},
				containers:    tt.containers,
				allContainers: tt.allContainers,
				failurePolicy: tt.failurePolicy,
			}

			err := runRestartWithClients(agentsCS.ApiV1alpha1(), kruiseCS, opts, tt.sandboxName)

			if tt.expectError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				assert.NoError(t, err)
			}

			if tt.expectCreated {
				list, listErr := kruiseCS.AppsV1alpha1().ContainerRecreateRequests(tt.namespace).List(
					context.TODO(), metav1.ListOptions{},
				)
				assert.NoError(t, listErr)
				assert.Len(t, list.Items, 1)

				created := &list.Items[0]
				assert.Equal(t, tt.sandboxName+"-restart", created.Name)
				wantPodName := tt.sandboxName
				if tt.expectPodName != "" {
					wantPodName = tt.expectPodName
				}
				assert.Equal(t, wantPodName, created.Spec.PodName)

				var containerNames []string
				for _, c := range created.Spec.Containers {
					containerNames = append(containerNames, c.Name)
				}
				assert.Equal(t, tt.expectContains, containerNames)

				if tt.expectFailurePolicy != "" {
					assert.NotNil(t, created.Spec.Strategy)
					assert.Equal(t, kruiseappsv1alpha1.ContainerRecreateRequestFailurePolicyType(tt.expectFailurePolicy), created.Spec.Strategy.FailurePolicy)
				}
			}
		})
	}
}

func TestExtractContainerNames(t *testing.T) {
	tests := []struct {
		name        string
		sandbox     *agentsv1alpha1.Sandbox
		expected    []string
		expectError string
	}{
		{
			name: "inline template with containers",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "app"},
									{Name: "sidecar"},
								},
							},
						},
					},
				},
			},
			expected: []string{"app", "sidecar"},
		},
		{
			name: "missing inline template",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
			},
			expectError: "has no inline template",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := extractContainerNames(tt.sandbox)

			if tt.expectError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestValidateContainerNames(t *testing.T) {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{{Name: "init"}},
						Containers:     []corev1.Container{{Name: "main"}, {Name: "sidecar"}},
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		containers  []string
		expectError string
	}{
		{
			name:       "valid container",
			containers: []string{"main"},
		},
		{
			name:        "init container",
			containers:  []string{"init"},
			expectError: "container \"init\" in sandbox \"test\" is an init container",
		},
		{
			name:       "multiple valid containers",
			containers: []string{"main", "sidecar"},
		},
		{
			name:        "init container among valid containers",
			containers:  []string{"main", "init"},
			expectError: "is an init container",
		},
		{
			name:        "repeated container",
			containers:  []string{"main", "sidecar", "main"},
			expectError: "container \"main\" is specified more than once",
		},
		{
			name:        "unknown container",
			containers:  []string{"unknown"},
			expectError: "container \"unknown\" not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateContainerNames(sbx, tt.containers)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

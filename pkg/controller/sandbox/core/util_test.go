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

package core

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

func TestHashPodTemplate(t *testing.T) {
	tests := []struct {
		name                              string
		sandbox                           *agentsv1alpha1.Sandbox
		expectedHash                      string
		expectedHashWithoutImageResources string
		validateDifferentHashes           bool
	}{
		{
			name: "basic sandbox with containers",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "test-container",
										Image: "nginx:latest",
										Resources: corev1.ResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceCPU:    resource.MustParse("100m"),
												corev1.ResourceMemory: resource.MustParse("128Mi"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
			validateDifferentHashes: true,
		},
		{
			name: "sandbox with init containers",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								InitContainers: []corev1.Container{
									{
										Name:  "init-container",
										Image: "busybox:latest",
										Resources: corev1.ResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceCPU:    resource.MustParse("50m"),
												corev1.ResourceMemory: resource.MustParse("64Mi"),
											},
										},
									},
								},
								Containers: []corev1.Container{
									{
										Name:  "test-container",
										Image: "nginx:latest",
									},
								},
							},
						},
					},
				},
			},
			validateDifferentHashes: true,
		},
		{
			name: "sandbox with multiple containers",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								InitContainers: []corev1.Container{
									{
										Name:  "init-container-1",
										Image: "busybox:1.28",
										Resources: corev1.ResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceCPU:    resource.MustParse("50m"),
												corev1.ResourceMemory: resource.MustParse("64Mi"),
											},
										},
									},
									{
										Name:  "init-container-2",
										Image: "alpine:latest",
									},
								},
								Containers: []corev1.Container{
									{
										Name:  "app-container",
										Image: "myapp:1.0",
										Resources: corev1.ResourceRequirements{
											Limits: corev1.ResourceList{
												corev1.ResourceCPU:    resource.MustParse("500m"),
												corev1.ResourceMemory: resource.MustParse("512Mi"),
											},
										},
									},
									{
										Name:  "sidecar-container",
										Image: "sidecar:latest",
									},
								},
							},
						},
					},
				},
			},
			validateDifferentHashes: true,
		},
		{
			name: "sandbox with empty containers",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{},
							},
						},
					},
				},
			},
			validateDifferentHashes: false, // Both hashes should be the same when no containers have images/resources
		},
		{
			name: "sandbox with labels in template but empty containers",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"app": "test",
								},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{},
							},
						},
					},
				},
			},
			validateDifferentHashes: true,
		},
		{
			name: "sandbox with volumes and other fields",
			sandbox: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"app": "test",
								},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "test-container",
										Image: "nginx:latest",
									},
								},
								Volumes: []corev1.Volume{
									{
										Name: "test-volume",
										VolumeSource: corev1.VolumeSource{
											EmptyDir: &corev1.EmptyDirVolumeSource{},
										},
									},
								},
								NodeSelector: map[string]string{
									"kubernetes.io/os": "linux",
								},
							},
						},
					},
				},
			},
			validateDifferentHashes: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hash, hashWithoutImageResources := revision.HashPodTemplate(tt.sandbox.Spec.Template)

			// Verify both hashes are not empty
			if hash == "" {
				t.Errorf("HashPodTemplate() returned empty hash")
			}
			if hashWithoutImageResources == "" {
				t.Errorf("HashPodTemplate() returned empty hashWithoutImageResources")
			}

			// Verify consistency - same input should always produce same output
			hash2, hashWithoutImageResources2 := revision.HashPodTemplate(tt.sandbox.Spec.Template)
			if hash != hash2 {
				t.Errorf("HashPodTemplate() is not consistent for hash: got %s, want %s", hash, hash2)
			}
			if hashWithoutImageResources != hashWithoutImageResources2 {
				t.Errorf("HashPodTemplate() is not consistent for hashWithoutImageResources: got %s, want %s", hashWithoutImageResources, hashWithoutImageResources2)
			}

			// Validate that hashes have expected format (from HashData function)
			if len(hash) < 5 || len(hashWithoutImageResources) < 5 { // Basic length check
				t.Errorf("HashPodTemplate() returned hashes that are too short: %s, %s", hash, hashWithoutImageResources)
			}

			// Check if the hashes should be different based on the presence of images/resources
			if tt.validateDifferentHashes {
				if hash == hashWithoutImageResources {
					t.Errorf("Expected different hashes when image/resources are present, but got same: %s", hash)
				}
			} else {
				if hash != hashWithoutImageResources {
					t.Errorf("Expected same hashes when no image/resources differences, but got different: %s vs %s", hash, hashWithoutImageResources)
				}
			}
		})
	}
}

func TestHashPodTemplateWithNilTemplate(t *testing.T) {
	sandbox := &agentsv1alpha1.Sandbox{
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: nil,
			},
		},
	}

	hash, hashWithoutImageResources := revision.HashPodTemplate(sandbox.Spec.Template)
	if hash != "" {
		t.Fatalf("expected empty hash, got %q", hash)
	}
	if hashWithoutImageResources != "" {
		t.Fatalf("expected empty hashWithoutImageResources, got %q", hashWithoutImageResources)
	}
}

func TestHashPodTemplateWithDifferentImages(t *testing.T) {
	// Test that changing only image results in different full hash but same hash without image/resources
	sandbox1 := &agentsv1alpha1.Sandbox{
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:1.19", // Different image
							},
						},
					},
				},
			},
		},
	}

	sandbox2 := &agentsv1alpha1.Sandbox{
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:1.20", // Different image
							},
						},
					},
				},
			},
		},
	}

	hash1, hashWithoutImageResources1 := revision.HashPodTemplate(sandbox1.Spec.Template)
	hash2, hashWithoutImageResources2 := revision.HashPodTemplate(sandbox2.Spec.Template)

	// Full hashes should be different because images are different
	if hash1 == hash2 {
		t.Errorf("Expected different full hashes for different images, but got same: %s", hash1)
	}

	// Hashes without images/resources should be the same
	if hashWithoutImageResources1 != hashWithoutImageResources2 {
		t.Errorf("Expected same hashes without images/resources, but got different: %s vs %s",
			hashWithoutImageResources1, hashWithoutImageResources2)
	}
}

func TestHashPodTemplateWithDifferentResources(t *testing.T) {
	// Test that changing only resources results in different full hash but same hash without image/resources
	sandbox1 := &agentsv1alpha1.Sandbox{
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:latest",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("100m"),
										corev1.ResourceMemory: resource.MustParse("128Mi"),
									},
								},
							},
						},
					},
				},
			},
		},
	}

	sandbox2 := &agentsv1alpha1.Sandbox{
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:latest",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("200m"),  // Different resource
										corev1.ResourceMemory: resource.MustParse("256Mi"), // Different resource
									},
								},
							},
						},
					},
				},
			},
		},
	}

	hash1, hashWithoutImageResources1 := revision.HashPodTemplate(sandbox1.Spec.Template)
	hash2, hashWithoutImageResources2 := revision.HashPodTemplate(sandbox2.Spec.Template)

	// Full hashes should be different because resources are different
	if hash1 == hash2 {
		t.Errorf("Expected different full hashes for different resources, but got same: %s", hash1)
	}

	// Hashes without images/resources should be the same
	if hashWithoutImageResources1 != hashWithoutImageResources2 {
		t.Errorf("Expected same hashes without images/resources, but got different: %s vs %s",
			hashWithoutImageResources1, hashWithoutImageResources2)
	}
}

func TestGeneratePVCName(t *testing.T) {
	tests := []struct {
		name         string
		templateName string
		sandboxName  string
		expectError  bool
		expectName   string
	}{
		{
			name:         "normal case",
			templateName: "www",
			sandboxName:  "test-sandbox",
			expectError:  false,
			expectName:   "www-test-sandbox",
		},
		{
			name:         "template name with hyphen",
			templateName: "data-volume",
			sandboxName:  "test-sandbox",
			expectError:  false,
			expectName:   "data-volume-test-sandbox",
		},
		{
			name:         "sandbox name with number",
			templateName: "cache",
			sandboxName:  "app-123",
			expectError:  false,
			expectName:   "cache-app-123",
		},
		{
			name:         "empty template name",
			templateName: "",
			sandboxName:  "test-sandbox",
			expectError:  true,
		},
		{
			name:         "empty sandbox name",
			templateName: "www",
			sandboxName:  "",
			expectError:  true,
		},
		{
			name:         "both empty names",
			templateName: "",
			sandboxName:  "",
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := GeneratePVCName(tt.templateName, tt.sandboxName)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error but got none")
				}
				// Verify that the error message is meaningful
				if err != nil && err.Error() == "" {
					t.Errorf("Expected error message but got empty string")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if result != tt.expectName {
					t.Errorf("Expected name %s, but got %s", tt.expectName, result)
				}
			}
		})
	}
}

func TestGeneratePodFromSandbox(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name    string
		sandbox *agentsv1alpha1.Sandbox

		revision string
		wantErr  bool
		checkPod func(t *testing.T, pod *corev1.Pod)
	}{
		{
			name: "inline template - basic pod generation",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "app", Image: "nginx:latest"},
								},
							},
						},
					},
				},
			},
			revision: "rev-001",
			wantErr:  false,
			checkPod: func(t *testing.T, pod *corev1.Pod) {
				if pod.Name != "test-sandbox" {
					t.Errorf("pod.Name = %s, want test-sandbox", pod.Name)
				}
				if pod.Namespace != "default" {
					t.Errorf("pod.Namespace = %s, want default", pod.Namespace)
				}
				if len(pod.OwnerReferences) != 1 {
					t.Errorf("expected 1 owner reference, got %d", len(pod.OwnerReferences))
				}
				if pod.Annotations[utils.PodAnnotationCreatedBy] != utils.CreatedBySandbox {
					t.Errorf("annotation %s = %s, want %s", utils.PodAnnotationCreatedBy, pod.Annotations[utils.PodAnnotationCreatedBy], utils.CreatedBySandbox)
				}
				if pod.Labels[utils.PodLabelCreatedBy] != utils.CreatedBySandbox {
					t.Errorf("label %s = %s, want %s", utils.PodLabelCreatedBy, pod.Labels[utils.PodLabelCreatedBy], utils.CreatedBySandbox)
				}
				if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != "rev-001" {
					t.Errorf("label PodLabelTemplateHash = %s, want rev-001", pod.Labels[agentsv1alpha1.PodLabelTemplateHash])
				}
				if len(pod.Spec.Containers) != 1 || pod.Spec.Containers[0].Image != "nginx:latest" {
					t.Errorf("unexpected containers: %v", pod.Spec.Containers)
				}
			},
		},
		{
			name: "inline template - with labels and annotations from template",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "labeled-sandbox",
					Namespace: "default",
					UID:       "3f2b8c1e-9d47-4a06-b1c2-8e5f0a7d3c91",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"env": "prod",
									// TrafficPolicy selects pods by these labels, so a
									// template-supplied value must not survive.
									agentsv1alpha1.LabelSandboxUID:  "spoofed-uid",
									agentsv1alpha1.LabelSandboxName: "spoofed-name",
								},
								Annotations: map[string]string{"team": "platform"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "app", Image: "nginx:latest"},
								},
							},
						},
					},
				},
			},
			revision: "rev-abc",
			wantErr:  false,
			checkPod: func(t *testing.T, pod *corev1.Pod) {
				if pod.Labels["env"] != "prod" {
					t.Errorf("label env = %s, want prod", pod.Labels["env"])
				}
				if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != "rev-abc" {
					t.Errorf("label PodLabelTemplateHash = %s, want rev-abc", pod.Labels[agentsv1alpha1.PodLabelTemplateHash])
				}
				if got, want := pod.Labels[agentsv1alpha1.LabelSandboxUID], "3f2b8c1e-9d47-4a06-b1c2-8e5f0a7d3c91"; got != want {
					t.Errorf("label LabelSandboxUID = %s, want %s", got, want)
				}
				if got, want := pod.Labels[agentsv1alpha1.LabelSandboxName], "labeled-sandbox"; got != want {
					t.Errorf("label LabelSandboxName = %s, want %s", got, want)
				}
				if pod.Annotations["team"] != "platform" {
					t.Errorf("annotation team = %s, want platform", pod.Annotations["team"])
				}
				if pod.Annotations[utils.PodAnnotationCreatedBy] != utils.CreatedBySandbox {
					t.Errorf("annotation CreatedBy missing or wrong: %s", pod.Annotations[utils.PodAnnotationCreatedBy])
				}
				if pod.Labels[utils.PodLabelCreatedBy] != utils.CreatedBySandbox {
					t.Errorf("label CreatedBy missing or wrong: %s", pod.Labels[utils.PodLabelCreatedBy])
				}
			},
		},
		{
			name: "inline template - sandbox name at the label-value limit keeps the name label",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      strings.Repeat("a", validation.LabelValueMaxLength),
					Namespace: "default",
					UID:       "3f2b8c1e-9d47-4a06-b1c2-8e5f0a7d3c91",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "app", Image: "nginx:latest"},
								},
							},
						},
					},
				},
			},
			revision: "rev-len",
			wantErr:  false,
			checkPod: func(t *testing.T, pod *corev1.Pod) {
				if got, want := pod.Labels[agentsv1alpha1.LabelSandboxName], pod.Name; got != want {
					t.Errorf("label LabelSandboxName = %s, want %s", got, want)
				}
				if got, want := pod.Labels[agentsv1alpha1.LabelSandboxUID], "3f2b8c1e-9d47-4a06-b1c2-8e5f0a7d3c91"; got != want {
					t.Errorf("label LabelSandboxUID = %s, want %s", got, want)
				}
			},
		},
		{
			name: "inline template - sandbox name beyond the label-value limit drops the name label",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      strings.Repeat("a", validation.LabelValueMaxLength+1),
					Namespace: "default",
					UID:       "3f2b8c1e-9d47-4a06-b1c2-8e5f0a7d3c91",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									// The pod copies the template's label map, so a
									// value already there survives unless deleted.
									agentsv1alpha1.LabelSandboxName: "some-other-sandbox",
								},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "app", Image: "nginx:latest"},
								},
							},
						},
					},
				},
			},
			revision: "rev-len",
			wantErr:  false,
			checkPod: func(t *testing.T, pod *corev1.Pod) {
				if got, ok := pod.Labels[agentsv1alpha1.LabelSandboxName]; ok {
					t.Errorf("label LabelSandboxName = %s, want it absent", got)
				}
				if got, want := pod.Labels[agentsv1alpha1.LabelSandboxUID], "3f2b8c1e-9d47-4a06-b1c2-8e5f0a7d3c91"; got != want {
					t.Errorf("label LabelSandboxUID = %s, want %s", got, want)
				}
			},
		},
		{
			name: "inline template - with volumeClaimTemplates",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pvc-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "app", Image: "nginx:latest"},
								},
							},
						},
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{
								ObjectMeta: metav1.ObjectMeta{Name: "data"},
								Spec: corev1.PersistentVolumeClaimSpec{
									AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("1Gi"),
										},
									},
								},
							},
						},
					},
				},
			},
			revision: "rev-002",
			wantErr:  false,
			checkPod: func(t *testing.T, pod *corev1.Pod) {
				if len(pod.Spec.Volumes) != 1 {
					t.Errorf("expected 1 volume, got %d", len(pod.Spec.Volumes))
					return
				}
				vol := pod.Spec.Volumes[0]
				if vol.Name != "data" {
					t.Errorf("volume name = %s, want data", vol.Name)
				}
				if vol.PersistentVolumeClaim == nil {
					t.Errorf("expected PVC volume source, got nil")
					return
				}
				if vol.PersistentVolumeClaim.ClaimName != "data-pvc-sandbox" {
					t.Errorf("PVC ClaimName = %s, want data-pvc-sandbox", vol.PersistentVolumeClaim.ClaimName)
				}
				if vol.PersistentVolumeClaim.ReadOnly {
					t.Errorf("expected PVC ReadOnly = false")
				}
			},
		},
		{
			name: "inline template - volumeClaimTemplate with empty name returns error",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bad-pvc-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "app", Image: "nginx:latest"},
								},
							},
						},
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{
								ObjectMeta: metav1.ObjectMeta{Name: ""},
							},
						},
					},
				},
			},
			revision: "rev-003",
			wantErr:  true,
		},

		{
			name: "missing inline template returns error",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "missing-ref-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: nil,
					},
				},
			},
			revision: "rev-404",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := fake.NewClientBuilder().
				WithScheme(scheme).
				WithRuntimeObjects(tt.sandbox).
				Build()

			pod, err := GeneratePodFromSandbox(context.Background(), PodGenerateArgs{Client: cli, Box: tt.sandbox, NewStatus: &agentsv1alpha1.SandboxStatus{UpdateRevision: tt.revision}})

			if (err != nil) != tt.wantErr {
				t.Errorf("GeneratePodFromSandbox() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}
			if pod == nil {
				t.Fatal("expected non-nil pod")
			}
			if tt.checkPod != nil {
				tt.checkPod(t, pod)
			}
		})
	}
}

func TestEnsureStopPaused(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	const (
		sandboxUID = types.UID("sandbox-uid")
		podUID     = types.UID("pod-uid")
	)
	ownedPod := func(mutate func(*corev1.Pod)) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
				UID:       podUID,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         agentsv1alpha1.SchemeGroupVersion.String(),
					Kind:               agentsv1alpha1.SandboxControllerKind.Kind,
					Name:               "test-sandbox",
					UID:                sandboxUID,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
		}
		if mutate != nil {
			mutate(pod)
		}
		return pod
	}
	// The API server sets this on every Pod that leaves the field unset.
	withPodDefaultGracePeriod := func(p *corev1.Pod) {
		p.Spec.TerminationGracePeriodSeconds = ptr.To[int64](corev1.DefaultTerminationGracePeriodSeconds)
	}

	tests := []struct {
		name                  string
		pod                   *corev1.Pod
		sandboxGracePeriod    *int64
		seedPod               bool
		deleteErr             error
		wantErr               bool
		wantDeleteCalls       int
		wantDeleteUID         types.UID
		wantDeleteGracePeriod int64
		wantPodGone           bool
		waitForPodDeletion    bool
		wantPaused            bool
		wantDeleteExpectation bool
		validate              func(*testing.T, *agentsv1alpha1.SandboxStatus)
	}{
		{
			name:               "pod gone - pause completed with success reason",
			pod:                nil,
			waitForPodDeletion: true,
			wantPaused:         true,
			validate: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused))
				if cond == nil {
					t.Fatal("Paused condition should exist")
				}
				if cond.Status != metav1.ConditionTrue {
					t.Errorf("Expected Paused condition to be True, got %v", cond.Status)
				}
				if cond.Reason != agentsv1alpha1.SandboxPausedReasonStopPauseSucceed {
					t.Errorf("Expected reason %s, got %s", agentsv1alpha1.SandboxPausedReasonStopPauseSucceed, cond.Reason)
				}
			},
		},
		{
			name:               "pod terminating - wait without deleting",
			waitForPodDeletion: true,
			pod: ownedPod(func(p *corev1.Pod) {
				p.DeletionTimestamp = &now
				p.Finalizers = []string{"test.io/finalizer"}
			}),
			wantDeleteCalls: 0,
			validate: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused))
				if cond == nil || cond.Status != metav1.ConditionFalse {
					t.Errorf("Expected Paused condition to stay False while waiting, got %v", cond)
				}
			},
		},
		{
			name:                  "pod alive - delete issued",
			waitForPodDeletion:    true,
			pod:                   ownedPod(nil),
			seedPod:               true,
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
			wantPodGone:           true,
			wantDeleteExpectation: true,
			validate: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused))
				if cond == nil || cond.Status != metav1.ConditionFalse {
					t.Errorf("Expected Paused condition to stay False until the pod is gone, got %v", cond)
				}
			},
		},
		{
			name:                  "sandbox sets a grace period - used instead of the pod default",
			waitForPodDeletion:    true,
			pod:                   ownedPod(withPodDefaultGracePeriod),
			sandboxGracePeriod:    ptr.To[int64](60),
			seedPod:               true,
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 60,
			wantPodGone:           true,
			wantDeleteExpectation: true,
		},
		{
			name:                  "sandbox leaves the grace period unset - pod default ignored",
			waitForPodDeletion:    true,
			pod:                   ownedPod(withPodDefaultGracePeriod),
			seedPod:               true,
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
			wantPodGone:           true,
			wantDeleteExpectation: true,
		},
		{
			name:                  "legacy sandbox stores the pod default - treated as unset by default",
			waitForPodDeletion:    true,
			pod:                   ownedPod(withPodDefaultGracePeriod),
			sandboxGracePeriod:    ptr.To[int64](corev1.DefaultTerminationGracePeriodSeconds),
			seedPod:               true,
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
			wantPodGone:           true,
			wantDeleteExpectation: true,
		},
		{
			name:                  "pod missing from cluster - NotFound treated as success",
			waitForPodDeletion:    true,
			pod:                   ownedPod(nil),
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
		},
		{
			name:                  "delete fails - error returned",
			waitForPodDeletion:    true,
			pod:                   ownedPod(nil),
			seedPod:               true,
			deleteErr:             fmt.Errorf("injected delete failure"),
			wantErr:               true,
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
		},
		{
			name: "delete accepted with pod still present - pause completes without waiting",
			pod: ownedPod(func(p *corev1.Pod) {
				p.Finalizers = []string{"test.io/finalizer"}
			}),
			seedPod:               true,
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
			wantPaused:            true,
			wantDeleteExpectation: true,
		},
		{
			name: "pod already deleting - pause completes without issuing another delete",
			pod: ownedPod(func(p *corev1.Pod) {
				p.DeletionTimestamp = &now
				p.Finalizers = []string{"test.io/finalizer"}
			}),
			seedPod:    true,
			wantPaused: true,
		},
		{
			name:                  "delete fails - pause does not complete",
			pod:                   ownedPod(nil),
			seedPod:               true,
			deleteErr:             fmt.Errorf("injected delete failure"),
			wantErr:               true,
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
		},
		{
			name:                  "delete returns NotFound - pause completes",
			pod:                   ownedPod(nil),
			wantDeleteCalls:       1,
			wantDeleteUID:         podUID,
			wantDeleteGracePeriod: 5,
			wantPaused:            true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleteCalls := 0
			var deleteUID *types.UID
			var deleteGracePeriod *int64
			builder := fake.NewClientBuilder().WithScheme(scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deleteCalls++
						var deleteOpts client.DeleteOptions
						for _, opt := range opts {
							opt.ApplyToDelete(&deleteOpts)
						}
						deleteUID = nil
						if deleteOpts.Preconditions != nil {
							deleteUID = deleteOpts.Preconditions.UID
						}
						deleteGracePeriod = deleteOpts.GracePeriodSeconds
						if tt.deleteErr != nil {
							return tt.deleteErr
						}
						return c.Delete(ctx, obj, opts...)
					},
				})
			if tt.seedPod && tt.pod != nil {
				builder = builder.WithObjects(tt.pod.DeepCopy())
			}
			cli := builder.Build()

			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: sandboxUID},
			}
			box.Spec.Template = &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{TerminationGracePeriodSeconds: tt.sandboxGracePeriod},
			}
			key := GetControllerKey(box)
			ScaleExpectation.DeleteExpectations(key)
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(key) })
			newStatus := &agentsv1alpha1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionPaused),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxPausedReasonPending,
						LastTransitionTime: now,
					},
				},
			}

			err := ensureStopPaused(context.Background(), cli, EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       box,
				NewStatus: newStatus,
			}, agentsv1alpha1.SandboxPausedReasonStopPauseSucceed, tt.waitForPodDeletion)

			if (err != nil) != tt.wantErr {
				t.Fatalf("ensureStopPaused() error = %v, wantErr %v", err, tt.wantErr)
			}
			if deleteCalls != tt.wantDeleteCalls {
				t.Errorf("Delete calls = %d, want %d", deleteCalls, tt.wantDeleteCalls)
			}
			if tt.wantDeleteUID != "" && (deleteUID == nil || *deleteUID != tt.wantDeleteUID) {
				t.Errorf("Delete precondition UID = %v, want %s", deleteUID, tt.wantDeleteUID)
			}
			if got := ptr.Deref(deleteGracePeriod, 0); got != tt.wantDeleteGracePeriod {
				t.Errorf("Delete grace period = %d, want %d", got, tt.wantDeleteGracePeriod)
			}
			cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
			if cond == nil {
				t.Fatal("Paused condition should exist")
			}
			if (cond.Status == metav1.ConditionTrue) != tt.wantPaused {
				t.Errorf("Paused status = %s, want completed = %t", cond.Status, tt.wantPaused)
			}
			if tt.wantPaused && cond.Reason != agentsv1alpha1.SandboxPausedReasonStopPauseSucceed {
				t.Errorf("pause completion reason = %s", cond.Reason)
			}
			if tt.seedPod && !tt.waitForPodDeletion && tt.wantPaused {
				got := &corev1.Pod{}
				if err := cli.Get(t.Context(), client.ObjectKeyFromObject(tt.pod), got); err != nil {
					t.Fatalf("pod should still exist when pause completes: %v", err)
				}
				if got.DeletionTimestamp.IsZero() {
					t.Error("pod should have a deletion timestamp")
				}
			}
			if tt.wantPodGone {
				got := &corev1.Pod{}
				getErr := cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-sandbox"}, got)
				if getErr == nil {
					t.Error("Expected pod to be deleted from the cluster")
				}
			}
			pendingDelete := ScaleExpectation.GetExpectations(key)[expectations.Delete]
			if pendingDelete.Has("test-sandbox") != tt.wantDeleteExpectation {
				t.Errorf("pending delete expectation = %v, want %v", pendingDelete.Has("test-sandbox"), tt.wantDeleteExpectation)
			}
			if tt.validate != nil {
				tt.validate(t, newStatus)
			}
		})
	}
}

func TestPauseGracePeriodSeconds(t *testing.T) {
	template := func(gracePeriod *int64) *corev1.PodTemplateSpec {
		return &corev1.PodTemplateSpec{Spec: corev1.PodSpec{TerminationGracePeriodSeconds: gracePeriod}}
	}
	tests := []struct {
		name        string
		template    *corev1.PodTemplateSpec
		wantGateOn  int64
		wantGateOff int64
	}{
		{name: "no template", wantGateOn: 5, wantGateOff: 5},
		{name: "unset", template: template(nil), wantGateOn: 5, wantGateOff: 5},
		{name: "negative", template: template(ptr.To[int64](-1)), wantGateOn: 5, wantGateOff: 5},
		{name: "zero", template: template(ptr.To[int64](0)), wantGateOn: 5, wantGateOff: 5},
		{name: "below the minimum", template: template(ptr.To[int64](1)), wantGateOn: 5, wantGateOff: 5},
		{name: "equal to the minimum", template: template(ptr.To[int64](5)), wantGateOn: 5, wantGateOff: 5},
		{name: "just below the Kubernetes default", template: template(ptr.To[int64](29)), wantGateOn: 29, wantGateOff: 29},
		{name: "equal to the Kubernetes default", template: template(ptr.To[int64](30)), wantGateOn: 5, wantGateOff: 30},
		{name: "above the Kubernetes default", template: template(ptr.To[int64](60)), wantGateOn: 60, wantGateOff: 60},
	}
	for _, tt := range tests {
		for enabled, want := range map[bool]int64{true: tt.wantGateOn, false: tt.wantGateOff} {
			t.Run(fmt.Sprintf("%s, legacy gate %t", tt.name, enabled), func(t *testing.T) {
				featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxPauseLegacyGracePeriodGate, enabled)
				box := &agentsv1alpha1.Sandbox{}
				box.Spec.Template = tt.template
				if got := pauseGracePeriodSeconds(box); got != want {
					t.Errorf("pauseGracePeriodSeconds() = %d, want %d", got, want)
				}
			})
		}
	}
}

func TestEnsureStopPausedLastTransitionTime(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	old := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	tests := []struct {
		name           string
		seedStatus     metav1.ConditionStatus
		seedReason     string
		wantUnchanged  bool
		wantTransition bool
	}{
		{
			// Regression: refreshing LastTransitionTime on every reconcile while the
			// sandbox stays Paused defeats the DeepEqual short-circuit and drives a
			// status-write hot loop. An already-True condition must be a no-op.
			name:          "already true - status unchanged, no timestamp refresh",
			seedStatus:    metav1.ConditionTrue,
			seedReason:    agentsv1alpha1.SandboxPausedReasonStopPauseSucceed,
			wantUnchanged: true,
		},
		{
			name:           "false to true - transition advances timestamp",
			seedStatus:     metav1.ConditionFalse,
			seedReason:     agentsv1alpha1.SandboxPausedReasonPending,
			wantTransition: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := fake.NewClientBuilder().WithScheme(scheme).Build()
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
			}
			newStatus := &agentsv1alpha1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionPaused),
						Status:             tt.seedStatus,
						Reason:             tt.seedReason,
						LastTransitionTime: old,
					},
				},
			}
			before := newStatus.DeepCopy()

			if err := ensureStopPaused(context.Background(), cli, EnsureFuncArgs{
				Pod:       nil,
				Box:       box,
				NewStatus: newStatus,
			}, agentsv1alpha1.SandboxPausedReasonStopPauseSucceed, true); err != nil {
				t.Fatalf("ensureStopPaused() unexpected error = %v", err)
			}

			cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
			if cond == nil {
				t.Fatal("Paused condition should exist")
			}
			if tt.wantUnchanged {
				if !reflect.DeepEqual(before, newStatus) {
					t.Errorf("status changed on an already-True condition (would trigger a hot-loop write):\nbefore=%#v\nafter=%#v", before.Conditions[0], newStatus.Conditions[0])
				}
			}
			if tt.wantTransition {
				if cond.Status != metav1.ConditionTrue {
					t.Errorf("Expected Paused condition True, got %v", cond.Status)
				}
				if !cond.LastTransitionTime.After(old.Time) {
					t.Errorf("Expected LastTransitionTime to advance on transition, got %v", cond.LastTransitionTime)
				}
			}
		})
	}
}

func TestEnsureCheckpointPaused(t *testing.T) {
	now := metav1.Now()

	changedImagePod := newCheckpointTestPod()
	changedImagePod.Spec.Containers[0].Image = "nginx:1.22"

	fsBox := newCheckpointTestSandbox()
	fsBox.Spec.PersistentContents = []string{agentsv1alpha1.PersistentContentFilesystem}

	tests := []struct {
		name                  string
		pod                   *corev1.Pod
		box                   *agentsv1alpha1.Sandbox
		existingCPs           []client.Object
		condReason            string
		wantReason            string
		wantTrue              bool
		wantCPCount           int
		wantCPLabel           string
		wantPodGone           bool
		wantDeleteExpectation bool
	}{
		{
			// The dump content is passed through as-is: the checkpoint is
			// filesystem-only, not combined with podInfo.
			name:        "fresh pause - checkpoint created and pause waits",
			pod:         newCheckpointTestPod(),
			box:         fsBox,
			condReason:  agentsv1alpha1.SandboxPausedReasonPending,
			wantReason:  agentsv1alpha1.SandboxPausedReasonCheckpointCreating,
			wantCPCount: 1,
			wantCPLabel: agentsv1alpha1.CheckpointPersistentContentFilesystem,
		},
		{
			name:        "image changed - rejected before checkpoint creation",
			pod:         changedImagePod,
			box:         newCheckpointTestSandbox(),
			condReason:  agentsv1alpha1.SandboxPausedReasonPending,
			wantReason:  agentsv1alpha1.SandboxPausedReasonImageChanged,
			wantCPCount: 0,
		},
		{
			name: "checkpoint succeeded and pod gone - snapshot pause completed",
			pod:  nil,
			box:  newCheckpointTestSandbox(),
			existingCPs: []client.Object{
				newCheckpointTestCP("test-sandbox-cp1", newCheckpointTestSandbox(), agentsv1alpha1.CheckpointSucceeded),
			},
			condReason:  agentsv1alpha1.SandboxPausedReasonCheckpointCreating,
			wantReason:  agentsv1alpha1.SandboxPausedReasonSnapshotPauseSucceed,
			wantTrue:    true,
			wantCPCount: 1,
		},
		{
			name: "checkpoint succeeded and pod alive - delete accepted completes pause",
			pod:  newCheckpointTestPod(),
			box:  newCheckpointTestSandbox(),
			existingCPs: []client.Object{
				newCheckpointTestCP("test-sandbox-cp1", newCheckpointTestSandbox(), agentsv1alpha1.CheckpointSucceeded),
			},
			condReason:            agentsv1alpha1.SandboxPausedReasonCheckpointCreating,
			wantReason:            agentsv1alpha1.SandboxPausedReasonSnapshotPauseSucceed,
			wantTrue:              true,
			wantCPCount:           1,
			wantPodGone:           true,
			wantDeleteExpectation: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := append([]client.Object{}, tt.existingCPs...)
			if tt.pod != nil {
				objs = append(objs, tt.pod)
			}
			control, cli := newCheckpointTestControl(objs...)
			key := GetControllerKey(tt.box)
			ScaleExpectation.DeleteExpectations(key)
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(key) })

			newStatus := &agentsv1alpha1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionPaused),
						Status:             metav1.ConditionFalse,
						Reason:             tt.condReason,
						LastTransitionTime: now,
					},
				},
			}

			err := ensureCheckpointPaused(context.Background(), cli, control, EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       tt.box,
				NewStatus: newStatus,
			})
			if err != nil {
				t.Fatalf("ensureCheckpointPaused() error = %v", err)
			}

			cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
			if cond == nil {
				t.Fatal("Paused condition should exist")
			}
			if cond.Reason != tt.wantReason {
				t.Errorf("Expected reason %s, got %s", tt.wantReason, cond.Reason)
			}
			wantStatus := metav1.ConditionFalse
			if tt.wantTrue {
				wantStatus = metav1.ConditionTrue
			}
			if cond.Status != wantStatus {
				t.Errorf("Expected Paused condition status %v, got %v", wantStatus, cond.Status)
			}

			cpList := &agentsv1alpha1.CheckpointList{}
			if err := cli.List(context.Background(), cpList, client.InNamespace("default")); err != nil {
				t.Fatalf("Failed to list checkpoints: %v", err)
			}
			if len(cpList.Items) != tt.wantCPCount {
				t.Errorf("Expected %d checkpoints, got %d", tt.wantCPCount, len(cpList.Items))
			}
			if tt.wantCPLabel != "" && len(cpList.Items) > 0 {
				if got := cpList.Items[0].Labels[agentsv1alpha1.CheckpointLabelType]; got != tt.wantCPLabel {
					t.Errorf("Expected checkpoint label %s, got %s", tt.wantCPLabel, got)
				}
			}

			if tt.pod != nil {
				got := &corev1.Pod{}
				getErr := cli.Get(context.Background(), types.NamespacedName{Namespace: tt.pod.Namespace, Name: tt.pod.Name}, got)
				if tt.wantPodGone && getErr == nil {
					t.Error("Expected pod to be deleted after checkpoint succeeded")
				}
				if !tt.wantPodGone && getErr != nil {
					t.Errorf("Expected pod to still exist, got error: %v", getErr)
				}
			}
			pendingDelete := ScaleExpectation.GetExpectations(key)[expectations.Delete]
			if pendingDelete.Has("test-sandbox") != tt.wantDeleteExpectation {
				t.Errorf("pending delete expectation = %v, want %v", pendingDelete.Has("test-sandbox"), tt.wantDeleteExpectation)
			}
		})
	}
}

func TestStaleSandboxPodOwner(t *testing.T) {
	sandboxRef := func(uid types.UID, apiVersion string) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion: apiVersion,
			Kind:       "Sandbox",
			Name:       "test-sandbox",
			UID:        uid,
		}
	}

	tests := []struct {
		name      string
		pod       *corev1.Pod
		box       *agentsv1alpha1.Sandbox
		wantUID   types.UID
		wantStale bool
	}{
		{
			name: "no owner references",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
			},
			box:       &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "current-uid"}},
			wantUID:   "",
			wantStale: false,
		},
		{
			name: "owned by another controller",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox", Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs-1", UID: "rs-uid"},
					},
				},
			},
			box:       &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "current-uid"}},
			wantUID:   "",
			wantStale: false,
		},
		{
			name: "sandbox owner reference with matching uid",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox", Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{sandboxRef("current-uid", agentsv1alpha1.SchemeGroupVersion.String())},
				},
			},
			box:       &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "current-uid"}},
			wantUID:   "",
			wantStale: false,
		},
		{
			name: "sandbox owner reference with mismatched uid",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox", Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{sandboxRef("old-uid", agentsv1alpha1.SchemeGroupVersion.String())},
				},
			},
			box:       &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "current-uid"}},
			wantUID:   "old-uid",
			wantStale: true,
		},
		{
			name: "sandbox kind with mismatched api version",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox", Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{sandboxRef("old-uid", "agents.example.io/v1beta1")},
				},
			},
			box:       &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "current-uid"}},
			wantUID:   "",
			wantStale: false,
		},
		{
			name: "sandbox owner reference is not the first entry",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox", Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs-1", UID: "rs-uid"},
						sandboxRef("old-uid", agentsv1alpha1.SchemeGroupVersion.String()),
					},
				},
			},
			box:       &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "current-uid"}},
			wantUID:   "old-uid",
			wantStale: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uid, stale := StaleSandboxPodOwner(tt.pod, tt.box)
			if uid != tt.wantUID {
				t.Errorf("StaleSandboxPodOwner() uid = %q, want %q", uid, tt.wantUID)
			}
			if stale != tt.wantStale {
				t.Errorf("StaleSandboxPodOwner() stale = %v, want %v", stale, tt.wantStale)
			}
		})
	}
}

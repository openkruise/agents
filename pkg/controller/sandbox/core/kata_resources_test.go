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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func kataRuntimeClass(name, handler string) *nodev1.RuntimeClass {
	return &nodev1.RuntimeClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Handler:    handler,
	}
}

func kataTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	return s
}

func TestInjectKataVMResourceAnnotations(t *testing.T) {
	rcName := "kata-checkpoint"
	tests := []struct {
		name        string
		runtimeName *string
		handler     string
		noRC        bool
		containers  []corev1.Container
		existing    map[string]string
		wantMemory  string
		wantVcpus   string
	}{
		{
			name:        "kata sizes VM from limits",
			runtimeName: &rcName,
			handler:     "kata-checkpoint",
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("4Gi"),
						corev1.ResourceCPU:    resource.MustParse("2"),
					},
				},
			}},
			wantMemory: "4096",
			wantVcpus:  "2",
		},
		{
			name:        "rounds memory and cpu up",
			runtimeName: &rcName,
			handler:     "kata-qemu",
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("1536Mi"),
						corev1.ResourceCPU:    resource.MustParse("1500m"),
					},
				},
			}},
			wantMemory: "1536",
			wantVcpus:  "2",
		},
		{
			name:        "rounds non-integral memory up",
			runtimeName: &rcName,
			handler:     "kata",
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("1500M"),
					},
				},
			}},
			wantMemory: "1431",
		},
		{
			name:        "falls back to requests when no limits",
			runtimeName: &rcName,
			handler:     "kata",
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("2Gi"),
						corev1.ResourceCPU:    resource.MustParse("1"),
					},
				},
			}},
			wantMemory: "2048",
			wantVcpus:  "1",
		},
		{
			name:        "sums multiple containers",
			runtimeName: &rcName,
			handler:     "kata",
			containers: []corev1.Container{
				{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceCPU: resource.MustParse("1")}}},
				{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceCPU: resource.MustParse("1")}}},
			},
			wantMemory: "2048",
			wantVcpus:  "2",
		},
		{
			name:        "explicit user values win",
			runtimeName: &rcName,
			handler:     "kata",
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("4Gi"), corev1.ResourceCPU: resource.MustParse("2")}},
			}},
			existing: map[string]string{
				kataAnnotationDefaultMemory: "8192",
				kataAnnotationDefaultVcpus:  "4",
			},
			wantMemory: "8192",
			wantVcpus:  "4",
		},
		{
			name:        "fills only the missing annotation",
			runtimeName: &rcName,
			handler:     "kata",
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("4Gi"), corev1.ResourceCPU: resource.MustParse("2")}},
			}},
			existing:   map[string]string{kataAnnotationDefaultMemory: "8192"},
			wantMemory: "8192",
			wantVcpus:  "2",
		},
		{
			name:        "non-kata handler is left untouched",
			runtimeName: &rcName,
			handler:     "runc",
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("4Gi")}},
			}},
			wantMemory: "",
			wantVcpus:  "",
		},
		{
			name:        "no runtime class name is left untouched",
			runtimeName: nil,
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("4Gi")}},
			}},
			wantMemory: "",
			wantVcpus:  "",
		},
		{
			name:        "missing runtime class is skipped",
			runtimeName: &rcName,
			noRC:        true,
			containers: []corev1.Container{{
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("4Gi")}},
			}},
			wantMemory: "",
			wantVcpus:  "",
		},
		{
			name:        "no resources stamps nothing",
			runtimeName: &rcName,
			handler:     "kata",
			containers:  []corev1.Container{{}},
			wantMemory:  "",
			wantVcpus:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(kataTestScheme(t))
			if !tt.noRC && tt.runtimeName != nil {
				builder = builder.WithRuntimeObjects(kataRuntimeClass(*tt.runtimeName, tt.handler))
			}
			cli := builder.Build()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Annotations: tt.existing},
				Spec: corev1.PodSpec{
					RuntimeClassName: tt.runtimeName,
					Containers:       tt.containers,
				},
			}
			require.NoError(t, injectKataVMResourceAnnotations(context.Background(), cli, pod))
			assert.Equal(t, tt.wantMemory, pod.Annotations[kataAnnotationDefaultMemory])
			assert.Equal(t, tt.wantVcpus, pod.Annotations[kataAnnotationDefaultVcpus])
		})
	}
}

func TestKataVMSize(t *testing.T) {
	mem, cpu := kataVMSize([]corev1.Container{{
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("500Mi"),
			corev1.ResourceCPU:    resource.MustParse("250m"),
		}},
	}})
	assert.Equal(t, int64(500), mem)
	assert.Equal(t, int64(1), cpu)

	mem, cpu = kataVMSize(nil)
	assert.Equal(t, int64(0), mem)
	assert.Equal(t, int64(0), cpu)
}

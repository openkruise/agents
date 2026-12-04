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
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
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

func TestGeneratePodFromSandboxKataVMResources(t *testing.T) {
	rcName, emptyName := "kata-checkpoint", ""
	const profile = "runtime-rs-dragonball"
	const profileAnnotation = "agents.kruise.io/kata-vm-sizing"
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "node.k8s.io", Resource: "runtimeclasses"}, rcName, nil)
	tests := []struct {
		name            string
		runtimeName     *string
		handler         string
		profile         string
		emptyProfile    bool
		noRC            bool
		getError        error
		limits          corev1.ResourceList
		requests        corev1.ResourceList
		extraContainers []corev1.Container
		existing        map[string]string
		wantMemory      string
		wantVcpus       string
		wantError       string
	}{
		{
			name: "opted in runtime sizes overrides from limits", runtimeName: &rcName, handler: "kata-checkpoint", profile: profile,
			limits:     corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi"), corev1.ResourceCPU: resource.MustParse("2")},
			wantMemory: "4096", wantVcpus: "2",
		},
		{
			name: "rounds cpu up", runtimeName: &rcName, handler: "kata-dragonball", profile: profile,
			limits:     corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1536Mi"), corev1.ResourceCPU: resource.MustParse("1500m")},
			wantMemory: "1536", wantVcpus: "2",
		},
		{
			name: "rounds non-integral memory up", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1500M")}, wantMemory: "1431",
		},
		{
			name: "falls back to requests when no limits", runtimeName: &rcName, handler: "kata", profile: profile,
			requests:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi"), corev1.ResourceCPU: resource.MustParse("1")},
			wantMemory: "2048", wantVcpus: "1",
		},
		{
			name: "limits take precedence over requests", runtimeName: &rcName, handler: "kata", profile: profile,
			limits:     corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi"), corev1.ResourceCPU: resource.MustParse("2")},
			requests:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi"), corev1.ResourceCPU: resource.MustParse("500m")},
			wantMemory: "512", wantVcpus: "2",
		},
		{
			name: "sums multiple containers", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceCPU: resource.MustParse("1")},
			extraContainers: []corev1.Container{{Name: "sidecar", Image: "busybox:1.36", Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceCPU: resource.MustParse("1")},
			}}},
			wantMemory: "2048", wantVcpus: "2",
		},
		{
			name: "explicit user values win without runtime lookup", runtimeName: &rcName, handler: "kata", profile: profile, getError: forbidden,
			limits:     corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi"), corev1.ResourceCPU: resource.MustParse("2")},
			existing:   map[string]string{kataAnnotationDefaultMemory: "8192", kataAnnotationDefaultVcpus: "4"},
			wantMemory: "8192", wantVcpus: "4",
		},
		{
			name: "fills only missing cpu", runtimeName: &rcName, handler: "kata", profile: profile,
			limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi"), corev1.ResourceCPU: resource.MustParse("2")},
			existing: map[string]string{kataAnnotationDefaultMemory: "8192"}, wantMemory: "8192", wantVcpus: "2",
		},
		{
			name: "fills only missing memory", runtimeName: &rcName, handler: "kata", profile: profile,
			limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi"), corev1.ResourceCPU: resource.MustParse("2")},
			existing: map[string]string{kataAnnotationDefaultVcpus: "4"}, wantMemory: "64", wantVcpus: "4",
		},
		{
			name: "go kata without opt in is left untouched", runtimeName: &rcName, handler: "kata-qemu",
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi"), corev1.ResourceCPU: resource.MustParse("1")},
		},
		{
			name: "dragonball without opt in is left untouched", runtimeName: &rcName, handler: "kata-dragonball",
			requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi"), corev1.ResourceCPU: resource.MustParse("1")},
		},
		{
			name: "empty profile leaves runtime untouched", runtimeName: &rcName, handler: "kata", emptyProfile: true,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi"), corev1.ResourceCPU: resource.MustParse("1")},
		},
		{
			name: "pod cannot opt in for the runtime class", runtimeName: &rcName, handler: "kata-dragonball",
			limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
			existing: map[string]string{profileAnnotation: profile},
		},
		{
			name: "partial explicit values do not opt in", runtimeName: &rcName, handler: "kata",
			limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi"), corev1.ResourceCPU: resource.MustParse("2")},
			existing: map[string]string{kataAnnotationDefaultMemory: "8192"}, wantMemory: "8192",
		},
		{
			name: "explicit values survive absent profile", runtimeName: &rcName, handler: "kata", getError: forbidden,
			existing:   map[string]string{kataAnnotationDefaultMemory: "32", kataAnnotationDefaultVcpus: "1"},
			wantMemory: "32", wantVcpus: "1",
		},
		{
			name: "explicit values bypass unknown profile", runtimeName: &rcName, handler: "kata", profile: "unknown", getError: forbidden,
			existing:   map[string]string{kataAnnotationDefaultMemory: "128", kataAnnotationDefaultVcpus: "2"},
			wantMemory: "128", wantVcpus: "2",
		},
		{
			name: "non kata without profile is left untouched", runtimeName: &rcName, handler: "runc",
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		},
		{
			name: "custom handler can opt in", runtimeName: &rcName, handler: "sandbox-vm", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}, wantMemory: "512",
		},
		{
			name: "unknown profile rejects automatic sizing", runtimeName: &rcName, handler: "kata", profile: "unknown",
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")}, wantError: "unsupported",
		},
		{
			name: "unknown profile rejects partial automatic sizing", runtimeName: &rcName, handler: "kata", profile: "unknown",
			limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
			existing: map[string]string{kataAnnotationDefaultMemory: "8192"}, wantError: "unsupported",
		},
		{
			name: "no runtime class name is left untouched", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		},
		{
			name: "empty runtime class name is left untouched", runtimeName: &emptyName, profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		},
		{
			name: "missing runtime class is skipped", runtimeName: &rcName, noRC: true,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		},
		{
			name: "runtime lookup timeout fails generation", runtimeName: &rcName, handler: "kata", profile: profile,
			getError: context.DeadlineExceeded, wantError: "deadline exceeded",
		},
		{
			name: "runtime lookup forbidden fails generation", runtimeName: &rcName, handler: "kata", profile: profile,
			getError: forbidden, wantError: "forbidden",
		},
		{
			name: "zero resources stamps nothing", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("0"), corev1.ResourceCPU: resource.MustParse("0")},
		},
		{
			name: "no resources stamps nothing", runtimeName: &rcName, handler: "kata", profile: profile,
		},
		{
			name: "cpu only does not synthesize memory", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")}, wantVcpus: "2",
		},
		{
			name: "one byte memory is clamped", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1")}, wantMemory: "64",
		},
		{
			name: "small memory limit is clamped", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi")}, wantMemory: "64",
		},
		{
			name: "small memory request is clamped", runtimeName: &rcName, handler: "kata", profile: profile,
			requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi")}, wantMemory: "64",
		},
		{
			name: "just below minimum is clamped", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("63Mi")}, wantMemory: "64",
		},
		{
			name: "minimum is preserved", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")}, wantMemory: "64",
		},
		{
			name: "above minimum is preserved", runtimeName: &rcName, handler: "kata", profile: profile,
			limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("65Mi")}, wantMemory: "65",
		},
		{
			name: "explicit low memory is not clamped", runtimeName: &rcName, handler: "kata", profile: profile,
			limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi"), corev1.ResourceCPU: resource.MustParse("1")},
			existing: map[string]string{kataAnnotationDefaultMemory: "32"}, wantMemory: "32", wantVcpus: "1",
		},
		{
			name: "explicit empty values are not overwritten", runtimeName: &rcName, handler: "kata", profile: profile, getError: forbidden,
			limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi"), corev1.ResourceCPU: resource.MustParse("2")},
			existing: map[string]string{kataAnnotationDefaultMemory: "", kataAnnotationDefaultVcpus: ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(kataTestScheme(t))
			if !tt.noRC && tt.runtimeName != nil && *tt.runtimeName != "" {
				rc := kataRuntimeClass(*tt.runtimeName, tt.handler)
				if tt.profile != "" || tt.emptyProfile {
					rc.Annotations = map[string]string{profileAnnotation: tt.profile}
				}
				builder = builder.WithRuntimeObjects(rc)
			}
			if tt.getError != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*nodev1.RuntimeClass); ok {
							return tt.getError
						}
						return cli.Get(ctx, key, obj, opts...)
					},
				})
			}
			containers := append([]corev1.Container{{Name: "app", Image: "busybox:1.36", Resources: corev1.ResourceRequirements{
				Limits: tt.limits, Requests: tt.requests,
			}}}, tt.extraContainers...)
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "kata-sizing", Namespace: "default", UID: "kata-sizing-uid"},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{Annotations: maps.Clone(tt.existing)},
							Spec:       corev1.PodSpec{RuntimeClassName: tt.runtimeName, Containers: containers},
						},
					},
				},
			}
			pod, err := GeneratePodFromSandbox(context.Background(), PodGenerateArgs{Client: builder.Build(), Box: box})
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				assert.Nil(t, pod)
				if tt.getError != nil {
					assert.ErrorIs(t, err, tt.getError)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantMemory, pod.Annotations[kataAnnotationDefaultMemory])
			assert.Equal(t, tt.wantVcpus, pod.Annotations[kataAnnotationDefaultVcpus])
			for key, want := range map[string]string{kataAnnotationDefaultMemory: tt.wantMemory, kataAnnotationDefaultVcpus: tt.wantVcpus} {
				_, explicit := tt.existing[key]
				_, present := pod.Annotations[key]
				assert.Equal(t, explicit || want != "", present, "annotation presence for %s", key)
			}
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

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
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// getTestNamespace returns the namespace used for testing
func getTestNamespace() string {
	// This should match the namespace returned by webhookutils.GetNamespace()
	return "sandbox-system"
}

func TestSetCSIMountContainer(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name                   string
		template               *corev1.PodSpec
		config                 SidecarInjectConfig
		expectedContainers     int // main containers count
		expectedInitContainers int // CSI sidecars are injected to InitContainers
		expectedVolumes        int
		expectedEnvCount       int
		expectedVolumeMount    int
	}{
		{
			name: "empty template with CSI config",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "nginx:latest",
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENV1", Value: "value1"},
						{Name: "ENV2", Value: "value2"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "mount-root", MountPath: "/run/csi/mount-root"},
						{Name: "nas-plugin-dir", MountPath: "/var/run/csi/sockets/nasplugin.csi.alibabacloud.com"},
					},
				},
				Sidecars: []corev1.Container{
					{
						Name:  "csi-sidecar",
						Image: "csi-sidecar:latest",
					},
					{
						Name:  "csi-agent-sidecar",
						Image: "csi-agent:latest",
					},
				},
				Volumes: []corev1.Volume{
					{Name: "mount-root", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					{Name: "nas-plugin-dir", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					{Name: "oss-plugin-dir", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				},
			},
			expectedContainers:     1, // main container only
			expectedInitContainers: 2, // 2 CSI sidecars injected to InitContainers
			expectedVolumes:        3,
			expectedEnvCount:       2,
			expectedVolumeMount:    2,
		},
		{
			name: "template with existing volumes - no duplicates",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "nginx:latest",
					},
				},
				Volumes: []corev1.Volume{
					{Name: "mount-root", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					VolumeMounts: []corev1.VolumeMount{
						{Name: "mount-root", MountPath: "/run/csi/mount-root"},
					},
				},
				Sidecars: []corev1.Container{
					{Name: "csi-sidecar", Image: "csi-sidecar:latest"},
				},
				Volumes: []corev1.Volume{
					{Name: "mount-root", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					{Name: "new-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				},
			},
			expectedContainers:     1, // main container only
			expectedInitContainers: 1, // 1 CSI sidecar injected to InitContainers
			expectedVolumes:        2, // mount-root (existing) + new-volume
			expectedEnvCount:       0,
			expectedVolumeMount:    1,
		},
		{
			name: "template with existing envs - no duplicates",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "nginx:latest",
						Env: []corev1.EnvVar{
							{Name: "ENV1", Value: "existing-value"},
						},
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENV1", Value: "value1"}, // duplicate
						{Name: "ENV2", Value: "value2"}, // new
					},
				},
				Sidecars: []corev1.Container{},
				Volumes:  []corev1.Volume{},
			},
			expectedContainers:     1,
			expectedInitContainers: 0,
			expectedVolumes:        0,
			expectedEnvCount:       2, // ENV1 (existing) + ENV2 (new)
			expectedVolumeMount:    0,
		},
		{
			name: "empty containers list",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
				},
				Sidecars: []corev1.Container{{Name: "sidecar", Image: "sidecar:latest"}},
				Volumes:  []corev1.Volume{{Name: "vol1", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			},
			expectedContainers:     0, // no change when containers list is empty
			expectedInitContainers: 0, // sidecars not injected when no main container
			expectedVolumes:        0,
			expectedEnvCount:       0,
			expectedVolumeMount:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setCSIMountContainer(ctx, tt.template, tt.config)

			// Verify main container count
			if len(tt.template.Containers) != tt.expectedContainers {
				t.Errorf("expected %d containers, got %d", tt.expectedContainers, len(tt.template.Containers))
			}

			// Verify init container count (CSI sidecars are injected here)
			if len(tt.template.InitContainers) != tt.expectedInitContainers {
				t.Errorf("expected %d init containers, got %d", tt.expectedInitContainers, len(tt.template.InitContainers))
			}

			// Verify volume count
			if len(tt.template.Volumes) != tt.expectedVolumes {
				t.Errorf("expected %d volumes, got %d", tt.expectedVolumes, len(tt.template.Volumes))
			}

			// Verify main container env count
			if len(tt.template.Containers) > 0 {
				mainContainer := tt.template.Containers[0]
				if len(mainContainer.Env) != tt.expectedEnvCount {
					t.Errorf("expected %d env vars, got %d", tt.expectedEnvCount, len(mainContainer.Env))
				}

				// Verify main container volume mount count
				if len(mainContainer.VolumeMounts) != tt.expectedVolumeMount {
					t.Errorf("expected %d volume mounts, got %d", tt.expectedVolumeMount, len(mainContainer.VolumeMounts))
				}
			}
		})
	}
}

func TestSetAgentRuntimeContainerVolumes(t *testing.T) {
	existing := corev1.Volume{Name: "mount-root", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
	override := corev1.Volume{Name: "mount-root", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/runtime-root"}}}
	state := corev1.Volume{Name: "runtime-only-state", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
	for _, tc := range []struct {
		name     string
		existing []corev1.Volume
		volumes  []corev1.Volume
		want     []corev1.Volume
	}{
		{name: "new volumes", volumes: []corev1.Volume{existing, state}, want: []corev1.Volume{existing, state}},
		{name: "existing volume wins", existing: []corev1.Volume{existing}, volumes: []corev1.Volume{override, state}, want: []corev1.Volume{existing, state}},
		{name: "duplicate template volume", volumes: []corev1.Volume{existing, override, state, state}, want: []corev1.Volume{existing, state}},
		{name: "no volumes", existing: []corev1.Volume{existing}, want: []corev1.Volume{existing}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}, Volumes: tc.existing}
			config := SidecarInjectConfig{Volumes: tc.volumes}
			before := make([]corev1.Volume, len(config.Volumes))
			for i := range config.Volumes {
				config.Volumes[i].DeepCopyInto(&before[i])
			}
			setAgentRuntimeContainer(context.Background(), pod, config)
			if !reflect.DeepEqual(tc.want, pod.Volumes) {
				t.Errorf("volumes = %v, want %v", pod.Volumes, tc.want)
			}
			if len(before) != len(config.Volumes) || (len(before) > 0 && !reflect.DeepEqual(before, config.Volumes)) {
				t.Error("runtime injection modified the template volumes")
			}
		})
	}
}

func TestSetAgentRuntimeContainer(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name                     string
		template                 *corev1.PodSpec
		config                   SidecarInjectConfig
		expectedInitContainers   int
		expectedContainers       int
		expectedEnvCount         int
		hasPostStartLifecycle    bool
		hasPostStartCommand      bool
		expectedVolumeMountCount int
	}{
		{
			name: "empty template with runtime config",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "nginx:latest",
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENVD_DIR", Value: "/mnt/envd"},
						{Name: "GODEBUG", Value: "multipathtcp=0"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "envd-volume", MountPath: "/mnt/envd"},
					},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "-c", "/mnt/envd/envd-run.sh"},
							},
						},
					},
				},
				Sidecars: []corev1.Container{
					{
						Name:    "init-runtime",
						Image:   "runtime:latest",
						Command: []string{"sh", "/workspace/entrypoint_inner.sh"},
					},
				},
			},
			expectedInitContainers:   1,
			expectedContainers:       1,
			expectedEnvCount:         2,
			hasPostStartLifecycle:    true,
			hasPostStartCommand:      true,
			expectedVolumeMountCount: 1,
		},
		{
			name: "template with existing init containers",
			template: &corev1.PodSpec{
				InitContainers: []corev1.Container{
					{Name: "existing-init", Image: "init:latest"},
				},
				Containers: []corev1.Container{
					{Name: "main-container", Image: "nginx:latest"},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
				},
				Sidecars: []corev1.Container{
					{Name: "init-runtime-1", Image: "runtime1:latest"},
					{Name: "init-runtime-2", Image: "runtime2:latest"},
				},
			},
			expectedInitContainers:   3,
			expectedContainers:       1,
			expectedEnvCount:         1,
			hasPostStartLifecycle:    false, // No PostStart when config doesn't have valid handler
			hasPostStartCommand:      false,
			expectedVolumeMountCount: 0,
		},
		{
			name: "template without init containers",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "main-container", Image: "nginx:latest"},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{},
				Sidecars: []corev1.Container{
					{Name: "init-runtime", Image: "runtime:latest"},
				},
			},
			expectedInitContainers:   1,
			expectedContainers:       1,
			expectedEnvCount:         0,
			hasPostStartLifecycle:    false, // No PostStart when config doesn't have valid handler
			hasPostStartCommand:      false,
			expectedVolumeMountCount: 0,
		},
		{
			name: "empty containers list",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
				},
				Sidecars: []corev1.Container{{Name: "init", Image: "init:latest"}},
			},
			expectedInitContainers:   1,
			expectedContainers:       0,
			expectedEnvCount:         0,
			hasPostStartLifecycle:    false, // No container to modify
			hasPostStartCommand:      false,
			expectedVolumeMountCount: 0,
		},
		{
			name: "multiple runtime sidecars",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "nginx:latest",
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "envd-volume", MountPath: "/mnt/envd"},
					},
				},
				Sidecars: []corev1.Container{
					{Name: "init-1", Image: "runtime1:latest"},
					{Name: "init-2", Image: "runtime2:latest"},
					{Name: "init-3", Image: "runtime3:latest"},
				},
			},
			expectedInitContainers:   3,
			expectedContainers:       1,
			expectedEnvCount:         1,
			hasPostStartLifecycle:    false, // No PostStart when config doesn't have valid handler
			hasPostStartCommand:      false,
			expectedVolumeMountCount: 1,
		},
		{
			name: "existing lifecycle - conflicting postStart should skip env and volumeMounts injection",
			template: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "nginx:latest",
						Lifecycle: &corev1.Lifecycle{
							PostStart: &corev1.LifecycleHandler{
								Exec: &corev1.ExecAction{
									Command: []string{"echo", "old"},
								},
							},
						},
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "vol1", MountPath: "/vol1"},
					},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"echo", "new"},
							},
						},
					},
				},
				Sidecars: []corev1.Container{
					{Name: "init-runtime", Image: "runtime:latest"},
				},
			},
			expectedInitContainers:   1,
			expectedContainers:       1,
			expectedEnvCount:         1, // conflicting postStart only skips postStart injection, env still injected
			hasPostStartLifecycle:    true,
			hasPostStartCommand:      true, // keeps existing command
			expectedVolumeMountCount: 1,    // ditto: volumeMounts still injected
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setAgentRuntimeContainer(ctx, tt.template, tt.config)

			// Verify init container count
			if len(tt.template.InitContainers) != tt.expectedInitContainers {
				t.Errorf("expected %d init containers, got %d", tt.expectedInitContainers, len(tt.template.InitContainers))
			}

			// Verify container count
			if len(tt.template.Containers) != tt.expectedContainers {
				t.Errorf("expected %d containers, got %d", tt.expectedContainers, len(tt.template.Containers))
			}

			// Verify main container configuration
			if len(tt.template.Containers) > 0 {
				mainContainer := tt.template.Containers[0]

				// Check env count
				if len(mainContainer.Env) != tt.expectedEnvCount {
					t.Errorf("expected %d env vars, got %d", tt.expectedEnvCount, len(mainContainer.Env))
				}

				// Check volume mount count
				if len(mainContainer.VolumeMounts) != tt.expectedVolumeMountCount {
					t.Errorf("expected %d volume mounts, got %d", tt.expectedVolumeMountCount, len(mainContainer.VolumeMounts))
				}

				// Check lifecycle post start
				if tt.hasPostStartLifecycle {
					if mainContainer.Lifecycle == nil || mainContainer.Lifecycle.PostStart == nil {
						t.Error("expected PostStart lifecycle handler, got nil")
					} else if tt.hasPostStartCommand {
						// Verify that the command was set from config
						if mainContainer.Lifecycle.PostStart.Exec == nil {
							t.Error("expected Exec action in PostStart, got nil")
						} else if len(mainContainer.Lifecycle.PostStart.Exec.Command) == 0 {
							t.Error("expected PostStart command to be set from config, got empty")
						}
					}
				} else {
					// When no container exists, lifecycle should not be checked
					if mainContainer.Lifecycle != nil && mainContainer.Lifecycle.PostStart != nil {
						t.Error("expected no PostStart lifecycle handler, but got one")
					}
				}
			}
		})
	}
}

func TestSetMainContainerWhenInjectCSISidecar(t *testing.T) {
	tests := []struct {
		name                string
		mainContainer       *corev1.Container
		config              SidecarInjectConfig
		expectedEnvCount    int
		expectedVolumeMount int
	}{
		{
			name: "empty container with full config",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENV1", Value: "value1"},
						{Name: "ENV2", Value: "value2"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "vol1", MountPath: "/vol1"},
						{Name: "vol2", MountPath: "/vol2"},
					},
				},
			},
			expectedEnvCount:    2,
			expectedVolumeMount: 2,
		},
		{
			name: "container with existing envs - no duplicates",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
				Env: []corev1.EnvVar{
					{Name: "ENV1", Value: "existing"},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENV1", Value: "new"},    // duplicate
						{Name: "ENV2", Value: "value2"}, // new
					},
				},
			},
			expectedEnvCount:    2, // ENV1 (existing) + ENV2 (new)
			expectedVolumeMount: 0,
		},
		{
			name: "container with existing volume mounts - no duplicates",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "vol1", MountPath: "/existing-vol1"},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					VolumeMounts: []corev1.VolumeMount{
						{Name: "vol1", MountPath: "/new-vol1"}, // duplicate
						{Name: "vol2", MountPath: "/vol2"},     // new
					},
				},
			},
			expectedEnvCount:    0,
			expectedVolumeMount: 2, // vol1 (existing) + vol2 (new)
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setMainContainerWhenInjectCSISidecar(tt.mainContainer, tt.config)

			// Verify env count
			if len(tt.mainContainer.Env) != tt.expectedEnvCount {
				t.Errorf("expected %d env vars, got %d", tt.expectedEnvCount, len(tt.mainContainer.Env))
			}

			// Verify volume mount count
			if len(tt.mainContainer.VolumeMounts) != tt.expectedVolumeMount {
				t.Errorf("expected %d volume mounts, got %d", tt.expectedVolumeMount, len(tt.mainContainer.VolumeMounts))
			}
		})
	}
}

func TestSetMainContainerRuntimeVolumeMounts(t *testing.T) {
	shared := corev1.VolumeMount{Name: "csi-vol", MountPath: "/csi", ReadOnly: true, SubPath: "workload"}
	runtimeMount := corev1.VolumeMount{Name: "csi-vol", MountPath: "/csi"}
	artifacts := corev1.VolumeMount{Name: "envd-volume", MountPath: "/mnt/envd"}
	for _, tc := range []struct {
		name     string
		existing []corev1.VolumeMount
		injected []corev1.VolumeMount
		want     []corev1.VolumeMount
	}{
		{name: "new mounts", injected: []corev1.VolumeMount{runtimeMount, artifacts}, want: []corev1.VolumeMount{runtimeMount, artifacts}},
		{name: "existing mount wins", existing: []corev1.VolumeMount{shared}, injected: []corev1.VolumeMount{runtimeMount, artifacts}, want: []corev1.VolumeMount{shared, artifacts}},
		{name: "same name keeps existing path", existing: []corev1.VolumeMount{{Name: "csi-vol", MountPath: "/workload"}}, injected: []corev1.VolumeMount{runtimeMount}, want: []corev1.VolumeMount{{Name: "csi-vol", MountPath: "/workload"}}},
		{name: "template duplicates", injected: []corev1.VolumeMount{shared, runtimeMount, artifacts, artifacts}, want: []corev1.VolumeMount{shared, artifacts}},
		{name: "empty template keeps workload mounts", existing: []corev1.VolumeMount{shared}, want: []corev1.VolumeMount{shared}},
		{name: "no mounts", want: []corev1.VolumeMount{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main := &corev1.Container{Name: "main", VolumeMounts: tc.existing}
			config := SidecarInjectConfig{MainContainer: corev1.Container{VolumeMounts: tc.injected}}
			before := config.MainContainer.DeepCopy()
			setMainContainerConfigWhenInjectRuntimeSidecar(context.Background(), main, config)
			if !reflect.DeepEqual(main.VolumeMounts, tc.want) {
				t.Errorf("mounts = %v, want %v", main.VolumeMounts, tc.want)
			}
			if !reflect.DeepEqual(&config.MainContainer, before) {
				t.Error("runtime injection modified the template")
			}
		})
	}
}

func TestSetMainContainerConfigWhenInjectRuntimeSidecar(t *testing.T) {
	envdStartupProbe := &corev1.Probe{
		ProbeHandler:     corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(49983)}},
		PeriodSeconds:    1,
		FailureThreshold: 60,
	}
	envdLivenessProbe := &corev1.Probe{
		ProbeHandler:     corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(49983)}},
		PeriodSeconds:    10,
		FailureThreshold: 3,
	}
	workloadStartupProbe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/started", Port: intstr.FromInt32(8080)}},
	}
	workloadLivenessProbe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)}},
	}
	workloadReadinessProbe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ready", Port: intstr.FromInt32(8080)}},
	}

	tests := []struct {
		name                     string
		mainContainer            *corev1.Container
		config                   SidecarInjectConfig
		expectedEnvCount         int
		expectedVolumeMountCount int
		hasPostStart             bool
		postStartCommand         []string
		expectedPostStartHandler *corev1.LifecycleHandler // if set, compare full handler instead of postStartCommand
		expectedStartupProbe     *corev1.Probe
		expectedLivenessProbe    *corev1.Probe
	}{
		{
			name: "empty container with full config",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENVD_DIR", Value: "/mnt/envd"},
						{Name: "GODEBUG", Value: "multipathtcp=0"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "envd-volume", MountPath: "/mnt/envd"},
					},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "-c", "/mnt/envd/envd-run.sh"},
							},
						},
					},
				},
			},
			expectedEnvCount:         2,
			expectedVolumeMountCount: 1,
			hasPostStart:             true,
			postStartCommand:         []string{"bash", "-c", "/mnt/envd/envd-run.sh"},
		},
		{
			name: "container with existing lifecycle - merge postStart with -- separator",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
				Lifecycle: &corev1.Lifecycle{
					PostStart: &corev1.LifecycleHandler{
						Exec: &corev1.ExecAction{
							Command: []string{"echo", "old"},
						},
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "vol1", MountPath: "/vol1"},
					},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "/mnt/envd/envd-run.sh"},
							},
						},
					},
				},
			},
			expectedEnvCount:         1,
			expectedVolumeMountCount: 1,
			hasPostStart:             true,
			postStartCommand:         []string{"bash", "/mnt/envd/envd-run.sh", "--", "echo", "old"}, // merged with -- separator
		},
		{
			name: "config without lifecycle - no override",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
				Lifecycle: &corev1.Lifecycle{
					PostStart: &corev1.LifecycleHandler{
						Exec: &corev1.ExecAction{
							Command: []string{"echo", "keep"},
						},
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
				},
			},
			expectedEnvCount:         1,
			expectedVolumeMountCount: 0,
			hasPostStart:             true, // keeps existing
			postStartCommand:         []string{"echo", "keep"},
		},
		{
			name: "container with empty Lifecycle - should apply config PostStart",
			mainContainer: &corev1.Container{
				Name:      "main",
				Image:     "nginx:latest",
				Lifecycle: &corev1.Lifecycle{}, // empty Lifecycle, no PostStart
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "-c", "injected"},
							},
						},
					},
				},
			},
			expectedEnvCount:         1,
			expectedVolumeMountCount: 0,
			hasPostStart:             true,
			postStartCommand:         []string{"bash", "-c", "injected"},
		},
		{
			name: "container with empty PostStart handler - should apply config PostStart",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
				Lifecycle: &corev1.Lifecycle{
					PostStart: &corev1.LifecycleHandler{}, // empty handler, no Exec/HTTPGet/TCPSocket
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "-c", "injected"},
							},
						},
					},
				},
			},
			expectedEnvCount:         1,
			expectedVolumeMountCount: 0,
			hasPostStart:             true,
			postStartCommand:         []string{"bash", "-c", "injected"},
		},
		{
			name: "config with empty PostStart handler - should not apply",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{}, // empty handler
					},
				},
			},
			expectedEnvCount:         1,
			expectedVolumeMountCount: 0,
			hasPostStart:             false, // config has empty handler, should not apply
			postStartCommand:         nil,
		},
		{
			name: "existing HTTPGet postStart preserved when config injects Exec hook",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
				Lifecycle: &corev1.Lifecycle{
					PostStart: &corev1.LifecycleHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path: "/healthz",
							Port: intstr.FromInt32(8080),
						},
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "vol1", MountPath: "/vol1"},
					},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "/mnt/envd/envd-run.sh"},
							},
						},
					},
				},
			},
			expectedEnvCount:         1,
			expectedVolumeMountCount: 1,
			hasPostStart:             true,
			expectedPostStartHandler: &corev1.LifecycleHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/healthz",
					Port: intstr.FromInt32(8080),
				},
			},
		},
		{
			name: "existing TCPSocket postStart preserved when config injects Exec hook",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
				Lifecycle: &corev1.Lifecycle{
					PostStart: &corev1.LifecycleHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt32(3306),
						},
					},
				},
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{{Name: "ENV1", Value: "value1"}},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "/mnt/envd/envd-run.sh"},
							},
						},
					},
				},
			},
			expectedEnvCount:         1,
			expectedVolumeMountCount: 0,
			hasPostStart:             true,
			expectedPostStartHandler: &corev1.LifecycleHandler{
				TCPSocket: &corev1.TCPSocketAction{
					Port: intstr.FromInt32(3306),
				},
			},
		},
		{
			name: "injects runtime startup and liveness probes when main container has neither",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					StartupProbe:  envdStartupProbe.DeepCopy(),
					LivenessProbe: envdLivenessProbe.DeepCopy(),
				},
			},
			expectedStartupProbe:  envdStartupProbe,
			expectedLivenessProbe: envdLivenessProbe,
		},
		{
			name: "injects only the runtime probes declared by config",
			mainContainer: &corev1.Container{
				Name:  "main",
				Image: "nginx:latest",
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					StartupProbe: envdStartupProbe.DeepCopy(),
				},
			},
			expectedStartupProbe: envdStartupProbe,
		},
		{
			name: "workload readiness probe does not block runtime probe injection",
			mainContainer: &corev1.Container{
				Name:           "main",
				Image:          "nginx:latest",
				ReadinessProbe: workloadReadinessProbe.DeepCopy(),
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					StartupProbe:  envdStartupProbe.DeepCopy(),
					LivenessProbe: envdLivenessProbe.DeepCopy(),
				},
			},
			expectedStartupProbe:  envdStartupProbe,
			expectedLivenessProbe: envdLivenessProbe,
		},
		{
			name: "workload startup probe keeps both runtime probe slots untouched",
			mainContainer: &corev1.Container{
				Name:         "main",
				Image:        "nginx:latest",
				StartupProbe: workloadStartupProbe.DeepCopy(),
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					StartupProbe:  envdStartupProbe.DeepCopy(),
					LivenessProbe: envdLivenessProbe.DeepCopy(),
				},
			},
			expectedStartupProbe: workloadStartupProbe,
		},
		{
			name: "workload liveness probe keeps both runtime probe slots untouched",
			mainContainer: &corev1.Container{
				Name:          "main",
				Image:         "nginx:latest",
				LivenessProbe: workloadLivenessProbe.DeepCopy(),
			},
			config: SidecarInjectConfig{
				MainContainer: corev1.Container{
					StartupProbe:  envdStartupProbe.DeepCopy(),
					LivenessProbe: envdLivenessProbe.DeepCopy(),
				},
			},
			expectedLivenessProbe: workloadLivenessProbe,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setMainContainerConfigWhenInjectRuntimeSidecar(context.TODO(), tt.mainContainer, tt.config)

			// Verify env count
			if len(tt.mainContainer.Env) != tt.expectedEnvCount {
				t.Errorf("expected %d env vars, got %d", tt.expectedEnvCount, len(tt.mainContainer.Env))
			}

			// Verify volume mount count
			if len(tt.mainContainer.VolumeMounts) != tt.expectedVolumeMountCount {
				t.Errorf("expected %d volume mounts, got %d", tt.expectedVolumeMountCount, len(tt.mainContainer.VolumeMounts))
			}

			// Verify PostStart lifecycle
			if tt.expectedPostStartHandler != nil {
				if tt.mainContainer.Lifecycle == nil || tt.mainContainer.Lifecycle.PostStart == nil {
					t.Error("expected PostStart lifecycle handler, got nil")
				} else if !reflect.DeepEqual(tt.mainContainer.Lifecycle.PostStart, tt.expectedPostStartHandler) {
					t.Errorf("expected handler %v, got %v", tt.expectedPostStartHandler, tt.mainContainer.Lifecycle.PostStart)
				}
			} else if tt.hasPostStart && tt.postStartCommand != nil {
				if tt.mainContainer.Lifecycle == nil || tt.mainContainer.Lifecycle.PostStart == nil {
					t.Error("expected PostStart lifecycle handler, got nil")
				} else if tt.mainContainer.Lifecycle.PostStart.Exec == nil {
					t.Error("expected Exec action in PostStart, got nil")
				} else if !reflect.DeepEqual(tt.mainContainer.Lifecycle.PostStart.Exec.Command, tt.postStartCommand) {
					t.Errorf("expected command %v, got %v", tt.postStartCommand, tt.mainContainer.Lifecycle.PostStart.Exec.Command)
				}
			}

			// Verify runtime probes
			if !reflect.DeepEqual(tt.mainContainer.StartupProbe, tt.expectedStartupProbe) {
				t.Errorf("expected startup probe %v, got %v", tt.expectedStartupProbe, tt.mainContainer.StartupProbe)
			}
			if !reflect.DeepEqual(tt.mainContainer.LivenessProbe, tt.expectedLivenessProbe) {
				t.Errorf("expected liveness probe %v, got %v", tt.expectedLivenessProbe, tt.mainContainer.LivenessProbe)
			}
		})
	}
}

func TestParseCSIMountConfig(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		configRaw      map[string]string
		expectedConfig SidecarInjectConfig
		expectError    bool
		errorContains  string
	}{
		{
			name: "valid CSI config",
			configRaw: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{
					"mainContainer": {
						"env": [
							{"name": "ENV1", "value": "value1"},
							{"name": "ENV2", "value": "value2"}
						],
						"volumeMounts": [
							{"name": "vol1", "mountPath": "/mnt/vol1"}
						]
					},
					"csiSidecar": [
						{"name": "csi-sidecar", "image": "csi:latest"}
					],
					"volume": [
						{"name": "vol1", "emptyDir": {}}
					]
				}`,
			},
			expectedConfig: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENV1", Value: "value1"},
						{Name: "ENV2", Value: "value2"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "vol1", MountPath: "/mnt/vol1"},
					},
				},
				Sidecars: []corev1.Container{
					{Name: "csi-sidecar", Image: "csi:latest"},
				},
				Volumes: []corev1.Volume{
					{Name: "vol1", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				},
			},
			expectError: false,
		},
		{
			name: "empty CSI config",
			configRaw: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
			},
			expectedConfig: SidecarInjectConfig{
				MainContainer: corev1.Container{},
				Sidecars:      []corev1.Container{},
				Volumes:       []corev1.Volume{},
			},
			expectError: false,
		},
		{
			name: "missing CSI config key",
			configRaw: map[string]string{
				"other-key": "some-value",
			},
			expectedConfig: SidecarInjectConfig{},
			expectError:    true,
			errorContains:  "injection template csi not found",
		},
		{
			name: "invalid JSON format",
			configRaw: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{"mainContainer": invalid json}`,
			},
			expectedConfig: SidecarInjectConfig{},
			expectError:    true,
			errorContains:  "invalid character",
		},
		{
			name: "partial config with only sidecars",
			configRaw: map[string]string{
				KEY_CSI_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[{"name":"sidecar1","image":"img1"}],"volume":[]}`,
			},
			expectedConfig: SidecarInjectConfig{
				MainContainer: corev1.Container{},
				Sidecars: []corev1.Container{
					{Name: "sidecar1", Image: "img1"},
				},
				Volumes: []corev1.Volume{},
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := parseInjectConfig(ctx, KEY_CSI_INJECTION_CONFIG, tt.configRaw)

			if tt.expectError {
				if err == nil {
					t.Error("expected error, got nil")
				} else if tt.errorContains != "" && !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("expected error to contain %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(config, tt.expectedConfig) {
					t.Errorf("config mismatch:\nexpected: %v\ngot:      %v", tt.expectedConfig, config)
				}
			}
		})
	}
}

func TestParseAgentRuntimeConfig(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		configRaw      map[string]string
		expectedConfig SidecarInjectConfig
		expectError    bool
		errorContains  string
	}{
		{
			name: "valid runtime config",
			configRaw: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"env": [
							{"name": "ENVD_DIR", "value": "/mnt/envd"},
							{"name": "GODEBUG", "value": "multipathtcp=0"}
						],
						"volumeMounts": [
							{"name": "envd-volume", "mountPath": "/mnt/envd"}
						],
						"lifecycle": {
							"postStart": {
								"exec": {
									"command": ["bash", "-c", "/mnt/envd/envd-run.sh"]
								}
							}
						}
					},
					"csiSidecar": [
						{
							"name": "init-runtime",
							"image": "runtime:latest",
							"command": ["sh", "/workspace/entrypoint_inner.sh"]
						}
					],
					"volume": [
						{"name": "envd-volume", "emptyDir": {}}
					]
				}`,
			},
			expectedConfig: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{Name: "ENVD_DIR", Value: "/mnt/envd"},
						{Name: "GODEBUG", Value: "multipathtcp=0"},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "envd-volume", MountPath: "/mnt/envd"},
					},
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "-c", "/mnt/envd/envd-run.sh"},
							},
						},
					},
				},
				Sidecars: []corev1.Container{
					{
						Name:    "init-runtime",
						Image:   "runtime:latest",
						Command: []string{"sh", "/workspace/entrypoint_inner.sh"},
					},
				},
				Volumes: []corev1.Volume{
					{Name: "envd-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				},
			},
			expectError: false,
		},
		{
			name: "empty runtime config",
			configRaw: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
			},
			expectedConfig: SidecarInjectConfig{
				MainContainer: corev1.Container{},
				Sidecars:      []corev1.Container{},
				Volumes:       []corev1.Volume{},
			},
			expectError: false,
		},
		{
			name: "missing runtime config key",
			configRaw: map[string]string{
				"other-key": "some-value",
			},
			expectedConfig: SidecarInjectConfig{},
			expectError:    true,
			errorContains:  "injection template agent-runtime not found",
		},
		{
			name: "invalid JSON format",
			configRaw: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `not valid json`,
			},
			expectedConfig: SidecarInjectConfig{},
			expectError:    true,
			errorContains:  "invalid character",
		},
		{
			name: "partial config with only main container env",
			configRaw: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{"env":[{"name":"POD_UID","valueFrom":{"fieldRef":{"fieldPath":"metadata.uid"}}}]},"csiSidecar":[],"volume":[]}`,
			},
			expectedConfig: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Env: []corev1.EnvVar{
						{
							Name: "POD_UID",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: "metadata.uid",
								},
							},
						},
					},
				},
				Sidecars: []corev1.Container{},
				Volumes:  []corev1.Volume{},
			},
			expectError: false,
		},
		{
			name: "complex lifecycle with multiple commands",
			configRaw: map[string]string{
				KEY_RUNTIME_INJECTION_CONFIG: `{
					"mainContainer": {
						"lifecycle": {
							"postStart": {
								"exec": {
									"command": ["bash", "-c", "echo start && /run.sh"]
								}
							}
						}
					},
					"csiSidecar": [],
					"volume": []
				}`,
			},
			expectedConfig: SidecarInjectConfig{
				MainContainer: corev1.Container{
					Lifecycle: &corev1.Lifecycle{
						PostStart: &corev1.LifecycleHandler{
							Exec: &corev1.ExecAction{
								Command: []string{"bash", "-c", "echo start && /run.sh"},
							},
						},
					},
				},
				Sidecars: []corev1.Container{},
				Volumes:  []corev1.Volume{},
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := parseInjectConfig(ctx, KEY_RUNTIME_INJECTION_CONFIG, tt.configRaw)

			if tt.expectError {
				if err == nil {
					t.Error("expected error, got nil")
				} else if tt.errorContains != "" && !strings.Contains(err.Error(), tt.errorContains) {
					t.Errorf("expected error to contain %q, got %q", tt.errorContains, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if !compareSidecarInjectConfigs(config, tt.expectedConfig) {
					t.Errorf("config mismatch:\nexpected: %#v\ngot:      %#v", tt.expectedConfig, config)
				}
			}
		})
	}
}

// compareSidecarInjectConfigs compares two SidecarInjectConfig structs deeply
func compareSidecarInjectConfigs(a, b SidecarInjectConfig) bool {
	return reflect.DeepEqual(a.MainContainer, b.MainContainer) &&
		reflect.DeepEqual(a.Sidecars, b.Sidecars) &&
		reflect.DeepEqual(a.Volumes, b.Volumes)
}

func TestIsContainersExists(t *testing.T) {
	tests := []struct {
		name             string
		podContainers    []corev1.Container
		injectContainers []corev1.Container
		expected         bool
	}{
		{
			name:             "both lists empty",
			podContainers:    []corev1.Container{},
			injectContainers: []corev1.Container{},
			expected:         false,
		},
		{
			name:          "podContainers empty, injectContainers has values",
			podContainers: []corev1.Container{},
			injectContainers: []corev1.Container{
				{Name: "sidecar-1"},
				{Name: "sidecar-2"},
			},
			expected: false,
		},
		{
			name: "podContainers has values, injectContainers empty",
			podContainers: []corev1.Container{
				{Name: "main-container"},
				{Name: "app-container"},
			},
			injectContainers: []corev1.Container{},
			expected:         false,
		},
		{
			name: "no conflict - different names",
			podContainers: []corev1.Container{
				{Name: "main-container"},
				{Name: "app-container"},
			},
			injectContainers: []corev1.Container{
				{Name: "sidecar-1"},
				{Name: "sidecar-2"},
			},
			expected: false,
		},
		{
			name: "conflict - one duplicate name",
			podContainers: []corev1.Container{
				{Name: "main-container"},
				{Name: "app-container"},
			},
			injectContainers: []corev1.Container{
				{Name: "main-container"}, // duplicate
				{Name: "sidecar-1"},
			},
			expected: true,
		},
		{
			name: "conflict - multiple duplicate names",
			podContainers: []corev1.Container{
				{Name: "main-container"},
				{Name: "app-container"},
				{Name: "helper-container"},
			},
			injectContainers: []corev1.Container{
				{Name: "main-container"},   // duplicate
				{Name: "helper-container"}, // duplicate
			},
			expected: true,
		},
		{
			name: "conflict - last inject container duplicates",
			podContainers: []corev1.Container{
				{Name: "main-container"},
			},
			injectContainers: []corev1.Container{
				{Name: "sidecar-1"},
				{Name: "sidecar-2"},
				{Name: "main-container"}, // duplicate at the end
			},
			expected: true,
		},
		{
			name: "no conflict - single container in each list",
			podContainers: []corev1.Container{
				{Name: "main-container"},
			},
			injectContainers: []corev1.Container{
				{Name: "sidecar"},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isContainersExists(tt.podContainers, tt.injectContainers)
			if result != tt.expected {
				t.Errorf("isContainersExists() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestHasValidLifecycleHandler(t *testing.T) {
	tests := []struct {
		name     string
		handler  *corev1.LifecycleHandler
		expected bool
	}{
		{
			name:     "nil handler",
			handler:  nil,
			expected: false,
		},
		{
			name:     "empty handler",
			handler:  &corev1.LifecycleHandler{},
			expected: false,
		},
		{
			name: "handler with Exec action",
			handler: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"echo", "hello"},
				},
			},
			expected: true,
		},
		{
			name: "handler with HTTPGet action",
			handler: &corev1.LifecycleHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/health",
					Port: intstr.FromInt(8080),
				},
			},
			expected: true,
		},
		{
			name: "handler with TCPSocket action",
			handler: &corev1.LifecycleHandler{
				TCPSocket: &corev1.TCPSocketAction{
					Port: intstr.FromInt(8080),
				},
			},
			expected: true,
		},
		{
			name: "handler with empty Exec (nil Command)",
			handler: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{},
			},
			expected: true, // Exec is not nil, so it's valid even if Command is empty
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := hasValidLifecycleHandler(tt.handler)
			if result != tt.expected {
				t.Errorf("hasValidLifecycleHandler() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestMergePostStartExecCommands(t *testing.T) {
	tests := []struct {
		name            string
		injected        *corev1.LifecycleHandler
		user            *corev1.LifecycleHandler
		expectedCommand []string
	}{
		{
			name: "both have Exec commands - merged with -- separator",
			injected: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"bash", "/mnt/envd/envd-run.sh"},
				},
			},
			user: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"echo", "hello"},
				},
			},
			expectedCommand: []string{"bash", "/mnt/envd/envd-run.sh", "--", "echo", "hello"},
		},
		{
			name: "user command is a single element",
			injected: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"bash", "/mnt/envd/envd-run.sh"},
				},
			},
			user: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"my-init.sh"},
				},
			},
			expectedCommand: []string{"bash", "/mnt/envd/envd-run.sh", "--", "my-init.sh"},
		},
		{
			name: "user command has multiple elements - each preserved as individual arg",
			injected: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"bash", "/mnt/envd/envd-run.sh"},
				},
			},
			user: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"bash", "-c", "setup.sh && echo done"},
				},
			},
			expectedCommand: []string{"bash", "/mnt/envd/envd-run.sh", "--", "bash", "-c", "setup.sh && echo done"},
		},
		{
			name:            "injected is nil - returns nil",
			injected:        nil,
			user:            &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"echo"}}},
			expectedCommand: nil,
		},
		{
			name:            "user is nil - returns nil",
			injected:        &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"bash", "/mnt/envd/envd-run.sh"}}},
			user:            nil,
			expectedCommand: nil,
		},
		{
			name:     "injected has HTTPGet - returns nil",
			injected: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/"}},
			user: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{Command: []string{"echo"}},
			},
			expectedCommand: nil,
		},
		{
			name: "user has HTTPGet - returns nil",
			injected: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{Command: []string{"bash", "/mnt/envd/envd-run.sh"}},
			},
			user:            &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/"}},
			expectedCommand: nil,
		},
		{
			name: "user command is empty - returns injected only",
			injected: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"bash", "/mnt/envd/envd-run.sh"},
				},
			},
			user: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{},
				},
			},
			expectedCommand: []string{"bash", "/mnt/envd/envd-run.sh"},
		},
		{
			name: "injected with --nolog flag - user command appended after --",
			injected: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"bash", "/mnt/envd/envd-run.sh", "--nolog"},
				},
			},
			user: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/path/to/script", "arg1", "arg2"},
				},
			},
			expectedCommand: []string{"bash", "/mnt/envd/envd-run.sh", "--nolog", "--", "/path/to/script", "arg1", "arg2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mergePostStartExecCommands(tt.injected, tt.user)
			if !reflect.DeepEqual(result, tt.expectedCommand) {
				t.Errorf("mergePostStartExecCommands() = %v, expected %v", result, tt.expectedCommand)
			}
		})
	}
}

func TestFetchInjectionConfiguration_UserConfigMapMergesCsiCustomFuse(t *testing.T) {
	defaultConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: SandboxInjectionConfigName, Namespace: "sandbox-system"},
		Data: map[string]string{
			KEY_CSI_INJECTION_CONFIG:     `{"mainContainer":{"name":""},"csiSidecar":[],"volume":[]}`,
			KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{"name":""},"csiSidecar":[],"volume":[]}`,
		},
	}
	userConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: SandboxInjectionUserConfigName, Namespace: "sandbox-system"},
		Data: map[string]string{
			KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG: `{"mainContainer":{"name":""},"csiSidecar":[{"name":"csi-customfuse-agent-sidecar","image":"custom:v1"}],"volume":[]}`,
		},
	}

	objs := []ctrlclient.Object{defaultConfig, userConfig}
	fakeClient := fake.NewClientBuilder().WithObjects(objs...).Build()

	mergedConfigs, err := fetchInjectionConfiguration(context.Background(), fakeClient)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	merged := mergedConfigs.Merged()

	if _, ok := merged[KEY_CSI_INJECTION_CONFIG]; !ok {
		t.Error("default csi key missing from merged config")
	}
	if _, ok := merged[KEY_RUNTIME_INJECTION_CONFIG]; !ok {
		t.Error("default runtime key missing from merged config")
	}
	customFuseCfg, ok := merged[KEY_CSI_CUSTOMFUSE_INJECTION_CONFIG]
	if !ok {
		t.Fatal("csi-customfuse key from user configmap missing from merged config")
	}
	if !strings.Contains(customFuseCfg, "csi-customfuse-agent-sidecar") {
		t.Errorf("csi-customfuse config content unexpected: %s", customFuseCfg)
	}
}

func TestFetchInjectionConfiguration_UserConfigMapOverridesDefaultCsiKey(t *testing.T) {
	defaultConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: SandboxInjectionConfigName, Namespace: "sandbox-system"},
		Data: map[string]string{
			KEY_CSI_INJECTION_CONFIG: `{"mainContainer":{"name":""},"csiSidecar":[{"name":"default-csi","image":"default:v1"}],"volume":[]}`,
		},
	}
	userConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: SandboxInjectionUserConfigName, Namespace: "sandbox-system"},
		Data: map[string]string{
			KEY_CSI_INJECTION_CONFIG: `{"mainContainer":{"name":""},"csiSidecar":[{"name":"user-csi","image":"user:v1"}],"volume":[]}`,
		},
	}

	objs := []ctrlclient.Object{defaultConfig, userConfig}
	fakeClient := fake.NewClientBuilder().WithObjects(objs...).Build()

	mergedConfigs, err := fetchInjectionConfiguration(context.Background(), fakeClient)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	merged := mergedConfigs.Merged()

	csiCfg := merged[KEY_CSI_INJECTION_CONFIG]
	if strings.Contains(csiCfg, "default-csi") {
		t.Error("user csi key should override default, but default content found")
	}
	if !strings.Contains(csiCfg, "user-csi") {
		t.Error("user csi key content not found in merged config")
	}
}

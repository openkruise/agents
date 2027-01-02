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

package csiutils

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/utils"
)

func TestBuildRequestStorageAuthAnnotation(t *testing.T) {
	origBuild, origMerge := BuildStorageAuthAnnotation, MergeStorageAuthAnnotation
	t.Cleanup(func() { BuildStorageAuthAnnotation, MergeStorageAuthAnnotation = origBuild, origMerge })
	for _, tt := range []struct {
		name                      string
		build, merge              bool
		explicit, generated, want string
		mergeError                bool
	}{
		{"community default", false, false, "explicit", "", "", false},
		{"nil merge retains generated", true, false, "explicit", "generated", "generated", false},
		{"no explicit retains generated", true, true, "", "generated", "generated", false},
		{"request metadata is merged", true, true, "explicit", "generated", "merged", false},
		{"merge failure propagates", true, true, "explicit", "generated", "", true},
		{"empty generated skips merge", true, true, "explicit", "", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			BuildStorageAuthAnnotation, MergeStorageAuthAnnotation = nil, nil
			if tt.build {
				BuildStorageAuthAnnotation = func(context.Context, client.Client, []v1alpha1.CSIMountConfig) (string, string, error) {
					return "auth", tt.generated, nil
				}
			}
			if tt.merge {
				MergeStorageAuthAnnotation = func(explicit, generated string) (string, error) {
					assert.Equal(t, "explicit", explicit)
					assert.Equal(t, "generated", generated)
					if tt.mergeError {
						return "", fmt.Errorf("invalid explicit metadata")
					}
					return "merged", nil
				}
			}
			_, got, err := BuildRequestStorageAuthAnnotation(t.Context(), nil, nil, map[string]string{"auth": tt.explicit})
			if tt.mergeError {
				require.ErrorContains(t, err, "invalid explicit metadata")
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestController_generateNodePublishVolumeRequest(t *testing.T) {
	newSecret := func(name, namespace string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Data: map[string][]byte{
				"akId":     []byte("test-ak-id"),
				"akSecret": []byte("test-ak-secret"),
			},
		}
	}
	tests := []struct {
		name                   string
		containerMountPoint    string
		persistentVolumeName   string
		subPath                string
		readOnly               bool
		initObjs               []client.Object
		setupStorageRegistry   func() storages.VolumeMountProviderRegistry
		expectDriverName       string
		expectError            bool
		expectedErrorSubstring string
	}{
		{
			name:                   "empty persistent volume name",
			containerMountPoint:    "/container/mount/target",
			persistentVolumeName:   "",
			setupStorageRegistry:   func() storages.VolumeMountProviderRegistry { return &mockStorageProviderRegistry{} },
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "no found persistent volume name",
		},
		{
			name:                   "persistent volume not found in cache or client",
			persistentVolumeName:   "non-existent-pv",
			containerMountPoint:    "/container/mount/target",
			setupStorageRegistry:   func() storages.VolumeMountProviderRegistry { return &mockStorageProviderRegistry{} },
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "failed to get persistent volume object",
		},
		{
			name:                 "persistent volume has no CSI spec",
			persistentVolumeName: "pv-without-csi",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-without-csi",
					},
					Spec: corev1.PersistentVolumeSpec{
						// No CSI spec
					},
				}},
			setupStorageRegistry:   func() storages.VolumeMountProviderRegistry { return &mockStorageProviderRegistry{} },
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "no found csi object in persistent volume",
		},
		{
			name:                 "driver not supported",
			persistentVolumeName: "unsupported-driver-pv",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "unsupported-driver-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "unsupported-driver",
							},
						},
					},
				}},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{},
				}
				return registry
			},
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "driver unsupported-driver is not supported",
		},
		{
			name:                 "no provider found for driver",
			persistentVolumeName: "no-provider-pv",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "no-provider-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "test-driver",
							},
						},
					},
				}},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"test-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{},
				}
				return registry
			},
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "no provider found for driver: test-driver",
		},
		{
			name:                 "provider returns error",
			persistentVolumeName: "error-test-pv",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "error-test-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "error-driver",
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"error-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"error-driver": &mockVolumeMountProvider{generateError: fmt.Errorf("some error from provider")},
					},
				}
				return registry
			},
			expectDriverName:       "error-driver",
			expectError:            true,
			expectedErrorSubstring: "some error from provider",
		},
		{
			name:                 "NAS storage type success",
			persistentVolumeName: "nas-test-pv",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "nas-test-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "OSS storage type without secret ref",
			persistentVolumeName: "oss-no-secret-pv",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "oss-no-secret-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver:               "oss-driver",
								NodePublishSecretRef: nil, // No secret ref
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"oss-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"oss-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "oss secret is required when mount oss volume",
		},
		// namespace test case
		{
			name:                 "secret ref with empty namespace should use default namespace",
			persistentVolumeName: "pv-with-empty-namespace-secret",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-empty-namespace-secret",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "test-driver",
								NodePublishSecretRef: &corev1.SecretReference{
									Name:      "test-secret",
									Namespace: "", // empty namespace
								},
							},
						},
					},
				}, newSecret("test-secret", utils.DefaultSandboxDeployNamespace),
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"test-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"test-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "test-driver",
			expectError:      false,
		},
		// invalid namespace test case
		{
			name:                 "secret ref with invalid namespace should fail",
			persistentVolumeName: "pv-with-invalid-namespace-secret",
			containerMountPoint:  "/container/mount/target",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-invalid-namespace-secret",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "test-driver",
								NodePublishSecretRef: &corev1.SecretReference{
									Name:      "test-secret",
									Namespace: "invalid-namespace", // invalid namespace
								},
							},
						},
					},
				}, newSecret("test-secret", "invalid-namespace"),
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"test-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"test-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "invalid node publish secret ref namespace",
		},
		{
			name:                 "secret ref with invalid namespace should fail",
			persistentVolumeName: "pv-with-invalid-namespace-secret",
			containerMountPoint:  "/container/mount/target",
			subPath:              "",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-invalid-namespace-secret",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "test-driver",
								NodePublishSecretRef: &corev1.SecretReference{
									Name:      "test-secret",
									Namespace: "invalid-namespace", // invalid namespace
								},
							},
						},
					},
				}, newSecret("test-secret", "invalid-namespace"),
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"test-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"test-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "invalid node publish secret ref namespace",
		},
		{
			name:                 "access point sub path with valid base path should succeed",
			persistentVolumeName: "pv-with-access-point",
			containerMountPoint:  "/container/mount/target",
			subPath:              "subdir/data",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-access-point",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/share",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "access point sub path with trailing slash base path should succeed",
			persistentVolumeName: "pv-with-access-point-trailing-slash",
			containerMountPoint:  "/container/mount/target",
			subPath:              "subdir/data",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-access-point-trailing-slash",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/share/",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "access point sub path without base path should use validated sub path",
			persistentVolumeName: "pv-without-base-path",
			containerMountPoint:  "/container/mount/target",
			subPath:              "valid/subpath",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-without-base-path",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"other": "value",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "access point sub path with path traversal should fail",
			persistentVolumeName: "pv-with-malicious-access-point",
			containerMountPoint:  "/container/mount/target",
			subPath:              "../etc/passwd",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-malicious-access-point",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/share",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "failed to merge and validate paths",
		},
		{
			name:                 "access point sub path with null byte should fail",
			persistentVolumeName: "pv-with-null-byte-access-point",
			containerMountPoint:  "/container/mount/target",
			subPath:              "subdir\x00file",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-null-byte-access-point",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/share",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName:       "",
			expectError:            true,
			expectedErrorSubstring: "failed to merge and validate paths",
		},
		{
			name:                 "access point sub path only without volume attributes path",
			persistentVolumeName: "pv-subpath-only",
			containerMountPoint:  "/container/mount/target",
			subPath:              "standalone/path",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-subpath-only",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver:           "nas-driver",
								VolumeAttributes: make(map[string]string),
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "empty access point sub path should not modify path",
			persistentVolumeName: "pv-empty-subpath",
			containerMountPoint:  "/container/mount/target",
			subPath:              "",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-empty-subpath",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/original/path",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "access point sub path with leading slash",
			persistentVolumeName: "pv-leading-slash-subpath",
			containerMountPoint:  "/container/mount/target",
			subPath:              "/data/files",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-leading-slash-subpath",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/share",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "access point sub path with complex nested path",
			persistentVolumeName: "pv-complex-subpath",
			containerMountPoint:  "/container/mount/target",
			subPath:              "user/projects/2024/data",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-complex-subpath",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/storage",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "provider returns error with readOnly false",
			persistentVolumeName: "error-test-pv",
			containerMountPoint:  "/container/mount/target",
			readOnly:             false,
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "error-test-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "error-driver",
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"error-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"error-driver": &mockVolumeMountProvider{generateError: fmt.Errorf("some error from provider")},
					},
				}
				return registry
			},
			expectDriverName:       "error-driver",
			expectError:            true,
			expectedErrorSubstring: "some error from provider",
		},
		{
			name:                 "read only mount with readOnly true",
			persistentVolumeName: "readonly-test-pv",
			containerMountPoint:  "/container/mount/target",
			readOnly:             true,
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "readonly-test-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "read write mount with readOnly false",
			persistentVolumeName: "readwrite-test-pv",
			containerMountPoint:  "/container/mount/target",
			readOnly:             false,
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "readwrite-test-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "read only mount with access point sub path",
			persistentVolumeName: "pv-with-access-point",
			containerMountPoint:  "/container/mount/target",
			subPath:              "subdir/data",
			readOnly:             true,
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-access-point",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/share",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
		{
			name:                 "read write mount with access point sub path",
			persistentVolumeName: "pv-with-access-point-rw",
			containerMountPoint:  "/container/mount/target",
			subPath:              "subdir/data",
			readOnly:             false,
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-with-access-point-rw",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"path": "/share",
								},
							},
						},
					},
				},
			},
			setupStorageRegistry: func() storages.VolumeMountProviderRegistry {
				registry := &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{
						"nas-driver": true,
					},
					providers: map[string]storages.VolumeMountProvider{
						"nas-driver": &mockVolumeMountProvider{},
					},
				}
				return registry
			},
			expectDriverName: "nas-driver",
			expectError:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create controller with mocked dependencies
			ctx := context.Background()
			c, _, err := cachetest.NewTestCache(t, tt.initObjs...)
			require.NoError(t, err)
			handler := NewCSIMountHandler(c.GetClient(), c.GetAPIReader(), tt.setupStorageRegistry(), utils.DefaultSandboxDeployNamespace)
			driverName, csiRequest, err := handler.GenerateNodePublishVolumeRequest(ctx,
				v1alpha1.CSIMountConfig{
					PvName:    tt.persistentVolumeName,
					MountPath: tt.containerMountPoint,
					SubPath:   tt.subPath,
					ReadOnly:  tt.readOnly,
				})
			if tt.expectError {
				require.Error(t, err)
				if tt.expectedErrorSubstring != "" {
					assert.Contains(t, err.Error(), tt.expectedErrorSubstring)
				}
				assert.Empty(t, driverName)
				assert.Nil(t, csiRequest)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectDriverName, driverName)
				assert.NotNil(t, csiRequest)
			}
		})
	}
}

type mockStorageProviderRegistry struct {
	supportedDrivers map[string]bool
	providers        map[string]storages.VolumeMountProvider
}

func (m *mockStorageProviderRegistry) IsSupported(driverName string) bool {
	if m.supportedDrivers != nil {
		return m.supportedDrivers[driverName]
	}
	return false
}

func (m *mockStorageProviderRegistry) GetProvider(driverName string) (storages.VolumeMountProvider, bool) {
	if m.providers != nil {
		provider, exists := m.providers[driverName]
		return provider, exists
	}
	return nil, false
}

func (m *mockStorageProviderRegistry) RegisterProvider(driverName string, provider storages.VolumeMountProvider) {
	if m.supportedDrivers == nil {
		m.supportedDrivers = make(map[string]bool)
	}
	if m.providers == nil {
		m.providers = make(map[string]storages.VolumeMountProvider)
	}
	m.supportedDrivers[driverName] = true
	m.providers[driverName] = provider
}

type mockVolumeMountProvider struct {
	generateError error
}

func (m *mockVolumeMountProvider) GenerateCSINodePublishVolumeRequest(
	_ context.Context,
	containerMountTarget string,
	persistentVolumeObj *corev1.PersistentVolume, _ bool,
	secretObj *corev1.Secret,
) (*csi.NodePublishVolumeRequest, error) {
	if m.generateError != nil {
		return nil, m.generateError
	}

	// just oss driver need secret for oss driver
	driverName := persistentVolumeObj.Spec.CSI.Driver
	if driverName == "oss-driver" && secretObj == nil {
		return nil, fmt.Errorf("oss secret is required when mount oss volume")
	}

	return &csi.NodePublishVolumeRequest{
		VolumeId:   persistentVolumeObj.Name,
		TargetPath: containerMountTarget,
	}, nil
}

func TestGenerateNodePublishVolumeRequest_AgentIdentitySkipsSecret(t *testing.T) {
	tests := []struct {
		name             string
		pvName           string
		initObjs         []client.Object
		setupRegistry    func() *mockStorageProviderRegistry
		expectError      string
		expectDriverName string
	}{
		{
			// When authType=agent-identity, the handler skips the Secret lookup entirely.
			// The secret referenced in NodePublishSecretRef does NOT exist in the fake client,
			// proving the handler never attempted to fetch it.
			name:   "agent-identity auth skips secret lookup and succeeds",
			pvName: "pv-agent-identity",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: "pv-agent-identity"},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "nas-driver",
								VolumeAttributes: map[string]string{
									"authType": "agent-identity",
								},
								NodePublishSecretRef: &corev1.SecretReference{
									Name:      "non-existent-secret",
									Namespace: utils.DefaultSandboxDeployNamespace,
								},
							},
						},
					},
				},
			},
			setupRegistry: func() *mockStorageProviderRegistry {
				return &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{"nas-driver": true},
					providers:        map[string]storages.VolumeMountProvider{"nas-driver": &mockVolumeMountProvider{}},
				}
			},
			expectDriverName: "nas-driver",
		},
		{
			// When authType is NOT agent-identity, the handler still attempts the Secret lookup.
			// The oss-driver mock enforces that secretObj must not be nil.
			name:   "non-agent-identity auth without secret ref fails for oss-driver",
			pvName: "pv-normal-oss",
			initObjs: []client.Object{
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: "pv-normal-oss"},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver: "oss-driver",
								VolumeAttributes: map[string]string{
									"authType": "aksk",
								},
								NodePublishSecretRef: nil,
							},
						},
					},
				},
			},
			setupRegistry: func() *mockStorageProviderRegistry {
				return &mockStorageProviderRegistry{
					supportedDrivers: map[string]bool{"oss-driver": true},
					providers:        map[string]storages.VolumeMountProvider{"oss-driver": &mockVolumeMountProvider{}},
				}
			},
			expectError: "oss secret is required when mount oss volume",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			c, _, err := cachetest.NewTestCache(t, tt.initObjs...)
			require.NoError(t, err)

			handler := NewCSIMountHandler(c.GetClient(), c.GetAPIReader(), tt.setupRegistry(), utils.DefaultSandboxDeployNamespace)

			driverName, _, reqErr := handler.GenerateNodePublishVolumeRequest(ctx, v1alpha1.CSIMountConfig{
				PvName:    tt.pvName,
				MountPath: "/mnt/data",
			})
			if tt.expectError != "" {
				require.Error(t, reqErr)
				assert.Contains(t, reqErr.Error(), tt.expectError)
			} else {
				require.NoError(t, reqErr)
				assert.Equal(t, tt.expectDriverName, driverName)
			}
		})
	}
}

func TestGenerateNodePublishVolumeRequest_Attributes(t *testing.T) {
	const (
		driverName = "example.csi.test"
		pvName     = "pv-attributes-test"
	)

	tests := []struct {
		name              string
		driver            string
		pvAttributes      map[string]string
		claimAttributes   map[string]string
		subPath           string
		enricher          func(context.Context, v1alpha1.CSIMountConfig, map[string]string)
		wantVolumeContext map[string]string
		wantError         string
	}{
		{
			name:              "customfuse combines opaque PV and mount attributes",
			driver:            "customfuseplugin.csi.openkruise.io",
			pvAttributes:      map[string]string{"backend": "sshfs", "remote": "default-host:/data", "pv-only": "preserved"},
			claimAttributes:   map[string]string{"remote": "tenant-host:/data", "custom-option": "value", "optional": ""},
			wantVolumeContext: map[string]string{"backend": "sshfs", "remote": "tenant-host:/data", "pv-only": "preserved", "custom-option": "value", "optional": ""},
		},
		{
			name: "passes arbitrary attributes and overrides PV defaults",
			pvAttributes: map[string]string{
				"storage.example.com/instance-id": "pv-instance",
				"pv-only":                         "preserved",
			},
			claimAttributes: map[string]string{
				"storage.example.com/instance-id":     "claim-instance",
				"storage.example.com/access-point-id": "ap-456",
				"storage.example.com/optional":        "",
			},
			wantVolumeContext: map[string]string{
				"storage.example.com/instance-id":     "claim-instance",
				"storage.example.com/access-point-id": "ap-456",
				"storage.example.com/optional":        "",
				"pv-only":                             "preserved",
			},
		},
		{
			name:              "nil attributes preserve PV defaults",
			pvAttributes:      map[string]string{"pv-only": "preserved"},
			wantVolumeContext: map[string]string{"pv-only": "preserved"},
		},
		{
			name:              "empty attributes preserve PV defaults",
			pvAttributes:      map[string]string{"pv-only": "preserved"},
			claimAttributes:   map[string]string{},
			wantVolumeContext: map[string]string{"pv-only": "preserved"},
		},
		{
			name:            "attributes initialize a nil PV map",
			claimAttributes: map[string]string{"storage.example.com/filesystem-id": "fs-123"},
			wantVolumeContext: map[string]string{
				"storage.example.com/filesystem-id": "fs-123",
			},
		},
		{
			name:            "subPath remains platform derived",
			pvAttributes:    map[string]string{volumeAttributePath: "/base"},
			claimAttributes: map[string]string{"storage.example.com/instance-id": "instance-123"},
			subPath:         "tenant/data",
			wantVolumeContext: map[string]string{
				volumeAttributePath:               "/base/tenant/data",
				"storage.example.com/instance-id": "instance-123",
			},
		},
		{
			name:            "provider enrichment runs after generic merge",
			claimAttributes: map[string]string{"provider-key": "claim-value"},
			enricher: func(_ context.Context, _ v1alpha1.CSIMountConfig, attributes map[string]string) {
				attributes["provider-key"] = "enriched-value"
				attributes["derived-key"] = "derived-value"
			},
			wantVolumeContext: map[string]string{
				"provider-key": "enriched-value",
				"derived-key":  "derived-value",
			},
		},
		{
			name:            "rejects path",
			claimAttributes: map[string]string{volumeAttributePath: "/other"},
			wantError:       `attribute "path" is reserved`,
		},
		{
			name:            "rejects mixed-case authType with surrounding whitespace",
			claimAttributes: map[string]string{" AuthType ": "caller"},
			wantError:       `attribute " AuthType " is reserved`,
		}, {
			name:            "rejects uppercase sandboxId with surrounding whitespace",
			claimAttributes: map[string]string{" SANDBOXID ": "caller"},
			wantError:       `attribute " SANDBOXID " is reserved`,
		}, {
			name:            "rejects reserved identity key sandboxId",
			claimAttributes: map[string]string{"sandboxId": "caller"},
			wantError:       `attribute "sandboxId" is reserved`,
		}, {
			name:            "rejects authType",
			claimAttributes: map[string]string{volumeAttributeAuthType: "agent-identity"},
			wantError:       `attribute "authType" is reserved`,
		},
		{
			name:            "rejects Kubernetes CSI keys",
			claimAttributes: map[string]string{"csi.storage.k8s.io/pod.uid": "spoofed-pod"},
			wantError:       `attribute "csi.storage.k8s.io/pod.uid" is reserved`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := tt.driver
			if driver == "" {
				driver = driverName
			}
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: pvName},
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: corev1.PersistentVolumeSource{
						CSI: &corev1.CSIPersistentVolumeSource{
							Driver:           driver,
							VolumeAttributes: maps.Clone(tt.pvAttributes),
						},
					},
				},
			}
			cache, _, err := cachetest.NewTestCache(t, pv)
			require.NoError(t, err)

			registry := &mockStorageProviderRegistry{
				supportedDrivers: map[string]bool{driver: true},
				providers:        map[string]storages.VolumeMountProvider{driver: &storages.MountProvider{}},
			}
			handler := NewCSIMountHandler(cache.GetClient(), cache.GetAPIReader(), registry, utils.DefaultSandboxDeployNamespace)

			savedEnricher := NodePublishVolumeEnricher
			NodePublishVolumeEnricher = tt.enricher
			t.Cleanup(func() { NodePublishVolumeEnricher = savedEnricher })

			_, csiReq, err := handler.GenerateNodePublishVolumeRequest(context.Background(), v1alpha1.CSIMountConfig{
				PvName:     pvName,
				MountPath:  "/mnt/data",
				SubPath:    tt.subPath,
				Attributes: maps.Clone(tt.claimAttributes),
			})
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
				assert.Nil(t, csiReq)
			} else {
				require.NoError(t, err)
				require.NotNil(t, csiReq)
				assert.Equal(t, tt.wantVolumeContext, csiReq.VolumeContext)
				// The generated request continues through the mount pipeline and may be
				// enriched there; such writes must never reach the informer-cached PV.
				csiReq.VolumeContext["request-only-mutation"] = "mutated"
			}

			cachedPV := &corev1.PersistentVolume{}
			require.NoError(t, cache.GetClient().Get(context.Background(), client.ObjectKey{Name: pvName}, cachedPV))
			assert.Equal(t, tt.pvAttributes, cachedPV.Spec.CSI.VolumeAttributes)
			assert.NotContains(t, cachedPV.Spec.CSI.VolumeAttributes, "request-only-mutation")
		})
	}
}

func TestGenerateNodePublishVolumeRequest_NodePublishVolumeEnricher(t *testing.T) {
	ctx := context.Background()
	initObjs := []client.Object{
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-enricher-test"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver: "nas-driver",
						VolumeAttributes: map[string]string{
							"authType": "agent-identity",
						},
					},
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, initObjs...)
	require.NoError(t, err)

	registry := &mockStorageProviderRegistry{
		supportedDrivers: map[string]bool{"nas-driver": true},
		providers:        map[string]storages.VolumeMountProvider{"nas-driver": &mockVolumeMountProvider{}},
	}
	handler := NewCSIMountHandler(c.GetClient(), c.GetAPIReader(), registry, utils.DefaultSandboxDeployNamespace)

	// Save and restore the package-level hook
	saved := NodePublishVolumeEnricher
	var capturedAttrs map[string]string
	NodePublishVolumeEnricher = func(_ context.Context, req v1alpha1.CSIMountConfig, volumeAttributes map[string]string) {
		// Simulate internal implementation injecting sandboxCredentialProviderName
		if credName := req.Attributes["credentialProviderName"]; credName != "" {
			volumeAttributes["sandboxCredentialProviderName"] = credName
		}
		capturedAttrs = volumeAttributes
	}
	t.Cleanup(func() { NodePublishVolumeEnricher = saved })

	_, csiReq, err := handler.GenerateNodePublishVolumeRequest(ctx, v1alpha1.CSIMountConfig{
		PvName:     "pv-enricher-test",
		MountPath:  "/mnt/data",
		Attributes: map[string]string{"credentialProviderName": "my-cred-provider"},
	})
	require.NoError(t, err)
	require.NotNil(t, csiReq)
	// Verify the hook was called and enriched VolumeAttributes correctly.
	assert.Equal(t, "my-cred-provider", capturedAttrs["sandboxCredentialProviderName"])
	assert.Equal(t, "agent-identity", capturedAttrs["authType"])
}

func TestGenerateNodePublishVolumeRequest_NodePublishVolumeEnricher_KmsKeyId(t *testing.T) {
	ctx := context.Background()
	initObjs := []client.Object{
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-enricher-kms-test"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver: "nas-driver",
						VolumeAttributes: map[string]string{
							"authType": "agent-identity",
						},
					},
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, initObjs...)
	require.NoError(t, err)

	registry := &mockStorageProviderRegistry{
		supportedDrivers: map[string]bool{"nas-driver": true},
		providers:        map[string]storages.VolumeMountProvider{"nas-driver": &mockVolumeMountProvider{}},
	}
	handler := NewCSIMountHandler(c.GetClient(), c.GetAPIReader(), registry, utils.DefaultSandboxDeployNamespace)

	// Save and restore the package-level hook
	saved := NodePublishVolumeEnricher
	var capturedAttrs map[string]string
	NodePublishVolumeEnricher = func(_ context.Context, req v1alpha1.CSIMountConfig, volumeAttributes map[string]string) {
		// Simulate internal implementation injecting kmsKeyId and encrypted attributes
		if credName := req.Attributes["credentialProviderName"]; credName != "" {
			volumeAttributes["sandboxCredentialProviderName"] = credName
		}
		if kmsKeyId := req.Attributes["kmsKeyId"]; kmsKeyId != "" {
			volumeAttributes["kmsKeyId"] = kmsKeyId
			volumeAttributes["encrypted"] = "kms"
		}
		capturedAttrs = volumeAttributes
	}
	t.Cleanup(func() { NodePublishVolumeEnricher = saved })

	_, csiReq, err := handler.GenerateNodePublishVolumeRequest(ctx, v1alpha1.CSIMountConfig{
		PvName:    "pv-enricher-kms-test",
		MountPath: "/mnt/data",
		Attributes: map[string]string{
			"credentialProviderName": "oss-rw",
			"kmsKeyId":               "cmk-12345",
		},
	})
	require.NoError(t, err)
	require.NotNil(t, csiReq)
	// Verify the hook was called and enriched VolumeAttributes correctly.
	assert.Equal(t, "oss-rw", capturedAttrs["sandboxCredentialProviderName"])
	assert.Equal(t, "cmk-12345", capturedAttrs["kmsKeyId"])
	assert.Equal(t, "kms", capturedAttrs["encrypted"])
	assert.Equal(t, "agent-identity", capturedAttrs["authType"])
}

func TestGenerateNodePublishVolumeRequest_NodePublishVolumeEnricher_AgenticBucket(t *testing.T) {
	ctx := context.Background()
	initObjs := []client.Object{
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-enricher-agentic-test"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver: "nas-driver",
						VolumeAttributes: map[string]string{
							"authType":      "agent-identity",
							"agenticBucket": "my-agentic-xxx-ab-apsr",
						},
					},
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, initObjs...)
	require.NoError(t, err)

	registry := &mockStorageProviderRegistry{
		supportedDrivers: map[string]bool{"nas-driver": true},
		providers:        map[string]storages.VolumeMountProvider{"nas-driver": &mockVolumeMountProvider{}},
	}
	handler := NewCSIMountHandler(c.GetClient(), c.GetAPIReader(), registry, utils.DefaultSandboxDeployNamespace)

	saved := NodePublishVolumeEnricher
	var capturedAttrs map[string]string
	NodePublishVolumeEnricher = func(_ context.Context, req v1alpha1.CSIMountConfig, volumeAttributes map[string]string) {
		if bucketSpace := req.Attributes["bucketSpace"]; bucketSpace != "" {
			volumeAttributes["bucketSpace"] = bucketSpace
		} else if bucketSpacePrefix := req.Attributes["bucketSpacePrefix"]; bucketSpacePrefix != "" {
			volumeAttributes["bucketSpacePrefix"] = bucketSpacePrefix
		}
		if region := req.Attributes["region"]; region != "" {
			volumeAttributes["region"] = region
		}
		capturedAttrs = volumeAttributes
	}
	t.Cleanup(func() { NodePublishVolumeEnricher = saved })

	_, csiReq, err := handler.GenerateNodePublishVolumeRequest(ctx, v1alpha1.CSIMountConfig{
		PvName:    "pv-enricher-agentic-test",
		MountPath: "/mnt/data",
		Attributes: map[string]string{
			"bucketSpacePrefix": "sandbox-a",
			"region":            "cn-hangzhou",
		},
	})
	require.NoError(t, err)
	require.NotNil(t, csiReq)
	assert.Equal(t, "sandbox-a", capturedAttrs["bucketSpacePrefix"])
	assert.Equal(t, "cn-hangzhou", capturedAttrs["region"])
	assert.Equal(t, "agent-identity", capturedAttrs["authType"])
	assert.Equal(t, "my-agentic-xxx-ab-apsr", capturedAttrs["agenticBucket"])
}

func TestMergeAndValidatePaths(t *testing.T) {
	tests := []struct {
		name                   string
		basePath               string
		subPath                string
		expectedMergedPath     string
		expectError            bool
		expectedErrorSubstring string
	}{
		{
			name:                   "empty base path should fail",
			basePath:               "",
			subPath:                "subdir",
			expectError:            true,
			expectedErrorSubstring: "base path cannot be empty",
		},
		{
			name:                   "relative base path should fail",
			basePath:               "share",
			subPath:                "subdir",
			expectError:            true,
			expectedErrorSubstring: "base path must be an absolute path starting with /",
		},
		{
			name:                   "empty sub path should fail",
			basePath:               "/share",
			subPath:                "",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be empty",
		},
		{
			name:                   "sub path with dot only should fail",
			basePath:               "/share",
			subPath:                ".",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be . or ..",
		},
		{
			name:                   "sub path with double dots only should fail",
			basePath:               "/share",
			subPath:                "..",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be . or ..",
		},
		{
			name:                   "sub path traversing to parent should fail",
			basePath:               "/share",
			subPath:                "../etc/passwd",
			expectError:            true,
			expectedErrorSubstring: "sub path must not traverse to parent directory",
		},
		{
			name:                   "sub path with deep parent traversal should fail",
			basePath:               "/share",
			subPath:                "subdir/../../etc/passwd",
			expectError:            true,
			expectedErrorSubstring: "sub path must not traverse to parent directory",
		},
		{
			name:                   "sub path with null byte should fail",
			basePath:               "/share",
			subPath:                "subdir\x00file",
			expectError:            true,
			expectedErrorSubstring: "sub path contains null byte",
		},
		{
			name:               "simple valid sub path with /share",
			basePath:           "/share",
			subPath:            "subdir",
			expectedMergedPath: "/share/subdir",
			expectError:        false,
		},
		{
			name:               "simple valid sub path with /share/",
			basePath:           "/share/",
			subPath:            "subdir",
			expectedMergedPath: "/share/subdir",
			expectError:        false,
		},
		{
			name:               "valid sub path with leading slash",
			basePath:           "/share",
			subPath:            "/subdir",
			expectedMergedPath: "/share/subdir",
			expectError:        false,
		},
		{
			name:               "valid sub path with multiple leading slashes",
			basePath:           "/share",
			subPath:            "//subdir",
			expectedMergedPath: "/share/subdir",
			expectError:        false,
		},
		{
			name:               "valid nested sub path",
			basePath:           "/share",
			subPath:            "subdir/nested/deep",
			expectedMergedPath: "/share/subdir/nested/deep",
			expectError:        false,
		},
		{
			name:               "valid sub path with mixed slashes",
			basePath:           "/share/",
			subPath:            "/subdir/nested/",
			expectedMergedPath: "/share/subdir/nested",
			expectError:        false,
		},
		{
			name:               "sub path staying within base after clean",
			basePath:           "/share/data",
			subPath:            "user/./files/../docs",
			expectedMergedPath: "/share/data/user/docs",
			expectError:        false,
		},
		{
			name:               "complex valid path normalization",
			basePath:           "/share/",
			subPath:            "a/b/c/./d/../e",
			expectedMergedPath: "/share/a/b/c/e",
			expectError:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mergedPath, err := mergeAndValidatePaths(tt.basePath, tt.subPath)

			if tt.expectError {
				assert.Error(t, err)
				if tt.expectedErrorSubstring != "" {
					assert.Contains(t, err.Error(), tt.expectedErrorSubstring)
				}
				assert.Empty(t, mergedPath)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedMergedPath, mergedPath)
			}
		})
	}
}

func TestValidateRelativePath(t *testing.T) {
	tests := []struct {
		name                   string
		subPath                string
		expectedValidatedPath  string
		expectError            bool
		expectedErrorSubstring string
	}{
		{
			name:                   "empty path should fail",
			subPath:                "",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be empty",
		},
		{
			name:                   "dot only should fail",
			subPath:                ".",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be . or ..",
		},
		{
			name:                   "double dots only should fail",
			subPath:                "..",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be . or ..",
		},
		{
			name:                   "parent traversal should fail",
			subPath:                "../etc/passwd",
			expectError:            true,
			expectedErrorSubstring: "sub path must not traverse to parent directory",
		},
		{
			name:                   "hidden parent traversal should fail",
			subPath:                "subdir/../../etc/passwd",
			expectError:            true,
			expectedErrorSubstring: "sub path must not traverse to parent directory",
		},
		{
			name:                   "multiple parent traversal should fail",
			subPath:                "../../../etc/passwd",
			expectError:            true,
			expectedErrorSubstring: "sub path must not traverse to parent directory",
		},
		{
			name:                   "null byte injection should fail",
			subPath:                "valid/path\x00injected",
			expectError:            true,
			expectedErrorSubstring: "sub path contains null byte",
		},
		{
			name:                   "single slash should become empty and fail",
			subPath:                "/",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be . or ..",
		},
		{
			name:                   "multiple slashes should become empty and fail",
			subPath:                "///",
			expectError:            true,
			expectedErrorSubstring: "sub path cannot be . or ..",
		},
		{
			name:                  "simple relative path without slashes",
			subPath:               "data",
			expectedValidatedPath: "data",
			expectError:           false,
		},
		{
			name:                  "path with leading slash",
			subPath:               "/data",
			expectedValidatedPath: "data",
			expectError:           false,
		},
		{
			name:                  "path with multiple leading slashes",
			subPath:               "//data",
			expectedValidatedPath: "data",
			expectError:           false,
		},
		{
			name:                  "path with trailing slash",
			subPath:               "data/",
			expectedValidatedPath: "data",
			expectError:           false,
		},
		{
			name:                  "nested relative path",
			subPath:               "subdir/nested/path",
			expectedValidatedPath: "subdir/nested/path",
			expectError:           false,
		},
		{
			name:                  "path with current dir reference in middle",
			subPath:               "a/./b",
			expectedValidatedPath: "a/b",
			expectError:           false,
		},
		{
			name:                  "path with safe parent reference",
			subPath:               "a/b/../c",
			expectedValidatedPath: "a/c",
			expectError:           false,
		},
		{
			name:                  "complex path normalization",
			subPath:               "a/b/c/./d/../e/f",
			expectedValidatedPath: "a/b/c/e/f",
			expectError:           false,
		},
		{
			name:                  "path staying at same level",
			subPath:               "a/b/c/../../d",
			expectedValidatedPath: "a/d",
			expectError:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validatedPath, err := validateRelativePath(tt.subPath)

			if tt.expectError {
				assert.Error(t, err)
				if tt.expectedErrorSubstring != "" {
					assert.Contains(t, err.Error(), tt.expectedErrorSubstring)
				}
				assert.Empty(t, validatedPath)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedValidatedPath, validatedPath)
			}
		})
	}
}

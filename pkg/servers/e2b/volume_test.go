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

package e2b

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCreateVolume(t *testing.T) {
	controller, fc, teardown := setupWithInfraCache(t, nil, false, func(p cache.Provider) cache.Provider {
		// Simulate immediate binding without a running volume provisioner.
		bindingClient := interceptor.NewClient(p.GetClient().(ctrlclient.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
				if pvc, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					pvc.Spec.VolumeName = "pv-" + pvc.Name
					pvc.Status.Phase = corev1.ClaimBound
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		return &listFailingCacheProvider{Provider: p, client: bindingClient}
	})
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	// Create StorageClass for validation tests
	immediateBinding := storagev1.VolumeBindingImmediate
	sc := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "standard",
		},
		Provisioner:       "kubernetes.io/no-provisioner",
		VolumeBindingMode: &immediateBinding,
	}
	err := fc.Create(context.Background(), sc)
	require.NoError(t, err)

	const exactSize = "1073741824.5"
	tests := []struct {
		name        string
		setupReq    func(t *testing.T) *http.Request
		verify      func(t *testing.T, body *models.Volume)
		expectError string
		errorCode   int
	}{
		{
			name: "fractional size rounds up to whole bytes",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{Name: "precise-size"}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				req.Header.Set(models.ExtensionHeaderVolumeSize, exactSize)
				return req
			},
			verify: func(t *testing.T, body *models.Volume) {
				assert.Equal(t, "pv-precise-size", body.VolumeID)
				assert.Equal(t, "precise-size", body.Name)
				var pvc corev1.PersistentVolumeClaim
				require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: "sandbox-system", Name: body.Name}, &pvc))
				assert.True(t, pvc.Spec.Resources.Requests.Storage().Equal(resource.MustParse("1073741825")))
				assert.Equal(t, &sc.Name, pvc.Spec.StorageClassName)
				assert.Equal(t, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, pvc.Spec.AccessModes)
				assert.Empty(t, pvc.Annotations[v1alpha1.AnnotationOwner])
			},
		},
		{
			name: "user not authenticated",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "test-volume",
				}, nil, nil)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "User is empty",
			errorCode:   http.StatusUnauthorized,
		},
		{
			name: "invalid request body",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, "invalid-json-body", nil, user)
			},
			expectError: "invalid request body",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "invalid storage size",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "test-volume-bad-size",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "invalid storage size",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "empty name fails DNS-1123 validation",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "invalid volume name",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "storage class is required",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "test-volume-missing-sc",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "storage class is required",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "access mode is required",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "test-volume-missing-am",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				return req
			},
			expectError: "access mode is required",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "invalid access mode",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "test-volume-bad-access",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "InvalidMode")
				return req
			},
			expectError: "unsupported access mode",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "storage class not found",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "test-volume-bad-sc",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "non-existent")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "storage class \"non-existent\" not found",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "invalid volume name with uppercase",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "Test-Volume-UPPERCASE",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "invalid volume name",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "invalid volume name with special characters",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "test@volume#name",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "invalid volume name",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "same-name bound team volume is returned idempotently",
			setupReq: func(t *testing.T) *http.Request {
				storageClass := "standard"
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-volume-existing", Namespace: "sandbox-system",
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeName:       "pv-test-volume-existing",
						AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						StorageClassName: &storageClass,
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
				}))
				req := NewRequest(t, nil, models.NewVolumeRequest{Name: "test-volume-existing"}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
		},
		{
			name: "same-name volume with different size is rejected with conflict",
			setupReq: func(t *testing.T) *http.Request {
				storageClass := "standard"
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-volume-mismatch", Namespace: "sandbox-system",
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						VolumeName:       "pv-test-volume-mismatch",
						StorageClassName: &storageClass,
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")},
						},
					},
					Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
				}))
				req := NewRequest(t, nil, models.NewVolumeRequest{Name: "test-volume-mismatch"}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "different size, storage class, or access mode",
			errorCode:   http.StatusConflict,
		},
		{
			name: "same-name controller-owned claim is rejected with conflict",
			setupReq: func(t *testing.T) *http.Request {
				isController := true
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-volume-controlled", Namespace: "sandbox-system",
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion: "agents.kruise.io/v1alpha1",
							Kind:       "Sandbox",
							Name:       "sbx",
							UID:        "sbx-uid",
							Controller: &isController,
						}},
					},
					Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-test-volume-controlled"},
					Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
				}))
				req := NewRequest(t, nil, models.NewVolumeRequest{Name: "test-volume-controlled"}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "controller-owned claim",
			errorCode:   http.StatusConflict,
		},
		{
			name: "invalid volume name too long",
			setupReq: func(t *testing.T) *http.Request {
				req := NewRequest(t, nil, models.NewVolumeRequest{
					Name: "this-name-is-way-too-long-for-a-dns1123-subdomain-because-it-exceeds-sixty-three-characters-limit",
				}, nil, user)
				req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, "standard")
				req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
				return req
			},
			expectError: "invalid volume name",
			errorCode:   http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.setupReq(t)
			resp, apiErr := controller.CreateVolume(req)

			if tt.expectError != "" {
				require.NotNil(t, apiErr, "expected error but got nil")
				if tt.errorCode != 0 {
					assert.Equal(t, tt.errorCode, apiErr.Code)
				}
				if tt.errorCode == http.StatusNotFound {
					assert.Equal(t, tt.expectError, apiErr.Message)
				} else {
					assert.Contains(t, apiErr.Message, tt.expectError)
				}
			} else {
				require.Nil(t, apiErr, "unexpected error: %v", apiErr)
				require.NotNil(t, resp.Body, "response body should not be nil")
				assert.Equal(t, http.StatusCreated, resp.Code)
				assert.Equal(t, "pv-"+resp.Body.Name, resp.Body.VolumeID)
				if tt.verify != nil {
					tt.verify(t, resp.Body)
				}
			}
		})
	}
}

func TestCreateVolumeStorageClassBackendFailure(t *testing.T) {
	controller, _, teardown := setupWithInfraCache(t, nil, false, func(p cache.Provider) cache.Provider {
		failingClient := interceptor.NewClient(p.GetClient().(ctrlclient.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
				if _, ok := obj.(*storagev1.StorageClass); ok {
					return apierrors.NewInternalError(fmt.Errorf("injected storage class get failure"))
				}
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
				if _, ok := list.(*storagev1.StorageClassList); ok {
					return apierrors.NewInternalError(fmt.Errorf("injected storage class list failure"))
				}
				return c.List(ctx, list, opts...)
			},
		})
		return &listFailingCacheProvider{Provider: p, client: failingClient}
	})
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	for _, tt := range []struct {
		name         string
		storageClass string
	}{
		{name: "explicit class get failure", storageClass: "standard"},
		{name: "default class list failure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := NewRequest(t, nil, models.NewVolumeRequest{Name: "test-volume-sc-backend"}, nil, user)
			req.Header.Set(models.ExtensionHeaderVolumeSize, "1Gi")
			req.Header.Set(models.ExtensionHeaderVolumeAccessMode, "ReadWriteOnce")
			if tt.storageClass != "" {
				req.Header.Set(models.ExtensionHeaderVolumeStorageClass, tt.storageClass)
			}
			_, apiErr := controller.CreateVolume(req)
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
			assert.Equal(t, "Failed to resolve storage class", apiErr.Message)
		})
	}
}

// TestCreateVolumeRouteRestriction exercises volume creation through the real
// router: the removed /volumes/connect paths must not fall through to
// CreateVolume (the GET/DELETE volumeID wildcards answer 405), while the
// collection paths (native and customized, with and without trailing slash)
// must still reach it.
func TestCreateVolumeRouteRestriction(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	fc := getTestCRClient(controller)

	// A default StorageClass supplying size and access mode makes the legacy
	// name-only body valid, so a routing leak would create a PVC.
	immediateBinding := storagev1.VolumeBindingImmediate
	sc := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default-sc",
			Annotations: map[string]string{
				v1alpha1.E2BPrefix + "default-storage-class":      "true",
				v1alpha1.E2BPrefix + "default-volume-size":        "1Gi",
				v1alpha1.E2BPrefix + "default-volume-access-mode": "ReadWriteOnce",
			},
		},
		Provisioner:       "kubernetes.io/no-provisioner",
		VolumeBindingMode: &immediateBinding,
	}
	require.NoError(t, fc.Create(t.Context(), sc))

	volumeController := &Controller{
		mux:             http.NewServeMux(),
		keys:            controller.keys,
		manager:         controller.manager,
		mgrOpts:         controller.mgrOpts,
		enableVolumeAPI: true,
	}
	volumeController.registerRoutes()

	for _, path := range []string{"/volumes/connect", adapters.CustomPrefix + "/api/volumes/connect"} {
		t.Run("rejected "+path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"name":"legacy-connect"}`))
			req.Header.Set(models.HeaderApiKey, InitKey)
			rec := httptest.NewRecorder()
			volumeController.mux.ServeHTTP(rec, req)
			require.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
			pvcList := &corev1.PersistentVolumeClaimList{}
			require.NoError(t, fc.List(t.Context(), pvcList))
			assert.Empty(t, pvcList.Items, "rejected request must not create a PVC")
		})
	}

	for i, path := range []string{"/volumes", "/volumes/", adapters.CustomPrefix + "/api/volumes", adapters.CustomPrefix + "/api/volumes/"} {
		t.Run("allowed "+path, func(t *testing.T) {
			name := fmt.Sprintf("route-positive-%d", i)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"name":%q}`, name)))
			req.Header.Set(models.HeaderApiKey, InitKey)
			req.Header.Set(models.ExtensionHeaderVolumeWaitSuccessSeconds, "1")
			rec := httptest.NewRecorder()
			volumeController.mux.ServeHTTP(rec, req)
			// The test cache never binds the PVC, so creation fails waiting
			// for binding — proof the request reached CreateVolume.
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "was not bound within 1s")
			pvc := &corev1.PersistentVolumeClaim{}
			require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: "sandbox-system", Name: name}, pvc))
		})
	}
}

func TestListVolumes(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	tests := []struct {
		name        string
		setupReq    func(t *testing.T) *http.Request
		expectError string
		errorCode   int
	}{
		{
			name: "success with no volumes",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, nil, user)
			},
			expectError: "",
		},
		{
			name: "user not authenticated",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, nil, nil)
			},
			expectError: "User is empty",
			errorCode:   http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.setupReq(t)
			resp, apiErr := controller.ListVolumes(req)

			if tt.expectError != "" {
				require.NotNil(t, apiErr, "expected error but got nil")
				if tt.errorCode != 0 {
					assert.Equal(t, tt.errorCode, apiErr.Code)
				}
				if tt.errorCode == http.StatusNotFound {
					assert.Equal(t, tt.expectError, apiErr.Message)
				} else {
					assert.Contains(t, apiErr.Message, tt.expectError)
				}
			} else {
				require.Nil(t, apiErr, "unexpected error: %v", apiErr)
				assert.NotNil(t, resp.Body, "response body should not be nil")
			}
		})
	}
}

func TestGetVolume(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	fc := getTestCRClient(controller)
	pvcGetBound := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-get-bound",
			Namespace: "sandbox-system",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-get-bound",
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	require.NoError(t, fc.Create(t.Context(), pvcGetBound))
	// A foreign owner annotation must not hide a volume in the caller's team
	// namespace; ownership is the team (namespace), not the individual key.
	pvcGetAnnotated := pvcGetBound.DeepCopy()
	pvcGetAnnotated.Name = "pvc-get-annotated"
	pvcGetAnnotated.ResourceVersion = ""
	pvcGetAnnotated.Annotations = map[string]string{v1alpha1.AnnotationOwner: "other-user"}
	pvcGetAnnotated.Spec.VolumeName = "pv-get-annotated"
	require.NoError(t, fc.Create(t.Context(), pvcGetAnnotated))
	// A volume in another team namespace is not accessible to this caller.
	pvcGetOtherNS := pvcGetBound.DeepCopy()
	pvcGetOtherNS.Name = "pvc-get-other-ns"
	pvcGetOtherNS.Namespace = "other-team"
	pvcGetOtherNS.ResourceVersion = ""
	pvcGetOtherNS.Spec.VolumeName = "pv-get-other-ns"
	require.NoError(t, fc.Create(t.Context(), pvcGetOtherNS))
	pvGetBound := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-get-bound"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-get-bound"},
		},
	}
	pvGetNoClaim := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-get-no-claim"},
	}
	pvGetOtherNS := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-get-other-ns"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "other-team", Name: "pvc-get-other-ns"},
		},
	}
	for _, pv := range []*corev1.PersistentVolume{pvGetBound, pvGetNoClaim, pvGetOtherNS} {
		require.NoError(t, fc.Create(t.Context(), pv))
	}

	tests := []struct {
		name         string
		setupReq     func(t *testing.T) *http.Request
		expectError  string
		errorCode    int
		wantName     string
		wantVolumeID string
	}{
		{
			name: "user not authenticated",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "some-id",
				}, nil)
			},
			expectError: "User is empty",
			errorCode:   http.StatusUnauthorized,
		},
		{
			name: "volumeID is empty",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "",
				}, user)
			},
			expectError: "volumeID is required",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "volume not found",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "non-existent-pv",
				}, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "volume in another team namespace is hidden",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{"volumeID": "pv-get-other-ns"}, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "foreign owner annotation is ignored within the team namespace",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{"volumeID": "pv-get-annotated"}, user)
			},
			wantName:     "pvc-get-annotated",
			wantVolumeID: "pv-get-annotated",
		},
		{
			name: "bound PVC returns its name",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "pv-get-bound",
				}, user)
			},
			wantName:     "pvc-get-bound",
			wantVolumeID: "pv-get-bound",
		},
		{
			name: "PV without bound PVC is not a volume",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "pv-get-no-claim",
				}, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.setupReq(t)
			resp, apiErr := controller.GetVolume(req)

			if tt.expectError != "" {
				require.NotNil(t, apiErr, "expected error but got nil")
				if tt.errorCode != 0 {
					assert.Equal(t, tt.errorCode, apiErr.Code)
				}
				if tt.errorCode == http.StatusNotFound {
					assert.Equal(t, tt.expectError, apiErr.Message)
				} else {
					assert.Contains(t, apiErr.Message, tt.expectError)
				}
			} else {
				require.Nil(t, apiErr, "unexpected error: %v", apiErr)
				require.NotNil(t, resp.Body, "response body should not be nil")
				assert.Equal(t, tt.wantName, resp.Body.Name)
				assert.Equal(t, tt.wantVolumeID, resp.Body.VolumeID)
			}
		})
	}
}

func TestDeleteVolume(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	tests := []struct {
		name        string
		setupReq    func(t *testing.T) *http.Request
		expectError string
		errorCode   int
	}{
		{
			name: "user not authenticated",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "some-id",
				}, nil)
			},
			expectError: "User is empty",
			errorCode:   http.StatusUnauthorized,
		},
		{
			name: "volumeID is empty",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "",
				}, user)
			},
			expectError: "volumeID is required",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "volume not found",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "non-existent-pv",
				}, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "volume in another team namespace answers like missing",
			setupReq: func(t *testing.T) *http.Request {
				fc := getTestCRClient(controller)
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc-del-other-ns",
						Namespace: "other-team",
					},
					Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-del-other-ns"},
					Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
				}))
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: "pv-del-other-ns"},
					Spec: corev1.PersistentVolumeSpec{
						ClaimRef: &corev1.ObjectReference{Namespace: "other-team", Name: "pvc-del-other-ns"},
					},
				}))
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "pv-del-other-ns",
				}, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "bound team volume can be deleted",
			setupReq: func(t *testing.T) *http.Request {
				fc := getTestCRClient(controller)
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pvc-del-unowned",
						Namespace: "sandbox-system",
					},
					Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-del-unowned"},
					Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
				}))
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "pv-del-unowned",
				}, user)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.setupReq(t)
			resp, apiErr := controller.DeleteVolume(req)

			if tt.expectError != "" {
				require.NotNil(t, apiErr, "expected error but got nil")
				if tt.errorCode != 0 {
					assert.Equal(t, tt.errorCode, apiErr.Code)
				}
				if tt.errorCode == http.StatusNotFound {
					assert.Equal(t, tt.expectError, apiErr.Message)
				} else {
					assert.Contains(t, apiErr.Message, tt.expectError)
				}
			} else {
				require.Nil(t, apiErr, "unexpected error: %v", apiErr)
				assert.Equal(t, http.StatusNoContent, resp.Code)
			}
		})
	}
}

// A bound standalone PVC in the caller's team namespace resolves by name at
// sandbox creation regardless of any owner annotation: volumes belong to the
// team (namespace), not an individual API key.
func TestMergeVolumeMountsTeamVolume(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	fc := getTestCRClient(controller)
	pvcTeam := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-merge-team",
			Namespace: "sandbox-system",
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-merge-team"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	require.NoError(t, fc.Create(t.Context(), pvcTeam))

	request := &models.NewSandboxRequest{
		VolumeMounts: []models.VolumeMount{{Name: "pvc-merge-team", Path: "/data"}},
	}
	apiErr := controller.mergeVolumeMounts(t.Context(), request, user)
	require.Nil(t, apiErr)
	assert.Equal(t, []models.CSIMountConfig{
		{PvName: "pv-merge-team", MountPath: "/data"},
	}, request.Extensions.CSIMount.MountConfigs)
}

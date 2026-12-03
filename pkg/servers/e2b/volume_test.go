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
	"net/http"
	"testing"
	"time"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCreateVolume(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	// Create StorageClass for validation tests
	fc := getTestCRClient(controller)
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

	tests := []struct {
		name        string
		setupReq    func(t *testing.T) *http.Request
		expectError string
		errorCode   int
	}{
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
				assert.Contains(t, apiErr.Message, tt.expectError)
			} else {
				require.Nil(t, apiErr, "unexpected error: %v", apiErr)
				require.NotNil(t, resp.Body, "response body should not be nil")
				assert.NotEmpty(t, resp.Body.VolumeID, "VolumeID should not be empty")
				assert.NotEmpty(t, resp.Body.Name, "Name should not be empty")
				assert.Equal(t, http.StatusCreated, resp.Code)
			}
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
				assert.Contains(t, apiErr.Message, tt.expectError)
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
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: user.ID.String(),
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-get-bound",
		},
	}
	require.NoError(t, fc.Create(t.Context(), pvcGetBound))
	pvGetBound := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-get-bound"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-get-bound"},
		},
	}
	pvGetNoClaim := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-get-no-claim"},
	}
	pvGetStaleClaim := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-get-stale-claim"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-gone"},
		},
	}
	// A same-named PVC recreated after the original was deleted is the current
	// binder of the PV and resolves through the volume-name index.
	pvcGetRecreated := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-get-recreated",
			Namespace: "sandbox-system",
			UID:       "uid-new",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: user.ID.String(),
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-get-recreated-uid"},
	}
	require.NoError(t, fc.Create(t.Context(), pvcGetRecreated))
	pvGetRecreated := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-get-recreated-uid"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-get-recreated", UID: "uid-old"},
		},
	}
	for _, pv := range []*corev1.PersistentVolume{pvGetBound, pvGetNoClaim, pvGetStaleClaim, pvGetRecreated} {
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
		{
			name: "PV whose claimed PVC is gone is not a volume",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "pv-get-stale-claim",
				}, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "recreated PVC bound to the same PV resolves as the current binder",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"volumeID": "pv-get-recreated-uid",
				}, user)
			},
			wantName:     "pvc-get-recreated",
			wantVolumeID: "pv-get-recreated-uid",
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
				assert.Contains(t, apiErr.Message, tt.expectError)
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
				assert.Contains(t, apiErr.Message, tt.expectError)
			} else {
				require.Nil(t, apiErr, "unexpected error: %v", apiErr)
				assert.Equal(t, http.StatusNoContent, resp.Code)
			}
		})
	}
}

func TestConnectVolume(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	fc := getTestCRClient(controller)
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pv-connect-existing",
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/data"},
			},
		},
	}
	require.NoError(t, fc.Create(context.Background(), pv))

	pvcConnectBound := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-connect-bound",
			Namespace: "sandbox-system",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: user.ID.String(),
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-connect-bound",
		},
	}
	require.NoError(t, fc.Create(context.Background(), pvcConnectBound))
	pvConnectBound := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-connect-bound"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-connect-bound"},
		},
	}
	require.NoError(t, fc.Create(context.Background(), pvConnectBound))

	pvcConnectForeign := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-connect-foreign",
			Namespace: "sandbox-system",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: "other-user",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-connect-foreign",
		},
	}
	require.NoError(t, fc.Create(context.Background(), pvcConnectForeign))
	pvConnectForeign := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-connect-foreign"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-connect-foreign"},
		},
	}
	require.NoError(t, fc.Create(context.Background(), pvConnectForeign))

	// A same-named PVC recreated after the original was deleted is the current
	// binder of the PV and resolves through the volume-name index.
	pvcConnectRecreated := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-connect-recreated",
			Namespace: "sandbox-system",
			UID:       "uid-new",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: user.ID.String(),
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-connect-recreated-uid"},
	}
	require.NoError(t, fc.Create(context.Background(), pvcConnectRecreated))
	pvConnectRecreated := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-connect-recreated-uid"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-connect-recreated", UID: "uid-old"},
		},
	}
	require.NoError(t, fc.Create(context.Background(), pvConnectRecreated))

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
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "pv-connect-existing",
				}, nil, nil)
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
			name: "empty name",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "",
				}, nil, user)
			},
			expectError: "invalid volume name",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "invalid name",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "Invalid_PV_Name",
				}, nil, user)
			},
			expectError: "invalid volume name",
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "volume not found",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "non-existent-pv",
				}, nil, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "PV without bound PVC is not a volume",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "pv-connect-existing",
				}, nil, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "success returns bound PVC name and PV volume ID",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "pv-connect-bound",
				}, nil, user)
			},
			wantName:     "pvc-connect-bound",
			wantVolumeID: "pv-connect-bound",
		},
		{
			name: "foreign-owned volume is indistinguishable from missing",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "pv-connect-foreign",
				}, nil, user)
			},
			expectError: "Volume not found",
			errorCode:   http.StatusNotFound,
		},
		{
			name: "recreated PVC bound to the same PV resolves as the current binder",
			setupReq: func(t *testing.T) *http.Request {
				return NewRequest(t, nil, models.ConnectVolumeRequest{
					Name: "pv-connect-recreated-uid",
				}, nil, user)
			},
			wantName:     "pvc-connect-recreated",
			wantVolumeID: "pv-connect-recreated-uid",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.setupReq(t)
			resp, apiErr := controller.ConnectVolume(req)

			if tt.expectError != "" {
				require.NotNil(t, apiErr, "expected error but got nil")
				if tt.errorCode != 0 {
					assert.Equal(t, tt.errorCode, apiErr.Code)
				}
				assert.Contains(t, apiErr.Message, tt.expectError)
			} else {
				require.Nil(t, apiErr, "unexpected error: %v", apiErr)
				require.NotNil(t, resp.Body, "response body should not be nil")
				assert.Equal(t, http.StatusOK, resp.Code)
				assert.Equal(t, tt.wantVolumeID, resp.Body.VolumeID)
				assert.Equal(t, tt.wantName, resp.Body.Name)
			}
		})
	}
}

// An unowned PVC passes connect (unowned volumes are accessible to any
// authenticated caller), but its name is not resolvable at sandbox creation:
// the owner-indexed volume list excludes unowned PVCs. The connect-returned
// name is therefore only usable for API-created volumes owned by the caller.
func TestConnectVolumeUnownedCreateFlow(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	fc := getTestCRClient(controller)
	pvcUnowned := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-connect-unowned",
			Namespace: "sandbox-system",
		},
		Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-connect-unowned"},
	}
	require.NoError(t, fc.Create(t.Context(), pvcUnowned))
	pvUnowned := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-connect-unowned"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-connect-unowned"},
		},
	}
	require.NoError(t, fc.Create(t.Context(), pvUnowned))

	resp, apiErr := controller.ConnectVolume(NewRequest(t, nil, models.ConnectVolumeRequest{
		Name: "pv-connect-unowned",
	}, nil, user))
	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusOK, resp.Code)
	require.NotNil(t, resp.Body)
	assert.Equal(t, "pvc-connect-unowned", resp.Body.Name)

	request := &models.NewSandboxRequest{
		VolumeMounts: []models.VolumeMount{{Name: resp.Body.Name, Path: "/data"}},
	}
	apiErr = controller.mergeVolumeMounts(t.Context(), request, user)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	assert.Contains(t, apiErr.Message, `volume "pvc-connect-unowned" not found`)
}

func TestValidateVolumeRequest_DefaultWaitBoundSeconds(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	// Create StorageClass for validation tests
	fc := getTestCRClient(controller)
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

	tests := []struct {
		name                 string
		waitBoundSeconds     int
		expectedWaitBoundSec int
	}{
		{
			name:                 "zero WaitBoundSeconds gets default",
			waitBoundSeconds:     0,
			expectedWaitBoundSec: 60,
		},
		{
			name:                 "negative WaitBoundSeconds gets default",
			waitBoundSeconds:     -5,
			expectedWaitBoundSec: 60,
		},
		{
			name:                 "positive WaitBoundSeconds remains unchanged",
			waitBoundSeconds:     30,
			expectedWaitBoundSec: 30,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := models.NewVolumeRequest{
				Name: "test-volume",
			}
			request.Extensions.StorageSize = resource.MustParse("1Gi")
			request.Extensions.StorageClass = "standard"
			request.Extensions.AccessMode = "ReadWriteOnce"
			request.Extensions.WaitBoundSeconds = time.Duration(tt.waitBoundSeconds) * time.Second

			err := controller.validateVolumeRequest(context.Background(), &request)
			require.NoError(t, err)
			assert.Equal(t, time.Duration(tt.expectedWaitBoundSec)*time.Second, request.Extensions.WaitBoundSeconds)
		})
	}
}

func TestValidateVolumeRequest_DefaultStorageClass(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	fc := getTestCRClient(controller)
	immediate := storagev1.VolumeBindingImmediate
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	newClass := func(name string, mode *storagev1.VolumeBindingMode, isDefault bool, created time.Time) *storagev1.StorageClass {
		annotations := map[string]string{}
		if isDefault {
			annotations[models.AnnotationDefaultStorageClass] = "true"
		}
		return &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Annotations:       annotations,
				CreationTimestamp: metav1.NewTime(created),
			},
			Provisioner:       "kubernetes.io/no-provisioner",
			VolumeBindingMode: mode,
		}
	}

	tests := []struct {
		name         string
		classes      []*storagev1.StorageClass
		inputClass   string
		wantResolved string
		expectError  string
	}{
		{
			name:         "empty class resolves the only default",
			classes:      []*storagev1.StorageClass{newClass("default-sc", &immediate, true, time.Now())},
			wantResolved: "default-sc",
		},
		{
			name:        "empty class without default fails",
			classes:     []*storagev1.StorageClass{newClass("plain-sc", &immediate, false, time.Now())},
			expectError: "storage class is required",
		},
		{
			name: "kubernetes default annotation alone is not a default",
			classes: []*storagev1.StorageClass{func() *storagev1.StorageClass {
				class := newClass("k8s-default", &immediate, false, time.Now())
				class.Annotations["storageclass.kubernetes.io/is-default-class"] = "true"
				return class
			}()},
			expectError: "storage class is required",
		},
		{
			name:        "empty class with WFFC default fails",
			classes:     []*storagev1.StorageClass{newClass("wffc-default", &wffc, true, time.Now())},
			expectError: "WaitForFirstConsumer",
		},
		{
			name: "multiple defaults pick the most recent",
			classes: []*storagev1.StorageClass{
				newClass("older-default", &immediate, true, time.Now().Add(-time.Hour)),
				newClass("newer-default", &immediate, true, time.Now()),
			},
			wantResolved: "newer-default",
		},
		{
			name: "explicit class ignores the default",
			classes: []*storagev1.StorageClass{
				newClass("wffc-default", &wffc, true, time.Now()),
				newClass("explicit-sc", &immediate, false, time.Now()),
			},
			inputClass:   "explicit-sc",
			wantResolved: "explicit-sc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, class := range tt.classes {
				require.NoError(t, fc.Create(context.Background(), class))
				t.Cleanup(func() {
					require.NoError(t, fc.Delete(context.Background(), class))
				})
			}
			request := models.NewVolumeRequest{Name: "test-volume"}
			request.Extensions.StorageSize = resource.MustParse("1Gi")
			request.Extensions.StorageClass = tt.inputClass
			request.Extensions.AccessMode = "ReadWriteOnce"

			err := controller.validateVolumeRequest(context.Background(), &request)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResolved, request.Extensions.StorageClass)
		})
	}
}

func TestValidateVolumeRequest_StorageClassDefaults(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	fc := getTestCRClient(controller)
	immediate := storagev1.VolumeBindingImmediate
	defaults := map[string]string{
		models.AnnotationVolumeDefaultSize:       "2Gi",
		models.AnnotationVolumeDefaultAccessMode: "ReadWriteMany",
	}

	tests := []struct {
		name        string
		annotations map[string]string
		size        string
		accessMode  string
		wantSize    string
		wantMode    string
		expectError string
	}{
		{
			name:        "omitted size and mode filled from annotations",
			annotations: defaults,
			wantSize:    "2Gi",
			wantMode:    "ReadWriteMany",
		},
		{
			name:        "explicit headers win over annotations",
			annotations: defaults,
			size:        "1Gi",
			accessMode:  "ReadWriteOnce",
			wantSize:    "1Gi",
			wantMode:    "ReadWriteOnce",
		},
		{
			name:        "only the omitted field is defaulted",
			annotations: defaults,
			accessMode:  "ReadWriteOnce",
			wantSize:    "2Gi",
			wantMode:    "ReadWriteOnce",
		},
		{
			name:        "invalid size annotation fails",
			annotations: map[string]string{models.AnnotationVolumeDefaultSize: "not-a-size"},
			accessMode:  "ReadWriteOnce",
			expectError: "default-volume-size",
		},
		{
			name:        "zero size annotation fails",
			annotations: map[string]string{models.AnnotationVolumeDefaultSize: "0"},
			accessMode:  "ReadWriteOnce",
			expectError: "positive value",
		},
		{
			name:        "invalid access mode annotation fails",
			annotations: map[string]string{models.AnnotationVolumeDefaultAccessMode: "ReadWriteAll"},
			size:        "1Gi",
			expectError: "unsupported access mode",
		},
		{
			name:        "omitted mode without annotation fails",
			size:        "1Gi",
			expectError: "access mode is required",
		},
		{
			name:        "omitted size without annotation fails",
			accessMode:  "ReadWriteOnce",
			expectError: "invalid storage size",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			class := &storagev1.StorageClass{
				ObjectMeta:        metav1.ObjectMeta{Name: "defaults-sc", Annotations: tt.annotations},
				Provisioner:       "kubernetes.io/no-provisioner",
				VolumeBindingMode: &immediate,
			}
			require.NoError(t, fc.Create(context.Background(), class))
			t.Cleanup(func() {
				require.NoError(t, fc.Delete(context.Background(), class))
			})

			request := models.NewVolumeRequest{Name: "test-volume"}
			if tt.size != "" {
				request.Extensions.StorageSize = resource.MustParse(tt.size)
			}
			request.Extensions.StorageClass = class.Name
			request.Extensions.AccessMode = tt.accessMode

			err := controller.validateVolumeRequest(context.Background(), &request)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)
			assert.True(t, request.Extensions.StorageSize.Equal(resource.MustParse(tt.wantSize)),
				"expected %s, got %s", tt.wantSize, request.Extensions.StorageSize.String())
			assert.Equal(t, tt.wantMode, request.Extensions.AccessMode)
		})
	}
}

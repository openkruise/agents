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

package sandboxcr

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// volumeSandboxOwnerRefs marks a PVC as controlled by a Sandbox, which makes it
// an internal data claim rather than a user volume.
func volumeSandboxOwnerRefs() []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: "agents.kruise.io/v1alpha1",
		Kind:       "Sandbox",
		Name:       "sbx",
		UID:        "sbx-uid",
		Controller: ptr.To(true),
	}}
}

func TestCreateVolume(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t, &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: "standard"},
	})
	require.NoError(t, err)
	i := &Infra{Cache: c}
	baseOpts := infra.CreateVolumeOptions{
		Namespace: "sandbox-system",
		ByteSize:  1 << 30,
		OpenKruise: infra.OpenKruiseCreateVolumeOptions{
			StorageClass: "standard",
			AccessMode:   "ReadWriteOnce",
		},
	}

	t.Run("existing bound PVC in team namespace is returned idempotently", func(t *testing.T) {
		boundPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bound-volume",
				Namespace: "sandbox-system",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:       "pv-bound-volume",
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: ptr.To("standard"),
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		require.NoError(t, fakeClient.Create(context.Background(), boundPVC))

		opts := baseOpts
		opts.Name = boundPVC.Name
		info, err := i.CreateVolume(context.Background(), opts)
		require.NoError(t, err)
		assert.Equal(t, "bound-volume", info.Name)
		assert.Equal(t, "pv-bound-volume", info.VolumeID)
	})

	t.Run("PVC binding timeout returns error with PVC name", func(t *testing.T) {
		storageClass := "standard"
		pendingPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pending-volume",
				Namespace: "sandbox-system",
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
				StorageClassName: &storageClass,
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pendingPVC))

		opts := baseOpts
		opts.Name = pendingPVC.Name
		opts.OpenKruise.WaitBoundTimeout = 100 * time.Millisecond
		_, err := i.CreateVolume(context.Background(), opts)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "sandbox-system/pending-volume")
		assert.Contains(t, err.Error(), "was not bound within 100ms")
		assert.Contains(t, err.Error(), "Check its binding status")
	})

	for _, tt := range []struct {
		name  string
		bound bool
	}{
		{name: "bound", bound: true},
		{name: "pending", bound: false},
	} {
		t.Run("controller-owned PVC is rejected ("+tt.name+")", func(t *testing.T) {
			name := "controlled-volume-" + tt.name
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:            name,
					Namespace:       "sandbox-system",
					OwnerReferences: volumeSandboxOwnerRefs(),
				},
				Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-" + name},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
			}
			if tt.bound {
				pvc.Status.Phase = corev1.ClaimBound
			} else {
				pvc.Spec.VolumeName = ""
			}
			require.NoError(t, fakeClient.Create(context.Background(), pvc))

			_, err := i.CreateVolume(context.Background(), infra.CreateVolumeOptions{
				Namespace: "sandbox-system",
				Name:      name,
				ByteSize:  1 << 30,
				OpenKruise: infra.OpenKruiseCreateVolumeOptions{
					StorageClass:     "standard",
					AccessMode:       "ReadWriteOnce",
					WaitBoundTimeout: 100 * time.Millisecond,
				},
			})
			require.Error(t, err)
			assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
			assert.Contains(t, err.Error(), "controller-owned claim")
		})
	}

	for _, tt := range []struct {
		name  string
		size  string
		class string
		mode  corev1.PersistentVolumeAccessMode
	}{
		{name: "size", size: "2Gi", class: "standard", mode: corev1.ReadWriteOnce},
		{name: "class", size: "1Gi", class: "premium", mode: corev1.ReadWriteOnce},
		{name: "access-mode", size: "1Gi", class: "standard", mode: corev1.ReadWriteMany},
	} {
		t.Run("bound PVC with different "+tt.name+" is rejected", func(t *testing.T) {
			name := "mismatch-" + tt.name
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "sandbox-system"},
				Spec: corev1.PersistentVolumeClaimSpec{
					VolumeName:       "pv-" + name,
					AccessModes:      []corev1.PersistentVolumeAccessMode{tt.mode},
					StorageClassName: ptr.To(tt.class),
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(tt.size)},
					},
				},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			require.NoError(t, fakeClient.Create(context.Background(), pvc))

			_, err := i.CreateVolume(context.Background(), infra.CreateVolumeOptions{
				Namespace: "sandbox-system",
				Name:      name,
				ByteSize:  1 << 30,
				OpenKruise: infra.OpenKruiseCreateVolumeOptions{
					StorageClass:     "standard",
					AccessMode:       "ReadWriteOnce",
					WaitBoundTimeout: 100 * time.Millisecond,
				},
			})
			require.Error(t, err)
			assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
			assert.Contains(t, err.Error(), "different size, storage class, or access mode")
		})
	}
}

func TestGetVolume(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	var apiReads int
	i := &Infra{Cache: c, APIReader: interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			apiReads++
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			t.Fatal("unexpected APIReader.List")
			return nil
		},
	})}

	pvNoClaim := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-no-claim"},
	}
	pvBound := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-bound"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-bound"},
		},
	}
	pvStaleClaim := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-stale-claim"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-gone"},
		},
	}
	pvCrossNS := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-cross-ns"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "other-ns", Name: "pvc-cross-ns"},
		},
	}
	pvcCrossNS := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-cross-ns", Namespace: "other-ns"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-cross-ns"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvcBound := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-bound", Namespace: "sandbox-system"},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName:  "pv-bound",
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvRecreatedUID := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-recreated-uid"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-recreated", UID: "uid-old"},
		},
	}
	pvcRecreated := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-recreated", Namespace: "sandbox-system", UID: "uid-new"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-recreated-uid"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvReboundName := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-rebound-name"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-rebound"},
		},
	}
	pvcRebound := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-rebound", Namespace: "sandbox-system"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-other"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvcAmbiguous1 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-ambiguous-1", Namespace: "sandbox-system"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-ambiguous"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvcAmbiguous2 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-ambiguous-2", Namespace: "sandbox-system"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-ambiguous"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvControlled := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-controlled"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-controlled"},
		},
	}
	pvcControlled := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pvc-controlled", Namespace: "sandbox-system",
			OwnerReferences: volumeSandboxOwnerRefs(),
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-controlled"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	for _, obj := range []client.Object{pvNoClaim, pvBound, pvStaleClaim, pvCrossNS, pvcBound, pvcCrossNS, pvRecreatedUID, pvcRecreated, pvReboundName, pvcRebound, pvcAmbiguous1, pvcAmbiguous2, pvControlled, pvcControlled} {
		require.NoError(t, fakeClient.Create(context.Background(), obj))
	}

	tests := []struct {
		name           string
		volumeID       string
		emptyNamespace bool
		wantName       string
		wantAPIReads   int
		wantNotFound   bool
		wantAmbiguous  bool
	}{
		{
			name:         "volume not found",
			volumeID:     "non-existent-pv",
			wantNotFound: true,
		},
		{
			name:           "empty namespace matches no claim",
			volumeID:       "pv-bound",
			emptyNamespace: true,
			wantNotFound:   true,
		},
		{
			name:         "PV without bound PVC is not a volume",
			volumeID:     "pv-no-claim",
			wantNotFound: true,
		},
		{
			name:     "bound volume in team namespace resolves",
			volumeID: "pv-bound",
			wantName: "pvc-bound",
		},
		{
			name:         "PV whose claimed PVC is gone is not a volume",
			volumeID:     "pv-stale-claim",
			wantNotFound: true,
			wantAPIReads: 1,
		},
		{
			name:         "PVC outside caller namespace is not a volume",
			volumeID:     "pv-cross-ns",
			wantNotFound: true,
		},
		{
			name:     "recreated PVC bound to the same PV resolves",
			volumeID: "pv-recreated-uid",
			wantName: "pvc-recreated",
		},
		{
			name:         "PVC bound to another PV is not found",
			volumeID:     "pv-rebound-name",
			wantNotFound: true,
			wantAPIReads: 1,
		},
		{
			name:          "multiple bound PVCs for one PV is ambiguous",
			volumeID:      "pv-ambiguous",
			wantAmbiguous: true,
		},
		{
			name:         "sandbox-controlled PVC is not a user volume",
			volumeID:     "pv-controlled",
			wantNotFound: true,
			wantAPIReads: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := infra.GetVolumeOptions{
				Namespace: "sandbox-system",
				VolumeID:  tt.volumeID,
			}
			if tt.emptyNamespace {
				opts.Namespace = ""
			}
			apiReads = 0
			info, err := i.GetVolume(context.Background(), opts)
			assert.Equal(t, tt.wantAPIReads, apiReads)
			if tt.wantAmbiguous {
				require.Error(t, err)
				assert.Nil(t, info)
				assert.Contains(t, err.Error(), "ambiguous")
				deleteErr := i.DeleteVolume(t.Context(), infra.DeleteVolumeOptions{Namespace: opts.Namespace, VolumeID: opts.VolumeID})
				assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(deleteErr))
				return
			}
			if tt.wantNotFound {
				require.Error(t, err)
				assert.Nil(t, info)
				assert.Contains(t, err.Error(), "volume not found")
				deleteErr := i.DeleteVolume(t.Context(), infra.DeleteVolumeOptions{Namespace: opts.Namespace, VolumeID: opts.VolumeID})
				assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(deleteErr))
				return
			}
			require.NoError(t, err)
			require.NotNil(t, info)
			assert.Equal(t, tt.wantName, info.Name)
			assert.Equal(t, tt.volumeID, info.VolumeID)
		})
	}
}

func TestAuthorizeMountVolumes(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	var pvReads, apiReads int
	cached := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.PersistentVolume); ok {
				pvReads++
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	i := &Infra{
		Cache: &apiReaderOverrideCache{Provider: c, client: cached},
		APIReader: interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				apiReads++
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				t.Fatal("unexpected APIReader.List")
				return nil
			},
		}),
	}

	pvRaw := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-raw"}}
	pvBound := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-bound"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-bound"},
		},
	}
	pvcBound := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-bound", Namespace: "sandbox-system"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-bound"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvForeign := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-foreign"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "other-team", Name: "pvc-foreign"},
		},
	}
	pvcForeign := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-foreign", Namespace: "other-team"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-foreign"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvPending := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-pending"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-pending"},
		},
	}
	pvcPending := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-pending", Namespace: "sandbox-system"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}
	pvControlled := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-controlled"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-controlled"},
		},
	}
	pvcControlled := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pvc-controlled", Namespace: "sandbox-system",
			OwnerReferences: volumeSandboxOwnerRefs(),
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-controlled"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	objects := []client.Object{pvRaw, pvBound, pvcBound, pvForeign, pvcForeign, pvPending, pvcPending, pvControlled, pvcControlled}
	for idx := range 2 {
		objects = append(objects, &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pvc-ambiguous-%d", idx), Namespace: "sandbox-system"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-ambiguous"},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		})
	}
	for _, obj := range objects {
		require.NoError(t, fakeClient.Create(context.Background(), obj))
	}

	for _, tt := range []struct {
		name           string
		volumeIDs      []string
		emptyNamespace bool
		wantCode       managererrors.ErrorCode
		wantMessage    string
		wantPVReads    int
		wantAPIReads   int
	}{
		{name: "team volume passes", volumeIDs: []string{"pv-bound"}},
		{name: "raw PV is shared and passes", volumeIDs: []string{"pv-raw"}, wantPVReads: 1},
		{name: "no mounts pass", volumeIDs: nil},
		{name: "foreign team volume is rejected", volumeIDs: []string{"pv-foreign"}, wantCode: managererrors.ErrorBadRequest, wantMessage: `volume "pv-foreign" not found`, wantPVReads: 1},
		{name: "pending claim is rejected", volumeIDs: []string{"pv-pending"}, wantCode: managererrors.ErrorBadRequest, wantMessage: `volume "pv-pending" not found`, wantPVReads: 1, wantAPIReads: 1},
		{name: "controlled claim is rejected", volumeIDs: []string{"pv-controlled"}, wantCode: managererrors.ErrorBadRequest, wantMessage: `volume "pv-controlled" not found`, wantPVReads: 1, wantAPIReads: 1},
		{name: "absent PV is rejected with one lookup", volumeIDs: []string{"pv-missing"}, wantCode: managererrors.ErrorBadRequest, wantMessage: `volume "pv-missing" not found`, wantPVReads: 1},
		{name: "ambiguous binding is internal, never shared", volumeIDs: []string{"pv-ambiguous"}, wantCode: managererrors.ErrorInternal, wantMessage: "Failed to validate CSI volume ownership"},
		{name: "empty caller namespace fails closed", volumeIDs: []string{"pv-raw"}, emptyNamespace: true, wantCode: managererrors.ErrorBadRequest, wantMessage: `volume "pv-raw" not found`},
		{name: "duplicate IDs are looked up once", volumeIDs: []string{"pv-foreign", "pv-foreign", "pv-foreign"}, wantCode: managererrors.ErrorBadRequest, wantMessage: `volume "pv-foreign" not found`, wantPVReads: 1},
		{name: "a bad ID rejects the whole set", volumeIDs: []string{"pv-bound", "pv-foreign"}, wantCode: managererrors.ErrorBadRequest, wantMessage: `volume "pv-foreign" not found`, wantPVReads: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pvReads, apiReads = 0, 0
			namespace := "sandbox-system"
			if tt.emptyNamespace {
				namespace = ""
			}
			err := i.authorizeMountVolumes(context.Background(), namespace, tt.volumeIDs)
			assert.Equal(t, tt.wantPVReads, pvReads)
			assert.Equal(t, tt.wantAPIReads, apiReads)
			if tt.wantCode == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tt.wantCode, managererrors.GetErrCode(err))
			assert.Contains(t, err.Error(), tt.wantMessage)
		})
	}
}

func TestDeleteVolume(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	for _, tt := range []struct {
		name         string
		missing      bool
		cacheMiss    bool
		prebound     bool
		pending      bool
		wrongVolume  bool
		staleRefUID  bool
		readFailure  bool
		controlled   bool
		wantAPIReads int
		wantError    managererrors.ErrorCode
	}{
		{name: "missing", missing: true, wantError: managererrors.ErrorNotFound},
		{name: "cached"},
		{name: "uncached", cacheMiss: true, wantAPIReads: 1},
		{name: "controlled", controlled: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "prebound", prebound: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "pending", pending: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "wrong-volume", wrongVolume: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "stale-claimref-uid", cacheMiss: true, staleRefUID: true, wantAPIReads: 1},
		{name: "read-failure", cacheMiss: true, readFailure: true, wantAPIReads: 1, wantError: managererrors.ErrorUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			volumeID := "pv-" + tt.name
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: tt.name, Namespace: "sandbox-system", UID: "uid-current",
				},
				Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: volumeID},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			if tt.controlled {
				pvc.OwnerReferences = volumeSandboxOwnerRefs()
			}
			if tt.prebound {
				pvc.Spec.VolumeName = ""
			}
			if tt.pending || tt.prebound {
				pvc.Status.Phase = corev1.ClaimPending
			}
			if tt.wrongVolume {
				pvc.Spec.VolumeName = "another-pv"
			}
			if !tt.missing {
				require.NoError(t, fakeClient.Create(t.Context(), pvc))
				ref := &corev1.ObjectReference{Namespace: pvc.Namespace, Name: pvc.Name, UID: pvc.UID}
				if tt.staleRefUID {
					ref.UID = "uid-previous"
				}
				require.NoError(t, fakeClient.Create(t.Context(), &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: volumeID},
					Spec:       corev1.PersistentVolumeSpec{ClaimRef: ref},
				}))
			}
			var apiReads, deleteCalls int
			cached := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PersistentVolumeClaimList); ok && tt.cacheMiss {
						return nil
					}
					return c.List(ctx, list, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCalls++
					return c.Delete(ctx, obj, opts...)
				},
			})
			i := &Infra{
				Cache: &apiReaderOverrideCache{Provider: c, client: cached},
				APIReader: interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						apiReads++
						assert.IsType(t, &corev1.PersistentVolumeClaim{}, obj)
						if tt.readFailure {
							return fmt.Errorf("injected PVC read failure")
						}
						return c.Get(ctx, key, obj, opts...)
					},
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						t.Fatal("unexpected APIReader.List")
						return nil
					},
				}),
			}
			volume, getErr := i.GetVolume(t.Context(), infra.GetVolumeOptions{
				Namespace: pvc.Namespace,
				VolumeID:  volumeID,
			})
			assert.Equal(t, tt.wantAPIReads, apiReads)
			if tt.wantError != "" {
				require.Error(t, getErr)
				assert.Equal(t, tt.wantError, managererrors.GetErrCode(getErr))
				assert.Nil(t, volume)
			} else {
				require.NoError(t, getErr)
				require.NotNil(t, volume)
				assert.Equal(t, pvc.Name, volume.Name)
			}
			apiReads = 0
			err := i.DeleteVolume(t.Context(), infra.DeleteVolumeOptions{
				Namespace: pvc.Namespace,
				VolumeID:  volumeID,
			})
			assert.Equal(t, tt.wantAPIReads, apiReads)
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantError, managererrors.GetErrCode(err))
				assert.Zero(t, deleteCalls)
				if !tt.missing {
					require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}))
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, deleteCalls)
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{})))
			}
		})
	}

	t.Run("replaced claim survives delete", func(t *testing.T) {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-del-replaced",
				Namespace: "sandbox-system",
				UID:       "uid-old",
			},
			Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-del-replaced"},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pvc))

		// Replace the PVC between the lookup and the delete so the stale
		// delete must abort. The fake client only enforces ResourceVersion
		// preconditions, so bump the replacement's RV with an update to make
		// the stale delete conflict.
		replacingClient := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == "pvc-del-replaced" {
					preconditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					require.NotNil(t, preconditions)
					assert.Equal(t, &pvc.UID, preconditions.UID)
					assert.Equal(t, &pvc.ResourceVersion, preconditions.ResourceVersion)

					replacement := pvc.DeepCopy()
					replacement.UID = "uid-new"
					replacement.ResourceVersion = ""
					if err := c.Delete(ctx, obj); err != nil {
						return err
					}
					if err := c.Create(ctx, replacement); err != nil {
						return err
					}
					replacement.Labels = map[string]string{"replaced": "true"}
					if err := c.Update(ctx, replacement); err != nil {
						return err
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		})
		racyInfra := &Infra{Cache: &apiReaderOverrideCache{Provider: c, client: replacingClient}}

		opts := infra.DeleteVolumeOptions{
			Namespace: "sandbox-system",
			VolumeID:  "pv-del-replaced",
		}
		err := racyInfra.DeleteVolume(context.Background(), opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to delete PVC")
		got := &corev1.PersistentVolumeClaim{}
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pvc), got))
		assert.Equal(t, "uid-new", string(got.UID))
	})
}

func TestListVolumes(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	i := &Infra{Cache: c}

	boundVolume := func(name, volumeName string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "sandbox-system"},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  volumeName,
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
	}
	pvc1 := boundVolume("vol-1", "pv-1")
	pvc2 := boundVolume("vol-2", "pv-2")
	pvcPending := boundVolume("vol-pending", "pv-pending")
	pvcPending.Status.Phase = corev1.ClaimPending
	pvcControlled := boundVolume("vol-controlled", "pv-controlled")
	pvcControlled.OwnerReferences = volumeSandboxOwnerRefs()
	pvcEmptyVolumeName := boundVolume("vol-empty", "")
	pvcOtherNS := boundVolume("vol-other-ns", "pv-other-ns")
	pvcOtherNS.Namespace = "other-ns"

	for _, obj := range []client.Object{pvc1, pvc2, pvcOtherNS} {
		require.NoError(t, fakeClient.Create(context.Background(), obj))
	}

	for _, tt := range []struct {
		name      string
		cachePVCs []corev1.PersistentVolumeClaim
		wantNames []string
	}{
		{name: "namespace scoped", wantNames: []string{"vol-1", "vol-2"}},
		{name: "lists all bound standalone volumes", cachePVCs: []corev1.PersistentVolumeClaim{*pvc1, *pvc2}, wantNames: []string{"vol-1", "vol-2"}},
		{name: "excludes pending and controlled claims", cachePVCs: []corev1.PersistentVolumeClaim{*pvc1, *pvcPending, *pvcControlled}, wantNames: []string{"vol-1"}},
		{name: "excludes empty volume name", cachePVCs: []corev1.PersistentVolumeClaim{*pvc1, *pvcEmptyVolumeName}, wantNames: []string{"vol-1"}},
		{name: "no volumes", cachePVCs: []corev1.PersistentVolumeClaim{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			instance := i
			if tt.cachePVCs != nil {
				cached := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if pvcs, ok := list.(*corev1.PersistentVolumeClaimList); ok {
							pvcs.Items = tt.cachePVCs
							return nil
						}
						return c.List(ctx, list, opts...)
					},
				})
				instance = &Infra{Cache: &apiReaderOverrideCache{Provider: c, client: cached}}
			}
			volumes, err := instance.ListVolumes(t.Context(), infra.ListVolumesOptions{
				Namespace: "sandbox-system",
			})
			require.NoError(t, err)
			names := make([]string, 0, len(volumes))
			for _, volume := range volumes {
				names = append(names, volume.Name)
			}
			assert.ElementsMatch(t, tt.wantNames, names)
		})
	}

	t.Run("unknown namespace returns no volumes", func(t *testing.T) {
		volumes, err := i.ListVolumes(context.Background(), infra.ListVolumesOptions{Namespace: "empty-ns"})
		require.NoError(t, err)
		assert.Len(t, volumes, 0)
	})

	t.Run("empty namespace lists nothing", func(t *testing.T) {
		cached := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
					t.Fatal("unexpected PVC list for empty namespace")
				}
				return c.List(ctx, list, opts...)
			},
		})
		instance := &Infra{Cache: &apiReaderOverrideCache{Provider: c, client: cached}}
		volumes, err := instance.ListVolumes(context.Background(), infra.ListVolumesOptions{Namespace: ""})
		require.NoError(t, err)
		assert.Len(t, volumes, 0)
	})
}

func TestResolveVolumeOptions_DefaultWaitBoundSeconds(t *testing.T) {
	provider, _, err := cachetest.NewTestCache(t, &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: "standard"},
	})
	require.NoError(t, err)
	instance := &Infra{Cache: provider}

	for _, tt := range []struct {
		name                 string
		timeout, wantTimeout time.Duration
	}{
		{name: "zero timeout uses default", wantTimeout: time.Minute},
		{name: "negative timeout uses default", timeout: -5 * time.Second, wantTimeout: time.Minute},
		{name: "positive timeout is preserved", timeout: 30 * time.Second, wantTimeout: 30 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := infra.CreateVolumeOptions{
				ByteSize: 1 << 30,
				OpenKruise: infra.OpenKruiseCreateVolumeOptions{
					StorageClass: "standard", AccessMode: "ReadWriteOnce", WaitBoundTimeout: tt.timeout,
				},
			}
			require.NoError(t, instance.resolveVolumeOptions(t.Context(), &request))
			assert.Equal(t, tt.wantTimeout, request.OpenKruise.WaitBoundTimeout)
		})
	}
}

func TestResolveVolumeOptions_DefaultStorageClass(t *testing.T) {
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defaultClass := func(name string, created time.Time, mode *storagev1.VolumeBindingMode) *storagev1.StorageClass {
		return &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Annotations:       map[string]string{annotationDefaultStorageClass: "true"},
				CreationTimestamp: metav1.NewTime(created),
			},
			VolumeBindingMode: mode,
		}
	}

	tests := []struct {
		name         string
		classes      []client.Object
		inputClass   string
		wantResolved string
		expectError  string
	}{
		{
			name:         "empty class resolves the only default",
			classes:      []client.Object{defaultClass("default-sc", base, nil)},
			wantResolved: "default-sc",
		},
		{
			name:        "empty class without default fails",
			classes:     []client.Object{&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "plain-sc"}}},
			expectError: "storage class is required",
		},
		{
			name: "kubernetes default annotation alone is not a default",
			classes: []client.Object{&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{
				Name:        "k8s-default",
				Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"},
			}}},
			expectError: "storage class is required",
		},
		{
			name:        "empty class with WFFC default fails",
			classes:     []client.Object{defaultClass("wffc-default", base, &wffc)},
			expectError: "WaitForFirstConsumer",
		},
		{
			// The newest class sorts between the older ones by name, so
			// picking the first or last listed class cannot pass.
			name: "multiple defaults pick the most recent",
			classes: []client.Object{
				defaultClass("a-older-default", base, nil),
				defaultClass("m-newest-default", base.Add(2*time.Hour), nil),
				defaultClass("z-older-default", base.Add(time.Hour), nil),
			},
			wantResolved: "m-newest-default",
		},
		{
			name: "explicit class ignores the default",
			classes: []client.Object{
				defaultClass("wffc-default", base, &wffc),
				&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "explicit-sc"}},
			},
			inputClass:   "explicit-sc",
			wantResolved: "explicit-sc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, _, err := cachetest.NewTestCache(t, tt.classes...)
			require.NoError(t, err)
			instance := &Infra{Cache: provider}
			request := infra.CreateVolumeOptions{
				ByteSize: 1 << 30,
				OpenKruise: infra.OpenKruiseCreateVolumeOptions{
					StorageClass: tt.inputClass, AccessMode: "ReadWriteOnce",
				},
			}
			err = instance.resolveVolumeOptions(t.Context(), &request)
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResolved, request.OpenKruise.StorageClass)
		})
	}
}

func TestResolveVolumeOptions_StorageClassDefaults(t *testing.T) {
	defaults := map[string]string{
		annotationVolumeDefaultSize:       "2Gi",
		annotationVolumeDefaultAccessMode: "ReadWriteMany",
	}

	tests := []struct {
		name        string
		annotations map[string]string
		size        int64
		accessMode  string
		wantSize    int64
		wantMode    string
		expectError string
	}{
		{
			name:        "omitted size and mode filled from annotations",
			annotations: defaults,
			wantSize:    2 << 30,
			wantMode:    "ReadWriteMany",
		},
		{
			name:        "explicit values override invalid defaults",
			annotations: map[string]string{annotationVolumeDefaultSize: "bad", annotationVolumeDefaultAccessMode: "bad"},
			size:        1 << 30,
			accessMode:  "ReadWriteOnce",
			wantSize:    1 << 30,
			wantMode:    "ReadWriteOnce",
		},
		{
			name:        "only the omitted field is defaulted",
			annotations: defaults,
			accessMode:  "ReadWriteOnce",
			wantSize:    2 << 30,
			wantMode:    "ReadWriteOnce",
		},
		{
			name:        "fractional default rounds up",
			annotations: map[string]string{annotationVolumeDefaultSize: "1.1"},
			accessMode:  "ReadWriteOnce",
			wantSize:    2,
			wantMode:    "ReadWriteOnce",
		},
		{
			name:        "overflowing default fails",
			annotations: map[string]string{annotationVolumeDefaultSize: "9223372036854775808"},
			accessMode:  "ReadWriteOnce",
			expectError: "exceeds",
		},
		{
			name:        "invalid size annotation fails",
			annotations: map[string]string{annotationVolumeDefaultSize: "not-a-size"},
			accessMode:  "ReadWriteOnce",
			expectError: "default-volume-size",
		},
		{
			name:        "zero size annotation fails",
			annotations: map[string]string{annotationVolumeDefaultSize: "0"},
			accessMode:  "ReadWriteOnce",
			expectError: "positive value",
		},
		{
			name:        "invalid access mode annotation fails",
			annotations: map[string]string{annotationVolumeDefaultAccessMode: "ReadWriteAll"},
			size:        1 << 30,
			expectError: "unsupported access mode",
		},
		{
			name:        "omitted mode without annotation fails",
			size:        1 << 30,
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
			class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "defaults-sc", Annotations: tt.annotations}}
			provider, _, err := cachetest.NewTestCache(t, class)
			require.NoError(t, err)
			instance := &Infra{Cache: provider}
			request := infra.CreateVolumeOptions{
				ByteSize: tt.size,
				OpenKruise: infra.OpenKruiseCreateVolumeOptions{
					StorageClass: class.Name, AccessMode: tt.accessMode,
				},
			}
			err = instance.resolveVolumeOptions(t.Context(), &request)
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantSize, request.ByteSize)
			assert.Equal(t, tt.wantMode, request.OpenKruise.AccessMode)
		})
	}
}

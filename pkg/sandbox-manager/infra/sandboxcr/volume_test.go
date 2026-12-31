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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

func TestCreateVolume(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t, &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: "standard"},
	})
	require.NoError(t, err)
	i := &Infra{Cache: c}
	baseOpts := infra.CreateVolumeOptions{
		Namespace: "sandbox-system",
		UserID:    "user-1",
		ByteSize:  1 << 30,
		OpenKruise: infra.OpenKruiseCreateVolumeOptions{
			StorageClass: "standard",
			AccessMode:   "ReadWriteOnce",
		},
	}

	t.Run("PVC already exists owned by different user", func(t *testing.T) {
		// Pre-create a PVC owned by a different user
		existingPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "existing-volume",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "other-user",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
		}
		require.NoError(t, fakeClient.Create(context.Background(), existingPVC))

		opts := baseOpts
		opts.Name = existingPVC.Name
		_, err := i.CreateVolume(context.Background(), opts)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "owned by another user")
	})

	t.Run("PVC already exists and bound by same user (idempotent)", func(t *testing.T) {
		// Pre-create a bound PVC owned by the same user
		boundPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bound-volume",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-1",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  "pv-bound-volume",
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{
				Phase: corev1.ClaimBound,
			},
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
		// Create a pending PVC that won't bind
		storageClass := "standard"
		pendingPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pending-volume",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-1",
				},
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
			Status: corev1.PersistentVolumeClaimStatus{
				Phase: corev1.ClaimPending,
			},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pendingPVC))

		opts := baseOpts
		opts.Name = pendingPVC.Name
		opts.OpenKruise.WaitBoundTimeout = 100 * time.Millisecond
		_, err := i.CreateVolume(context.Background(), opts)
		assert.Error(t, err)
		// Verify error message contains PVC namespace/name and timeout info
		assert.Contains(t, err.Error(), "sandbox-system/pending-volume")
		assert.Contains(t, err.Error(), "was not bound within 100ms")
		assert.Contains(t, err.Error(), "Check its binding status")
	})

	tests := []struct {
		name             string
		replace          bool
		owner            string
		expectError      string
		expectNotAllowed bool
	}{
		{name: "bound PVC keeps its UID and owner", owner: "user-1"},
		{name: "bound PVC replaced by same owner", replace: true, owner: "user-1", expectError: "was replaced while waiting for binding"},
		{name: "bound PVC replaced by another owner", replace: true, owner: "other-user", expectError: "was replaced while waiting for binding"},
		{name: "bound PVC owner changed", owner: "other-user", expectError: "owned by another user", expectNotAllowed: true},
		{name: "bound PVC owner annotation cleared", owner: "", expectError: "owned by another user", expectNotAllowed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "waiting-volume",
					Namespace:   "sandbox-system",
					UID:         "uid-original",
					Annotations: map[string]string{agentsv1alpha1.AnnotationOwner: "user-1"},
				},
				Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-original"},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
			}
			c, fakeClient, err := cachetest.NewTestCache(t, pvc)
			require.NoError(t, err)

			reads := 0
			racingClient := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					current, ok := obj.(*corev1.PersistentVolumeClaim)
					if !ok {
						return nil
					}
					reads++
					switch reads {
					case 1:
						// Bind after the ownership check reads the pending PVC.
						bound := current.DeepCopy()
						bound.Status.Phase = corev1.ClaimBound
						return c.Status().Update(ctx, bound)
					case 2:
						// The wait has finished; change the PVC before the final read.
						changed := current.DeepCopy()
						changed.Annotations[agentsv1alpha1.AnnotationOwner] = tt.owner
						if tt.replace {
							if err := c.Delete(ctx, current); err != nil {
								return err
							}
							changed.UID = "uid-replacement"
							changed.ResourceVersion = ""
							changed.Spec.VolumeName = "pv-replacement"
							if err := c.Create(ctx, changed); err != nil {
								return err
							}
						} else if tt.owner != "user-1" {
							if err := c.Update(ctx, changed); err != nil {
								return err
							}
						}
						return c.Get(ctx, key, obj, opts...)
					}
					return nil
				},
			})
			i := &Infra{Cache: &apiReaderOverrideCache{Provider: c, client: racingClient}}
			info, err := i.CreateVolume(t.Context(), infra.CreateVolumeOptions{
				Namespace:        pvc.Namespace,
				Name:             pvc.Name,
				UserID:           "user-1",
				StorageSize:      resource.MustParse("1Gi"),
				StorageClass:     "standard",
				AccessMode:       "ReadWriteOnce",
				WaitBoundTimeout: time.Second,
			})
			require.Equal(t, 2, reads)
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
				assert.Nil(t, info)
				if tt.expectNotAllowed {
					assert.Equal(t, managererrors.ErrorNotAllowed, managererrors.GetErrCode(err))
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, info)
			assert.Equal(t, pvc.Name, info.Name)
			assert.Equal(t, "pv-original", info.VolumeID)
		})
	}
}

func TestGetVolume(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	i := &Infra{Cache: c}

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
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-cross-ns",
			Namespace: "other-ns",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-cross-ns",
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimBound,
		},
	}
	pvcBound := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-bound",
			Namespace: "sandbox-system",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: "user-1",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName:  "pv-bound",
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("1Gi"),
				},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimBound,
		},
	}
	pvcForeign := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-foreign",
			Namespace: "sandbox-system",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: "other-user",
			},
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-foreign"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvRecreatedUID := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-recreated-uid"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-recreated", UID: "uid-old"},
		},
	}
	pvcRecreated := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-recreated",
			Namespace: "sandbox-system",
			UID:       "uid-new",
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-recreated-uid"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvReboundName := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-rebound-name"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-rebound"},
		},
	}
	pvcRebound := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-rebound",
			Namespace: "sandbox-system",
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-other"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvcAmbiguous1 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-ambiguous-1",
			Namespace: "sandbox-system",
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-ambiguous"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pvcAmbiguous2 := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-ambiguous-2",
			Namespace: "sandbox-system",
		},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-ambiguous"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	for _, obj := range []client.Object{pvNoClaim, pvBound, pvStaleClaim, pvCrossNS, pvcBound, pvcForeign, pvcCrossNS, pvRecreatedUID, pvcRecreated, pvReboundName, pvcRebound, pvcAmbiguous1, pvcAmbiguous2} {
		require.NoError(t, fakeClient.Create(context.Background(), obj))
	}

	tests := []struct {
		name          string
		volumeID      string
		userID        string
		wantName      string
		wantNotFound  bool
		wantDenied    bool
		wantAmbiguous bool
	}{
		{
			name:         "volume not found",
			volumeID:     "non-existent-pv",
			userID:       "user-1",
			wantNotFound: true,
		},
		{
			name:         "PV without bound PVC is not a volume",
			volumeID:     "pv-no-claim",
			userID:       "user-1",
			wantNotFound: true,
		},
		{
			name:     "owned volume resolves for its owner",
			volumeID: "pv-bound",
			userID:   "user-1",
			wantName: "pvc-bound",
		},
		{
			name:       "foreign-owned volume yields nil result without error",
			volumeID:   "pv-foreign",
			userID:     "user-1",
			wantDenied: true,
		},
		{
			name:         "PV whose claimed PVC is gone is not a volume",
			volumeID:     "pv-stale-claim",
			userID:       "user-1",
			wantNotFound: true,
		},
		{
			name:         "PVC outside caller namespace is not a volume",
			volumeID:     "pv-cross-ns",
			userID:       "user-1",
			wantNotFound: true,
		},
		{
			name:     "unowned recreated PVC bound to the same PV resolves for any caller",
			volumeID: "pv-recreated-uid",
			userID:   "user-1",
			wantName: "pvc-recreated",
		},
		{
			name:         "same-named PVC bound to another PV is not a volume",
			volumeID:     "pv-rebound-name",
			userID:       "user-1",
			wantNotFound: true,
		},
		{
			name:          "multiple bound PVCs for one PV is ambiguous",
			volumeID:      "pv-ambiguous",
			userID:        "user-1",
			wantAmbiguous: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := infra.GetVolumeOptions{
				Namespace: "sandbox-system",
				VolumeID:  tt.volumeID,
				UserID:    tt.userID,
			}
			info, err := i.GetVolume(context.Background(), opts)
			if tt.wantAmbiguous {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "ambiguous")
				return
			}
			if tt.wantNotFound {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "volume not found")
				return
			}
			require.NoError(t, err)
			if tt.wantDenied {
				assert.Nil(t, info)
				return
			}
			require.NotNil(t, info)
			assert.Equal(t, tt.wantName, info.Name)
			assert.Equal(t, tt.volumeID, info.VolumeID)
		})
	}
}

func TestDeleteVolume(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	i := &Infra{Cache: c}

	t.Run("volume not found", func(t *testing.T) {
		opts := infra.DeleteVolumeOptions{
			Namespace: "sandbox-system",
			VolumeID:  "non-existent-pv",
			UserID:    "user-1",
		}
		err := i.DeleteVolume(context.Background(), opts)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "volume not found")
	})

	t.Run("foreign-owned volume delete denied", func(t *testing.T) {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-del-other",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "other-user",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  "pv-del-other",
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pvc))
		require.NoError(t, fakeClient.Create(context.Background(), &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-del-other"},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-del-other"},
			},
		}))

		opts := infra.DeleteVolumeOptions{
			Namespace: "sandbox-system",
			VolumeID:  "pv-del-other",
			UserID:    "user-1",
		}
		err := i.DeleteVolume(context.Background(), opts)
		assert.Error(t, err)
		assert.Equal(t, managererrors.ErrorNotAllowed, managererrors.GetErrCode(err))
		assert.Contains(t, err.Error(), "not owned by the caller")
		got := &corev1.PersistentVolumeClaim{}
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pvc), got))
	})

	t.Run("volume deleted successfully by owner", func(t *testing.T) {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-del-ok",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-1",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  "pv-del-ok",
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pvc))
		require.NoError(t, fakeClient.Create(context.Background(), &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-del-ok"},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-del-ok"},
			},
		}))

		opts := infra.DeleteVolumeOptions{
			Namespace: "sandbox-system",
			VolumeID:  "pv-del-ok",
			UserID:    "user-1",
		}
		err := i.DeleteVolume(context.Background(), opts)
		assert.NoError(t, err)
	})

	t.Run("empty UserID cannot delete an owned volume", func(t *testing.T) {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-del-no-user",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "other-user",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  "pv-del-no-user",
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pvc))
		require.NoError(t, fakeClient.Create(context.Background(), &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-del-no-user"},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: "sandbox-system", Name: "pvc-del-no-user"},
			},
		}))

		opts := infra.DeleteVolumeOptions{
			Namespace: "sandbox-system",
			VolumeID:  "pv-del-no-user",
			UserID:    "",
		}
		err := i.DeleteVolume(context.Background(), opts)
		assert.Error(t, err)
		assert.Equal(t, managererrors.ErrorNotAllowed, managererrors.GetErrCode(err))
		got := &corev1.PersistentVolumeClaim{}
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pvc), got))
	})

	t.Run("unowned volume delete denied", func(t *testing.T) {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-del-unowned",
				Namespace: "sandbox-system",
			},
			Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-del-unowned"},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pvc))

		opts := infra.DeleteVolumeOptions{
			Namespace: "sandbox-system",
			VolumeID:  "pv-del-unowned",
			UserID:    "user-1",
		}
		err := i.DeleteVolume(context.Background(), opts)
		require.Error(t, err)
		assert.Equal(t, managererrors.ErrorNotAllowed, managererrors.GetErrCode(err))
		got := &corev1.PersistentVolumeClaim{}
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pvc), got))
	})

	t.Run("replaced claim survives delete", func(t *testing.T) {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pvc-del-replaced",
				Namespace: "sandbox-system",
				UID:       "uid-old",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-1",
				},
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
			UserID:    "user-1",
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

	t.Run("list volumes for a user", func(t *testing.T) {
		pvc1 := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "vol-1",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-1",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  "pv-1",
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		pvc2 := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "vol-2",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-1",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  "pv-2",
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("2Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		pvc3 := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "vol-3",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-2",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName:  "pv-3",
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("3Gi"),
					},
				},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		// A pending PVC owned by the same user must not be listed.
		pvcPending := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "vol-pending",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner: "user-1",
				},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				VolumeName: "pv-pending",
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
		}
		require.NoError(t, fakeClient.Create(context.Background(), pvc1))
		require.NoError(t, fakeClient.Create(context.Background(), pvc2))
		require.NoError(t, fakeClient.Create(context.Background(), pvc3))
		require.NoError(t, fakeClient.Create(context.Background(), pvcPending))

		opts := infra.ListVolumesOptions{
			Namespace: "sandbox-system",
			UserID:    "user-1",
		}
		volumes, err := i.ListVolumes(context.Background(), opts)
		require.NoError(t, err)
		assert.Len(t, volumes, 2)
		names := make(map[string]bool)
		for _, v := range volumes {
			names[v.Name] = true
		}
		assert.True(t, names["vol-1"])
		assert.True(t, names["vol-2"])
	})

	t.Run("list volumes returns empty for user with no volumes", func(t *testing.T) {
		opts := infra.ListVolumesOptions{
			Namespace: "sandbox-system",
			UserID:    "user-no-volumes",
		}
		volumes, err := i.ListVolumes(context.Background(), opts)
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

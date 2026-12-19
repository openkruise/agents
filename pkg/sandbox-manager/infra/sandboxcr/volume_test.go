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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

func TestCreateVolume(t *testing.T) {
	c, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	// Create a valid StorageClass
	immediateBinding := storagev1.VolumeBindingImmediate
	sc := &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: "standard"},
		Provisioner:       "kubernetes.io/no-provisioner",
		VolumeBindingMode: &immediateBinding,
	}
	require.NoError(t, fakeClient.Create(context.Background(), sc))

	i := &Infra{Cache: c}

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

		opts := infra.CreateVolumeOptions{
			Namespace:        "sandbox-system",
			Name:             "existing-volume",
			UserID:           "user-1",
			StorageSize:      resource.MustParse("1Gi"),
			StorageClass:     "standard",
			AccessMode:       "ReadWriteOnce",
			WaitBoundTimeout: 1 * time.Second,
		}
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

		opts := infra.CreateVolumeOptions{
			Namespace:    "sandbox-system",
			Name:         "bound-volume",
			UserID:       "user-1",
			StorageSize:  resource.MustParse("1Gi"),
			StorageClass: "standard",
			AccessMode:   "ReadWriteOnce",
		}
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

		opts := infra.CreateVolumeOptions{
			Namespace:        "sandbox-system",
			Name:             "pending-volume",
			UserID:           "user-1",
			StorageSize:      resource.MustParse("1Gi"),
			StorageClass:     "standard",
			AccessMode:       "ReadWriteOnce",
			WaitBoundTimeout: 100 * time.Millisecond,
		}
		_, err := i.CreateVolume(context.Background(), opts)
		assert.Error(t, err)
		// Verify error message contains PVC namespace/name and timeout info
		assert.Contains(t, err.Error(), "sandbox-system/pending-volume")
		assert.Contains(t, err.Error(), "was not bound within 100ms")
		assert.Contains(t, err.Error(), "Check its binding status")
	})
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
	for _, pair := range []struct {
		name   string
		owners [2]string
	}{
		{name: "foreign", owners: [2]string{"other-user", "another-user"}},
		{name: "mixed", owners: [2]string{"other-user", "user-1"}},
	} {
		for idx, owner := range pair.owners {
			pvc := pvcAmbiguous1.DeepCopy()
			pvc.Name = fmt.Sprintf("pvc-ambiguous-%s-%d", pair.name, idx)
			pvc.ResourceVersion = ""
			pvc.Annotations = map[string]string{agentsv1alpha1.AnnotationOwner: owner}
			pvc.Spec.VolumeName = "pv-ambiguous-" + pair.name
			require.NoError(t, fakeClient.Create(t.Context(), pvc))
		}
	}

	tests := []struct {
		name          string
		volumeID      string
		wantName      string
		wantOwner     string
		userID        string
		wantAPIReads  int
		wantNotFound  bool
		wantAmbiguous bool
	}{
		{
			name:         "volume not found",
			volumeID:     "non-existent-pv",
			wantNotFound: true,
		},
		{
			name:         "PV without bound PVC is not a volume",
			volumeID:     "pv-no-claim",
			wantNotFound: true,
		},
		{
			name:      "owned volume resolves for its owner",
			volumeID:  "pv-bound",
			wantName:  "pvc-bound",
			wantOwner: "user-1",
		},
		{
			name:         "foreign volume is indistinguishable from missing",
			volumeID:     "pv-foreign",
			wantNotFound: true,
		},
		{
			name:      "volume resolves for its matching owner",
			volumeID:  "pv-foreign",
			userID:    "other-user",
			wantName:  "pvc-foreign",
			wantOwner: "other-user",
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
			name:     "unowned recreated PVC bound to the same PV resolves for any caller",
			volumeID: "pv-recreated-uid",
			wantName: "pvc-recreated",
		},
		{
			name:         "same-named PVC bound to another PV preserves metadata on error",
			volumeID:     "pv-rebound-name",
			wantName:     "pvc-rebound",
			wantNotFound: true,
			wantAPIReads: 1,
		},
		{
			name:          "multiple bound PVCs for one PV is ambiguous",
			volumeID:      "pv-ambiguous",
			wantAmbiguous: true,
		},
		{
			name:         "all foreign PVCs hide ambiguous binding",
			volumeID:     "pv-ambiguous-foreign",
			wantNotFound: true,
		},
		{
			name:          "accessible PVC does not allow ambiguous binding",
			volumeID:      "pv-ambiguous-mixed",
			wantAmbiguous: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			userID := "user-1"
			if tt.userID != "" {
				userID = tt.userID
			}
			opts := infra.GetVolumeOptions{
				Namespace: "sandbox-system",
				VolumeID:  tt.volumeID,
				UserID:    userID,
			}
			apiReads = 0
			info, err := i.GetVolume(context.Background(), opts)
			assert.Equal(t, tt.wantAPIReads, apiReads)
			if tt.wantAmbiguous {
				require.Error(t, err)
				assert.Nil(t, info)
				assert.Contains(t, err.Error(), "ambiguous")
				deleteErr := i.DeleteVolume(t.Context(), infra.DeleteVolumeOptions{Namespace: opts.Namespace, VolumeID: opts.VolumeID, UserID: opts.UserID})
				assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(deleteErr))
				return
			}
			if tt.wantNotFound {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "volume not found")
				deleteErr := i.DeleteVolume(t.Context(), infra.DeleteVolumeOptions{Namespace: opts.Namespace, VolumeID: opts.VolumeID, UserID: opts.UserID})
				assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(deleteErr))
				if tt.wantName != "" {
					require.NotNil(t, info)
					assert.Equal(t, tt.wantName, info.Name)
					assert.Equal(t, tt.volumeID, info.VolumeID)
					assert.Equal(t, tt.wantOwner, info.Owner)
				} else {
					assert.Nil(t, info)
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, info)
			assert.Equal(t, tt.wantName, info.Name)
			assert.Equal(t, tt.volumeID, info.VolumeID)
			assert.Equal(t, tt.wantOwner, info.Owner)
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
		wrongUID     bool
		readFailure  bool
		foreign      bool
		unowned      bool
		wantAPIReads int
		wantError    managererrors.ErrorCode
	}{
		{name: "missing", missing: true, wantError: managererrors.ErrorNotFound},
		{name: "cached"},
		{name: "uncached", cacheMiss: true, wantAPIReads: 1},
		{name: "foreign", foreign: true, wantError: managererrors.ErrorNotFound},
		{name: "foreign-uncached", foreign: true, cacheMiss: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "unowned", unowned: true},
		{name: "unowned-uncached", unowned: true, cacheMiss: true, wantAPIReads: 1},
		{name: "prebound", prebound: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "pending", pending: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "wrong-volume", wrongVolume: true, wantAPIReads: 1, wantError: managererrors.ErrorNotFound},
		{name: "wrong-uid", cacheMiss: true, wrongUID: true, wantAPIReads: 1, wantError: managererrors.ErrorInternal},
		{name: "read-failure", cacheMiss: true, readFailure: true, wantAPIReads: 1, wantError: managererrors.ErrorUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			volumeID := "pv-" + tt.name
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: tt.name, Namespace: "sandbox-system", UID: "uid-current",
					Annotations: map[string]string{agentsv1alpha1.AnnotationOwner: "owner"},
				},
				Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: volumeID},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			if tt.foreign {
				pvc.Annotations[agentsv1alpha1.AnnotationOwner] = "other-owner"
			}
			if tt.unowned {
				pvc.Annotations = nil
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
				if tt.wrongUID {
					ref.UID = "uid-previous"
				}
				require.NoError(t, fakeClient.Create(t.Context(), &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: volumeID},
					Spec:       corev1.PersistentVolumeSpec{ClaimRef: ref},
				}))
			}
			var apiReads, deleteCalls int
			cached := interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && tt.cacheMiss {
						return apierrors.NewNotFound(corev1.Resource("persistentvolumeclaims"), key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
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
				UserID:    "owner",
			})
			assert.Equal(t, tt.wantAPIReads, apiReads)
			if tt.wantError != "" {
				require.Error(t, getErr)
				assert.Equal(t, tt.wantError, managererrors.GetErrCode(getErr))
				if tt.foreign || tt.missing || tt.readFailure {
					assert.Nil(t, volume)
				}
			} else {
				require.NoError(t, getErr)
				require.NotNil(t, volume)
				assert.Equal(t, pvc.Name, volume.Name)
			}
			apiReads = 0
			err := i.DeleteVolume(t.Context(), infra.DeleteVolumeOptions{
				Namespace: pvc.Namespace,
				VolumeID:  volumeID,
				UserID:    "owner",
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

		pvcUnowned := pvc3.DeepCopy()
		pvcUnowned.Name = "vol-unowned"
		pvcUnowned.Annotations = nil
		pvcEmptyOwner := pvc3.DeepCopy()
		pvcEmptyOwner.Name = "vol-empty-owner"
		pvcEmptyOwner.Annotations = map[string]string{agentsv1alpha1.AnnotationOwner: ""}
		for _, tt := range []struct {
			name      string
			cachePVCs []corev1.PersistentVolumeClaim
			wantNames []string
		}{
			{name: "owner index", wantNames: []string{"vol-1", "vol-2"}},
			{name: "mixed owners in cache result", cachePVCs: []corev1.PersistentVolumeClaim{*pvc1, *pvc2, *pvc3, *pvcUnowned, *pvcEmptyOwner}, wantNames: []string{"vol-1", "vol-2"}},
			{name: "foreign owner only", cachePVCs: []corev1.PersistentVolumeClaim{*pvc3}},
			{name: "missing owner only", cachePVCs: []corev1.PersistentVolumeClaim{*pvcUnowned}},
			{name: "empty owner only", cachePVCs: []corev1.PersistentVolumeClaim{*pvcEmptyOwner}},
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
					UserID:    "user-1",
				})
				require.NoError(t, err)
				names := make([]string, 0, len(volumes))
				for _, volume := range volumes {
					assert.Equal(t, "user-1", volume.Owner)
					names = append(names, volume.Name)
				}
				assert.ElementsMatch(t, tt.wantNames, names)
			})
		}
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

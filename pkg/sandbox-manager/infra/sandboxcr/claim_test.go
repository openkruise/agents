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
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/uuid"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/autopause"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/cache/controllers"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/proxy"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxmetrics"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/tracing"
	pkgutils "github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/runtime"
	utestutils "github.com/openkruise/agents/pkg/utils/testutils"
	testutils "github.com/openkruise/agents/test/utils"
)

func GetSbsOwnerReference() []metav1.OwnerReference {
	sbs := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-sandboxset",
			UID:  "12345",
		},
	}
	return []metav1.OwnerReference{*metav1.NewControllerRef(sbs, v1alpha1.SandboxSetControllerKind)}
}

func sandboxSetForTest(name, namespace string) *v1alpha1.SandboxSet {
	return &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: v1alpha1.SandboxSetSpec{
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "main",
								Image: "test-image",
							},
						},
					},
				},
			},
		},
	}
}

func CreateSandboxWithStatus(t *testing.T, c client.Client, sbx *v1alpha1.Sandbox) {
	t.Helper()
	err := c.Create(t.Context(), sbx)
	require.NoError(t, err)
	err = c.Status().Update(t.Context(), sbx)
	require.NoError(t, err)
}

// simulateInplaceUpdateController starts a background goroutine that polls the
// fake client and simulates the controller processing an in-place update.
// When it detects that the InplaceUpdate condition is nil or not True, it sets
// the InplaceUpdate condition to True/Succeeded, the Ready condition to
// True/PodReady, and syncs ObservedGeneration. This allows tests with
// InplaceUpdate to pass without a real controller.
func simulateInplaceUpdateController(ctx context.Context, c client.Client) {
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sbxList := &v1alpha1.SandboxList{}
				if err := c.List(ctx, sbxList); err != nil {
					continue
				}
				for i := range sbxList.Items {
					sbx := &sbxList.Items[i]
					inplaceCond := sandboxobservation.Condition(&sbx.Status, string(v1alpha1.SandboxConditionInplaceUpdate))
					if inplaceCond == nil || inplaceCond.Status != metav1.ConditionTrue {
						// Fetch the latest resource version before updating
						// status, since the fake client's Status().Update()
						// checks resource versions and the object from List may
						// be stale by the time we call Status().Update().
						latest := &v1alpha1.Sandbox{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(sbx), latest); err != nil {
							continue
						}
						latest.Status.ObservedGeneration = latest.Generation
						latest.Status.Phase = v1alpha1.SandboxRunning
						pkgutils.SetSandboxCondition(&latest.Status, metav1.Condition{
							Type:               string(v1alpha1.SandboxConditionInplaceUpdate),
							Status:             metav1.ConditionTrue,
							Reason:             v1alpha1.SandboxInplaceUpdateReasonSucceeded,
							LastTransitionTime: metav1.Now(),
						})
						pkgutils.SetSandboxCondition(&latest.Status, metav1.Condition{
							Type:               string(v1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionTrue,
							Reason:             v1alpha1.SandboxReadyReasonPodReady,
							LastTransitionTime: metav1.Now(),
						})
						_ = c.Status().Update(ctx, latest) //nolint:errcheck // expected on resource version conflicts; next tick will retry
					}
				}
			}
		}
	}()
}

var metricsAnnotationKey = v1alpha1.InternalPrefix + "metrics"

func GetMetricsFromSandbox(t *testing.T, sbx *Sandbox) claim.Metrics {
	ms := sbx.GetAnnotations()[metricsAnnotationKey]
	metrics := claim.Metrics{}
	require.NoError(t, json.Unmarshal([]byte(ms), &metrics))
	return metrics
}

func TestValidateAndInitClaimOptions_ReserveFailedSandboxFor(t *testing.T) {
	tests := []struct {
		name        string
		opts        claim.Options
		expectFor   time.Duration
		expectInput bool // expects the returned pointer to be the same instance as input
	}{
		{
			name: "unset defaults to DefaultReserveFailedSandboxFor",
			opts: claim.Options{
				User:     "test-user",
				Template: "test-template",
			},
			expectFor: consts.ReserveFailedSandboxNever,
		},
		{
			name: "explicit never deletes immediately",
			opts: claim.Options{
				User:                    "test-user",
				Template:                "test-template",
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
			},
			expectFor:   consts.ReserveFailedSandboxNever,
			expectInput: true,
		},
		{
			name: "explicit finite reserve",
			opts: claim.Options{
				User:                    "test-user",
				Template:                "test-template",
				ReserveFailedSandboxFor: ptr.To(2 * time.Hour),
			},
			expectFor:   2 * time.Hour,
			expectInput: true,
		},
		{
			name: "explicit forever reserve",
			opts: claim.Options{
				User:                    "test-user",
				Template:                "test-template",
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxForever),
			},
			expectFor:   consts.ReserveFailedSandboxForever,
			expectInput: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := claim.ValidateAndInitClaimOptions(tt.opts)
			require.NoError(t, err)
			require.NotNil(t, got.ReserveFailedSandboxFor)
			assert.Equal(t, tt.expectFor, *got.ReserveFailedSandboxFor)
			if tt.expectInput {
				assert.Same(t, tt.opts.ReserveFailedSandboxFor, got.ReserveFailedSandboxFor)
			}
		})
	}
}

func TestTryClaimSandbox_ProbeUpdates(t *testing.T) {
	for _, tt := range []struct {
		name                string
		probeUpdatesEnabled bool
		createOnNoStock     bool
		virtualKubelet      bool
		quotaDenied         bool
		overLimit           bool
		wantCreate          bool
		wantNoAvailable     bool
		wantErr             string
	}{
		{name: "real node candidate is reused", probeUpdatesEnabled: true},
		{name: "virtual kubelet candidate falls back to creation", probeUpdatesEnabled: true, createOnNoStock: true, virtualKubelet: true, wantCreate: true},
		{name: "virtual kubelet candidate stays retriable without creation", probeUpdatesEnabled: true, virtualKubelet: true, wantNoAvailable: true},
		{name: "capability disabled falls back to creation", createOnNoStock: true, wantCreate: true},
		{name: "admission still rejects", probeUpdatesEnabled: true, createOnNoStock: true, virtualKubelet: true, quotaDenied: true, wantErr: "quota"},
		{name: "merged probe limit still rejects", probeUpdatesEnabled: true, createOnNoStock: true, virtualKubelet: true, overLimit: true, wantErr: "new sandbox merged probes exceed the Sandbox limit of 16 (17 probes)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, c := NewTestInfra(t)
			const template = "probe-update-template"
			probe := v1alpha1.Probe{Name: "Active", Probe: corev1.Probe{ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"claim-probe"}},
			}}}
			policy := &v1alpha1.AutoPausePolicy{Pause: &v1alpha1.PausePolicy{
				WhenProbedIdleState: &v1alpha1.ProbedIdleStateRule{Probe: probe.Name},
			}}
			sbs := sandboxSetForTest(template, "default")
			if tt.overLimit {
				for i := range autopause.MaxSandboxProbes {
					sbs.Spec.Probes = append(sbs.Spec.Probes, v1alpha1.Probe{Name: fmt.Sprintf("pool-%d", i)})
				}
			}
			require.NoError(t, c.Create(t.Context(), sbs))
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "claim-node"}}
			if tt.virtualKubelet {
				node.Labels = map[string]string{"type": "virtual-kubelet"}
			}
			require.NoError(t, c.Create(t.Context(), node))
			candidate := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name: "pool-candidate", Namespace: "default",
					CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Minute)),
					Labels:            map[string]string{v1alpha1.LabelSandboxTemplate: template, v1alpha1.LabelSandboxIsClaimed: "false"},
					OwnerReferences:   GetSbsOwnerReference(),
				},
				Spec: v1alpha1.SandboxSpec{EmbeddedSandboxTemplate: *sbs.Spec.EmbeddedSandboxTemplate.DeepCopy()},
				Status: v1alpha1.SandboxStatus{
					Phase:      v1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
					PodInfo:    v1alpha1.PodInfo{PodIP: "1.2.3.4"},
					NodeName:   node.Name,
				},
			}
			CreateSandboxWithStatus(t, c, candidate)
			before := candidate.DeepCopy()
			require.Eventually(t, func() bool {
				_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{Name: template})
				pool, poolErr := testInfra.Cache.ListSandboxesInPool(t.Context(), infracache.ListSandboxesInPoolOptions{Pool: template})
				return err == nil && poolErr == nil && len(pool) == 1
			}, time.Second, 10*time.Millisecond)

			createdCount := 0
			originalCreate := claim.DefaultCreateSandbox
			claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				createdCount++
				// The initial create must already carry the claim's probes and policy.
				assert.Equal(t, []v1alpha1.Probe{probe}, sbx.Spec.Probes)
				assert.Equal(t, policy, sbx.Spec.AutoPausePolicy)
				assert.Equal(t, "true", sbx.Labels[v1alpha1.LabelSandboxIsClaimed])
				assert.NotEmpty(t, sbx.Annotations[v1alpha1.AnnotationLock])
				if sbx.Name == "" {
					sbx.Name = sbx.GenerateName + rand.String(5)
				}
				created, err := originalCreate(ctx, sbx, c)
				if err != nil {
					return nil, err
				}
				created.Status.Phase = v1alpha1.SandboxRunning
				created.Status.Conditions = []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}
				created.Status.PodInfo = v1alpha1.PodInfo{PodIP: "1.2.3.4"}
				return created, c.Status().Update(ctx, created)
			}
			t.Cleanup(func() { claim.DefaultCreateSandbox = originalCreate })
			opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
				Namespace: "default", Template: template, User: "test-user",
				ProbeUpdatesEnabled: tt.probeUpdatesEnabled, CreateOnNoStock: tt.createOnNoStock,
				Probes: []v1alpha1.Probe{probe}, AutoPausePolicy: policy,
				WaitReadyTimeout: time.Second,
			})
			require.NoError(t, err)
			limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
			quota := newAdmissionQuotaTracker(t, 0)
			if tt.quotaDenied {
				opts.Admission = quota.admission()
			}
			claimed, metrics, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, limiter)
			if tt.wantNoAvailable || tt.wantErr != "" {
				require.Error(t, err)
				if tt.wantNoAvailable {
					var retriable claim.RetriableError
					require.ErrorAs(t, err, &retriable)
				} else {
					require.ErrorContains(t, err, tt.wantErr)
				}
				assert.Nil(t, claimed)
				assert.Zero(t, createdCount)
				if tt.quotaDenied {
					assert.Equal(t, managererrors.ErrorQuotaExceeded, managererrors.GetErrCode(err))
					assert.Len(t, quota.acquireCalls(), 1)
					assert.False(t, limiter.Allow(), "creation limit must be consumed before admission")
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, claimed)
				if tt.wantCreate {
					assert.Equal(t, infra.LockTypeCreate, metrics.LockType)
					assert.NotEqual(t, candidate.Name, claimed.GetName())
					assert.Equal(t, 1, createdCount)
				} else {
					assert.Equal(t, infra.LockTypeUpdate, metrics.LockType)
					assert.Equal(t, candidate.Name, claimed.GetName())
					assert.Zero(t, createdCount)
				}
				stored := &v1alpha1.Sandbox{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: claimed.GetNamespace(), Name: claimed.GetName()}, stored))
				assert.Equal(t, []v1alpha1.Probe{probe}, stored.Spec.Probes)
				assert.Equal(t, policy, stored.Spec.AutoPausePolicy)
			}
			if tt.wantCreate || tt.wantNoAvailable || tt.wantErr != "" {
				unchanged := &v1alpha1.Sandbox{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(candidate), unchanged))
				assert.Equal(t, before, unchanged, "ineligible pool candidate must remain unchanged")
			}
		})
	}
}

//goland:noinspection GoDeprecation
func TestInfra_ClaimSandbox(t *testing.T) {
	utestutils.InitLogOutput()
	provider := sdktrace.NewTracerProvider()
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	tracer := provider.Tracer("test")

	origCreateSandbox := claim.DefaultCreateSandbox
	claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if sbx.Name == "" && sbx.GenerateName != "" {
			sbx.Name = sbx.GenerateName + rand.String(5)
		}
		sbx.UID = types.UID(uuid.NewString())
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
			PodInfo: v1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		}
		err = c.Status().Update(ctx, created)
		if err != nil {
			return nil, err
		}
		return created, nil
	}
	t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

	opts := testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:    1,
			Exited: true,
		},
		RunCommandImmediately: true,
	}
	server := testutils.NewTestRuntimeServer(opts)
	defer server.Close()
	existTemplate := "test-template"
	user := "test-user"

	tmpl := v1alpha1.EmbeddedSandboxTemplate{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main",
						Image: "old-image",
					},
				},
			},
		},
	}

	// Test cases
	tests := []struct {
		name          string
		available     int
		infraOptions  config.SandboxManagerOptions
		options       infra.CreateSandboxOptions
		preProcess    func(t *testing.T, infra *Infra)
		claimCtx      func(parent context.Context) context.Context
		preModifier   func(sbx *v1alpha1.Sandbox, infra *Infra)
		postCheck     func(t *testing.T, sbx *Sandbox)
		expectError   string
		expectCause   error
		expectRetries *int
		errorCheck    func(t *testing.T, c client.Client)
	}{
		{
			name:      "claim syncs owner to pod label",
			available: 2,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, user, sbx.GetPodLabels()[v1alpha1.AnnotationOwner])
				assert.Equal(t, v1alpha1.ClaimMethodHotStart, sbx.GetLabels()[v1alpha1.LabelSandboxClaimMethod])
			},
		},
		{
			name:      "claim with no template",
			available: 1,
			options: infra.CreateSandboxOptions{
				User: user,
			},
			expectError: "template is required",
		},
		{
			name:      "claim with no user",
			available: 1,
			options: infra.CreateSandboxOptions{
				Source: existTemplate,
			},
			expectError: "user is required",
		},
		{
			name:      "claim with invalid owner label value",
			available: 1,
			options: infra.CreateSandboxOptions{
				User:   "invalid owner",
				Source: existTemplate,
			},
			expectError: "invalid owner",
		},
		{
			name:      "claim with no available pods",
			available: 0,
			options: infra.CreateSandboxOptions{
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(false)},
				User:       user,
				Source:     existTemplate,
			},
			expectError: "no stock",
		},
		{
			name:      "claim with metadata",
			available: 2,
			options: infra.CreateSandboxOptions{
				User:       user,
				Source:     existTemplate,
				Metadata:   map[string]string{"test-annotation": "test-value"},
				OpenKruise: infra.OpenKruiseCreateOptions{Labels: map[string]string{"team": "alpha"}},
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, "test-value", sbx.GetAnnotations()["test-annotation"])
				assert.JSONEq(t, `{"labels":["team"]}`, sbx.GetAnnotations()[v1alpha1.AnnotationUpdatedMetadataInClaim])
			},
		},
		{
			name:      "all locked",
			available: 10,
			options: infra.CreateSandboxOptions{
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(false)},
				User:       user,
				Source:     existTemplate,
			},
			preModifier: func(sbx *v1alpha1.Sandbox, infra *Infra) {
				sbx.Annotations[v1alpha1.AnnotationLock] = "XX"
			},
			expectError: "no candidate",
		},
		{
			name:      "claim with inplace update",
			available: 1,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
				OpenKruise: infra.OpenKruiseCreateOptions{
					InplaceUpdate: &infra.InplaceUpdateOptions{Image: "new-image"},
				},
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, "new-image", sbx.Spec.Template.Spec.Containers[0].Image)
				metrics := GetMetricsFromSandbox(t, sbx)
				assert.Greater(t, metrics.WaitReady, time.Duration(0))
			},
		},
		{
			name:      "claim with resource resize",
			available: 1,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
				OpenKruise: infra.OpenKruiseCreateOptions{
					InplaceUpdate: &infra.InplaceUpdateOptions{
						Requests: map[string]string{"cpu": "1", "memory": "768Mi"},
						Limits:   map[string]string{"cpu": "1", "memory": "768Mi"},
					},
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox, infra *Infra) {
				reqCPU := resource.MustParse("500m")
				reqMem := resource.MustParse("512Mi")
				sbx.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    reqCPU,
						corev1.ResourceMemory: reqMem,
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    reqCPU,
						corev1.ResourceMemory: reqMem,
					},
				}
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				metrics := GetMetricsFromSandbox(t, sbx)
				assert.Greater(t, metrics.WaitReady, time.Duration(0))
				container := sbx.Spec.Template.Spec.Containers[0]
				assert.Equal(t, resource.MustParse("1"), container.Resources.Requests[corev1.ResourceCPU])
				assert.Equal(t, resource.MustParse("768Mi"), container.Resources.Requests[corev1.ResourceMemory])
				assert.Equal(t, resource.MustParse("1"), container.Resources.Limits[corev1.ResourceCPU])
				assert.Equal(t, resource.MustParse("768Mi"), container.Resources.Limits[corev1.ResourceMemory])
			},
		},
		{
			name:      "claim with qos breaking resource resize rejected",
			available: 1,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
				OpenKruise: infra.OpenKruiseCreateOptions{
					CreateOnNoStock: ptr.To(false),
					InplaceUpdate: &infra.InplaceUpdateOptions{
						Limits: map[string]string{"cpu": "1", "memory": "1Gi"},
					},
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox, infra *Infra) {
				reqCPU := resource.MustParse("500m")
				reqMem := resource.MustParse("512Mi")
				sbx.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    reqCPU,
						corev1.ResourceMemory: reqMem,
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    reqCPU,
						corev1.ResourceMemory: reqMem,
					},
				}
			},
			expectError: "QoS class",
		},
		{
			name:      "claim with csi mount",
			available: 1,
			options: infra.CreateSandboxOptions{
				User:          user,
				Source:        existTemplate,
				CreateTimeout: 500 * time.Millisecond,
				InitRuntime:   &infra.InitRuntimeOptions{},
				Mounts:        []infra.MountConfig{{VolumeID: "test-volume", MountPath: "/mnt/data"}},
			},
			preProcess: createTestMountVolume,
			preModifier: func(sbx *v1alpha1.Sandbox, infra *Infra) {
				sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = server.URL
				sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = runtime.AccessToken
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				metrics := GetMetricsFromSandbox(t, sbx)
				assert.Greater(t, metrics.InitRuntime, time.Duration(0))
				assert.Greater(t, metrics.CSIMount, time.Duration(0))
				assert.JSONEq(t, `[{"pvName":"test-volume","mountPath":"/mnt/data"}]`, sbx.GetAnnotations()[v1alpha1.AnnotationCSIVolumeConfig])
				assert.Equal(t, server.URL, sbx.GetAnnotations()[v1alpha1.AnnotationRuntimeURL])
			},
		},
		{
			name:      "claim with out-dated cache",
			available: 1,
			options: infra.CreateSandboxOptions{
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(false)},
				User:       user,
				Source:     existTemplate,
			},
			preModifier: func(sbx *v1alpha1.Sandbox, infra *Infra) {
				sbx.UID = types.UID(uuid.NewString())
				sbx = sbx.DeepCopy()
				sbx.ResourceVersion = "100"
				expectations.ResourceVersionExpectationExpect(sbx)
			},
			expectError: "no candidate",
		},
		{
			name:      "candidate picked by another request",
			available: 10,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
			},
			preModifier: func(sbx *v1alpha1.Sandbox, infra *Infra) {
				if sbx.Name == "sbx-3" {
					return
				}
				infra.pickCache.Store(client.ObjectKeyFromObject(sbx).String(), struct{}{})
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, "sbx-3", sbx.GetName())
			},
		},
		{
			name:      "all candidate are picked",
			available: 2,
			options: infra.CreateSandboxOptions{
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(false)},
				User:       user,
				Source:     existTemplate,
			},
			preModifier: func(sbx *v1alpha1.Sandbox, infra *Infra) {
				infra.pickCache.Store(client.ObjectKeyFromObject(sbx).String(), struct{}{})
			},
			expectError: "all candidates are picked",
		},
		{
			name:      "create on no stock",
			available: 0,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
			},
			preProcess: func(t *testing.T, infra *Infra) {
				sbs := v1alpha1.SandboxSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      existTemplate,
						Namespace: "default",
					},
					Spec: v1alpha1.SandboxSetSpec{
						EmbeddedSandboxTemplate: tmpl,
					},
				}
				err := infra.Cache.GetClient().Create(t.Context(), &sbs)
				require.NoError(t, err)
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, tmpl.Template.Spec.Containers[0].Name, sbx.Spec.Template.Spec.Containers[0].Name)
				assert.Equal(t, v1alpha1.ClaimMethodColdStart, sbx.GetLabels()[v1alpha1.LabelSandboxClaimMethod])
			},
		},
		{
			name:      "create on no stock without sandboxset honors claim deadline",
			available: 0,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
			},
			expectError: "cannot create new sandbox",
			expectCause: context.DeadlineExceeded,
		},
		{
			name:      "create on no stock with inplace update",
			available: 0,
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
				OpenKruise: infra.OpenKruiseCreateOptions{
					InplaceUpdate: &infra.InplaceUpdateOptions{Image: "new-image"},
				},
			},
			preProcess: func(t *testing.T, infra *Infra) {
				sbs := v1alpha1.SandboxSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      existTemplate,
						Namespace: "default",
					},
					Spec: v1alpha1.SandboxSetSpec{
						EmbeddedSandboxTemplate: tmpl,
					},
				}
				err := infra.Cache.GetClient().Create(t.Context(), &sbs)
				require.NoError(t, err)
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, "new-image", sbx.Spec.Template.Spec.Containers[0].Image)
			},
		},
		{
			name: "failed to get worker: timeout",
			infraOptions: config.SandboxManagerOptions{
				MaxClaimWorkers: 1,
			},
			preProcess: func(t *testing.T, infra *Infra) {
				infra.claimLockChannel <- struct{}{}
			},
			options: infra.CreateSandboxOptions{
				User:   user,
				Source: existTemplate,
			},
			expectError: "context canceled before getting a free claim worker: context deadline exceeded",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.options.CreateTimeout <= 0 {
				if tt.options.OpenKruise.InplaceUpdate != nil && tt.available > 0 {
					tt.options.CreateTimeout = 2 * time.Second
				} else {
					tt.options.CreateTimeout = 50 * time.Millisecond
				}
			}
			testInfra, fc := NewTestInfra(t, tt.infraOptions)
			if tt.available > 0 {
				// Pool-selection cases require a visible template so their short
				// claim deadlines exercise selection rather than cache propagation.
				require.NoError(t, fc.Create(t.Context(), sandboxSetForTest(existTemplate, "default")))
			}
			now := metav1.Now()
			for i := 0; i < tt.available; i++ {
				sbx := &v1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("sbx-%d", i),
						Namespace: "default",
						Labels: map[string]string{
							v1alpha1.LabelSandboxTemplate:        existTemplate,
							agentsv1alpha1.LabelSandboxIsClaimed: "false",
						},
						CreationTimestamp: now,
						UID:               types.UID(uuid.NewString()),
						Annotations:       map[string]string{},
						OwnerReferences:   GetSbsOwnerReference(),
					},
					Spec: v1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: tmpl,
					},
					Status: v1alpha1.SandboxStatus{
						Phase: v1alpha1.SandboxRunning,
						Conditions: []metav1.Condition{
							{
								Type:   string(v1alpha1.SandboxConditionReady),
								Status: metav1.ConditionTrue,
							},
						},
						PodInfo: v1alpha1.PodInfo{
							PodIP: "1.2.3.4",
						},
					},
				}
				if tt.preModifier != nil {
					tt.preModifier(sbx, testInfra)
				}
				CreateSandboxWithStatus(t, fc, sbx)
				require.Eventually(t, func() bool {
					var got v1alpha1.Sandbox
					return fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}, &got) == nil
				}, 100*time.Millisecond, 5*time.Millisecond)
			}

			if tt.preProcess != nil {
				tt.preProcess(t, testInfra)
			}
			// For tests with InplaceUpdate and available sandboxes (LockTypeUpdate),
			// simulate the controller processing the in-place update by setting
			// the InplaceUpdate condition to True/Succeeded.
			if tt.options.OpenKruise.InplaceUpdate != nil && tt.available > 0 {
				// Register available sandboxes as wait reconcile keys so the
				// mock manager's wait simulation goroutine (500ms tick) will
				// periodically reconcile them and resolve wait entries once
				// the simulated controller updates the status.
				if c, ok := testInfra.Cache.(*cachetest.Cache); ok {
					if mgr := c.GetMockManager(); mgr != nil {
						for i := 0; i < tt.available; i++ {
							mgr.AddWaitReconcileKey(&v1alpha1.Sandbox{
								ObjectMeta: metav1.ObjectMeta{
									Name:      fmt.Sprintf("sbx-%d", i),
									Namespace: "default",
								},
							})
						}
					}
				}
				simulateInplaceUpdateController(t.Context(), fc)
			}
			claimCtx := t.Context()
			if tt.claimCtx != nil {
				claimCtx = tt.claimCtx(t.Context())
			}
			claimCtx, span := tracer.Start(claimCtx, tracing.SpanManagerClaimSandbox)
			sbx, metrics, err := testInfra.claimSandbox(claimCtx, createOptions{CreateSandboxOptions: tt.options})
			span.End()
			attrs := span.(sdktrace.ReadOnlySpan).Attributes()
			assert.Contains(t, attrs, attribute.String(tracing.AttrClaimLockType, string(metrics.LockType)))
			assert.Contains(t, attrs, attribute.Int(tracing.AttrClaimRetries, metrics.Retries))
			assert.Contains(t, attrs, attribute.Float64(tracing.AttrClaimDuration, metrics.Total.Seconds()))
			if err == nil && tt.available == 0 {
				require.Equal(t, []infra.SandboxCreationResult{{UID: string(sbx.UID), Namespace: sbx.GetNamespace(), Ready: true}}, metrics.CreationResults)
			} else {
				assert.Empty(t, metrics.CreationResults, "pool hits and pre-create failures produce no creation outcomes")
			}
			if tt.expectRetries != nil {
				assert.Equal(t, *tt.expectRetries, metrics.Retries)
			}
			if tt.expectError != "" {
				assert.Empty(t, metrics.ClaimResults, "a failure before binding produces no instance claim fact")
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				if tt.expectCause != nil {
					assert.ErrorIs(t, err, tt.expectCause)
				}
				if tt.errorCheck != nil {
					tt.errorCheck(t, fc)
				}
			} else {
				require.NoError(t, err)
				assert.NoError(t, metrics.LastError,
					"a successful claim must not carry an error recorded by an earlier attempt")
				require.NotNil(t, sbx)
				require.Len(t, metrics.ClaimResults, 1)
				result := metrics.ClaimResults[0]
				assert.Equal(t, string(sbx.UID), result.UID)
				assert.Equal(t, sandboxmetrics.ClaimResultSuccess, result.Result)
				assert.Equal(t, sbx.Describe().OpenKruise.ClaimMethod, result.Method)
				assert.Equal(t, sbx.GetNamespace(), result.Namespace)
				assert.GreaterOrEqual(t, result.Duration, time.Duration(0))
				persisted := &v1alpha1.Sandbox{}
				require.NoError(t, fc.Get(t.Context(), client.ObjectKey{Namespace: sbx.GetNamespace(), Name: sbx.GetName()}, persisted))
				assert.Equal(t, ControlPlaneSourceOrDefault(tt.options.ControlPlaneSource), persisted.Labels[v1alpha1.LabelSandboxSource])
				native := sbx
				annotations := native.GetAnnotations()
				assert.NotEmpty(t, annotations[v1alpha1.AnnotationLock])
				assert.Equal(t, tt.options.User, annotations[v1alpha1.AnnotationOwner])
				metricsStr, err := json.Marshal(metrics)
				require.NoError(t, err)
				annotations[metricsAnnotationKey] = string(metricsStr)
				native.SetAnnotations(annotations)
				if tt.postCheck != nil {
					tt.postCheck(t, native)
				}
				_, ok := testInfra.pickCache.Load(client.ObjectKeyFromObject(native.Sandbox).String())
				assert.False(t, ok)
			}
		})
	}
}

//goland:noinspection GoDeprecation
func TestClaimSandboxFailed(t *testing.T) {
	opts := testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:      1,
			ExitCode: 1, // returns an error
			Exited:   true,
		},
		RunCommandImmediately: true,
	}
	server := testutils.NewTestRuntimeServer(opts)
	defer server.Close()
	existTemplate := "test-template"

	// Test cases
	existingShutdownTime := metav1.NewTime(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC))
	tests := []struct {
		name                   string
		options                claim.Options
		preModifier            func(sbx *v1alpha1.Sandbox)
		expectError            string
		expectClaimMethod      string
		expectDeleted          bool
		expectShutdown         bool
		expectExistingShutdown *metav1.Time
		getContext             func() context.Context
	}{
		{
			name: "start container failed, reserved",
			options: claim.Options{
				User:                    "test-user",
				Template:                existTemplate,
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxForever),
				InplaceUpdate: &config.InplaceUpdateOptions{
					Image: "new-image",
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(v1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
						Reason: v1alpha1.SandboxReadyReasonStartContainerFailed,
					},
				}
			},
			expectError:       "sandbox startup failed (reason=StartContainerFailed)",
			expectClaimMethod: v1alpha1.ClaimMethodHotStart,
		},
		{
			name: "start container failed, reserved forever keeps existing shutdown time",
			options: claim.Options{
				User:                    "test-user",
				Template:                existTemplate,
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxForever),
				InplaceUpdate: &config.InplaceUpdateOptions{
					Image: "new-image",
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				sbx.Spec.ShutdownTime = existingShutdownTime.DeepCopy()
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(v1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
						Reason: v1alpha1.SandboxReadyReasonStartContainerFailed,
					},
				}
			},
			expectError:            "sandbox startup failed (reason=StartContainerFailed)",
			expectExistingShutdown: &existingShutdownTime,
		},
		{
			name: "start container failed, reserved for duration",
			options: claim.Options{
				User:                    "test-user",
				Template:                existTemplate,
				ReserveFailedSandboxFor: ptr.To(time.Hour),
				InplaceUpdate: &config.InplaceUpdateOptions{
					Image: "new-image",
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(v1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
						Reason: v1alpha1.SandboxReadyReasonStartContainerFailed,
					},
				}
			},
			expectError:    "sandbox startup failed (reason=StartContainerFailed)",
			expectShutdown: true,
		},
		{
			name: "start container failed, not reserved",
			options: claim.Options{
				User:                    "test-user",
				Template:                existTemplate,
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
				InplaceUpdate: &config.InplaceUpdateOptions{
					Image: "new-image",
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(v1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
						Reason: v1alpha1.SandboxReadyReasonStartContainerFailed,
					},
				}
			},
			expectError:   "sandbox startup failed (reason=StartContainerFailed)",
			expectDeleted: true,
		},
		{
			name: "csi mount failed, reserved",
			options: claim.Options{
				User:                    "test-user",
				Template:                existTemplate,
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxForever),
				InitRuntime:             &config.InitRuntimeOptions{},
				CSIMount: &config.CSIMountOptions{
					MountOptionList: []config.MountConfig{
						{
							PublishRequest: &csi.NodePublishVolumeRequest{VolumeId: "test-volume", TargetPath: "/mnt/data"},
						},
					},
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = server.URL
				sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = runtime.AccessToken
			},
			expectError: "command failed",
		},
		{
			name: "csi mount failed, not reserved",
			options: claim.Options{
				User:                    "test-user",
				Template:                existTemplate,
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
				InitRuntime:             &config.InitRuntimeOptions{},
				CSIMount: &config.CSIMountOptions{
					MountOptionList: []config.MountConfig{
						{
							PublishRequest: &csi.NodePublishVolumeRequest{VolumeId: "test-volume", TargetPath: "/mnt/data"},
						},
					},
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = server.URL
				sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = runtime.AccessToken
			},
			expectError:   "command failed",
			expectDeleted: true,
		},
		{
			name: "context canceled",
			options: claim.Options{
				User:     "test-user",
				Template: existTemplate,
			},
			getContext: func() context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			expectError: "context canceled",
		},
		{
			name: "no ip",
			options: claim.Options{
				User:     "test-user",
				Template: existTemplate,
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.PodInfo.PodIP = ""
			},
			expectError: "no candidate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.options.ClaimTimeout = 100 * time.Millisecond
			testInfra, fc := NewTestInfra(t)
			name := "test-sbx"
			sbx := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxTemplate: existTemplate,
					},
					Annotations:       map[string]string{},
					UID:               types.UID(uuid.NewString()),
					OwnerReferences:   GetSbsOwnerReference(),
					CreationTimestamp: metav1.Now(),
				},
				Spec: v1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "main",
										Image: "old-image",
									},
								},
							},
						},
					},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
					PodInfo: v1alpha1.PodInfo{
						PodIP: "1.2.3.4",
					},
				},
			}
			if tt.preModifier != nil {
				tt.preModifier(sbx)
			}
			state, reason := pkgutils.GetSandboxState(sbx)
			require.Equal(t, sandboxstate.Available, state, reason)
			CreateSandboxWithStatus(t, fc, sbx)
			require.Eventually(t, func() bool {
				var got v1alpha1.Sandbox
				return fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}, &got) == nil
			}, 100*time.Millisecond, 5*time.Millisecond)
			var ctx context.Context
			if tt.getContext == nil {
				ctx = t.Context()
			} else {
				ctx = tt.getContext()
			}
			opts, err := claim.ValidateAndInitClaimOptions(tt.options)
			require.NoError(t, err)
			_, claimMetrics, err := claim.TryClaimSandbox(ctx, opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)
			if tt.name == "context canceled" || tt.name == "no ip" {
				assert.Empty(t, claimMetrics.ClaimResults)
			} else {
				require.Len(t, claimMetrics.ClaimResults, 1)
				assert.Equal(t, string(sbx.UID), claimMetrics.ClaimResults[0].UID)
				assert.Equal(t, v1alpha1.ClaimMethodHotStart, claimMetrics.ClaimResults[0].Method)
				assert.Equal(t, sandboxmetrics.ClaimResultFailure, claimMetrics.ClaimResults[0].Result)
			}
			got := &v1alpha1.Sandbox{}
			err = fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: name}, got)
			if tt.expectDeleted {
				assert.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			if tt.expectClaimMethod != "" {
				assert.Equal(t, tt.expectClaimMethod, got.Labels[v1alpha1.LabelSandboxClaimMethod])
			}
			if tt.expectShutdown {
				require.NotNil(t, got.Spec.ShutdownTime)
				assert.WithinDuration(t, time.Now().Add(time.Hour), got.Spec.ShutdownTime.Time, 5*time.Second)
				assert.Equal(t, v1alpha1.True, got.Labels[v1alpha1.LabelSandboxReservedFailed])
			} else if tt.expectExistingShutdown != nil {
				require.NotNil(t, got.Spec.ShutdownTime)
				assert.True(t, got.Spec.ShutdownTime.Time.Equal(tt.expectExistingShutdown.Time))
				assert.Equal(t, v1alpha1.True, got.Labels[v1alpha1.LabelSandboxReservedFailed])
			} else {
				assert.Nil(t, got.Spec.ShutdownTime)
				if tt.options.ReserveFailedSandboxFor != nil && *tt.options.ReserveFailedSandboxFor == consts.ReserveFailedSandboxForever {
					assert.Equal(t, v1alpha1.True, got.Labels[v1alpha1.LabelSandboxReservedFailed])
				}
			}
		})
	}
}

func TestClearFailedSandboxReserveUpdateFailureDeletesSandbox(t *testing.T) {
	tests := []struct {
		name       string
		reserveFor time.Duration
	}{
		{
			name:       "reserve forever falls back to delete",
			reserveFor: consts.ReserveFailedSandboxForever,
		},
		{
			name:       "reserve for duration falls back to delete",
			reserveFor: time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sbx := createTestSandboxWithDefaults("test-sbx", "default")
			sbx.UID = "test-uid"
			testCache, fc := newRetryUpdateTestCache(t, sbx, sbx.DeepCopy(), func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*v1alpha1.Sandbox); ok {
					return apierrors.NewInternalError(errors.New("reserve update failed"))
				}
				return c.Update(ctx, obj, opts...)
			})

			clearFailedSandbox(t.Context(), AsSandbox(sbx, testCache), errors.New("claim failed"), ptr.To(tt.reserveFor), nil, "")

			got := &v1alpha1.Sandbox{}
			err := fc.Get(t.Context(), client.ObjectKeyFromObject(sbx), got)
			assert.True(t, apierrors.IsNotFound(err))
		})
	}
}

func TestValidateAndInitClaimOptions_ResourceResize(t *testing.T) {
	tests := []struct {
		name        string
		resources   *config.InplaceUpdateResourcesOptions
		expectError string
	}{
		{
			name: "zero cpu request rejected",
			resources: &config.InplaceUpdateResourcesOptions{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")},
			},
			expectError: "target cpu must be a positive value",
		},
		{
			name: "zero memory limit rejected",
			resources: &config.InplaceUpdateResourcesOptions{
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("0")},
			},
			expectError: "target memory must be a positive value",
		},
		{
			name: "positive cpu and memory accepted",
			resources: &config.InplaceUpdateResourcesOptions{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			},
		},
		{
			name: "cpu request exceeding limit rejected",
			resources: &config.InplaceUpdateResourcesOptions{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
			expectError: "target cpu request 2 must not exceed limit 1",
		},
		{
			name: "memory request exceeding limit rejected",
			resources: &config.InplaceUpdateResourcesOptions{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			},
			expectError: "target memory request 1Gi must not exceed limit 512Mi",
		},
		{
			name: "unknown request resource rejected",
			resources: &config.InplaceUpdateResourcesOptions{
				Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			},
			expectError: "resources nvidia.com/gpu are not supported for in-place resize",
		},
		{
			name: "unknown limit resource rejected",
			resources: &config.InplaceUpdateResourcesOptions{
				Limits: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
			},
			expectError: "resources ephemeral-storage are not supported for in-place resize",
		},
		{
			name: "multiple unknown resources all listed",
			resources: &config.InplaceUpdateResourcesOptions{
				Requests: corev1.ResourceList{
					"nvidia.com/gpu": resource.MustParse("1"),
					"hugepages-2Mi":  resource.MustParse("1Gi"),
				},
			},
			expectError: "resources hugepages-2Mi, nvidia.com/gpu are not supported for in-place resize",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := claim.ValidateAndInitClaimOptions(claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Resources: tt.resources,
				},
			})
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				// Validation failures are client input errors and must carry
				// CodeBadRequest so the E2B API maps them to HTTP 400. The engine
				// returns its own *claim.Error, so classify it with the engine's
				// helper rather than managererrors.GetErrCode.
				assert.Equal(t, claim.CodeBadRequest, claim.GetErrCode(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateAndInitClaimOptions_InplaceUpdateValidation(t *testing.T) {
	tests := []struct {
		name        string
		opts        claim.Options
		expectError string
	}{
		{
			name: "inplace update requires image or resources",
			opts: claim.Options{
				User:          "u",
				Template:      "t",
				InplaceUpdate: &config.InplaceUpdateOptions{},
			},
			expectError: "requires at least one of image or resources",
		},
		{
			name: "resources require requests or limits",
			opts: claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Resources: &config.InplaceUpdateResourcesOptions{},
				},
			},
			expectError: "resources must specify at least one of requests or limits",
		},
		{
			name: "negative cpu request rejected",
			opts: claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Resources: &config.InplaceUpdateResourcesOptions{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("-1")},
					},
				},
			},
			expectError: "target cpu must be a positive value",
		},
		{
			name: "negative memory request rejected",
			opts: claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Resources: &config.InplaceUpdateResourcesOptions{
						Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("-1")},
					},
				},
			},
			expectError: "target memory must be a positive value",
		},
		{
			name: "cpu limit only is allowed",
			opts: claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Resources: &config.InplaceUpdateResourcesOptions{
						Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
				},
			},
		},
		{
			name: "memory limit only is allowed",
			opts: claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Resources: &config.InplaceUpdateResourcesOptions{
						Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
					},
				},
			},
		},
		{
			name: "image only is allowed",
			opts: claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Image: "nginx:stable",
				},
			},
		},
		{
			name: "cpu with memory is allowed",
			opts: claim.Options{
				User:     "u",
				Template: "t",
				InplaceUpdate: &config.InplaceUpdateOptions{
					Resources: &config.InplaceUpdateResourcesOptions{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := claim.ValidateAndInitClaimOptions(tt.opts)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestTryClaimSandbox_CreateOnNoStockRateLimitExceeded(t *testing.T) {
	utestutils.InitLogOutput()

	limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
	require.True(t, limiter.Allow(), "test setup must exhaust the create limiter before claiming")

	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{})

	template := "test-template"

	sbs := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      template,
			Namespace: "default",
		},
		Spec: v1alpha1.SandboxSetSpec{
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "main",
								Image: "test-image",
							},
						},
					},
				},
			},
		},
	}
	err := fc.Create(t.Context(), sbs)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{Name: template})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
		Template:        template,
		User:            "test-user",
		CreateOnNoStock: true,
	})
	require.NoError(t, err)

	sbx, claimMetrics, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, limiter)
	assert.Empty(t, claimMetrics.ClaimResults)

	assert.Nil(t, sbx, "sandbox should be nil when rate limited")
	require.Error(t, err, "should return error when rate limited")
	assert.Contains(t, err.Error(), "sandbox creation is not allowed by rate limiter", "error should indicate rate limit")
	assert.Contains(t, err.Error(), template, "error should contain template name")
}

// TestTryClaimSandbox_LockConflict tests the error handling in claim.TryClaimSandbox when
// performLockSandbox fails (claim.go lines 168-179). It verifies:
// - Conflict error: ResourceVersionExpectation is set and a claim.RetriableError is returned.
// - Unknown outcome: a terminal error is returned without modifying expectations.
//
//goland:noinspection GoDeprecation
func TestTryClaimSandbox_LockConflict(t *testing.T) {
	utestutils.InitLogOutput()
	existTemplate := "test-template"
	user := "test-user"

	tests := []struct {
		name              string
		updateError       error
		expectRetriable   bool
		verifyExpectation bool
	}{
		{
			name: "conflict error sets expectation and returns retriable error",
			updateError: apierrors.NewConflict(
				schema.GroupResource{Group: "agents.kruise.io", Resource: "sandboxes"},
				"test-sbx",
				fmt.Errorf("the object has been modified"),
			),
			expectRetriable:   true,
			verifyExpectation: true,
		},
		{
			name:              "unknown outcome keeps the update error without setting expectation",
			updateError:       apierrors.NewInternalError(errors.New("could not confirm update for test-sbx")),
			expectRetriable:   false,
			verifyExpectation: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build scheme
			scheme := k8sruntime.NewScheme()
			utilruntime.Must(clientgoscheme.AddToScheme(scheme))
			utilruntime.Must(v1alpha1.AddToScheme(scheme))

			// Build fake client with custom Update interceptor that returns the specified error for Sandbox updates.
			// This simulates a conflict (or other error) during the lock step without affecting Create or Status updates.
			updateErr := tt.updateError
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for _, idx := range infracache.GetIndexFuncs() {
				builder = builder.WithIndex(idx.Obj, idx.FieldName, idx.Extract)
			}
			builder = builder.WithStatusSubresource(
				&v1alpha1.Sandbox{},
				&v1alpha1.SandboxSet{},
			)
			builder = builder.WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*v1alpha1.Sandbox); ok {
						return updateErr
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			fc := builder.Build()

			// Build cache using MockManager
			mgrBuilder, err := controllers.NewMockManagerBuilder(t)
			require.NoError(t, err)
			mgr := mgrBuilder.
				WithScheme(scheme).
				WithClient(fc).
				WithWaitSimulation().
				Build()
			testCache, err := infracache.NewCache(mgr, false)
			require.NoError(t, err)
			mgr.SetWaitHooks(testCache.GetWaitHooks())

			infraInst := newInfraWithCache(t, &cachetest.Cache{Cache: testCache}, fc)

			// Create a sandbox in available state
			sbx := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sbx",
					Namespace: "default",
					UID:       types.UID(uuid.NewString()),
					Labels: map[string]string{
						v1alpha1.LabelSandboxTemplate:  existTemplate,
						v1alpha1.LabelSandboxIsClaimed: "false",
					},
					CreationTimestamp: metav1.Now(),
					Annotations:       map[string]string{},
					OwnerReferences:   GetSbsOwnerReference(),
				},
				Spec: v1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "main",
										Image: "test-image",
									},
								},
							},
						},
					},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
					PodInfo: v1alpha1.PodInfo{
						PodIP: "1.2.3.4",
					},
				},
			}
			CreateSandboxWithStatus(t, fc, sbx)
			require.Eventually(t, func() bool {
				var got v1alpha1.Sandbox
				return fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}, &got) == nil
			}, 100*time.Millisecond, 5*time.Millisecond)

			// Clean up expectation state for this sandbox before the test
			expectations.ResourceVersionExpectationDelete(sbx)

			// Prepare claim options
			claimOpts, err := claim.ValidateAndInitClaimOptions(claim.Options{
				User:         user,
				Template:     existTemplate,
				ClaimTimeout: 100 * time.Millisecond,
			})
			require.NoError(t, err)

			// Call claim.TryClaimSandbox — performLockSandbox will fail with the injected error
			_, claimMetrics, claimErr := claim.TryClaimSandbox(t.Context(), claimOpts, &infraInst.pickCache, infraInst.Cache, infraInst.claimLockChannel, infraInst.createLimiter)
			assert.Empty(t, claimMetrics.ClaimResults, "a lock failure means no real bound claim")

			// Verify error is returned
			require.Error(t, claimErr)
			assert.Contains(t, claimErr.Error(), tt.updateError.Error())
			assert.ErrorIs(t, claimErr, tt.updateError)

			// Verify error type (retriable or not)
			var retryErr claim.RetriableError
			if tt.expectRetriable {
				assert.True(t, errors.As(claimErr, &retryErr), "error should be a claim.RetriableError")
			} else {
				assert.False(t, errors.As(claimErr, &retryErr), "error should not be a claim.RetriableError")
			}

			// Verify expectation state
			if tt.verifyExpectation {
				// After conflict error, expectation should be set (unsatisfied) for the sandbox's UID
				assert.False(t, expectations.ResourceVersionExpectationSatisfied(sbx),
					"expectation should be unsatisfied after conflict error")
			} else {
				// For non-conflict errors, no expectation should be set
				assert.True(t, expectations.ResourceVersionExpectationSatisfied(sbx),
					"expectation should not be set for non-conflict error")
			}

			// Clean up expectation state
			expectations.ResourceVersionExpectationDelete(sbx)
		})
	}
}

func TestInfraClaimSandboxWarmPoolConflict(t *testing.T) {
	for _, tt := range []struct {
		name             string
		conflicts        int
		cancelOnConflict bool
		wantErr          string
	}{
		{name: "repick after five conflicts", conflicts: 5},
		{name: "stop at the shared attempt limit", conflicts: 10, wantErr: "failed to lock sandbox"},
		{name: "cancel before the next pick", conflicts: 1, cancelOnConflict: true, wantErr: "context canceled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const template = "warm-pool"
				testCache, fc, err := cachetest.NewTestCache(t)
				require.NoError(t, err)
				for n := 0; n <= tt.conflicts; n++ {
					createAvailableSandboxForFailureRecord(t, fc, template, func(sbx *v1alpha1.Sandbox) {
						sbx.Name = fmt.Sprintf("warm-%d", n)
						t.Cleanup(func() { expectations.ResourceVersionExpectationDelete(sbx) })
					})
				}
				claimCtx, cancel := context.WithCancel(t.Context())
				defer cancel()
				seen := make(map[string]bool)
				// Use the real cached revision lookup without a SandboxSet.
				pool := cachetest.InterceptClient(testCache.Cache, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						require.False(t, seen[obj.GetName()], "must skip the stale version after a conflict")
						seen[obj.GetName()] = true
						if len(seen) <= tt.conflicts {
							if tt.cancelOnConflict {
								cancel()
							}
							return apierrors.NewConflict(v1alpha1.Resource("sandboxes"), obj.GetName(), errors.New("modified"))
						}
						return c.Update(ctx, obj, opts...)
					},
				})
				backend := newInfraWithCache(t, pool, fc)
				start := time.Now()
				claimed, metrics, err := backend.claimSandbox(claimCtx, createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
					User: "test-user", Source: template, CreateTimeout: time.Second,
				}})
				assert.Zero(t, time.Since(start), "warm lock conflicts must not sleep")
				assert.Equal(t, len(seen)-1, metrics.Retries)
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					assert.Len(t, seen, tt.conflicts)
					return
				}
				require.NoError(t, err)
				assert.NotNil(t, claimed)
				assert.Len(t, seen, tt.conflicts+1)
			})
		})
	}
}

//goland:noinspection GoDeprecation
func TestInfraClaimSandboxReturnsErrorWhenLockContextCanceled(t *testing.T) {
	utestutils.InitLogOutput()
	existTemplate := "test-template"
	user := "test-user"

	tests := []struct {
		name        string
		lockError   error
		expectError string
	}{
		{
			name: "context canceled during sandbox lock",
			lockError: &url.Error{
				Op:  "Put",
				URL: "https://apiserver.example/apis/agents.kruise.io/v1alpha1/namespaces/default/sandboxes/test-sbx",
				Err: context.Canceled,
			},
			expectError: "context canceled",
		},
		{
			name:        "context canceled returned directly",
			lockError:   context.Canceled,
			expectError: "context canceled",
		},
		{
			name: "context deadline exceeded during sandbox lock",
			lockError: &url.Error{
				Op:  "Put",
				URL: "https://apiserver.example/apis/agents.kruise.io/v1alpha1/namespaces/default/sandboxes/test-sbx",
				Err: context.DeadlineExceeded,
			},
			expectError: "context deadline exceeded",
		},
		{
			name:        "context deadline exceeded returned directly",
			lockError:   context.DeadlineExceeded,
			expectError: "context deadline exceeded",
		},
		{
			name:        "wait timeout returned directly",
			lockError:   wait.ErrorInterrupted(fmt.Errorf("wait interrupted by test")),
			expectError: "wait interrupted by test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{})

			origCreateSandbox := claim.DefaultCreateSandbox
			claim.DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, client.Client) (*v1alpha1.Sandbox, error) {
				return nil, tt.lockError
			}
			t.Cleanup(func() {
				claim.DefaultCreateSandbox = origCreateSandbox
			})

			sbs := &v1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      existTemplate,
					Namespace: "default",
				},
				Spec: v1alpha1.SandboxSetSpec{
					EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "main", Image: "test-image"}},
							},
						},
					},
				},
			}
			require.NoError(t, fc.Create(t.Context(), sbs))

			got, metrics, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
				User:          user,
				Source:        existTemplate,
				CreateTimeout: 100 * time.Millisecond,
			}})

			require.Nil(t, got)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)
			require.NotNil(t, metrics.LastError)
			assert.Contains(t, metrics.LastError.Error(), tt.expectError)
		})
	}
}

func TestBuildClaimErrorWithPickSandboxFailures(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		lastError   error
		failures    []infra.PickSandboxFailure
		expectError string
		expectJSON  []infra.PickSandboxFailure
	}{
		{
			name: "nil error returns nil",
		},
		{
			name:        "without failures keeps old message",
			err:         errors.New("timed out waiting for the condition"),
			lastError:   errors.New("no available sandboxes"),
			expectError: "timed out waiting for the condition, last error: no available sandboxes",
		},
		{
			name:      "with failures appends json suffix",
			err:       errors.New("timed out waiting for the condition"),
			lastError: errors.New("failed to init runtime"),
			failures: []infra.PickSandboxFailure{
				{Key: "default/sbx-1", Reason: "failed to init runtime", Count: 2},
				{Key: "", Reason: "no available sandboxes", Count: 3},
			},
			expectError: "pick sandbox failures: ",
			expectJSON: []infra.PickSandboxFailure{
				{Key: "default/sbx-1", Reason: "failed to init runtime", Count: 2},
				{Key: "", Reason: "no available sandboxes", Count: 3},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := buildClaimError(tt.err, tt.lastError, tt.failures)
			if tt.err == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)
			if tt.expectJSON == nil {
				assert.NotContains(t, err.Error(), "pick sandbox failures:")
				return
			}
			parts := strings.Split(err.Error(), "pick sandbox failures: ")
			require.Len(t, parts, 2)
			var got []infra.PickSandboxFailure
			require.NoError(t, json.Unmarshal([]byte(parts[1]), &got))
			assert.Equal(t, tt.expectJSON, got)
		})
	}
}

func TestTryClaimSandboxRecordsPickSandboxFailures(t *testing.T) {
	utestutils.InitLogOutput()
	existTemplate := "test-template"

	tests := []struct {
		name      string
		options   claim.Options
		setup     func(t *testing.T, fc client.Client)
		want      []infra.PickSandboxFailure
		wantError string
	}{
		{
			name: "records no pick failure with empty key",
			options: claim.Options{
				User:     "test-user",
				Template: existTemplate,
			},
			want: []infra.PickSandboxFailure{
				{Key: "", Reason: "no available sandboxes for template test-template (no stock)", Count: 1},
			},
			wantError: "no stock",
		},
		{
			name: "records picked sandbox key after wait ready failure",
			options: claim.Options{
				User:     "test-user",
				Template: existTemplate,
				InplaceUpdate: &config.InplaceUpdateOptions{
					Image: "new-image",
				},
			},
			setup: func(t *testing.T, fc client.Client) {
				createAvailableSandboxForFailureRecord(t, fc, existTemplate, func(sbx *v1alpha1.Sandbox) {
					sbx.Status.Conditions = []metav1.Condition{
						{
							Type:    string(v1alpha1.SandboxConditionReady),
							Status:  metav1.ConditionTrue,
							Reason:  v1alpha1.SandboxReadyReasonStartContainerFailed,
							Message: "by test",
						},
					}
				})
			},
			want: []infra.PickSandboxFailure{
				{Key: "default/test-sbx", Reason: "failed to wait for sandbox ready: sandbox startup failed (reason=StartContainerFailed): by test", Count: 1},
			},
			wantError: "sandbox startup failed (reason=StartContainerFailed)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t)
			if tt.setup != nil {
				tt.setup(t, fc)
			}
			opts, err := claim.ValidateAndInitClaimOptions(tt.options)
			require.NoError(t, err)

			_, metrics, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
			assert.Equal(t, tt.want, metrics.PickSandboxFailures)
		})
	}
}

type resourceRecordingAdmission struct {
	resources []infra.SandboxResource
}

func (a *resourceRecordingAdmission) admission() *infra.SandboxAdmission {
	return &infra.SandboxAdmission{
		Acquire: func(_ context.Context, _ string, resource infra.SandboxResource) error {
			a.resources = append(a.resources, resource)
			return nil
		},
		Release: func(context.Context, string) error {
			return nil
		},
	}
}

func TestTryClaimSandbox_AdmissionReceivesModifiedResource(t *testing.T) {
	tests := []struct {
		name       string
		inplace    *config.InplaceUpdateOptions
		wantReqCPU int64
		wantLimCPU int64
	}{
		{
			name: "create sandbox admission sees resized cpu limit",
			inplace: &config.InplaceUpdateOptions{
				Resources: &config.InplaceUpdateResourcesOptions{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
				},
			},
			wantReqCPU: 500,
			wantLimCPU: 2000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t)
			sbs := sandboxSetForTest("resource-template", "default")
			sbs.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("500m"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1000m"),
				},
			}
			require.NoError(t, fc.Create(t.Context(), sbs))
			require.Eventually(t, func() bool {
				_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{
					Namespace: sbs.Namespace,
					Name:      sbs.Name,
				})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			origCreateSandbox := claim.DefaultCreateSandbox
			claim.DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, client.Client) (*v1alpha1.Sandbox, error) {
				return nil, apierrors.NewBadRequest("sandbox create rejected")
			}
			t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

			recorder := &resourceRecordingAdmission{}
			opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
				User:            "test-user",
				Template:        sbs.Name,
				CreateOnNoStock: true,
				InplaceUpdate:   tt.inplace,
				Admission:       recorder.admission(),
			})
			require.NoError(t, err)

			claimed, _, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
			require.Error(t, err)
			assert.Nil(t, claimed)
			assert.Contains(t, err.Error(), "sandbox create rejected")
			require.Len(t, recorder.resources, 1)
			assert.Equal(t, tt.wantReqCPU, recorder.resources[0].Requests.CPUMilli)
			assert.Equal(t, tt.wantLimCPU, recorder.resources[0].Limits.CPUMilli)
		})
	}
}

func TestTryClaimSandbox_AdmissionDeniedIsTerminalBeforeLock(t *testing.T) {
	testInfra, fc := NewTestInfra(t)
	sbs := sandboxSetForTest("test-template", "default")
	require.NoError(t, fc.Create(t.Context(), sbs))
	require.Eventually(t, func() bool {
		_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{
			Namespace: sbs.Namespace,
			Name:      sbs.Name,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	quotaErr := managererrors.NewError(managererrors.ErrorQuotaExceeded, "api-key quota exceeded")
	opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
		User:            "test-user",
		Template:        sbs.Name,
		CreateOnNoStock: true,
		Admission: &infra.SandboxAdmission{
			Acquire: func(ctx context.Context, lockString string, _ infra.SandboxResource) error {
				return quotaErr
			},
			Release: func(ctx context.Context, lockString string) error {
				t.Fatalf("release should not be called on pre-lock admission denial")
				return nil
			},
		},
	})
	require.NoError(t, err)

	claimed, _, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
	require.Error(t, err)
	assert.Nil(t, claimed)
	assert.Equal(t, managererrors.ErrorQuotaExceeded, managererrors.GetErrCode(err))
}

func TestTryClaimSandbox_ModifierErrorStopsBeforeLock(t *testing.T) {
	const expectError = "modifier rejected sandbox"
	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{})
	const template = "modifier-error-pooled"
	createAvailableSandboxForFailureRecord(t, fc, template, nil)

	cached, err := testInfra.Cache.ListSandboxesInPool(t.Context(), infracache.ListSandboxesInPoolOptions{
		Namespace: "default",
		Pool:      template,
	})
	require.NoError(t, err)
	require.Len(t, cached, 1)
	informerOwned := cached[0]

	modifierErr := claim.NoAvailableError(template, expectError)
	modifierCalls := 0
	admissionCalls := 0
	opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
		User:     "test-user",
		Template: template,
		Modifier: func(sbx claim.Handle) error {
			modifierCalls++
			annotations := sbx.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations["test.example/modifier"] = "should-not-persist"
			sbx.SetAnnotations(annotations)
			return modifierErr
		},
		Admission: &infra.SandboxAdmission{
			Acquire: func(context.Context, string, infra.SandboxResource) error {
				admissionCalls++
				return nil
			},
		},
	})
	require.NoError(t, err)

	claimed, _, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
	require.Error(t, err)
	assert.Contains(t, err.Error(), expectError)
	assert.ErrorIs(t, err, modifierErr)
	assert.Nil(t, claimed)
	assert.Equal(t, 1, modifierCalls)
	assert.Zero(t, admissionCalls)
	// TryClaimSandbox is the engine entrypoint, so the terminal mutation marker
	// is the engine's exported type, not the sandboxcr-local one.
	assert.True(t, errors.As(err, &claim.TerminalMutationError{}))

	assert.NotContains(t, informerOwned.GetAnnotations(), "test.example/modifier")
	persisted := &v1alpha1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(informerOwned), persisted))
	assert.NotContains(t, persisted.Annotations, "test.example/modifier")
	assert.Empty(t, persisted.Annotations[v1alpha1.AnnotationLock])
	assert.Empty(t, persisted.Annotations[v1alpha1.AnnotationOwner])
}

func TestInfraClaimSandbox_IDErrorDoesNotRetryCreate(t *testing.T) {
	const expectError = "generator rejected new sandbox"
	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{})
	const template = "generator-error-create"
	require.NoError(t, fc.Create(t.Context(), sandboxSetForTest(template, "default")))
	require.Eventually(t, func() bool {
		_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{
			Namespace: "default",
			Name:      template,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	origCreateSandbox := claim.DefaultCreateSandbox
	createCalls := 0
	claim.DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, client.Client) (*v1alpha1.Sandbox, error) {
		createCalls++
		return nil, errors.New("unexpected sandbox create")
	}
	t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

	generatorErr := errors.New(expectError)
	generatorCalls := 0
	admissionCalls := 0
	claimed, metrics, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
		User:          "test-user",
		Source:        template,
		CreateTimeout: time.Second,
		GenerateID: func() (string, error) {
			generatorCalls++
			return "", generatorErr
		},
		Admission: &infra.SandboxAdmission{
			Acquire: func(context.Context, string, infra.SandboxResource) error {
				admissionCalls++
				return nil
			},
		},
	}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), expectError)
	assert.ErrorIs(t, err, generatorErr)
	assert.Nil(t, claimed)
	assert.Equal(t, 1, generatorCalls)
	assert.Zero(t, admissionCalls)
	assert.Zero(t, createCalls)
	assert.Zero(t, metrics.Retries)

	persisted := &v1alpha1.SandboxList{}
	require.NoError(t, fc.List(t.Context(), persisted))
	assert.Empty(t, persisted.Items)
}

func TestTryClaimSandbox_AdmissionDeniedReturnsPooledSandbox(t *testing.T) {
	testInfra, fc := NewTestInfra(t)
	template := "test-template"
	createAvailableSandboxForFailureRecord(t, fc, template, func(sbx *v1alpha1.Sandbox) {
		sbx.Name = "pooled-1"
		sbx.Status.PodInfo.PodIP = "10.0.0.1"
	})

	quotaErr := managererrors.NewError(managererrors.ErrorQuotaExceeded, "api-key quota exceeded")
	opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
		User:     "test-user",
		Template: template,
		Admission: &infra.SandboxAdmission{
			Acquire: func(ctx context.Context, lockString string, _ infra.SandboxResource) error {
				return quotaErr
			},
			Release: func(ctx context.Context, lockString string) error {
				t.Fatalf("release should not be called on pre-lock admission denial")
				return nil
			},
		},
	})
	require.NoError(t, err)

	claimed, _, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
	require.Error(t, err)
	assert.Nil(t, claimed)
	assert.Equal(t, managererrors.ErrorQuotaExceeded, managererrors.GetErrCode(err))
	_, inPickCache := testInfra.pickCache.Load("default/pooled-1")
	assert.False(t, inPickCache)
	assert.Zero(t, len(testInfra.claimLockChannel))

	pooled := &v1alpha1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "pooled-1"}, pooled))
	assert.Empty(t, pooled.Annotations[v1alpha1.AnnotationLock])

	allowedOpts, err := claim.ValidateAndInitClaimOptions(claim.Options{
		User:     "test-user-2",
		Template: template,
	})
	require.NoError(t, err)

	reclaimed, _, err := claim.TryClaimSandbox(t.Context(), allowedOpts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
	require.NoError(t, err)
	require.NotNil(t, reclaimed)
	assert.Equal(t, "pooled-1", reclaimed.GetName())
}

func TestTryClaimSandbox_ReleasesAdmissionOnRejectedLockWrite(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(t *testing.T) (*Infra, string)
		expectErr string
	}{
		{
			name: "create bad request releases admission",
			setup: func(t *testing.T) (*Infra, string) {
				testInfra, fc := NewTestInfra(t)
				template := "create-rejected-template"
				sbs := sandboxSetForTest(template, "default")
				require.NoError(t, fc.Create(t.Context(), sbs))
				require.Eventually(t, func() bool {
					_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{
						Namespace: sbs.Namespace,
						Name:      sbs.Name,
					})
					return err == nil
				}, time.Second, 10*time.Millisecond)

				origCreateSandbox := claim.DefaultCreateSandbox
				claim.DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, client.Client) (*v1alpha1.Sandbox, error) {
					return nil, apierrors.NewBadRequest("sandbox create rejected")
				}
				t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

				return testInfra, template
			},
			expectErr: "sandbox create rejected",
		},
		{
			name: "update bad request releases admission",
			setup: func(t *testing.T) (*Infra, string) {
				scheme := k8sruntime.NewScheme()
				utilruntime.Must(clientgoscheme.AddToScheme(scheme))
				utilruntime.Must(v1alpha1.AddToScheme(scheme))

				builder := fake.NewClientBuilder().WithScheme(scheme)
				for _, idx := range infracache.GetIndexFuncs() {
					builder = builder.WithIndex(idx.Obj, idx.FieldName, idx.Extract)
				}
				builder = builder.WithStatusSubresource(&v1alpha1.Sandbox{}, &v1alpha1.SandboxSet{})
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*v1alpha1.Sandbox); ok {
							return apierrors.NewBadRequest("sandbox update rejected for " + obj.GetName())
						}
						return c.Update(ctx, obj, opts...)
					},
				})
				fc := builder.Build()

				mgrBuilder, err := controllers.NewMockManagerBuilder(t)
				require.NoError(t, err)
				mgr := mgrBuilder.WithScheme(scheme).WithClient(fc).WithWaitSimulation().Build()
				testCache, err := infracache.NewCache(mgr, false)
				require.NoError(t, err)
				mgr.SetWaitHooks(testCache.GetWaitHooks())

				testInfra := newInfraWithCache(t, &cachetest.Cache{Cache: testCache}, fc)

				template := "update-rejected-template"
				createAvailableSandboxForFailureRecord(t, fc, template, func(sbx *v1alpha1.Sandbox) {
					sbx.Name = "update-rejected-sbx"
				})

				return testInfra, template
			},
			expectErr: "sandbox update rejected for update-rejected-sbx",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acquired := make([]string, 0, 1)
			released := make([]string, 0, 1)
			admission := &infra.SandboxAdmission{
				Acquire: func(ctx context.Context, lockString string, _ infra.SandboxResource) error {
					acquired = append(acquired, lockString)
					return nil
				},
				Release: func(ctx context.Context, lockString string) error {
					assertShortQuotaReleaseDeadline(t, ctx)
					released = append(released, lockString)
					return nil
				},
			}
			testInfra, template := tt.setup(t)
			claimed, _, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
				User:      "test-user",
				Source:    template,
				Admission: admission,
			}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectErr)
			assert.Nil(t, claimed)
			require.Len(t, acquired, 1)
			assert.Equal(t, acquired, released)
		})
	}
}

func assertShortQuotaReleaseDeadline(t *testing.T, ctx context.Context) {
	t.Helper()

	deadline, ok := ctx.Deadline()
	require.True(t, ok, "release should use a bounded context")
	remaining := time.Until(deadline)
	require.Greater(t, remaining, time.Duration(0), "release deadline should not already be expired")
	require.LessOrEqual(t, remaining, claim.SandboxAdmissionReleaseTimeout+50*time.Millisecond)
	assert.Less(t, claim.SandboxAdmissionReleaseTimeout, claim.DefaultCleanupTimeout)
}

func TestTryClaimSandbox_RejectedCreateReleaseDeadlineDoesNotReplaceBusinessError(t *testing.T) {
	tests := []struct {
		name          string
		release       func(*testing.T, context.Context, string) error
		expectError   string
		expectRelease int64
	}{
		{
			name: "release deadline exceeded preserves create rejection",
			release: func(t *testing.T, ctx context.Context, lockString string) error {
				assertShortQuotaReleaseDeadline(t, ctx)
				<-ctx.Done()
				return ctx.Err()
			},
			expectError:   "sandbox create rejected",
			expectRelease: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t)
			template := "create-release-timeout-template"
			sbs := sandboxSetForTest(template, "default")
			require.NoError(t, fc.Create(t.Context(), sbs))
			require.Eventually(t, func() bool {
				_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{
					Namespace: sbs.Namespace,
					Name:      sbs.Name,
				})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			origCreateSandbox := claim.DefaultCreateSandbox
			claim.DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, client.Client) (*v1alpha1.Sandbox, error) {
				return nil, apierrors.NewBadRequest("sandbox create rejected")
			}
			t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

			releaseCalls := atomic.Int64{}
			admission := &infra.SandboxAdmission{
				Acquire: func(ctx context.Context, lockString string, _ infra.SandboxResource) error {
					return nil
				},
				Release: func(ctx context.Context, lockString string) error {
					releaseCalls.Add(1)
					return tt.release(t, ctx, lockString)
				},
			}
			opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
				User:            "test-user",
				Template:        template,
				CreateOnNoStock: true,
				Admission:       admission,
			})
			require.NoError(t, err)

			claimed, _, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)
			assert.Nil(t, claimed)
			assert.Equal(t, tt.expectRelease, releaseCalls.Load())
		})
	}
}

// newInfraWithCache builds and runs an Infra around a pre-built cache and its
// backing client, for tests that need custom cache or client behavior.
func newInfraWithCache(t *testing.T, testCache infracache.Provider, fc client.Client) *Infra {
	t.Helper()
	options := config.InitOptions(config.SandboxManagerOptions{})
	infraInstance := NewInfraBuilder(options).
		WithCache(testCache).
		WithAPIReader(fc).
		WithRouteReader(proxy.NewServer(options)).
		Build()
	require.NoError(t, infraInstance.Run(t.Context()))
	return infraInstance.(*Infra)
}

func setFastCreateRetryForTest(t *testing.T) {
	t.Helper()

	origCreateRetryInterval := CreateRetryInterval
	origCreateRetryBackoffFactor := CreateRetryBackoffFactor
	origCreateRetryJitter := CreateRetryJitter
	origCreateRetryIntervalCap := CreateRetryIntervalCap
	CreateRetryInterval = 10 * time.Millisecond
	CreateRetryBackoffFactor = 1
	CreateRetryJitter = 0
	CreateRetryIntervalCap = 10 * time.Millisecond
	t.Cleanup(func() {
		CreateRetryInterval = origCreateRetryInterval
		CreateRetryBackoffFactor = origCreateRetryBackoffFactor
		CreateRetryJitter = origCreateRetryJitter
		CreateRetryIntervalCap = origCreateRetryIntervalCap
	})
}

func markSandboxReadyForTest(t *testing.T, ctx context.Context, c client.Client, sbx *v1alpha1.Sandbox, podIP string) {
	t.Helper()

	sbx.Status = v1alpha1.SandboxStatus{
		Phase:              v1alpha1.SandboxRunning,
		ObservedGeneration: sbx.Generation,
		Conditions: []metav1.Condition{{
			Type:   string(v1alpha1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
			Reason: v1alpha1.SandboxReadyReasonPodReady,
		}},
		PodInfo: v1alpha1.PodInfo{PodIP: podIP},
	}
	require.NoError(t, c.Status().Update(ctx, sbx))
}

func TestClaimSandbox_WaitReadyError(t *testing.T) {
	originalCreate := claim.DefaultCreateSandbox
	t.Cleanup(func() { claim.DefaultCreateSandbox = originalCreate })
	claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		sbx.UID = types.UID(uuid.NewString())
		return originalCreate(ctx, sbx, c)
	}

	requestCause := errors.New("request interrupted")
	for _, tt := range []struct {
		name        string
		contextErr  error
		wantRetries int
	}{
		{name: "request canceled", contextErr: context.Canceled},
		{name: "request deadline", contextErr: context.DeadlineExceeded},
		{name: "ready wait timeout", wantRetries: CreateMaxRetrySteps - 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend, fc := NewTestInfra(t)
				setFastCreateRetryForTest(t)
				sbs := sandboxSetForTest("ready-wait-error", "default")
				require.NoError(t, fc.Create(t.Context(), sbs))

				ctx := t.Context()
				switch tt.contextErr {
				case context.Canceled:
					var cancel context.CancelCauseFunc
					ctx, cancel = context.WithCancelCause(ctx)
					defer cancel(nil)
					timer := time.AfterFunc(time.Millisecond, func() { cancel(requestCause) })
					defer timer.Stop()
				case context.DeadlineExceeded:
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeoutCause(ctx, time.Millisecond, requestCause)
					defer cancel()
				}

				claimed, metrics, err := backend.claimSandbox(ctx, createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
					User:             "test-user",
					Source:           sbs.Name,
					CreateTimeout:    time.Minute,
					WaitReadyTimeout: 20 * time.Millisecond,
					OpenKruise:       infra.OpenKruiseCreateOptions{ReserveFailedSandboxFor: ptr.To(time.Duration(0))},
				}})
				require.Error(t, err)
				assert.Nil(t, claimed)
				assert.Positive(t, metrics.WaitReady)
				assert.Equal(t, tt.wantRetries, metrics.Retries)
				assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
				if tt.contextErr != nil {
					assert.ErrorIs(t, err, tt.contextErr)
					assert.ErrorIs(t, err, requestCause)
					var retryErr claim.RetriableError
					assert.False(t, errors.As(metrics.LastError, &retryErr))
				}
				if tt.contextErr != context.Canceled {
					assert.ErrorAs(t, err, new(*cacheutils.WaitNotSatisfiedError))
					assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(metrics.LastError))
					assert.ErrorContains(t, err, "Check the sandbox status before retrying")
				}
				if tt.contextErr == nil {
					assert.ErrorContains(t, err, "pick sandbox failures: ")
				}
			})
		})
	}
}

func TestClaimSandbox_CreateOnNoStockWaitReadyFailure(t *testing.T) {
	tests := []struct {
		name           string
		template       string
		capacity       int
		reserveFor     time.Duration
		readyOnAttempt int32
		expectQuotaErr bool
		expectReleased int
		expectLive     int
		expectEvents   func(attempts []string) []string
		expectCreates  int32
		failedFirst    bool
	}{
		{
			name:     "first Failed then retry Ready accumulates two UIDs",
			template: "failed-then-ready", capacity: 1, readyOnAttempt: 2,
			expectReleased: 1, expectLive: 1, failedFirst: true,
			expectEvents: func(attempts []string) []string {
				return []string{"acquire:" + attempts[0], "release:" + attempts[0], "acquire:" + attempts[1]}
			},
		},
		{
			name:           "zero reserve releases admission before retry",
			template:       "retry-template",
			capacity:       1,
			readyOnAttempt: 2,
			expectReleased: 1,
			expectLive:     1,
			expectEvents: func(attempts []string) []string {
				return []string{
					"acquire:" + attempts[0],
					"release:" + attempts[0],
					"acquire:" + attempts[1],
				}
			},
		},
		{
			name:           "forever reserve retains admission and stops before second create",
			template:       "reserved-template",
			capacity:       1,
			reserveFor:     consts.ReserveFailedSandboxForever,
			expectQuotaErr: true,
			expectLive:     1,
			expectEvents: func(attempts []string) []string {
				return []string{
					"acquire:" + attempts[0],
					"acquire:" + attempts[1],
				}
			},
			expectCreates: 1,
		},
		{
			name:           "forever reserve with capacity retains quota for both attempts",
			template:       "reserved-template-capacity-two",
			capacity:       2,
			reserveFor:     consts.ReserveFailedSandboxForever,
			readyOnAttempt: 2,
			expectLive:     2,
			expectEvents: func(attempts []string) []string {
				return []string{
					"acquire:" + attempts[0],
					"acquire:" + attempts[1],
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t)
			tracker := newAdmissionQuotaTracker(t, tt.capacity)
			admission := tracker.admission()
			setFastCreateRetryForTest(t)

			sbs := sandboxSetForTest(tt.template, "default")
			require.NoError(t, fc.Create(t.Context(), sbs))
			require.Eventually(t, func() bool {
				_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{
					Namespace: sbs.Namespace,
					Name:      sbs.Name,
				})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			origCreateSandbox := claim.DefaultCreateSandbox
			var createAttempts atomic.Int32
			var createdUIDs []string
			claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				attempt := createAttempts.Add(1)
				sbx.UID = types.UID(uuid.NewString())
				createdUIDs = append(createdUIDs, string(sbx.UID))
				created, err := origCreateSandbox(ctx, sbx, c)
				if err != nil {
					return nil, err
				}
				if tt.readyOnAttempt != 0 && attempt == tt.readyOnAttempt {
					markSandboxReadyForTest(t, ctx, c, created, "10.0.0.2")
				} else if tt.failedFirst {
					created.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxFailed, Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: v1alpha1.SandboxReadyReasonStartContainerFailed}}}
					require.NoError(t, c.Status().Update(ctx, created))
				}
				return created, nil
			}
			t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

			opts := infra.CreateSandboxOptions{
				User:             "test-user",
				Source:           sbs.Name,
				Admission:        admission,
				CreateTimeout:    500 * time.Millisecond,
				WaitReadyTimeout: 20 * time.Millisecond,
				OpenKruise:       infra.OpenKruiseCreateOptions{ReserveFailedSandboxFor: ptr.To(tt.reserveFor)},
			}

			claimed, metrics, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: opts})
			var wantResults []infra.SandboxCreationResult
			if tt.failedFirst {
				wantResults = append(wantResults, infra.SandboxCreationResult{UID: createdUIDs[0], Namespace: "default"})
			}
			if tt.readyOnAttempt != 0 {
				wantResults = append(wantResults, infra.SandboxCreationResult{UID: createdUIDs[len(createdUIDs)-1], Namespace: "default", Ready: true})
			}
			assert.Equal(t, wantResults, metrics.CreationResults, "preserve observed terminal outcomes from every attempt and omit unknown states")
			require.Len(t, metrics.ClaimResults, len(createdUIDs), "each bound attempt produces exactly one instance claim result")
			for i, result := range metrics.ClaimResults {
				assert.Equal(t, createdUIDs[i], result.UID)
				assert.Equal(t, "default", result.Namespace)
				assert.Equal(t, v1alpha1.ClaimMethodColdStart, result.Method)
				assert.GreaterOrEqual(t, result.Duration, time.Duration(0))
				outcome := sandboxmetrics.ClaimResultFailure
				if tt.readyOnAttempt != 0 && int32(i+1) == tt.readyOnAttempt {
					outcome = sandboxmetrics.ClaimResultSuccess
				}
				assert.Equal(t, outcome, result.Result)
			}

			attempts := tracker.acquireCalls()
			require.Len(t, attempts, 2)
			assert.NotEqual(t, attempts[0], attempts[1], "each retry should use a fresh lockString")
			assert.Equal(t, tt.expectEvents(attempts), tracker.eventsSnapshot())
			assert.Len(t, tracker.releaseCalls(), tt.expectReleased)
			assert.Equal(t, tt.expectLive, tracker.liveCount())

			if tt.expectQuotaErr {
				require.Error(t, err)
				assert.Nil(t, claimed)
				assert.Equal(t, managererrors.ErrorQuotaExceeded, managererrors.GetErrCode(err))
				assert.Equal(t, tt.expectCreates, createAttempts.Load(), "the retry should stop at admission before a second create")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, claimed)
			assert.Equal(t, attempts[1], claimed.GetQuotaAllocationID())
		})
	}
}

func TestClaimSandbox_CreateOnNoStockAmbiguousCreateFailureRetainsAdmissionAndStopsRetry(t *testing.T) {
	testInfra, fc := NewTestInfra(t)
	tracker := newAdmissionQuotaTracker(t, 1)
	admission := tracker.admission()
	setFastCreateRetryForTest(t)

	sbs := sandboxSetForTest("transient-create-failure-template", "default")
	require.NoError(t, fc.Create(t.Context(), sbs))
	require.Eventually(t, func() bool {
		_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{
			Namespace: sbs.Namespace,
			Name:      sbs.Name,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	origCreateSandbox := claim.DefaultCreateSandbox
	var createAttempts atomic.Int32
	claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		attempt := createAttempts.Add(1)
		if attempt == 1 {
			return nil, fmt.Errorf("attempt %s: %w", sbx.Annotations[v1alpha1.AnnotationLock],
				apierrors.NewServerTimeout(v1alpha1.Resource("sandboxes"), "create", 1))
		}
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		markSandboxReadyForTest(t, ctx, c, created, "10.0.0.3")
		return created, nil
	}
	t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

	opts := infra.CreateSandboxOptions{
		User:             "test-user",
		Source:           sbs.Name,
		Admission:        admission,
		CreateTimeout:    500 * time.Millisecond,
		WaitReadyTimeout: 20 * time.Millisecond,
	}

	claimed, metrics, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: opts})
	require.Error(t, err)
	assert.Empty(t, metrics.CreationResults, "unknown Create responses must not imply instance startup failure")
	assert.Nil(t, claimed)
	assert.Contains(t, err.Error(), "could not be completed")
	assert.Contains(t, err.Error(), "write outcome unknown")

	attempts := tracker.acquireCalls()
	require.Len(t, attempts, 1)
	assert.Contains(t, err.Error(), attempts[0])
	assert.Contains(t, metrics.String(), attempts[0])
	assert.Empty(t, tracker.releaseCalls())
	assert.Equal(t, 1, tracker.liveCount())
	assert.Equal(t, []string{
		"acquire:" + attempts[0],
	}, tracker.eventsSnapshot())
	assert.Equal(t, int32(1), createAttempts.Load(), "ambiguous create failure must not retry with a second CR create")
}

func TestClaimAttemptLocksAreFreshPerAttempt(t *testing.T) {
	testInfra, fc := NewTestInfra(t)
	sbs := sandboxSetForTest("claim-attempt-lock", "default")
	require.NoError(t, fc.Create(t.Context(), sbs))
	require.Eventually(t, func() bool {
		_, err := testInfra.Cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{Namespace: sbs.Namespace, Name: sbs.Name})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	opts, err := claim.ValidateAndInitClaimOptions(claim.Options{
		User: "test-user", Template: sbs.Name, CreateOnNoStock: true,
	})
	require.NoError(t, err)

	var attemptLocks []string
	originalCreate := claim.DefaultCreateSandbox
	t.Cleanup(func() { claim.DefaultCreateSandbox = originalCreate })
	claim.DefaultCreateSandbox = func(_ context.Context, sbx *v1alpha1.Sandbox, _ client.Client) (*v1alpha1.Sandbox, error) {
		lock := sbx.Annotations[v1alpha1.AnnotationLock]
		attemptLocks = append(attemptLocks, lock)
		return nil, apierrors.NewBadRequest(fmt.Sprintf("rejected lock %q", lock))
	}
	for range 2 {
		_, metrics, err := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)
		require.ErrorContains(t, err, "rejected lock")
		lock := attemptLocks[len(attemptLocks)-1]
		_, parseErr := uuid.Parse(lock)
		require.NoError(t, parseErr)
		assert.Contains(t, err.Error(), lock)
		assert.Contains(t, metrics.String(), lock)
	}
	assert.NotEqual(t, attemptLocks[0], attemptLocks[1])
}

func createAvailableSandboxForFailureRecord(t *testing.T, fc client.Client, template string, mutate func(sbx *v1alpha1.Sandbox)) {
	t.Helper()
	sbx := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sbx",
			UID:       types.UID(uuid.NewString()),
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelSandboxTemplate:        template,
				agentsv1alpha1.LabelSandboxIsClaimed: "false",
			},
			Annotations:       map[string]string{},
			OwnerReferences:   GetSbsOwnerReference(),
			CreationTimestamp: metav1.Now(),
		},
		Spec: v1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main", Image: "old-image"}},
					},
				},
			},
		},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
			PodInfo: v1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		},
	}
	if mutate != nil {
		mutate(sbx)
	}
	CreateSandboxWithStatus(t, fc, sbx)
	require.Eventually(t, func() bool {
		var got v1alpha1.Sandbox
		return fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}, &got) == nil
	}, 100*time.Millisecond, 5*time.Millisecond)
}

func TestClaimSandboxMemoryPersistenceIsPersistedPerCreate(t *testing.T) {
	testInfra, fc := NewTestInfra(t)
	const template = "memory-persistence-claim"
	sourceContents := []string{"filesystem", "memory", "memory", "ip"}
	sbs := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: template, Namespace: "default"},
		Spec: v1alpha1.SandboxSetSpec{
			PersistentContents: sourceContents,
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main", Image: "test-image"}},
			}}},
		},
	}
	require.NoError(t, fc.Create(t.Context(), sbs))

	origCreateSandbox := claim.DefaultCreateSandbox
	claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if sbx.Name == "" {
			sbx.Name = "claim-memory-persistence"
		}
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		markSandboxReadyForTest(t, ctx, c, created, "1.2.3.4")
		return created, nil
	}
	t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

	claimed, _, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
		User:              "test-user",
		Source:            template,
		MemoryPersistence: ptr.To(false),
		WaitReadyTimeout:  time.Second,
		CreateTimeout:     time.Second,
	}})
	require.NoError(t, err)
	require.NotNil(t, claimed)

	persisted := &v1alpha1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: claimed.GetName()}, persisted))
	assert.Equal(t, []string{"filesystem", "ip"}, persisted.Spec.PersistentContents)

	storedSet := &v1alpha1.SandboxSet{}
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: template}, storedSet))
	assert.Equal(t, sourceContents, storedSet.Spec.PersistentContents)
}

func TestInfraClaimSandboxAggregatesPickSandboxFailuresInError(t *testing.T) {
	utestutils.InitLogOutput()
	tests := []struct {
		name        string
		options     infra.CreateSandboxOptions
		expectKey   string
		expectError string
	}{
		{
			name: "aggregates repeated no stock retries",
			options: infra.CreateSandboxOptions{
				User:       "test-user",
				Source:     "test-template",
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(false)},
				// 5s allows multiple retries with the 1s exponential backoff
				// (attempts at ~0s, ~1s, ~3s) so PickSandboxFailures.Count > 1.
				CreateTimeout: 5 * time.Second,
			},
			expectKey:   "",
			expectError: "no stock",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, _ := NewTestInfra(t)
			_, metrics, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: tt.options})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)
			assert.Len(t, metrics.PickSandboxFailures, 1)
			assert.Equal(t, tt.expectKey, metrics.PickSandboxFailures[0].Key)
			assert.Greater(t, metrics.PickSandboxFailures[0].Count, 1)

			parts := strings.Split(err.Error(), "pick sandbox failures: ")
			require.Len(t, parts, 2)
			var got []infra.PickSandboxFailure
			require.NoError(t, json.Unmarshal([]byte(parts[1]), &got))
			require.Len(t, got, 1)
			assert.Equal(t, metrics.PickSandboxFailures[0], got[0])
		})
	}
}

// TestInfraClaimSandboxContextCancelInterruptsBackoff verifies the create-retry
// backoff is context-aware: a ClaimTimeout shorter than the first backoff
// interval (CreateRetryInterval) must interrupt the sleep instead of waiting a
// full step, so the call returns promptly rather than after ~1s.
func TestInfraClaimSandboxContextCancelInterruptsBackoff(t *testing.T) {
	utestutils.InitLogOutput()
	testInfra, _ := NewTestInfra(t)

	start := time.Now()
	// Empty pool -> NoAvailableError (retriable). The first attempt fails fast,
	// then the loop would sleep CreateRetryInterval (1s) before retrying; the
	// 100ms ClaimTimeout must cut that sleep short.
	_, metrics, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
		User:          "test-user",
		Source:        "test-template",
		OpenKruise:    infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(false)},
		CreateTimeout: 100 * time.Millisecond,
	}})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no stock")
	assert.Less(t, elapsed, CreateRetryInterval, "backoff sleep should be interrupted by claimCtx, not run the full interval")
	assert.Equal(t, 0, metrics.Retries, "only the initial attempt should run before the timeout fires")
}

func TestInfra_ClaimSandboxWithNamespace(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(t *testing.T, c client.Client)
		options   infra.CreateSandboxOptions
		postCheck func(t *testing.T, sbx *Sandbox)
	}{
		{
			name: "claims available sandbox only from requested namespace",
			setup: func(t *testing.T, c client.Client) {
				now := metav1.Now()
				for _, namespace := range []string{"team-a", "team-b"} {
					sbx := &v1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:              namespace + "-sandbox",
							Namespace:         namespace,
							CreationTimestamp: now,
							Labels: map[string]string{
								v1alpha1.LabelSandboxTemplate:        "shared-template",
								agentsv1alpha1.LabelSandboxIsClaimed: "false",
							},
							Annotations:     map[string]string{},
							OwnerReferences: GetSbsOwnerReference(),
						},
						Spec: v1alpha1.SandboxSpec{
							EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
								Template: &corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{Name: "main", Image: "old-image"}},
									},
								},
							},
						},
						Status: v1alpha1.SandboxStatus{
							Phase:      v1alpha1.SandboxRunning,
							Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
							PodInfo:    v1alpha1.PodInfo{PodIP: "1.2.3.4"},
						},
					}
					CreateSandboxWithStatus(t, c, sbx)
					// A visible pool template keeps this namespace-isolation test
					// independent of the cache-miss propagation window.
					require.NoError(t, c.Create(t.Context(), sandboxSetForTest("shared-template", namespace)))
				}
			},
			options: infra.CreateSandboxOptions{
				Namespace:     "team-a",
				User:          "test-user",
				Source:        "shared-template",
				CreateTimeout: 100 * time.Millisecond,
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, "team-a", sbx.GetNamespace())
				assert.Equal(t, "team-a-sandbox", sbx.GetName())
			},
		},
		{
			name: "create on no stock creates sandbox in requested namespace",
			setup: func(t *testing.T, c client.Client) {
				for _, namespace := range []string{"team-a", "team-b"} {
					sbs := &v1alpha1.SandboxSet{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "shared-template",
							Namespace: namespace,
						},
						Spec: v1alpha1.SandboxSetSpec{
							EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
								Template: &corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{Name: "main", Image: namespace + "-image"}},
									},
								},
							},
						},
					}
					require.NoError(t, c.Create(t.Context(), sbs))
				}
			},
			options: infra.CreateSandboxOptions{
				Namespace:     "team-b",
				User:          "test-user",
				Source:        "shared-template",
				CreateTimeout: 500 * time.Millisecond,
			},
			postCheck: func(t *testing.T, sbx *Sandbox) {
				assert.Equal(t, "team-b", sbx.GetNamespace())
				assert.Equal(t, "team-b-image", sbx.Spec.Template.Spec.Containers[0].Image)
			},
		},
	}

	origCreateSandbox := claim.DefaultCreateSandbox
	claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if sbx.Name == "" && sbx.GenerateName != "" {
			sbx.Name = sbx.GenerateName + rand.String(5)
		}
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = v1alpha1.SandboxStatus{
			Phase:      v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
			PodInfo:    v1alpha1.PodInfo{PodIP: "1.2.3.4"},
		}
		require.NoError(t, c.Status().Update(ctx, created))
		return created, nil
	}
	t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t)
			tt.setup(t, fc)
			sbx, _, err := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: tt.options})
			require.NoError(t, err)
			tt.postCheck(t, sbx)
		})
	}
}

func TestPickAnAvailableSandbox_PrefersMatchingRevision(t *testing.T) {
	utestutils.InitLogOutput()

	origCreateSandbox := claim.DefaultCreateSandbox
	claim.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if sbx.Name == "" && sbx.GenerateName != "" {
			sbx.Name = sbx.GenerateName + rand.String(5)
		}
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
			},
			PodInfo: v1alpha1.PodInfo{PodIP: "1.2.3.4"},
		}
		err = c.Status().Update(ctx, created)
		if err != nil {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
		return created, nil
	}
	t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

	template := "test-prefer-template"
	updateRevision := "rev-new-abc"
	oldRevision := "rev-old-xyz"

	tests := []struct {
		name             string
		matchingCount    int
		nonMatchingCount int
		expectMatching   bool
	}{
		{
			name:           "all matching, picks matching",
			matchingCount:  3,
			expectMatching: true,
		},
		{
			name:             "all non-matching, picks non-matching",
			nonMatchingCount: 3,
			expectMatching:   false,
		},
		{
			name:             "mixed: should prefer matching",
			matchingCount:    1,
			nonMatchingCount: 5,
			expectMatching:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, c := NewTestInfra(t)

			// Create the SandboxSet with UpdateRevision
			sbs := &v1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      template,
					Namespace: "default",
				},
				Spec: v1alpha1.SandboxSetSpec{
					Replicas: int32(tt.matchingCount + tt.nonMatchingCount),
					EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test"}}},
						},
					},
				},
				Status: v1alpha1.SandboxSetStatus{
					UpdateRevision: updateRevision,
				},
			}
			err := c.Create(t.Context(), sbs)
			require.NoError(t, err)
			err = c.Status().Update(t.Context(), sbs)
			require.NoError(t, err)
			hasTemplate, err := testInfra.HasTemplate(t.Context(), infra.HasTemplateOptions{Name: template})
			require.NoError(t, err)
			require.True(t, hasTemplate)

			now := metav1.Now()
			ownerRefs := []metav1.OwnerReference{*metav1.NewControllerRef(sbs, v1alpha1.SandboxSetControllerKind)}

			// Create matching (new revision) sandboxes
			for i := 0; i < tt.matchingCount; i++ {
				sbx := &v1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("match-%d", i), Namespace: "default",
						Labels: map[string]string{
							v1alpha1.LabelSandboxTemplate:  template,
							v1alpha1.LabelSandboxIsClaimed: "false",
							v1alpha1.LabelTemplateHash:     updateRevision,
						},
						Annotations: map[string]string{}, CreationTimestamp: now, OwnerReferences: ownerRefs,
					},
					Status: v1alpha1.SandboxStatus{
						Phase:      v1alpha1.SandboxRunning,
						Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
						PodInfo:    v1alpha1.PodInfo{PodIP: "1.2.3.4"},
					},
				}
				CreateSandboxWithStatus(t, c, sbx)
			}

			// Create non-matching (old revision) sandboxes
			for i := 0; i < tt.nonMatchingCount; i++ {
				sbx := &v1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("old-%d", i), Namespace: "default",
						Labels: map[string]string{
							v1alpha1.LabelSandboxTemplate:  template,
							v1alpha1.LabelSandboxIsClaimed: "false",
							v1alpha1.LabelTemplateHash:     oldRevision,
						},
						Annotations: map[string]string{}, CreationTimestamp: now, OwnerReferences: ownerRefs,
					},
					Status: v1alpha1.SandboxStatus{
						Phase:      v1alpha1.SandboxRunning,
						Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
						PodInfo:    v1alpha1.PodInfo{PodIP: "1.2.3.4"},
					},
				}
				CreateSandboxWithStatus(t, c, sbx)
			}

			// Wait for cache sync
			totalSandboxes := tt.matchingCount + tt.nonMatchingCount
			require.Eventually(t, func() bool {
				objs, err := testInfra.Cache.ListSandboxesInPool(t.Context(), infracache.ListSandboxesInPoolOptions{Pool: template})
				return err == nil && len(objs) >= totalSandboxes
			}, 200*time.Millisecond, 5*time.Millisecond)

			// Claim a sandbox
			opts := infra.CreateSandboxOptions{
				User:          "test-user",
				Source:        template,
				CreateTimeout: 100 * time.Millisecond,
			}

			sbx, _, claimErr := testInfra.claimSandbox(t.Context(), createOptions{CreateSandboxOptions: opts})
			require.NoError(t, claimErr)
			require.NotNil(t, sbx)

			hash := sbx.Labels[v1alpha1.LabelTemplateHash]
			if tt.expectMatching {
				assert.Equal(t, updateRevision, hash, "should prefer sandbox with matching template hash")
			} else {
				assert.Equal(t, oldRevision, hash, "should fall back to non-matching sandbox")
			}
		})
	}
}

// mockIdentityProvider is a configurable mock for testing claim.TryClaimSandbox security token flows.
type mockIdentityProvider struct {
	issueTokenFunc         func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error)
	issueTokenWithKindFunc func(ctx context.Context, sbx *v1alpha1.Sandbox, kind identity.TokenKind) (*identity.TokenResponse, error)
	issueTokenWithOptsFunc func(ctx context.Context, sbx *v1alpha1.Sandbox, opts identity.TokenOptions) (*identity.TokenResponse, error)
	propagateFunc          func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error
}

func (m *mockIdentityProvider) IssueToken(ctx context.Context, sbx *v1alpha1.Sandbox, opts identity.TokenOptions) (*identity.TokenResponse, error) {
	if m.issueTokenWithOptsFunc != nil {
		return m.issueTokenWithOptsFunc(ctx, sbx, opts)
	}
	kind := opts.Kind
	if m.issueTokenWithKindFunc != nil {
		return m.issueTokenWithKindFunc(ctx, sbx, kind)
	}
	if m.issueTokenFunc != nil {
		return m.issueTokenFunc(ctx, sbx)
	}
	return &identity.TokenResponse{AccessToken: uuid.NewString(), AccessTokenExpiration: "2099-01-01T00:00:00Z"}, nil
}

func (m *mockIdentityProvider) PropagateSecurityToken(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse,
	_ ...runtime.Option) error {
	if m.propagateFunc != nil {
		return m.propagateFunc(ctx, sbx, tokenResp)
	}
	return nil
}

//goland:noinspection GoDeprecation
func TestTryClaimSandbox_SecurityToken(t *testing.T) {
	utestutils.InitLogOutput()

	// Enable SecurityIdentityProviderGate for all sub-tests
	require.NoError(t, utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=true"))
	t.Cleanup(func() {
		require.NoError(t, utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=false"))
	})

	existTemplate := "test-template"
	user := "test-user"

	tests := []struct {
		name         string
		options      claim.Options
		mockProvider *mockIdentityProvider
		preModifier  func(sbx *v1alpha1.Sandbox)
		expectError  string
		postCheck    func(t *testing.T, sbx *claim.Sandbox, metrics claim.Metrics)
	}{
		{
			name: "issue security token success and propagate",
			options: claim.Options{
				AccessToken: "original-uuid-token",
				User:        user,
				Template:    existTemplate,
				InitRuntime: &config.InitRuntimeOptions{
					AccessToken: "original-uuid-token",
				},
			},
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return &identity.TokenResponse{AccessToken: "secure-token-123", AccessTokenExpiration: "2099-01-01T00:00:00Z"}, nil
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					return nil
				},
			},
			postCheck: func(t *testing.T, sbx *claim.Sandbox, metrics claim.Metrics) {
				annotations := sbx.GetAnnotations()
				// Original UUID token is written via the outer AccessToken.
				assert.Equal(t, "original-uuid-token", annotations[v1alpha1.AnnotationRuntimeAccessToken])
				// SecurityToken metrics should be recorded
				assert.Greater(t, metrics.SecurityToken, time.Duration(0))
				// TokenRefreshStatus annotation should be set
				raw := annotations[identity.AgentKeyTokenRefreshStatus]
				assert.NotEmpty(t, raw)
				var decoded identity.TokenRefreshStatus
				require.NoError(t, json.Unmarshal([]byte(raw), &decoded))
			},
		},
		{
			name: "issue security token failure returns retriable error",
			options: claim.Options{
				AccessToken: "original-uuid-token",
				User:        user,
				Template:    existTemplate,
				InitRuntime: &config.InitRuntimeOptions{
					AccessToken: "original-uuid-token",
				},
			},
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return nil, fmt.Errorf("identity provider unavailable")
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					t.Fatalf("PropagateSecurityToken must not be called when IssueToken fails")
					return nil
				},
			},
			expectError: "failed to issue security token",
		},
		{
			name: "propagate security token failure returns retriable error",
			options: claim.Options{
				AccessToken: "original-uuid-token",
				User:        user,
				Template:    existTemplate,
				InitRuntime: &config.InitRuntimeOptions{
					AccessToken: "original-uuid-token",
				},
			},
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return &identity.TokenResponse{AccessToken: "secure-token-456", AccessTokenExpiration: "2099-01-01T00:00:00Z"}, nil
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					return fmt.Errorf("propagation failed")
				},
			},
			expectError: "propagation failed",
		},
		{
			name: "security token is issued even when access token is not UUID",
			options: claim.Options{
				AccessToken: "some-token",
				User:        user,
				Template:    existTemplate,
				InitRuntime: &config.InitRuntimeOptions{
					AccessToken: "some-token",
				},
			},
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return &identity.TokenResponse{AccessToken: "issued-token", AccessTokenExpiration: "2099-01-01T00:00:00Z"}, nil
				},
			},
			postCheck: func(t *testing.T, sbx *claim.Sandbox, metrics claim.Metrics) {
				annotations := sbx.GetAnnotations()
				// TokenRefreshStatus should be set since issuance succeeded
				assert.NotEmpty(t, annotations[identity.AgentKeyTokenRefreshStatus])
				// SecurityToken metric should be recorded
				assert.Greater(t, metrics.SecurityToken, time.Duration(0))
			},
		},
		{
			name: "security token is issued even when InitRuntime is nil",
			options: claim.Options{
				User:     user,
				Template: existTemplate,
			},
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return &identity.TokenResponse{AccessToken: "issued-token", AccessTokenExpiration: "2099-01-01T00:00:00Z"}, nil
				},
			},
			postCheck: func(t *testing.T, sbx *claim.Sandbox, metrics claim.Metrics) {
				annotations := sbx.GetAnnotations()
				// TokenRefreshStatus should be set since issuance succeeded
				assert.NotEmpty(t, annotations[identity.AgentKeyTokenRefreshStatus])
				// SecurityToken metric should be recorded
				assert.Greater(t, metrics.SecurityToken, time.Duration(0))
			},
		},
		{
			// Verifies the IsIDTokenRequested opt-in gate — when the
			// sandbox does NOT carry the security.agents.kruise.io/agent-name
			// annotation, the entire identity provider branch must be skipped: neither
			// IssueToken nor PropagateSecurityToken may run, no TokenRefreshStatus
			// annotation may be persisted, and metrics.SecurityToken must remain
			// zero. This is the dedicated opt-in regression test for the
			// IsIDTokenRequested predicate.
			name: "skips security token issuance when agent-name annotation is absent",
			options: claim.Options{
				AccessToken: "original-uuid-token",
				User:        user,
				Template:    existTemplate,
				InitRuntime: &config.InitRuntimeOptions{
					AccessToken: "original-uuid-token",
				},
			},
			preModifier: func(sbx *v1alpha1.Sandbox) {
				// Strip the opt-in annotation so IsIDTokenRequested returns false.
				delete(sbx.Annotations, identity.AnnotationAgentName)
			},
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					t.Fatalf("IssueToken must not be called when agent-name annotation is absent")
					return nil, nil
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					t.Fatalf("PropagateSecurityToken must not be called when agent-name annotation is absent")
					return nil
				},
			},
			postCheck: func(t *testing.T, sbx *claim.Sandbox, metrics claim.Metrics) {
				annotations := sbx.GetAnnotations()
				assert.Empty(t, annotations[identity.AgentKeyTokenRefreshStatus],
					"TokenRefreshStatus annotation must NOT be written when the provider branch is skipped")
				assert.Equal(t, time.Duration(0), metrics.SecurityToken,
					"SecurityToken metric must remain zero when the provider branch is skipped")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup runtime server for InitRuntime
			server := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
				RunCommandResult:      runtime.RunCommandResult{PID: 1, Exited: true},
				RunCommandImmediately: true,
			})
			defer server.Close()

			// Save and restore the registered provider
			identity.RegisterProvider(tt.mockProvider)
			t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

			tt.options.ClaimTimeout = 500 * time.Millisecond
			testInfra, fc := NewTestInfra(t)

			// Create an available sandbox
			sbx := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sbx",
					UID:       types.UID(uuid.NewString()),
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxTemplate:        existTemplate,
						agentsv1alpha1.LabelSandboxIsClaimed: "false",
					},
					CreationTimestamp: metav1.Now(),
					Annotations: map[string]string{
						v1alpha1.AnnotationRuntimeURL: server.URL,
						// Opt the sandbox into the identity provider issuance path;
						// the dedicated "absent" sub-test strips this annotation via preModifier.
						identity.AnnotationAgentName: "test-agent",
					},
					OwnerReferences: GetSbsOwnerReference(),
				},
				Spec: v1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "main", Image: "test-image"}},
							},
						},
					},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{
						{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
					},
					PodInfo: v1alpha1.PodInfo{PodIP: "1.2.3.4"},
				},
			}
			if tt.preModifier != nil {
				tt.preModifier(sbx)
			}
			CreateSandboxWithStatus(t, fc, sbx)
			require.Eventually(t, func() bool {
				var got v1alpha1.Sandbox
				return fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}, &got) == nil
			}, 100*time.Millisecond, 5*time.Millisecond)

			opts, err := claim.ValidateAndInitClaimOptions(tt.options)
			require.NoError(t, err)

			claimed, metrics, claimErr := claim.TryClaimSandbox(t.Context(), opts, &testInfra.pickCache, testInfra.Cache, testInfra.claimLockChannel, testInfra.createLimiter)

			if tt.expectError != "" {
				require.Error(t, claimErr)
				assert.Contains(t, claimErr.Error(), tt.expectError)
				var retryErr claim.RetriableError
				assert.True(t, errors.As(claimErr, &retryErr), "error should be a claim.RetriableError")
			} else {
				require.NoError(t, claimErr)
				require.NotNil(t, claimed)
			}

			if tt.postCheck != nil {
				tt.postCheck(t, claimed, metrics)
			}
		})
	}
}

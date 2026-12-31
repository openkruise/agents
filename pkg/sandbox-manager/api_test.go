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

package sandbox_manager

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/lifecycle"
	"github.com/openkruise/agents/pkg/peers"
	"github.com/openkruise/agents/pkg/proxy"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	infraid "github.com/openkruise/agents/pkg/sandbox-manager/infra/id"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandbox-manager/quota"
	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
	"github.com/openkruise/agents/pkg/sandboxroute/refresh"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/pagination"
	"github.com/openkruise/agents/pkg/utils/testutils"
)

var testUser = "test-user"

func GetSbsOwnerReference() []metav1.OwnerReference {
	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-sandboxset",
			UID:  "12345",
		},
	}
	return []metav1.OwnerReference{*metav1.NewControllerRef(sbs, agentsv1alpha1.SandboxSetControllerKind)}
}

func readSandboxForView(t *testing.T, client ctrlclient.Client, view *SandboxView) *agentsv1alpha1.Sandbox {
	t.Helper()
	var stored agentsv1alpha1.Sandbox
	key := ctrlclient.ObjectKey{Namespace: view.GetNamespace(), Name: view.GetName()}
	require.NoError(t, client.Get(t.Context(), key, &stored), "read Sandbox %s", key)
	return &stored
}

func getSandboxForApiTest(name string, mutators ...func(*agentsv1alpha1.Sandbox)) *agentsv1alpha1.Sandbox {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("test-sandbox-%s", name),
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: testUser,
			},
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxIsClaimed: "true",
			},
			CreationTimestamp: metav1.Now(),
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: "10.0.0.1",
			},
		},
	}
	for _, mutate := range mutators {
		mutate(sbx)
	}
	return sbx
}

func setupTestManager(t *testing.T, opts ...config.SandboxManagerOptions) (*SandboxManager, ctrlclient.Client) {
	t.Helper()
	infraOption := config.SandboxManagerOptions{}
	if len(opts) > 0 {
		infraOption = opts[0]
	}
	infraOption = config.InitOptions(infraOption)

	cache, fc, err := cachetest.NewTestCache(t)
	if err != nil {
		t.Fatalf("Failed to create test cache: %v", err)
	}

	proxyServer := proxy.NewServer(infraOption)
	infraInstance := sandboxcr.NewInfraBuilder(infraOption).
		WithCache(cache).
		WithAPIReader(fc).
		WithRouteReader(proxyServer).
		Build()

	if err := infraInstance.Run(t.Context()); err != nil {
		t.Fatalf("Failed to run infra: %v", err)
	}

	manager := &SandboxManager{
		infra:         infraInstance,
		proxy:         proxyServer,
		enableShortID: infraOption.EnableShortSandboxID,
		shortIDPrefix: infraOption.ShortSandboxIDPrefix,
	}
	if manager.enableShortID {
		manager.generateSandboxID = func() (string, error) {
			return "aaaaaaaaaaaac", nil
		}
	}

	return manager, fc
}

func TestSandboxManagerVolumeLookupAndBinding(t *testing.T) {
	for _, tt := range []struct {
		name         string
		pvcNamespace string
		prebound     bool
		controlled   bool
		wantError    errors.ErrorCode
	}{
		{name: "team volume", pvcNamespace: "sandbox-system"},
		{name: "pending claim", pvcNamespace: "sandbox-system", prebound: true, wantError: errors.ErrorNotFound},
		{name: "other team namespace", pvcNamespace: "other-team", wantError: errors.ErrorNotFound},
		{name: "sandbox-controlled claim", pvcNamespace: "sandbox-system", controlled: true, wantError: errors.ErrorNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manager, fc := setupTestManager(t)
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "volume", Namespace: tt.pvcNamespace,
				},
				Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-volume"},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			if tt.prebound {
				pvc.Spec.VolumeName = ""
				pvc.Status.Phase = corev1.ClaimPending
			}
			if tt.controlled {
				pvc.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: "agents.kruise.io/v1alpha1",
					Kind:       "Sandbox",
					Name:       "sbx",
					UID:        "sbx-uid",
					Controller: ptr.To(true),
				}}
			}
			require.NoError(t, fc.Create(t.Context(), pvc))
			require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-volume"},
				Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
					Namespace: pvc.Namespace, Name: pvc.Name, UID: pvc.UID,
				}},
			}))
			const callerNamespace = "sandbox-system"
			volume, err := manager.GetVolume(t.Context(), callerNamespace, "pv-volume")
			if tt.wantError != "" {
				assert.Nil(t, volume)
				require.Error(t, err)
				assert.Equal(t, tt.wantError, errors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				require.NotNil(t, volume)
				assert.Equal(t, "volume", volume.Name)
			}
			missing, missingErr := manager.GetVolume(t.Context(), callerNamespace, "pv-missing")
			assert.Nil(t, missing)
			assert.Equal(t, errors.ErrorNotFound, errors.GetErrCode(missingErr))
			err = manager.DeleteVolume(t.Context(), callerNamespace, "pv-volume")
			if tt.wantError != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantError, errors.GetErrCode(err))
				require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}))
			} else {
				require.NoError(t, err)
				assert.True(t, apierrors.IsNotFound(fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{})))
			}
		})
	}
}

func CreateSandboxWithStatus(t *testing.T, client ctrlclient.Client, sbx *agentsv1alpha1.Sandbox) {
	t.Helper()
	ctx := t.Context()
	if sbx.UID == "" {
		sbx.UID = types.UID(uuid.NewString())
	}
	err := client.Create(ctx, sbx)
	assert.NoError(t, err)
	err = client.Status().Update(ctx, sbx)
	assert.NoError(t, err)
}

// simulateInplaceUpdateControllerForApiTest simulates the controller processing
// an in-place update by polling the fake client and setting the InplaceUpdate
// condition to True/Succeeded, syncing ObservedGeneration, and setting Ready=True.
// This allows tests with InplaceUpdate to pass without a real controller.
//
// This mirrors simulateInplaceUpdateController in pkg/sandbox-manager/infra/sandboxcr/claim_test.go.
// If that function changes, update this one accordingly (or extract to a shared helper).
func simulateInplaceUpdateControllerForApiTest(ctx context.Context, c ctrlclient.Client) {
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			sbxList := &agentsv1alpha1.SandboxList{}
			if err := c.List(ctx, sbxList); err != nil {
				continue
			}
			for i := range sbxList.Items {
				sbx := &sbxList.Items[i]
				inplaceCond := sandboxobservation.Condition(&sbx.Status, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
				if inplaceCond == nil || inplaceCond.Status != metav1.ConditionTrue {
					// Fetch the latest resource version before updating
					// status, since the fake client's Status().Update()
					// checks resource versions and the object from List may
					// be stale by the time we call Status().Update().
					latest := &agentsv1alpha1.Sandbox{}
					if err := c.Get(ctx, ctrlclient.ObjectKeyFromObject(sbx), latest); err != nil {
						continue
					}
					latest.Status.ObservedGeneration = latest.Generation
					latest.Status.Phase = agentsv1alpha1.SandboxRunning
					utils.SetSandboxCondition(&latest.Status, metav1.Condition{
						Type:               string(agentsv1alpha1.SandboxConditionInplaceUpdate),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded,
						LastTransitionTime: metav1.Now(),
					})
					utils.SetSandboxCondition(&latest.Status, metav1.Condition{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						LastTransitionTime: metav1.Now(),
					})
					_ = c.Status().Update(ctx, latest) //nolint:errcheck // expected on resource version conflicts; next tick will retry
				}
			}
		}
	}()
}

// erroringTemplateLookupCache makes PickSandboxSet fail so table rows can
// exercise an inconclusive template lookup instead of a definitive miss.
type erroringTemplateLookupCache struct {
	infracache.Provider
	err         error
	failRecheck bool
}

func (c *erroringTemplateLookupCache) PickSandboxSet(ctx context.Context, opts infracache.PickSandboxSetOptions) (*agentsv1alpha1.SandboxSet, error) {
	if c.failRecheck {
		c.failRecheck = false
		return c.Provider.PickSandboxSet(ctx, opts)
	}
	return nil, c.err
}

func setCreationFailureFixture(sbx *agentsv1alpha1.Sandbox, failed bool) {
	sbx.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort] = "49984"
	if failed {
		sbx.Status = agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxFailed, Conditions: []metav1.Condition{{
			Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse,
			Reason: agentsv1alpha1.SandboxReadyReasonStartContainerFailed,
		}}}
	}
}

func useFastCreationRetries(t *testing.T) {
	t.Helper()
	interval, jitter := sandboxcr.CreateRetryInterval, sandboxcr.CreateRetryJitter
	sandboxcr.CreateRetryInterval, sandboxcr.CreateRetryJitter = time.Millisecond, 0
	t.Cleanup(func() {
		sandboxcr.CreateRetryInterval, sandboxcr.CreateRetryJitter = interval, jitter
	})
}

func recordManagerSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		assert.NoError(t, tp.Shutdown(context.Background()))
	})
	return recorder
}

func TestSandboxManager_ClaimSandbox(t *testing.T) {
	testutils.InitLogOutput()
	username := "test-user"
	tests := []struct {
		name                string
		opts                infra.CreateSandboxOptions
		managerOptions      config.SandboxManagerOptions
		templateSetup       map[string]int
		prepareSandbox      func(*agentsv1alpha1.Sandbox)
		generatorError      error
		templateLookupErr   error
		failTemplateRecheck bool
		networkFailure      bool
		postReadyFailure    bool
		failFirstCreation   bool
		expectError         string
		expectedErrorCode   errors.ErrorCode
		postCheck           func(t *testing.T, manager *SandboxManager, client ctrlclient.Client, sbx *SandboxView)
		errorCheck          func(t *testing.T, client ctrlclient.Client)
	}{
		{
			name: "network failure preserves successful creation and binding without a Manager delete",
			opts: infra.CreateSandboxOptions{
				User: username, Source: "network-failure",
				Network:    &infra.SandboxNetworkConfig{AllowOut: []string{"example.org"}},
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(true)},
			},
			templateSetup:  map[string]int{"network-failure": 0},
			networkFailure: true,
			expectError:    "clean up sandbox: true", expectedErrorCode: errors.ErrorInternal,
		},
		{
			name:                "template recheck failure retains the Claim span",
			opts:                infra.CreateSandboxOptions{User: username, Namespace: "default", Source: "recheck-error"},
			templateSetup:       map[string]int{"recheck-error": 0},
			templateLookupErr:   apierrors.NewServiceUnavailable("injected template cache failure"),
			failTemplateRecheck: true,
			expectError:         "failed to check template recheck-error", expectedErrorCode: errors.ErrorInternal,
		},
		{
			name:             "hot start final failure retains binding",
			opts:             infra.CreateSandboxOptions{User: username, Source: "hot-failure"},
			templateSetup:    map[string]int{"hot-failure": 1},
			postReadyFailure: true,
			expectError:      "no client TLS bundle", expectedErrorCode: errors.ErrorInternal,
		},
		{
			name: "cold start final failure retains Ready creation and binding",
			opts: infra.CreateSandboxOptions{User: username, Source: "cold-ready-failure",
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(true)}},
			templateSetup:    map[string]int{"cold-ready-failure": 0},
			postReadyFailure: true,
			expectError:      "no client TLS bundle", expectedErrorCode: errors.ErrorInternal,
		},
		{
			name: "cold start final failure retains Failed and Ready attempts",
			opts: infra.CreateSandboxOptions{User: username, Source: "cold-retry-failure",
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(true)}},
			templateSetup:    map[string]int{"cold-retry-failure": 0},
			postReadyFailure: true, failFirstCreation: true,
			expectError: "no client TLS bundle", expectedErrorCode: errors.ErrorInternal,
		},
		{
			name: "cold start counts one Claim and one new instance",
			opts: infra.CreateSandboxOptions{
				User:       username,
				Source:     "cold-start",
				OpenKruise: infra.OpenKruiseCreateOptions{CreateOnNoStock: ptr.To(true)},
			},
			templateSetup: map[string]int{"cold-start": 0},
		},
		{
			name: "Non-existent template should return error",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "non-existent-template",
			},
			expectError:       "sandbox source not found",
			expectedErrorCode: errors.ErrorNotFound,
		},
		{
			name: "Template lookup failure should return internal error without claiming",
			opts: infra.CreateSandboxOptions{
				User:      username,
				Namespace: "team-a",
				Source:    "lookup-error-template",
			},
			templateLookupErr: apierrors.NewServiceUnavailable("injected template cache failure"),
			expectError:       "template lookup failed",
			expectedErrorCode: errors.ErrorInternal,
		},
		{
			name: "No user",
			opts: infra.CreateSandboxOptions{
				Source: "exist-1",
			},
			templateSetup: map[string]int{
				"exist-1": 1,
			},
			expectError:       "user is required",
			expectedErrorCode: errors.ErrorInternal,
		},
		{
			name: "Claim with timeout",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "exist-1",
				Lifecycle: infra.LifecycleOptions{RelativeTimeout: &infra.SandboxTimeoutOffsets{
					PauseAfter:    ptr.To(time.Minute),
					ShutdownAfter: ptr.To(10 * time.Minute),
				}},
			},
			templateSetup: map[string]int{
				"exist-1": 1,
			},
			postCheck: func(t *testing.T, _ *SandboxManager, _ ctrlclient.Client, sbx *SandboxView) {
				opts := sbx.Info()
				assert.WithinDuration(t, time.Now().Add(time.Minute), opts.PauseTime, 2*time.Second)
				assert.Equal(t, 10*time.Minute, opts.ShutdownTime.Sub(opts.PauseTime))
			},
		},
		{
			name: "Claim failed with no stock",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "exist-1",
				OpenKruise: infra.OpenKruiseCreateOptions{
					CreateOnNoStock: ptr.To(false),
				},
			},
			templateSetup: map[string]int{
				"exist-1": 0,
			},
			expectError:       "no stock",
			expectedErrorCode: errors.ErrorInternal,
		},
		{
			name: "Claim with inplace update",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "exist-1",
				OpenKruise: infra.OpenKruiseCreateOptions{
					InplaceUpdate: &infra.InplaceUpdateOptions{Image: "new-image"},
				},
			},
			templateSetup: map[string]int{
				"exist-1": 1,
			},
			postCheck: func(t *testing.T, _ *SandboxManager, client ctrlclient.Client, sbx *SandboxView) {
				persisted := readSandboxForView(t, client, sbx)
				assert.Equal(t, "new-image", persisted.Spec.Template.Spec.Containers[0].Image)
			},
		},
		{
			name: "Inplace resize request exceeding limit is BadRequest",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "exist-1",
				OpenKruise: infra.OpenKruiseCreateOptions{
					InplaceUpdate: &infra.InplaceUpdateOptions{
						Requests: map[string]string{"cpu": "2"},
						Limits:   map[string]string{"cpu": "1"},
					},
				},
			},
			templateSetup:     map[string]int{"exist-1": 1},
			expectError:       "must not exceed limit",
			expectedErrorCode: errors.ErrorBadRequest,
		},
		{
			// Metadata-only change: user labels are propagated by the backend,
			// without InplaceUpdate. The controller patches pod metadata directly
			// without setting the InplaceUpdate condition, so no simulation goroutine
			// is needed and the claim should succeed quickly.
			name: "Claim with metadata-only labels (no inplace update)",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "exist-1",
				OpenKruise: infra.OpenKruiseCreateOptions{Labels: map[string]string{
					"app": "test-app",
					"env": "prod",
				}},
			},
			templateSetup: map[string]int{
				"exist-1": 1,
			},
			postCheck: func(t *testing.T, _ *SandboxManager, client ctrlclient.Client, sbx *SandboxView) {
				persisted := readSandboxForView(t, client, sbx)
				labels := persisted.Spec.Template.Labels
				assert.Equal(t, "test-app", labels["app"], "pod label app should be set via MergePodLabels")
				assert.Equal(t, "prod", labels["env"], "pod label env should be set via MergePodLabels")
			},
		},
		{
			name: "Assignment disabled keeps unmarked pooled sandbox legacy",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "legacy-pool",
			},
			templateSetup: map[string]int{"legacy-pool": 1},
			postCheck: func(t *testing.T, manager *SandboxManager, client ctrlclient.Client, sbx *SandboxView) {
				legacyID := sandboxid.Legacy(sbx.GetNamespace(), sbx.GetName())
				assert.Equal(t, legacyID, sbx.GetSandboxID())

				persisted := readSandboxForView(t, client, sbx)
				assert.Empty(t, persisted.Labels[agentsv1alpha1.LabelSandboxID])
			},
		},
		{
			name: "Assignment disabled clears a pre-existing sandbox ID label",
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "prelabeled-pool",
			},
			templateSetup: map[string]int{"prelabeled-pool": 1},
			prepareSandbox: func(sandbox *agentsv1alpha1.Sandbox) {
				sandbox.Labels[agentsv1alpha1.LabelSandboxID] = "existing-short-id"
			},
			postCheck: func(t *testing.T, manager *SandboxManager, client ctrlclient.Client, sbx *SandboxView) {
				legacyID := sandboxid.Legacy(sbx.GetNamespace(), sbx.GetName())
				assert.Equal(t, legacyID, sbx.GetSandboxID())
				persisted := readSandboxForView(t, client, sbx)
				assert.Empty(t, persisted.Labels[agentsv1alpha1.LabelSandboxID])
				route, ok := manager.proxy.LoadRoute(legacyID)
				require.True(t, ok)
				assert.Equal(t, legacyID, route.ID)
				_, oldPresent := manager.proxy.LoadRoute("existing-short-id")
				assert.False(t, oldPresent)
			},
		},
		{
			name: "Assignment enabled replaces an existing sandbox ID across claim surfaces",
			managerOptions: config.SandboxManagerOptions{
				EnableShortSandboxID: true,
				ShortSandboxIDPrefix: "claim-",
			},
			opts: infra.CreateSandboxOptions{
				User:       username,
				Source:     "short-id-pool",
				OpenKruise: infra.OpenKruiseCreateOptions{Labels: map[string]string{"test.example/label": "requested"}},
			},
			templateSetup: map[string]int{"short-id-pool": 1},
			prepareSandbox: func(sandbox *agentsv1alpha1.Sandbox) {
				sandbox.UID = types.UID("123e4567-e89b-12d3-a456-426614174000")
				sandbox.Labels[agentsv1alpha1.LabelSandboxID] = "caller-supplied-id"
			},
			postCheck: func(t *testing.T, manager *SandboxManager, client ctrlclient.Client, sbx *SandboxView) {
				expectedID := "claim-aaaaaaaaaaaac"

				assert.Equal(t, "requested", sbx.Info().Metadata["test.example/label"])
				assert.Equal(t, expectedID, sbx.GetSandboxID())

				persisted := readSandboxForView(t, client, sbx)
				assert.Equal(t, expectedID, persisted.Labels[agentsv1alpha1.LabelSandboxID])
				assert.Equal(t, "requested", persisted.Labels["test.example/label"])

				route, ok := manager.proxy.LoadRoute(expectedID)
				require.True(t, ok)
				assert.Equal(t, expectedID, route.ID)
				assert.Equal(t, persisted.UID, route.UID)
				legacyID := sandboxid.Legacy(sbx.GetNamespace(), sbx.GetName())
				_, legacyPresent := manager.proxy.LoadRoute(legacyID)
				assert.False(t, legacyPresent)
				_, callerIDPresent := manager.proxy.LoadRoute("caller-supplied-id")
				assert.False(t, callerIDPresent)
			},
		},
		{
			name:           "generator failure prevents any pooled sandbox write",
			managerOptions: config.SandboxManagerOptions{EnableShortSandboxID: true},
			opts: infra.CreateSandboxOptions{
				User:   username,
				Source: "failed-generator-pool",
			},
			generatorError:    fmt.Errorf("generator rejected claim"),
			templateSetup:     map[string]int{"failed-generator-pool": 1},
			expectError:       "generator rejected claim",
			expectedErrorCode: errors.ErrorInternal,
			errorCheck: func(t *testing.T, client ctrlclient.Client) {
				list := &agentsv1alpha1.SandboxList{}
				require.NoError(t, client.List(t.Context(), list))
				require.Len(t, list.Items, 1)
				assert.Empty(t, list.Items[0].Labels[agentsv1alpha1.LabelSandboxID])
				assert.Empty(t, list.Items[0].Annotations[agentsv1alpha1.AnnotationLock])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.managerOptions.EnableDeprecatedResponseMetrics = true
			manager, client := setupTestManager(t, tt.managerOptions)
			if tt.generatorError != nil {
				manager.generateSandboxID = func() (string, error) { return "", tt.generatorError }
			}
			coldStart := ptr.Deref(tt.opts.OpenKruise.CreateOnNoStock, false)
			var createdInstances []*agentsv1alpha1.Sandbox
			t.Cleanup(func() {
				for _, instance := range createdInstances {
					expectations.ResourceVersionExpectationDelete(instance)
				}
			})
			if tt.failFirstCreation {
				useFastCreationRetries(t)
			}
			testIP := "1.2.3.4"
			createAt := metav1.Now()
			for template, available := range tt.templateSetup {
				sbs := &agentsv1alpha1.SandboxSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      template,
						Namespace: "default",
					},
				}
				if coldStart {
					sbs.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test-image"}}}}
				}
				err := client.Create(t.Context(), sbs)
				require.NoError(t, err)
				for i := 0; i < available; i++ {
					testSbx := &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      fmt.Sprintf("%s-%d", template, i),
							Namespace: "default",
							UID:       types.UID(uuid.NewString()),
							Labels: map[string]string{
								agentsv1alpha1.LabelSandboxTemplate:  template,
								agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False,
							},
							CreationTimestamp: createAt,
							Annotations:       map[string]string{},
							OwnerReferences: []metav1.OwnerReference{
								{
									APIVersion:         agentsv1alpha1.SandboxSetControllerKind.GroupVersion().String(),
									Kind:               agentsv1alpha1.SandboxSetControllerKind.Kind,
									Name:               "test-sandboxset",
									UID:                "12345",
									Controller:         ptr.To(true),
									BlockOwnerDeletion: ptr.To(true),
								},
							},
						},
						Spec: agentsv1alpha1.SandboxSpec{
							EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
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
						Status: agentsv1alpha1.SandboxStatus{
							Phase: agentsv1alpha1.SandboxRunning,
							Conditions: []metav1.Condition{
								{
									Type:   string(agentsv1alpha1.SandboxConditionReady),
									Status: metav1.ConditionTrue,
								},
							},
							PodInfo: agentsv1alpha1.PodInfo{
								PodIP: testIP,
							},
						},
					}
					if tt.prepareSandbox != nil {
						tt.prepareSandbox(testSbx)
					}
					if tt.postReadyFailure {
						setCreationFailureFixture(testSbx, false)
					}
					// Release the process-wide expectation when this fixture is done.
					t.Cleanup(func() {
						expectations.ResourceVersionExpectationDelete(testSbx)
					})
					CreateSandboxWithStatus(t, client, testSbx)
				}
				require.Eventually(t, func() bool {
					list, err := manager.infra.(*sandboxcr.Infra).Cache.ListSandboxesInPool(t.Context(), infracache.ListSandboxesInPoolOptions{
						Pool: template,
					})
					if err != nil {
						return false
					}
					return len(list) == available
				}, 100*time.Millisecond, 5*time.Millisecond)
			}

			// For tests with InplaceUpdate and available sandboxes (LockTypeUpdate),
			// simulate the controller processing the in-place update by setting the
			// InplaceUpdate condition to True/Succeeded.
			hasAvailable := false
			for _, count := range tt.templateSetup {
				if count > 0 {
					hasAvailable = true
					break
				}
			}
			if tt.opts.OpenKruise.InplaceUpdate != nil && hasAvailable {
				tt.opts.CreateTimeout = 2 * time.Second
				simulateInplaceUpdateControllerForApiTest(t.Context(), client)
			} else {
				tt.opts.CreateTimeout = 100 * time.Millisecond
			}
			if tt.templateLookupErr != nil {
				infraInstance, ok := manager.infra.(*sandboxcr.Infra)
				require.True(t, ok)
				original := infraInstance.Cache
				infraInstance.Cache = &erroringTemplateLookupCache{Provider: original, err: tt.templateLookupErr, failRecheck: tt.failTemplateRecheck}
				t.Cleanup(func() { infraInstance.Cache = original })
			}
			var recorder *tracetest.SpanRecorder
			if tt.networkFailure || tt.failTemplateRecheck {
				recorder = recordManagerSpans(t)
			}
			if coldStart || tt.networkFailure {
				backend := manager.infra.(*sandboxcr.Infra)
				backend.Cache = cachetest.InterceptClient(backend.Cache, interceptor.Funcs{
					Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
						if _, ok := obj.(*agentsv1alpha1.TrafficPolicy); ok && tt.networkFailure {
							return assert.AnError
						}
						sbx, ok := obj.(*agentsv1alpha1.Sandbox)
						if !ok || !coldStart {
							return c.Create(ctx, obj, opts...)
						}
						sbx.Name = "cold-start-" + uuid.NewString()
						sbx.UID = types.UID(uuid.NewString())
						if tt.postReadyFailure {
							sbx.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort] = "49984"
						}
						if err := c.Create(ctx, sbx, opts...); err != nil {
							return err
						}
						sbx.Status = agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, PodInfo: agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"}, Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}}
						if tt.postReadyFailure {
							setCreationFailureFixture(sbx, tt.failFirstCreation && len(createdInstances) == 0)
						}
						createdInstances = append(createdInstances, sbx.DeepCopy())
						return c.Status().Update(ctx, sbx)
					},
				})
			}
			var claimed *SandboxView
			var claimErr error
			namespace := tt.opts.Namespace
			if namespace == "" {
				namespace = "default"
			}
			err := retry.OnError(wait.Backoff{
				Duration: 100 * time.Millisecond,
				Factor:   1,
				Steps:    20,
			}, func(err error) bool {
				return strings.Contains(err.Error(), "no stock")
			}, func() error {
				before := readCreationSamples(t)
				successBefore := before.count("sandbox_claim_total", namespace, "success")
				failureBefore := before.count("sandbox_claim_total", namespace, "failure")
				creationBefore := before.count("sandbox_create_total", namespace, "success")
				failedCreationBefore := before.count("sandbox_create_total", namespace, "failure")
				claimType := agentsv1alpha1.ClaimMethodHotStart
				if coldStart {
					claimType = agentsv1alpha1.ClaimMethodColdStart
				}
				histogramBefore := before.claims[[3]string{namespace, "success", claimType}]
				failedHistogramBefore := before.claims[[3]string{namespace, "failure", claimType}]
				wantRequestCounts := before.counters["sandbox_claim_creation_responses"]
				var got *SandboxView
				var err error
				create := func(t *testing.T) {
					got, err = manager.CreateSandbox(t.Context(), CreateSandboxOptions{Infra: tt.opts})
				}
				if len(tt.templateSetup) == 0 {
					synctest.Test(t, create)
				} else {
					create(t)
				}
				wantSuccess, wantFailure, wantCreation := successBefore, failureBefore, creationBefore
				if err == nil || tt.networkFailure {
					wantSuccess++
					if coldStart {
						wantCreation++
					}
				}
				wantFailedCreation := failedCreationBefore
				wantFailedHistogram := failedHistogramBefore
				if tt.postReadyFailure {
					bindings := 1
					if tt.failFirstCreation {
						bindings++
						wantFailedCreation++
					}
					wantFailure += float64(bindings)
					wantFailedHistogram += uint64(bindings)
					if coldStart {
						wantCreation++
						require.Len(t, createdInstances, bindings)
						if bindings == 2 {
							assert.NotEqual(t, createdInstances[0].UID, createdInstances[1].UID)
							assert.NotEqual(t, createdInstances[0].Annotations[agentsv1alpha1.AnnotationLock], createdInstances[1].Annotations[agentsv1alpha1.AnnotationLock])
						}
					}
				}
				after := readCreationSamples(t)
				if recorder != nil {
					require.Nil(t, got)
					var request sdktrace.ReadOnlySpan
					for _, span := range recorder.Ended() {
						require.NotEqual(t, tracing.SpanManagerDeleteSandbox, span.Name())
						if span.Name() == tracing.SpanManagerClaimSandbox {
							request = span
						}
					}
					require.NotNil(t, request)
					require.Equal(t, codes.Error, request.Status().Code)
				}
				if tt.networkFailure {
					require.Len(t, createdInstances, 1)
					assert.Equal(t, before.counters["sandbox_delete_requests_total"], after.counters["sandbox_delete_requests_total"])
				}
				assert.Equal(t, wantSuccess, after.count("sandbox_claim_total", namespace, "success"))
				assert.Equal(t, wantFailure, after.count("sandbox_claim_total", namespace, "failure"), "count each actual binding, even on final failure")
				assert.Equal(t, wantCreation, after.count("sandbox_create_total", namespace, "success"))
				assert.Equal(t, wantFailedCreation, after.count("sandbox_create_total", namespace, "failure"))
				assert.Equal(t, wantFailedHistogram, after.claims[[3]string{namespace, "failure", claimType}])
				// Successful calls use the Sandbox namespace; failed calls use the request namespace.
				if err != nil && len(tt.templateSetup) > 0 {
					wantRequestCounts[resultCounterLabels{namespace: tt.opts.Namespace, result: "failure"}]++
				} else if err == nil {
					wantRequestCounts[resultCounterLabels{namespace: namespace, result: "success"}]++
				}
				assert.Equal(t, wantRequestCounts, after.counters["sandbox_claim_creation_responses"], "each call increments only its expected request counter")
				wantHistogram := histogramBefore
				if err == nil || tt.networkFailure {
					wantHistogram++
				}
				assert.Equal(t, wantHistogram, after.claims[[3]string{namespace, "success", claimType}])
				if err == nil {
					claimed = got
				}
				claimErr = err
				return err
			})
			// retry.OnError replaces an interrupted error (e.g. one wrapping context.DeadlineExceeded)
			// with the last retriable error, which is nil if none occurred; keep the real claim error.
			if err == nil && claimed == nil {
				err = claimErr
			}

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Equal(t, tt.expectedErrorCode, errors.GetErrCode(err))
				assert.Contains(t, err.Error(), tt.expectError)
				assert.Nil(t, claimed)
				for _, instance := range createdInstances {
					lock := instance.Annotations[agentsv1alpha1.AnnotationLock]
					_, parseErr := uuid.Parse(lock)
					assert.NoError(t, parseErr)
				}
				if tt.templateLookupErr != nil {
					assert.ErrorIs(t, err, tt.templateLookupErr)
				}
				if tt.errorCheck != nil {
					tt.errorCheck(t, client)
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, claimed)
				if tt.postCheck != nil {
					tt.postCheck(t, manager, client, claimed)
				}
				// check route
				sandboxID := claimed.GetSandboxID()
				assert.Eventually(t, func() bool {
					route, ok := manager.proxy.LoadRoute(sandboxID)
					if !ok {
						return false
					}
					idMatch := route.ID == sandboxID
					ipMatch := route.IP == testIP
					ownerMatch := route.Owner == username
					return idMatch && ipMatch && ownerMatch
				}, time.Second, 10*time.Millisecond)
			}
		})
	}
}

func TestSandboxManager_NamespaceAwareSandboxOptions(t *testing.T) {
	manager, client := setupTestManager(t)
	sandboxes := []*agentsv1alpha1.Sandbox{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sandbox-a",
				Namespace: "team-a",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner:     testUser,
					agentsv1alpha1.AnnotationClaimTime: "2026-01-01T00:00:00Z",
				},
				Labels: map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
				PodInfo:    agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sandbox-b",
				Namespace: "team-b",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner:     testUser,
					agentsv1alpha1.AnnotationClaimTime: "2026-01-01T00:00:00Z",
				},
				Labels: map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
				PodInfo:    agentsv1alpha1.PodInfo{PodIP: "10.0.0.2"},
			},
		},
	}
	for _, sbx := range sandboxes {
		CreateSandboxWithStatus(t, client, sbx)
	}

	list, _, err := manager.ListSandboxes(t.Context(), ListSandboxesOptions{
		Scope: infra.SelectSandboxesOptions{Namespace: "team-a", User: testUser},
	})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "team-a", list[0].Namespace)
	assert.Equal(t, "sandbox-a", list[0].Name)

	got, err := manager.GetSandbox(t.Context(), testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
		Namespace: "team-b",
		SandboxID: sandboxid.Resolve(sandboxes[1]),
	})
	require.NoError(t, err)
	assert.Equal(t, "team-b", got.GetNamespace())
	assert.Equal(t, "sandbox-b", got.GetName())

	getCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, err = manager.GetSandbox(getCtx, testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
		Namespace: "team-a",
		SandboxID: sandboxid.Resolve(sandboxes[1]),
	})
	require.Error(t, err)
	// A namespace-scoped lookup of a foreign sandbox is a definitive miss, so it
	// must classify as NotFound rather than as an inconclusive lookup that only
	// exhausted the bounded propagation wait.
	assert.Equal(t, errors.ErrorNotFound, errors.GetErrCode(err))
}

func TestSandboxViewKeepsOneObservation(t *testing.T) {
	manager := &SandboxManager{}
	backend := sandboxcr.AsSandbox(getSandboxForApiTest("view", func(sbx *agentsv1alpha1.Sandbox) {
		sbx.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}}
		sbx.Annotations["app"] = "original"
		sbx.Annotations[agentsv1alpha1.AnnotationRuntimeAccessToken] = "authorized"
		sbx.Labels[agentsv1alpha1.LabelSandboxClaimMethod] = "original"
	}), nil)
	view := manager.newSandboxView(backend)

	// Both the backend handle and an API-owned copy may change after the view
	// was captured, without changing the observations behind that authority.
	backend.Annotations["app"] = "replaced"
	backend.Annotations[agentsv1alpha1.AnnotationRuntimeAccessToken] = "changed"
	backend.Labels[agentsv1alpha1.LabelSandboxClaimMethod] = "replaced"
	copy := view.Info()
	require.Len(t, copy.Resources, 1)
	copy.Resources[0].Name = "changed"
	copy.Metadata["app"] = "changed"
	copy.OpenKruise.ClaimMethod = "changed"

	info := view.Info()
	assert.Equal(t, "app", info.Resources[0].Name)
	assert.Equal(t, "original", info.Metadata["app"])
	assert.Equal(t, "authorized", view.Credentials().RuntimeAccessToken)
	assert.NotContains(t, info.Metadata, agentsv1alpha1.AnnotationRuntimeAccessToken)
	assert.Equal(t, "original", info.OpenKruise.ClaimMethod)
	_, err := (&SandboxManager{}).boundHandle(view)
	require.Error(t, err)
}

func TestSandboxManager_GetSandbox(t *testing.T) {
	manager, client := setupTestManager(t)

	runningSbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "running-pod",
			Namespace: "default",
			Labels:    map[string]string{},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: testUser,
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		},
	}

	pausedSbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "paused-pod",
			Namespace: "default",
			Labels:    map[string]string{},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: testUser,
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			Paused: true,
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	availableSbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "available-pod",
			Namespace:       "default",
			Labels:          map[string]string{},
			OwnerReferences: GetSbsOwnerReference(),
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		},
	}

	failedSbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "failed-pod",
			Namespace: "default",
			Labels:    map[string]string{},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: testUser,
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionFalse,
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		},
	}

	dupSbxA := runningSbx.DeepCopy()
	dupSbxA.Name = "dup-pod-a"
	dupSbxA.Labels[agentsv1alpha1.LabelSandboxID] = "dup-short-id"
	dupSbxB := runningSbx.DeepCopy()
	dupSbxB.Name = "dup-pod-b"
	dupSbxB.Labels[agentsv1alpha1.LabelSandboxID] = "dup-short-id"

	reservedFailedSbx := failedSbx.DeepCopy()
	reservedFailedSbx.Name = "reserved-failed-pod"
	reservedFailedSbx.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True

	sandboxes := []*agentsv1alpha1.Sandbox{runningSbx, pausedSbx, availableSbx, failedSbx, reservedFailedSbx, dupSbxA, dupSbxB}
	now := metav1.Now()
	for _, sbx := range sandboxes {
		sbx.CreationTimestamp = now
		sbx.Labels[agentsv1alpha1.LabelSandboxIsClaimed] = "true"
		CreateSandboxWithStatus(t, client, sbx)
	}

	tests := []struct {
		name              string
		sandboxID         string
		expectError       bool
		expectedErrorCode errors.ErrorCode
		expectedState     string
		expectMessage     string
		absentMessage     string
		expectCause       error
	}{
		{
			name:              "Get running pod",
			sandboxID:         "default--running-pod",
			expectError:       false,
			expectedErrorCode: "",
			expectedState:     sandboxstate.Running,
		},
		{
			name:              "Get paused pod",
			sandboxID:         "default--paused-pod",
			expectError:       false,
			expectedErrorCode: "",
			expectedState:     sandboxstate.Paused,
		},
		{
			name:              "Get available pod should return error",
			sandboxID:         "default--available-pod",
			expectError:       true,
			expectedErrorCode: errors.ErrorNotFound,
			expectedState:     "",
		},
		{
			name:              "Get failed pod should return conflict",
			sandboxID:         "default--failed-pod",
			expectError:       true,
			expectedErrorCode: errors.ErrorConflict,
			expectedState:     "",
		},
		{
			name:              "Get reserved failed pod should return not found",
			sandboxID:         "default--reserved-failed-pod",
			expectError:       true,
			expectedErrorCode: errors.ErrorNotFound,
			expectedState:     "",
		},
		{
			name:              "Get non-existent pod should return error",
			sandboxID:         "default--non-existent-pod",
			expectError:       true,
			expectedErrorCode: errors.ErrorNotFound,
			expectedState:     "",
			absentMessage:     "duplicate reserved",
		},
		{
			name:              "Get duplicate-labeled pod reports backend identity fault",
			sandboxID:         "dup-short-id",
			expectError:       true,
			expectedErrorCode: errors.ErrorInternal,
			expectedState:     "",
			expectMessage:     "conflicting identities",
			absentMessage:     "duplicate reserved",
			expectCause:       infracache.ErrSandboxIDAmbiguous,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			sbx, err := manager.GetSandbox(ctx, testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
				SandboxID: tt.sandboxID,
			})

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error but got none")
				} else {
					if errors.GetErrCode(err) != tt.expectedErrorCode {
						t.Errorf("Expected error code %s, got %s", tt.expectedErrorCode, errors.GetErrCode(err))
					}
					if tt.expectMessage != "" {
						assert.Contains(t, err.Error(), tt.expectMessage)
					}
					if tt.absentMessage != "" {
						assert.NotContains(t, err.Error(), tt.absentMessage)
					}
					if tt.expectCause != nil {
						assert.ErrorIs(t, err, tt.expectCause)
					}
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if sbx == nil {
					t.Errorf("Expected pod but got nil")
				} else if state, reason := sbx.GetState(); state != tt.expectedState {
					t.Errorf("Expected pod state %s, got %s(%s)", tt.expectedState, state, reason)
				}
			}
		})
	}
}

func TestSandboxManager_GetSandboxExpectedStates(t *testing.T) {
	manager, client := setupTestManager(t)

	notReadySbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "not-ready-pod",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxIsClaimed: "true",
			},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: testUser,
			},
			CreationTimestamp: metav1.Now(),
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionFalse,
				},
			},
		},
	}
	CreateSandboxWithStatus(t, client, notReadySbx)

	tests := []struct {
		name              string
		user              string
		sandboxID         string
		injectCacheErr    error
		expectError       string
		expectedErrorCode errors.ErrorCode
		expectedState     string
		expectedReason    string
	}{
		{
			name:           "owned not-ready running sandbox is returned",
			user:           testUser,
			sandboxID:      sandboxid.Resolve(notReadySbx),
			expectedState:  sandboxstate.Provisioning,
			expectedReason: "RunningResourceClaimedButNotReady",
		},
		{
			name:              "non-owner is rejected",
			user:              "other-user",
			sandboxID:         sandboxid.Resolve(notReadySbx),
			expectError:       "not found",
			expectedErrorCode: errors.ErrorNotFound,
		},
		{
			name:              "missing sandbox is not found",
			user:              testUser,
			sandboxID:         "default--missing-pod",
			expectError:       "not found",
			expectedErrorCode: errors.ErrorNotFound,
		},
		{
			name:              "inconclusive lookup is internal",
			user:              testUser,
			sandboxID:         sandboxid.Resolve(notReadySbx),
			injectCacheErr:    fmt.Errorf("cache unavailable"),
			expectError:       "failed to get sandbox",
			expectedErrorCode: errors.ErrorInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.injectCacheErr != nil {
				infraInstance, ok := manager.infra.(*sandboxcr.Infra)
				require.True(t, ok)
				original := infraInstance.Cache
				infraInstance.Cache = &erroringClaimedSandboxCache{Provider: original, err: tt.injectCacheErr}
				t.Cleanup(func() { infraInstance.Cache = original })
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			sbx, err := manager.GetSandbox(ctx, tt.user, nil, infra.GetSandboxOptions{
				SandboxID: tt.sandboxID,
			})
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				assert.Equal(t, tt.expectedErrorCode, errors.GetErrCode(err))
				if tt.injectCacheErr != nil {
					assert.ErrorIs(t, err, tt.injectCacheErr)
				}
				return
			}

			require.NoError(t, err)
			state, reason := sbx.GetState()
			assert.Equal(t, tt.expectedState, state)
			assert.Equal(t, tt.expectedReason, reason)
		})
	}
}

// erroringClaimedSandboxCache fails every claimed-sandbox read with a
// non-not-found error, so the lookup stays inconclusive instead of reporting a
// definitive miss.
type erroringClaimedSandboxCache struct {
	infracache.Provider
	err error
}

func (c *erroringClaimedSandboxCache) GetClaimedSandbox(context.Context, infracache.GetClaimedSandboxOptions) (*agentsv1alpha1.Sandbox, error) {
	return nil, c.err
}

func TestSandboxManager_PauseSandbox(t *testing.T) {
	testutils.InitLogOutput()

	tests := []struct {
		name          string
		initSandbox   func(sbx *agentsv1alpha1.Sandbox)
		expectError   bool
		expectedState string
		expectedIP    string
	}{
		{
			name: "pause running sandbox successfully",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxRunning
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Spec.Paused = false
				sbx.Status.PodInfo.PodIP = "10.0.0.1"
			},
			expectError:   false,
			expectedState: sandboxstate.Paused,
			expectedIP:    "10.0.0.1",
		},
		{
			name: "pause already paused sandbox should success",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxPaused
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Spec.Paused = true
				sbx.Status.PodInfo.PodIP = "10.0.0.2"
			},
			expectError:   false,
			expectedState: sandboxstate.Paused,
			expectedIP:    "10.0.0.2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, client := setupTestManager(t)
			mgr := manager.infra.(*sandboxcr.Infra).Cache.(*cachetest.Cache).GetMockManager()

			sandbox := getSandboxForApiTest(tt.name)
			tt.initSandbox(sandbox)
			mgr.AddWaitReconcileKey(sandbox)

			CreateSandboxWithStatus(t, client, sandbox)

			// Get sandbox
			sbx, err := manager.GetSandbox(t.Context(), testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
				SandboxID: sandboxid.Resolve(sandbox),
			})
			if err != nil {
				t.Fatalf("Failed to get sandbox: %v", err)
			}

			time.AfterFunc(50*time.Millisecond, func() {
				updated := &agentsv1alpha1.Sandbox{}
				getErr := client.Get(t.Context(), ctrlclient.ObjectKeyFromObject(sandbox), updated)
				assert.NoError(t, getErr)
				updated.Status.Phase = agentsv1alpha1.SandboxPaused
				updated.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				}
				updateErr := client.Status().Update(t.Context(), updated)
				assert.NoError(t, updateErr)
			})

			// Pause sandbox
			err = manager.PauseSandbox(t.Context(), sbx, infra.PauseOptions{})

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)

			// Verify route is synced (InplaceRefresh should have updated it)
			route, ok := manager.proxy.LoadRoute(sandboxid.Resolve(sandbox))
			assert.True(t, ok, "Route should be synced")
			assert.Equal(t, sandboxid.Resolve(sandbox), route.ID)
			assert.Equal(t, tt.expectedIP, route.IP)
			assert.Equal(t, testUser, route.Owner)
			// Verify sandbox state matches expected
			if tt.expectedState != "" {
				actualSbx, err := manager.GetSandbox(t.Context(), testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
					SandboxID: sandboxid.Resolve(sandbox),
				})
				if err == nil {
					actualState, _ := actualSbx.GetState()
					assert.Equal(t, tt.expectedState, actualState, "Sandbox state should match")
				}
			}
		})
	}
}

func TestSandboxManager_ResumeSandbox(t *testing.T) {
	testutils.InitLogOutput()

	tests := []struct {
		name          string
		initSandbox   func(sbx *agentsv1alpha1.Sandbox)
		expectError   bool
		expectedState string
		expectedIP    string
		ipChanged     bool
	}{
		{
			name: "resume paused sandbox successfully",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxPaused
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Spec.Paused = true
				sbx.Status.PodInfo.PodIP = "10.0.0.1"
			},
			expectError:   false,
			expectedState: sandboxstate.Running,
			expectedIP:    "10.0.0.1",
			ipChanged:     false,
		},
		{
			name: "resume paused sandbox with IP change",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxPaused
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Spec.Paused = true
				sbx.Status.PodInfo.PodIP = "10.0.0.1"
			},
			expectError:   false,
			expectedState: sandboxstate.Running,
			expectedIP:    "10.0.0.2", // IP changed after resume
			ipChanged:     true,
		},
		{
			name: "resume already running sandbox should success",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxRunning
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Spec.Paused = false
				sbx.Status.PodInfo.PodIP = "10.0.0.1"
			},
			expectError:   false,
			expectedState: sandboxstate.Running,
			expectedIP:    "10.0.0.1",
			ipChanged:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, client := setupTestManager(t)
			mgr := manager.infra.(*sandboxcr.Infra).Cache.(*cachetest.Cache).GetMockManager()

			sandbox := getSandboxForApiTest(tt.name)
			tt.initSandbox(sandbox)

			CreateSandboxWithStatus(t, client, sandbox)
			mgr.AddWaitReconcileKey(sandbox)

			// Get sandbox
			sbx, err := manager.GetSandbox(t.Context(), testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
				SandboxID: sandboxid.Resolve(sandbox),
			})
			if err != nil {
				t.Fatalf("Failed to get sandbox: %v", err)
			}

			// Set initial route in proxy
			initialRoute, err := sbx.handle.GetRoute(t.Context())
			require.NoError(t, err)
			manager.proxy.SetRoute(initialRoute)

			// Resume sandbox
			if !tt.expectError {
				// Simulate controller updating sandbox status after resume
				time.AfterFunc(50*time.Millisecond, func() {
					updated := &agentsv1alpha1.Sandbox{}
					err := client.Get(t.Context(), ctrlclient.ObjectKeyFromObject(sandbox), updated)
					if err != nil {
						return
					}
					updated.Status.Phase = agentsv1alpha1.SandboxRunning
					updated.Status.Conditions = []metav1.Condition{
						{
							Type:   string(agentsv1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					}
					if tt.ipChanged {
						updated.Status.PodInfo.PodIP = tt.expectedIP
					}
					_ = client.Status().Update(t.Context(), updated)
				})
			}

			_, err = manager.ResumeSandbox(t.Context(), sbx, infra.ResumeOptions{})

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)

			// Verify route is synced
			route, ok := manager.proxy.LoadRoute(sandboxid.Resolve(sandbox))
			assert.True(t, ok, "Route should be synced")
			assert.Equal(t, sandboxid.Resolve(sandbox), route.ID)
			assert.Equal(t, tt.expectedIP, route.IP)
			assert.Equal(t, testUser, route.Owner)
			assert.Equal(t, tt.expectedState, route.State)
		})
	}
}

func TestSandboxManager_CloneSandbox(t *testing.T) {
	testutils.InitLogOutput()

	checkpointID := "test-checkpoint-clone"
	user := "test-user"

	// Define context key types for sandbox override
	type sbxOverrideKey struct{}
	type sbxOverride struct {
		Name       string
		RuntimeURL string
	}

	tests := []struct {
		name                   string
		opts                   infra.CreateSandboxOptions
		managerOptions         config.SandboxManagerOptions
		sbxOverride            sbxOverride
		createdUID             types.UID
		generatorError         error
		setupResources         bool
		preexistingSandboxName string
		postReadyFailure       bool
		failFirstCreation      bool
		expectError            string
		expectedErrorCode      errors.ErrorCode
		postCheck              func(t *testing.T, manager *SandboxManager, sbx *SandboxView, persisted *agentsv1alpha1.Sandbox)
		errorCheck             func(t *testing.T, client ctrlclient.Client)
		useSynctest            bool
	}{
		{
			name:           "clone final failure retains Ready creation",
			opts:           infra.CreateSandboxOptions{User: user, Source: checkpointID},
			setupResources: true, postReadyFailure: true,
			expectError: "no client TLS bundle", expectedErrorCode: errors.ErrorInternal,
		},
		{
			name:           "clone final failure retains Failed and Ready attempts",
			opts:           infra.CreateSandboxOptions{User: user, Source: checkpointID},
			setupResources: true, postReadyFailure: true, failFirstCreation: true,
			expectError: "no client TLS bundle", expectedErrorCode: errors.ErrorInternal,
		},
		{
			name: "successful clone assigns identity from clone UID",
			managerOptions: config.SandboxManagerOptions{
				EnableShortSandboxID: true,
				ShortSandboxIDPrefix: "clone-",
			},
			opts: infra.CreateSandboxOptions{
				User:             user,
				Source:           checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			sbxOverride:    sbxOverride{Name: "test-sandbox-clone-success"},
			createdUID:     types.UID("123e4567-e89b-12d3-a456-426614174001"),
			setupResources: true,
			postCheck: func(t *testing.T, manager *SandboxManager, sbx *SandboxView, persisted *agentsv1alpha1.Sandbox) {
				expectedID := "clone-aaaaaaaaaaaac"
				assert.Equal(t, expectedID, sbx.GetSandboxID())
				assert.Equal(t, expectedID, persisted.Labels[agentsv1alpha1.LabelSandboxID])
				route, ok := manager.proxy.LoadRoute(expectedID)
				require.True(t, ok)
				assert.Equal(t, expectedID, route.ID)
				assert.Equal(t, persisted.UID, route.UID)
				_, legacyPresent := manager.proxy.LoadRoute(sandboxid.Legacy(sbx.GetNamespace(), sbx.GetName()))
				assert.False(t, legacyPresent)
			},
		},
		{
			name: "clone with non-existent checkpoint",
			opts: infra.CreateSandboxOptions{
				User:             user,
				Source:           "non-existent-checkpoint",
				CreateTimeout:    10 * time.Second,
				WaitReadyTimeout: 30 * time.Second,
			},
			setupResources:    false,
			expectError:       "sandbox source not found",
			expectedErrorCode: errors.ErrorNotFound,
			useSynctest:       true,
		},
		{
			name: "explicit name collision returns conflict",
			opts: infra.CreateSandboxOptions{
				Namespace:        "default",
				User:             user,
				Source:           checkpointID,
				OpenKruise:       infra.OpenKruiseCreateOptions{Name: "existing-sandbox"},
				WaitReadyTimeout: 30 * time.Second,
			},
			setupResources:         true,
			preexistingSandboxName: "existing-sandbox",
			expectError:            "already exists",
			expectedErrorCode:      errors.ErrorConflict,
		},
		{
			name:           "short ID generation failure happens before clone create",
			managerOptions: config.SandboxManagerOptions{EnableShortSandboxID: true},
			opts: infra.CreateSandboxOptions{
				User:             user,
				Source:           checkpointID,
				WaitReadyTimeout: 30 * time.Second,
				OpenKruise: infra.OpenKruiseCreateOptions{
					ReserveFailedSandboxFor: ptr.To(lifecycle.ReserveFailedSandboxNever),
				},
			},
			generatorError:    fmt.Errorf("generate clone ID"),
			sbxOverride:       sbxOverride{Name: "failed-short-id-clone"},
			setupResources:    true,
			expectError:       "generate clone ID",
			expectedErrorCode: errors.ErrorInternal,
			errorCheck: func(t *testing.T, client ctrlclient.Client) {
				persisted := &agentsv1alpha1.Sandbox{}
				err := client.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "failed-short-id-clone"}, persisted)
				assert.True(t, apierrors.IsNotFound(err))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, client := setupTestManager(t, tt.managerOptions)
			if tt.generatorError != nil {
				manager.generateSandboxID = func() (string, error) { return "", tt.generatorError }
			}

			var createdInstances []*agentsv1alpha1.Sandbox
			t.Cleanup(func() {
				for _, instance := range createdInstances {
					expectations.ResourceVersionExpectationDelete(instance)
				}
			})
			if tt.failFirstCreation {
				useFastCreationRetries(t)
			}
			// Decorator: DefaultCreateSandbox - set sandbox ready after creation
			origCreateSandbox := sandboxcr.DefaultCreateSandbox
			sandboxcr.DefaultCreateSandbox = func(ctx context.Context, sbx *agentsv1alpha1.Sandbox, c ctrlclient.Client) (*agentsv1alpha1.Sandbox, error) {
				if override, ok := ctx.Value(sbxOverrideKey{}).(sbxOverride); ok {
					if override.Name != "" {
						sbx.Name = override.Name
					}
				}
				if tt.createdUID != "" {
					sbx.UID = tt.createdUID
				}
				if tt.postReadyFailure {
					sbx.Name = "clone-failure-" + uuid.NewString()
					sbx.UID = types.UID(uuid.NewString())
					sbx.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort] = "49984"
				}
				created, err := origCreateSandbox(ctx, sbx, c)
				if err != nil {
					return nil, err
				}
				// Update Sandbox status to Ready
				created.Status = agentsv1alpha1.SandboxStatus{
					Phase:              agentsv1alpha1.SandboxRunning,
					ObservedGeneration: created.Generation,
					Conditions: []metav1.Condition{
						{
							Type:   string(agentsv1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
							Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
						},
					},
					PodInfo: agentsv1alpha1.PodInfo{
						PodIP: "1.2.3.4",
					},
				}
				if tt.postReadyFailure {
					setCreationFailureFixture(created, tt.failFirstCreation && len(createdInstances) == 0)
				}
				createdInstances = append(createdInstances, created.DeepCopy())
				if err = c.Status().Update(ctx, created); err != nil {
					return nil, err
				}
				return created, nil
			}
			t.Cleanup(func() { sandboxcr.DefaultCreateSandbox = origCreateSandbox })

			if tt.setupResources {
				// Create SandboxTemplate with same name as checkpoint
				sbt := &agentsv1alpha1.SandboxTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      checkpointID,
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxTemplateSpec{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "main", Image: "test-image"},
								},
							},
						},
					},
				}
				err := client.Create(t.Context(), sbt)
				require.NoError(t, err)

				// Create Checkpoint with same name as SandboxTemplate
				cp := &agentsv1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{
						Name:      checkpointID,
						Namespace: "default",
						UID:       types.UID("123e4567-e89b-12d3-a456-426614174099"),
						Labels: map[string]string{
							agentsv1alpha1.LabelSandboxTemplate: checkpointID,
						},
					},
					Status: agentsv1alpha1.CheckpointStatus{
						CheckpointId: checkpointID,
					},
				}
				err = client.Create(t.Context(), cp)
				require.NoError(t, err)
				cp.Status.CheckpointId = checkpointID
				err = client.Status().Update(t.Context(), cp)
				require.NoError(t, err)
			}

			if tt.preexistingSandboxName != "" {
				existing := &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tt.preexistingSandboxName,
						Namespace: "default",
					},
				}
				err := client.Create(t.Context(), existing)
				require.NoError(t, err)
			}

			// Build context with sbxOverride if needed
			ctx := t.Context()
			if tt.sbxOverride.Name != "" {
				ctx = context.WithValue(ctx, sbxOverrideKey{}, tt.sbxOverride)
			}

			if tt.opts.CreateTimeout == 0 {
				tt.opts.CreateTimeout = 100 * time.Millisecond
			}
			before := readCreationSamples(t)
			creationBefore := before.count("sandbox_create_total", "default", "success")
			failedCreationBefore := before.count("sandbox_create_total", "default", "failure")
			cloneFailuresBefore := before.count("sandbox_clone_total", tt.opts.Namespace, "failure")
			var sbx *SandboxView
			var err error
			if tt.useSynctest {
				synctest.Test(t, func(t *testing.T) {
					sbx, err = manager.CreateSandbox(t.Context(), CreateSandboxOptions{Infra: tt.opts})
				})
			} else {
				sbx, err = manager.CreateSandbox(ctx, CreateSandboxOptions{Infra: tt.opts})
			}
			after := readCreationSamples(t)
			creationWant, failedCreationWant := creationBefore, failedCreationBefore
			if tt.expectError == "" || tt.postReadyFailure {
				creationWant++
			}
			if tt.failFirstCreation {
				failedCreationWant++
			}
			if tt.postReadyFailure {
				attempts := 1
				if tt.failFirstCreation {
					attempts++
				}
				require.Len(t, createdInstances, attempts)
				if attempts == 2 {
					assert.NotEqual(t, createdInstances[0].UID, createdInstances[1].UID)
					assert.NotEqual(t, createdInstances[0].Annotations[agentsv1alpha1.AnnotationLock], createdInstances[1].Annotations[agentsv1alpha1.AnnotationLock])
				}
			}
			if !tt.setupResources {
				assert.Equal(t, cloneFailuresBefore, after.count("sandbox_clone_total", tt.opts.Namespace, "failure"))
			} else if tt.expectError != "" {
				assert.Equal(t, cloneFailuresBefore+1, after.count("sandbox_clone_total", tt.opts.Namespace, "failure"), "one final failure per Clone call")
			}
			assert.Equal(t, creationWant, after.count("sandbox_create_total", "default", "success"))
			assert.Equal(t, failedCreationWant, after.count("sandbox_create_total", "default", "failure"))
			assert.Equal(t, before.counters["sandbox_claim_total"], after.counters["sandbox_claim_total"], "Clone does not increase instance claims")

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Equal(t, tt.expectedErrorCode, errors.GetErrCode(err))
				assert.Contains(t, err.Error(), tt.expectError)
				assert.Nil(t, sbx)
				for _, instance := range createdInstances {
					lock := instance.Annotations[agentsv1alpha1.AnnotationLock]
					_, parseErr := uuid.Parse(lock)
					assert.NoError(t, parseErr)
				}
				if tt.errorCheck != nil {
					tt.errorCheck(t, client)
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, sbx)
				persisted := readSandboxForView(t, client, sbx)
				assert.Equal(t, user, persisted.Annotations[agentsv1alpha1.AnnotationOwner])
				assert.Equal(t, checkpointID, persisted.Labels[agentsv1alpha1.LabelSandboxTemplate])
				assert.Equal(t, "true", persisted.Labels[agentsv1alpha1.LabelSandboxIsClaimed])
				if tt.postCheck != nil {
					tt.postCheck(t, manager, sbx, persisted)
				}
			}
		})
	}
}

type failingSandboxList struct {
	infra.Infrastructure
	err error
}

func (f failingSandboxList) SelectSandboxes(context.Context, infra.SelectSandboxesOptions) ([]infra.Sandbox, error) {
	return nil, f.err
}

func TestSandboxManager_ListErrorDisclosure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cause       error
		wantCode    errors.ErrorCode
		wantDetails bool
	}{
		{name: "read failed", cause: context.DeadlineExceeded, wantCode: errors.ErrorNotFound, wantDetails: true},
		{name: "identity conflict", cause: fmt.Errorf("internal candidate: %w", infra.ErrSandboxIDAmbiguous), wantCode: errors.ErrorInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := SandboxManager{infra: failingSandboxList{err: tc.cause}}
			_, _, err := m.ListSandboxes(t.Context(), ListSandboxesOptions{})
			require.ErrorIs(t, err, tc.cause)
			assert.Equal(t, tc.wantCode, errors.GetErrCode(err))
			assert.Equal(t, tc.wantDetails, strings.Contains(err.Error(), tc.cause.Error()))
		})
	}
}

type observedSandboxList struct {
	infra.Infrastructure
	described *[]string
}

func (l observedSandboxList) SelectSandboxes(ctx context.Context, opts infra.SelectSandboxesOptions) ([]infra.Sandbox, error) {
	items, err := l.Infrastructure.SelectSandboxes(ctx, opts)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		items[i] = sandboxListObservation{Sandbox: item, described: l.described}
	}
	return items, nil
}

type sandboxListObservation struct {
	infra.Sandbox
	described *[]string
}

func (s sandboxListObservation) Describe() infra.SandboxInfo {
	*s.described = append(*s.described, s.GetName())
	return s.Sandbox.Describe()
}

func (sandboxListObservation) Credentials() infra.SandboxCredentials {
	panic("listing must not read sandbox credentials")
}

func TestSandboxManager_ListSandboxes(t *testing.T) {
	testutils.InitLogOutput()
	manager, client := setupTestManager(t)

	const firstKey = "2026-01-01T00:00:00Z"
	const laterKey = "2026-01-02T00:00:00Z"
	for name, key := range map[string]string{"aaa-sandbox": laterKey, "bbb-sandbox": firstKey, "ccc-sandbox": firstKey, "no-key": ""} {
		sbx := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner:     testUser,
					agentsv1alpha1.AnnotationClaimTime: key,
				},
				Labels: map[string]string{
					agentsv1alpha1.LabelSandboxIsClaimed: "true",
				},
				CreationTimestamp: metav1.Now(),
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
					},
				},
				PodInfo: agentsv1alpha1.PodInfo{
					PodIP: "10.0.0.1",
				},
			},
		}
		CreateSandboxWithStatus(t, client, sbx)
	}

	var described []string
	manager.infra = observedSandboxList{Infrastructure: manager.infra, described: &described}
	scope := infra.SelectSandboxesOptions{User: testUser}
	t.Run("unlimited with fixed ordering", func(t *testing.T) {
		page, nextToken, err := manager.ListSandboxes(t.Context(), ListSandboxesOptions{Scope: scope})
		require.NoError(t, err)
		require.Empty(t, nextToken)
		require.Len(t, page, 3)
		assert.Equal(t, []string{"bbb-sandbox", "ccc-sandbox", "aaa-sandbox"}, described)
	})

	t.Run("stable cursor projects only the current page", func(t *testing.T) {
		described = nil
		page, nextToken, err := manager.ListSandboxes(t.Context(), ListSandboxesOptions{Scope: scope, Limit: 1})

		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.Equal(t, "bbb-sandbox", page[0].Name)
		assert.Equal(t, []string{"bbb-sandbox"}, described)
		require.True(t, pagination.ValidStableToken(nextToken))
		described = nil
		page, nextToken, err = manager.ListSandboxes(t.Context(), ListSandboxesOptions{Scope: scope, Limit: 2, NextToken: nextToken})

		require.NoError(t, err)
		require.Len(t, page, 2)
		assert.Equal(t, "ccc-sandbox", page[0].Name)
		assert.Equal(t, "aaa-sandbox", page[1].Name)
		assert.Empty(t, nextToken)
		assert.Equal(t, []string{"ccc-sandbox", "aaa-sandbox"}, described)
	})

	t.Run("legacy timestamp cursor skips all entries at that time", func(t *testing.T) {
		described = nil
		page, nextToken, err := manager.ListSandboxes(t.Context(), ListSandboxesOptions{Scope: scope, Limit: 2, NextToken: firstKey})
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.Equal(t, "aaa-sandbox", page[0].Name)
		assert.Empty(t, nextToken)
		assert.Equal(t, []string{"aaa-sandbox"}, described)
	})
}

func TestSandboxManager_DeleteSandbox(t *testing.T) {
	testutils.InitLogOutput()
	manager, client := setupTestManager(t)

	tests := []struct {
		name          string
		initSandbox   func(sbx *agentsv1alpha1.Sandbox)
		mockDeleteErr error
		expectError   bool
	}{
		{
			name: "delete running sandbox successfully",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxRunning
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Status.PodInfo.PodIP = "10.0.0.1"
			},
			mockDeleteErr: nil,
			expectError:   false,
		},
		{
			name: "delete paused sandbox successfully",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxPaused
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Spec.Paused = true
				sbx.Status.PodInfo.PodIP = "10.0.0.2"
			},
			mockDeleteErr: nil,
			expectError:   false,
		},
		{
			name: "delete sandbox with kill error",
			initSandbox: func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Status.Phase = agentsv1alpha1.SandboxRunning
				sbx.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
					},
				}
				sbx.Status.PodInfo.PodIP = "10.0.0.3"
			},
			mockDeleteErr: fmt.Errorf("mock delete error"),
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("test-sandbox-delete-%s", tt.name),
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationOwner: testUser,
					},
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxIsClaimed: "true",
					},
					CreationTimestamp: metav1.Now(),
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
					PodInfo: agentsv1alpha1.PodInfo{
						PodIP: "10.0.0.1",
					},
				},
			}
			tt.initSandbox(sandbox)

			CreateSandboxWithStatus(t, client, sandbox)

			if tt.mockDeleteErr != nil {
				backend := manager.infra.(*sandboxcr.Infra)
				backend.Cache = cachetest.InterceptClient(backend.Cache, interceptor.Funcs{
					Delete: func(context.Context, ctrlclient.WithWatch, ctrlclient.Object, ...ctrlclient.DeleteOption) error {
						return tt.mockDeleteErr
					},
				})
			}

			// Get sandbox
			sbx, err := manager.GetSandbox(t.Context(), testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
				SandboxID: sandboxid.Resolve(sandbox),
			})
			if err != nil {
				t.Fatalf("Failed to get sandbox: %v", err)
			}

			// Set initial route
			initialRoute, err := sbx.handle.GetRoute(t.Context())
			require.NoError(t, err)
			manager.proxy.SetRoute(initialRoute)

			// Delete sandbox
			result := "success"
			if tt.expectError {
				result = "failure"
			}
			// This manager is built without --enable-deprecated-response-metrics, so
			// the legacy *_responses alias must stay untouched.
			deprecatedEnabled := deprecatedResponseMetricsEnabled.Load()
			deprecatedResponseMetricsEnabled.Store(false)
			t.Cleanup(func() { deprecatedResponseMetricsEnabled.Store(deprecatedEnabled) })
			totalBefore := testutil.ToFloat64(sandboxDeleteTotal.WithLabelValues(sandbox.Namespace, result))
			responsesBefore := testutil.ToFloat64(sandboxDeleteResponses.WithLabelValues(sandbox.Namespace, result))
			err = manager.DeleteSandbox(t.Context(), DeleteSandboxOptions{Sandbox: sbx, User: testUser})
			assert.Equal(t, totalBefore+1, testutil.ToFloat64(sandboxDeleteTotal.WithLabelValues(sandbox.Namespace, result)))
			assert.Equal(t, responsesBefore, testutil.ToFloat64(sandboxDeleteResponses.WithLabelValues(sandbox.Namespace, result)))

			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.mockDeleteErr.Error())
			} else {
				assert.NoError(t, err)
				// After successful deletion, verify sandbox is not found
				// Use a short timeout context to avoid long retry in GetSandbox
				ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
				defer cancel()
				_, getErr := manager.GetSandbox(ctx, testUser, []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
					SandboxID: sandboxid.Resolve(sandbox),
				})
				assert.Error(t, getErr, "sandbox should not be found after deletion")
			}
		})
	}
}

func TestSandboxManager_ListCheckpoints(t *testing.T) {
	testutils.InitLogOutput()

	tests := []struct {
		name                  string
		user                  string
		setupCheckpoints      func(client ctrlclient.Client)
		paginator             *pagination.Paginator[infra.CheckpointInfo]
		expectError           bool
		expectedErrorCode     errors.ErrorCode
		expectedCheckpointIDs []string
		expectedNextToken     string
		expectedCount         int
	}{
		{
			name: "list checkpoints without paginator",
			user: "user1",
			setupCheckpoints: func(client ctrlclient.Client) {
				createCheckpointForTest(t, client, "cp-1", "user1", "sandbox-1", "checkpoint-id-1", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-2", "user1", "sandbox-2", "checkpoint-id-2", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-3", "user1", "sandbox-3", "checkpoint-id-3", agentsv1alpha1.CheckpointSucceeded)
			},
			paginator:             nil,
			expectError:           false,
			expectedCheckpointIDs: []string{"checkpoint-id-1", "checkpoint-id-2", "checkpoint-id-3"},
			expectedNextToken:     "",
			expectedCount:         3,
		},
		{
			name: "list checkpoints with paginator",
			user: "user1",
			setupCheckpoints: func(client ctrlclient.Client) {
				createCheckpointForTest(t, client, "cp-a", "user1", "sandbox-a", "checkpoint-id-a", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-b", "user1", "sandbox-b", "checkpoint-id-b", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-c", "user1", "sandbox-c", "checkpoint-id-c", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-d", "user1", "sandbox-d", "checkpoint-id-d", agentsv1alpha1.CheckpointSucceeded)
			},
			paginator: &pagination.Paginator[infra.CheckpointInfo]{
				Limit: 2,
				GetKey: func(cp infra.CheckpointInfo) string {
					return cp.Name
				},
				Filter: func(cp infra.CheckpointInfo) bool {
					return true
				},
			},
			expectError:           false,
			expectedCheckpointIDs: []string{"checkpoint-id-a", "checkpoint-id-b"},
			expectedNextToken:     "cp-b",
			expectedCount:         2,
		},
		{
			name: "list checkpoints with paginator and next token",
			user: "user1",
			setupCheckpoints: func(client ctrlclient.Client) {
				createCheckpointForTest(t, client, "cp-a", "user1", "sandbox-a", "checkpoint-id-a", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-b", "user1", "sandbox-b", "checkpoint-id-b", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-c", "user1", "sandbox-c", "checkpoint-id-c", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-d", "user1", "sandbox-d", "checkpoint-id-d", agentsv1alpha1.CheckpointSucceeded)
			},
			paginator: &pagination.Paginator[infra.CheckpointInfo]{
				Limit:     2,
				NextToken: "cp-b",
				GetKey: func(cp infra.CheckpointInfo) string {
					return cp.Name
				},
				Filter: func(cp infra.CheckpointInfo) bool {
					return true
				},
			},
			expectError:           false,
			expectedCheckpointIDs: []string{"checkpoint-id-c", "checkpoint-id-d"},
			expectedNextToken:     "",
			expectedCount:         2,
		},
		{
			name: "filter checkpoints by user",
			user: "user1",
			setupCheckpoints: func(client ctrlclient.Client) {
				createCheckpointForTest(t, client, "cp-user1", "user1", "sandbox-1", "checkpoint-user1", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-user2", "user2", "sandbox-2", "checkpoint-user2", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-user3", "user3", "sandbox-3", "checkpoint-user3", agentsv1alpha1.CheckpointSucceeded)
			},
			paginator:             nil,
			expectError:           false,
			expectedCheckpointIDs: []string{"checkpoint-user1"},
			expectedNextToken:     "",
			expectedCount:         1,
		},
		{
			name: "only return succeeded checkpoints",
			user: "user1",
			setupCheckpoints: func(client ctrlclient.Client) {
				createCheckpointForTest(t, client, "cp-succeeded", "user1", "sandbox-1", "checkpoint-succeeded", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-pending", "user1", "sandbox-2", "checkpoint-pending", agentsv1alpha1.CheckpointPending)
				createCheckpointForTest(t, client, "cp-failed", "user1", "sandbox-3", "checkpoint-failed", agentsv1alpha1.CheckpointFailed)
				createCheckpointForTest(t, client, "cp-creating", "user1", "sandbox-4", "checkpoint-creating", agentsv1alpha1.CheckpointCreating)
			},
			paginator:             nil,
			expectError:           false,
			expectedCheckpointIDs: []string{"checkpoint-succeeded"},
			expectedNextToken:     "",
			expectedCount:         1,
		},
		{
			name: "return empty list when user has no checkpoints",
			user: "non-existent-user",
			setupCheckpoints: func(client ctrlclient.Client) {
				createCheckpointForTest(t, client, "cp-1", "user1", "sandbox-1", "checkpoint-id-1", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-2", "user2", "sandbox-2", "checkpoint-id-2", agentsv1alpha1.CheckpointSucceeded)
			},
			paginator:             nil,
			expectError:           false,
			expectedCheckpointIDs: []string{},
			expectedNextToken:     "",
			expectedCount:         0,
		},
		{
			name: "paginator with filter",
			user: "user1",
			setupCheckpoints: func(client ctrlclient.Client) {
				createCheckpointForTest(t, client, "cp-a", "user1", "sandbox-a", "checkpoint-a", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-b", "user1", "sandbox-b", "checkpoint-b", agentsv1alpha1.CheckpointSucceeded)
				createCheckpointForTest(t, client, "cp-c", "user1", "sandbox-c", "checkpoint-c", agentsv1alpha1.CheckpointSucceeded)
			},
			paginator: &pagination.Paginator[infra.CheckpointInfo]{
				Limit: 10,
				GetKey: func(cp infra.CheckpointInfo) string {
					return cp.Name
				},
				Filter: func(cp infra.CheckpointInfo) bool {
					// Only return checkpoints with name starting with "cp-a" or "cp-c"
					return cp.Name == "cp-a" || cp.Name == "cp-c"
				},
			},
			expectError:           false,
			expectedCheckpointIDs: []string{"checkpoint-a", "checkpoint-c"},
			expectedNextToken:     "",
			expectedCount:         2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, client := setupTestManager(t)

			// Setup checkpoints for this test case
			tt.setupCheckpoints(client)

			// Call ListCheckpoints
			checkpoints, nextToken, err := manager.ListCheckpoints(t.Context(), infra.SelectSucceededCheckpointsOptions{
				User: tt.user,
			}, tt.paginator)

			if tt.expectError {
				require.Error(t, err)
				assert.Equal(t, tt.expectedErrorCode, errors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				assert.Len(t, checkpoints, tt.expectedCount, "checkpoint count mismatch")
				assert.Equal(t, tt.expectedNextToken, nextToken, "nextToken mismatch")

				// Verify checkpoint IDs
				actualIDs := make([]string, len(checkpoints))
				for i, cp := range checkpoints {
					actualIDs[i] = cp.CheckpointID
				}
				assert.ElementsMatch(t, tt.expectedCheckpointIDs, actualIDs, "checkpoint IDs mismatch")
			}
		})
	}
}

// Helper function to create a checkpoint for testing
func createCheckpointForTest(t *testing.T, client ctrlclient.Client, name, owner, sandboxID, checkpointID string, phase agentsv1alpha1.CheckpointPhase) {
	t.Helper()
	cp := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner:     owner,
				agentsv1alpha1.AnnotationSandboxID: sandboxID,
			},
		},
	}
	err := client.Create(t.Context(), cp)
	require.NoError(t, err)
	cp.Status = agentsv1alpha1.CheckpointStatus{
		Phase:        phase,
		CheckpointId: checkpointID,
	}
	err = client.Status().Update(t.Context(), cp)
	require.NoError(t, err)
}

func TestSandboxManager_DeleteCheckpoint(t *testing.T) {
	testutils.InitLogOutput()
	namespace := "default"

	tests := []struct {
		name                 string
		checkpointID         string
		user                 string // the user requesting deletion
		setup                bool   // whether to create checkpoint + template
		withOwnerRef         bool
		mockDeleteTemplate   error
		mockDeleteCheckpoint error
		expectError          string // empty string means no error expected, non-empty means error should contain this text
	}{
		{
			name:         "delete checkpoint with owner reference successfully",
			checkpointID: "cp-success-ownerref",
			user:         "test-user",
			setup:        true,
			withOwnerRef: true,
			expectError:  "",
		},
		{
			name:         "delete checkpoint without owner reference successfully",
			checkpointID: "cp-success-no-ownerref",
			user:         "test-user",
			setup:        true,
			withOwnerRef: false,
			expectError:  "",
		},
		{
			name:         "checkpoint not found",
			checkpointID: "non-existent-checkpoint",
			user:         "test-user",
			setup:        false,
			expectError:  "not found in cache",
		},
		{
			name:               "delete template fails",
			checkpointID:       "cp-tmpl-fail",
			user:               "test-user",
			setup:              true,
			withOwnerRef:       false,
			mockDeleteTemplate: fmt.Errorf("mock template delete error"),
			expectError:        "mock template delete error",
		},
		{
			name:                 "explicit delete checkpoint fails",
			checkpointID:         "cp-explicit-fail",
			user:                 "test-user",
			setup:                true,
			withOwnerRef:         false,
			mockDeleteCheckpoint: fmt.Errorf("mock checkpoint delete error"),
			expectError:          "mock checkpoint delete error",
		},
		{
			name:         "owner mismatch",
			checkpointID: "cp-owner-mismatch",
			user:         "different-user",
			setup:        true,
			withOwnerRef: true,
			expectError:  "is not owned by user",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, client := setupTestManager(t)

			if tt.setup {
				// Create Checkpoint with owner annotation.
				cp := &agentsv1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tt.checkpointID,
						Namespace: namespace,
						Annotations: map[string]string{
							agentsv1alpha1.AnnotationOwner: "test-user",
						},
					},
				}
				if tt.withOwnerRef {
					cp.UID = types.UID("uid-" + tt.checkpointID)
				}
				err := client.Create(t.Context(), cp)
				require.NoError(t, err)

				// Update status with checkpointId.
				cp.Status.CheckpointId = tt.checkpointID
				err = client.Status().Update(t.Context(), cp)
				require.NoError(t, err)

				// Create SandboxTemplate
				tmpl := &agentsv1alpha1.SandboxTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tt.checkpointID,
						Namespace: namespace,
					},
					Spec: agentsv1alpha1.SandboxTemplateSpec{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "main", Image: "test"},
								},
							},
						},
					},
				}
				if tt.withOwnerRef {
					tmpl.OwnerReferences = []metav1.OwnerReference{
						{
							APIVersion:         agentsv1alpha1.CheckpointControllerKind.GroupVersion().String(),
							Kind:               agentsv1alpha1.CheckpointControllerKind.Kind,
							Name:               cp.Name,
							UID:                cp.UID,
							Controller:         ptr.To(true),
							BlockOwnerDeletion: ptr.To(true),
						},
					}
				}
				err = client.Create(t.Context(), tmpl)
				require.NoError(t, err)

				// Wait for informer sync
				require.Eventually(t, func() bool {
					ok, err := manager.HasCheckpoint(t.Context(), infra.HasCheckpointOptions{
						CheckpointID: tt.checkpointID,
					})
					assert.NoError(t, err)
					return ok
				}, time.Second, 10*time.Millisecond)

				// Cleanup
				t.Cleanup(func() {
					_ = client.Delete(t.Context(), tmpl)
					_ = client.Delete(t.Context(), cp)
				})
			}

			// Set up decorator mocks
			if tt.mockDeleteTemplate != nil {
				orig := sandboxcr.DefaultDeleteSandboxTemplate
				sandboxcr.DefaultDeleteSandboxTemplate = func(ctx context.Context, c ctrlclient.Client, namespace, name string) error {
					return tt.mockDeleteTemplate
				}
				t.Cleanup(func() { sandboxcr.DefaultDeleteSandboxTemplate = orig })
			}
			if tt.mockDeleteCheckpoint != nil {
				orig := sandboxcr.DefaultDeleteCheckpointCR
				sandboxcr.DefaultDeleteCheckpointCR = func(ctx context.Context, c ctrlclient.Client, namespace, name string) error {
					return tt.mockDeleteCheckpoint
				}
				t.Cleanup(func() { sandboxcr.DefaultDeleteCheckpointCR = orig })
			}

			synctest.Test(t, func(t *testing.T) {
				err := manager.DeleteCheckpoint(t.Context(), tt.user, infra.DeleteCheckpointOptions{
					CheckpointID: tt.checkpointID,
				})

				if tt.expectError != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tt.expectError)
				} else {
					require.NoError(t, err)
				}
			})
		})
	}
}

func TestSandboxManager_deleteRouteAndSync(t *testing.T) {
	testutils.InitLogOutput()

	tests := []struct {
		name            string
		setRouteInProxy bool
	}{
		{
			name:            "route deleted from proxy after deleteRouteAndSync",
			setRouteInProxy: true,
		},
		{
			name:            "deleteRouteAndSync does not panic when route does not exist",
			setRouteInProxy: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, client := setupTestManager(t)

			sandbox := getSandboxForApiTest(tt.name)
			sandbox.Status.Phase = agentsv1alpha1.SandboxRunning
			sandbox.Status.Conditions = []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			}
			sandbox.Status.PodInfo.PodIP = "10.0.0.99"
			CreateSandboxWithStatus(t, client, sandbox)

			sbx, err := manager.GetSandbox(t.Context(), testUser, nil, infra.GetSandboxOptions{
				SandboxID: sandboxid.Resolve(sandbox),
			})
			require.NoError(t, err)

			if tt.setRouteInProxy {
				initialRoute, err := sbx.handle.GetRoute(t.Context())
				require.NoError(t, err)
				manager.proxy.SetRoute(initialRoute)
				_, ok := manager.proxy.LoadRoute(sbx.GetSandboxID())
				require.True(t, ok, "route should exist before deleteRouteAndSync")
			}

			deletion, err := sbx.handle.Kill(t.Context())
			require.NoError(t, err)
			require.NotNil(t, deletion)
			manager.deleteRouteAndSync(t.Context(), *deletion)

			_, ok := manager.proxy.LoadRoute(sbx.GetSandboxID())
			assert.False(t, ok, "route should not exist after deleteRouteAndSync")
		})
	}
}

type namespaceLookupInfra struct {
	infra.Infrastructure
	name string
}

func (i *namespaceLookupInfra) NamespaceExists(_ context.Context, name string) (bool, error) {
	i.name = name
	return true, nil
}

func TestNamespaceExistsUsesNamedInfra(t *testing.T) {
	backend := &namespaceLookupInfra{}
	manager := &SandboxManager{infra: backend, infraID: "another-infra"}

	exists, err := manager.NamespaceExists(t.Context(), infraid.OpenKruise, "shared-team")
	require.Error(t, err)
	assert.False(t, exists)
	assert.Empty(t, backend.name)

	exists, err = manager.NamespaceExists(t.Context(), "another-infra", "shared-team")
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, "shared-team", backend.name)
}

// fakeManagerQuota is a minimal QuotaEnforcer for tests.
type fakeManagerQuota struct {
	lastAcquire quota.AcquireRequest
	lastRelease quota.ReleaseRequest
	acquireErr  error
	releaseErr  error
}

func (f *fakeManagerQuota) Acquire(_ context.Context, req quota.AcquireRequest) error {
	f.lastAcquire = req
	return f.acquireErr
}

func (f *fakeManagerQuota) Release(_ context.Context, req quota.ReleaseRequest) error {
	f.lastRelease = req
	return f.releaseErr
}

func (f *fakeManagerQuota) Cleanup(_ context.Context, _ string) error {
	return nil
}

func TestSandboxManagerQuotaAdmission(t *testing.T) {
	limitedSpec := &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{Dimension: quotaspec.DimSandboxCount, Scope: quotaspec.ScopeRunning, Limit: 1}}}
	tests := []struct {
		name        string
		withoutMgr  bool
		spec        *quotaspec.QuotaSpec
		expectAdmit bool
	}{
		{name: "admission wires acquire and release", spec: limitedSpec, expectAdmit: true},
		{name: "nil spec yields no admission"},
		{name: "unlimited spec yields no admission", spec: &quotaspec.QuotaSpec{}},
		{name: "missing enforcer yields no admission", withoutMgr: true, spec: limitedSpec},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			quotaMgr := &fakeManagerQuota{}
			manager, _ := setupTestManager(t)
			if !tt.withoutMgr {
				manager.quota = quotaMgr
			}

			admission := manager.quotaAdmission("user-1", tt.spec)
			if !tt.expectAdmit {
				assert.Nil(t, admission)
				return
			}
			require.NotNil(t, admission)

			// The admission's Acquire should call quota.Acquire with the correct user.
			require.NoError(t, admission.Acquire(t.Context(), "lock-1", nil))
			assert.Equal(t, "user-1", quotaMgr.lastAcquire.User)
			assert.Equal(t, "lock-1", quotaMgr.lastAcquire.LockString)
			assert.Equal(t, []quotaspec.QuotaScope{quotaspec.ScopeRunning}, quotaMgr.lastAcquire.Scopes)

			// The admission's Release should call quota.Release with the correct user.
			require.NoError(t, admission.Release(t.Context(), "lock-1"))
			assert.Equal(t, "user-1", quotaMgr.lastRelease.User)
			assert.Equal(t, "lock-1", quotaMgr.lastRelease.LockString)
		})
	}
}

func TestSandboxManagerReleaseQuotaAfterDelete(t *testing.T) {
	quotaMgr := &fakeManagerQuota{}
	manager, client := setupTestManager(t)
	manager.quota = quotaMgr

	sandbox := getSandboxForApiTest("quota-release-test")
	sandbox.Annotations[agentsv1alpha1.AnnotationOwner] = testUser
	sandbox.Annotations[agentsv1alpha1.AnnotationLock] = "lock-123"
	sandbox.Status.Phase = agentsv1alpha1.SandboxRunning
	sandbox.Status.Conditions = []metav1.Condition{
		{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
	}
	sandbox.Status.PodInfo.PodIP = "10.0.0.1"
	CreateSandboxWithStatus(t, client, sandbox)

	sbx, err := manager.GetSandbox(t.Context(), testUser, nil, infra.GetSandboxOptions{
		SandboxID: sandboxid.Resolve(sandbox),
	})
	require.NoError(t, err)

	initialRoute, err := sbx.handle.GetRoute(t.Context())
	require.NoError(t, err)
	manager.proxy.SetRoute(initialRoute)

	quotaSpec := &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{Dimension: quotaspec.DimSandboxCount, Scope: quotaspec.ScopeRunning, Limit: 5}}}
	err = manager.DeleteSandbox(t.Context(), DeleteSandboxOptions{
		Sandbox: sbx,
		User:    testUser,
		Quota:   quotaSpec,
	})
	require.NoError(t, err)
	assert.Equal(t, testUser, quotaMgr.lastRelease.User)
	assert.Equal(t, "lock-123", quotaMgr.lastRelease.LockString)
}

func TestSandboxManagerReleaseQuotaAfterDeleteGuards(t *testing.T) {
	limitedSpec := &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{Dimension: quotaspec.DimSandboxCount, Scope: quotaspec.ScopeRunning, Limit: 5}}}
	tests := []struct {
		name          string
		owner         string
		lockString    string
		releaseErr    error
		expectRelease bool
	}{
		{name: "owner mismatch skips release", owner: "someone-else", lockString: "lock-1"},
		{name: "missing lock string skips release", owner: testUser},
		{name: "release error is logged and swallowed", owner: testUser, lockString: "lock-1", releaseErr: assert.AnError, expectRelease: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			quotaMgr := &fakeManagerQuota{releaseErr: tt.releaseErr}
			manager := &SandboxManager{quota: quotaMgr}
			sandbox := getSandboxForApiTest("release-guard", func(sbx *agentsv1alpha1.Sandbox) {
				sbx.Annotations[agentsv1alpha1.AnnotationOwner] = tt.owner
				if tt.lockString != "" {
					sbx.Annotations[agentsv1alpha1.AnnotationLock] = tt.lockString
				}
			})

			manager.releaseQuotaAfterDelete(t.Context(), sandboxcr.AsSandbox(sandbox, nil), testUser, limitedSpec)

			if tt.expectRelease {
				assert.Equal(t, testUser, quotaMgr.lastRelease.User)
				assert.Equal(t, tt.lockString, quotaMgr.lastRelease.LockString)
			} else {
				assert.Empty(t, quotaMgr.lastRelease.User)
			}
		})
	}
}

type deleteTestCache struct {
	infracache.Provider
	client ctrlclient.Client
}

func (c deleteTestCache) GetClient() ctrlclient.Client { return c.client }

type deletionOnlySandbox struct{ infra.Sandbox }

func (deletionOnlySandbox) GetRoute(context.Context) (sandboxroute.Route, error) {
	panic("deleting a sandbox must not read its live route")
}

func TestSandboxManagerDeleteSandbox(t *testing.T) {
	tests := []struct {
		name         string
		rejectDelete bool
		newerRoute   bool
	}{
		{name: "deletes with UID precondition and fences the route"},
		{name: "rejected delete retains quota and route", rejectDelete: true},
		{name: "stale deletion cannot remove a newer route", newerRoute: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, fc := setupTestManager(t)
			occupancy := &fakeManagerQuota{}
			manager.quota = occupancy
			box := getSandboxForApiTest(tt.name, func(s *agentsv1alpha1.Sandbox) {
				s.Annotations[agentsv1alpha1.AnnotationLock] = "original-lock"
			})
			CreateSandboxWithStatus(t, fc, box)
			deleteCalls := 0
			wrapped := interceptor.NewClient(fc.(ctrlclient.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
					conditions := (&ctrlclient.DeleteOptions{}).ApplyOptions(opts).Preconditions
					require.NotNil(t, conditions)
					require.Equal(t, &box.UID, conditions.UID)
					require.Nil(t, conditions.ResourceVersion)
					require.Empty(t, occupancy.lastRelease, "quota remains held until the delete is accepted")
					deleteCalls++
					if tt.rejectDelete {
						return apierrors.NewConflict(agentsv1alpha1.Resource("sandboxes"), obj.GetName(), fmt.Errorf("UID mismatch"))
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			sbx := sandboxcr.AsSandbox(box, deleteTestCache{Provider: manager.infra.(*sandboxcr.Infra).Cache, client: wrapped})
			route, err := sbx.GetRoute(t.Context())
			require.NoError(t, err)
			if tt.newerRoute {
				route.ResourceVersion = "999999"
			}
			manager.proxy.SetRoute(route)
			limited := &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{
				{Dimension: quotaspec.DimSandboxCount, Scope: quotaspec.ScopeRunning, Limit: 1},
			}}
			err = manager.DeleteSandbox(t.Context(), DeleteSandboxOptions{Sandbox: manager.newSandboxView(deletionOnlySandbox{sbx}), User: testUser, Quota: limited})
			require.Equal(t, 1, deleteCalls)
			_, present := manager.proxy.LoadRoute(route.ID)
			if tt.rejectDelete {
				require.True(t, apierrors.IsConflict(err))
				require.Empty(t, occupancy.lastRelease)
				require.True(t, present)
				return
			}
			require.NoError(t, err)
			require.Equal(t, quota.ReleaseRequest{User: testUser, LockString: "original-lock"}, occupancy.lastRelease)
			if tt.newerRoute {
				require.True(t, present, "the informer will withdraw the newer route")
				return
			}
			require.False(t, present)
			manager.proxy.SetRoute(route)
			_, present = manager.proxy.LoadRoute(route.ID)
			require.False(t, present, "the last observation must not restore the deleted route")
		})
	}
}

func TestSandboxManagerDeleteSandboxInjectsTraceContext(t *testing.T) {
	manager, fc := setupTestManager(t)
	box := getSandboxForApiTest("traced-delete")
	CreateSandboxWithStatus(t, fc, box)
	patched := false
	wrapped := interceptor.NewClient(fc.(ctrlclient.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
			data, err := patch.Data(obj)
			require.NoError(t, err)
			require.Contains(t, string(data), `"resourceVersion":"`+box.ResourceVersion+`"`,
				"trace injection must patch against the observed resourceVersion")
			patched = true
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	sbx := sandboxcr.AsSandbox(box, deleteTestCache{Provider: manager.infra.(*sandboxcr.Infra).Cache, client: wrapped})
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2},
	}))
	require.NoError(t, manager.DeleteSandbox(ctx, DeleteSandboxOptions{Sandbox: manager.newSandboxView(sbx), User: testUser}))
	require.True(t, patched)
	require.True(t, apierrors.IsNotFound(fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(box), &agentsv1alpha1.Sandbox{})))
}

// staticPeers is a fixed-membership peers stub for peer-sync failure tests.
type staticPeers struct {
	members     []peers.Peer
	events      *[]string
	bindAddress string
	bindPort    int
	startErr    error
}

func (s *staticPeers) Start(_ context.Context, bindAddress string, bindPort int) error {
	s.bindAddress = bindAddress
	s.bindPort = bindPort
	if s.events != nil {
		*s.events = append(*s.events, "peers")
	}
	if s.startErr != nil {
		conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(refresh.DefaultPort)))
		if err != nil {
			return fmt.Errorf("peer route listener must serve before peers start: %w", err)
		}
		_ = conn.Close()
	}
	return s.startErr
}
func (s *staticPeers) Stop(context.Context) error  { return nil }
func (s *staticPeers) GetPeers() []peers.Peer      { return s.members }
func (s *staticPeers) GetAllMembers() []peers.Peer { return s.members }
func (s *staticPeers) LocalAddr() net.IP           { return nil }
func (s *staticPeers) LocalPort() int              { return 0 }

type routeAfterPauseResumeSandbox struct {
	infra.Sandbox
	route          sandboxroute.Route
	routeErr       error
	getRouteCtx    context.Context
	getRouteCtxErr error
	cancelRequest  context.CancelFunc
}

func (s *routeAfterPauseResumeSandbox) Pause(context.Context, infra.PauseOptions) error {
	if s.cancelRequest != nil {
		s.cancelRequest()
	}
	return nil
}

func (s *routeAfterPauseResumeSandbox) Resume(context.Context, infra.ResumeOptions) error {
	if s.cancelRequest != nil {
		s.cancelRequest()
	}
	return nil
}

func (s *routeAfterPauseResumeSandbox) GetRoute(ctx context.Context) (sandboxroute.Route, error) {
	s.getRouteCtx = ctx
	s.getRouteCtxErr = ctx.Err()
	if s.getRouteCtxErr != nil {
		return sandboxroute.Route{}, s.getRouteCtxErr
	}
	if s.routeErr != nil {
		return sandboxroute.Route{}, s.routeErr
	}
	return s.route, nil
}

func TestSandboxManagerPauseResumeRouteConfirmation(t *testing.T) {
	type contextKey struct{}
	const contextValue = "route-confirmation"
	tests := []struct {
		name          string
		operate       func(*SandboxManager, context.Context, infra.Sandbox) error
		routeErr      error
		wantPublished bool
	}{
		{
			name: "resume confirms route after request cancellation",
			operate: func(manager *SandboxManager, ctx context.Context, sbx infra.Sandbox) error {
				_, err := manager.ResumeSandbox(ctx, manager.newSandboxView(sbx), infra.ResumeOptions{})
				return err
			},
			wantPublished: true,
		},
		{
			name: "pause confirms route after request cancellation",
			operate: func(manager *SandboxManager, ctx context.Context, sbx infra.Sandbox) error {
				return manager.PauseSandbox(ctx, manager.newSandboxView(sbx), infra.PauseOptions{})
			},
			wantPublished: true,
		},
		{
			name: "cancelled request does not bypass failed route confirmation",
			operate: func(manager *SandboxManager, ctx context.Context, sbx infra.Sandbox) error {
				_, err := manager.ResumeSandbox(ctx, manager.newSandboxView(sbx), infra.ResumeOptions{})
				return err
			},
			routeErr: assert.AnError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, _ := setupTestManager(t)
			box := getSandboxForApiTest("pause-resume-route-confirmation", func(s *agentsv1alpha1.Sandbox) {
				s.UID = "uid-route-confirmation"
				s.ResourceVersion = "10"
			})
			route, err := crroute.FromSandbox(box)
			require.NoError(t, err)
			requestCtx, cancel := context.WithCancel(context.WithValue(t.Context(), contextKey{}, contextValue))
			defer cancel()
			sbx := &routeAfterPauseResumeSandbox{
				Sandbox:       sandboxcr.AsSandbox(box, nil),
				route:         route,
				routeErr:      tt.routeErr,
				cancelRequest: cancel,
			}

			start := time.Now()
			require.NoError(t, tt.operate(manager, requestCtx, sbx))
			require.ErrorIs(t, requestCtx.Err(), context.Canceled)
			require.NotNil(t, sbx.getRouteCtx)
			require.NoError(t, sbx.getRouteCtxErr)
			assert.Equal(t, contextValue, sbx.getRouteCtx.Value(contextKey{}))
			deadline, ok := sbx.getRouteCtx.Deadline()
			require.True(t, ok, "route confirmation must use a bounded context")
			assert.WithinDuration(t, start.Add(pauseResumeRouteConfirmationTimeout), deadline, 2*time.Second)

			got, present := manager.proxy.LoadRoute(route.ID)
			if !tt.wantPublished {
				assert.False(t, present, "failed route confirmation must not publish a route")
				return
			}
			require.True(t, present)
			assert.Equal(t, route.ResourceVersion, got.ResourceVersion)
		})
	}
}

func TestSandboxManagerSyncRouteErrors(t *testing.T) {
	t.Run("failed route lookup stops publication without failing a completed resume", func(t *testing.T) {
		manager, _ := setupTestManager(t)
		sbx := sandboxcr.AsSandbox(getSandboxForApiTest("resume-route-unavailable"), nil)
		_, err := manager.ResumeSandbox(t.Context(), manager.newSandboxView(&routeAfterPauseResumeSandbox{
			Sandbox:  sbx,
			routeErr: assert.AnError,
		}), infra.ResumeOptions{})
		require.NoError(t, err)
		_, present := manager.proxy.LoadRoute(sbx.GetSandboxID())
		require.False(t, present)
	})

	t.Run("projection error is returned", func(t *testing.T) {
		manager, _ := setupTestManager(t)
		recorder := recordManagerSpans(t)
		invalid := getSandboxForApiTest("sync-invalid")

		err := manager.syncRoute(t.Context(), sandboxcr.AsSandbox(invalid, nil))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "UID must not be empty")
		spans := recorder.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, tracing.SpanProxySyncRoute, spans[0].Name())
		assert.Equal(t, codes.Error, spans[0].Status().Code)
		assert.Equal(t, err.Error(), spans[0].Status().Description)
	})

	t.Run("peer sync failure is returned after the local route is set", func(t *testing.T) {
		manager, _ := setupTestManager(t)
		// The invalid peer address fails request construction without touching the network.
		manager.proxy.SetPeersManager(&staticPeers{members: []peers.Peer{{IP: "bad host", Name: "node-1"}}})
		sandbox := getSandboxForApiTest("sync-peer", func(sbx *agentsv1alpha1.Sandbox) {
			sbx.UID = "uid-sync-peer"
			sbx.ResourceVersion = "1"
		})
		sbx := sandboxcr.AsSandbox(sandbox, nil)

		err := manager.syncRoute(t.Context(), sbx)

		require.Error(t, err)
		_, present := manager.proxy.LoadRoute(sandboxid.Resolve(sandbox))
		assert.True(t, present, "the local route must be set before the peer sync fails")
	})
}

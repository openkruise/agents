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

package sandboxclaim

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/controller/sandboxclaim/core"
	"github.com/openkruise/agents/pkg/utils/testutils"
)

func TestReconciler_Reconcile_BasicFlow(t *testing.T) {
	completedAt := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	completedStatus := agentsv1alpha1.SandboxClaimStatus{
		ObservedGeneration: 1,
		Phase:              agentsv1alpha1.SandboxClaimPhaseCompleted,
		Message:            "Successfully claimed 1/1 sandboxes",
		ClaimedReplicas:    1,
		CompletionTime:     &completedAt,
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxClaimConditionCompleted),
				Status:             metav1.ConditionTrue,
				Reason:             "AllReplicasClaimed",
				Message:            "Successfully claimed all 1 sandboxes",
				LastTransitionTime: completedAt,
			},
		},
	}

	tests := []struct {
		name                string
		claim               *agentsv1alpha1.SandboxClaim
		sandboxSet          *agentsv1alpha1.SandboxSet
		existingSandboxes   []*agentsv1alpha1.Sandbox
		expectedPhase       agentsv1alpha1.SandboxClaimPhase
		wantCompletedReason string
		wantCompletionTime  *metav1.Time
		wantDeleted         bool
		wantErr             bool
		wantRequeue         bool
	}{
		{
			name: "claim not found",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nonexistent-claim",
					Namespace: "default",
				},
			},
			expectedPhase: "",
			wantErr:       false,
			wantRequeue:   false,
		},
		{
			name: "sandboxset not found",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-claim",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "nonexistent-sandboxset",
				},
			},
			sandboxSet:          nil, // SandboxSet doesn't exist
			expectedPhase:       agentsv1alpha1.SandboxClaimPhaseCompleted,
			wantCompletedReason: "SandboxSetNotFound",
			wantErr:             false,
			wantRequeue:         false,
		},
		{
			name: "completed claim keeps status when sandboxset not found",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "completed-claim",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:      "deleted-sandboxset",
					TTLAfterCompleted: &metav1.Duration{Duration: -time.Second},
				},
				Status: *completedStatus.DeepCopy(),
			},
			sandboxSet:          nil, // SandboxSet was deleted after the claim completed
			expectedPhase:       agentsv1alpha1.SandboxClaimPhaseCompleted,
			wantCompletedReason: "AllReplicasClaimed",
			wantCompletionTime:  &completedAt,
			wantErr:             false,
			wantRequeue:         false,
		},
		{
			name: "completed claim requeues for ttl when sandboxset not found",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "completed-claim-ttl-pending",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:      "deleted-sandboxset",
					TTLAfterCompleted: &metav1.Duration{Duration: 24 * time.Hour},
				},
				Status: *completedStatus.DeepCopy(),
			},
			sandboxSet:          nil,
			expectedPhase:       agentsv1alpha1.SandboxClaimPhaseCompleted,
			wantCompletedReason: "AllReplicasClaimed",
			wantCompletionTime:  &completedAt,
			wantErr:             false,
			wantRequeue:         true,
		},
		{
			name: "completed claim is deleted after ttl when sandboxset not found",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "completed-claim-ttl-expired",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:      "deleted-sandboxset",
					TTLAfterCompleted: &metav1.Duration{Duration: time.Minute},
				},
				Status: *completedStatus.DeepCopy(),
			},
			sandboxSet:  nil,
			wantDeleted: true,
			wantErr:     false,
			wantRequeue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = agentsv1alpha1.AddToScheme(scheme)

			objects := []client.Object{}
			if tt.name != "claim not found" {
				objects = append(objects, tt.claim)
			}
			if tt.sandboxSet != nil {
				objects = append(objects, tt.sandboxSet)
			}
			for _, sb := range tt.existingSandboxes {
				objects = append(objects, sb)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(&agentsv1alpha1.SandboxClaim{}).
				Build()

			fakeRecorder := record.NewFakeRecorder(100)

			reconciler := &Reconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				controls: core.NewClaimControl(fakeClient, fakeRecorder, nil, nil),
				recorder: fakeRecorder,
			}

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      tt.claim.Name,
					Namespace: tt.claim.Namespace,
				},
			}

			result, err := reconciler.Reconcile(context.Background(), req)

			if (err != nil) != tt.wantErr {
				t.Errorf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantRequeue != (result.RequeueAfter > 0 || result.Requeue) {
				t.Errorf("Reconcile() requeue = %v, wantRequeue %v", result, tt.wantRequeue)
			}

			if tt.wantDeleted {
				err := fakeClient.Get(context.Background(),
					types.NamespacedName{Name: tt.claim.Name, Namespace: tt.claim.Namespace},
					&agentsv1alpha1.SandboxClaim{})
				if !apierrors.IsNotFound(err) {
					t.Errorf("Reconcile() expected claim to be deleted, got err = %v", err)
				}
			}

			// Verify the claim status if it exists
			if tt.expectedPhase != "" && tt.name != "claim not found" {
				updatedClaim := &agentsv1alpha1.SandboxClaim{}
				err := fakeClient.Get(context.Background(),
					types.NamespacedName{Name: tt.claim.Name, Namespace: tt.claim.Namespace},
					updatedClaim)

				if err != nil {
					t.Fatalf("Failed to get updated claim: %v", err)
				}

				if updatedClaim.Status.Phase != tt.expectedPhase {
					t.Errorf("Reconcile() phase = %v, want %v", updatedClaim.Status.Phase, tt.expectedPhase)
				}

				if tt.wantCompletedReason != "" {
					cond := core.GetClaimCondition(&updatedClaim.Status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
					if cond == nil || cond.Reason != tt.wantCompletedReason {
						t.Errorf("Reconcile() Completed condition = %v, want reason %s", cond, tt.wantCompletedReason)
					}
				}

				if tt.wantCompletionTime != nil &&
					(updatedClaim.Status.CompletionTime == nil || !updatedClaim.Status.CompletionTime.Equal(tt.wantCompletionTime)) {
					t.Errorf("Reconcile() CompletionTime = %v, want %v", updatedClaim.Status.CompletionTime, tt.wantCompletionTime)
				}
			}
		})
	}
}

func TestReconciler_Reconcile_Claiming(t *testing.T) {
	testutils.InitLogOutput()

	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-claim",
			Namespace:  "default",
			UID:        "test-uid",
			Generation: 1,
		},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    "test-sandboxset",
			Replicas:        int32Ptr(2),
			SkipInitRuntime: true,
		},
	}

	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandboxset",
			Namespace: "default",
		},
	}

	controllerTrue := true
	now := metav1.Now()
	sandbox1 := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-1",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxTemplate:  "test-sandboxset",
				agentsv1alpha1.LabelSandboxIsClaimed: "false",
			},
			CreationTimestamp: now,
			Annotations:       map[string]string{}, // Initialize annotations map
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "agents.kruise.io/v1alpha1",
					Kind:       "SandboxSet",
					Name:       "test-sandboxset",
					UID:        "test-sandboxset-uid",
					Controller: &controllerTrue,
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
					Reason: "PodReady",
				},
			},
			// no pod ip, should be skipped
		},
	}

	sandbox2 := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "sandbox-2",
			Namespace:         "default",
			CreationTimestamp: now,
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxTemplate:  "test-sandboxset",
				agentsv1alpha1.LabelSandboxIsClaimed: "false",
			},
			Annotations: map[string]string{}, // Initialize annotations map
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "agents.kruise.io/v1alpha1",
					Kind:       "SandboxSet",
					Name:       "test-sandboxset",
					UID:        "test-sandboxset-uid",
					Controller: &controllerTrue,
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
					Reason: "PodReady",
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		},
	}

	// Create cache with initial objects
	cache, testClient, err := cachetest.NewTestCache(t, claim, sandboxSet, sandbox1, sandbox2)
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	// Start cache
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = cache.Run(ctx)
	}()
	time.Sleep(200 * time.Millisecond) // Wait for cache to start

	fakeRecorder := record.NewFakeRecorder(100)

	reconciler := &Reconciler{
		Client:   testClient,
		Scheme:   testClient.Scheme(),
		controls: core.NewClaimControl(testClient, fakeRecorder, cache, nil),
		recorder: fakeRecorder,
	}

	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      claim.Name,
			Namespace: claim.Namespace,
		},
	}

	// First reconcile - should transition to Claiming
	_, err = reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("First Reconcile() error = %v", err)
	}

	// Note: requeueAfter = 0 means immediate requeue, but appears as both false
	// The controller will still reconcile immediately

	// Get updated claim
	updatedClaim := &agentsv1alpha1.SandboxClaim{}
	err = testClient.Get(context.Background(),
		types.NamespacedName{Name: claim.Name, Namespace: claim.Namespace},
		updatedClaim)

	if err != nil {
		t.Fatalf("Failed to get updated claim: %v", err)
	}

	if updatedClaim.Status.Phase != agentsv1alpha1.SandboxClaimPhaseClaiming {
		t.Errorf("After first reconcile, phase = %v, want Claiming", updatedClaim.Status.Phase)
	}

	time.Sleep(200 * time.Millisecond)

	// Verify sandboxes are claimed with proper annotations and labels
	allSandboxes := &agentsv1alpha1.SandboxList{}
	err = testClient.List(context.Background(), allSandboxes, client.InNamespace("default"))
	if err != nil {
		t.Fatalf("Failed to list sandboxes: %v", err)
	}

	claimedCount := 0
	for _, sandbox := range allSandboxes.Items {
		if sandbox.Labels[agentsv1alpha1.LabelSandboxIsClaimed] == "true" {
			claimedCount++

			claimTime, exists := sandbox.Annotations[agentsv1alpha1.AnnotationClaimTime]
			if !exists {
				t.Errorf("Claimed sandbox %s missing claim timestamp annotation", sandbox.Name)
			} else {
				parsedTime, err := time.Parse(time.RFC3339, claimTime)
				if err != nil {
					t.Errorf("Sandbox %s has invalid claim timestamp format %q: %v",
						sandbox.Name, claimTime, err)
				}
				if time.Since(parsedTime) > 2*time.Second {
					t.Errorf("Sandbox %s claim timestamp is not recent: %v", sandbox.Name, parsedTime)
				}
			}

			if len(sandbox.OwnerReferences) != 0 {
				t.Errorf("Sandbox %s should have no OwnerReferences after being claimed, got %d",
					sandbox.Name, len(sandbox.OwnerReferences))
			}

			if sandbox.Name != sandbox2.Name {
				t.Errorf("only %s should be claimed, got %s", sandbox2.Name, sandbox.Name)
			}
		}
	}

	if claimedCount == 0 {
		t.Error("Expected at least 1 sandbox to be claimed, got 0")
	}

	t.Logf("Successfully claimed %d sandbox(es)", claimedCount)
}

func TestReconciler_Reconcile_InvalidReservedIdentityKeyCompletesWithoutError(t *testing.T) {
	testutils.InitLogOutput()

	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "invalid-claim",
			Namespace:  "default",
			UID:        "invalid-uid",
			Generation: 1,
		},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    "test-sandboxset",
			SkipInitRuntime: true,
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxID: "spoofed-id",
			},
		},
	}
	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandboxset",
			Namespace: "default",
		},
	}

	cache, testClient, err := cachetest.NewTestCache(t, claim, sandboxSet)
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = cache.Run(ctx)
	}()
	time.Sleep(200 * time.Millisecond)

	fakeRecorder := record.NewFakeRecorder(100)
	reconciler := &Reconciler{
		Client:   testClient,
		Scheme:   testClient.Scheme(),
		controls: core.NewClaimControl(testClient, fakeRecorder, cache, nil),
		recorder: fakeRecorder,
	}

	result, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: claim.Name, Namespace: claim.Namespace},
	})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.Requeue || result.RequeueAfter > 0 {
		t.Fatalf("Reconcile() result = %v, want no requeue", result)
	}

	updatedClaim := &agentsv1alpha1.SandboxClaim{}
	if err := testClient.Get(ctx, types.NamespacedName{Name: claim.Name, Namespace: claim.Namespace}, updatedClaim); err != nil {
		t.Fatalf("Failed to get updated claim: %v", err)
	}
	if updatedClaim.Status.Phase != agentsv1alpha1.SandboxClaimPhaseCompleted {
		t.Fatalf("phase = %s, want %s", updatedClaim.Status.Phase, agentsv1alpha1.SandboxClaimPhaseCompleted)
	}
	condition := core.GetClaimCondition(&updatedClaim.Status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
	if condition == nil {
		t.Fatalf("Completed condition was not set")
	}
	if condition.Reason != "InvalidClaimSpec" {
		t.Fatalf("condition reason = %s, want InvalidClaimSpec", condition.Reason)
	}
	if !strings.Contains(condition.Message, agentsv1alpha1.LabelSandboxID) {
		t.Fatalf("condition message = %q, want reserved label key", condition.Message)
	}
}

func TestReconciler_Reconcile_ConditionalRequeue(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	t.Run("requeue immediately when sandboxes claimed", func(t *testing.T) {
		// Skip: This test requires cache to be initialized,
		// which is only available in e2e/integration tests
		t.Skip("Requires cache initialization - tested in e2e tests")
	})

	t.Run("requeue with delay when no sandboxes available", func(t *testing.T) {
		// Skip: This test requires cache to be initialized,
		// which is only available in e2e/integration tests
		t.Skip("Requires cache initialization - tested in e2e tests")
	})
}

func TestReconciler_Reconcile_Timeout(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-claim",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName: "test-sandboxset",
			Replicas:     int32Ptr(10),
			ClaimTimeout: &metav1.Duration{Duration: 1 * time.Second}, // Very short timeout
		},
		Status: agentsv1alpha1.SandboxClaimStatus{
			Phase: agentsv1alpha1.SandboxClaimPhaseClaiming,
			ClaimStartTime: &metav1.Time{
				Time: time.Now().Add(-5 * time.Second), // Started 5 seconds ago
			},
			ClaimedReplicas: 3, // Only claimed 3 out of 10
		},
	}

	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandboxset",
			Namespace: "default",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(claim, sandboxSet).
		WithStatusSubresource(&agentsv1alpha1.SandboxClaim{}).
		Build()

	fakeRecorder := record.NewFakeRecorder(100)

	reconciler := &Reconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		controls: core.NewClaimControl(fakeClient, fakeRecorder, nil, nil),
		recorder: fakeRecorder,
	}

	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      claim.Name,
			Namespace: claim.Namespace,
		},
	}

	successBefore := successfulClaims(t, claim.Namespace)
	result, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	// Get updated claim
	updatedClaim := &agentsv1alpha1.SandboxClaim{}
	err = fakeClient.Get(context.Background(),
		types.NamespacedName{Name: claim.Name, Namespace: claim.Namespace},
		updatedClaim)

	if err != nil {
		t.Fatalf("Failed to get updated claim: %v", err)
	}

	// Should transition to Completed due to timeout
	if updatedClaim.Status.Phase != agentsv1alpha1.SandboxClaimPhaseCompleted {
		t.Errorf("After timeout, phase = %v, want Completed", updatedClaim.Status.Phase)
	}

	// Should have CompletionTime set
	if updatedClaim.Status.CompletionTime == nil {
		t.Error("CompletionTime should be set after timeout")
	}

	// Should not requeue
	if result.Requeue || result.RequeueAfter > 0 {
		t.Errorf("Should not requeue after completion, got %v", result)
	}

	// Should not be reported as a success
	assert.Equal(t, successBefore, successfulClaims(t, claim.Namespace))
	assert.Empty(t, fakeRecorder.Events)
}

func TestReconciler_GetControl(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	fakeRecorder := record.NewFakeRecorder(10)

	reconciler := &Reconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		controls: core.NewClaimControl(fakeClient, fakeRecorder, nil, nil),
		recorder: fakeRecorder,
	}

	control := reconciler.getControl()
	if control == nil {
		t.Error("getControl() returned nil")
	}
}

// TestReconciler_SetupWithManager verifies that SetupWithManager registers the
// sandboxclaim controller with a real controller-runtime manager without error.
// The manager is never started, so no apiserver is needed.
func TestReconciler_SetupWithManager(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add agents scheme: %v", err)
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:0"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	r := &Reconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("Reconciler.SetupWithManager: unexpected error: %v", err)
	}
}

func TestReconciler_Reconcile_StaleClaim(t *testing.T) {
	for _, tt := range []struct {
		name     string
		recreate bool
	}{
		{name: "update waits for the new snapshot"},
		{name: "delete and recreate rejects the old status write", recreate: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			claim := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: "stale-claim", UID: "old-claim", ResourceVersion: "10",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{TemplateName: "pool", Replicas: int32Ptr(1)},
				Status: agentsv1alpha1.SandboxClaimStatus{
					Phase: agentsv1alpha1.SandboxClaimPhaseClaiming,
				},
			}
			if tt.recreate {
				claim.Status.ClaimedReplicas = 1
			}
			sandboxSet := &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Namespace: claim.Namespace, Name: claim.Spec.TemplateName},
			}
			replacement := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: claim.Namespace, Name: claim.Name, UID: "new-claim"},
				Spec:       claim.Spec,
			}
			expectations := core.ResourceVersionExpectations
			t.Cleanup(func() {
				expectations.Delete(claim)
				expectations.Delete(replacement)
			})

			firstReconcile := true
			deliveredEvent := false
			predicate := sandboxClaimEventPredicate()
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(claim, sandboxSet).WithStatusSubresource(claim).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*agentsv1alpha1.SandboxSet); ok && firstReconcile && !tt.recreate {
							t.Fatal("stale reconcile looked up the SandboxSet before requeuing")
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						stale, ok := obj.(*agentsv1alpha1.SandboxClaim)
						if !ok || deliveredEvent {
							return nil
						}

						// Advance the stored Claim and deliver the watch event after capturing the stale read.
						updated := stale.DeepCopy()
						updated.Status.ClaimedReplicas = 1
						updated.Status.Message = "Claiming sandboxes: 1/1 claimed"
						if err := c.Status().Update(ctx, updated); err != nil {
							t.Fatalf("update stored claim: %v", err)
						}
						expectations.Expect(updated)
						if tt.recreate {
							if err := c.Delete(ctx, updated); err != nil {
								t.Fatalf("delete old claim: %v", err)
							}
							if err := c.Create(ctx, replacement); err != nil {
								t.Fatalf("recreate claim: %v", err)
							}
							deliveredEvent = predicate.Delete(event.DeleteEvent{Object: updated})
						} else {
							deliveredEvent = predicate.Update(event.UpdateEvent{ObjectOld: stale, ObjectNew: updated})
						}
						if !deliveredEvent {
							t.Fatal("the watch event must enqueue another reconcile")
						}
						return nil
					},
				}).Build()
			r := &Reconciler{Client: fakeClient, Scheme: scheme, recorder: record.NewFakeRecorder(10)}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(claim)}

			result, err := r.Reconcile(ctx, req)
			firstReconcile = false
			if tt.recreate {
				if !apierrors.IsConflict(err) {
					t.Fatalf("stale reconcile error = %v, want conflict", err)
				}
			} else {
				if err != nil || result.RequeueAfter <= 0 {
					t.Fatalf("stale reconcile = %v, %v, want delayed requeue", result, err)
				}
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("reconcile updated claim: %v", err)
				}
			}

			live := &agentsv1alpha1.SandboxClaim{}
			if err := fakeClient.Get(ctx, req.NamespacedName, live); err != nil {
				t.Fatal(err)
			}
			if tt.recreate {
				if live.UID != replacement.UID || live.Status.Phase != "" || live.Status.ClaimedReplicas != 0 || live.Status.CompletionTime != nil {
					t.Fatalf("replacement claim must keep its initial status, got UID %s, status %+v", live.UID, live.Status)
				}
				return
			}
			if live.Status.Phase != agentsv1alpha1.SandboxClaimPhaseCompleted || live.Status.ClaimedReplicas != 1 {
				t.Fatalf("updated claim phase = %s, claimed replicas = %d, want Completed with 1 replica", live.Status.Phase, live.Status.ClaimedReplicas)
			}
			condition := core.GetClaimCondition(&live.Status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
			if condition == nil || condition.Reason != "AllReplicasClaimed" {
				t.Fatalf("updated claim Completed condition = %v, want AllReplicasClaimed", condition)
			}
		})
	}
}

func TestReconciler_Reconcile_ReportsSuccessOnce(t *testing.T) {
	for _, tt := range []struct {
		name            string
		failStatusPatch int
		deleted         bool
	}{
		{name: "claim completes"},
		{name: "saving the claimed count fails once", failStatusPatch: 1},
		{name: "saving the completed status fails once", failStatusPatch: 2},
		{name: "claim is deleted before completion but still cached", deleted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			sandboxSet := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pool", UID: "pool-uid"}}
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: "warm-1", UID: uuid.NewUUID(), CreationTimestamp: metav1.Now(),
					Labels:          map[string]string{agentsv1alpha1.LabelSandboxTemplate: "pool", agentsv1alpha1.LabelSandboxIsClaimed: "false"},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sandboxSet, agentsv1alpha1.SandboxSetControllerKind)},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase:      agentsv1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
					PodInfo:    agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
				},
			}
			claim := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "success-once", UID: uuid.NewUUID()},
				Spec:       agentsv1alpha1.SandboxClaimSpec{TemplateName: "pool", Replicas: int32Ptr(1), SkipInitRuntime: true},
			}
			provider, _, err := cachetest.NewTestCache(t, claim, sandboxSet, sandbox)
			require.NoError(t, err)
			statusPatches := 0
			intercepted := cachetest.InterceptClient(provider, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*agentsv1alpha1.SandboxClaim); ok {
						statusPatches++
						if statusPatches == tt.failStatusPatch {
							return apierrors.NewInternalError(assert.AnError)
						}
						if tt.deleted && statusPatches > 1 {
							return apierrors.NewNotFound(agentsv1alpha1.GroupVersion.WithResource("sandboxclaims").GroupResource(), claim.Name)
						}
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			c := intercepted.GetClient()
			recorder := record.NewFakeRecorder(20)
			r := &Reconciler{Client: c, Scheme: c.Scheme(), recorder: recorder, controls: core.NewClaimControl(c, recorder, intercepted, nil)}
			before := successfulClaims(t, claim.Namespace)

			wantFailed, failed := min(tt.failStatusPatch, 1), 0
			for range 5 {
				if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(claim)}); err != nil {
					failed++
				}
			}

			assert.Equal(t, wantFailed, failed, "failed reconciles")
			wantReports := 1
			if tt.deleted {
				wantReports = 0
				require.Greater(t, statusPatches, 2, "completion must be tried more than once")
			} else {
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(claim), claim))
				require.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, claim.Status.Phase)
			}
			assert.Equal(t, float64(wantReports), successfulClaims(t, claim.Namespace)-before)
			completedEvents := 0
			for len(recorder.Events) > 0 {
				if strings.Contains(<-recorder.Events, "ClaimCompleted") {
					completedEvents++
				}
			}
			assert.Equal(t, wantReports, completedEvents)
		})
	}
}

// Helper functions

// successfulClaims returns sandboxset_claims_total{result="success"} for the namespace.
func successfulClaims(t *testing.T, namespace string) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "sandboxset_claims_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["namespace"] == namespace && labels["result"] == "success" {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func int32Ptr(i int32) *int32 {
	return &i
}

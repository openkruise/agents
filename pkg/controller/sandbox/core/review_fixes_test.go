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

package core

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
)

// A failed retirement must be reported, not swallowed: a resume that finishes
// while an old Succeeded checkpoint survives restores that stale state next pause.
func TestCleanupCheckpointsReportsDeleteFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := newCheckpointTestSandbox()
	cp := newCheckpointTestCP("test-sandbox-cp1", box, agentsv1alpha1.CheckpointSucceeded)
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithObjects(cp).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
				return fmt.Errorf("delete forbidden")
			},
		}).Build()
	ctrl := NewCheckpointControl(cli, record.NewFakeRecorder(10))
	key := GetControllerKey(box)
	ScaleExpectation.DeleteExpectations(key)
	t.Cleanup(func() { ScaleExpectation.DeleteExpectations(key) })

	if err := ctrl.CleanupCheckpoints(context.TODO(), box); err == nil {
		t.Error("CleanupCheckpoints() returned nil after a failed delete; the caller cannot retry retirement")
	}
}

// A Create whose outcome is unknown may still have persisted the Pod. Settling
// the expectation there lets the next reconcile see no Pod and drop the
// checkpoint's in-use protection while that Pod still maps the artifacts.
func TestCreatePodKeepsExpectationOnUnknownOutcome(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		wantSettled bool
	}{
		{"timeout keeps the expectation", apierrors.NewTimeoutError("etcd slow", 1), false},
		{"server timeout keeps the expectation", apierrors.NewServerTimeout(schemaGroupResource(), "create", 1), false},
		{"rejection settles the expectation", apierrors.NewForbidden(schemaGroupResource(), "pod", fmt.Errorf("quota")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = clientgoscheme.AddToScheme(scheme)
			_ = agentsv1alpha1.AddToScheme(scheme)
			box := newCheckpointTestSandbox()
			box.UID = uuid.NewUUID()
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
						return tc.err
					},
				}).Build()
			c := NewPodControl(cli, record.NewFakeRecorder(10), simplePodGenFunc)
			key := GetControllerKey(box)
			ScaleExpectation.DeleteExpectations(key)
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(key) })

			_, _ = c.CreatePod(context.TODO(), CreatePodArgs{Box: box, NewStatus: &agentsv1alpha1.SandboxStatus{}})
			satisfied, _, _ := ScaleExpectation.SatisfiedExpectations(key)
			assert.Equal(t, tc.wantSettled, satisfied,
				"expectation settled = %v, want %v for %T", satisfied, tc.wantSettled, tc.err)
		})
	}
}

func schemaGroupResource() schema.GroupResource {
	return schema.GroupResource{Group: "", Resource: "pods"}
}

// The upgrade's internal resume bypasses finalizeResumePhase, so the checkpoint
// it consumed must be retired here; otherwise EnsureCheckpointForUpgrade reuses
// it and deleting the Pod loses every change made since that resume.
func TestHandleResumingRetiresConsumedCheckpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
		Type: agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore,
	})
	cp := newUpgradeCheckpointTestCP("consumed-cp", box, agentsv1alpha1.CheckpointSucceeded)
	cp.Spec.SandboxName = &box.Name

	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
		WithObjects(box, cp).Build()
	checkpointCtrl := NewCheckpointControl(cli, record.NewFakeRecorder(100))
	podCtrl := NewPodControl(cli, record.NewFakeRecorder(100), GeneratePodFromSandbox)
	resume := func(_ context.Context, a EnsureFuncArgs) error {
		utils.SetSandboxCondition(a.NewStatus, metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
		})
		return nil
	}
	ctrl := NewUpgradeControl(cli, checkpointCtrl, podCtrl, record.NewFakeRecorder(100),
		mockLifecycleHookFunc(0, "", "", nil),
		&defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)},
		defaultCommonSyncStatusFromPod, resume, nil)

	newStatus := &agentsv1alpha1.SandboxStatus{}
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
	})
	cond := &metav1.Condition{Type: string(agentsv1alpha1.SandboxConditionUpgrading), Status: metav1.ConditionTrue, LastTransitionTime: metav1.Now()}
	_ = ctrl.handleResuming(context.TODO(), EnsureFuncArgs{Box: box, NewStatus: newStatus}, cond)

	got := &agentsv1alpha1.Checkpoint{}
	err := cli.Get(context.TODO(), client.ObjectKeyFromObject(cp), got)
	if !apierrors.IsNotFound(err) {
		t.Errorf("consumed checkpoint still present after the upgrade's internal resume (err=%v); a later pause would restore stale state", err)
	}
}

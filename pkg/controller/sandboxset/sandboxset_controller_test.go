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

package sandboxset

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	utestutils "github.com/openkruise/agents/pkg/utils/testutils"
)

var testScheme *runtime.Scheme

func init() {
	testScheme = runtime.NewScheme()
	_ = v1alpha1.AddToScheme(testScheme)
	_ = corev1.AddToScheme(testScheme)
}

var newPodKey = "is-new-pod"

func getSandboxSet(replicas int32) *v1alpha1.SandboxSet {
	// sandboxset
	sbs := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			UID:       types.UID("123456789"),
		},
		Spec: v1alpha1.SandboxSetSpec{
			Replicas: replicas,
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							newPodKey: "true",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test",
								Image: "test",
							},
						},
					},
				},
			},
		},
	}
	return sbs
}

func getBaseSandbox(idx int32, prefix, templateHash string) *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      prefix + strconv.Itoa(int(idx)),
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelTemplateHash:     templateHash,
				v1alpha1.LabelSandboxPool:      "test",
				v1alpha1.LabelSandboxIsClaimed: "false",
			},
			Annotations: map[string]string{},
		},
	}
}

func CreateSandboxWithStatus(t *testing.T, client client.Client, sbx *v1alpha1.Sandbox) {
	ctx := context.Background()
	assert.NoError(t, client.Create(ctx, sbx))
	assert.NoError(t, client.Status().Update(ctx, sbx))
}

func NewClient() client.Client {
	return fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&v1alpha1.SandboxSet{}, &v1alpha1.Sandbox{}).
		WithLists(&v1alpha1.SandboxSetList{}, &v1alpha1.SandboxList{}).
		WithIndex(&v1alpha1.Sandbox{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		Build()
}

type createSandboxRequest struct {
	createCreatingSandboxes    int32
	createAvailableSandboxes   int32
	createRunningSandboxes     int32
	createPausedSandboxes      int32
	createFailedSandboxes      int32
	createLegacySandboxes      int32
	createDeletedSandboxes     int32
	createTerminatingSandboxes int32
	lockedOwner                string
}

func CreateSandboxes(t *testing.T, tt createSandboxRequest, sbs *v1alpha1.SandboxSet, k8sClient client.Client) int32 {
	var idx int32
	var toCreate []*v1alpha1.Sandbox
	creatingPhases := []v1alpha1.SandboxPhase{v1alpha1.SandboxRunning, v1alpha1.SandboxPending}
	for i := int32(0); i < tt.createCreatingSandboxes; i++ {
		sbx := getBaseSandbox(idx, "creating-", sbs.Status.UpdateRevision)
		sbx.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sbs, v1alpha1.SandboxSetControllerKind)}
		sbx.Status.Phase = creatingPhases[int(i)%len(creatingPhases)]
		sbx.Labels["type"] = "creating"
		state, reason := utils.GetSandboxState(sbx)
		assert.Equal(t, sandboxstate.Creating, state, reason)
		toCreate = append(toCreate, sbx)
		idx++
	}
	for i := int32(0); i < tt.createAvailableSandboxes; i++ {
		sbx := getBaseSandbox(idx, "available-", sbs.Status.UpdateRevision)
		sbx.Status.Phase = v1alpha1.SandboxRunning
		sbx.Status.PodInfo.PodIP = "1.2.3.4"
		sbx.Status.Conditions = []metav1.Condition{
			{
				Type:   string(v1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			},
		}
		sbx.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sbs, v1alpha1.SandboxSetControllerKind)}
		sbx.Labels["type"] = "available"
		state, reason := utils.GetSandboxState(sbx)
		assert.Equal(t, sandboxstate.Available, state, reason)
		toCreate = append(toCreate, sbx)
		idx++
	}
	for i := int32(0); i < tt.createRunningSandboxes; i++ {
		sbx := getBaseSandbox(idx, "running-", sbs.Status.UpdateRevision)
		sbx.Status.PodInfo.PodIP = "1.2.3.4"
		sbx.Status.Phase = v1alpha1.SandboxRunning
		sbx.Status.Conditions = []metav1.Condition{
			{
				Type:   string(v1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			},
		}
		state, reason := utils.GetSandboxState(sbx)
		assert.Equal(t, sandboxstate.Running, state, reason)
		sbx.Labels["type"] = "running"
		toCreate = append(toCreate, sbx)
		idx++
	}
	for i := int32(0); i < tt.createPausedSandboxes; i++ {
		sbx := getBaseSandbox(idx, "paused-", sbs.Status.UpdateRevision)
		sbx.Status.Phase = v1alpha1.SandboxPaused
		sbx.Labels["type"] = "paused"
		state, reason := utils.GetSandboxState(sbx)
		assert.Equal(t, sandboxstate.Paused, state, reason)
		toCreate = append(toCreate, sbx)
		idx++
	}
	failedPhases := []v1alpha1.SandboxPhase{v1alpha1.SandboxFailed, v1alpha1.SandboxSucceeded}
	for i := int32(0); i < tt.createFailedSandboxes; i++ {
		sbx := getBaseSandbox(idx, "failed-", sbs.Status.UpdateRevision)
		_ = ctrl.SetControllerReference(sbs, sbx, testScheme)
		sbx.Status.Phase = failedPhases[int(idx)%len(failedPhases)]
		sbx.Labels["type"] = "failed"
		state, reason := utils.GetSandboxState(sbx)
		assert.Equal(t, sandboxstate.Dead, state, reason)
		toCreate = append(toCreate, sbx)
		idx++
	}
	for i := int32(0); i < tt.createDeletedSandboxes; i++ {
		sbx := getBaseSandbox(idx, "deleted-", sbs.Status.UpdateRevision)
		_ = ctrl.SetControllerReference(sbs, sbx, testScheme)
		sbx.Status.Phase = v1alpha1.SandboxRunning
		sbx.Labels["type"] = "deleted"
		sbx.Finalizers = []string{"kruise.test/finalizer"}
		toCreate = append(toCreate, sbx)
		idx++
	}
	for i := int32(0); i < tt.createTerminatingSandboxes; i++ {
		sbx := getBaseSandbox(idx, "killed-", sbs.Status.UpdateRevision)
		_ = ctrl.SetControllerReference(sbs, sbx, testScheme)
		sbx.Status.Phase = v1alpha1.SandboxTerminating
		sbx.Labels["type"] = "terminating"
		state, reason := utils.GetSandboxState(sbx)
		assert.Equal(t, sandboxstate.Dead, state, reason)
		toCreate = append(toCreate, sbx)
		idx++
	}
	for _, sbx := range toCreate {
		if tt.lockedOwner != "" {
			sbx.Annotations[v1alpha1.AnnotationLock] = "some-lock"
			sbx.Annotations[v1alpha1.AnnotationOwner] = tt.lockedOwner
		}
		CreateSandboxWithStatus(t, k8sClient, sbx)
		if strings.HasPrefix(sbx.Name, "deleted-") {
			assert.NoError(t, k8sClient.Delete(context.TODO(), sbx))
			deletedSbx := &v1alpha1.Sandbox{}
			assert.NoError(t, k8sClient.Get(context.TODO(), types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, deletedSbx))
			state, reason := utils.GetSandboxState(deletedSbx)
			assert.Equal(t, sandboxstate.Dead, state, reason)
		}
	}
	return idx
}

func CheckAllEvents(t *testing.T, eventRecorder *record.FakeRecorder, expectEvents []string) {
	for _, expectedEvent := range expectEvents {
		CheckEvent(t, eventRecorder, corev1.EventTypeNormal, expectedEvent)
	}
	select {
	case event := <-eventRecorder.Events:
		t.Errorf("unexpected event: %s", event)
	default:
	}
}

func CheckEvent(t *testing.T, eventRecorder *record.FakeRecorder, tp, evt string) {
	select {
	case event := <-eventRecorder.Events:
		t.Log(event)
		prefix := fmt.Sprintf("%s %s", tp, evt)
		assert.Equal(t, prefix, event[:len(prefix)])
	default:
		t.Errorf("no event received")
	}
}

func TestReconcile_TemplatePreparationFailuresEmitWarning(t *testing.T) {
	utestutils.InitLogOutput()
	tests := []struct {
		name        string
		sbs         *v1alpha1.SandboxSet
		template    *v1alpha1.SandboxTemplate
		errContains string
	}{
		{
			name: "missing referenced template",
			sbs: &v1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "missing-template", Namespace: "default"},
				Spec: v1alpha1.SandboxSetSpec{
					TemplateRef: &v1alpha1.SandboxTemplateRef{Name: "missing"},
				},
			},
			errContains: "failed to resolve sandbox template",
		},
		{
			name: "referenced template has no pod template",
			sbs: &v1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "empty-template", Namespace: "default"},
				Spec: v1alpha1.SandboxSetSpec{
					TemplateRef: &v1alpha1.SandboxTemplateRef{Name: "empty"},
				},
			},
			template:    &v1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "empty", Namespace: "default"}},
			errContains: "sandbox template default/empty has no pod template",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k8sClient := NewClient()
			recorder := record.NewFakeRecorder(10)
			reconciler := &Reconciler{
				Client:   k8sClient,
				Scheme:   testScheme,
				Recorder: recorder,
				Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
			}
			require.NoError(t, k8sClient.Create(ctx, tt.sbs))
			if tt.template != nil {
				require.NoError(t, k8sClient.Create(ctx, tt.template))
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tt.sbs)})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errContains)
			CheckEvent(t, recorder, corev1.EventTypeWarning, EventCreateSandboxFailed)
		})
	}
}

func TestReconcile_DeleteDead(t *testing.T) {
	utestutils.InitLogOutput()
	checkFunc := func(expectNonDeletedCnt int) func(t *testing.T, client client.Client, sbs *v1alpha1.SandboxSet) {
		return func(t *testing.T, client client.Client, sbs *v1alpha1.SandboxSet) {
			var sandboxList v1alpha1.SandboxList
			assert.NoError(t, client.List(context.Background(), &sandboxList))

			nonDeletedCount := 0
			for _, sbx := range sandboxList.Items {
				if sbx.DeletionTimestamp == nil {
					nonDeletedCount++
				}
			}
			assert.Equal(t, expectNonDeletedCnt, nonDeletedCount, "Expected 1 sandbox to remain (available)")
		}
	}
	tests := []struct {
		name         string
		request      createSandboxRequest
		replicas     int32
		expectEvents []string
		checkFunc    func(t *testing.T, client client.Client, sbs *v1alpha1.SandboxSet)
	}{
		{
			name: "delete failed sandboxes",
			request: createSandboxRequest{
				createFailedSandboxes:    2,
				createAvailableSandboxes: 1,
			},
			replicas:     1,
			expectEvents: []string{EventFailedSandboxDeleted, EventFailedSandboxDeleted},
			checkFunc:    checkFunc(1),
		},
		{
			name: "delete dead sandboxes with already deleted ones",
			request: createSandboxRequest{
				createFailedSandboxes:    2,
				createDeletedSandboxes:   1, // will not send a event
				createAvailableSandboxes: 1,
			},
			replicas:     1,
			expectEvents: []string{EventFailedSandboxDeleted, EventFailedSandboxDeleted},
			checkFunc:    checkFunc(1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k8sClient := NewClient()

			sbs := getSandboxSet(tt.replicas)
			eventRecorder := record.NewFakeRecorder(10)
			reconciler := &Reconciler{
				Client:   k8sClient,
				Scheme:   testScheme,
				Recorder: eventRecorder,
				Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
			}
			assert.NoError(t, k8sClient.Create(ctx, sbs))
			newStatus, err := reconciler.initNewStatus(ctx, sbs)

			assert.NoError(t, err)
			sbs.Status = *newStatus.status
			CreateSandboxes(t, tt.request, sbs, k8sClient)

			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
			assert.NoError(t, err)

			if tt.checkFunc != nil {
				tt.checkFunc(t, k8sClient, sbs)
			}
			CheckAllEvents(t, eventRecorder, tt.expectEvents)
		})
	}
}

func TestReconcile_SkipWhenDeleting(t *testing.T) {
	utestutils.InitLogOutput()
	ctx := context.Background()
	k8sClient := NewClient()

	sbs := getSandboxSet(2)
	sbs.Finalizers = []string{"kruise.test/finalizer"}
	assert.NoError(t, k8sClient.Create(ctx, sbs))
	assert.NoError(t, k8sClient.Delete(ctx, sbs))

	got := &v1alpha1.SandboxSet{}
	assert.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sbs), got))
	require.NotNil(t, got.DeletionTimestamp)

	eventRecorder := record.NewFakeRecorder(10)
	reconciler := &Reconciler{
		Client:   k8sClient,
		Scheme:   testScheme,
		Recorder: eventRecorder,
		Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
	}

	result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	var sandboxList v1alpha1.SandboxList
	assert.NoError(t, k8sClient.List(ctx, &sandboxList))
	assert.Empty(t, sandboxList.Items)

	assert.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sbs), got))
	assert.Empty(t, got.Status.UpdateRevision)
	assert.Zero(t, got.Status.Replicas)
	CheckAllEvents(t, eventRecorder, nil)
}

func TestReconcile_BasicScale(t *testing.T) {
	utestutils.InitLogOutput()
	checkFunc := func(totCnt, newCnt int) func(t *testing.T, client client.Client, sbs *v1alpha1.SandboxSet) {
		return func(t *testing.T, client client.Client, sbs *v1alpha1.SandboxSet) {
			var sandboxList v1alpha1.SandboxList
			assert.NoError(t, client.List(context.Background(), &sandboxList))

			var gotTotal, gotNew int
			for _, sbx := range sandboxList.Items {
				if sbx.DeletionTimestamp == nil {
					gotTotal++
				}
				if sbx.Labels[newPodKey] == "true" {
					gotNew++
				}
			}
			assert.Equal(t, totCnt, gotTotal)
			assert.Equal(t, newCnt, gotNew)
		}
	}
	tests := []struct {
		name     string
		replicas int32

		// create sandboxes before reconcile
		request createSandboxRequest

		// expect results after reconcile
		expectTotalSandboxes  int
		expectStatusAvailable int32
		expectNewSandboxes    int
		expectEvents          []string
	}{
		{
			name:                 "simple scale up from 0",
			replicas:             2,
			expectTotalSandboxes: 2,
			expectNewSandboxes:   2,
			expectEvents:         []string{EventSandboxCreated, EventSandboxCreated},
		},
		{
			name:     "1 claimed, scale up from 1 to 2",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
				createRunningSandboxes:   1,
			},
			expectTotalSandboxes:  3,
			expectStatusAvailable: 1,
			expectNewSandboxes:    1,
			expectEvents: []string{
				EventSandboxCreated,
			},
		},
		{
			name:     "2 available, 1 running, not scale",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 2,
				createRunningSandboxes:   1,
			},
			expectTotalSandboxes:  3,
			expectStatusAvailable: 2,
			expectNewSandboxes:    0,
			expectEvents:          []string{},
		},
		{
			name:     "2 running, 2 paused",
			replicas: 2,
			request: createSandboxRequest{
				createRunningSandboxes: 2,
				createPausedSandboxes:  2,
			},
			expectTotalSandboxes: 6,
			expectNewSandboxes:   2,
			expectEvents: []string{
				EventSandboxCreated, EventSandboxCreated,
			},
		},
		{
			name:     "1 deleted, scale up from 1 to 2",
			replicas: 2,
			request: createSandboxRequest{
				createDeletedSandboxes:   1,
				createAvailableSandboxes: 1,
			},
			expectTotalSandboxes:  2,
			expectStatusAvailable: 1,
			expectNewSandboxes:    1,
			expectEvents:          []string{EventSandboxCreated},
		},
		{
			name:     "1 killed, scale up from 1 to 2, 1 gc",
			replicas: 2,
			request: createSandboxRequest{
				createTerminatingSandboxes: 1,
				createAvailableSandboxes:   1,
			},
			expectTotalSandboxes:  2,
			expectStatusAvailable: 1,
			expectNewSandboxes:    1,
			expectEvents:          []string{EventSandboxCreated, EventFailedSandboxDeleted},
		},
		{
			name:     "scale down 1 available",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 3,
			},
			expectTotalSandboxes:  2,
			expectStatusAvailable: 2,
			expectEvents:          []string{EventSandboxScaledDown},
		},
		{
			name:     "scale down 1 creating",
			replicas: 2,
			request: createSandboxRequest{
				createCreatingSandboxes:  1,
				createAvailableSandboxes: 2,
			},
			expectTotalSandboxes:  2,
			expectStatusAvailable: 2,
			expectEvents:          []string{EventSandboxScaledDown},
		},
		{
			name:     "complex",
			replicas: 3,
			request: createSandboxRequest{
				createAvailableSandboxes:   2,
				createRunningSandboxes:     2,
				createPausedSandboxes:      2,
				createFailedSandboxes:      2, // should gc
				createTerminatingSandboxes: 2, // should gc
				createDeletedSandboxes:     2, // should gc
			},
			expectEvents: []string{
				EventSandboxCreated,
				EventFailedSandboxDeleted, EventFailedSandboxDeleted,
				EventFailedSandboxDeleted, EventFailedSandboxDeleted,
			},
			expectTotalSandboxes:  7,
			expectStatusAvailable: 2,
			expectNewSandboxes:    1,
		},
		{
			name:     "user story 1, step 1: claim one from init",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
				createRunningSandboxes:   1,
			},
			expectTotalSandboxes:  3,
			expectStatusAvailable: 1,
			expectNewSandboxes:    1,
			expectEvents:          []string{EventSandboxCreated},
		},
		{
			name:     "user story 1, step 2: pause it",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 2,
				createPausedSandboxes:    1,
			},
			expectTotalSandboxes:  3,
			expectStatusAvailable: 2,
			expectEvents:          []string{},
		},
		{
			name:     "user story 1, step 3: claim the second",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
				createRunningSandboxes:   1,
				createPausedSandboxes:    1,
			},
			expectTotalSandboxes:  4,
			expectStatusAvailable: 1,
			expectNewSandboxes:    1,
			expectEvents:          []string{EventSandboxCreated},
		},
		{
			name:     "user story 1, step 4: claim the third",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
				createRunningSandboxes:   2,
				createPausedSandboxes:    1,
			},
			expectTotalSandboxes:  5,
			expectStatusAvailable: 1,
			expectNewSandboxes:    1,
			expectEvents:          []string{EventSandboxCreated},
		},
		{
			name:     "user story 1, step 5: claim the forth",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
				createRunningSandboxes:   3,
				createPausedSandboxes:    1,
			},
			expectTotalSandboxes:  6,
			expectStatusAvailable: 1,
			expectNewSandboxes:    1,
			expectEvents:          []string{EventSandboxCreated},
		},
		{
			name:     "user story 1, step 6: kill the first",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 2,
				createRunningSandboxes:   2,
				createPausedSandboxes:    1,
			},
			expectTotalSandboxes:  5,
			expectStatusAvailable: 2,
			expectEvents:          []string{},
		},
		{
			name:     "user story 1, step 7: kill the second and third and the forth",
			replicas: 2,
			request: createSandboxRequest{
				createAvailableSandboxes: 2,
				createPausedSandboxes:    1,
			},
			expectStatusAvailable: 2,
			expectEvents:          []string{},
			expectTotalSandboxes:  3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k8sClient := NewClient()

			sbs := getSandboxSet(tt.replicas)
			maxUnavailable := intstrutil.FromString("100%")
			sbs.Spec.ScaleStrategy.MaxUnavailable = &maxUnavailable
			assert.NoError(t, k8sClient.Create(ctx, sbs))

			eventRecorder := record.NewFakeRecorder(10)
			reconciler := &Reconciler{
				Client:   k8sClient,
				Scheme:   testScheme,
				Recorder: eventRecorder,
				Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
			}
			newStatus, err := reconciler.initNewStatus(ctx, sbs)

			assert.NoError(t, err)
			sbs.Status = *newStatus.status
			_ = CreateSandboxes(t, tt.request, sbs, k8sClient)
			scaleUpExpectation.DeleteExpectations(GetControllerKey(sbs))
			scaleDownExpectation.DeleteExpectations(GetControllerKey(sbs))
			_, err = reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: client.ObjectKeyFromObject(sbs),
			})
			assert.NoError(t, err)
			checkFunc(tt.expectTotalSandboxes, tt.expectNewSandboxes)(t, k8sClient, sbs)

			// reconcile again to refresh status
			_, err = reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: client.ObjectKeyFromObject(sbs),
			})
			checkFunc(tt.expectTotalSandboxes, tt.expectNewSandboxes)(t, k8sClient, sbs)
			assert.NoError(t, err)
			var gotSbs v1alpha1.SandboxSet
			assert.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sbs), &gotSbs))
			status := gotSbs.Status
			assert.Equal(t, tt.replicas, status.Replicas)
			assert.Equal(t, tt.expectStatusAvailable, status.AvailableReplicas)

			CheckAllEvents(t, eventRecorder, tt.expectEvents)
		})
	}
}

func TestReconcile_CreateObservedAfterListDoesNotDuplicateScaleUp(t *testing.T) {
	utestutils.InitLogOutput()
	ctx := t.Context()

	sbs := getSandboxSet(10)
	maxUnavailable := intstrutil.FromInt(1)
	sbs.Spec.UpdateStrategy.MaxUnavailable = &maxUnavailable
	sbs.Spec.ScaleStrategy.MaxUnavailable = &maxUnavailable

	const pendingName = "pending-replacement"
	traceArmed := false
	var queue fakePriorityQueue
	k8sClient := fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&v1alpha1.SandboxSet{}, &v1alpha1.Sandbox{}).
		WithLists(&v1alpha1.SandboxSetList{}, &v1alpha1.SandboxList{}).
		WithIndex(&v1alpha1.Sandbox{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				sandboxes, ok := list.(*v1alpha1.SandboxList)
				if !ok || !traceArmed {
					return nil
				}
				traceArmed = false
				var pending *v1alpha1.Sandbox
				kept := make([]v1alpha1.Sandbox, 0, len(sandboxes.Items))
				for i := range sandboxes.Items {
					if sandboxes.Items[i].Name == pendingName {
						pending = sandboxes.Items[i].DeepCopy()
						continue
					}
					kept = append(kept, sandboxes.Items[i])
				}
				sandboxes.Items = kept
				if pending != nil {
					(&SandboxEventHandler{}).Create(ctx, event.TypedCreateEvent[client.Object]{Object: pending}, &queue)
				}
				return nil
			},
		}).
		Build()

	require.NoError(t, k8sClient.Create(ctx, sbs))
	reconciler := &Reconciler{
		Client:   k8sClient,
		Scheme:   testScheme,
		Recorder: record.NewFakeRecorder(20),
		Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
	}
	newStatus, err := reconciler.initNewStatus(ctx, sbs)
	require.NoError(t, err)
	updateRevision := newStatus.status.UpdateRevision

	sbs.Status = *newStatus.status
	sbs.Status.UpdateRevision = "old-revision"
	CreateSandboxes(t, createSandboxRequest{createAvailableSandboxes: 9}, sbs, k8sClient)

	pending := getBaseSandbox(0, pendingName, updateRevision)
	pending.Name = pendingName
	pending.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sbs, v1alpha1.SandboxSetControllerKind)}
	pending.CreationTimestamp = metav1.Now()
	pending.Status.Phase = v1alpha1.SandboxPending
	pending.Status.Conditions = nil
	CreateSandboxWithStatus(t, k8sClient, pending)

	controllerKey := GetControllerKey(sbs)
	scaleUpExpectation.DeleteExpectations(controllerKey)
	scaleDownExpectation.DeleteExpectations(controllerKey)
	defer scaleUpExpectation.DeleteExpectations(controllerKey)
	defer scaleDownExpectation.DeleteExpectations(controllerKey)
	scaleUpExpectation.ExpectScale(controllerKey, expectations.Create, pendingName)

	traceArmed = true
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)}
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var sandboxList v1alpha1.SandboxList
	require.NoError(t, k8sClient.List(ctx, &sandboxList))
	newRevisionCount := 0
	for i := range sandboxList.Items {
		if sandboxList.Items[i].Labels[v1alpha1.LabelTemplateHash] == updateRevision {
			newRevisionCount++
		}
	}
	assert.Equal(t, 1, newRevisionCount, "observing a pending create after List must not issue a duplicate scale-up")

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var gotSbs v1alpha1.SandboxSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sbs), &gotSbs))
	assert.GreaterOrEqual(t, gotSbs.Status.AvailableReplicas, int32(9), "rollout availability must stay within MaxUnavailable=1")
	assert.Equal(t, int32(10), gotSbs.Status.Replicas)
}

func TestReconcile_FastClaimDoesNotDelayReplenishment(t *testing.T) {
	ctx := t.Context()
	sbs := getSandboxSet(10)
	maxUnavailable := intstrutil.FromInt(1)
	sbs.Spec.ScaleStrategy.MaxUnavailable = &maxUnavailable
	sbs.Spec.UpdateStrategy.MaxUnavailable = &maxUnavailable
	k8sClient := fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&v1alpha1.SandboxSet{}, &v1alpha1.Sandbox{}).
		WithIndex(&v1alpha1.Sandbox{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*v1alpha1.Sandbox); ok {
					obj.SetCreationTimestamp(metav1.Now())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	require.NoError(t, k8sClient.Create(ctx, sbs))
	r := &Reconciler{
		Client: k8sClient, Scheme: testScheme, Recorder: record.NewFakeRecorder(100),
		Codec: serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
	}
	prepared, err := r.initNewStatus(ctx, sbs)
	require.NoError(t, err)
	sbs.Status = *prepared.status
	sbs.Status.UpdateRevision = "old-revision"
	CreateSandboxes(t, createSandboxRequest{createAvailableSandboxes: 9}, sbs, k8sClient)
	key := GetControllerKey(sbs)
	scaleUpExpectation.DeleteExpectations(key)
	scaleDownExpectation.DeleteExpectations(key)
	t.Cleanup(func() {
		scaleUpExpectation.DeleteExpectations(key)
		scaleDownExpectation.DeleteExpectations(key)
	})
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)}
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	var members v1alpha1.SandboxList
	require.NoError(t, k8sClient.List(ctx, &members))
	require.Len(t, members.Items, 10)
	var created *v1alpha1.Sandbox
	for i := range members.Items {
		if members.Items[i].Labels[v1alpha1.LabelTemplateHash] == prepared.status.UpdateRevision {
			require.Nil(t, created)
			created = members.Items[i].DeepCopy()
		}
	}
	require.NotNil(t, created)
	var queue fakePriorityQueue
	(&SandboxEventHandler{}).Create(ctx, event.CreateEvent{Object: created}, &queue)
	require.True(t, scaleUpExpectation.GetExpectations(key)[expectations.Create].Has(created.Name))
	claimed := created.DeepCopy()
	claimed.OwnerReferences = nil
	claimed.Labels[v1alpha1.LabelSandboxIsClaimed] = v1alpha1.True
	claimed.Annotations[v1alpha1.AnnotationOwner] = "claim-user"
	require.NoError(t, k8sClient.Update(ctx, claimed))
	(&SandboxEventHandler{}).Update(ctx, event.UpdateEvent{ObjectOld: created, ObjectNew: claimed}, &queue)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(claimed), claimed))
	before := claimed.DeepCopy()

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.False(t, scaleUpExpectation.GetExpectations(key)[expectations.Create].Has(claimed.Name))
	require.NoError(t, k8sClient.List(ctx, &members,
		client.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(sbs.UID)}))
	require.Len(t, members.Items, 10, "the first reconcile after claim must replenish the pool")
	for range 2 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.NoError(t, k8sClient.List(ctx, &members,
		client.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(sbs.UID)}))
	require.Len(t, members.Items, 10, "a fast claim must trigger immediate replenishment without duplicate creates")
	var current v1alpha1.SandboxSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sbs), &current))
	require.Equal(t, int32(10), current.Status.Replicas)
	require.Equal(t, int32(9), current.Status.AvailableReplicas)
	var after v1alpha1.Sandbox
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(claimed), &after))
	require.Equal(t, *before, after, "replenishment must not modify or delete the claimed Sandbox")
}

func TestGroupAllSandboxes_ExpectedCreatesOutsideSnapshot(t *testing.T) {
	readErr := fmt.Errorf("cache read failed")
	for _, tt := range []struct {
		name     string
		listed   bool
		missing  bool
		ownerUID types.UID
		readErr  error
		cleared  bool
	}{
		{name: "listed create is observed", listed: true, ownerUID: "123456789", cleared: true},
		{name: "owned create omitted by stale List stays pending", ownerUID: "123456789"},
		{name: "cache miss stays pending", missing: true},
		{name: "released create is observed", cleared: true},
		{name: "transferred create is observed", ownerUID: "other-set-uid", cleared: true},
		{name: "unexpected Get error is returned", readErr: readErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			sbs := getSandboxSet(1)
			created := getBaseSandbox(0, "expected-", "revision")
			created.Status.Phase = v1alpha1.SandboxPending
			if tt.ownerUID != "" {
				owner := sbs.DeepCopy()
				owner.UID = tt.ownerUID
				created.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, v1alpha1.SandboxSetControllerKind)}
			}
			base := NewClient().(client.WithWatch)
			if !tt.missing {
				require.NoError(t, base.Create(ctx, created))
			}
			gets := 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := c.List(ctx, list, opts...); err != nil {
						return err
					}
					if boxes, ok := list.(*v1alpha1.SandboxList); ok && !tt.listed {
						boxes.Items = nil
					}
					return nil
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gets++
					if tt.readErr != nil {
						return tt.readErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			key := GetControllerKey(sbs)
			scaleUpExpectation.DeleteExpectations(key)
			scaleDownExpectation.DeleteExpectations(key)
			t.Cleanup(func() {
				scaleUpExpectation.DeleteExpectations(key)
				scaleDownExpectation.DeleteExpectations(key)
			})
			scaleUpExpectation.ExpectScale(key, expectations.Create, created.Name)
			r := &Reconciler{Client: c}
			_, err := r.groupAllSandboxes(ctx, sbs)
			if tt.readErr != nil {
				require.ErrorIs(t, err, tt.readErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, !tt.cleared, scaleUpExpectation.GetExpectations(key)[expectations.Create].Has(created.Name))
			if tt.listed {
				require.Zero(t, gets)
			} else {
				require.Equal(t, 1, gets)
			}
		})
	}
}

func TestGroupAllSandboxes_ObservesDeleteExpectationsFromSnapshot(t *testing.T) {
	utestutils.InitLogOutput()
	ctx := t.Context()
	sbs := getSandboxSet(1)
	k8sClient := NewClient()
	require.NoError(t, k8sClient.Create(ctx, sbs))
	CreateSandboxes(t, createSandboxRequest{createAvailableSandboxes: 1}, sbs, k8sClient)

	var sandboxList v1alpha1.SandboxList
	require.NoError(t, k8sClient.List(ctx, &sandboxList))
	require.Len(t, sandboxList.Items, 1)
	presentName := sandboxList.Items[0].Name

	controllerKey := GetControllerKey(sbs)
	scaleDownExpectation.DeleteExpectations(controllerKey)
	defer scaleDownExpectation.DeleteExpectations(controllerKey)
	scaleDownExpectation.ExpectScale(controllerKey, expectations.Delete, presentName)
	scaleDownExpectation.ExpectScale(controllerKey, expectations.Delete, "already-deleted")

	r := &Reconciler{Client: k8sClient}
	_, err := r.groupAllSandboxes(ctx, sbs)
	require.NoError(t, err)

	satisfied, _, dirty := scaleDownExpectation.SatisfiedExpectations(controllerKey)
	assert.False(t, satisfied, "a deletion still present in the List snapshot must stay pending")
	assert.Equal(t, []string{presentName}, dirty[expectations.Delete])
}

func TestReconcile_ScaleDown(t *testing.T) {
	utestutils.InitLogOutput()
	tests := []struct {
		name         string
		replicas     int32
		request      createSandboxRequest
		expectEvents []string
		expectError  bool
		checkFunc    func(t *testing.T, sandboxes []v1alpha1.Sandbox)
		preSetup     func(sbs *v1alpha1.SandboxSet)
	}{
		{
			name:     "scale down available sandboxes",
			replicas: 0,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
			},
			expectEvents: []string{EventSandboxScaledDown},
			checkFunc: func(t *testing.T, sandboxes []v1alpha1.Sandbox) {
				assert.Equal(t, 0, len(sandboxes))
			},
		},
		{
			name:     "scale down creating sandboxes",
			replicas: 0,
			request: createSandboxRequest{
				createCreatingSandboxes: 1,
			},
			expectEvents: []string{EventSandboxScaledDown},
			checkFunc: func(t *testing.T, sandboxes []v1alpha1.Sandbox) {
				assert.Equal(t, 0, len(sandboxes))
			},
		},
		{
			name:     "not delete running sandboxes",
			replicas: 0,
			request: createSandboxRequest{
				createRunningSandboxes: 1,
			},
			checkFunc: func(t *testing.T, sandboxes []v1alpha1.Sandbox) {
				assert.Equal(t, 1, len(sandboxes))
			},
			expectEvents: []string{},
		},
		{
			name:     "scale down mixed sandboxes (creating first)",
			replicas: 1,
			request: createSandboxRequest{
				createAvailableSandboxes: 2,
				createCreatingSandboxes:  2,
			},
			expectEvents: []string{EventSandboxScaledDown, EventSandboxScaledDown, EventSandboxScaledDown},
			checkFunc: func(t *testing.T, sandboxes []v1alpha1.Sandbox) {
				assert.Equal(t, 1, len(sandboxes))
				// available left
				assert.True(t, strings.HasPrefix(sandboxes[0].Name, "available"))
			},
			preSetup: func(sbs *v1alpha1.SandboxSet) {
				// Set UpdateRevision so that created sandboxes match the expected revision
				sbs.Status.UpdateRevision = "6b86f949c"
			},
		},
		{
			name:     "scale down skips locked sandboxes",
			replicas: 0,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
				lockedOwner:              "agent-user",
			},
			checkFunc: func(t *testing.T, sandboxes []v1alpha1.Sandbox) {
				assert.Equal(t, 1, len(sandboxes))
			},
			expectError: true,
		},
		{
			name:     "scale down manager-owned locked sandboxes",
			replicas: 0,
			request: createSandboxRequest{
				createAvailableSandboxes: 1,
				lockedOwner:              ownerManagerScaleDown,
			},
			checkFunc: func(t *testing.T, sandboxes []v1alpha1.Sandbox) {
				assert.Equal(t, 0, len(sandboxes))
			},
			expectEvents: []string{EventSandboxScaledDown},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k8sClient := NewClient()
			eventRecorder := record.NewFakeRecorder(10)
			reconciler := &Reconciler{
				Client:   k8sClient,
				Scheme:   testScheme,
				Recorder: eventRecorder,
				Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
			}
			sbs := getSandboxSet(tt.replicas)
			// Run preSetup if provided (e.g., to set UpdateRevision before creating sandboxes)
			if tt.preSetup != nil {
				tt.preSetup(sbs)
			}
			assert.NoError(t, k8sClient.Create(ctx, sbs))
			CreateSandboxes(t, tt.request, sbs, k8sClient)

			scaleUpExpectation.DeleteExpectations(GetControllerKey(sbs))
			scaleDownExpectation.DeleteExpectations(GetControllerKey(sbs))
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			sandboxes := &v1alpha1.SandboxList{}
			assert.NoError(t, k8sClient.List(ctx, sandboxes))
			tt.checkFunc(t, sandboxes.Items)
			CheckAllEvents(t, eventRecorder, tt.expectEvents)
		})
	}
}

func TestReconcile_ScaleDown_RecycledFirst(t *testing.T) {
	utestutils.InitLogOutput()
	ctx := context.Background()
	k8sClient := NewClient()
	eventRecorder := record.NewFakeRecorder(10)
	reconciler := &Reconciler{
		Client:   k8sClient,
		Scheme:   testScheme,
		Recorder: eventRecorder,
		Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
	}
	sbs := getSandboxSet(1)
	assert.NoError(t, k8sClient.Create(ctx, sbs))

	// Compute the real template hash to match what the reconciler will produce.
	spec, err := reconciler.buildSandboxTemplateSpec(ctx, sbs)
	require.NoError(t, err)
	hash, err := computeRevisionHash(spec)
	require.NoError(t, err)

	ownerRef := []metav1.OwnerReference{*metav1.NewControllerRef(sbs, v1alpha1.SandboxSetControllerKind)}
	makeAvailable := func(name string, recycledCount int32) *v1alpha1.Sandbox {
		sbx := getBaseSandbox(0, name, hash)
		sbx.Name = name
		sbx.Status.Phase = v1alpha1.SandboxRunning
		sbx.Status.PodInfo.PodIP = "1.2.3.4"
		sbx.Status.Conditions = []metav1.Condition{
			{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
		}
		sbx.Status.RecycledCount = recycledCount
		sbx.OwnerReferences = ownerRef
		return sbx
	}

	fresh := makeAvailable("fresh-0", 0)
	recycled := makeAvailable("recycled-1", 2)
	CreateSandboxWithStatus(t, k8sClient, fresh)
	CreateSandboxWithStatus(t, k8sClient, recycled)

	scaleUpExpectation.DeleteExpectations(GetControllerKey(sbs))
	scaleDownExpectation.DeleteExpectations(GetControllerKey(sbs))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
	assert.NoError(t, err)

	sandboxes := &v1alpha1.SandboxList{}
	assert.NoError(t, k8sClient.List(ctx, sandboxes))
	require.Len(t, sandboxes.Items, 1)
	assert.Equal(t, "fresh-0", sandboxes.Items[0].Name, "recycled sandbox should be deleted first, fresh one kept")
}

func testReconcileScaleDownPriorityHelper(t *testing.T, useUpdatedHash bool) {
	utestutils.InitLogOutput()
	ctx := context.Background()
	k8sClient := NewClient()
	eventRecorder := record.NewFakeRecorder(10)
	reconciler := &Reconciler{
		Client:   k8sClient,
		Scheme:   testScheme,
		Recorder: eventRecorder,
		Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
	}
	sbs := getSandboxSet(1)
	assert.NoError(t, k8sClient.Create(ctx, sbs))

	spec, err := reconciler.buildSandboxTemplateSpec(ctx, sbs)
	require.NoError(t, err)
	updatedHash, err := computeRevisionHash(spec)
	require.NoError(t, err)

	var hash string
	if useUpdatedHash {
		hash = updatedHash
	} else {
		hash = "old-hash"
	}

	ownerRef := []metav1.OwnerReference{*metav1.NewControllerRef(sbs, v1alpha1.SandboxSetControllerKind)}

	// Priority 0: Pending
	pending := getBaseSandbox(0, "pending-", hash)
	pending.Name = "pending-0"
	pending.Status.Phase = v1alpha1.SandboxPending
	pending.OwnerReferences = ownerRef
	CreateSandboxWithStatus(t, k8sClient, pending)

	// Priority 1: Recycled (Available with recycledCount > 0)
	recycled := getBaseSandbox(0, "recycled-", hash)
	recycled.Name = "recycled-0"
	recycled.Status.Phase = v1alpha1.SandboxRunning
	recycled.Status.PodInfo.PodIP = "1.2.3.4"
	recycled.Status.Conditions = []metav1.Condition{
		{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
	}
	recycled.Status.RecycledCount = 2
	recycled.OwnerReferences = ownerRef
	CreateSandboxWithStatus(t, k8sClient, recycled)

	// Priority 2: Running but not Ready
	notReady := getBaseSandbox(0, "notready-", hash)
	notReady.Name = "notready-0"
	notReady.Status.Phase = v1alpha1.SandboxRunning
	notReady.Status.PodInfo.PodIP = "1.2.3.5"
	notReady.Status.Conditions = []metav1.Condition{
		{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse},
	}
	notReady.OwnerReferences = ownerRef
	CreateSandboxWithStatus(t, k8sClient, notReady)

	// Priority 3: Available fresh
	fresh := getBaseSandbox(0, "fresh-", hash)
	fresh.Name = "fresh-0"
	fresh.Status.Phase = v1alpha1.SandboxRunning
	fresh.Status.PodInfo.PodIP = "1.2.3.6"
	fresh.Status.Conditions = []metav1.Condition{
		{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
	}
	fresh.Status.RecycledCount = 0
	fresh.OwnerReferences = ownerRef
	CreateSandboxWithStatus(t, k8sClient, fresh)

	scaleUpExpectation.DeleteExpectations(GetControllerKey(sbs))
	scaleDownExpectation.DeleteExpectations(GetControllerKey(sbs))
	_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
	assert.NoError(t, err)

	sandboxes := &v1alpha1.SandboxList{}
	assert.NoError(t, k8sClient.List(ctx, sandboxes))
	require.Len(t, sandboxes.Items, 1)
	assert.Equal(t, "fresh-0", sandboxes.Items[0].Name, "pending, recycled, and not-ready should be deleted; fresh available kept")
}

func TestReconcile_ScaleDown_Priority(t *testing.T) {
	testReconcileScaleDownPriorityHelper(t, true)
}

func TestReconcile_ScaleDown_OldCandidates_Priority(t *testing.T) {
	testReconcileScaleDownPriorityHelper(t, false)
}

func TestCompareScaleDownPriority(t *testing.T) {
	makeSandbox := func(phase v1alpha1.SandboxPhase, ready bool, recycledCount int32) *v1alpha1.Sandbox {
		readyStatus := metav1.ConditionFalse
		if ready {
			readyStatus = metav1.ConditionTrue
		}
		return &v1alpha1.Sandbox{
			Status: v1alpha1.SandboxStatus{
				Phase:         phase,
				RecycledCount: recycledCount,
				Conditions: []metav1.Condition{
					{Type: string(v1alpha1.SandboxConditionReady), Status: readyStatus},
				},
			},
		}
	}

	tests := []struct {
		name     string
		a, b     *v1alpha1.Sandbox
		wantSign int // -1: a first, 0: equal, 1: b first
	}{
		{
			name:     "pending before recycled",
			a:        makeSandbox(v1alpha1.SandboxPending, false, 0),
			b:        makeSandbox(v1alpha1.SandboxRunning, true, 3),
			wantSign: -1,
		},
		{
			name:     "recycled before running-not-ready",
			a:        makeSandbox(v1alpha1.SandboxRunning, true, 1),
			b:        makeSandbox(v1alpha1.SandboxRunning, false, 0),
			wantSign: -1,
		},
		{
			name:     "running-not-ready before fresh",
			a:        makeSandbox(v1alpha1.SandboxRunning, false, 0),
			b:        makeSandbox(v1alpha1.SandboxRunning, true, 0),
			wantSign: -1,
		},
		{
			name:     "higher recycledCount first among recycled",
			a:        makeSandbox(v1alpha1.SandboxRunning, true, 5),
			b:        makeSandbox(v1alpha1.SandboxRunning, true, 2),
			wantSign: -1,
		},
		{
			name:     "equal recycledCount among recycled",
			a:        makeSandbox(v1alpha1.SandboxRunning, true, 3),
			b:        makeSandbox(v1alpha1.SandboxRunning, true, 3),
			wantSign: 0,
		},
		{
			name:     "both fresh are equal",
			a:        makeSandbox(v1alpha1.SandboxRunning, true, 0),
			b:        makeSandbox(v1alpha1.SandboxRunning, true, 0),
			wantSign: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := compareScaleDownPriority(tt.a, tt.b)
			switch {
			case tt.wantSign < 0:
				assert.Negative(t, got, "expected a before b")
			case tt.wantSign > 0:
				assert.Positive(t, got, "expected b before a")
			default:
				assert.Zero(t, got, "expected equal priority")
			}
		})
	}
}

func TestSandboxSetReconcile_WithVolumeClaimTemplates(t *testing.T) {
	type Case struct {
		name              string
		getSandboxSet     func() *v1alpha1.SandboxSet
		replicas          int32
		expectedSandboxes int32
		expectedPVCs      int
		expectedPVCsFn    func(*testing.T, []corev1.PersistentVolumeClaim)
	}

	cases := []Case{
		{
			name: "sandboxset with volume claim templates creates sandboxes with PVC templates",
			getSandboxSet: func() *v1alpha1.SandboxSet {
				sbs := getSandboxSet(2)
				maxUnavailable := intstrutil.FromString("100%")
				sbs.Spec.ScaleStrategy.MaxUnavailable = &maxUnavailable
				sbs.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "www",
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse("1Gi"),
								},
							},
						},
					},
				}
				return sbs
			},
			replicas:          2,
			expectedSandboxes: 2,
			expectedPVCs:      0,
			expectedPVCsFn: func(t *testing.T, pvcs []corev1.PersistentVolumeClaim) {
				assert.Equal(t, 0, len(pvcs), "SandboxSet controller should not create PVCs directly")
			},
		},
	}

	for _, cs := range cases {
		t.Run(cs.name, func(t *testing.T) {
			ctx := context.Background()
			k8sClient := NewClient()

			sbs := cs.getSandboxSet()
			sbs.Spec.Replicas = cs.replicas
			eventRecorder := record.NewFakeRecorder(10)
			reconciler := &Reconciler{
				Client:   k8sClient,
				Scheme:   testScheme,
				Recorder: eventRecorder,
				Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
			}

			assert.NoError(t, k8sClient.Create(ctx, sbs))
			newStatus, err := reconciler.initNewStatus(ctx, sbs)
			assert.NoError(t, err)
			sbs.Status = *newStatus.status

			// First reconcile to create sandboxes
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
			assert.NoError(t, err)

			// Check that sandboxes were created with volume claim templates
			sandboxList := &v1alpha1.SandboxList{}
			err = k8sClient.List(ctx, sandboxList, client.InNamespace(sbs.Namespace))
			assert.NoError(t, err)
			assert.Equal(t, int(cs.expectedSandboxes), len(sandboxList.Items))

			// Verify that each sandbox has the volume claim templates
			for _, sbx := range sandboxList.Items {
				assert.Equal(t, len(sbs.Spec.VolumeClaimTemplates), len(sbx.Spec.VolumeClaimTemplates))
				// Check that templates are correctly propagated
				for i, expectedTemplate := range sbs.Spec.VolumeClaimTemplates {
					actualTemplate := sbx.Spec.VolumeClaimTemplates[i]
					assert.Equal(t, expectedTemplate.Name, actualTemplate.Name)
					assert.Equal(t, expectedTemplate.Spec.AccessModes, actualTemplate.Spec.AccessModes)
				}
			}

			// List PVCs (should be 0 as Sandbox controller hasn't run)
			pvcList := &corev1.PersistentVolumeClaimList{}
			err = k8sClient.List(ctx, pvcList, client.InNamespace(sbs.Namespace))
			assert.NoError(t, err)
			assert.Equal(t, cs.expectedPVCs, len(pvcList.Items))

			// Run additional validation
			if cs.expectedPVCsFn != nil {
				cs.expectedPVCsFn(t, pvcList.Items)
			}
		})
	}
}

func TestCalculateScaleDelta(t *testing.T) {
	// Helper function to create pointer to IntOrString
	intOrStringPtr := func(ios intstrutil.IntOrString) *intstrutil.IntOrString {
		return &ios
	}

	tests := []struct {
		name           string
		replicas       int32
		statusReplicas int32
		failed         int
		timedOut       int
		dirtyCreates   int
		maxUnavailable *intstrutil.IntOrString
		expectedDelta  int
		description    string
	}{
		{
			name:           "scale up 10, no MaxUnavailable uses default 100%",
			replicas:       10,
			statusReplicas: 0,
			maxUnavailable: nil,
			expectedDelta:  10,
			description:    "should allow full scale up when MaxUnavailable is not set (default 100%)",
		},
		{
			name:           "default MaxUnavailable subtracts startup blockers",
			replicas:       10,
			statusReplicas: 2,
			failed:         1,
			timedOut:       1,
			maxUnavailable: nil,
			expectedDelta:  8,
			description:    "default 100% of 10 minus 2 startup blockers leaves 8",
		},
		{
			name:           "scale up 10, MaxUnavailable=3",
			replicas:       10,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(3)),
			expectedDelta:  3,
			description:    "should limit scale up to MaxUnavailable value",
		},
		{
			name:           "scale up 5 (from 2 to 7), MaxUnavailable=3",
			replicas:       7,
			statusReplicas: 2,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(3)),
			expectedDelta:  3,
			description:    "should limit scale up delta to MaxUnavailable",
		},
		{
			name:           "scale up 3, MaxUnavailable=5 (delta < maxUnavailable)",
			replicas:       3,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(5)),
			expectedDelta:  3,
			description:    "should return actual delta when it's less than MaxUnavailable",
		},
		{
			name:           "scale up 10, MaxUnavailable=50%",
			replicas:       10,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromString("50%")),
			expectedDelta:  5,
			description:    "should calculate percentage-based MaxUnavailable (50% of 10 = 5)",
		},
		{
			name:           "scale up 20, MaxUnavailable=30%",
			replicas:       20,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromString("30%")),
			expectedDelta:  6,
			description:    "should calculate percentage-based MaxUnavailable (30% of 20 = 6)",
		},
		{
			name:           "scale up 6 (from 4 to 10), MaxUnavailable=20%",
			replicas:       10,
			statusReplicas: 4,
			maxUnavailable: intOrStringPtr(intstrutil.FromString("20%")),
			expectedDelta:  2,
			description:    "should limit to 20% of target replicas (20% of 10 = 2)",
		},
		{
			name:           "MaxUnavailable=0, should block scale up",
			replicas:       5,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(0)),
			expectedDelta:  0,
			description:    "should not allow any scale up when MaxUnavailable is 0",
		},
		{
			name:           "MaxUnavailable=1, scale up 1 at a time",
			replicas:       5,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(1)),
			expectedDelta:  1,
			description:    "should only scale up 1 sandbox at a time",
		},
		{
			name:           "no scaling needed (replicas match)",
			replicas:       5,
			statusReplicas: 5,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(3)),
			expectedDelta:  0,
			description:    "should return 0 when no scaling is needed",
		},
		{
			name:           "scale down (negative delta), MaxUnavailable should not apply",
			replicas:       3,
			statusReplicas: 7,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(2)),
			expectedDelta:  -4,
			description:    "MaxUnavailable should not limit scale down operations",
		},
		{
			name:           "scale down without MaxUnavailable",
			replicas:       2,
			statusReplicas: 5,
			maxUnavailable: nil,
			expectedDelta:  -3,
			description:    "should return negative delta for scale down",
		},
		{
			name:           "large scale up with MaxUnavailable=100%",
			replicas:       100,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromString("100%")),
			expectedDelta:  100,
			description:    "100% MaxUnavailable should allow full scale up",
		},
		{
			name:           "small percentage MaxUnavailable (10% of 100 = 10)",
			replicas:       100,
			statusReplicas: 0,
			maxUnavailable: intOrStringPtr(intstrutil.FromString("10%")),
			expectedDelta:  10,
			description:    "should calculate 10% of 100 replicas correctly",
		},
		{
			name:           "edge case: MaxUnavailable=1, scale up from 99 to 100",
			replicas:       100,
			statusReplicas: 99,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(1)),
			expectedDelta:  1,
			description:    "should scale up 1 sandbox when delta equals MaxUnavailable",
		},
		{
			name:           "MaxUnavailable subtracts startup blockers",
			replicas:       10,
			statusReplicas: 3,
			failed:         2,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(5)),
			expectedDelta:  3,
			description:    "should subtract startup blockers from MaxUnavailable (5-2=3)",
		},
		{
			name:           "MaxUnavailable becomes negative after subtracting startup blockers",
			replicas:       10,
			statusReplicas: 5,
			failed:         3,
			timedOut:       2,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(3)),
			expectedDelta:  0,
			description:    "should set to 0 when MaxUnavailable - blockers < 0 (3-5=-2, set to 0)",
		},
		{
			name:           "percentage MaxUnavailable subtracts startup blockers",
			replicas:       10,
			statusReplicas: 4,
			failed:         1,
			timedOut:       1,
			maxUnavailable: intOrStringPtr(intstrutil.FromString("50%")),
			expectedDelta:  3,
			description:    "50% of 10 is 5, minus 2 blockers leaves 3",
		},
		{
			name:           "zero delta when startup blockers reach MaxUnavailable",
			replicas:       10,
			statusReplicas: 6,
			failed:         1,
			timedOut:       1,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(2)),
			expectedDelta:  0,
			description:    "MaxUnavailable=2 and 2 startup blockers, so no more should be created",
		},
		{
			name:           "healthy unavailable sandboxes do not reduce budget",
			replicas:       5,
			statusReplicas: 3,
			failed:         0,
			timedOut:       0,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(2)),
			expectedDelta:  2,
			description:    "healthy Creating sandboxes should not consume the scale-up budget",
		},
		{
			name:           "healthy unavailable ignored while blockers counted",
			replicas:       10,
			statusReplicas: 6,
			failed:         1,
			timedOut:       1,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(4)),
			expectedDelta:  2,
			description:    "only failed and timed-out blockers reduce the budget",
		},
		{
			name:           "dirty scale-up creations reduce budget",
			replicas:       10,
			statusReplicas: 2,
			dirtyCreates:   2,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(3)),
			expectedDelta:  1,
			description:    "unobserved creations charge the budget (3-2=1)",
		},
		{
			name:           "dirty scale-up creations exhaust budget",
			replicas:       10,
			statusReplicas: 2,
			dirtyCreates:   2,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(2)),
			expectedDelta:  0,
			description:    "no headroom left when dirty creations equal MaxUnavailable",
		},
		{
			name:           "dirty creations combined with startup blockers",
			replicas:       10,
			statusReplicas: 4,
			failed:         1,
			timedOut:       1,
			dirtyCreates:   2,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(6)),
			expectedDelta:  2,
			description:    "failed, timed-out, and dirty creations all charge the budget (6-4=2)",
		},
		{
			name:           "healthy creating free while dirty creations charged",
			replicas:       10,
			statusReplicas: 5,
			dirtyCreates:   1,
			maxUnavailable: intOrStringPtr(intstrutil.FromInt(3)),
			expectedDelta:  2,
			description:    "observed healthy Creating sandboxes stay free; only dirty creations charge (3-1=2)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sbs := getSandboxSet(tt.replicas)
			if tt.maxUnavailable != nil {
				sbs.Spec.ScaleStrategy = v1alpha1.SandboxSetScaleStrategy{
					MaxUnavailable: tt.maxUnavailable,
				}
			}

			status := &v1alpha1.SandboxSetStatus{
				Replicas: tt.statusReplicas,
			}

			delta := calculateScaleDelta(t.Context(), sbs, status, startupBlockers{Failed: tt.failed, TimedOut: tt.timedOut, DirtyCreates: tt.dirtyCreates})
			assert.Equal(t, tt.expectedDelta, delta, tt.description)

			// Additional validations
			if tt.replicas > tt.statusReplicas {
				// Scale up case
				assert.GreaterOrEqual(t, delta, 0, "delta should be non-negative for scale up")
				assert.LessOrEqual(t, delta, int(tt.replicas-tt.statusReplicas),
					"delta should not exceed the required scale up amount")
			} else if tt.replicas < tt.statusReplicas {
				// Scale down case: MaxUnavailable should not affect scale down
				assert.Equal(t, int(tt.replicas-tt.statusReplicas), delta,
					"scale down should return the full negative delta")
			}
		})
	}
}

// TestReconciler_createSandbox covers the SandboxTemplate resolution branch
// introduced in createSandbox: when spec.templateRef is set, the controller
// must Get the referenced SandboxTemplate, materialize its PodTemplateSpec
// and metadata onto the new Sandbox, or surface the Get error as a Warning
// event when the template is missing.
func TestReconciler_createSandbox(t *testing.T) {
	utestutils.InitLogOutput()

	mkSBS := func(name string, ref *v1alpha1.SandboxTemplateRef, inline *corev1.PodTemplateSpec) *v1alpha1.SandboxSet {
		return &v1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				UID:       types.UID("uid-" + name),
			},
			Spec: v1alpha1.SandboxSetSpec{
				Replicas:    1,
				TemplateRef: ref,
				EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
					Template: inline,
				},
			},
		}
	}

	tests := []struct {
		name             string
		sbs              *v1alpha1.SandboxSet
		existingTemplate *v1alpha1.SandboxTemplate
		wantErr          string
		wantWarning      bool
		checkSandbox     func(t *testing.T, sbx *v1alpha1.Sandbox)
	}{
		{
			name: "inline template creates sandbox successfully",
			sbs: mkSBS("inline-sbs", nil, &corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "inline"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "img:v1"}}},
			}),
			checkSandbox: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.Equal(t, "inline", sbx.Labels["app"])
				assert.Equal(t, "inline-sbs", sbx.Labels[v1alpha1.LabelSandboxTemplate])
			},
		},
		{
			name: "inline template takes precedence over templateRef",
			sbs: mkSBS("inline-priority-sbs", &v1alpha1.SandboxTemplateRef{Name: "missing"}, &corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "inline-priority"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "inline:v1"}}},
			}),
			checkSandbox: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.Equal(t, "inline-priority", sbx.Labels["app"])
				assert.Equal(t, "inline-priority-sbs", sbx.Labels[v1alpha1.LabelSandboxTemplate])
				assert.Equal(t, "inline:v1", sbx.Spec.Template.Spec.Containers[0].Image)
			},
		},
		{
			name: "templateRef resolved successfully and labels inherited",
			sbs:  mkSBS("ref-sbs", &v1alpha1.SandboxTemplateRef{Name: "tpl-ok"}, nil),
			existingTemplate: &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "tpl-ok", Namespace: "default"},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels:      map[string]string{"app": "from-tpl"},
							Annotations: map[string]string{"source": "tpl"},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "img:v1"}}},
					},
				},
			},
			checkSandbox: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.Equal(t, "from-tpl", sbx.Labels["app"])
				assert.Equal(t, "tpl", sbx.Annotations["source"])
				assert.Equal(t, "tpl-ok", sbx.Labels[v1alpha1.LabelSandboxTemplate])
				require.NotNil(t, sbx.Spec.Template)
				assert.Equal(t, "img:v1", sbx.Spec.Template.Spec.Containers[0].Image)
				assert.Equal(t, "ref-sbs", sbx.Spec.Template.Labels[v1alpha1.LabelSandboxPool])
				assert.Equal(t, "tpl-ok", sbx.Spec.Template.Labels[v1alpha1.LabelSandboxTemplate])
			},
		},
		{
			name: "templateRef without pod template returns error and emits warning",
			sbs:  mkSBS("empty-sbs", &v1alpha1.SandboxTemplateRef{Name: "empty"}, nil),
			existingTemplate: &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "empty", Namespace: "default"},
			},
			wantErr:     "sandbox template default/empty has no pod template",
			wantWarning: true,
		},
		{
			name:        "templateRef not found returns error and emits warning",
			sbs:         mkSBS("missing-sbs", &v1alpha1.SandboxTemplateRef{Name: "does-not-exist"}, nil),
			wantErr:     "failed to resolve sandbox template",
			wantWarning: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			k8sClient := NewClient()
			if tt.existingTemplate != nil {
				assert.NoError(t, k8sClient.Create(ctx, tt.existingTemplate))
			}
			eventRecorder := record.NewFakeRecorder(10)
			reconciler := &Reconciler{
				Client:   k8sClient,
				Scheme:   testScheme,
				Recorder: eventRecorder,
				Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
			}

			sbx, err := reconciler.createSandbox(ctx, tt.sbs, "rev-1")

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, sbx)
			} else {
				require.NoError(t, err)
				require.NotNil(t, sbx)
				assert.Equal(t, "rev-1", sbx.Labels[v1alpha1.LabelTemplateHash])
				assert.Equal(t, tt.sbs.Namespace, sbx.Namespace)
				// Controller owner ref should be set.
				var foundOwner bool
				for _, ref := range sbx.OwnerReferences {
					if ref.UID == tt.sbs.UID && ref.Controller != nil && *ref.Controller {
						foundOwner = true
					}
				}
				assert.True(t, foundOwner, "sandbox must have SandboxSet as controller owner")
				if tt.checkSandbox != nil {
					tt.checkSandbox(t, sbx)
				}
			}

			if tt.wantWarning {
				select {
				case evt := <-eventRecorder.Events:
					assert.Contains(t, evt, "Warning")
					assert.Contains(t, evt, EventCreateSandboxFailed)
				default:
					t.Errorf("expected a warning event but got none")
				}
			}
		})
	}
}

func TestSandboxTemplateToSandboxSets(t *testing.T) {
	newSandboxSet := func(namespace, name string, templateRef *v1alpha1.SandboxTemplateRef) *v1alpha1.SandboxSet {
		return &v1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: v1alpha1.SandboxSetSpec{
				TemplateRef: templateRef,
			},
		}
	}
	tpl := &v1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "my-template"}}

	tests := []struct {
		name     string
		objs     []client.Object
		listErr  error
		expected []ctrl.Request
	}{
		{
			name: "enqueue sandboxsets referencing the template",
			objs: []client.Object{
				newSandboxSet("default", "pool-a", &v1alpha1.SandboxTemplateRef{Name: "my-template"}),
				newSandboxSet("default", "pool-b", &v1alpha1.SandboxTemplateRef{Name: "my-template"}),
			},
			expected: []ctrl.Request{
				{NamespacedName: types.NamespacedName{Namespace: "default", Name: "pool-a"}},
				{NamespacedName: types.NamespacedName{Namespace: "default", Name: "pool-b"}},
			},
		},
		{
			name: "skip other templates, inline templates and other namespaces",
			objs: []client.Object{
				newSandboxSet("default", "other-ref", &v1alpha1.SandboxTemplateRef{Name: "other-template"}),
				newSandboxSet("default", "inline", nil),
				newSandboxSet("other", "other-ns", &v1alpha1.SandboxTemplateRef{Name: "my-template"}),
			},
			expected: []ctrl.Request{},
		},
		{
			name: "enqueue nothing when listing sandboxsets fails",
			objs: []client.Object{
				newSandboxSet("default", "pool-a", &v1alpha1.SandboxTemplateRef{Name: "my-template"}),
			},
			listErr: fmt.Errorf("list failed"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(testScheme).
				WithObjects(tt.objs...).
				WithIndex(&v1alpha1.SandboxSet{}, fieldindex.IndexNameForSandboxSetTemplateRef, fieldindex.SandboxSetTemplateRefIndexFunc).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if tt.listErr != nil {
							return tt.listErr
						}
						return c.List(ctx, list, opts...)
					},
				}).
				Build()
			r := &Reconciler{Client: c}
			assert.ElementsMatch(t, tt.expected, r.sandboxTemplateToSandboxSets(context.Background(), tpl))
		})
	}
}

// The scale-up count must include each sandbox exactly once, whether the
// listed sandboxes or the dirty creates read from the expectations contain it.
// The first case reproduces the over-create; the others guard against counting
// a listed create twice or letting it block scale-down or requeue.
func TestReconcile_DirtyCreatesCountedOnce(t *testing.T) {
	utestutils.InitLogOutput()
	tests := []struct {
		name     string
		replicas int32
		// observeDuringList hides available-1 from the List and observes its
		// create, as the event handler does when the cache delivers the sandbox
		// after the reconciler listed.
		observeDuringList bool
		// pendingCreate is another expected create, either not in the cache yet or
		// one of the failed sandboxes.
		pendingCreate  string
		createFailed   int32
		oldRevision    bool
		expectTotal    int
		expectReplicas int32
		expectRequeue  bool
	}{
		{
			name:              "create observed during the list is still counted",
			replicas:          2,
			observeDuringList: true,
			expectTotal:       2,
			expectReplicas:    2,
		},
		{
			name:              "create observed during the list blocks scale down",
			replicas:          1,
			observeDuringList: true,
			expectTotal:       2,
			expectReplicas:    2,
		},
		{
			name:              "create observed during the list delays rolling update until the next reconcile",
			replicas:          2,
			observeDuringList: true,
			oldRevision:       true,
			expectTotal:       2,
			expectReplicas:    2,
		},
		{
			name:           "listed dirty create is counted once",
			replicas:       3,
			expectTotal:    3,
			expectReplicas: 2,
		},
		{
			name:           "listed dirty create is not counted twice on scale down",
			replicas:       1,
			expectTotal:    1,
			expectReplicas: 2,
		},
		{
			name:           "unlisted dirty create is counted once",
			replicas:       4,
			pendingCreate:  "pending-0",
			expectTotal:    3,
			expectReplicas: 3,
			expectRequeue:  true,
		},
		{
			name:           "listed dead create is not counted",
			replicas:       2,
			pendingCreate:  "failed-2",
			createFailed:   1,
			expectTotal:    2,
			expectReplicas: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			var hideDuringList, controllerKey string
			k8sClient := fake.NewClientBuilder().WithScheme(testScheme).
				WithStatusSubresource(&v1alpha1.SandboxSet{}, &v1alpha1.Sandbox{}).
				WithLists(&v1alpha1.SandboxSetList{}, &v1alpha1.SandboxList{}).
				WithIndex(&v1alpha1.Sandbox{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						sbxList, ok := list.(*v1alpha1.SandboxList)
						if !ok || hideDuringList == "" {
							return nil
						}
						kept := sbxList.Items[:0]
						for _, sbx := range sbxList.Items {
							if sbx.Name != hideDuringList {
								kept = append(kept, sbx)
							}
						}
						sbxList.Items = kept
						scaleUpExpectation.ObserveScale(controllerKey, expectations.Create, hideDuringList)
						hideDuringList = ""
						return nil
					},
				}).
				Build()

			sbs := getSandboxSet(tt.replicas)
			maxUnavailable := intstrutil.FromString("100%")
			sbs.Spec.ScaleStrategy.MaxUnavailable = &maxUnavailable
			if tt.oldRevision {
				// Permit rollout deletion even while the list omits one replica.
				sbs.Spec.UpdateStrategy.MaxUnavailable = &maxUnavailable
			}
			require.NoError(t, k8sClient.Create(ctx, sbs))
			reconciler := &Reconciler{
				Client:   k8sClient,
				Scheme:   testScheme,
				Recorder: record.NewFakeRecorder(10),
				Codec:    serializer.NewCodecFactory(testScheme).LegacyCodec(v1alpha1.SchemeGroupVersion),
			}
			newStatus, err := reconciler.initNewStatus(ctx, sbs)
			require.NoError(t, err)
			sbs.Status = *newStatus.status
			CreateSandboxes(t, createSandboxRequest{createAvailableSandboxes: 2, createFailedSandboxes: tt.createFailed}, sbs, k8sClient)
			if tt.oldRevision {
				var oldSandbox v1alpha1.Sandbox
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: sbs.Namespace, Name: "available-0"}, &oldSandbox))
				oldSandbox.Labels[v1alpha1.LabelTemplateHash] = "old-revision"
				require.NoError(t, k8sClient.Update(ctx, &oldSandbox))
			}

			controllerKey = GetControllerKey(sbs)
			scaleUpExpectation.DeleteExpectations(controllerKey)
			scaleDownExpectation.DeleteExpectations(controllerKey)
			t.Cleanup(func() {
				scaleUpExpectation.DeleteExpectations(controllerKey)
				scaleDownExpectation.DeleteExpectations(controllerKey)
			})
			// available-1 was created by an earlier reconcile and is not observed yet.
			scaleUpExpectation.ExpectScale(controllerKey, expectations.Create, "available-1")
			if tt.observeDuringList {
				hideDuringList = "available-1"
			}
			if tt.pendingCreate != "" {
				scaleUpExpectation.ExpectScale(controllerKey, expectations.Create, tt.pendingCreate)
			}

			res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
			require.NoError(t, err)
			if tt.expectRequeue {
				assert.NotZero(t, res.RequeueAfter)
			} else {
				assert.Zero(t, res.RequeueAfter, "observed creates must not leave a pending expectation requeue")
			}

			var sandboxList v1alpha1.SandboxList
			require.NoError(t, k8sClient.List(ctx, &sandboxList))
			assert.Len(t, sandboxList.Items, tt.expectTotal)
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sbs), sbs))
			assert.Equal(t, tt.expectReplicas, sbs.Status.Replicas)
			if tt.oldRevision {
				names := make([]string, 0, len(sandboxList.Items))
				for _, sbx := range sandboxList.Items {
					names = append(names, sbx.Name)
				}
				require.ElementsMatch(t, []string{"available-0", "available-1"}, names, "incomplete list must not trigger rollout deletion")

				// The interceptor hides the create only once. With a complete list,
				// the next reconcile must resume rollout and delete the old replica.
				res, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sbs)})
				require.NoError(t, err)
				assert.Zero(t, res.RequeueAfter)
				require.NoError(t, k8sClient.List(ctx, &sandboxList))
				require.Len(t, sandboxList.Items, 1)
				assert.Equal(t, "available-1", sandboxList.Items[0].Name)
			}
		})
	}
}

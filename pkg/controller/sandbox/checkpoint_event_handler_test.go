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

package sandbox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

// TestCheckpointEventHandlerUpdateObservesDeletion pins that the deletion of
// a Checkpoint settles the delete expectation as soon as it starts: a shared
// checkpoint holding a restore claim stays around for the whole life of the pod
// restored from it, and waiting for its removal would stall the Sandbox.
func TestCheckpointEventHandlerUpdateObservesDeletion(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "sandbox-uid"}}
	newCheckpoint := func(deleting bool) *agentsv1alpha1.Checkpoint {
		cp := &agentsv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{
			Name:            "test-sandbox-cp",
			Namespace:       box.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)},
			Finalizers:      []string{agentsv1alpha1.CheckpointFinalizer},
			Annotations:     map[string]string{agentsv1alpha1.AnnotationCheckpointRestorePod: "test-sandbox"},
		}}
		if deleting {
			cp.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
		}
		return cp
	}

	tests := []struct {
		name              string
		oldDeleting       bool
		newDeleting       bool
		wantSatisfied     bool
		wantEnqueuedItems int
	}{
		{name: "deletion start settles the expectation", newDeleting: true, wantSatisfied: true, wantEnqueuedItems: 1},
		{name: "plain update keeps waiting", wantSatisfied: false, wantEnqueuedItems: 1},
		{name: "update of a deleting checkpoint keeps waiting", oldDeleting: true, newDeleting: true, wantSatisfied: false, wantEnqueuedItems: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := core.GetControllerKey(box)
			core.ScaleExpectation.DeleteExpectations(key)
			t.Cleanup(func() { core.ScaleExpectation.DeleteExpectations(key) })
			core.ScaleExpectation.ExpectScale(key, expectations.Delete, "test-sandbox-cp")

			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			(&CheckpointEventHandler{}).Update(context.TODO(), event.TypedUpdateEvent[client.Object]{
				ObjectOld: newCheckpoint(tt.oldDeleting),
				ObjectNew: newCheckpoint(tt.newDeleting),
			}, q)

			satisfied, _, _ := core.ScaleExpectation.SatisfiedExpectations(key)
			assert.Equal(t, tt.wantSatisfied, satisfied)
			assert.Equal(t, tt.wantEnqueuedItems, q.Len())
		})
	}
}

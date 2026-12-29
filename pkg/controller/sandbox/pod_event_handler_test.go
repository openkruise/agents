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
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	_ "github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

// Helper function to create a pointer to a bool
func boolPtr(b bool) *bool {
	return &b
}

func TestIsActivePodUpdate(t *testing.T) {
	podWithInstallerState := func(state corev1.ContainerState) *corev1.Pod {
		return &corev1.Pod{Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			EphemeralContainerStatuses: []corev1.ContainerStatus{{
				Name:  "installer-abcd1234",
				State: state,
			}},
		}}
	}
	tests := []struct {
		name        string
		oldPod      *corev1.Pod
		newPod      *corev1.Pod
		expected    bool
		description string
	}{
		{
			name: "template hash changed without status change",
			oldPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{agentsv1alpha1.PodLabelTemplateHash: "old"},
			}},
			newPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{agentsv1alpha1.PodLabelTemplateHash: "target"},
			}},
			expected: true,
		},
		{
			name:     "resource version alone changed",
			oldPod:   &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "10"}},
			newPod:   &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "20"}},
			expected: false,
		},
		{
			name:     "unrelated metadata changed",
			oldPod:   &corev1.Pod{},
			newPod:   &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"unrelated": "value"}}},
			expected: false,
		},
		{
			name: "Phase changed from Pending to Running",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			expected:    true,
			description: "should return true when pod phase changes",
		},
		{
			name: "Phase changed from Running to Failed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
				},
			},
			expected:    true,
			description: "should return true when pod phase changes to failed",
		},
		{
			name: "PodIP changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.2",
				},
			},
			expected:    true,
			description: "should return true when pod IP changes",
		},
		{
			name: "PodIP assigned from empty",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "",
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
				},
			},
			expected:    true,
			description: "should return true when pod IP is assigned",
		},
		{
			name: "PodScheduled condition reports unschedulable",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{{
						Type:    corev1.PodScheduled,
						Status:  corev1.ConditionFalse,
						Reason:  corev1.PodReasonUnschedulable,
						Message: "insufficient CPU",
					}},
				},
			},
			expected:    true,
			description: "should return true when PodScheduled reports Unschedulable",
		},
		{
			name: "PodScheduled condition recovers from unschedulable",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{{
						Type:    corev1.PodScheduled,
						Status:  corev1.ConditionFalse,
						Reason:  corev1.PodReasonUnschedulable,
						Message: "insufficient CPU",
					}},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{{
						Type:   corev1.PodScheduled,
						Status: corev1.ConditionTrue,
					}},
				},
			},
			expected:    true,
			description: "should return true when PodScheduled recovers so the startup failure is cleared",
		},
		{
			name: "PodReady condition status changed from False to True",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodReady condition status changes",
		},
		{
			name: "PodReady condition reason changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
							Reason: "ContainersReady",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
							Reason: "PodCompleted",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodReady condition reason changes",
		},
		{
			name: "PodReady condition message changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodReady,
							Status:  corev1.ConditionTrue,
							Message: "All containers ready",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodReady,
							Status:  corev1.ConditionTrue,
							Message: "Containers ready updated",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodReady condition message changes",
		},
		{
			name: "PodReady condition added",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodReady condition is added",
		},
		{
			name: "ContainersPaused condition status changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   core.PodConditionContainersPaused,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   core.PodConditionContainersPaused,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when ContainersPaused condition changes",
		},
		{
			name: "ContainersPaused condition added",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   core.PodConditionContainersPaused,
							Status: corev1.ConditionTrue,
							Reason: "ContainersPaused",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when ContainersPaused condition is added",
		},
		{
			name: "ContainersResumed condition status changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   core.PodConditionContainersResumed,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   core.PodConditionContainersResumed,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when ContainersResumed condition changes",
		},
		{
			name: "ContainersResumed condition reason and message changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:    core.PodConditionContainersResumed,
							Status:  corev1.ConditionTrue,
							Reason:  "ResumeStarted",
							Message: "Resume in progress",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:    core.PodConditionContainersResumed,
							Status:  corev1.ConditionTrue,
							Reason:  "ResumeCompleted",
							Message: "Resume completed successfully",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when ContainersResumed condition reason/message changes",
		},
		{
			name: "PodResizePending condition added",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodResizePending,
							Status:  corev1.ConditionTrue,
							Reason:  "Infeasible",
							Message: "Node didn't have enough capacity",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodResizePending condition is added",
		},
		{
			name: "PodResizePending condition reason changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodResizePending,
							Status: corev1.ConditionTrue,
							Reason: "Deferred",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodResizePending,
							Status: corev1.ConditionTrue,
							Reason: "Infeasible",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodResizePending reason changes",
		},
		{
			name: "PodResizeInProgress condition added",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodResizeInProgress,
							Status:  corev1.ConditionTrue,
							Reason:  "Error",
							Message: "resize failed",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodResizeInProgress condition is added",
		},
		{
			name: "pod.Status.Resize changed from empty to Infeasible (K8s 1.27-1.32)",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusInfeasible,
				},
			},
			expected:    true,
			description: "should return true when pod.Status.Resize changes (K8s < 1.33 resize path)",
		},
		{
			name: "pod.Status.Resize changed from InProgress to Infeasible",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusInProgress,
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusInfeasible,
				},
			},
			expected:    true,
			description: "should return true when pod.Status.Resize transitions between states",
		},
		{
			name: "pod.Status.Resize unchanged",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusInfeasible,
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					Resize: corev1.PodResizeStatusInfeasible,
				},
			},
			expected:    false,
			description: "should return false when pod.Status.Resize is unchanged",
		},
		{
			name: "No changes - identical pods",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodReady,
							Status:  corev1.ConditionTrue,
							Reason:  "ContainersReady",
							Message: "All containers ready",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodReady,
							Status:  corev1.ConditionTrue,
							Reason:  "ContainersReady",
							Message: "All containers ready",
						},
					},
				},
			},
			expected:    false,
			description: "should return false when nothing changes",
		},
		{
			name: "No changes - both have all conditions identical",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodReady,
							Status:  corev1.ConditionTrue,
							Reason:  "ContainersReady",
							Message: "Ready",
						},
						{
							Type:    core.PodConditionContainersPaused,
							Status:  corev1.ConditionFalse,
							Reason:  "NotPaused",
							Message: "Containers not paused",
						},
						{
							Type:    core.PodConditionContainersResumed,
							Status:  corev1.ConditionTrue,
							Reason:  "Resumed",
							Message: "Containers resumed",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodReady,
							Status:  corev1.ConditionTrue,
							Reason:  "ContainersReady",
							Message: "Ready",
						},
						{
							Type:    core.PodConditionContainersPaused,
							Status:  corev1.ConditionFalse,
							Reason:  "NotPaused",
							Message: "Containers not paused",
						},
						{
							Type:    core.PodConditionContainersResumed,
							Status:  corev1.ConditionTrue,
							Reason:  "Resumed",
							Message: "Containers resumed",
						},
					},
				},
			},
			expected:    false,
			description: "should return false when all tracked conditions are identical",
		},
		{
			name: "PodScheduled condition changed - should trigger update",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.PodScheduled,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.PodScheduled,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when PodScheduled changes",
		},
		{
			name: "Multiple conditions but only tracked ones matter",
			oldPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.PodInitialized,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.ContainersReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
						{
							Type:   corev1.PodInitialized,
							Status: corev1.ConditionFalse, // Changed but not tracked
						},
						{
							Type:   corev1.ContainersReady,
							Status: corev1.ConditionFalse, // Changed but not tracked
						},
					},
				},
			},
			expected:    false,
			description: "should ignore changes in non-tracked conditions",
		},
		{
			name: "InitContainerStatuses - image changed triggers update",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:2.0"},
					},
				},
			},
			expected:    true,
			description: "should return true when init container status image changes",
		},
		{
			name: "InitContainerStatuses - count changed triggers update",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
						{Name: "init-b", Image: "alpine:3.18"},
					},
				},
			},
			expected:    true,
			description: "should return true when init container status count changes",
		},
		{
			name: "InitContainerStatuses - imageID changed triggers update",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0", ImageID: ""},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{
							Name:    "init-a",
							Image:   "busybox:1.0",
							ImageID: "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when init container status imageID changes",
		},
		{
			name: "InitContainerStatuses - container name changed with empty image triggers update",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a"},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-b"},
					},
				},
			},
			expected:    true,
			description: "should return true when init container name changes even with empty image fields",
		},
		{
			name: "InitContainerStatuses - unchanged does not trigger",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{
							Name:    "init-a",
							Image:   "busybox:1.0",
							ImageID: "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					InitContainerStatuses: []corev1.ContainerStatus{
						{
							Name:    "init-a",
							Image:   "busybox:1.0",
							ImageID: "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						},
					},
				},
			},
			expected:    false,
			description: "should return false when init container statuses are unchanged",
		},
		{
			name: "ContainerStatuses - container added",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
						},
						{
							Name:  "container2",
							Ready: true,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container is added",
		},
		{
			name: "ContainerStatuses - container removed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
						},
						{
							Name:  "container2",
							Ready: true,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container is removed",
		},
		{
			name: "ContainerStatuses - container ready status changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: false,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container ready status changes",
		},
		{
			name: "ContainerStatuses - container restart count changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:         "container1",
							Ready:        true,
							RestartCount: 0,
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:         "container1",
							Ready:        true,
							RestartCount: 1,
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container restart count increases",
		},
		{
			name: "ContainerStatuses - container state changed from Waiting to Running",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: false,
							State: corev1.ContainerState{
								Waiting: &corev1.ContainerStateWaiting{
									Reason: "ContainerCreating",
								},
							},
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
							State: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container state changes from Waiting to Running",
		},
		{
			name: "ContainerStatuses - container state changed to Terminated",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
							State: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: false,
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{
									ExitCode: 1,
									Reason:   "Error",
								},
							},
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container terminates",
		},
		{
			name: "ContainerStatuses - container image changed (in-place upgrade)",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:    "container1",
							Ready:   true,
							Image:   "nginx:1.19",
							ImageID: "docker-pullable://nginx@sha256:old",
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:    "container1",
							Ready:   true,
							Image:   "nginx:1.20",
							ImageID: "docker-pullable://nginx@sha256:new",
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container image changes (in-place upgrade scenario)",
		},
		{
			name: "ContainerStatuses - container started status changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:    "container1",
							Ready:   false,
							Started: boolPtr(false),
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:    "container1",
							Ready:   true,
							Started: boolPtr(true),
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container started status changes",
		},
		{
			name: "ContainerStatuses - multiple containers with different changes",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:         "container1",
							Ready:        true,
							RestartCount: 0,
							State: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{},
							},
						},
						{
							Name:         "container2",
							Ready:        true,
							RestartCount: 0,
							State: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:         "container1",
							Ready:        true,
							RestartCount: 0,
							State: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{},
							},
						},
						{
							Name:         "container2",
							Ready:        false,
							RestartCount: 1,
							State: corev1.ContainerState{
								Waiting: &corev1.ContainerStateWaiting{
									Reason: "CrashLoopBackOff",
								},
							},
						},
					},
				},
			},
			expected:    true,
			description: "should return true when one of multiple containers changes",
		},
		{
			name: "ContainerStatuses - identical container statuses",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:         "container1",
							Ready:        true,
							RestartCount: 0,
							Image:        "nginx:1.19",
							State: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:         "container1",
							Ready:        true,
							RestartCount: 0,
							Image:        "nginx:1.19",
							State: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			expected:    false,
			description: "should return false when container statuses are identical",
		},
		{
			name: "ContainerStatuses - empty container statuses (both empty)",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:             corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:             corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{},
				},
			},
			expected:    false,
			description: "should return false when both have empty container statuses",
		},
		{
			name: "ContainerStatuses - container state reason changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: false,
							State: corev1.ContainerState{
								Waiting: &corev1.ContainerStateWaiting{
									Reason:  "ImagePullBackOff",
									Message: "Back-off pulling image",
								},
							},
						},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name:  "container1",
							Ready: false,
							State: corev1.ContainerState{
								Waiting: &corev1.ContainerStateWaiting{
									Reason:  "ErrImagePull",
									Message: "Failed to pull image",
								},
							},
						},
					},
				},
			},
			expected:    true,
			description: "should return true when container waiting reason changes",
		},
		{
			name:     "ephemeral installer status added",
			oldPod:   &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}},
			newPod:   podWithInstallerState(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}),
			expected: true,
		},
		{
			name:     "ephemeral installer starts",
			oldPod:   podWithInstallerState(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}),
			newPod:   podWithInstallerState(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}),
			expected: true,
		},
		{
			name:     "ephemeral installer completes successfully without other pod changes",
			oldPod:   podWithInstallerState(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}),
			newPod:   podWithInstallerState(corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}),
			expected: true,
		},
		{
			name:     "ephemeral installer exits unsuccessfully",
			oldPod:   podWithInstallerState(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}),
			newPod:   podWithInstallerState(corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}),
			expected: true,
		},
		{
			name:     "ephemeral installer image pull reason changes",
			oldPod:   podWithInstallerState(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}}),
			newPod:   podWithInstallerState(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}),
			expected: true,
		},
		{
			name:   "identical ephemeral installer statuses do not trigger updates",
			oldPod: podWithInstallerState(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}),
			newPod: podWithInstallerState(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isActivePodUpdate(tt.oldPod, tt.newPod)
			assert.Equal(t, tt.expected, result, tt.description)
		})
	}
}

func TestIsContainerStatusImageEqual(t *testing.T) {
	tests := []struct {
		name     string
		old      []corev1.ContainerStatus
		new      []corev1.ContainerStatus
		expected bool
	}{
		{
			name:     "both empty",
			old:      []corev1.ContainerStatus{},
			new:      []corev1.ContainerStatus{},
			expected: true,
		},
		{
			name:     "both nil",
			old:      nil,
			new:      nil,
			expected: true,
		},
		{
			name:     "single container - images match",
			old:      []corev1.ContainerStatus{{Name: "init-a", Image: "busybox:1.0"}},
			new:      []corev1.ContainerStatus{{Name: "init-a", Image: "busybox:1.0"}},
			expected: true,
		},
		{
			name:     "single container - images differ",
			old:      []corev1.ContainerStatus{{Name: "init-a", Image: "busybox:1.0"}},
			new:      []corev1.ContainerStatus{{Name: "init-a", Image: "busybox:2.0"}},
			expected: false,
		},
		{
			name: "different count",
			old:  []corev1.ContainerStatus{{Name: "init-a", Image: "busybox:1.0"}},
			new: []corev1.ContainerStatus{
				{Name: "init-a", Image: "busybox:1.0"},
				{Name: "init-b", Image: "alpine:3.18"},
			},
			expected: false,
		},
		{
			name: "multiple containers - all match",
			old: []corev1.ContainerStatus{
				{Name: "init-a", Image: "busybox:1.0"},
				{Name: "init-b", Image: "alpine:3.18"},
			},
			new: []corev1.ContainerStatus{
				{Name: "init-a", Image: "busybox:1.0"},
				{Name: "init-b", Image: "alpine:3.18"},
			},
			expected: true,
		},
		{
			name: "multiple containers - second differs",
			old: []corev1.ContainerStatus{
				{Name: "init-a", Image: "busybox:1.0"},
				{Name: "init-b", Image: "alpine:3.18"},
			},
			new: []corev1.ContainerStatus{
				{Name: "init-a", Image: "busybox:1.0"},
				{Name: "init-b", Image: "alpine:3.19"},
			},
			expected: false,
		},
		{
			name: "different order - still equal",
			old: []corev1.ContainerStatus{
				{Name: "init-b", Image: "alpine:3.18"},
				{Name: "init-a", Image: "busybox:1.0"},
			},
			new: []corev1.ContainerStatus{
				{Name: "init-a", Image: "busybox:1.0"},
				{Name: "init-b", Image: "alpine:3.18"},
			},
			expected: true,
		},
		{
			name:     "same count but different names",
			old:      []corev1.ContainerStatus{{Name: "init-a", Image: "busybox:1.0"}},
			new:      []corev1.ContainerStatus{{Name: "init-b", Image: "busybox:1.0"}},
			expected: false,
		},
		{
			name:     "same count and empty image fields but different names",
			old:      []corev1.ContainerStatus{{Name: "init-a"}},
			new:      []corev1.ContainerStatus{{Name: "init-b"}},
			expected: false,
		},
		{
			name: "single container - same image but imageID populated",
			old:  []corev1.ContainerStatus{{Name: "init-a", Image: "busybox:1.0", ImageID: ""}},
			new: []corev1.ContainerStatus{{
				Name:    "init-a",
				Image:   "busybox:1.0",
				ImageID: "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			}},
			expected: false,
		},
		{
			name: "single container - same image but imageID changed",
			old: []corev1.ContainerStatus{{
				Name:    "init-a",
				Image:   "busybox:1.0",
				ImageID: "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			}},
			new: []corev1.ContainerStatus{{
				Name:    "init-a",
				Image:   "busybox:1.0",
				ImageID: "docker.io/library/busybox@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			}},
			expected: false,
		},
		{
			name: "different order with matching image and imageID - still equal",
			old: []corev1.ContainerStatus{
				{
					Name:    "init-b",
					Image:   "alpine:3.18",
					ImageID: "docker.io/library/alpine@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				},
				{
					Name:    "init-a",
					Image:   "busybox:1.0",
					ImageID: "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
			},
			new: []corev1.ContainerStatus{
				{
					Name:    "init-a",
					Image:   "busybox:1.0",
					ImageID: "docker.io/library/busybox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
				{
					Name:    "init-b",
					Image:   "alpine:3.18",
					ImageID: "docker.io/library/alpine@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isContainerStatusImageEqual(tt.old, tt.new)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsPodConditionEqual(t *testing.T) {
	tests := []struct {
		name        string
		condA       *corev1.PodCondition
		condB       *corev1.PodCondition
		expected    bool
		description string
	}{
		{
			name:        "both nil - should be equal",
			condA:       nil,
			condB:       nil,
			expected:    true,
			description: "two nil conditions should be considered equal",
		},
		{
			name:  "first nil, second not nil",
			condA: nil,
			condB: &corev1.PodCondition{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			},
			expected:    false,
			description: "nil and non-nil conditions should not be equal",
		},
		{
			name: "first not nil, second nil",
			condA: &corev1.PodCondition{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			},
			condB:       nil,
			expected:    false,
			description: "non-nil and nil conditions should not be equal",
		},
		{
			name: "identical conditions",
			condA: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "ContainersReady",
				Message: "All containers ready",
			},
			condB: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "ContainersReady",
				Message: "All containers ready",
			},
			expected:    true,
			description: "conditions with same Status, Reason, and Message should be equal",
		},
		{
			name: "different status",
			condA: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "ContainersReady",
				Message: "Ready",
			},
			condB: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionFalse,
				Reason:  "ContainersReady",
				Message: "Ready",
			},
			expected:    false,
			description: "conditions with different Status should not be equal",
		},
		{
			name: "different reason",
			condA: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "ContainersReady",
				Message: "Ready",
			},
			condB: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "PodCompleted",
				Message: "Ready",
			},
			expected:    false,
			description: "conditions with different Reason should not be equal",
		},
		{
			name: "different message",
			condA: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "ContainersReady",
				Message: "All containers ready",
			},
			condB: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "ContainersReady",
				Message: "Containers are ready",
			},
			expected:    false,
			description: "conditions with different Message should not be equal",
		},
		{
			name: "same Status, Reason, Message but different Type (not compared)",
			condA: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "Ready",
				Message: "Pod is ready",
			},
			condB: &corev1.PodCondition{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionTrue,
				Reason:  "Ready",
				Message: "Pod is ready",
			},
			expected:    true,
			description: "Type field is not compared, only Status, Reason, and Message",
		},
		{
			name: "same Status, Reason, Message but different LastTransitionTime (not compared)",
			condA: &corev1.PodCondition{
				Type:               corev1.PodReady,
				Status:             corev1.ConditionTrue,
				Reason:             "Ready",
				Message:            "Pod is ready",
				LastTransitionTime: metav1.Now(),
			},
			condB: &corev1.PodCondition{
				Type:               corev1.PodReady,
				Status:             corev1.ConditionTrue,
				Reason:             "Ready",
				Message:            "Pod is ready",
				LastTransitionTime: metav1.Time{},
			},
			expected:    true,
			description: "LastTransitionTime is not compared",
		},
		{
			name: "empty strings should be equal",
			condA: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "",
				Message: "",
			},
			condB: &corev1.PodCondition{
				Type:    corev1.PodReady,
				Status:  corev1.ConditionTrue,
				Reason:  "",
				Message: "",
			},
			expected:    true,
			description: "conditions with empty Reason and Message should be equal",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isPodConditionEqual(tt.condA, tt.condB)
			assert.Equal(t, tt.expected, result, tt.description)
		})
	}
}

func TestIsAgentPod(t *testing.T) {
	tests := []struct {
		name               string
		featureGateEnabled bool
		pod                *corev1.Pod
		expected           bool
	}{
		{
			name:               "feature gate enabled - pod without annotation",
			featureGateEnabled: true,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod"},
			},
			expected: true,
		},
		{
			name:               "feature gate enabled - pod with annotation",
			featureGateEnabled: true,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-pod",
					Annotations: map[string]string{utils.PodAnnotationCreatedBy: utils.CreatedBySandbox},
				},
			},
			expected: true,
		},
		{
			name:               "feature gate enabled - commit job pod",
			featureGateEnabled: true,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "commit-job-pod",
					Labels: map[string]string{utils.PodLabelCreatedBy: utils.CreatedByCommit},
				},
			},
			expected: false,
		},
		{
			name:               "feature gate enabled - unknown creator pod",
			featureGateEnabled: true,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "other-agent-pod",
					Labels: map[string]string{utils.PodLabelCreatedBy: "other"},
				},
			},
			expected: false,
		},
		{
			name:               "feature gate disabled - pod without annotation",
			featureGateEnabled: false,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod"},
			},
			expected: false,
		},
		{
			name:               "feature gate disabled - pod with annotation",
			featureGateEnabled: false,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-pod",
					Annotations: map[string]string{utils.PodAnnotationCreatedBy: utils.CreatedBySandbox},
				},
			},
			expected: true,
		},
		{
			name:               "feature gate disabled - sandbox label without annotation",
			featureGateEnabled: false,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "sandbox-pod",
					Labels: map[string]string{utils.PodLabelCreatedBy: utils.CreatedBySandbox},
				},
			},
			expected: true,
		},
		{
			name:               "feature gate disabled - non-sandbox label overrides annotation",
			featureGateEnabled: false,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "commit-job-pod",
					Labels:      map[string]string{utils.PodLabelCreatedBy: utils.CreatedByCommit},
					Annotations: map[string]string{utils.PodAnnotationCreatedBy: utils.CreatedBySandbox},
				},
			},
			expected: false,
		},
		{
			name:               "feature gate disabled - pod with empty annotation value",
			featureGateEnabled: false,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-pod",
					Annotations: map[string]string{utils.PodAnnotationCreatedBy: ""},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.featureGateEnabled {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			} else {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=false")
			}
			t.Cleanup(func() {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			})
			result := isAgentPod(tt.pod)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func newAgentPod(name, namespace string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Annotations: map[string]string{
				utils.PodAnnotationCreatedBy: utils.CreatedBySandbox,
			},
			Labels: map[string]string{
				utils.PodLabelCreatedBy: utils.CreatedBySandbox,
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
}

func newNonAgentPod(name, namespace string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func TestSandboxPodEventHandler_Create(t *testing.T) {
	tests := []struct {
		name               string
		featureGateEnabled bool
		pod                *corev1.Pod
		expectEnqueue      bool
	}{
		{
			name:               "feature gate enabled - agent pod enqueued",
			featureGateEnabled: true,
			pod:                newAgentPod("sbx-1", "default"),
			expectEnqueue:      true,
		},
		{
			name:               "feature gate disabled - agent pod enqueued",
			featureGateEnabled: false,
			pod:                newAgentPod("sbx-1", "default"),
			expectEnqueue:      true,
		},
		{
			name:               "feature gate disabled - non-agent pod skipped",
			featureGateEnabled: false,
			pod:                newNonAgentPod("random-pod", "default"),
			expectEnqueue:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.featureGateEnabled {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			} else {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=false")
			}
			t.Cleanup(func() {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			})

			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()

			handler := &SandboxPodEventHandler{}
			handler.Create(context.Background(), event.TypedCreateEvent[client.Object]{Object: tt.pod}, q)

			assert.Equal(t, tt.expectEnqueue, q.Len() > 0)
			if tt.expectEnqueue {
				item, _ := q.Get()
				assert.Equal(t, types.NamespacedName{Namespace: tt.pod.Namespace, Name: tt.pod.Name}, item.NamespacedName)
				q.Done(item)
			}
		})
	}
}

func TestSandboxPodEventHandler_Update(t *testing.T) {
	runningInstallerPod := newAgentPod("sbx-1", "default")
	runningInstallerPod.Status.Phase = corev1.PodRunning
	runningInstallerPod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
		Name:  "installer-abcd1234",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	completedInstallerPod := runningInstallerPod.DeepCopy()
	completedInstallerPod.Status.EphemeralContainerStatuses[0].State = corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
	}
	tests := []struct {
		name               string
		featureGateEnabled bool
		oldPod             *corev1.Pod
		newPod             *corev1.Pod
		expectEnqueue      bool
	}{
		{
			name:               "template hash response wakes cache wait without status change",
			featureGateEnabled: true,
			oldPod: func() *corev1.Pod {
				p := newAgentPod("sbx-1", "default")
				p.Labels = map[string]string{agentsv1alpha1.PodLabelTemplateHash: "old"}
				p.ResourceVersion = "10"
				return p
			}(),
			newPod: func() *corev1.Pod {
				p := newAgentPod("sbx-1", "default")
				p.Labels = map[string]string{agentsv1alpha1.PodLabelTemplateHash: "target"}
				p.ResourceVersion = "20"
				return p
			}(),
			expectEnqueue: true,
		},
		{
			name:               "feature gate enabled - active update enqueued",
			featureGateEnabled: true,
			oldPod: func() *corev1.Pod {
				p := newAgentPod("sbx-1", "default")
				p.Status.Phase = corev1.PodPending
				return p
			}(),
			newPod: func() *corev1.Pod {
				p := newAgentPod("sbx-1", "default")
				p.Status.Phase = corev1.PodRunning
				return p
			}(),
			expectEnqueue: true,
		},
		{
			name:               "feature gate enabled - no active update not enqueued",
			featureGateEnabled: true,
			oldPod:             newAgentPod("sbx-1", "default"),
			newPod:             newAgentPod("sbx-1", "default"),
			expectEnqueue:      false,
		},
		{
			name:               "installer completion enqueues with label filtering enabled",
			featureGateEnabled: true,
			oldPod:             runningInstallerPod,
			newPod:             completedInstallerPod,
			expectEnqueue:      true,
		},
		{
			name:          "installer completion enqueues with label filtering disabled",
			oldPod:        runningInstallerPod,
			newPod:        completedInstallerPod,
			expectEnqueue: true,
		},
		{
			name:               "unchanged installer status is not enqueued",
			featureGateEnabled: true,
			oldPod:             completedInstallerPod,
			newPod:             completedInstallerPod.DeepCopy(),
		},
		{
			name:               "feature gate disabled - non-agent pod skipped",
			featureGateEnabled: false,
			oldPod:             newNonAgentPod("random-pod", "default"),
			newPod: func() *corev1.Pod {
				p := newNonAgentPod("random-pod", "default")
				p.Status.Phase = corev1.PodFailed
				return p
			}(),
			expectEnqueue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.featureGateEnabled {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			} else {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=false")
			}
			t.Cleanup(func() {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			})

			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()

			handler := &SandboxPodEventHandler{}
			handler.Update(context.Background(), event.TypedUpdateEvent[client.Object]{
				ObjectOld: tt.oldPod,
				ObjectNew: tt.newPod,
			}, q)

			assert.Equal(t, tt.expectEnqueue, q.Len() > 0)
		})
	}
}

func TestSandboxPodEventHandler_Delete(t *testing.T) {
	tests := []struct {
		name               string
		featureGateEnabled bool
		pod                *corev1.Pod
		expectEnqueue      bool
	}{
		{
			name:               "feature gate enabled - agent pod enqueued",
			featureGateEnabled: true,
			pod:                newAgentPod("sbx-1", "default"),
			expectEnqueue:      true,
		},
		{
			name:               "feature gate disabled - agent pod enqueued",
			featureGateEnabled: false,
			pod:                newAgentPod("sbx-1", "default"),
			expectEnqueue:      true,
		},
		{
			name:               "feature gate disabled - non-agent pod skipped",
			featureGateEnabled: false,
			pod:                newNonAgentPod("random-pod", "default"),
			expectEnqueue:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.featureGateEnabled {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			} else {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=false")
			}
			t.Cleanup(func() {
				_ = utilfeature.DefaultMutableFeatureGate.Set("CachePodLabelSelector=true")
			})

			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()

			pod := tt.pod.DeepCopy()
			pod.UID = types.UID(t.Name())
			pod.ResourceVersion = "10"
			expected := pod.DeepCopy()
			expected.ResourceVersion = "20"
			core.ResourceVersionExpectations.Expect(expected)
			t.Cleanup(func() { core.ResourceVersionExpectations.Delete(expected) })
			isSatisfied, _ := core.ResourceVersionExpectations.IsSatisfied(pod)
			assert.False(t, isSatisfied)

			handler := &SandboxPodEventHandler{}
			handler.Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: pod}, q)

			isSatisfied, _ = core.ResourceVersionExpectations.IsSatisfied(pod)
			assert.Equal(t, tt.expectEnqueue, isSatisfied, "only clear expectations for managed Pods")
			assert.Equal(t, tt.expectEnqueue, q.Len() > 0)
			if tt.expectEnqueue {
				item, _ := q.Get()
				assert.Equal(t, types.NamespacedName{Namespace: tt.pod.Namespace, Name: tt.pod.Name}, item.NamespacedName)
				q.Done(item)
			}
		})
	}
}

func TestIsActivePodUpdate_ProbeConditions(t *testing.T) {
	probeCondType := corev1.PodConditionType("agents.kruise.io/activity")
	tests := []struct {
		name     string
		oldPod   *corev1.Pod
		newPod   *corev1.Pod
		expected bool
	}{
		{
			name: "probe condition changed - status changed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: probeCondType, Status: corev1.ConditionTrue, Reason: "Active", Message: "agent is active"},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: probeCondType, Status: corev1.ConditionFalse, Reason: "Idle", Message: "agent is idle"},
					},
				},
			},
			expected: true,
		},
		{
			name: "probe condition unchanged",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: probeCondType, Status: corev1.ConditionTrue, Reason: "Active", Message: "agent is active"},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: probeCondType, Status: corev1.ConditionTrue, Reason: "Active", Message: "agent is active"},
					},
				},
			},
			expected: false,
		},
		{
			name: "probe condition removed",
			oldPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: probeCondType, Status: corev1.ConditionTrue, Reason: "Active", Message: "agent is active"},
					},
				},
			},
			newPod: &corev1.Pod{
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isActivePodUpdate(tt.oldPod, tt.newPod)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestSandboxPodEventHandler_EnqueuesOwningSandbox checks the handlers end to end for a
// Pod whose name differs from the Sandbox that owns it: the reconcile key must name the
// Sandbox, because that is the object the reconciler loads.
func TestSandboxPodEventHandler_EnqueuesOwningSandbox(t *testing.T) {
	newDonorPod := func() *corev1.Pod {
		pod := newAgentPod("donor-pod", "default")
		pod.OwnerReferences = []metav1.OwnerReference{{
			APIVersion:         agentsv1alpha1.GroupVersion.String(),
			Kind:               agentsv1alpha1.SandboxControllerKind.Kind,
			Name:               "original-sandbox",
			UID:                "original-sandbox-uid",
			Controller:         boolPtr(true),
			BlockOwnerDeletion: boolPtr(true),
		}}
		return pod
	}
	wantKey := types.NamespacedName{Namespace: "default", Name: "original-sandbox"}

	handler := &SandboxPodEventHandler{}

	t.Run("Create", func(t *testing.T) {
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer q.ShutDown()

		handler.Create(context.Background(), event.TypedCreateEvent[client.Object]{Object: newDonorPod()}, q)

		assert.Equal(t, 1, q.Len())
		item, _ := q.Get()
		defer q.Done(item)
		assert.Equal(t, wantKey, item.NamespacedName)
	})

	for _, change := range []string{"phase", "owner only", "readiness"} {
		t.Run("Update/"+change, func(t *testing.T) {
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()

			oldPod := newDonorPod()
			newPod := newDonorPod()
			switch change {
			case "owner only":
				oldPod.OwnerReferences[0].Name = "donor"
				oldPod.OwnerReferences[0].UID = "donor-uid"
			case "phase":
				newPod.Status.Phase = corev1.PodRunning
			case "readiness":
				oldPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
				newPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			}

			handler.Update(context.Background(), event.TypedUpdateEvent[client.Object]{ObjectOld: oldPod, ObjectNew: newPod}, q)

			require.Equal(t, 1, q.Len())
			item, _ := q.Get()
			defer q.Done(item)
			assert.Equal(t, wantKey, item.NamespacedName)
		})
	}

	t.Run("Delete", func(t *testing.T) {
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer q.ShutDown()

		handler.Delete(context.Background(), event.TypedDeleteEvent[client.Object]{Object: newDonorPod()}, q)

		assert.Equal(t, 1, q.Len())
		item, _ := q.Get()
		defer q.Done(item)
		assert.Equal(t, wantKey, item.NamespacedName)
	})
}

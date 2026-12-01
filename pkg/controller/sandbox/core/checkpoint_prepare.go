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
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

// Waiting for prefetch is normal orchestration; the controller continues with short polling.
var CheckpointPreparationPending = errors.New("waiting for checkpoint preparation")

func (c *PodControl) SetCheckpointPrepareImage(image string) {
	if image != "" {
		c.prepareImage = image
	}
}

func preparationPodName(cp *agentsv1alpha1.Checkpoint) string {
	return "checkpoint-prepare-" + string(cp.UID)
}

func (c *PodControl) prepareRemoteCheckpoint(ctx context.Context, box *agentsv1alpha1.Sandbox, desired *corev1.Pod, cp *agentsv1alpha1.Checkpoint) (string, error) {
	if cp.UID == "" || cp.Namespace != box.Namespace || cp.Labels[agentsv1alpha1.CheckpointLabelSandboxUID] != string(box.UID) || cp.Status.Phase != agentsv1alpha1.CheckpointSucceeded || !cp.DeletionTimestamp.IsZero() || cp.Status.CheckpointLocation == nil || cp.Status.CheckpointLocation.Remote == nil || len(cp.Status.CheckpointLocation.Remote.SHA256) != 64 {
		return "", fmt.Errorf("OSS checkpoint is not ready for preparation")
	}
	if desired.Spec.NodeName != "" {
		return "", fmt.Errorf("OSS restore requires scheduler placement; template nodeName must be empty")
	}
	prepare := &corev1.Pod{}
	key := types.NamespacedName{Namespace: box.Namespace, Name: preparationPodName(cp)}
	if err := c.Get(ctx, key, prepare); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", err
		}
		prepare = buildPreparationPod(box, desired, cp, c.prepareImage)
		ScaleExpectation.ExpectScale(GetControllerKey(box), expectations.Create, prepare.Name)
		if err := c.Create(ctx, prepare); err != nil {
			ScaleExpectation.ObserveScale(GetControllerKey(box), expectations.Create, prepare.Name)
			if !apierrors.IsAlreadyExists(err) {
				return "", err
			}
		}
		return "", CheckpointPreparationPending
	}
	owner := metav1.GetControllerOf(prepare)
	if prepare.Labels[agentsv1alpha1.CheckpointPrepareLabel] != string(cp.UID) || owner == nil || owner.APIVersion != agentsv1alpha1.GroupVersion.String() || owner.Kind != "Checkpoint" || owner.Name != cp.Name || owner.UID != cp.UID || prepare.Annotations[agentsv1alpha1.CheckpointPrepareSandboxAnnotation] != box.Name || prepare.Labels[agentsv1alpha1.CheckpointLabelSandboxUID] != string(box.UID) {
		return "", fmt.Errorf("checkpoint preparation Pod ownership mismatch")
	}
	if !prepare.DeletionTimestamp.IsZero() {
		return "", CheckpointPreparationPending
	}
	if prepare.Status.Phase == corev1.PodFailed || prepare.Status.Phase == corev1.PodSucceeded {
		if err := c.deletePreparationPod(ctx, box, prepare); err != nil {
			return "", err
		}
		return "", CheckpointPreparationPending
	}
	if prepare.Spec.NodeName == "" {
		return "", CheckpointPreparationPending
	}
	node := &corev1.Node{}
	if err := c.Get(ctx, types.NamespacedName{Name: prepare.Spec.NodeName}, node); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", err
		}
		if err := c.deletePreparationPod(ctx, box, prepare); err != nil {
			return "", err
		}
		return "", CheckpointPreparationPending
	}
	ready := false
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	if !ready || node.Spec.Unschedulable {
		if err := c.deletePreparationPod(ctx, box, prepare); err != nil {
			return "", err
		}
		return "", CheckpointPreparationPending
	}
	expected := string(prepare.UID) + ":" + prepare.Spec.NodeName + ":" + cp.Status.CheckpointLocation.Remote.SHA256
	if prepare.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation] != expected {
		return "", CheckpointPreparationPending
	}
	// Consume readiness only after successfully deleting the preparation Pod
	// with the same resourceVersion. Once the agent revokes readiness, stale
	// informer data must neither allow restore nor delete a replacement Pod.
	ScaleExpectation.ExpectScale(GetControllerKey(box), expectations.Delete, prepare.Name)
	if err := c.Delete(ctx, prepare, client.Preconditions{UID: &prepare.UID, ResourceVersion: &prepare.ResourceVersion}); err != nil {
		ScaleExpectation.ObserveScale(GetControllerKey(box), expectations.Delete, prepare.Name)
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return "", CheckpointPreparationPending
		}
		return "", err
	}
	// Release the preparation Pod's resources, then schedule the actual restore
	// Pod. Resource contention during handoff leaves it Pending, never on a
	// node that has not downloaded the artifacts.
	return prepare.Spec.NodeName, nil
}

func buildPreparationPod(box *agentsv1alpha1.Sandbox, desired *corev1.Pod, cp *agentsv1alpha1.Checkpoint, image string) *corev1.Pod {
	pod := desired.DeepCopy()
	pod.ObjectMeta = metav1.ObjectMeta{
		Name: preparationPodName(cp), Namespace: box.Namespace,
		Labels:          map[string]string{},
		Annotations:     map[string]string{agentsv1alpha1.CheckpointPrepareSandboxAnnotation: box.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cp, agentsv1alpha1.CheckpointControllerKind)},
	}
	// Preserve scheduling labels, resources, affinity, RuntimeClass, and volume constraints.
	for k, v := range desired.Labels {
		pod.Labels[k] = v
	}
	pod.Labels[utils.PodLabelCreatedBy] = utils.CreatedBySandbox
	pod.Labels[agentsv1alpha1.CheckpointPrepareLabel] = string(cp.UID)
	pod.Labels[agentsv1alpha1.CheckpointLabelSandboxUID] = string(box.UID)
	pod.Spec.NodeName = ""
	// Preserve user scheduling gates, but never expose the preparation Pod as a ready Service endpoint.
	pod.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: corev1.PodConditionType(agentsv1alpha1.CheckpointPrepareLabel)}}
	pod.Spec.AutomountServiceAccountToken = ptr.To(false)
	pod.Spec.TerminationGracePeriodSeconds = ptr.To(int64(0))
	pod.Spec.ActiveDeadlineSeconds = ptr.To(int64(1200))
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	pod.Spec.EphemeralContainers = nil
	for i, container := range pod.Spec.Containers {
		pod.Spec.Containers[i] = corev1.Container{Name: container.Name, Image: image, Resources: container.Resources, Ports: container.Ports}
	}
	for i, container := range pod.Spec.InitContainers {
		pod.Spec.InitContainers[i] = corev1.Container{Name: container.Name, Image: image, Resources: container.Resources, Ports: container.Ports, RestartPolicy: container.RestartPolicy}
	}
	if pod.Spec.NodeSelector == nil {
		pod.Spec.NodeSelector = map[string]string{}
	}
	// Preserve user node selectors by adding the requirement to every OR term.
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.NodeAffinity == nil {
		pod.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := pod.Spec.Affinity.NodeAffinity
	if na.RequiredDuringSchedulingIgnoredDuringExecution == nil || len(na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms) == 0 {
		na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{}}}
	}
	for i := range na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		term := &na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[i]
		term.MatchExpressions = append(term.MatchExpressions, corev1.NodeSelectorRequirement{Key: "agents.kruise.io/checkpoint", Operator: corev1.NodeSelectorOpIn, Values: []string{"true"}})
	}
	pod.Status = corev1.PodStatus{}
	return pod
}

func (c *PodControl) deletePreparationPod(ctx context.Context, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	ScaleExpectation.ExpectScale(GetControllerKey(box), expectations.Delete, pod.Name)
	if err := c.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil {
		ScaleExpectation.ObserveScale(GetControllerKey(box), expectations.Delete, pod.Name)
		return client.IgnoreNotFound(err)
	}
	return nil
}

func (c *PodControl) cleanupPreparationPods(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	if c.checkpointIDAnnotationKey == "" {
		return nil
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(box.Namespace), client.MatchingLabels{agentsv1alpha1.CheckpointLabelSandboxUID: string(box.UID)}); err != nil {
		return err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Labels[agentsv1alpha1.CheckpointPrepareLabel] == "" || pod.Annotations[agentsv1alpha1.CheckpointPrepareSandboxAnnotation] != box.Name {
			continue
		}
		if err := c.deletePreparationPod(ctx, box, pod); err != nil {
			return err
		}
	}
	return nil
}

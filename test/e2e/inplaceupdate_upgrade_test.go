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

package e2e

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

var _ = Describe("InplaceUpdate Upgrade via SandboxUpdateOps", func() {
	var (
		ctx          = context.Background()
		namespace    string
		initialImage = "centos:7"
		updateImage  = "centos:8"
		badImage     = "centos:non-existent-tag-999"
		batchLabel   = "e2e-inplace-batch"
	)

	BeforeEach(func() {
		namespace = createNamespace(ctx)
	})

	AfterEach(func() {
		ns := &corev1.Namespace{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: namespace}, ns); err == nil {
			_ = k8sClient.Delete(ctx, ns)
		}
	})

	// newInplaceSandbox creates a Sandbox whose UpgradePolicy is InplaceUpdate,
	// with the runtime init container and startup probe expected by the controller.
	newInplaceSandbox := func(name, labelValue string) *agentsv1alpha1.Sandbox {
		alwaysRestart := corev1.ContainerRestartPolicyAlways
		mounts := []corev1.VolumeMount{{Name: "envd-volume", MountPath: "/mnt/envd"}}
		volumes := []corev1.Volume{{
			Name:         "envd-volume",
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		}}
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels: map[string]string{
					batchLabel:                           labelValue,
					agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True,
				},
			},
			Spec: agentsv1alpha1.SandboxSpec{
				UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
					Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
				},
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							InitContainers: []corev1.Container{{
								Name:    "runtime",
								Image:   "openkruise/agent-runtime:v0.2.0",
								Command: []string{"sh", "/workspace/entrypoint.sh"},
								VolumeMounts: []corev1.VolumeMount{
									{Name: "envd-volume", MountPath: "/mnt/envd"},
								},
								Env:           []corev1.EnvVar{{Name: "ENVD_DIR", Value: "/mnt/envd"}},
								RestartPolicy: &alwaysRestart,
							}},
							Containers: []corev1.Container{{
								Name:    "test-container",
								Image:   initialImage,
								Command: []string{"/bin/bash", "-c", "sleep infinity"},
								Env:     []corev1.EnvVar{{Name: "ENVD_DIR", Value: "/mnt/envd"}},
								StartupProbe: &corev1.Probe{
									ProbeHandler: corev1.ProbeHandler{
										TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt(49983)},
									},
									FailureThreshold: 20,
									PeriodSeconds:    1,
								},
								VolumeMounts: mounts,
								Lifecycle: &corev1.Lifecycle{
									PostStart: &corev1.LifecycleHandler{
										Exec: &corev1.ExecAction{
											Command: []string{"sh", "/mnt/envd/envd-run.sh"},
										},
									},
								},
							}},
							Volumes:       volumes,
							RestartPolicy: corev1.RestartPolicyNever,
						},
					},
				},
			},
		}
	}

	// newInplaceOps creates a SandboxUpdateOps with the InplaceUpdate strategy.
	newInplaceOps := func(name, labelValue string, strategyType agentsv1alpha1.SandboxUpdateOpsStrategyType, patch runtime.RawExtension) *agentsv1alpha1.SandboxUpdateOps {
		maxUnavailable := intstr.FromInt(1)
		return &agentsv1alpha1.SandboxUpdateOps{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: agentsv1alpha1.SandboxUpdateOpsSpec{
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{batchLabel: labelValue},
				},
				UpdateStrategy: agentsv1alpha1.SandboxUpdateOpsStrategy{
					Type:           strategyType,
					MaxUnavailable: &maxUnavailable,
				},
				Patch: patch,
			},
		}
	}

	waitSandboxRunning := func(sbx *agentsv1alpha1.Sandbox) {
		Eventually(func() agentsv1alpha1.SandboxPhase {
			_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
			return sbx.Status.Phase
		}, 3*time.Minute, 500*time.Millisecond).Should(Equal(agentsv1alpha1.SandboxRunning), func() string {
			msg := fmt.Sprintf("sandbox %s stuck in phase %s", sbx.Name, sbx.Status.Phase)
			pod := &corev1.Pod{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, pod); err == nil {
				msg += fmt.Sprintf("\npodPhase: %s, containerStatuses: %v", pod.Status.Phase, pod.Status.ContainerStatuses)
			}
			return msg
		})
	}

	waitOpsPhase := func(ops *agentsv1alpha1.SandboxUpdateOps, phase agentsv1alpha1.SandboxUpdateOpsPhase, timeout time.Duration) {
		Eventually(func() agentsv1alpha1.SandboxUpdateOpsPhase {
			_ = k8sClient.Get(ctx, types.NamespacedName{Name: ops.Name, Namespace: ops.Namespace}, ops)
			return ops.Status.Phase
		}, timeout, time.Second).Should(Equal(phase), func() string {
			return fmt.Sprintf("ops %s stuck in phase %s, status: replicas=%d updated=%d failed=%d",
				ops.Name, ops.Status.Phase, ops.Status.Replicas, ops.Status.UpdatedReplicas, ops.Status.FailedReplicas)
		})
	}

	getUpgradingCondition := func(sbx *agentsv1alpha1.Sandbox) *metav1.Condition {
		_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
		for i := range sbx.Status.Conditions {
			if sbx.Status.Conditions[i].Type == string(agentsv1alpha1.SandboxConditionUpgrading) {
				return &sbx.Status.Conditions[i]
			}
		}
		return nil
	}

	// waitUpgradePodFailed asserts the sandbox reached a terminal in-place failure:
	// Upgrading condition is False with Reason=UpgradePodFailed.
	waitUpgradePodFailed := func(sbx *agentsv1alpha1.Sandbox, timeout time.Duration) {
		Eventually(func() bool {
			cond := getUpgradingCondition(sbx)
			return cond != nil && cond.Status == metav1.ConditionFalse &&
				cond.Reason == agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed
		}, timeout, time.Second).Should(BeTrue(), func() string {
			cond := getUpgradingCondition(sbx)
			if cond == nil {
				return fmt.Sprintf("no Upgrading condition on sandbox %s (phase=%s)", sbx.Name, sbx.Status.Phase)
			}
			return fmt.Sprintf("expected UpgradePodFailed, got reason=%s status=%s (phase=%s)", cond.Reason, cond.Status, sbx.Status.Phase)
		})
	}

	// waitPodImage asserts the pod container image matches the expected value.
	waitPodImage := func(sbx *agentsv1alpha1.Sandbox, expected string, timeout time.Duration) {
		Eventually(func() bool {
			pod := &corev1.Pod{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, pod); err != nil {
				return false
			}
			return len(pod.Spec.Containers) > 0 && pod.Spec.Containers[0].Image == expected
		}, timeout, time.Second).Should(BeTrue(), "pod %s image should be %s", sbx.Name, expected)
	}

	// waitSandboxStaysUpgrading asserts the sandbox remains in Upgrading for
	// the given duration, confirming a transient (non-terminal) failure.
	//
	// Image pull failure remains transient when the Pod's restart policy
	// permits retries after the old container stops. Completion requires
	// the target image to be Running, not merely present in the Pod spec.
	waitSandboxStaysUpgrading := func(sbx *agentsv1alpha1.Sandbox, duration time.Duration) {
		Consistently(func() agentsv1alpha1.SandboxPhase {
			_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
			return sbx.Status.Phase
		}, duration, 2*time.Second).Should(Equal(agentsv1alpha1.SandboxUpgrading),
			"sandbox %s should stay Upgrading (transient failure)", sbx.Name)
	}

	// waitOpsDeleted deletes the ops and waits for the finalizer to finish
	// cleanup (label/annotation removal from matched sandboxes) so the object
	// is fully gone. The validating webhook rejects new SandboxUpdateOps while
	// an existing non-terminal (non-Completed/Failed) ops is present in the
	// namespace, so transient-failure scenarios must delete the prior ops
	// before creating a corrective one.
	waitOpsDeleted := func(ops *agentsv1alpha1.SandboxUpdateOps) {
		Expect(k8sClient.Delete(ctx, ops)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: ops.Name, Namespace: ops.Namespace}, ops))
		}, 30*time.Second, time.Second).Should(BeTrue(), "ops %s should be fully deleted", ops.Name)
	}

	// --- Helpers for building SUO patches ---

	patchImage := func(image string) runtime.RawExtension {
		return mustMarshalPatch(corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "test-container", Image: image}},
			},
		})
	}

	patchImageAndResources := func(image string, req, lim corev1.ResourceList) runtime.RawExtension {
		return mustMarshalPatch(corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:      "test-container",
					Image:     image,
					Resources: corev1.ResourceRequirements{Requests: req, Limits: lim},
				}},
			},
		})
	}

	patchCommand := func(cmd []string) runtime.RawExtension {
		return mustMarshalPatch(corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "test-container", Command: cmd}},
			},
		})
	}

	// =========================================================================
	// Success scenarios
	// =========================================================================

	Context("Success", func() {
		It("should upgrade container image in place", func() {
			labelValue := fmt.Sprintf("inplace-img-ok-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-img-ok-%d", time.Now().UnixNano()), labelValue)
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			originalPod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, originalPod)).To(Succeed())

			By("Creating SandboxUpdateOps with InplaceUpdate strategy to update image")
			ops := newInplaceOps(
				fmt.Sprintf("ops-inplace-img-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImage(updateImage),
			)
			Expect(k8sClient.Create(ctx, ops)).To(Succeed())

			By("Waiting for Ops to reach Completed")
			waitOpsPhase(ops, agentsv1alpha1.SandboxUpdateOpsCompleted, 5*time.Minute)

			By("Verifying sandbox returned to Running")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 2*time.Minute, time.Second).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying pod image was updated in place (same pod name)")
			waitPodImage(sbx, updateImage, 2*time.Minute)

			By("Verifying that the Pod with the same UID actually runs the target image")
			pod := waitInplacePodObserved(ctx, sbx, originalPod.UID, map[string]string{"test-container": updateImage}, nil)
			Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
		})

		It("should upgrade image and resize CPU in place preserving QoS", func() {
			labelValue := fmt.Sprintf("inplace-res-ok-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-res-ok-%d", time.Now().UnixNano()), labelValue)
			// Start with Burstable QoS: cpu request=250m, limit=500m.
			sbx.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
			}
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			originalPod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, originalPod)).To(Succeed())

			By("Creating SandboxUpdateOps to update image + resize CPU to 1/1 (still Burstable)")
			ops := newInplaceOps(
				fmt.Sprintf("ops-inplace-res-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImageAndResources(updateImage,
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				),
			)
			Expect(k8sClient.Create(ctx, ops)).To(Succeed())

			By("Waiting for Ops to reach Completed")
			waitOpsPhase(ops, agentsv1alpha1.SandboxUpdateOpsCompleted, 5*time.Minute)

			By("Verifying sandbox returned to Running")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 2*time.Minute, time.Second).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying that kubelet applied the image and CPU changes without recreating the Pod")
			pod := waitInplacePodObserved(ctx, sbx, originalPod.UID,
				map[string]string{"test-container": updateImage},
				map[string]corev1.ResourceRequirements{"test-container": {
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				}})

			By("Verifying QoS class remains Burstable")
			Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSBurstable))
		})

		It("should complete successive SUO image, resource, and metadata upgrades on the same Pod", func() {
			labelValue := fmt.Sprintf("inplace-rounds-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(labelValue, labelValue)
			initialResources := corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
			}
			targetResources := corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			}
			sbx.Spec.Template.Spec.Containers[0].Resources = initialResources
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, pod)).To(Succeed())
			uid := pod.UID
			rounds := []struct {
				name      string
				patch     runtime.RawExtension
				resources corev1.ResourceRequirements
			}{
				{"image", patchImage(updateImage), initialResources},
				{"resources", patchImageAndResources(updateImage, targetResources.Requests, targetResources.Limits), targetResources},
				{"metadata", mustMarshalPatch(corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"e2e-suo-round": "metadata"},
				}}), targetResources},
			}
			for _, round := range rounds {
				By("Starting the next SUO after the previous round completes: " + round.name)
				ops := newInplaceOps(fmt.Sprintf("ops-round-%s-%d", round.name, time.Now().UnixNano()), labelValue,
					agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate, round.patch)
				Expect(k8sClient.Create(ctx, ops)).To(Succeed())
				waitOpsPhase(ops, agentsv1alpha1.SandboxUpdateOpsCompleted, 5*time.Minute)
				Expect(ops.Status.UpdatedReplicas).To(Equal(int32(1)))
				Expect(ops.Status.FailedReplicas).To(BeZero())
				waitSandboxRunning(sbx)
				pod = waitInplacePodObserved(ctx, sbx, uid, map[string]string{"test-container": updateImage},
					map[string]corev1.ResourceRequirements{"test-container": round.resources})
				Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSBurstable))
			}
			Expect(pod.Annotations["e2e-suo-round"]).To(Equal("metadata"))
		})

		It("should complete an in-place upgrade with PreUpgrade/PostUpgrade on the same Pod", func() {
			labelValue := fmt.Sprintf("inplace-hooks-ok-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(labelValue, labelValue)
			// emptyDir survives an in-place upgrade: PreUpgrade writes a marker and PostUpgrade checks it,
			// verifying hook execution order and that the Pod was not replaced.
			sbx.Spec.Template.Spec.Volumes = append(sbx.Spec.Template.Spec.Volumes, corev1.Volume{
				Name:         "upgrade-marker",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			})
			sbx.Spec.Template.Spec.Containers[0].VolumeMounts = append(sbx.Spec.Template.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{Name: "upgrade-marker", MountPath: "/mnt/upgrade-marker"})
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			originalPod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, originalPod)).To(Succeed())

			By("Creating an InplaceUpdate SUO with upgrade hooks to update the image")
			ops := newInplaceOps(
				fmt.Sprintf("ops-inplace-hooks-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImage(updateImage),
			)
			ops.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{
				PreUpgrade: &agentsv1alpha1.UpgradeAction{
					Exec:           &corev1.ExecAction{Command: []string{"/bin/bash", "-c", "touch /mnt/upgrade-marker/pre-done"}},
					TimeoutSeconds: 30,
				},
				PostUpgrade: &agentsv1alpha1.UpgradeAction{
					Exec:           &corev1.ExecAction{Command: []string{"/bin/bash", "-c", "test -f /mnt/upgrade-marker/pre-done"}},
					TimeoutSeconds: 30,
				},
			}
			Expect(k8sClient.Create(ctx, ops)).To(Succeed())

			By("Waiting for SUO completion")
			waitOpsPhase(ops, agentsv1alpha1.SandboxUpdateOpsCompleted, 5*time.Minute)
			Expect(ops.Status.UpdatedReplicas).To(Equal(int32(1)))
			Expect(ops.Status.FailedReplicas).To(BeZero())

			By("Verifying that the Pod with the same UID actually runs the target image")
			pod := waitInplacePodObserved(ctx, sbx, originalPod.UID, map[string]string{"test-container": updateImage}, nil)

			By("Waiting for the upgraded Sandbox to be Running and Ready")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sbx), sbx)).To(Succeed())
				g.Expect(sbx.Status.Phase).To(Equal(agentsv1alpha1.SandboxRunning))
				upgradeCond := meta.FindStatusCondition(sbx.Status.Conditions, string(agentsv1alpha1.SandboxConditionUpgrading))
				g.Expect(upgradeCond).NotTo(BeNil())
				g.Expect(upgradeCond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(upgradeCond.Reason).To(Equal(agentsv1alpha1.SandboxUpgradingReasonSucceeded))
				readyCond := meta.FindStatusCondition(sbx.Status.Conditions, string(agentsv1alpha1.SandboxConditionReady))
				g.Expect(readyCond).NotTo(BeNil())
				g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue), "Ready reason=%s: %s", readyCond.Reason, readyCond.Message)
			}, 3*time.Minute, time.Second).Should(Succeed())
			Expect(sbx.Status.SandboxIp).To(Equal(pod.Status.PodIP))

			By("Verifying in-place update and upgrade success events without replacement or hook failure events")
			Eventually(func(g Gomega) {
				reasons := sandboxEventReasons(ctx, g, sbx)
				g.Expect(reasons).To(HaveKey("UpgradePodInplaceUpdate"))
				g.Expect(reasons).To(HaveKey("UpgradeSucceeded"))
				g.Expect(reasons).NotTo(HaveKey("UpgradePodReplaced"))
				g.Expect(reasons).NotTo(HaveKey("PreUpgradeFailed"))
				g.Expect(reasons).NotTo(HaveKey("PostUpgradeFailed"))
			}, 30*time.Second, time.Second).Should(Succeed())
		})
	})

	// =========================================================================
	// Terminal failure scenarios (UpgradePodFailed, no retry)
	// =========================================================================

	Context("Terminal failure", func() {
		It("should fail terminally when hash-immutable part changes (command)", func() {
			labelValue := fmt.Sprintf("inplace-cmd-fail-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-cmd-fail-%d", time.Now().UnixNano()), labelValue)
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)
			originalSpec := sbx.Spec.DeepCopy()
			originalPod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, originalPod)).To(Succeed())

			By("Creating SandboxUpdateOps to change command (hash-immutable field)")
			ops := newInplaceOps(
				fmt.Sprintf("ops-cmd-fail-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchCommand([]string{"/bin/bash", "-c", "sleep 3600"}),
			)
			Expect(k8sClient.Create(ctx, ops)).To(Succeed())

			By("Verifying SUO reaches Failed (patch rejected by pre-validation)")
			waitOpsPhase(ops, agentsv1alpha1.SandboxUpdateOpsFailed, 3*time.Minute)

			By("Verifying sandbox stays Running (template was never patched)")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 30*time.Second, time.Second).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying pre-validation failure is reported on the SUO without claiming or changing the Sandbox")
			Expect(ops.Status.ObservedGeneration).To(Equal(ops.Generation))
			Expect(ops.Status.Replicas).To(Equal(int32(1)))
			Expect(ops.Status.FailedReplicas).To(Equal(int32(1)))
			Expect(ops.Status.UpdatedReplicas).To(BeZero())
			Expect(sbx.Spec).To(Equal(*originalSpec))
			Expect(sbx.Labels).NotTo(HaveKey(agentsv1alpha1.LabelSandboxUpdateOps))
			Expect(sbx.Labels).NotTo(HaveKey(agentsv1alpha1.LabelSandboxUpgradeFailed))
			Expect(getUpgradingCondition(sbx)).To(BeNil())
			Eventually(func(g Gomega) {
				events := &corev1.EventList{}
				g.Expect(k8sClient.List(ctx, events, client.InNamespace(namespace),
					client.MatchingFields{"involvedObject.uid": string(ops.UID)})).To(Succeed())
				g.Expect(events.Items).To(ContainElement(And(
					HaveField("Type", corev1.EventTypeWarning), HaveField("Reason", "ValidationFailed"))))
			}, 30*time.Second, time.Second).Should(Succeed())

			By("Verifying pod command was NOT changed (patch rejected before delivery)")
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, pod)).To(Succeed())
			Expect(pod.UID).To(Equal(originalPod.UID), "pre-validation must not recreate the Pod")
			Expect(pod.Spec).To(Equal(originalPod.Spec), "pre-validation must not change the Pod spec")
		})
	})

	Context("Covered resource targets", func() {
		It("should complete when the pod resources cover the requested target", func() {
			labelValue := fmt.Sprintf("inplace-qos-covered-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-qos-covered-%d", time.Now().UnixNano()), labelValue)
			// Start Guaranteed: every container (including the sidecar init
			// container) must have request==limit for both CPU and memory.
			sbx.Spec.Template.Spec.InitContainers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			}
			sbx.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			}
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			By("Creating SandboxUpdateOps with a CPU target covered by the pod")
			ops := newInplaceOps(
				fmt.Sprintf("ops-qos-covered-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImageAndResources(initialImage,
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
				),
			)
			Expect(k8sClient.Create(ctx, ops)).To(Succeed())

			By("Verifying SandboxUpdateOps completes")
			waitOpsPhase(ops, agentsv1alpha1.SandboxUpdateOpsCompleted, 3*time.Minute)

			By("Verifying pod QoS remains Guaranteed")
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, pod)).To(Succeed())
			Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed))

			By("Verifying pod spec resources remain the automatic 500m values")
			req := pod.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
			lim := pod.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
			Expect(req.MilliValue()).To(Equal(int64(500)), "pod spec request should remain 500m")
			Expect(lim.MilliValue()).To(Equal(int64(500)), "pod spec limit should remain 500m")
		})
	})

	// =========================================================================
	// Transient failure (bad image, stays InplaceUpdating)
	// =========================================================================

	Context("Transient failure", func() {
		It("should stay upgrading when image pull fails (no terminal failure)", func() {
			labelValue := fmt.Sprintf("inplace-badimg-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-badimg-%d", time.Now().UnixNano()), labelValue)
			// Keep retrying the image pull instead of terminating a Never-restart Pod.
			sbx.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyAlways
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			By("Creating SandboxUpdateOps with a non-pullable image")
			ops := newInplaceOps(
				fmt.Sprintf("ops-badimg-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImage(badImage),
			)
			Expect(k8sClient.Create(ctx, ops)).To(Succeed())

			By("Verifying sandbox enters Upgrading")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 2*time.Minute, time.Second).Should(Equal(agentsv1alpha1.SandboxUpgrading))

			By("Verifying pod image was patched to bad image (patch delivered)")
			waitPodImage(sbx, badImage, 2*time.Minute)

			By("Verifying sandbox stays Upgrading (transient failure, not terminal)")
			waitSandboxStaysUpgrading(sbx, 60*time.Second)

			By("Verifying Upgrading condition is not UpgradePodFailed (still in progress)")
			cond := getUpgradingCondition(sbx)
			Expect(cond).NotTo(BeNil(), "Upgrading condition should exist")
			// During an in-progress upgrade, Status=False (not yet complete) and
			// Reason=UpgradePod. Status=True means succeeded; Reason=UpgradePodFailed
			// means terminal failure.
			Expect(cond.Status).To(Equal(metav1.ConditionFalse), "Upgrading should be False (still in progress)")
			Expect(cond.Reason).NotTo(Equal(agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed),
				"should not be terminal failure during transient image pull failure")
		})
	})

	// =========================================================================
	// Recovery after failure (user follow-up operations)
	// =========================================================================

	Context("Recovery after failure", func() {
		It("should recover from transient bad image by switching to Recreate", func() {
			labelValue := fmt.Sprintf("inplace-recover-badimg-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-rcv-bad-%d", time.Now().UnixNano()), labelValue)
			sbx.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyAlways
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			By("Step 1: creating SUO with bad image to trigger transient failure")
			opsBad := newInplaceOps(
				fmt.Sprintf("ops-rcv-bad-1-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImage(badImage),
			)
			Expect(k8sClient.Create(ctx, opsBad)).To(Succeed())

			By("Waiting for sandbox to enter Upgrading")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 2*time.Minute, time.Second).Should(Equal(agentsv1alpha1.SandboxUpgrading))

			By("Verifying pod image was patched to bad image (patch delivered)")
			waitPodImage(sbx, badImage, 2*time.Minute)

			By("Verifying sandbox stays Upgrading (transient failure)")
			waitSandboxStaysUpgrading(sbx, 30*time.Second)

			By("Deleting the transient-failure SUO (validating webhook blocks concurrent Updating ops)")
			waitOpsDeleted(opsBad)

			By("Step 2: user switches to Recreate strategy with corrected image")
			opsGood := newInplaceOps(
				fmt.Sprintf("ops-rcv-bad-2-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyRecreate,
				patchImage(updateImage),
			)
			Expect(k8sClient.Create(ctx, opsGood)).To(Succeed())

			By("Verifying the Recreate SUO reaches Completed")
			waitOpsPhase(opsGood, agentsv1alpha1.SandboxUpdateOpsCompleted, 5*time.Minute)

			By("Verifying sandbox recovered to Running")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 2*time.Minute, time.Second).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying pod image is now the corrected image")
			waitPodImage(sbx, updateImage, 2*time.Minute)
		})

		It("should recover from terminal hash-immutable failure by switching to Recreate", func() {
			labelValue := fmt.Sprintf("inplace-recover-cmd-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-rcv-cmd-%d", time.Now().UnixNano()), labelValue)
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			By("Step 1: creating SUO with command change to trigger terminal failure")
			opsFail := newInplaceOps(
				fmt.Sprintf("ops-rcv-cmd-1-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchCommand([]string{"/bin/bash", "-c", "sleep 3600"}),
			)
			Expect(k8sClient.Create(ctx, opsFail)).To(Succeed())

			By("Waiting for SUO to reach Failed (pre-validation rejected the patch)")
			waitOpsPhase(opsFail, agentsv1alpha1.SandboxUpdateOpsFailed, 3*time.Minute)

			By("Step 2: user switches to Recreate strategy with image change (new revision)")
			opsRecreate := newInplaceOps(
				fmt.Sprintf("ops-rcv-cmd-2-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyRecreate,
				patchImage(updateImage),
			)
			Expect(k8sClient.Create(ctx, opsRecreate)).To(Succeed())

			By("Verifying the Recreate SUO reaches Completed")
			waitOpsPhase(opsRecreate, agentsv1alpha1.SandboxUpdateOpsCompleted, 5*time.Minute)

			By("Verifying sandbox recovered to Running")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 2*time.Minute, time.Second).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying pod image is updated (pod replaced via Recreate)")
			waitPodImage(sbx, updateImage, 2*time.Minute)
		})

		// These SUO recovery scenarios exercise replacement through Recreate.
		// Same-Pod image recovery requires a restart policy that permits retries:
		// with Never, a failed replacement image pull can leave the old container
		// terminated and the Pod terminal, even after spec.image is corrected.

		It("should recover from terminal QoS failure by rolling back resources", func() {
			labelValue := fmt.Sprintf("inplace-rollback-qos-%d", time.Now().UnixNano())
			sbx := newInplaceSandbox(fmt.Sprintf("inplace-rlb-qos-%d", time.Now().UnixNano()), labelValue)
			// Start Guaranteed: every container (including the sidecar init
			// container) must have request==limit for both CPU and memory.
			sbx.Spec.Template.Spec.InitContainers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			}
			sbx.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			}
			Expect(k8sClient.Create(ctx, sbx)).To(Succeed())
			waitSandboxRunning(sbx)

			By("Using an upscale that requires resizing to trigger Guaranteed -> Burstable rejection")
			opsFail := newInplaceOps(
				fmt.Sprintf("ops-rlb-qos-1-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImageAndResources(initialImage,
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("750m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
					corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")},
				),
			)
			Expect(k8sClient.Create(ctx, opsFail)).To(Succeed())

			By("Verifying sandbox reaches UpgradePodFailed (QoS changed Guaranteed -> Burstable)")
			waitUpgradePodFailed(sbx, 3*time.Minute)

			By("Verifying pod resources were NOT patched (QoS check runs before Update)")
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, pod)).To(Succeed())
			Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed), "pod QoS should remain Guaranteed")

			By("Deleting the terminal-failure SUO (validating webhook blocks concurrent ops)")
			waitOpsDeleted(opsFail)

			By("Step 2: user rolls back resources to original Guaranteed values")
			opsRecover := newInplaceOps(
				fmt.Sprintf("ops-rlb-qos-2-%d", time.Now().UnixNano()),
				labelValue,
				agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate,
				patchImageAndResources(initialImage,
					corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
					corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				),
			)
			Expect(k8sClient.Create(ctx, opsRecover)).To(Succeed())

			By("Verifying the recovery SUO reaches Completed")
			waitOpsPhase(opsRecover, agentsv1alpha1.SandboxUpdateOpsCompleted, 5*time.Minute)

			By("Verifying sandbox recovered to Running")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, sbx)
				return sbx.Status.Phase
			}, 2*time.Minute, time.Second).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying pod resources are back to original Guaranteed values")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbx.Name, Namespace: sbx.Namespace}, pod)).To(Succeed())
			req := pod.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
			Expect(req.MilliValue()).To(Equal(int64(500)), "pod spec request should be 500m")
			Expect(pod.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed), "pod QoS should be Guaranteed")
		})
	})
})

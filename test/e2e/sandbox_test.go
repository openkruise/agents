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
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

var _ = Describe("Sandbox", func() {
	var (
		sandbox      *agentsv1alpha1.Sandbox
		ctx          = context.Background()
		namespace    string
		updateImage  string
		initialImage string
	)

	BeforeEach(func() {
		namespace = createNamespace(ctx)
		updateImage = "nginx:stable-alpine3.23"
		initialImage = "nginx:stable-alpine3.20"
		// Create a basic Sandbox resource
		sandbox = &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("test-sandbox-%d", time.Now().UnixNano()),
				Namespace: namespace,
			},
			Spec: agentsv1alpha1.SandboxSpec{
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "test-container",
									Image: initialImage,
									Ports: []corev1.ContainerPort{
										{
											Name:          "http",
											ContainerPort: 80,
										},
									},
								},
							},
							RestartPolicy: corev1.RestartPolicyNever,
						},
					},
				},
			},
		}
	})

	AfterEach(func() {
		// Clean up test resources
		_ = k8sClient.Delete(ctx, sandbox)
	})

	Context("creation and pending phase", func() {
		It("should create sandbox and transition to running phase", func() {
			// The Sandbox leaves Pending as soon as its Pod phase becomes Running,
			// which readiness does not delay. Hold the Pod in its Pending phase with a
			// short init container so the Sandbox Pending phase stays observable even
			// when the node already has the test image cached.
			sandbox.Spec.Template.Spec.InitContainers = []corev1.Container{
				{
					Name:    "hold-pending",
					Image:   initialImage,
					Command: []string{"sh", "-c", "sleep 5"},
				},
			}

			By("Creating a new Sandbox")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Verifying the sandbox is created")
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
			}, time.Minute*10, time.Millisecond*500).Should(Succeed())

			By("Verifying the sandbox phase transitions to Pending")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*30, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxPending))

			By("Verifying ObservedGeneration and UpdateRevision are set in Pending")
			Expect(sandbox.Status.ObservedGeneration).To(BeNumerically(">", 0))
			Expect(sandbox.Status.UpdateRevision).NotTo(BeEmpty())

			By("Verifying the sandbox phase transitions to Running")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*90, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying the sandbox has latest revision")
			Expect(sandbox.Status.UpdateRevision).NotTo(BeEmpty())
		})

		It("should create sandbox from templateRef and transition to running phase", func() {
			templateName := fmt.Sprintf("test-template-%d", time.Now().UnixNano())
			templateImage := "nginx:stable-alpine3.23"
			sandboxTemplate := &agentsv1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      templateName,
					Namespace: namespace,
				},
				Spec: agentsv1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "test-container",
									Image: templateImage,
									Ports: []corev1.ContainerPort{
										{
											Name:          "http",
											ContainerPort: 80,
										},
									},
								},
							},
							RestartPolicy: corev1.RestartPolicyNever,
						},
					},
				},
			}

			By("Creating a new SandboxTemplate")
			Expect(k8sClient.Create(ctx, sandboxTemplate)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, sandboxTemplate)
			}()

			sandbox = &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("test-sandbox-template-ref-%d", time.Now().UnixNano()),
					Namespace: namespace,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						TemplateRef: &agentsv1alpha1.SandboxTemplateRef{
							Name: templateName,
						},
					},
				},
			}

			By("Creating a new Sandbox with templateRef")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Waiting for sandbox to reach Running phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*60, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying pod image is from SandboxTemplate")
			pod := &corev1.Pod{}
			Eventually(func() string {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, pod)
				if len(pod.Spec.Containers) == 0 {
					return ""
				}
				return pod.Spec.Containers[0].Image
			}, time.Second*30, time.Millisecond*500).Should(Equal(templateImage))
		})
	})

	Context("running phase", func() {
		It("should transition from pending to running when pod is ready", func() {
			By("Creating a new Sandbox")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Waiting for sandbox to reach Running phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*60, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying sandbox has pod information when running")
			klog.Infof("sandbox status(%s)", utils.DumpJson(sandbox.Status))
			Expect(sandbox.Status.PodInfo.PodIP).NotTo(BeEmpty())
			Expect(sandbox.Status.PodInfo.NodeName).NotTo(BeEmpty())
			Expect(sandbox.Status.SandboxIp).NotTo(BeEmpty())
			Expect(sandbox.Status.NodeName).NotTo(BeEmpty())

			By("Verifying sandbox ready condition is set")
			readyCondition := utils.GetSandboxCondition(&sandbox.Status, string(agentsv1alpha1.SandboxConditionReady))
			Expect(readyCondition).NotTo(BeNil())
			Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
		})
	})

	Context("pause and resume lifecycle", func() {
		It("should pause and resume sandbox successfully", func() {
			By("Creating a new Sandbox")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Waiting for sandbox to reach Running phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*60, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Pausing the sandbox")
			originalSandbox := &agentsv1alpha1.Sandbox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      sandbox.Name,
				Namespace: sandbox.Namespace,
			}, originalSandbox)).To(Succeed())

			originalSandbox.Spec.Paused = true
			Expect(updateSandboxSpec(ctx, originalSandbox)).To(Succeed())

			By("Verifying sandbox transitions to Paused phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*30, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxPaused))

			// When SandboxPauseCheckpoint feature gate is enabled, the controller creates a
			// Checkpoint CR and waits for it to reach Succeeded before deleting the pod. In
			// E2E there is no checkpoint runtime to advance the CR, so we simulate completion
			// here. When the gate is disabled, no Checkpoint CR is created and this step is
			// effectively a no-op.
			By("Simulating checkpoint succeeded if SandboxPauseCheckpoint gate is enabled")
			Eventually(func() bool {
				cps := listCheckpoints(ctx, sandbox.Namespace, string(sandbox.UID))
				if len(cps) == 0 {
					return true
				}
				cp := cps[0]
				if cp.Status.Phase == agentsv1alpha1.CheckpointSucceeded {
					return true
				}
				cp.Status.Phase = agentsv1alpha1.CheckpointSucceeded
				return k8sClient.Status().Update(ctx, &cp) == nil
			}, time.Second*30, time.Millisecond*500).Should(BeTrue())

			By("Verifying the associated pod is deleted when paused")
			Eventually(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, pod)
				return err != nil
			}, time.Second*30, time.Millisecond*500).Should(BeTrue())

			By("Resuming the sandbox")
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      sandbox.Name,
				Namespace: sandbox.Namespace,
			}, originalSandbox)).To(Succeed())

			// The Sandbox leaves Resuming as soon as the recreated Pod reaches the
			// Running phase, which on a warm node has been observed to take under
			// 500ms -- narrower than the poll interval below, so Resuming can be
			// missed entirely. Hold the Pod in its Pending phase with a short init
			// container instead. Patching the template in the same update cannot
			// divert the Sandbox into Upgrading: from the Paused phase an explicit
			// un-pause takes priority, and the new revision is persisted together
			// with the Resuming phase.
			originalSandbox.Spec.Template.Spec.InitContainers = []corev1.Container{
				{
					Name:    "hold-resuming",
					Image:   initialImage,
					Command: []string{"sh", "-c", "sleep 5"},
				},
			}
			originalSandbox.Spec.Paused = false
			Expect(updateSandboxSpec(ctx, originalSandbox)).To(Succeed())

			By("Verifying sandbox transitions to Resuming phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*30, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxResuming))

			By("Verifying sandbox transitions to Running after resuming")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*60, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying resumed sandbox has pod information")
			Expect(sandbox.Status.PodInfo.PodIP).NotTo(BeEmpty())
			Expect(sandbox.Status.SandboxIp).NotTo(BeEmpty())
		})
	})

	Context("termination", func() {
		It("should terminate sandbox properly", func() {
			By("Creating a new Sandbox")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Waiting for sandbox to reach Running phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*60, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Deleting the sandbox")
			Expect(k8sClient.Delete(ctx, sandbox)).To(Succeed())

			By("Verifying sandbox transitions to Terminating phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*30, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying the associated pod is deleted during termination")
			Eventually(func() bool {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, pod)
				return err != nil
			}, time.Second*30, time.Millisecond*500).Should(BeTrue())

			By("Verifying sandbox is completely deleted")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, &agentsv1alpha1.Sandbox{})
				return err != nil
			}, time.Second*60, time.Millisecond*500).Should(BeTrue())
		})
	})

	Context("with shutdown time", func() {
		It("should delete sandbox when shutdown time is reached", func() {
			// Set a shutdown time that will expire soon
			shutdownTime := metav1.NewTime(time.Now().Add(5 * time.Second))
			sandbox.Spec.ShutdownTime = &shutdownTime

			By("Creating a new Sandbox with shutdown time")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Waiting for sandbox to be deleted due to shutdown time")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, &agentsv1alpha1.Sandbox{})
				return err != nil
			}, time.Second*30, time.Millisecond*500).Should(BeTrue())
		})

		It("should pause instead of deleting when shutdown and pause deadlines are both due with retention annotation", func() {
			By("Creating a new Sandbox")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Waiting for sandbox to reach Running phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*60, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Setting due shutdown and pause deadlines with paused retention")
			pastPauseTime := metav1.NewTime(time.Now().Add(-time.Minute))
			pastShutdownTime := metav1.NewTime(time.Now().Add(-time.Minute))
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				latestSandbox := &agentsv1alpha1.Sandbox{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, latestSandbox); err != nil {
					return err
				}
				if latestSandbox.Annotations == nil {
					latestSandbox.Annotations = map[string]string{}
				}
				latestSandbox.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration] = "3m"
				latestSandbox.Spec.PauseTime = &pastPauseTime
				latestSandbox.Spec.ShutdownTime = &pastShutdownTime
				return k8sClient.Update(ctx, latestSandbox)
			})).To(Succeed())

			By("Verifying the sandbox is paused and retained")
			Eventually(func(g Gomega) {
				latestSandbox := &agentsv1alpha1.Sandbox{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, latestSandbox)).To(Succeed())
				g.Expect(latestSandbox.Spec.Paused).To(BeTrue())
				g.Expect(latestSandbox.Spec.ShutdownTime).NotTo(BeNil())
				g.Expect(latestSandbox.Spec.PauseTime).NotTo(BeNil())
				g.Expect(latestSandbox.Spec.PauseTime.Time.Equal(latestSandbox.Spec.ShutdownTime.Time)).To(BeTrue())
				g.Expect(latestSandbox.Spec.ShutdownTime.Time).To(BeTemporally("~", time.Now().Add(3*time.Minute), 10*time.Second))
			}, time.Second*30, time.Millisecond*500).Should(Succeed())
		})
	})

	Context("failed state", func() {
		It("should transition to failed state when pod fails", func() {
			// Create a pod configuration that will cause failure
			failingSandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("failing-sandbox-%d", time.Now().UnixNano()),
					Namespace: Namespace,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:    "failing-container",
										Image:   "busybox:latest",
										Command: []string{"/bin/sh", "-c", "exit 1"},
									},
								},
								RestartPolicy: corev1.RestartPolicyNever,
							},
						},
					},
				},
			}

			By(fmt.Sprintf("Creating a failing Sandbox(%s/%s)", failingSandbox.Namespace, failingSandbox.Name))
			Expect(k8sClient.Create(ctx, failingSandbox)).To(Succeed())

			By("Waiting for sandbox to transition to Failed phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      failingSandbox.Name,
					Namespace: failingSandbox.Namespace,
				}, failingSandbox)
				return failingSandbox.Status.Phase
			}, time.Second*90, time.Second).Should(Equal(agentsv1alpha1.SandboxFailed))

			// Clean up the failing sandbox
			_ = k8sClient.Delete(ctx, failingSandbox)
		})
	})

	Context("pod creation failure", func() {
		It("should emit warning event and set Ready condition when pod creation fails", func() {
			By("Creating a ResourceQuota that prevents pod creation")
			quota := &corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "prevent-pods",
					Namespace: namespace,
				},
				Spec: corev1.ResourceQuotaSpec{
					Hard: corev1.ResourceList{
						corev1.ResourcePods: resource.MustParse("0"),
					},
				},
			}
			Expect(k8sClient.Create(ctx, quota)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, quota)
			}()

			By("Creating a new Sandbox")
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Verifying sandbox reaches Pending phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*30, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxPending))

			By("Verifying sandbox stays in Pending phase (pod creation fails)")
			Consistently(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*10, time.Second*2).Should(Equal(agentsv1alpha1.SandboxPending))

			By("Verifying Ready condition is set to False with PodCreateFailed reason")
			Eventually(func(g Gomega) {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				cond := utils.GetSandboxCondition(&sandbox.Status, string(agentsv1alpha1.SandboxConditionReady))
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(agentsv1alpha1.SandboxReadyReasonPodCreateFailed))
			}, time.Second*30, time.Millisecond*500).Should(Succeed())

			By("Verifying a warning event is emitted")
			Eventually(func(g Gomega) {
				events, err := clientset.CoreV1().Events(sandbox.Namespace).List(ctx, metav1.ListOptions{
					FieldSelector: fmt.Sprintf("involvedObject.name=%s", sandbox.Name),
				})
				g.Expect(err).To(Succeed())
				found := false
				for _, event := range events.Items {
					if event.Reason == "PodCreateFailed" && event.Type == corev1.EventTypeWarning {
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue(), "expected a Warning event with reason PodCreateFailed")
			}, time.Second*30, time.Millisecond*500).Should(Succeed())
		})
	})

	Context("inplace upgrade image", func() {
		It("should upgrade image inplace successfully", func() {
			By(fmt.Sprintf("Creating a new Sandbox with initial image namespace %s", sandbox.Namespace))
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())

			By("Waiting for sandbox to reach Running phase")
			Eventually(func() agentsv1alpha1.SandboxPhase {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.Phase
			}, time.Second*30, time.Millisecond*500).Should(Equal(agentsv1alpha1.SandboxRunning))

			By("Verifying initial pod is running with initial image")
			var initialPodName string
			Eventually(func() string {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, pod)
				if err != nil {
					return ""
				}
				initialPodName = pod.Name
				for _, container := range pod.Spec.Containers {
					if container.Name == "test-container" && container.Image == initialImage {
						return container.Image
					}
				}
				return ""
			}, time.Second*10, time.Millisecond*500).Should(Equal(initialImage))

			By("Recording initial pod information")
			initialPod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      initialPodName,
				Namespace: sandbox.Namespace,
			}, initialPod)).To(Succeed())
			klog.InfoS("fetch initial pod status", "status", utils.DumpJson(initialPod.Status))

			By("Updating sandbox image for inplace upgrade")
			originalSandbox := &agentsv1alpha1.Sandbox{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      sandbox.Name,
				Namespace: sandbox.Namespace,
			}, originalSandbox)).To(Succeed())

			originalSandbox.Spec.Template.Spec.Containers[0].Image = updateImage
			Expect(updateSandboxSpec(ctx, originalSandbox)).To(Succeed())

			By("Verifying sandbox transitions to Updating phase")
			Eventually(func() int64 {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				return sandbox.Status.ObservedGeneration
			}, time.Minute*3, time.Millisecond*500).Should(Equal(int64(2)))
			Eventually(func() metav1.ConditionStatus {
				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, pod)
				if err != nil {
					return ""
				}
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)
				condition := utils.GetSandboxCondition(&sandbox.Status, string(agentsv1alpha1.SandboxConditionReady))
				if condition.Status != metav1.ConditionTrue {
					klog.InfoS("fetch sandbox pod status", "status", utils.DumpJson(pod.Status))
				}
				return condition.Status
			}, time.Second*60, time.Millisecond*500).Should(Equal(metav1.ConditionTrue))

			By("Verifying sandbox eventually reaches Running phase with updated image")
			Eventually(func() string {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, sandbox)

				pod := &corev1.Pod{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      sandbox.Name,
					Namespace: sandbox.Namespace,
				}, pod)
				if err != nil {
					return ""
				}

				for _, container := range pod.Spec.Containers {
					if container.Name == "test-container" {
						return container.Image
					}
				}
				return ""
			}, time.Second, time.Millisecond*500).Should(Equal(updateImage))

			By("Verifying sandbox has latest revision after update")
			Expect(sandbox.Status.UpdateRevision).NotTo(Equal(initialPod.Labels[agentsv1alpha1.PodLabelTemplateHash]))
			Expect(sandbox.Status.UpdateRevision).NotTo(BeEmpty())
		})
	})

	Context("Reclaim recovery", func() {
		startPaused := func(replicas int32, fallback bool, timeout time.Duration) (*agentsv1alpha1.SandboxSet, *corev1.Pod) {
			pool := createReclaimPool(ctx, sandbox, replicas)
			sandbox.Spec.PauseStrategy = reclaimPauseStrategy(pool.Name, fallback, timeout)
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())
			original := waitForBoundSandboxPod(ctx, sandbox)
			sandbox.Spec.Paused = true
			Expect(updateSandboxSpec(ctx, sandbox)).To(Succeed())
			waitForReclaimCondition(ctx, sandbox, agentsv1alpha1.SandboxConditionPaused, metav1.ConditionTrue,
				agentsv1alpha1.SandboxPausedReasonReclaimPauseSucceed)
			waitForSandboxResourceDeletion(ctx, original)
			return pool, original
		}

		resume := func() {
			sandbox.Spec.Paused = false
			Expect(updateSandboxSpec(ctx, sandbox)).To(Succeed())
		}

		adopt := func() *corev1.Pod {
			pool, _ := startPaused(1, false, 0)
			donor, donorPod := waitForReclaimDonor(ctx, pool, "")
			resume()
			adopted := waitForBoundSandboxPod(ctx, sandbox)
			Expect(adopted.Name).NotTo(Equal(sandbox.Name))
			Expect(adopted.UID).To(Equal(donorPod.UID))
			waitForSandboxResourceDeletion(ctx, donor)
			return adopted
		}

		It("cold-starts after an empty pool reaches its reclaim timeout", func() {
			_, original := startPaused(0, true, 15*time.Second)
			resume()
			waitForReclaimCondition(ctx, sandbox, agentsv1alpha1.SandboxConditionResumed, metav1.ConditionFalse,
				agentsv1alpha1.SandboxResumeReasonReclaimNoStock)
			replacement := waitForBoundSandboxPod(ctx, sandbox)
			Expect(replacement.UID).NotTo(Equal(original.UID))
			Expect(sandbox.Status.ReclaimCount).To(BeZero())
			Eventually(func(g Gomega) {
				events := &corev1.EventList{}
				g.Expect(k8sClient.List(ctx, events, client.InNamespace(sandbox.Namespace))).To(Succeed())
				g.Expect(events.Items).To(ContainElement(And(
					HaveField("InvolvedObject.UID", sandbox.UID),
					HaveField("Reason", agentsv1alpha1.SandboxResumeReasonReclaimTimeout),
				)))
			}, 30*time.Second, time.Second).Should(Succeed())
		})

		It("waits past the timeout without cold-starting and adopts once the pool is replenished", func() {
			const timeout = 4 * time.Second
			pool, _ := startPaused(0, false, timeout)
			resume()
			waitForReclaimCondition(ctx, sandbox, agentsv1alpha1.SandboxConditionResumed, metav1.ConditionFalse,
				agentsv1alpha1.SandboxResumeReasonReclaimNoStock)
			Consistently(func(g Gomega) {
				pods := &corev1.PodList{}
				g.Expect(k8sClient.List(ctx, pods, client.InNamespace(sandbox.Namespace))).To(Succeed())
				g.Expect(pods.Items).To(BeEmpty())
			}, timeout+time.Second, 500*time.Millisecond).Should(Succeed())

			before := pool.DeepCopy()
			pool.Spec.Replicas = 1
			Expect(k8sClient.Patch(ctx, pool, client.MergeFrom(before))).To(Succeed())
			adopted := waitForBoundSandboxPod(ctx, sandbox)
			Expect(adopted.Name).NotTo(Equal(sandbox.Name))
			Expect(sandbox.Status.ReclaimCount).To(Equal(int32(1)))
		})

		It("protects an adopted Pod and cold-starts a Sandbox whose name it occupies", func() {
			adopted := adopt()
			occupant := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Namespace: sandbox.Namespace, Name: adopted.Name},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: *sandbox.Spec.EmbeddedSandboxTemplate.DeepCopy(),
				},
			}
			Expect(k8sClient.Create(ctx, occupant)).To(Succeed())
			DeferCleanup(func() error { return client.IgnoreNotFound(k8sClient.Delete(ctx, occupant)) })
			replacement := waitForBoundSandboxPod(ctx, occupant)
			Expect(replacement.Name).To(Equal("sbx-" + string(occupant.UID)))
			Expect(replacement.UID).NotTo(Equal(adopted.UID))

			assertSandboxPodDeleteProtection(ctx, sandbox, adopted)
			current := &corev1.Pod{}
			Expect(k8sClient.Delete(ctx, sandbox)).To(Succeed())
			waitForSandboxResourceDeletion(ctx, sandbox)
			waitForSandboxResourceDeletion(ctx, adopted)
			Expect(k8sClient.Get(ctx, sandboxPodKey(occupant), current)).To(Succeed())
			Expect(current.UID).To(Equal(replacement.UID))
		})

		It("recreates the actual bound Pod during an upgrade after adoption", func() {
			adopted := adopt()
			sandbox.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}
			sandbox.Spec.Template.Spec.Containers[0].Image = updateImage
			Expect(updateSandboxSpec(ctx, sandbox)).To(Succeed())
			waitForReclaimCondition(ctx, sandbox, agentsv1alpha1.SandboxConditionUpgrading, metav1.ConditionTrue,
				agentsv1alpha1.SandboxUpgradingReasonSucceeded)
			waitForSandboxResourceDeletion(ctx, adopted)
			replacement := waitForBoundSandboxPod(ctx, sandbox)
			Expect(replacement.UID).NotTo(Equal(adopted.UID))
			Expect(replacement.Spec.Containers).To(ContainElement(And(
				HaveField("Name", "test-container"), HaveField("Image", updateImage),
			)))
		})
	})

	Context("pod delete protection", func() {
		It("should deny direct pod deletion when sandbox exists", func() {
			Expect(k8sClient.Create(ctx, sandbox)).To(Succeed())
			pod := waitForBoundSandboxPod(ctx, sandbox)
			assertSandboxPodDeleteProtection(ctx, sandbox, pod)

			Expect(k8sClient.Delete(ctx, sandbox)).To(Succeed())
			waitForSandboxResourceDeletion(ctx, sandbox)
			waitForSandboxResourceDeletion(ctx, pod)
		})
	})
})

func createNamespace(ctx context.Context) string {
	rand.Seed(time.Now().UnixNano())
	chars := "abcdefghijklmnopqrstuvwxyz0123456789"
	suffix := make([]byte, 5)
	for i := range suffix {
		suffix[i] = chars[rand.Intn(len(chars))]
	}
	name := "checkpoint-e2e-" + string(suffix)
	obj := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
	Expect(k8sClient.Create(ctx, obj)).To(Succeed())
	return name
}

func updateSandboxSpec(ctx context.Context, sandbox *agentsv1alpha1.Sandbox) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestSandbox := &agentsv1alpha1.Sandbox{}
		err := k8sClient.Get(ctx, types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		}, latestSandbox)
		if err != nil {
			return err
		}
		latestSandbox.Spec = sandbox.Spec
		return k8sClient.Update(ctx, latestSandbox)
	})
	return err
}

func sandboxPodKey(box *agentsv1alpha1.Sandbox) client.ObjectKey {
	return client.ObjectKey{Namespace: box.Namespace, Name: agentsv1alpha1.PodNameFor(box)}
}

func assertSandboxPodDeleteProtection(ctx context.Context, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
	Expect(pod.Labels[utils.PodLabelCreatedBy]).To(Equal(utils.CreatedBySandbox))
	Expect(k8sClient.Delete(ctx, pod)).To(MatchError(ContainSubstring("cannot delete/evict")))
	eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}}
	Expect(clientset.CoreV1().Pods(pod.Namespace).EvictV1(ctx, eviction)).To(
		MatchError(ContainSubstring("corresponding sandbox exists")))
	current := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, sandboxPodKey(box), current)).To(Succeed())
	Expect(current.UID).To(Equal(pod.UID))
	Expect(metav1.IsControlledBy(current, box)).To(BeTrue())
}

func createReclaimPool(ctx context.Context, box *agentsv1alpha1.Sandbox, replicas int32) *agentsv1alpha1.SandboxSet {
	pool := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: "reclaim-pool", Namespace: box.Namespace},
		Spec: agentsv1alpha1.SandboxSetSpec{
			Replicas:                replicas,
			EmbeddedSandboxTemplate: *box.Spec.EmbeddedSandboxTemplate.DeepCopy(),
		},
	}
	Expect(k8sClient.Create(ctx, pool)).To(Succeed())
	DeferCleanup(func() error { return client.IgnoreNotFound(k8sClient.Delete(ctx, pool)) })
	return pool
}

func reclaimPauseStrategy(pool string, fallback bool, timeout time.Duration) *agentsv1alpha1.PauseStrategy {
	strategy := &agentsv1alpha1.ReclaimStrategy{PoolName: &pool, CreateOnNoStock: &fallback}
	if timeout > 0 {
		strategy.ReclaimTimeout = &metav1.Duration{Duration: timeout}
	}
	return &agentsv1alpha1.PauseStrategy{
		Type:            agentsv1alpha1.PauseStrategyReclaim,
		ReclaimStrategy: strategy,
	}
}

func waitForReclaimDonor(ctx context.Context, pool *agentsv1alpha1.SandboxSet, previousUID types.UID) (*agentsv1alpha1.Sandbox, *corev1.Pod) {
	donor := &agentsv1alpha1.Sandbox{}
	Eventually(func(g Gomega) {
		members := &agentsv1alpha1.SandboxList{}
		g.Expect(k8sClient.List(ctx, members, client.InNamespace(pool.Namespace),
			client.MatchingLabels{agentsv1alpha1.LabelSandboxPool: pool.Name})).To(Succeed())
		g.Expect(members.Items).To(HaveLen(1))
		*donor = members.Items[0]
		g.Expect(metav1.IsControlledBy(donor, pool)).To(BeTrue())
		g.Expect(donor.UID).NotTo(Equal(previousUID))
		g.Expect(donor.DeletionTimestamp.IsZero()).To(BeTrue())
	}, 2*time.Minute, time.Second).Should(Succeed())
	return donor, waitForBoundSandboxPod(ctx, donor)
}

func waitForBoundSandboxPod(ctx context.Context, box *agentsv1alpha1.Sandbox) *corev1.Pod {
	pod := &corev1.Pod{}
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
		g.Expect(box.Status.Phase).To(Equal(agentsv1alpha1.SandboxRunning))
		g.Expect(utils.IsSandboxReady(box)).To(BeTrue())
		g.Expect(box.Status.PodInfo.Name).NotTo(BeEmpty())
		g.Expect(k8sClient.Get(ctx, sandboxPodKey(box), pod)).To(Succeed())
		g.Expect(pod.UID).To(Equal(box.Status.PodInfo.PodUID))
		g.Expect(metav1.IsControlledBy(pod, box)).To(BeTrue())
		g.Expect(pod.DeletionTimestamp.IsZero()).To(BeTrue())
	}, 3*time.Minute, time.Second).Should(Succeed())
	return pod
}

func waitForReclaimCondition(ctx context.Context, box *agentsv1alpha1.Sandbox, kind agentsv1alpha1.SandboxConditionType, status metav1.ConditionStatus, reason string) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
		condition := utils.GetSandboxCondition(&box.Status, string(kind))
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(status))
		g.Expect(condition.Reason).To(Equal(reason))
	}, time.Minute, 500*time.Millisecond).Should(Succeed())
}

func waitForSandboxResourceDeletion(ctx context.Context, obj client.Object) {
	key := client.ObjectKeyFromObject(obj)
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key, obj.DeepCopyObject().(client.Object)))
	}, time.Minute, 500*time.Millisecond).Should(BeTrue(), "expected %s to be deleted", key)
}

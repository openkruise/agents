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

package e2e

import (
	"os"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/openkruise/agents/api/v1alpha1"
	kruise "github.com/openkruise/kruise-api/apps/v1alpha1"
)

var _ = Describe("SandboxTemplate image pre-pull", func() {
	DescribeTable("keeps the static Build Ready", func(ctx SpecContext, nodes int32, wantStatus metav1.ConditionStatus, wantReason string) {
		worker := os.Getenv("TEMPLATE_PREPULL_NODE")
		if worker == "" {
			Skip("KruiseIntegration supplies a fresh Kind worker via TEMPLATE_PREPULL_NODE")
		}

		// This image is unique to this spec. No Pod runs it during the test.
		const image = "mirror.gcr.io/library/busybox:1.37"
		nodeImages := func() ([]corev1.ContainerImage, error) {
			node := &corev1.Node{}
			err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, node)
			return node.Status.Images, err
		}
		cached := ContainElement(HaveField("Names", ContainElement(image)))
		selector := map[string]string{corev1.LabelHostname: worker}
		if nodes == 0 {
			selector[corev1.LabelHostname] = "missing-" + uuid.NewString()
		} else {
			Expect(nodeImages()).NotTo(cached)
		}

		ns := createNamespace(ctx)
		DeferCleanup(func(ctx SpecContext) error {
			return k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		version := &api.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns, Name: "st-" + uuid.NewString(),
				Labels: map[string]string{api.LabelTemplateName: "prepull"},
			},
			Spec: api.SandboxTemplateSpec{
				ArtifactsAcceleration: &api.ArtifactsAccelerationStrategy{Enable: true},
				Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					NodeSelector: selector,
					Containers:   []corev1.Container{{Name: "business", Image: image}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, version)).To(Succeed())

		By("Checking the Ready version and its completed ImagePullJob")
		Eventually(ctx, func(g Gomega) {
			current := &api.SandboxTemplate{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(version), current)).To(Succeed())
			g.Expect(current.Status.Phase).To(Equal(api.SandboxTemplatePhaseReady))
			jobs := &kruise.ImagePullJobList{}
			g.Expect(k8sClient.List(ctx, jobs, client.InNamespace(ns))).To(Succeed())
			g.Expect(jobs.Items).To(HaveLen(1))
			job := &jobs.Items[0]
			g.Expect(job.Spec.Image).To(Equal(image))
			g.Expect(job.Spec.Selector).NotTo(BeNil())
			g.Expect(job.Spec.Selector.MatchLabels).To(Equal(selector))
			g.Expect(job.Spec.CompletionPolicy.TTLSecondsAfterFinished).To(HaveValue(Equal(int32(3600))))
			g.Expect(job.Status.Failed).To(BeZero(), job.Status.Message)
			g.Expect(job.Status.CompletionTime).NotTo(BeNil())
			g.Expect(job.Status.Desired).To(Equal(nodes))
			g.Expect(job.Status.Succeeded).To(Equal(job.Status.Desired), job.Status.Message)
			condition := meta.FindStatusCondition(current.Status.Conditions, api.SandboxTemplateConditionArtifactsAccelerationSucceeded)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(wantStatus), condition.Message)
			g.Expect(condition.Reason).To(Equal(wantReason))
			if nodes == 0 {
				g.Expect(condition.Message).To(ContainSubstring("targeted 0 nodes"))
			}
		}, 2*time.Minute, time.Second).Should(Succeed())

		if nodes > 0 {
			By("Confirming the kubelet reports the image in the worker cache")
			Eventually(ctx, nodeImages, time.Minute, 2*time.Second).Should(cached)
		}
	},
		Entry("when the selected worker pulls the image", int32(1), metav1.ConditionTrue, "Succeeded"),
		Entry("when pre-pull fails because no node matches", int32(0), metav1.ConditionFalse, "Failed"),
	)
})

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
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

// These tests exercise the "auto-materialise SandboxTemplate" feature added
// to the SandboxSet controller. Every Case relies on a fresh SandboxSet plus
// a dedicated namespace so concurrent runs do not interfere with each other.
var _ = Describe("SandboxSet materialises SandboxTemplate automatically", func() {
	var (
		ctx       = context.Background()
		namespace string
	)

	BeforeEach(func() {
		namespace = createNamespace(ctx)
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: namespace},
			}))).To(Succeed())
		})
	})

	buildInlineSandboxSet := func(name, image string) *agentsv1alpha1.SandboxSet {
		return &agentsv1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: agentsv1alpha1.SandboxSetSpec{
				Replicas: 1,
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"sandboxset": name},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: image}},
						},
					},
				},
			},
		}
	}

	listMaterialisedSBT := func(sbs *agentsv1alpha1.SandboxSet) []agentsv1alpha1.SandboxTemplate {
		sbtList := &agentsv1alpha1.SandboxTemplateList{}
		Expect(k8sClient.List(ctx, sbtList,
			client.InNamespace(sbs.Namespace),
			client.MatchingLabels{agentsv1alpha1.LabelSandboxPool: sbs.Name},
		)).To(Succeed())
		return sbtList.Items
	}

	It("Case A - inline template is materialised as an independent baseline", func() {
		sbs := buildInlineSandboxSet(fmt.Sprintf("sbs-mat-a-%d", time.Now().UnixNano()), "nginx:stable-alpine3.23")
		Expect(k8sClient.Create(ctx, sbs)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sbs) })

		By("Waiting for the SandboxSet status.currentRevision to be populated")
		Eventually(func() string {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Name, Namespace: sbs.Namespace}, sbs)).To(Succeed())
			return sbs.Status.CurrentRevision
		}, time.Minute, time.Second).ShouldNot(BeEmpty())
		Expect(sbs.Status.CurrentRevision).To(HavePrefix(sbs.Name + "-"))

		By("Verifying the materialised SandboxTemplate is independent and preserves the inline configuration")
		sbt := &agentsv1alpha1.SandboxTemplate{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Status.CurrentRevision, Namespace: namespace}, sbt)).To(Succeed())
		Expect(sbt.OwnerReferences).To(BeEmpty())
		Expect(sbt.Labels[agentsv1alpha1.LabelSandboxPool]).To(Equal(sbs.Name))
		Expect(sbt.Spec.Template).NotTo(BeNil())
		Expect(sbt.Spec.Template.Labels["sandboxset"]).To(Equal(sbs.Name))
		Expect(sbt.Spec.Template.Spec.Containers).To(HaveLen(1))
		Expect(sbt.Spec.Template.Spec.Containers[0].Image).To(Equal(sbs.Spec.Template.Spec.Containers[0].Image))
	})

	It("Case B - templateRef does not trigger materialisation", func() {
		userSBT := &agentsv1alpha1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("user-sbt-%d", time.Now().UnixNano()),
				Namespace: namespace,
			},
			Spec: agentsv1alpha1.SandboxTemplateSpec{
				Template: &corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"sandboxset": "ref"}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main", Image: "nginx:stable-alpine3.23"}},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, userSBT)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, userSBT) })

		sbs := &agentsv1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("sbs-mat-b-%d", time.Now().UnixNano()),
				Namespace: namespace,
			},
			Spec: agentsv1alpha1.SandboxSetSpec{
				Replicas:    1,
				TemplateRef: &agentsv1alpha1.SandboxTemplateRef{Name: userSBT.Name},
			},
		}
		Expect(k8sClient.Create(ctx, sbs)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sbs) })

		Eventually(func() string {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Name, Namespace: sbs.Namespace}, sbs)).To(Succeed())
			return sbs.Status.CurrentRevision
		}, time.Minute, time.Second).Should(Equal(userSBT.Name))

		Consistently(func() int {
			sbtList := &agentsv1alpha1.SandboxTemplateList{}
			Expect(k8sClient.List(ctx, sbtList, client.InNamespace(namespace))).To(Succeed())
			auto := 0
			for i := range sbtList.Items {
				if strings.HasPrefix(sbtList.Items[i].Name, sbs.Name+"-") {
					auto++
				}
			}
			return auto
		}, 10*time.Second, time.Second).Should(Equal(0))
	})

	It("Case C - updating the inline template creates a new SandboxTemplate", func() {
		sbs := buildInlineSandboxSet(fmt.Sprintf("sbs-mat-c-%d", time.Now().UnixNano()), "nginx:stable-alpine3.23")
		Expect(k8sClient.Create(ctx, sbs)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sbs) })

		var firstName string
		Eventually(func() string {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Name, Namespace: sbs.Namespace}, sbs)).To(Succeed())
			firstName = sbs.Status.CurrentRevision
			return firstName
		}, time.Minute, time.Second).ShouldNot(BeEmpty())

		By("Changing the inline image triggers a new materialised SBT")
		// Retry on conflict: the controller may write status (e.g. the revision
		// the previous Eventually just observed) between our Get and Update.
		Eventually(func() error {
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Name, Namespace: sbs.Namespace}, sbs); err != nil {
				return err
			}
			sbs.Spec.Template.Spec.Containers[0].Image = "nginx:stable-alpine3.20"
			return k8sClient.Update(ctx, sbs)
		}, 10*time.Second, 250*time.Millisecond).Should(Succeed())

		Eventually(func() string {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Name, Namespace: sbs.Namespace}, sbs)).To(Succeed())
			return sbs.Status.CurrentRevision
		}, time.Minute, time.Second).Should(And(Not(BeEmpty()), Not(Equal(firstName))))

		materialised := listMaterialisedSBT(sbs)
		Expect(len(materialised)).To(BeNumerically(">=", 2))
		for _, revision := range []struct {
			name  string
			image string
		}{
			{name: firstName, image: "nginx:stable-alpine3.23"},
			{name: sbs.Status.CurrentRevision, image: "nginx:stable-alpine3.20"},
		} {
			sbt := &agentsv1alpha1.SandboxTemplate{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: revision.name, Namespace: namespace}, sbt)).To(Succeed())
			Expect(sbt.OwnerReferences).To(BeEmpty())
			Expect(sbt.Labels[agentsv1alpha1.LabelSandboxPool]).To(Equal(sbs.Name))
			Expect(sbt.Spec.Template).NotTo(BeNil())
			Expect(sbt.Spec.Template.Spec.Containers).To(HaveLen(1))
			Expect(sbt.Spec.Template.Spec.Containers[0].Image).To(Equal(revision.image))
		}
	})

	It("Case D - deleting the SandboxSet preserves the independent baseline", func() {
		sbs := buildInlineSandboxSet(fmt.Sprintf("sbs-mat-d-%d", time.Now().UnixNano()), "nginx:stable-alpine3.23")
		Expect(k8sClient.Create(ctx, sbs)).To(Succeed())

		var sbtName string
		Eventually(func() string {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Name, Namespace: sbs.Namespace}, sbs)).To(Succeed())
			sbtName = sbs.Status.CurrentRevision
			return sbtName
		}, time.Minute, time.Second).ShouldNot(BeEmpty())

		sbt := &agentsv1alpha1.SandboxTemplate{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbtName, Namespace: namespace}, sbt)).To(Succeed())
		Expect(sbt.OwnerReferences).To(BeEmpty())
		Expect(sbt.Labels[agentsv1alpha1.LabelSandboxPool]).To(Equal(sbs.Name))
		Expect(k8sClient.Delete(ctx, sbs)).To(Succeed())

		By("Waiting for the SandboxSet to be deleted")
		Eventually(func() bool {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: sbs.Name, Namespace: namespace}, &agentsv1alpha1.SandboxSet{})
			return apierrors.IsNotFound(err)
		}, 2*time.Minute, 2*time.Second).Should(BeTrue())

		By("Verifying the same baseline remains available after its source pool is deleted")
		Consistently(func(g Gomega) {
			current := &agentsv1alpha1.SandboxTemplate{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sbtName, Namespace: namespace}, current)).To(Succeed())
			g.Expect(current.UID).To(Equal(sbt.UID))
			g.Expect(current.DeletionTimestamp).To(BeNil())
		}, 10*time.Second, time.Second).Should(Succeed())
	})
})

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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/distribution/reference"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
	"github.com/openkruise/agents/pkg/utils/webhookutils"
	"github.com/openkruise/agents/proto/envd/process"
)

var _ = Describe("Sandbox Deferred Startup", Ordered, Serial, Label("deferred-startup"), func() {
	const (
		mainContainer = "main"
		waitTimeout   = 3 * time.Minute
		pollInterval  = time.Second
	)
	var (
		ctx          context.Context
		namespace    string
		mainImage    = "ubuntu:24.04"
		altImage     = "ubuntu:22.04"
		runtimeImage = "agent-runtime:latest"
		nodeSelector map[string]string
	)

	appCommand := func(origin string) []string {
		return []string{"bash", "-c", `printf '%s' "$VALUE" > /tmp/deferred-value; printf '%s' "$1" > /tmp/deferred-started; exec tail -f /dev/null`, "_", origin}
	}

	BeforeAll(func(ctx SpecContext) {
		if image := os.Getenv("E2E_DEFERRED_STARTUP_IMAGE"); image != "" {
			mainImage = image
		}
		if image := os.Getenv("E2E_DEFERRED_STARTUP_IMAGE_ALT"); image != "" {
			altImage = image
		}
		if image := os.Getenv("E2E_DEFERRED_STARTUP_RUNTIME_IMAGE"); image != "" {
			runtimeImage = image
		}
		if selector := os.Getenv("E2E_DEFERRED_STARTUP_NODE_SELECTOR"); selector != "" {
			var err error
			nodeSelector, err = labels.ConvertSelectorToLabelsMap(selector)
			Expect(err).NotTo(HaveOccurred(), "node selector must contain label key=value pairs")
		}
		config := &corev1.ConfigMap{}
		key := types.NamespacedName{Namespace: webhookutils.GetNamespace(), Name: sidecarutils.SandboxInjectionConfigName}
		err := k8sClient.Get(ctx, key, config)
		if err == nil {
			Expect(config.Data[sidecarutils.KEY_RUNTIME_INJECTION_CONFIG]).NotTo(BeEmpty(), "the test cluster must configure agent-runtime injection")
			return
		}
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "cannot read runtime injection configuration: %v", err)
		mount := corev1.VolumeMount{Name: "envd-volume", MountPath: "/mnt/envd"}
		injection := sidecarutils.SidecarInjectConfig{
			MainContainer: corev1.Container{
				Env:          []corev1.EnvVar{{Name: "ENVD_DIR", Value: "/mnt/envd"}},
				VolumeMounts: []corev1.VolumeMount{mount},
				Lifecycle: &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{
					Exec: &corev1.ExecAction{Command: []string{"bash", "/mnt/envd/envd-run.sh"}},
				}},
				StartupProbe: &corev1.Probe{
					ProbeHandler:     corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(utils.RuntimePort)}},
					PeriodSeconds:    1,
					FailureThreshold: 60,
				},
			},
			Sidecars: []corev1.Container{{
				Name: sidecarutils.ContainerNameRuntimeAgent, Image: runtimeImage,
				ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"sh", "/workspace/entrypoint.sh"},
				Env: []corev1.EnvVar{{Name: "ENVD_DIR", Value: "/mnt/envd"}}, VolumeMounts: []corev1.VolumeMount{mount},
				RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
				// The entrypoint publishes artifacts; envd starts in the main postStart hook.
				StartupProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{
						"sh", "-c", `test -x "$ENVD_DIR/envd" && test -x "$ENVD_DIR/envd-run.sh"`,
					}}},
					PeriodSeconds:    1,
					FailureThreshold: 60,
				},
			}},
			Volumes: []corev1.Volume{{Name: mount.Name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		}
		raw, err := json.Marshal(injection)
		Expect(err).NotTo(HaveOccurred())
		config = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Data: map[string]string{sidecarutils.KEY_RUNTIME_INJECTION_CONFIG: string(raw)}}
		// The standalone Kind deployment has no injection ConfigMap; never overwrite an existing one.
		Expect(k8sClient.Create(ctx, config)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			err := k8sClient.Delete(ctx, config, client.Preconditions{UID: &config.UID})
			Expect(client.IgnoreNotFound(err)).To(Succeed())
		})
	})

	BeforeEach(func(specCtx SpecContext) {
		namespace = createNamespace(specCtx)
	})
	AfterEach(func(ctx SpecContext) {
		if CurrentSpecReport().Failed() && os.Getenv("E2E_KEEP_FAILED_NS") == "true" {
			_, err := fmt.Fprintf(GinkgoWriter, "Preserving failed deferred startup namespace %s\n", namespace)
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))).To(Succeed())
	})

	expectImage := func(g Gomega, want, got string) {
		normalize := func(image string) string {
			named, err := reference.ParseNormalizedNamed(image)
			g.Expect(err).NotTo(HaveOccurred())
			return named.String()
		}
		g.Expect(normalize(got)).To(Equal(normalize(want)))
	}

	podExec := func(box *agentsv1alpha1.Sandbox, argv ...string) (string, error) {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		request := clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(box.Namespace).
			Name(box.Name).SubResource("exec").VersionedParams(&corev1.PodExecOptions{
			Container: mainContainer, Command: argv, Stdout: true, Stderr: true,
		}, kubescheme.ParameterCodec)
		executor, err := remotecommand.NewSPDYExecutor(config.GetConfigOrDie(), "POST", request.URL())
		if err != nil {
			return "", err
		}
		var stdout, stderr bytes.Buffer
		err = executor.StreamWithContext(callCtx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
		return stdout.String() + stderr.String(), err
	}

	forwardDeferredRuntime := func(specCtx SpecContext, box *agentsv1alpha1.Sandbox) (string, <-chan struct{}) {
		GinkgoHelper()
		transport, upgrader, err := spdy.RoundTripperFor(config.GetConfigOrDie())
		Expect(err).NotTo(HaveOccurred())
		url := clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(box.Namespace).Name(box.Name).SubResource("portforward").URL()
		stop, ready := make(chan struct{}), make(chan struct{})
		var forwardOut, forwardErr bytes.Buffer
		forwarder, err := portforward.NewOnAddresses(spdy.NewDialer(upgrader, &http.Client{Transport: transport, Timeout: 10 * time.Second}, "POST", url),
			[]string{"127.0.0.1"}, []string{fmt.Sprintf("0:%d", utils.RuntimePort)}, stop, ready, &forwardOut, &forwardErr)
		Expect(err).NotTo(HaveOccurred())
		finished := make(chan struct{})
		var forwardResult error
		go func() {
			forwardResult = forwarder.ForwardPorts()
			close(finished)
		}()
		DeferCleanup(func() {
			close(stop)
			Eventually(finished, 10*time.Second).Should(BeClosed())
			Expect(forwardResult).NotTo(HaveOccurred(), forwardErr.String())
		})
		select {
		case <-ready:
		case <-finished:
			Fail(fmt.Sprintf("envd port-forward failed: %v", forwardResult))
		case <-specCtx.Done():
			Fail("envd port-forward cancelled")
		case <-time.After(10 * time.Second):
			Fail("envd port-forward did not become ready")
		}
		ports, err := forwarder.GetPorts()
		Expect(err).NotTo(HaveOccurred())
		Expect(ports).To(HaveLen(1))
		return fmt.Sprintf("http://127.0.0.1:%d", ports[0].Local), finished
	}

	readyPod := func(g Gomega, box *agentsv1alpha1.Sandbox) *corev1.Pod {
		pod := &corev1.Pod{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), pod)).To(Succeed())
		g.Expect(pod.UID).To(Equal(box.Status.PodInfo.PodUID))
		g.Expect(pod.Spec.NodeSelector).To(Equal(nodeSelector))
		condition := utils.GetPodCondition(&pod.Status, corev1.PodReady)
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(corev1.ConditionTrue))
		g.Expect(pod.Status.ContainerStatuses).To(ContainElement(And(
			WithTransform(func(s corev1.ContainerStatus) string { return s.Name }, Equal(mainContainer)),
			WithTransform(func(s corev1.ContainerStatus) bool { return s.Ready && s.State.Running != nil }, BeTrue()),
		)))
		g.Expect(pod.Status.InitContainerStatuses).To(ContainElement(And(
			WithTransform(func(s corev1.ContainerStatus) string { return s.Name }, Equal(sidecarutils.ContainerNameRuntimeAgent)),
			WithTransform(func(s corev1.ContainerStatus) bool { return s.Ready && s.Started != nil && *s.Started }, BeTrue()),
		)))
		return pod
	}

	waitForStock := func(pool *agentsv1alpha1.SandboxSet) *agentsv1alpha1.Sandbox {
		var warm *agentsv1alpha1.Sandbox
		Eventually(func(g Gomega) {
			warm = nil
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)).To(Succeed())
			g.Expect(pool.Status.AvailableReplicas).To(BeNumerically(">=", pool.Spec.Replicas))
			list := &agentsv1alpha1.SandboxList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(pool.Namespace), client.MatchingLabels{
				agentsv1alpha1.LabelSandboxPool: pool.Name, agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False,
			})).To(Succeed())
			readyCount := int32(0)
			for i := range list.Items {
				box := &list.Items[i]
				ready := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionReady))
				if ready != nil && ready.Status == metav1.ConditionTrue && box.Status.PodInfo.PodUID != "" {
					pod := readyPod(g, box)
					for _, status := range pod.Status.ContainerStatuses {
						g.Expect(status.RestartCount).To(BeZero())
					}
					warm = box.DeepCopy()
					readyCount++
				}
			}
			g.Expect(readyCount).To(BeNumerically(">=", pool.Spec.Replicas))
			g.Expect(warm).NotTo(BeNil())
		}, waitTimeout, pollInterval).Should(Succeed())
		return warm
	}

	newPool := func(mode agentsv1alpha1.StartupMode, command, args []string, templateRef bool, customize ...func(*agentsv1alpha1.SandboxSet)) (*agentsv1alpha1.SandboxSet, *agentsv1alpha1.Sandbox) {
		template := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			NodeSelector:    nodeSelector,
			SecurityContext: &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](0)},
			Containers: []corev1.Container{{
				Name: mainContainer, Image: mainImage, Command: command, Args: args,
				Env:          []corev1.EnvVar{{Name: "VALUE", Value: "pool-value"}},
				VolumeMounts: []corev1.VolumeMount{{Name: "envd-volume", MountPath: "/mnt/envd"}},
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("64Mi"),
				}},
			}},
			Volumes:                       []corev1.Volume{{Name: "envd-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			RestartPolicy:                 corev1.RestartPolicyAlways,
			TerminationGracePeriodSeconds: ptr.To[int64](5),
		}}
		pool := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{GenerateName: "deferred-pool-", Namespace: namespace}, Spec: agentsv1alpha1.SandboxSetSpec{
			Replicas: 1, StartupMode: mode, PauseStrategy: &agentsv1alpha1.PauseStrategy{Type: agentsv1alpha1.PauseStrategyStop},
			Runtimes:                []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime}},
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: template},
		}}
		for _, configure := range customize {
			configure(pool)
		}
		if templateRef {
			tpl := &agentsv1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{GenerateName: "deferred-template-", Namespace: namespace}, Spec: agentsv1alpha1.SandboxTemplateSpec{
				StartupMode: mode, Runtimes: pool.Spec.Runtimes, Template: template,
			}}
			Expect(k8sClient.Create(ctx, tpl)).To(Succeed())
			pool.Spec.Template = nil
			pool.Spec.TemplateRef = &agentsv1alpha1.SandboxTemplateRef{Name: tpl.Name}
		}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		if pool.Namespace != namespace {
			ownedPool := pool.DeepCopy()
			DeferCleanup(func(cleanupCtx SpecContext) {
				if CurrentSpecReport().Failed() && os.Getenv("E2E_KEEP_FAILED_NS") == "true" {
					return
				}
				Expect(client.IgnoreNotFound(k8sClient.Delete(cleanupCtx, ownedPool,
					client.Preconditions{UID: &ownedPool.UID}, client.PropagationPolicy(metav1.DeletePropagationForeground)))).To(Succeed())
				Eventually(func() bool {
					return apierrors.IsNotFound(k8sClient.Get(cleanupCtx, client.ObjectKeyFromObject(ownedPool), &agentsv1alpha1.SandboxSet{}))
				}, waitTimeout, pollInterval).Should(BeTrue())
				// Claims detach from the pool; delete only this generated pool's named instances.
				list := &agentsv1alpha1.SandboxList{}
				Expect(k8sClient.List(cleanupCtx, list, client.InNamespace(ownedPool.Namespace),
					client.MatchingLabels{agentsv1alpha1.LabelSandboxPool: ownedPool.Name})).To(Succeed())
				for i := range list.Items {
					box := &list.Items[i]
					Expect(client.IgnoreNotFound(k8sClient.Delete(cleanupCtx, box, client.Preconditions{UID: &box.UID}))).To(Succeed())
					Eventually(func(g Gomega) {
						g.Expect(apierrors.IsNotFound(k8sClient.Get(cleanupCtx, client.ObjectKeyFromObject(box), &agentsv1alpha1.Sandbox{}))).To(BeTrue())
						g.Expect(apierrors.IsNotFound(k8sClient.Get(cleanupCtx, client.ObjectKeyFromObject(box), &corev1.Pod{}))).To(BeTrue())
					}, waitTimeout, pollInterval).Should(Succeed())
				}
			})
		}
		if pool.Spec.Replicas == 0 {
			return pool, nil
		}
		return pool, waitForStock(pool)
	}

	newClaim := func(pool *agentsv1alpha1.SandboxSet, env map[string]string, command []string, skipInit bool, customize ...func(*agentsv1alpha1.SandboxClaim)) *agentsv1alpha1.SandboxClaim {
		claim := &agentsv1alpha1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{GenerateName: "deferred-claim-", Namespace: namespace}, Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName: pool.Name, Replicas: ptr.To[int32](1), EnvVars: env, Command: command, SkipInitRuntime: skipInit,
			ClaimTimeout: &metav1.Duration{Duration: waitTimeout}, WaitReadyTimeout: &metav1.Duration{Duration: waitTimeout},
		}}
		for _, configure := range customize {
			configure(claim)
		}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
		return claim
	}

	waitForClaim := func(claim *agentsv1alpha1.SandboxClaim) *agentsv1alpha1.Sandbox {
		var claimed *agentsv1alpha1.Sandbox
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
			g.Expect(claim.Status.Phase).To(Equal(agentsv1alpha1.SandboxClaimPhaseCompleted))
			g.Expect(claim.Status.ClaimedReplicas).To(Equal(*claim.Spec.Replicas), claim.Status.Message)
			list := &agentsv1alpha1.SandboxList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(namespace))).To(Succeed())
			matches := []agentsv1alpha1.Sandbox{}
			for _, box := range list.Items {
				if box.Annotations[agentsv1alpha1.AnnotationOwner] == string(claim.UID) {
					matches = append(matches, box)
				}
			}
			g.Expect(matches).To(HaveLen(int(*claim.Spec.Replicas)))
			for i := range matches {
				box := &matches[i]
				pod := readyPod(g, box)
				for _, status := range pod.Status.ContainerStatuses {
					g.Expect(status.RestartCount).To(BeZero())
				}
				g.Expect(box.Labels[agentsv1alpha1.LabelSandboxIsClaimed]).To(Equal(agentsv1alpha1.True))
				g.Expect(box.Labels[agentsv1alpha1.LabelSandboxClaimName]).To(Equal(claim.Name))
				if box.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred {
					request, err := runtimeclient.GetInitRuntimeRequest(box)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(request).NotTo(BeNil())
					g.Expect(request.StartupDelivered).To(BeTrue())
					g.Expect(request.StartupPodUID).To(Equal(string(pod.UID)))
				}
			}
			claimed = matches[0].DeepCopy()
		}, waitTimeout, pollInterval).Should(Succeed())
		return claimed
	}

	checkApplication := func(box *agentsv1alpha1.Sandbox, origin, value string) {
		Eventually(func(g Gomega) {
			got, err := podExec(box, "cat", "/tmp/deferred-started")
			g.Expect(err).NotTo(HaveOccurred(), got)
			g.Expect(got).To(Equal(origin))
			got, err = podExec(box, "cat", "/tmp/deferred-value")
			g.Expect(err).NotTo(HaveOccurred(), got)
			g.Expect(got).To(Equal(value))
		}, waitTimeout, pollInterval).Should(Succeed())
	}

	checkSignal := func(box *agentsv1alpha1.Sandbox) {
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
			pod := readyPod(g, box)
			request, err := runtimeclient.GetInitRuntimeRequest(box)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(request).NotTo(BeNil())
			g.Expect(request.StartupDelivered).To(BeTrue())
			g.Expect(request.StartupPodUID).To(Equal(string(pod.UID)))
			got, err := podExec(box, "cat", utils.SandboxEnvClaimDir+"/.env_ready")
			g.Expect(err).NotTo(HaveOccurred(), got)
			g.Expect(got).To(Equal(string(box.UID)))
		}, waitTimeout, pollInterval).Should(Succeed())
	}

	DescribeTable("claim-time startup",
		func(specCtx SpecContext, templateCommand, args, claimCommand []string, env map[string]string, skipInit, templateRef, idle bool, origin, value string) {
			ctx = specCtx
			pool, warm := newPool(agentsv1alpha1.StartupModeDeferred, templateCommand, args, templateRef)
			Expect(warm.Spec.StartupMode).To(Equal(agentsv1alpha1.StartupModeDeferred))
			pod := getPodOrFail(ctx, client.ObjectKeyFromObject(warm))
			Expect(pod.Spec.Containers[0].Command).To(Equal([]string{"/bin/bash", utils.RunWithEnvsScript}))
			Expect(pod.Spec.InitContainers[0].Name).To(Equal("envd-scripts"))
			Expect(pod.Spec.InitContainers[0].RestartPolicy).To(BeNil())
			var envdVolume *corev1.Volume
			for i := range pod.Spec.Volumes {
				if pod.Spec.Volumes[i].Name == "envd-volume" {
					envdVolume = &pod.Spec.Volumes[i]
					break
				}
			}
			Expect(envdVolume).NotTo(BeNil())
			Expect(envdVolume.EmptyDir).NotTo(BeNil())
			Expect(pod.Spec.Containers[0].VolumeMounts).To(ContainElement(And(
				WithTransform(func(m corev1.VolumeMount) string { return m.MountPath }, Equal("/mnt/envd")),
				WithTransform(func(m corev1.VolumeMount) bool { return m.ReadOnly }, BeFalse()),
			)))
			Consistently(func() error {
				_, err := podExec(warm, "bash", "-c", "test ! -e /tmp/deferred-started && test ! -e /mnt/envd/claim/.env_ready")
				return err
			}, 3*time.Second, pollInterval).Should(Succeed(), "the main process must not start before claim")

			claim := newClaim(pool, env, claimCommand, skipInit)
			box := waitForClaim(claim)
			Expect(box.Name).To(Equal(warm.Name))
			Expect(box.Status.PodInfo.PodUID).To(Equal(pod.UID), "claim must reuse the pre-warmed Pod")
			checkSignal(box)
			if idle {
				Eventually(func() (string, error) {
					logs, err := clientset.CoreV1().Pods(namespace).GetLogs(box.Name, &corev1.PodLogOptions{Container: mainContainer}).DoRaw(ctx)
					return string(logs), err
				}, waitTimeout, pollInterval).Should(ContainSubstring("idling with 'tail -f /dev/null'"))
				got, err := podExec(box, "bash", "-c", "test ! -e /tmp/deferred-started && test ! -e /tmp/unexpected-args")
				Expect(err).NotTo(HaveOccurred(), got)
			} else {
				checkApplication(box, origin, value)
			}
			if len(claimCommand) == 0 {
				got, err := podExec(box, "test", "!", "-e", utils.SandboxEnvClaimDir+"/cmd.sh")
				Expect(err).NotTo(HaveOccurred(), got)
			}
			if len(env) > 0 {
				got, err := podExec(box, "stat", "-c", "%a", utils.SandboxEnvClaimDir+"/env.sh")
				Expect(err).NotTo(HaveOccurred(), got)
				Expect(got).To(Equal("600\n"))
			}
			request, err := runtimeclient.GetInitRuntimeRequest(box)
			Expect(err).NotTo(HaveOccurred())
			Expect(request.Command).To(Equal(claimCommand))
			Expect(request.SkipInit).To(Equal(skipInit))
		},
		Entry("injects quoted and multiline values into the template main process", appCommand("template"), []string(nil), []string(nil), map[string]string{"VALUE": "a b'c\n$(touch /tmp/unexpected-args); $HOME `false`"}, false, false, false, "template", "a b'c\n$(touch /tmp/unexpected-args); $HOME `false`"),
		Entry("claim supplies the command for a command-less templateRef", []string(nil), []string(nil), appCommand("claim"), map[string]string{"VALUE": "claim-value"}, false, true, false, "claim", "claim-value"),
		Entry("an empty claim releases a command-less pool into tail", []string(nil), []string(nil), []string(nil), map[string]string(nil), false, false, true, "", ""),
		Entry("skipInitRuntime does not skip startup data delivery", appCommand("template"), []string(nil), appCommand("claim"), map[string]string{"VALUE": "skip-init-value"}, true, false, false, "claim", "skip-init-value"),
	)

	It("starts an Immediate template before claim without rewriting its command or args", func(specCtx SpecContext) {
		ctx = specCtx
		command := appCommand("immediate")
		args := []string{"untouched argument", ""}
		pool, warm := newPool(agentsv1alpha1.StartupModeImmediate, command, args, false)
		checkApplication(warm, "immediate", "pool-value")
		pod := readyPod(Default, warm)
		Expect(pod.Spec.Containers[0].Command).To(Equal(command))
		Expect(pod.Spec.Containers[0].Args).To(Equal(args))
		box := waitForClaim(newClaim(pool, map[string]string{"VALUE": "claim-value"}, nil, false))
		Expect(box.Name).To(Equal(warm.Name))
		Expect(box.Status.PodInfo.PodUID).To(Equal(pod.UID))
		checkApplication(box, "immediate", "pool-value")
		got, err := podExec(box, "test", "!", "-e", utils.SandboxEnvClaimDir+"/.env_ready")
		Expect(err).NotTo(HaveOccurred(), got)
	})

	It("keeps launcher environment isolated while SDK exec follows init defaults", func(specCtx SpecContext) {
		skipInit := false
		ctx = specCtx
		pool, warm := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false)
		// The native envd port forward also works for out-of-cluster CI runners.
		runtimeURL, finished := forwardDeferredRuntime(specCtx, warm)
		checkBaseline := func(box *agentsv1alpha1.Sandbox, sdkValue string) {
			got, err := podExec(box, "bash", "-c", `printf '%s' "$VALUE"`)
			Expect(err).NotTo(HaveOccurred(), got)
			Expect(got).To(Equal("pool-value"))
			got, err = podExec(box, "bash", "-c", `count=0
for executable in /proc/[0-9]*/exe; do
    target=$(readlink "$executable" 2>/dev/null) || continue
    [[ "$target" == /mnt/envd/envd ]] || continue
    count=$((count + 1))
    while IFS= read -r -d '' entry; do
        case "$entry" in VALUE=*) printf '%s' "${entry#VALUE=}";; esac
    done < "${executable%/exe}/environ"
done
[[ "$count" == 1 ]]`)
			Expect(err).NotTo(HaveOccurred(), got)
			Expect(got).To(Equal("pool-value"))
			native := box.DeepCopy()
			native.Annotations[agentsv1alpha1.AnnotationRuntimeURL] = runtimeURL
			result, err := runtimeclient.NewRuntime(native).Process().Run(ctx, runtimeclient.RunCommandRequest{
				ProcessConfig: &process.ProcessConfig{Cmd: "bash", Args: []string{"-c", `printf '%s' "$VALUE"`}},
				Timeout:       10 * time.Second, ProcessTimeout: 10 * time.Second, AuthUser: "root",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Error).NotTo(HaveOccurred())
			Expect(result.Exited).To(BeTrue())
			Expect(result.ExitCode).To(BeZero(), strings.Join(result.Stderr, ""))
			Expect(strings.Join(result.Stdout, "")).To(Equal(sdkValue))
		}
		checkBaseline(warm, "")
		box := waitForClaim(newClaim(pool, map[string]string{"VALUE": "claim-env-value"}, nil, skipInit))
		Expect(box.Status.PodInfo.PodUID).To(Equal(warm.Status.PodInfo.PodUID))
		checkApplication(box, "template", "claim-env-value")
		sdkValue := "claim-env-value"
		if skipInit {
			sdkValue = ""
		}
		// The HTTP handshake timeout must not terminate the upgraded SPDY stream.
		Consistently(finished, 11*time.Second, pollInterval).ShouldNot(BeClosed())
		checkBaseline(box, sdkValue)
		checkSignal(box)
	})

	DescribeTable("waits for a real application probe after startup publication",
		func(specCtx SpecContext, cold, startupFallback bool) {
			ctx = specCtx
			pool, _ := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false, func(p *agentsv1alpha1.SandboxSet) {
				if cold {
					p.Spec.Replicas = 0
				}
				probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{
					"bash", "-c", `test "$VALUE" = claim-value && test -f /tmp/deferred-started && test -f /tmp/allow-app-ready`,
				}}}, PeriodSeconds: 1, TimeoutSeconds: 2, FailureThreshold: 30}
				if startupFallback {
					p.Spec.Template.Spec.Containers[0].StartupProbe = probe
				} else {
					p.Spec.Template.Spec.Containers[0].ReadinessProbe = probe
				}
			})
			claim := newClaim(pool, map[string]string{"VALUE": "claim-value"}, nil, false, func(c *agentsv1alpha1.SandboxClaim) {
				c.Spec.CreateOnNoStock = cold
			})
			var box *agentsv1alpha1.Sandbox
			Eventually(func(g Gomega) {
				box = nil
				list := &agentsv1alpha1.SandboxList{}
				g.Expect(k8sClient.List(ctx, list, client.InNamespace(namespace))).To(Succeed())
				for i := range list.Items {
					if list.Items[i].Annotations[agentsv1alpha1.AnnotationOwner] == string(claim.UID) {
						box = list.Items[i].DeepCopy()
						break
					}
				}
				g.Expect(box).NotTo(BeNil())
				request, err := runtimeclient.GetInitRuntimeRequest(box)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(request).NotTo(BeNil())
				g.Expect(request.StartupDelivered && request.StartupHealthPending).To(BeTrue())
			}, waitTimeout, pollInterval).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
				g.Expect(claim.Status.ClaimedReplicas).To(BeZero())
				g.Expect(claim.Status.Phase).NotTo(Equal(agentsv1alpha1.SandboxClaimPhaseCompleted))
			}, 3*time.Second, pollInterval).Should(Succeed())
			output, err := podExec(box, "touch", "/tmp/allow-app-ready")
			Expect(err).NotTo(HaveOccurred(), output)
			claimed := waitForClaim(claim)
			Expect(claimed.UID).To(Equal(box.UID))
		},
		Entry("warm claim using readiness", false, false),
		Entry("cold create using startup fallback", true, true),
	)

	It("retains the original binding and publication after the application health deadline", func(specCtx SpecContext) {
		ctx = specCtx
		command := []string{"bash", "-c", `printf 'boot\n' >> /mnt/envd/claim/e2e-health-boots; exec tail -f /dev/null`}
		pool, warm := newPool(agentsv1alpha1.StartupModeDeferred, command, nil, false, func(pool *agentsv1alpha1.SandboxSet) {
			pool.Spec.Template.Spec.Containers[0].ReadinessProbe = &corev1.Probe{
				ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"test", "-e", "/tmp/allow-app-ready"}}},
				PeriodSeconds: 1,
			}
		})
		oldPod := readyPod(Default, warm)
		claim := newClaim(pool, nil, nil, false, func(c *agentsv1alpha1.SandboxClaim) {
			c.Spec.WaitReadyTimeout = &metav1.Duration{Duration: 5 * time.Second}
			c.Spec.ClaimTimeout = &metav1.Duration{Duration: 12 * time.Second}
			c.Spec.CreateOnNoStock = true
			c.Spec.ReserveFailedSandbox = false
		})
		assertRetained := func(g Gomega) {
			owned := &agentsv1alpha1.SandboxList{}
			g.Expect(k8sClient.List(ctx, owned, client.InNamespace(namespace), client.MatchingLabels{agentsv1alpha1.LabelSandboxClaimName: claim.Name})).To(Succeed())
			g.Expect(owned.Items).To(HaveLen(1))
			box := &owned.Items[0]
			g.Expect(box.UID).To(Equal(warm.UID))
			g.Expect(box.DeletionTimestamp.IsZero()).To(BeTrue())
			g.Expect(box.Annotations[agentsv1alpha1.AnnotationOwner]).To(Equal(string(claim.UID)))
			request, err := runtimeclient.GetInitRuntimeRequest(box)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(request).NotTo(BeNil())
			g.Expect(request.StartupDelivered).To(BeTrue())
			g.Expect(request.StartupHealthPending).To(BeTrue())
			g.Expect(request.StartupPodUID).To(Equal(string(oldPod.UID)))
			pod := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), pod)).To(Succeed())
			g.Expect(pod.UID).To(Equal(oldPod.UID))
			out, err := podExec(box, "cat", utils.SandboxEnvClaimDir+"/.env_ready")
			g.Expect(err).NotTo(HaveOccurred(), out)
			g.Expect(out).To(Equal(string(warm.UID)))
			out, err = podExec(box, "cat", utils.SandboxEnvClaimDir+"/e2e-health-boots")
			g.Expect(err).NotTo(HaveOccurred(), out)
			g.Expect(out).To(Equal("boot\n"))
		}
		Eventually(assertRetained, waitTimeout, pollInterval).Should(Succeed(), "the application must be published on the original binding before timeout")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
			g.Expect(claim.Status.Phase).To(Equal(agentsv1alpha1.SandboxClaimPhaseCompleted))
			g.Expect(claim.Status.ClaimedReplicas).To(BeZero())
			condition := apimeta.FindStatusCondition(claim.Status.Conditions, string(agentsv1alpha1.SandboxClaimConditionTimedOut))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		}, waitTimeout, pollInterval).Should(Succeed())
		Consistently(assertRetained, 3*time.Second, pollInterval).Should(Succeed(), "timeout must not delete, replace or relaunch the published instance")
	})

	It("passes exec readiness and liveness before claim then runs both real probes without restart", func(specCtx SpecContext) {
		ctx = specCtx
		probeCommand := func(marker string) []string {
			return []string{"bash", "-c", `test "$VALUE" = probe-value && test -f /tmp/deferred-started && printf '%s' "$VALUE" > "$1"`, "_", marker}
		}
		readiness := probeCommand("/tmp/deferred-readiness")
		liveness := probeCommand("/tmp/deferred-liveness")
		pool, warm := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false, func(p *agentsv1alpha1.SandboxSet) {
			main := &p.Spec.Template.Spec.Containers[0]
			main.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: readiness}}, PeriodSeconds: 1, TimeoutSeconds: 2, FailureThreshold: 3}
			main.LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: liveness}}, PeriodSeconds: 1, TimeoutSeconds: 2, FailureThreshold: 3}
		})
		pod := readyPod(Default, warm)
		Expect(pod.Spec.Containers[0].ReadinessProbe.Exec.Command).To(Equal(append([]string{"/bin/bash", utils.RunWithEnvsScript, "--probe", utils.StartupHealthReportArg, "--"}, readiness...)))
		Expect(pod.Spec.Containers[0].LivenessProbe.Exec.Command).To(Equal(append([]string{"/bin/bash", utils.RunWithEnvsScript, "--probe", "--"}, liveness...)))
		Consistently(func(g Gomega) {
			current := readyPod(g, warm)
			g.Expect(current.UID).To(Equal(pod.UID))
			g.Expect(current.Status.ContainerStatuses[0].RestartCount).To(BeZero())
			got, err := podExec(warm, "bash", "-c", "test ! -e /tmp/deferred-started && test ! -e /tmp/deferred-readiness && test ! -e /tmp/deferred-liveness")
			g.Expect(err).NotTo(HaveOccurred(), got)
		}, 6*time.Second, pollInterval).Should(Succeed())
		box := waitForClaim(newClaim(pool, map[string]string{"VALUE": "probe-value"}, nil, false))
		checkApplication(box, "template", "probe-value")
		Eventually(func(g Gomega) {
			for _, marker := range []string{"/tmp/deferred-readiness", "/tmp/deferred-liveness"} {
				got, err := podExec(box, "cat", marker)
				g.Expect(err).NotTo(HaveOccurred(), got)
				g.Expect(got).To(Equal("probe-value"))
			}
		}, waitTimeout, pollInterval).Should(Succeed())
		Consistently(func(g Gomega) {
			current := readyPod(g, box)
			g.Expect(current.UID).To(Equal(pod.UID))
			g.Expect(current.Status.ContainerStatuses[0].RestartCount).To(BeZero())
		}, 6*time.Second, pollInterval).Should(Succeed())
		checkSignal(box)
	})

	It("preserves PID-1 TERM exit code and replays immutable startup files across a container restart", func(specCtx SpecContext) {
		ctx = specCtx
		pool, _ := newPool(agentsv1alpha1.StartupModeDeferred, nil, nil, false)
		command := []string{"bash", "-c", `trap 'printf "%s" "$VALUE" > /mnt/envd/claim/term-value; exit 42' TERM; printf '%s\n' started >> /mnt/envd/claim/term-runs; printf '%s' "$VALUE" > /tmp/deferred-value; printf '%s' "$1" > /tmp/deferred-started; while true; do sleep 1; done`, "_", "restart 'quoted'\ncommand"}
		box := waitForClaim(newClaim(pool, map[string]string{"VALUE": "term-value"}, command, false))
		checkApplication(box, command[4], "term-value")
		checkSignal(box)
		pod := readyPod(Default, box)
		Expect(pod.Status.ContainerStatuses[0].RestartCount).To(BeZero())
		checksumCommand := []string{"bash", "-c", "sha256sum /mnt/envd/claim/env.sh /mnt/envd/claim/cmd.sh /mnt/envd/claim/.env_ready"}
		before, err := podExec(box, checksumCommand...)
		Expect(err).NotTo(HaveOccurred(), before)
		Eventually(func() (string, error) { return podExec(box, "cat", "/mnt/envd/claim/term-runs") }, waitTimeout, pollInterval).Should(Equal("started\n"))
		termOutput, termErr := podExec(box, "bash", "-c", "kill -TERM 1")
		Eventually(func(g Gomega) {
			current := readyPod(g, box)
			g.Expect(current.UID).To(Equal(pod.UID))
			status := current.Status.ContainerStatuses[0]
			g.Expect(status.RestartCount).To(Equal(int32(1)))
			g.Expect(status.ContainerID).NotTo(Equal(pod.Status.ContainerStatuses[0].ContainerID))
			g.Expect(status.LastTerminationState.Terminated).NotTo(BeNil())
			g.Expect(status.LastTerminationState.Terminated.ExitCode).To(Equal(int32(42)))
			value, err := podExec(box, "cat", "/mnt/envd/claim/term-value")
			g.Expect(err).NotTo(HaveOccurred(), value)
			g.Expect(value).To(Equal("term-value"))
			value, err = podExec(box, "cat", "/mnt/envd/claim/term-runs")
			g.Expect(err).NotTo(HaveOccurred(), value)
			g.Expect(value).To(Equal("started\nstarted\n"))
		}, waitTimeout, pollInterval).Should(Succeed(), "TERM request returned %v: %s", termErr, termOutput)
		checkApplication(box, command[4], "term-value")
		after, err := podExec(box, checksumCommand...)
		Expect(err).NotTo(HaveOccurred(), after)
		Expect(after).To(Equal(before))
		checkSignal(box)
	})

	It("keeps two templateRef pools sharing one SandboxTemplate isolated", func(specCtx SpecContext) {
		ctx = specCtx
		firstPool, firstWarm := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, true)
		secondPool, secondWarm := newPool(agentsv1alpha1.StartupModeDeferred, nil, nil, false, func(p *agentsv1alpha1.SandboxSet) {
			p.Spec.Template = nil
			p.Spec.TemplateRef = firstPool.Spec.TemplateRef.DeepCopy()
		})
		Expect(secondPool.Spec.TemplateRef.Name).To(Equal(firstPool.Spec.TemplateRef.Name))
		template := &agentsv1alpha1.SandboxTemplate{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: firstPool.Spec.TemplateRef.Name}, template)).To(Succeed())
		originalSpec := template.Spec.DeepCopy()
		firstClaim := newClaim(firstPool, map[string]string{"VALUE": "first-shared"}, appCommand("first-command"), false)
		secondClaim := newClaim(secondPool, map[string]string{"VALUE": "second-shared"}, nil, false)
		first, second := waitForClaim(firstClaim), waitForClaim(secondClaim)
		Expect(first.Name).To(Equal(firstWarm.Name))
		Expect(second.Name).To(Equal(secondWarm.Name))
		Expect(first.Status.PodInfo.PodUID).NotTo(Equal(second.Status.PodInfo.PodUID))
		Expect(first.Annotations[agentsv1alpha1.AnnotationOwner]).To(Equal(string(firstClaim.UID)))
		Expect(second.Annotations[agentsv1alpha1.AnnotationOwner]).To(Equal(string(secondClaim.UID)))
		checkApplication(first, "first-command", "first-shared")
		checkApplication(second, "template", "second-shared")
		checkSignal(first)
		checkSignal(second)
		got, err := podExec(second, "test", "!", "-e", utils.SandboxEnvClaimDir+"/cmd.sh")
		Expect(err).NotTo(HaveOccurred(), got)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(template), template)).To(Succeed())
		Expect(template.Spec).To(Equal(*originalSpec), "claim must not mutate the shared template")
	})

	It("claims three distinct warm replicas as one batch without duplicate ownership", func(specCtx SpecContext) {
		ctx = specCtx
		pool, _ := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false, func(p *agentsv1alpha1.SandboxSet) {
			p.Spec.Replicas = 3
		})
		stock := &agentsv1alpha1.SandboxList{}
		Expect(k8sClient.List(ctx, stock, client.InNamespace(namespace), client.MatchingLabels{
			agentsv1alpha1.LabelSandboxPool: pool.Name, agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False,
		})).To(Succeed())
		Expect(stock.Items).To(HaveLen(3))
		warmUIDs := make(map[string]types.UID, 3)
		for i := range stock.Items {
			warm := &stock.Items[i]
			warmUIDs[warm.Name] = readyPod(Default, warm).UID
			got, err := podExec(warm, "test", "!", "-e", "/tmp/deferred-started")
			Expect(err).NotTo(HaveOccurred(), got)
		}
		claim := newClaim(pool, map[string]string{"VALUE": "batch-value"}, appCommand("batch-command"), false, func(c *agentsv1alpha1.SandboxClaim) {
			c.Spec.Replicas = ptr.To[int32](3)
			c.Spec.CreateOnNoStock = false
		})
		waitForClaim(claim)
		claimed := &agentsv1alpha1.SandboxList{}
		Expect(k8sClient.List(ctx, claimed, client.InNamespace(namespace), client.MatchingLabels{agentsv1alpha1.LabelSandboxClaimName: claim.Name})).To(Succeed())
		Expect(claimed.Items).To(HaveLen(3))
		seen := make(map[types.UID]bool, 3)
		for i := range claimed.Items {
			box := &claimed.Items[i]
			Expect(box.Annotations[agentsv1alpha1.AnnotationOwner]).To(Equal(string(claim.UID)))
			Expect(warmUIDs).To(HaveKeyWithValue(box.Name, box.Status.PodInfo.PodUID))
			Expect(seen[box.Status.PodInfo.PodUID]).To(BeFalse())
			seen[box.Status.PodInfo.PodUID] = true
			checkApplication(box, "batch-command", "batch-value")
			checkSignal(box)
		}
		// Completed claims are terminal: later reconciles must not allocate extra deliveries.
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
			g.Expect(claim.Status.ClaimedReplicas).To(Equal(int32(3)))
			list := &agentsv1alpha1.SandboxList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{agentsv1alpha1.LabelSandboxClaimName: claim.Name})).To(Succeed())
			g.Expect(list.Items).To(HaveLen(3))
		}, 5*time.Second, pollInterval).Should(Succeed())
	})

	It("cold-creates a Deferred sandbox from an empty pool when CreateOnNoStock is true", func(specCtx SpecContext) {
		ctx = specCtx
		pool, warm := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false, func(p *agentsv1alpha1.SandboxSet) {
			p.Spec.Replicas = 0
		})
		Expect(warm).To(BeNil())
		stock := &agentsv1alpha1.SandboxList{}
		Expect(k8sClient.List(ctx, stock, client.InNamespace(namespace))).To(Succeed())
		Expect(stock.Items).To(BeEmpty())
		claim := newClaim(pool, map[string]string{"VALUE": "cold-value"}, appCommand("cold-command"), false, func(c *agentsv1alpha1.SandboxClaim) {
			c.Spec.CreateOnNoStock = true
		})
		box := waitForClaim(claim)
		Expect(box.Labels[agentsv1alpha1.LabelSandboxClaimMethod]).To(Equal(string(agentsv1alpha1.ClaimMethodColdStart)))
		checkApplication(box, "cold-command", "cold-value")
		checkSignal(box)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)).To(Succeed())
		Expect(pool.Spec.Replicas).To(BeZero())
	})

	It("launches the application only after a claim-time in-place image update", func(specCtx SpecContext) {
		ctx = specCtx
		const bootLog = utils.SandboxEnvClaimDir + "/e2e-image-boots"
		command := []string{"bash", "-c", `sha256sum </etc/os-release >> "$1"; exec tail -f /dev/null`, "_", bootLog}
		pool, warm := newPool(agentsv1alpha1.StartupModeDeferred, command, nil, false)
		oldPod := readyPod(Default, warm)
		oldFingerprint, err := podExec(warm, "bash", "-c", `sha256sum </etc/os-release`)
		Expect(err).NotTo(HaveOccurred(), oldFingerprint)
		claim := newClaim(pool, nil, nil, false, func(c *agentsv1alpha1.SandboxClaim) {
			c.Spec.InplaceUpdate = &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{Image: altImage}
		})
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
			g.Expect(claim.Status.Phase).To(Equal(agentsv1alpha1.SandboxClaimPhaseCompleted))
			g.Expect(claim.Status.ClaimedReplicas).To(Equal(int32(1)))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(warm), warm)).To(Succeed())
			pod := readyPod(g, warm)
			g.Expect(pod.UID).To(Equal(oldPod.UID))
			expectImage(g, altImage, pod.Status.ContainerStatuses[0].Image)
			g.Expect(warm.Status.ObservedGeneration).To(Equal(warm.Generation))
			g.Expect(pod.Labels[agentsv1alpha1.PodLabelTemplateHash]).To(Equal(warm.Status.UpdateRevision))
			g.Expect(warm.Labels[agentsv1alpha1.LabelSandboxClaimName]).To(Equal(claim.Name))
			fingerprint, err := podExec(warm, "bash", "-c", `sha256sum </etc/os-release`)
			g.Expect(err).NotTo(HaveOccurred(), fingerprint)
			g.Expect(fingerprint).NotTo(Equal(oldFingerprint), "the two test images must have distinct /etc/os-release contents")
			boots, err := podExec(warm, "cat", bootLog)
			g.Expect(err).NotTo(HaveOccurred(), boots)
			g.Expect(boots).To(Equal(fingerprint), "the old image must not have launched the application")
		}, waitTimeout, pollInterval).Should(Succeed())
		checkSignal(warm)
	})

	It("replays claim env and command after Stop pause and resume", func(specCtx SpecContext) {
		ctx = specCtx
		pool, _ := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false)
		box := waitForClaim(newClaim(pool, map[string]string{"VALUE": "resume-value"}, appCommand("claim"), false))
		checkApplication(box, "claim", "resume-value")
		oldUID := box.Status.PodInfo.PodUID
		By("Pausing the claimed sandbox and waiting for its Pod to be deleted")
		box.Spec.Paused = true
		Expect(updateSandboxSpec(ctx, box)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
			g.Expect(box.Status.Phase).To(Equal(agentsv1alpha1.SandboxPaused))
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), &corev1.Pod{}))).To(BeTrue())
		}, waitTimeout, pollInterval).Should(Succeed())
		By("Resuming with a new Pod generation")
		box.Spec.Paused = false
		Expect(updateSandboxSpec(ctx, box)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
			g.Expect(box.Status.Phase).To(Equal(agentsv1alpha1.SandboxRunning))
			g.Expect(box.Status.PodInfo.PodUID).NotTo(BeEmpty())
			g.Expect(box.Status.PodInfo.PodUID).NotTo(Equal(oldUID))
			condition := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.RuntimeInitialized))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		}, waitTimeout, pollInterval).Should(Succeed())
		checkApplication(box, "claim", "resume-value")
		checkSignal(box)
	})

	It("replays claim env and command after a Recreate upgrade", func(specCtx SpecContext) {
		ctx = specCtx
		pool, _ := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false)
		box := waitForClaim(newClaim(pool, map[string]string{"VALUE": "upgrade-value"}, appCommand("claim"), false))
		checkApplication(box, "claim", "upgrade-value")
		oldUID := box.Status.PodInfo.PodUID
		box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}
		Expect(updateSandboxSpec(ctx, box)).To(Succeed())
		box.Spec.Template.Spec.Containers[0].Image = altImage
		Expect(updateSandboxSpec(ctx, box)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), box)).To(Succeed())
			pod := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(box), pod)).To(Succeed())
			g.Expect(pod.UID).NotTo(Equal(oldUID))
			g.Expect(pod.Spec.Containers[0].Image).To(Equal(altImage))
			condition := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionUpgrading))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Reason).To(Equal(agentsv1alpha1.SandboxUpgradingReasonSucceeded))
		}, waitTimeout, pollInterval).Should(Succeed())
		checkApplication(box, "claim", "upgrade-value")
		checkSignal(box)
	})

	DescribeTable("rejects invalid claims without starting the warm process",
		func(specCtx SpecContext, mode agentsv1alpha1.StartupMode, env map[string]string, command []string) {
			ctx = specCtx
			pool, warm := newPool(mode, appCommand("template"), nil, false)
			claim := newClaim(pool, env, command, false)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
				g.Expect(claim.Status.Phase).To(Equal(agentsv1alpha1.SandboxClaimPhaseCompleted))
				g.Expect(claim.Status.ClaimedReplicas).To(BeZero())
				g.Expect(claim.Status.Conditions).To(ContainElement(WithTransform(func(c metav1.Condition) string { return c.Reason }, Equal("InvalidClaimSpec"))))
			}, waitTimeout, pollInterval).Should(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(warm), warm)).To(Succeed())
			Expect(warm.Labels[agentsv1alpha1.LabelSandboxIsClaimed]).To(Equal(agentsv1alpha1.False))
			if mode == agentsv1alpha1.StartupModeDeferred {
				Consistently(func(g Gomega) {
					pod := readyPod(g, warm)
					g.Expect(pod.Status.ContainerStatuses[0].RestartCount).To(BeZero())
					got, err := podExec(warm, "bash", "-c", "test ! -e /tmp/deferred-started && test ! -e /mnt/envd/claim/.env_ready && test ! -e /mnt/envd/claim/env.sh && test ! -e /mnt/envd/claim/cmd.sh")
					g.Expect(err).NotTo(HaveOccurred(), got)
				}, 3*time.Second, pollInterval).Should(Succeed())
			} else {
				checkApplication(warm, "template", "pool-value")
			}
		},
		Entry("Immediate pools reject a claim command", agentsv1alpha1.StartupModeImmediate, map[string]string(nil), appCommand("claim")),
		Entry("invalid env names are rejected", agentsv1alpha1.StartupModeDeferred, map[string]string{"1INVALID": "value"}, []string(nil)),
	)

	DescribeTable("rejects invalid Deferred pool configuration at admission",
		func(specCtx SpecContext, configure func(*agentsv1alpha1.SandboxSet), message string) {
			ctx = specCtx
			// Reuse the concrete pool template without creating stock before the invalid create.
			pool, _ := newPool(agentsv1alpha1.StartupModeDeferred, appCommand("template"), nil, false, func(p *agentsv1alpha1.SandboxSet) { p.Spec.Replicas = 0 })
			invalid := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "invalid-pool", Namespace: namespace}, Spec: *pool.Spec.DeepCopy()}
			configure(invalid)
			err := k8sClient.Create(ctx, invalid)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(invalid), &agentsv1alpha1.SandboxSet{}))).To(BeTrue())
			list := &corev1.PodList{}
			Expect(k8sClient.List(ctx, list, client.InNamespace(namespace))).To(Succeed())
			Expect(list.Items).To(BeEmpty())
		},
		Entry("Deferred startup requires an agent-runtime", func(p *agentsv1alpha1.SandboxSet) {
			p.Spec.Runtimes = nil
		}, "Deferred startup requires agent-runtime"),
		Entry("explicitly non-root Deferred pool is rejected", func(p *agentsv1alpha1.SandboxSet) {
			p.Spec.Template.Spec.SecurityContext = nil
			p.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To[int64](1000)}
		}, "root main container"),
	)
})

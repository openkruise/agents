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

package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/runtime/config"
)

// startupHealthProbe recognizes only workload exec probes. In Deferred mode
// allowed non-exec probes target runtime ports, not the application.
func startupHealthProbe(pod *corev1.Pod) (required, instrumented bool) {
	if len(pod.Spec.Containers) == 0 {
		return false, false
	}
	main := pod.Spec.Containers[0]
	// The pod builder wraps only template probes, before runtime injection.
	// Injected envd probes (including injected exec probes) must not qualify.
	if cmd := wrappedExecHealthCommand(main.ReadinessProbe); cmd != nil {
		return true, len(cmd) > 4 && (cmd[3] == utils.StartupHealthReportArg || cmd[3] == utils.StartupHealthOnceArg)
	}
	return wrappedExecHealthCommand(main.StartupProbe) != nil, false
}

func wrappedExecHealthCommand(probe *corev1.Probe) []string {
	if probe == nil || probe.Exec == nil {
		return nil
	}
	cmd := probe.Exec.Command
	if len(cmd) < 5 || cmd[1] != utils.RunWithEnvsScript || cmd[2] != "--probe" {
		return nil
	}
	return cmd
}

func startupHealthContainerID(pod *corev1.Pod) string {
	if len(pod.Spec.Containers) != 0 {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == pod.Spec.Containers[0].Name && status.State.Running != nil {
				return status.ContainerID
			}
		}
	}
	return ""
}

func startupHealthTargetMatches(expected, current *agentsv1alpha1.Sandbox, pod *corev1.Pod, request *config.InitRuntimeOptions, containerID string) bool {
	return request.StartupDelivered && request.StartupPodUID == string(pod.UID) &&
		startupHealthContainerID(pod) == containerID && current.Generation == expected.Generation &&
		current.Generation == current.Status.ObservedGeneration && current.Status.UpdateRevision == expected.Status.UpdateRevision &&
		pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == expected.Status.UpdateRevision
}

// PublishStartupAndWaitForHealth is used by first-delivery owners. The returned
// publication bit must remain true if only the health gate or bookkeeping fails.
func PublishStartupAndWaitForHealth(ctx context.Context, box *agentsv1alpha1.Sandbox, cli client.Client, live client.Reader, deadline time.Time, rtOpts ...Option) (bool, error) {
	published, err := DeliverStartupData(ctx, box, cli, rtOpts...)
	if err != nil || !published {
		return published, err
	}
	healthCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	return true, WaitForStartupHealth(healthCtx, box, cli, live, rtOpts...)
}

// WaitForStartupHealth consumes a fresh kubelet probe receipt for committed
// startup data. It runs no initialization and does not use Pod Ready as proof.
// live reads bypass the informer before a receipt is accepted.
func WaitForStartupHealth(ctx context.Context, box *agentsv1alpha1.Sandbox, cli client.Client, live client.Reader, rtOpts ...Option) error {
	request, err := GetInitRuntimeRequest(box)
	if err != nil || request == nil || !request.StartupHealthPending {
		return err
	}
	if !request.StartupDelivered || request.StartupPodUID != string(box.Status.PodInfo.PodUID) {
		return fmt.Errorf("startup health requires confirmed publication on the current Pod")
	}
	key := startupPodKey(box)
	pod := &corev1.Pod{}
	if err := cli.Get(ctx, key, pod); err != nil {
		return fmt.Errorf("read Pod for startup health: %w", err)
	}
	owner := metav1.GetControllerOfNoCopy(pod)
	if owner == nil || owner.UID != box.UID || pod.UID != box.Status.PodInfo.PodUID || !pod.DeletionTimestamp.IsZero() || pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != box.Status.UpdateRevision {
		return fmt.Errorf("startup health target changed")
	}
	if _, instrumented := startupHealthProbe(pod); !instrumented {
		return fmt.Errorf("configured Deferred application probe cannot report post-publication health; recreate the Pod with health instrumentation")
	}

	// The request is created after publication. The wrapper captures it before
	// checking the application, so past (including prewarm) checks cannot match.
	fs := NewRuntime(box, rtOpts...).Filesystem()
	var challenge, containerID string
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("application health not confirmed after Deferred startup publication: %w", err)
		}
		if err := cli.Get(ctx, key, pod); err != nil {
			return fmt.Errorf("read current startup health target: %w", err)
		}
		if pod.UID != box.Status.PodInfo.PodUID || !pod.DeletionTimestamp.IsZero() || pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != box.Status.UpdateRevision {
			return fmt.Errorf("startup health target changed")
		}
		if currentID := startupHealthContainerID(pod); currentID == "" {
			containerID, challenge = "", ""
		} else if currentID != containerID {
			containerID, challenge = currentID, string(pod.UID)+":"+uuid.NewString()
			_, err = fs.Write(ctx, WriteFileRequest{FilePath: utils.SandboxEnvClaimDir + "/.health_request", Content: []byte(challenge),
				Username: defaultRuntimeFilesUsername, AuthUser: defaultRuntimeFilesUsername, Timeout: 5 * time.Second, Permissions: 0o600})
			if err != nil {
				return fmt.Errorf("request Deferred application health check: %w", err)
			}
		} else {
			body, err := fs.ReadFile(ctx, ReadFileRequest{FilePath: utils.SandboxEnvClaimDir + "/.health_receipt", Username: defaultRuntimeFilesUsername,
				AuthUser: defaultRuntimeFilesUsername, Timeout: 5 * time.Second, MaxBytes: int64(len(challenge))})
			if err == nil && string(body) == challenge {
				return recordStartupState(ctx, box, cli, &containerID, live)
			}
			if err != nil && !errors.Is(err, ErrRuntimePathNotFound) && !errors.Is(err, ErrRuntimeFileTooLarge) {
				var apiErr *APIError
				if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
					return fmt.Errorf("read Deferred application health receipt: %w", err)
				}
				// A transient read failure is not proof of health or startup failure.
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("application health not confirmed after Deferred startup publication: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

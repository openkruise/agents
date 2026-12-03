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
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Kata hypervisor annotations that pin the guest VM size. When Kata runs with
	// static sandbox resource management (static_sandbox_resource_mgmt=true, the
	// mode required for a deterministic checkpoint footprint) the VM boots at
	// these values, or the runtime config defaults when they are absent, and
	// ignores the pod's container resources. A workload larger than the configured
	// default_memory therefore OOMs inside the guest even though the pod requests
	// more. Stamping the annotations from the sandbox resources keeps the VM sized
	// to the workload without touching the shared Kata configuration.
	kataAnnotationDefaultMemory = "io.katacontainers.config.hypervisor.default_memory"
	kataAnnotationDefaultVcpus  = "io.katacontainers.config.hypervisor.default_vcpus"

	// kataHandlerPrefix matches the built-in Kata RuntimeClass handlers
	// (kata, kata-qemu, kata-clh, kata-dragonball, ...). A custom handler that does
	// not follow the convention is left untouched; set the annotations explicitly
	// for those.
	kataHandlerPrefix = "kata"

	mib = 1 << 20
)

// injectKataVMResourceAnnotations sizes the Kata guest VM from the sandbox's
// container resources. It only fills annotations the user has not set explicitly,
// so an explicit default_memory/default_vcpus always wins. The RuntimeClass is
// resolved to confirm the handler is Kata before stamping; a missing RuntimeClass
// is skipped (the pod cannot schedule anyway) and a transient read error is
// returned so pod generation retries rather than silently booting an undersized VM.
func injectKataVMResourceAnnotations(ctx context.Context, cli client.Client, pod *corev1.Pod) error {
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName == "" {
		return nil
	}
	_, hasMemory := pod.Annotations[kataAnnotationDefaultMemory]
	_, hasVcpus := pod.Annotations[kataAnnotationDefaultVcpus]
	if hasMemory && hasVcpus {
		return nil
	}

	rc := &nodev1.RuntimeClass{}
	if err := cli.Get(ctx, client.ObjectKey{Name: *pod.Spec.RuntimeClassName}, rc); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !strings.HasPrefix(rc.Handler, kataHandlerPrefix) {
		return nil
	}

	memMiB, vcpus := kataVMSize(pod.Spec.Containers)
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	if !hasMemory && memMiB > 0 {
		pod.Annotations[kataAnnotationDefaultMemory] = strconv.FormatInt(memMiB, 10)
	}
	if !hasVcpus && vcpus > 0 {
		pod.Annotations[kataAnnotationDefaultVcpus] = strconv.FormatInt(vcpus, 10)
	}
	klog.FromContext(ctx).V(4).Info("sized Kata VM from sandbox resources",
		"pod", klog.KObj(pod), "defaultMemoryMiB", memMiB, "defaultVcpus", vcpus)
	return nil
}

// kataVMSize derives the guest VM memory (MiB, rounded up) and vCPU count (whole
// cores, rounded up) from the pod's containers: the sum of memory limits and the
// sum of CPU limits, falling back to requests when a limit is not set. Summing
// reflects that the containers share one guest and run concurrently.
func kataVMSize(containers []corev1.Container) (memMiB int64, vcpus int64) {
	var memBytes, cpuMillis int64
	for i := range containers {
		memBytes += containerMemoryBytes(&containers[i])
		cpuMillis += containerCPUMillis(&containers[i])
	}
	if memBytes > 0 {
		memMiB = (memBytes + mib - 1) / mib
	}
	if cpuMillis > 0 {
		vcpus = (cpuMillis + 999) / 1000
	}
	return memMiB, vcpus
}

func containerMemoryBytes(c *corev1.Container) int64 {
	if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		return q.Value()
	}
	if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
		return q.Value()
	}
	return 0
}

func containerCPUMillis(c *corev1.Container) int64 {
	if q, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		return q.MilliValue()
	}
	if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
		return q.MilliValue()
	}
	return 0
}

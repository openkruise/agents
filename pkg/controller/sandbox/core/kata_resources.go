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
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	kataAnnotationDefaultMemory = "io.katacontainers.config.hypervisor.default_memory"
	kataAnnotationDefaultVcpus  = "io.katacontainers.config.hypervisor.default_vcpus"
	kataVMSizingAnnotation      = "agents.kruise.io/kata-vm-sizing"
	kataVMSizingDragonball      = "runtime-rs-dragonball"

	// Dragonball's annotation parser rejects memory below 64 MiB; this is not a guest boot guarantee.
	kataDragonballMinMemoryMiB = 64
	mib                        = 1 << 20
)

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
		return fmt.Errorf("get RuntimeClass %q for Kata VM sizing: %w", *pod.Spec.RuntimeClassName, err)
	}
	profile := rc.Annotations[kataVMSizingAnnotation]
	switch profile {
	case "":
		return nil
	case kataVMSizingDragonball:
	default:
		return fmt.Errorf("RuntimeClass %q has unsupported %s value %q", rc.Name, kataVMSizingAnnotation, profile)
	}

	memMiB, vcpus := kataVMSize(pod.Spec.Containers)
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	if !hasMemory && memMiB > 0 {
		memMiB = max(memMiB, kataDragonballMinMemoryMiB)
		pod.Annotations[kataAnnotationDefaultMemory] = strconv.FormatInt(memMiB, 10)
	}
	if !hasVcpus && vcpus > 0 {
		pod.Annotations[kataAnnotationDefaultVcpus] = strconv.FormatInt(vcpus, 10)
	}
	logf.FromContext(ctx).V(4).Info("set Kata VM resource overrides",
		"pod", klog.KObj(pod), "profile", profile,
		"defaultMemoryMiB", pod.Annotations[kataAnnotationDefaultMemory], "defaultVcpus", pod.Annotations[kataAnnotationDefaultVcpus])
	return nil
}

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

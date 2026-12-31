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

package job

import (
	"flag"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
	commitutil "github.com/openkruise/agents/pkg/utils/commit"
)

var backoffLimit = 1

func init() {
	flag.IntVar(&backoffLimit, "job-backoff-limit", backoffLimit, "BackoffLimit for agent job.")
}

// JobGenerator generates K8s Job specs for commit operations.
type JobGenerator struct {
	Commit *v1alpha1.Commit
	Pod    *corev1.Pod
	// DockerConfigSecretName is the name of an existing Secret (same namespace as Pod)
	// to mount as registry auth for pushing. Empty means anonymous push.
	DockerConfigSecretName string
}

func (g *JobGenerator) commitContainerID() string {
	for _, status := range g.Pod.Status.ContainerStatuses {
		if status.Name == g.Commit.Spec.ContainerName {
			containerID := strings.TrimPrefix(status.ContainerID, "containerd://")
			if containerID == status.ContainerID {
				return ""
			}
			return containerID
		}
	}
	return ""
}

func (g *JobGenerator) commitLabels() map[string]string {
	labels := map[string]string{
		commitutil.LabelCommitUID: string(g.Commit.UID),
	}
	// A Commit name can be longer than the 63-character label-value limit. Skip
	// the name label then, rather than making the whole Job invalid. Users can
	// select by LabelCommitUID.
	if len(validation.IsValidLabelValue(g.Commit.Name)) == 0 {
		labels[commitutil.LabelCommitName] = g.Commit.Name
	}
	return labels
}

// podTemplateLabels returns the labels set on the commit Job pod template.
// Besides commit identification, it carries the created-by label so the pod is
// captured by the informer cache when CachePodLabelSelector filters pods.
// The value deliberately differs from utils.CreatedBySandbox so the pod delete
// validating webhook does not treat the job pod as a sandbox-managed pod.
func (g *JobGenerator) podTemplateLabels() map[string]string {
	labels := g.commitLabels()
	labels[utils.PodLabelCreatedBy] = utils.CreatedByCommit
	return labels
}

func (g *JobGenerator) commitArgs() []string {
	args := []string{
		fmt.Sprintf("--%s=%s", ArgContainerID, g.commitContainerID()),
		fmt.Sprintf("--%s=%s", ArgImage, g.Commit.Spec.Image),
	}
	if compression := ConfiguredCommitCompression(); compression != "" {
		args = append(args, fmt.Sprintf("--%s=%s", ArgCompression, compression))
	}
	return args
}

func (g *JobGenerator) volumes() ([]corev1.Volume, []corev1.VolumeMount) {
	directoryOrCreate := corev1.HostPathDirectoryOrCreate
	containerdPath := Config().ContainerdSockPath()
	volumes := []corev1.Volume{
		{
			// Mount the host containerd runtime directory so commit-job can access
			// the containerd socket and run nerdctl against the source container.
			Name: "host-containerd-run",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: containerdPath,
					Type: &directoryOrCreate,
				},
			},
		},
		{
			// Mount containerd registry configuration so nerdctl can load hosts.toml
			// and TLS settings consistently with the host containerd runtime.
			Name: "host-containerd-certs",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: "/etc/containerd/certs.d",
					Type: &directoryOrCreate,
				},
			},
		},
	}
	volumeMounts := []corev1.VolumeMount{
		{
			Name:      "host-containerd-run",
			MountPath: containerdPath,
		},
		{
			Name:      "host-containerd-certs",
			MountPath: "/etc/containerd/certs.d",
			ReadOnly:  true,
		},
	}
	if g.DockerConfigSecretName != "" {
		volumes = append(volumes, corev1.Volume{
			// Mount the optional dockerconfigjson Secret as a Docker config file so
			// nerdctl push can authenticate to the target registry.
			Name: "docker-config",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: g.DockerConfigSecretName,
					Items: []corev1.KeyToPath{
						{Key: ".dockerconfigjson", Path: "config.json"},
					},
				},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      "docker-config",
			MountPath: "/var/run/secrets/registry",
			ReadOnly:  true,
		})
	}
	return volumes, volumeMounts
}

// GenerateCommitJob creates a K8s Job spec for the commit operation.
func (g *JobGenerator) GenerateCommitJob() (*batchv1.Job, error) {
	if g.Commit == nil {
		return nil, fmt.Errorf("commit is nil")
	}
	if g.Pod == nil {
		return nil, fmt.Errorf("pod is nil")
	}
	if g.commitContainerID() == "" {
		return nil, fmt.Errorf("containerd container not found in pod status")
	}
	if g.Pod.Spec.NodeName == "" {
		return nil, fmt.Errorf("pod node name is empty (unscheduled)")
	}

	jobImage := Config().AgentJobImage()
	if jobImage == "" {
		return nil, fmt.Errorf("env AGENT_JOB_IMAGE is empty")
	}

	volumes, volumeMounts := g.volumes()

	rootUID := int64(0)
	trueVal := true
	backoff := int32(backoffLimit) // #nosec G115 -- backoffLimit is a small constant

	// Map CommitSpec.TimeoutSeconds to Job's ActiveDeadlineSeconds
	var activeDeadlineSeconds *int64
	if g.Commit.Spec.TimeoutSeconds > 0 {
		deadline := int64(g.Commit.Spec.TimeoutSeconds)
		activeDeadlineSeconds = &deadline
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: MakeJobName(g.Commit.Name),
			Namespace:    g.Pod.Namespace,
			Labels:       g.commitLabels(),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         v1alpha1.SchemeGroupVersion.String(),
					Kind:               "Commit",
					Name:               g.Commit.Name,
					UID:                g.Commit.UID,
					Controller:         &trueVal,
					BlockOwnerDeletion: &trueVal,
				},
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoff,
			ActiveDeadlineSeconds: activeDeadlineSeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: g.podTemplateLabels(),
				},
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchFields: []corev1.NodeSelectorRequirement{
											{
												Key:      "metadata.name",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{g.Pod.Spec.NodeName},
											},
										},
									},
								},
							},
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
					HostNetwork:   true,
					Tolerations: []corev1.Toleration{
						{Operator: corev1.TolerationOpExists},
					},
					Volumes: volumes,
					Containers: []corev1.Container{
						{
							Name:            AgentJobContainerName,
							Image:           jobImage,
							VolumeMounts:    volumeMounts,
							ImagePullPolicy: Config().ImagePullPolicy(),
							Args:            g.commitArgs(),
							SecurityContext: &corev1.SecurityContext{
								RunAsUser: &rootUID,
							},
						},
					},
				},
			},
		},
	}

	return job, nil
}

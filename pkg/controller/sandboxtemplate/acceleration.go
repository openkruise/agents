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

package sandboxtemplate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/openkruise/agents/api/v1alpha1"
	template "github.com/openkruise/agents/pkg/sandboxtemplate"
	kruise "github.com/openkruise/kruise-api/apps/v1alpha1"
)

const (
	accelerationInProgress   = "InProgress"
	accelerationSucceeded    = "Succeeded"
	accelerationPollInterval = 30 * time.Second
)

// ArtifactsAccelerator treats the Ready version as read-only.
type ArtifactsAccelerator interface {
	// Ensure submits an idempotent request without waiting for completion.
	Ensure(ctx context.Context, version *api.SandboxTemplate) error
	// GetStatus returns nil while the request is in progress.
	GetStatus(ctx context.Context, version *api.SandboxTemplate) (*AccelerationStatus, error)
}

// AccelerationStatus is the final result with a user-visible message.
type AccelerationStatus struct {
	Succeeded bool
	Message   string
}

// finishBuild releases the worker even when recording acceleration status fails.
func (r *Reconciler) finishBuild(ctx context.Context, v *api.SandboxTemplate) (ctrl.Result, error) {
	delay, err := r.reconcileAcceleration(ctx, v)
	_, cleanupErr := r.cleanupBuild(ctx, v)
	return requeueAfter(delay, errors.Join(err, cleanupErr))
}

func (r *Reconciler) reconcileAcceleration(ctx context.Context, v *api.SandboxTemplate) (time.Duration, error) {
	if !template.IsStaticReady(v) || v.Spec.ArtifactsAcceleration == nil || !v.Spec.ArtifactsAcceleration.Enable {
		return 0, nil
	}
	condition := meta.FindStatusCondition(v.Status.Conditions, api.SandboxTemplateConditionArtifactsAccelerationSucceeded)
	// Both InProgress and failures report False. Poll only InProgress so
	// the Version retains its final result after the Job expires.
	if condition != nil && condition.Reason != accelerationInProgress {
		return 0, nil
	}

	a := r.Options.ArtifactsAccelerator
	if a == nil {
		return 0, r.setAcceleration(ctx, v, "Unavailable", "No accelerator is configured.")
	}
	requestCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if condition == nil {
		if err := a.Ensure(requestCtx, v); err != nil {
			logf.FromContext(ctx).Error(err, "Failed to submit artifacts acceleration request")
			// Provider errors may contain private details. Keep them in the controller log.
			const message = "Could not submit the acceleration request. See the controller logs for details."
			return 0, r.setAcceleration(ctx, v, "SubmissionFailed", message)
		}
		return accelerationPollInterval, r.setAcceleration(ctx, v, accelerationInProgress, "Artifacts acceleration is in progress.")
	}

	status, err := a.GetStatus(requestCtx, v)
	if apierrors.IsNotFound(err) {
		// Worker deletion can requeue the Version before the job reaches the cache.
		if time.Since(condition.LastTransitionTime.Time) < accelerationPollInterval {
			return accelerationPollInterval, nil
		}
		return 0, r.setAcceleration(ctx, v, "Unavailable", "The acceleration request is no longer available.")
	}
	if err != nil {
		return 0, fmt.Errorf("get artifacts acceleration status: %w", err)
	}
	if status == nil {
		return accelerationPollInterval, nil
	}
	if status.Succeeded {
		return 0, r.setAcceleration(ctx, v, accelerationSucceeded, status.Message)
	}
	return 0, r.setAcceleration(ctx, v, "Failed", status.Message)
}

func (r *Reconciler) setAcceleration(ctx context.Context, v *api.SandboxTemplate, reason, message string) error {
	before := v.DeepCopy()
	status := metav1.ConditionFalse
	if reason == accelerationSucceeded {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
		Type:   api.SandboxTemplateConditionArtifactsAccelerationSucceeded,
		Status: status, Reason: reason, Message: message, ObservedGeneration: v.Generation,
	})
	if err := r.Status().Patch(ctx, v, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("publish acceleration result %s: %w", reason, err)
	}
	if status == metav1.ConditionFalse && reason != accelerationInProgress {
		r.Recorder.Event(v, corev1.EventTypeWarning, "ArtifactsAccelerationFailed", message)
	}
	return nil
}

type imagePullJobAccelerator struct {
	client client.Client
}

// +kubebuilder:rbac:groups=apps.kruise.io,resources=imagepulljobs,verbs=create;list;watch

// Jobs with the same image, node selector and pull secrets share a key until Kruise removes them by TTL.
func imagePullJobTarget(version *api.SandboxTemplate) (client.ObjectKey, string, error) {
	container := template.BusinessContainer(version.Spec.Template)
	if container == nil || container.Image == "" {
		return client.ObjectKey{}, "", errors.New("missing business image")
	}
	selector := labels.Set(version.Spec.Template.Spec.NodeSelector)
	input := container.Image + "\n" + selector.String()
	for _, name := range pullSecretNames(version) {
		input += "\n" + name
	}
	hash := sha256.Sum256([]byte(input))
	key := client.ObjectKey{Namespace: version.Namespace, Name: fmt.Sprintf("sandbox-prepull-%x", hash[:16])}
	return key, container.Image, nil
}

func pullSecretNames(version *api.SandboxTemplate) []string {
	var names []string
	for _, secret := range version.Spec.Template.Spec.ImagePullSecrets {
		if secret.Name != "" {
			names = append(names, secret.Name)
		}
	}
	return names
}

func (a imagePullJobAccelerator) Ensure(ctx context.Context, version *api.SandboxTemplate) error {
	key, image, err := imagePullJobTarget(version)
	if err != nil {
		return err
	}
	job := &kruise.ImagePullJob{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	job.Spec.Image = image
	job.Spec.PullSecrets = pullSecretNames(version)
	job.Spec.CompletionPolicy = kruise.CompletionPolicy{Type: kruise.Always, TTLSecondsAfterFinished: ptr.To[int32](3600)}
	if selector := version.Spec.Template.Spec.NodeSelector; len(selector) > 0 {
		job.Spec.Selector = &kruise.ImagePullJobNodeSelector{LabelSelector: metav1.LabelSelector{MatchLabels: maps.Clone(selector)}}
	}
	if err := client.IgnoreAlreadyExists(a.client.Create(ctx, job)); err != nil {
		return err
	}
	logf.FromContext(ctx).Info("template linked to image pre-pull job", "imagePullJob", key)
	return nil
}

func (a imagePullJobAccelerator) GetStatus(ctx context.Context, version *api.SandboxTemplate) (*AccelerationStatus, error) {
	key, _, err := imagePullJobTarget(version)
	if err != nil {
		return nil, err
	}
	job := &kruise.ImagePullJob{}
	if err := a.client.Get(ctx, key, job); err != nil {
		return nil, err
	}
	s := job.Status
	if s.CompletionTime == nil {
		return nil, nil
	}
	return &AccelerationStatus{
		Succeeded: s.Desired > 0 && s.Succeeded == s.Desired && s.Failed == 0,
		Message:   fmt.Sprintf("ImagePullJob %s targeted %d nodes, %d succeeded, %d failed.", job.Name, s.Desired, s.Succeeded, s.Failed),
	}, nil
}

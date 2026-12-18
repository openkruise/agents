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
	"encoding/json"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/runtime/config"
)

// SetStartupPreparation records intent before opaque preparation and records
// completion only after all its operations succeed. A stale executor cannot
// acquire preparation or move another Pod's attempt forward.
func SetStartupPreparation(ctx context.Context, box *agentsv1alpha1.Sandbox, cli client.Client, prepared bool) error {
	err := wait.ExponentialBackoffWithContext(ctx, wait.Backoff{Duration: 100 * time.Millisecond, Factor: 2, Steps: 6}, func(ctx context.Context) (bool, error) {
		return setStartupPreparation(ctx, box, cli, prepared)
	})
	if err != nil {
		return errors.Join(ErrStartupPublicationUncertain, fmt.Errorf("record Deferred preparation: %w", err))
	}
	return nil
}

func setStartupPreparation(ctx context.Context, box *agentsv1alpha1.Sandbox, cli client.Client, prepared bool) (bool, error) {
	key := client.ObjectKeyFromObject(box)
	podKey := startupPodKey(box)
	current := &agentsv1alpha1.Sandbox{}
	pod := &corev1.Pod{}
	if err := cli.Get(ctx, key, current); err != nil {
		return false, err
	}
	if err := cli.Get(ctx, podKey, pod); err != nil {
		return false, err
	}
	if current.UID == box.UID && !expectations.IsResourceVersionNewerOrEqual(box.ResourceVersion, current.ResourceVersion) {
		return false, nil // cache has not observed our previous write
	}
	owner := metav1.GetControllerOfNoCopy(pod)
	// box carries the status this reconcile derived; current is the persisted
	// object, whose observed generation may trail by one reconcile.
	if current.UID != box.UID || current.Generation != box.Generation || box.Status.ObservedGeneration != current.Generation ||
		current.Status.UpdateRevision != box.Status.UpdateRevision || pod.UID != box.Status.PodInfo.PodUID ||
		owner == nil || owner.UID != box.UID || !current.DeletionTimestamp.IsZero() || !pod.DeletionTimestamp.IsZero() ||
		pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != box.Status.UpdateRevision ||
		current.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] != box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] {
		return false, fmt.Errorf("Deferred preparation target or request changed")
	}
	request, err := GetInitRuntimeRequest(current)
	if err != nil {
		return false, err
	}
	// Delivery recorded on a previous Pod still needs a fenced replay here.
	if request == nil || (request.StartupDelivered && request.StartupPodUID == string(pod.UID)) {
		return false, fmt.Errorf("Deferred startup request is missing or already delivered")
	}
	if prepared {
		attempt := request.StartupAttempt
		if attempt == nil || attempt.PodUID != string(pod.UID) || attempt.Revision != box.Status.UpdateRevision {
			return false, fmt.Errorf("Deferred startup attempt changed")
		}
	} else if request.StartupAttempt != nil && request.StartupAttempt.PodUID != "" {
		return false, fmt.Errorf("Deferred preparation may already have run")
	}
	request.StartupAttempt = &config.StartupAttempt{PodUID: string(pod.UID), Revision: box.Status.UpdateRevision, Prepared: prepared}
	// #nosec G117 -- The runtime token remains in its existing replay annotation.
	raw, err := json.Marshal(request)
	if err != nil {
		return false, err
	}
	current = current.DeepCopy()
	before := current.DeepCopy()
	current.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = string(raw)
	if err := cli.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	box.ResourceVersion, box.Annotations = current.ResourceVersion, current.Annotations
	return true, nil
}

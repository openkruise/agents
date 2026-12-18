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

package policy

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/pausedretention"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

// ErrRuntimeTimeoutPolicyNotSet indicates that the runtime timeout policy annotation is absent.
var ErrRuntimeTimeoutPolicyNotSet = errors.New(v1alpha1.AnnotationRuntimeTimeoutPolicy + " is not set")

// ReadRuntimeTimeoutPolicy reads the stored runtime policy. It returns
// ErrRuntimeTimeoutPolicyNotSet when metadata is nil or the annotation is absent.
func ReadRuntimeTimeoutPolicy(metadata *metav1.ObjectMeta) (action string, runFor time.Duration, err error) {
	if metadata == nil {
		return "", 0, ErrRuntimeTimeoutPolicyNotSet
	}
	raw, present := metadata.Annotations[v1alpha1.AnnotationRuntimeTimeoutPolicy]
	if !present {
		return "", 0, ErrRuntimeTimeoutPolicyNotSet
	}
	if raw == v1alpha1.RuntimeTimeoutActionNone {
		return v1alpha1.RuntimeTimeoutActionNone, 0, nil
	}
	action, value, found := strings.Cut(raw, ":")
	if !found {
		return "", 0, fmt.Errorf("invalid %s format %q: expected none or <action>:<duration>", v1alpha1.AnnotationRuntimeTimeoutPolicy, raw)
	}
	if action != v1alpha1.RuntimeTimeoutActionPause && action != v1alpha1.RuntimeTimeoutActionKill {
		return "", 0, fmt.Errorf("unsupported %s action %q: expected kill or pause", v1alpha1.AnnotationRuntimeTimeoutPolicy, action)
	}
	runFor, err = time.ParseDuration(value)
	if err != nil {
		return "", 0, fmt.Errorf("invalid duration in %s: %w", v1alpha1.AnnotationRuntimeTimeoutPolicy, err)
	}
	if runFor <= 0 || runFor%time.Second != 0 {
		return "", 0, fmt.Errorf("invalid duration %q in %s: must be a positive whole number of seconds", value, v1alpha1.AnnotationRuntimeTimeoutPolicy)
	}
	return action, runFor, nil
}

func SetRetention(box *v1alpha1.Sandbox, duration time.Duration) {
	if box.Annotations == nil {
		box.Annotations = make(map[string]string)
	}
	value := timeout.ReservePausedSandboxDurationForeverValue
	if duration > 0 {
		value = duration.String()
	}
	box.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration] = value
}

// ApplyPauseIntent clears the running deadlines and the previous pause's
// renewal for a delivery with a valid runtime policy. Legacy timers are left
// to the caller's pause path.
func ApplyPauseIntent(box *v1alpha1.Sandbox) bool {
	action, _, err := ReadRuntimeTimeoutPolicy(&box.ObjectMeta)
	if err != nil {
		return false
	}
	box.Spec.PauseTime = nil
	// Only a kill policy owns shutdownTime as its running timer.
	if action == v1alpha1.RuntimeTimeoutActionKill {
		box.Spec.ShutdownTime = nil
	}
	delete(box.Annotations, v1alpha1.AnnotationPauseExpiresAt)
	if _, configured := box.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration]; !configured && action != v1alpha1.RuntimeTimeoutActionNone {
		SetRetention(box, 0)
	}
	return true
}

func ReadRetention(box *v1alpha1.Sandbox) (duration time.Duration, explicit bool, err error) {
	if box == nil {
		return 0, false, nil
	}
	raw, found := box.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration]
	if !found {
		return 0, false, nil
	}
	d, err := pausedretention.ParseReservePausedSandboxDuration(raw)
	return d, err == nil && raw != timeout.ReservePausedSandboxDurationForeverValue, err
}

// CompletedPause returns the persisted condition for a completed pause.
func CompletedPause(box *v1alpha1.Sandbox) *metav1.Condition {
	if !box.Spec.Paused || box.Status.Phase != v1alpha1.SandboxPaused {
		return nil
	}
	c := meta.FindStatusCondition(box.Status.Conditions, string(v1alpha1.SandboxConditionPaused))
	if c == nil || c.Status != metav1.ConditionTrue {
		return nil
	}
	return c
}

// PauseDeadline returns when a completed pause stops being kept; an incomplete
// pause returns the zero time. Corrupt managed data returns an error in any
// state, so mutations never read it as legacy timers.
func PauseDeadline(box *v1alpha1.Sandbox) (time.Time, error) {
	completed := CompletedPause(box)
	action, _, err := ReadRuntimeTimeoutPolicy(&box.ObjectMeta)
	if errors.Is(err, ErrRuntimeTimeoutPolicyNotSet) {
		if completed != nil && box.Spec.ShutdownTime != nil {
			return box.Spec.ShutdownTime.Time, nil
		}
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	duration, _, err := ReadRetention(box)
	if err != nil {
		return time.Time{}, err
	}
	var expiresAt time.Time
	if value, ok := box.Annotations[v1alpha1.AnnotationPauseExpiresAt]; ok {
		expiresAt, err = time.Parse(time.RFC3339Nano, value)
		if err != nil || expiresAt.IsZero() {
			return time.Time{}, fmt.Errorf("invalid %s: %q", v1alpha1.AnnotationPauseExpiresAt, value)
		}
	}
	if completed == nil || action == v1alpha1.RuntimeTimeoutActionNone || v1alpha1.IsUpgradeResumeTriggered(box.Annotations) {
		return time.Time{}, nil
	}
	if completed.LastTransitionTime.IsZero() {
		return time.Time{}, fmt.Errorf("completed pause has no transition time")
	}
	if duration == 0 {
		return time.Time{}, fmt.Errorf("completed pause lacks %s", v1alpha1.AnnotationReservePausedSandboxDuration)
	}
	if !expiresAt.IsZero() {
		return expiresAt, nil
	}
	return completed.LastTransitionTime.Add(duration), nil
}

// DeletionDeadline returns the earliest effective deletion deadline.
func DeletionDeadline(box *v1alpha1.Sandbox) (time.Time, string, error) {
	if box.DeletionTimestamp != nil {
		return time.Time{}, "", nil
	}
	var deadline time.Time
	reason := ""
	if box.Spec.ShutdownTime != nil {
		deadline, reason = box.Spec.ShutdownTime.Time, sandboxstate.ReasonShutdownTimeReached
	}
	switch box.Status.Phase {
	case v1alpha1.SandboxSucceeded, v1alpha1.SandboxFailed, v1alpha1.SandboxTerminating:
		return deadline, reason, nil
	}
	paused, err := PauseDeadline(box)
	if !paused.IsZero() && (deadline.IsZero() || paused.Before(deadline)) {
		return paused, sandboxstate.ReasonPausedRetentionExpired, err
	}
	return deadline, reason, err
}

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

package utils

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/sandboxstate"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

func TruncateConditionMessage(msg string) string {
	if len(msg) <= MaxConditionMessageLen {
		return msg
	}
	return msg[:MaxConditionMessageLen] + "..."
}

func SetSandboxCondition(status *agentsv1alpha1.SandboxStatus, condition metav1.Condition) {
	currentCond := GetSandboxCondition(status, condition.Type)
	if currentCond != nil && currentCond.Status == condition.Status && currentCond.Reason == condition.Reason &&
		currentCond.Message == condition.Message {
		return
	} else if currentCond == nil {
		status.Conditions = append(status.Conditions, condition)
		return
	}
	if currentCond.Status != condition.Status || currentCond.LastTransitionTime.IsZero() {
		currentCond.LastTransitionTime = condition.LastTransitionTime
	}
	currentCond.Status = condition.Status
	currentCond.Reason = condition.Reason
	currentCond.Message = condition.Message
}

func GetSandboxCondition(status *agentsv1alpha1.SandboxStatus, condType string) *metav1.Condition {
	for i := range status.Conditions {
		c := &status.Conditions[i]
		if c.Type == condType {
			return c
		}
	}
	return nil
}

// IsClaimedDeferredSandbox reports whether the Sandbox snapshot is a claimed
// Deferred instance. Readiness and startup delivery are separate checks.
func IsClaimedDeferredSandbox(box *agentsv1alpha1.Sandbox) bool {
	return box != nil && box.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred &&
		box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] == agentsv1alpha1.True
}

// IsSandboxStartupFailureReason reports whether a Sandbox Ready condition
// reason represents a startup failure, definitive or potentially transient.
// The SandboxSet startup budget counts these against its availability
// calculation.
func IsSandboxStartupFailureReason(reason string) bool {
	return IsSandboxDefinitiveStartupFailureReason(reason) ||
		reason == agentsv1alpha1.SandboxReadyReasonUnschedulable
}

// IsSandboxDefinitiveStartupFailureReason reports whether a Sandbox Ready
// condition reason represents a startup failure the sandbox cannot recover
// from in place. An Unschedulable reason is excluded: the scheduler keeps
// retrying the same pod, so it can clear on its own (e.g. once an unbound PVC
// binds) and waits should observe recovery instead of aborting.
func IsSandboxDefinitiveStartupFailureReason(reason string) bool {
	switch reason {
	case agentsv1alpha1.SandboxReadyReasonStartContainerFailed,
		agentsv1alpha1.SandboxReadyReasonPodCreateFailed:
		return true
	default:
		return false
	}
}

func GetPodCondition(status *corev1.PodStatus, condType corev1.PodConditionType) *corev1.PodCondition {
	for i := range status.Conditions {
		c := &status.Conditions[i]
		if c.Type == condType {
			return c
		}
	}
	return nil
}

func RemoveSandboxCondition(status *agentsv1alpha1.SandboxStatus, condType string) {
	status.Conditions = filterOutCondition(status.Conditions, condType)
}

// filterOutCondition returns a new slice of rollout conditions without conditions with the provided type.
func filterOutCondition(conditions []metav1.Condition, condType string) []metav1.Condition {
	var newConditions []metav1.Condition
	for _, c := range conditions {
		if c.Type == condType {
			continue
		}
		newConditions = append(newConditions, c)
	}
	return newConditions
}
func DumpJson(o interface{}) string {
	by, _ := json.Marshal(o)
	return string(by)
}

func HashData(by []byte) string {
	shaSum := sha256.Sum256(by)
	hexStr := fmt.Sprintf("%x", shaSum)
	if len(hexStr) > 9 {
		hexStr = hexStr[:9]
	}
	return rand.SafeEncodeString(hexStr)
}

// RandStringN returns a random string of n lower-case alphanumeric characters.
// It is intended for generating short, non-deterministic suffixes (e.g. resource
// name suffixes) where uniqueness across reconcile cycles is required and the
// caller does not need the value to be reproducible from any input.
// If n <= 0, an empty string is returned.
func RandStringN(n int) string {
	if n <= 0 {
		return ""
	}
	return rand.String(n)
}

func EncodeBase64Proto[T proto.Message](data T) (string, error) {
	marshal, err := proto.Marshal(data)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(marshal), nil
}

func DecodeBase64Proto[T proto.Message](raw string, into T) error {
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return err
	}
	return proto.Unmarshal(decoded, into)
}

func GetFirstNonLoopbackIP() string {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, addr := range addresses {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}
	return ""
}
func IsLoopbackIP(ip string) bool {
	ipNet := net.ParseIP(ip)
	if ipNet == nil {
		return false
	}
	return ipNet.IsLoopback()
}

func GetTemplateFromSandbox(sbx metav1.Object) string {
	tmpl := sbx.GetLabels()[agentsv1alpha1.LabelSandboxTemplate]
	if tmpl == "" {
		tmpl = sbx.GetLabels()[agentsv1alpha1.LabelSandboxPool]
	}
	return tmpl
}

// GenerateSandboxName generates a K8s generateName prefix for sandbox objects.
// When SandboxMultiClusterNaming feature gate is enabled and CLUSTER_ID env is set,
// the cluster ID hash is embedded in the prefix to prevent cross-cluster naming conflicts.
// The returned prefix always ends with "-" and is truncated to 58 characters max.
func GenerateSandboxName(baseName string) string {
	generateName := fmt.Sprintf("%s-", baseName)
	if utilfeature.DefaultFeatureGate.Enabled(features.SandboxMultiClusterNaming) {
		if clusterHash := GetClusterIDHash(); clusterHash != "" {
			generateName = fmt.Sprintf("%s-%s-", baseName, clusterHash)
		}
	}
	// K8s generateName prefix must not exceed 58 characters
	if len(generateName) > 58 {
		generateName = generateName[:58]
	}
	return generateName
}

// FindContainer returns the pointer to the first container whose name matches.
func FindContainer(name string, containers []corev1.Container) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

func LockSandbox(sbx client.Object, lock string, owner string) {
	annotations := sbx.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string, 2)
	}
	annotations[agentsv1alpha1.AnnotationLock] = lock
	annotations[agentsv1alpha1.AnnotationOwner] = owner
	sbx.SetAnnotations(annotations)
}

func NewLockString() string {
	return uuid.NewString()
}

// nowFunc is the package-level clock used by sandbox state evaluation. It is
// declared as a variable so that tests can substitute a fake clock via
// SetNowFuncForTesting without depending on real wall-clock time.
var nowFunc = time.Now

// SetNowFuncForTesting replaces the package-level clock used by GetSandboxState
// (and other helpers that consult nowFunc) for the duration of a test. It
// returns a restore function that callers should defer to revert the change.
//
// Intended for tests only; production code must not call this.
func SetNowFuncForTesting(fn func() time.Time) func() {
	prev := nowFunc
	nowFunc = fn
	return func() { nowFunc = prev }
}

// GetSandboxState returns these reasons to identify the branch that produced
// each state. Callers outside this package treat the reason as opaque text.
const (
	sandboxStateReasonResourceDeleted     = "ResourceDeleted"
	sandboxStateReasonShutdownTimeReached = "ShutdownTimeReached"
	sandboxStateReasonResourcePending     = "ResourcePending"
	sandboxStateReasonResourceSucceeded   = "ResourceSucceeded"
	sandboxStateReasonResourceFailed      = "ResourceFailed"
	sandboxStateReasonResourceTerminating = "ResourceTerminating"
	sandboxStateReasonSbsReady            = "ResourceControlledBySbsAndReady"
	sandboxStateReasonSbsNotReady         = "ResourceControlledBySbsButNotReady"
	sandboxStateReasonClaimedAndPaused    = "RunningResourceClaimedAndPaused"
	sandboxStateReasonClaimedAndReady     = "RunningResourceClaimedAndReady"
	sandboxStateReasonClaimedButNotReady  = "RunningResourceClaimedButNotReady"
	sandboxStateReasonNotRunningClaimed   = "NotRunningResourceClaimed"
)

// GetSandboxState maps one Sandbox observation to the neutral lifecycle state
// and the backend diagnostic reason that produced it. The mapping from CR
// phases, conditions and reasons to the neutral vocabulary stays here; callers
// classify on the state only.
// NOTE: the reason is unique and hard-coded, so we can easily search the conditions of some reason when debugging.
func GetSandboxState(sbx *agentsv1alpha1.Sandbox) (state string, reason string) {
	if sbx.DeletionTimestamp != nil {
		return sandboxstate.Dead, sandboxStateReasonResourceDeleted
	}
	if sbx.Spec.ShutdownTime != nil && nowFunc().After(sbx.Spec.ShutdownTime.Time) {
		return sandboxstate.Expired, sandboxStateReasonShutdownTimeReached
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxPending {
		return sandboxstate.Creating, sandboxStateReasonResourcePending
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxSucceeded {
		return sandboxstate.Dead, sandboxStateReasonResourceSucceeded
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxFailed {
		return sandboxstate.Dead, sandboxStateReasonResourceFailed
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxTerminating {
		return sandboxstate.Dead, sandboxStateReasonResourceTerminating
	}

	sandboxReady := IsSandboxReady(sbx)
	if IsControlledBySandboxSet(sbx) {
		if sandboxReady {
			return sandboxstate.Available, sandboxStateReasonSbsReady
		}
		return sandboxstate.Creating, sandboxStateReasonSbsNotReady
	}
	if sbx.Status.Phase != agentsv1alpha1.SandboxRunning {
		// Paused and Resuming phases are both treated as paused state
		return sandboxstate.Paused, sandboxStateReasonNotRunningClaimed
	}
	if sbx.Spec.Paused {
		return sandboxstate.Paused, sandboxStateReasonClaimedAndPaused
	}
	if sandboxReady {
		return sandboxstate.Running, sandboxStateReasonClaimedAndReady
	}
	return sandboxstate.Provisioning, sandboxStateReasonClaimedButNotReady
}

func IsControlledBySandboxSet(sbx *agentsv1alpha1.Sandbox) bool {
	controller := metav1.GetControllerOfNoCopy(sbx)
	if controller == nil {
		return false
	}
	return controller.Kind == agentsv1alpha1.SandboxSetControllerKind.Kind &&
		// ** REMEMBER TO MODIFY THIS WHEN A NEW API VERSION(LIKE v1beta1) IS ADDED **
		controller.APIVersion == agentsv1alpha1.SandboxSetControllerKind.GroupVersion().String()
}

// GetAccessToken resolves the agent-runtime access token from object annotations, falling back
// to the legacy envd annotation key for backwards compatibility. Accepts metav1.Object so that
// it works for both Sandbox and SandboxClaim objects.
func GetAccessToken(obj metav1.Object) string {
	if obj == nil {
		return ""
	}
	annotations := obj.GetAnnotations()
	if t := annotations[agentsv1alpha1.AnnotationRuntimeAccessToken]; t != "" {
		return t
	}
	return annotations[agentsv1alpha1.AnnotationEnvdAccessToken] // legacy
}

func IsSandboxReady(sbx *agentsv1alpha1.Sandbox) bool {
	readyCond := GetSandboxCondition(&sbx.Status, string(agentsv1alpha1.SandboxConditionReady))
	return readyCond != nil && readyCond.Status == metav1.ConditionTrue
}

func IsReservedFailedSandbox(labels map[string]string) bool {
	return labels[agentsv1alpha1.LabelSandboxReservedFailed] == agentsv1alpha1.True
}

// IsLiveForQuota reports whether sbx should still occupy API-key quota.
// A sandbox occupies quota until deletion is requested or it is Terminating;
// Failed and Succeeded sandboxes still count until they are deleted.
func IsLiveForQuota(sbx *agentsv1alpha1.Sandbox) bool {
	if sbx == nil {
		return false
	}
	return sbx.GetDeletionTimestamp() == nil && sbx.Status.Phase != agentsv1alpha1.SandboxTerminating
}

// pauseResumeConflict reports lifecycle conditions that rule out either transition.
func pauseResumeConflict(sbx *agentsv1alpha1.Sandbox) string {
	if sbx.DeletionTimestamp != nil {
		return "SandboxIsTerminating"
	}
	if sbx.Spec.ShutdownTime != nil && nowFunc().After(sbx.Spec.ShutdownTime.Time) {
		return sandboxStateReasonShutdownTimeReached
	}
	return ""
}

// IsSandboxPausable returns true when the pausing operation will not cause any conflict.
func IsSandboxPausable(sbx *agentsv1alpha1.Sandbox) (bool, string) {
	if reason := pauseResumeConflict(sbx); reason != "" {
		return false, reason
	}
	if IsControlledBySandboxSet(sbx) {
		state, _ := GetSandboxState(sbx)
		switch state {
		case sandboxstate.Available, sandboxstate.Creating:
			return false, "SandboxStateNotAllowed"
		}
	}
	switch sbx.Status.Phase {
	case agentsv1alpha1.SandboxPaused:
		return true, "SandboxIsPaused"
	case agentsv1alpha1.SandboxRunning:
		if IsSandboxReady(sbx) {
			return true, "SandboxIsRunningAndReady"
		}
		// Running-but-not-ready claimed sandboxes are reported as provisioning by
		// GetSandboxState; pause only accepts a ready instance.
		return false, "SandboxIsRunningButNotReady"
	default:
		return false, "SandboxPhaseNotAllowed"
	}
}

// IsSandboxResumable returns true when the resuming operation will not cause any conflict.
func IsSandboxResumable(sbx *agentsv1alpha1.Sandbox) (bool, string) {
	if reason := pauseResumeConflict(sbx); reason != "" {
		return false, reason
	}

	switch sbx.Status.Phase {
	case agentsv1alpha1.SandboxRunning:
		if sbx.Spec.Paused {
			return false, "SandboxIsPausing"
		}
		return true, "SandboxIsRunning"
	case agentsv1alpha1.SandboxResuming:
		return true, "SandboxIsResuming"
	default:
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxPaused {
		pauseCond := GetSandboxCondition(&sbx.Status, string(agentsv1alpha1.SandboxConditionPaused))
		paused := pauseCond != nil && pauseCond.Status == metav1.ConditionTrue
		if paused {
			return true, "SandboxIsPaused"
		}
		return false, "SandboxIsPausing"
	}
	return false, "SandboxPhaseNotAllowed"
}

// WakeOnIngressTrafficEnabled reports whether the sandbox opted into
// wake-on-traffic via its spec.
func WakeOnIngressTrafficEnabled(sbx *agentsv1alpha1.Sandbox) bool {
	return sbx != nil && sbx.Spec.AutoPausePolicy != nil &&
		sbx.Spec.AutoPausePolicy.Resume != nil &&
		sbx.Spec.AutoPausePolicy.Resume.OnIngressTraffic != nil
}

// WakeOnIngressTrafficPauseTimeout returns the auto-pause timeout to re-arm
// after a traffic wake, or 0 when the rule does not set a positive value.
func WakeOnIngressTrafficPauseTimeout(sbx *agentsv1alpha1.Sandbox) time.Duration {
	if sbx == nil || sbx.Spec.AutoPausePolicy == nil || sbx.Spec.AutoPausePolicy.Resume == nil {
		return 0
	}
	rule := sbx.Spec.AutoPausePolicy.Resume.OnIngressTraffic
	if rule == nil || rule.PauseTimeout == nil || rule.PauseTimeout.Duration <= 0 {
		return 0
	}
	return rule.PauseTimeout.Duration
}

// WakeOnIngressTrafficRequestMatches reports whether a request satisfies the
// request matches of the sandbox's wake-on-ingress-traffic rule: any entry
// must match, and an entry matches when all of its header conditions do.
// headerValues returns every value of the named (lower-cased) request header.
// A sandbox without the rule or without matches accepts every request;
// enablement is checked separately by WakeOnIngressTrafficEnabled.
func WakeOnIngressTrafficRequestMatches(sbx *agentsv1alpha1.Sandbox, headerValues func(name string) []string) bool {
	if sbx == nil || sbx.Spec.AutoPausePolicy == nil || sbx.Spec.AutoPausePolicy.Resume == nil {
		return true
	}
	rule := sbx.Spec.AutoPausePolicy.Resume.OnIngressTraffic
	if rule == nil || len(rule.RequestMatches) == 0 {
		return true
	}
	return slices.ContainsFunc(rule.RequestMatches, func(match agentsv1alpha1.IngressTrafficRequestMatch) bool {
		return requestHeadersMatch(match.Headers, headerValues)
	})
}

// requestHeadersMatch reports whether every header condition matches. An
// entry without conditions is rejected by validation and never matches here,
// so it cannot open wake to every request.
func requestHeadersMatch(headers []agentsv1alpha1.IngressTrafficHeaderMatch, headerValues func(name string) []string) bool {
	if len(headers) == 0 {
		return false
	}
	for _, header := range headers {
		// Empty Values is invalid and must not allow wake through NotIn inversion.
		if len(header.Values) == 0 {
			return false
		}
		matched := headerValueAccepted(headerValues(strings.ToLower(header.Name)), header.Values)
		switch header.Operator {
		case "", agentsv1alpha1.IngressTrafficHeaderMatchIn:
			if !matched {
				return false
			}
		case agentsv1alpha1.IngressTrafficHeaderMatchNotIn:
			if matched {
				return false
			}
		default:
			// Unknown operators do not match, rather than being interpreted as In.
			return false
		}
	}
	return true
}

func headerValueAccepted(got, accepted []string) bool {
	for _, value := range got {
		if slices.Contains(accepted, value) {
			return true
		}
	}
	return false
}

func GetTemplateSpec(ctx context.Context, cli client.Client, namespace string, embedded *agentsv1alpha1.SandboxSetSpec) (*corev1.PodTemplateSpec, error) {
	if embedded == nil {
		return nil, nil
	}
	if embedded.Template != nil {
		return embedded.Template, nil
	}
	if embedded.TemplateRef != nil {
		refTemplate := &agentsv1alpha1.SandboxTemplate{}
		err := cli.Get(ctx, client.ObjectKey{Namespace: namespace, Name: embedded.TemplateRef.Name}, refTemplate)
		if err != nil {
			return nil, err
		}
		return refTemplate.Spec.Template, nil
	}
	return nil, nil
}

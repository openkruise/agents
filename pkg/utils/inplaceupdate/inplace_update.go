/*
Copyright 2025 The Kruise Authors.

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

package inplaceupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

// ResizeNotSupportedError indicates that in-place pod resource resize is not
// possible on the current cluster. This is returned when the pods/resize
// subresource (K8s 1.33+) is absent and the API server permanently rejects the
// direct spec patch fallback (K8s 1.27-1.32) as invalid, forbidden, a bad
// request, or an unsupported method, which typically means the
// InPlacePodVerticalScaling feature gate is not enabled. Transient failures
// such as throttling, server errors, or timeouts are returned unwrapped so the
// caller retries them.
type ResizeNotSupportedError struct {
	Err error
}

func (e *ResizeNotSupportedError) Error() string {
	return fmt.Sprintf("in-place pod resize not supported: %v", e.Err)
}

func (e *ResizeNotSupportedError) Unwrap() error {
	return e.Err
}

// ResizeInfeasibleError indicates the API server synchronously rejected the
// resize request itself as infeasible: on K8s >= 1.36 the PodResizeValidator
// admission plugin rejects a pods/resize patch whose requests exceed the
// node's allocatable (or whose node cannot resize at all) with a Forbidden
// error, before the kubelet is ever involved. The resize can never be applied
// and must not be retried; callers should treat it as terminal. It blocks the
// whole in-place update: no image/metadata patch is applied.
type ResizeInfeasibleError struct {
	Err error
}

func (e *ResizeInfeasibleError) Error() string {
	return fmt.Sprintf("in-place pod resize infeasible: %v", e.Err)
}

func (e *ResizeInfeasibleError) Unwrap() error {
	return e.Err
}

// ErrorClass determines whether an in-place update error is retryable or terminal for the current round.
// Callers map terminal classes to their own conditions and readiness; messages and causes retain failure details.
type ErrorClass int

const (
	// InplaceUpdateRetryable leaves the update in progress so a later reconcile can retry.
	// This includes conflicts, throttling, timeouts, cancellation, network errors,
	// transient server errors, Forbidden from pods/resize without a recognized
	// infeasibility cause, and unknown errors without an explicit terminal classification.
	// Normal observation waits return no error and do not require an ErrorClass.
	InplaceUpdateRetryable ErrorClass = iota

	// InplaceUpdateRejected ends the current update round in these cases:
	//   - The Pod has no template-hash label.
	//   - The Pod's in-place update state annotation cannot be parsed, either
	//     before an update or from the Pod returned after a successful write.
	//   - The Sandbox's recorded immutable template hash differs from the current
	//     template; only container images, resources, and template metadata may change.
	//   - A resource resize would change the Pod's QoS class.
	//   - A write returns Forbidden, Unauthorized, Invalid, BadRequest, or
	//     MethodNotSupported, unless it is explicitly classified otherwise.
	//   - The pods/resize admission rejects the request as ResizeInfeasibleError:
	//     Forbidden with a NodeCapacity or UnsupportedPlatform status cause.
	//   - While resource realization is incomplete, kubelet reports
	//     PodResizePending=True with Infeasible or Deferred, or
	//     PodResizeInProgress=True with Error.
	//   - On older clusters, incomplete resource realization is accompanied by
	//     status.resize=Infeasible or Deferred.
	// Deferred may recover at the Kubernetes level, but the current engine policy
	// ends this round instead of waiting for recovery. Specific reasons remain in
	// the error message and cause; they do not require separate ErrorClass values.
	InplaceUpdateRejected

	// InplaceUpdateUnsupportedResize ends the current round for ResizeNotSupportedError
	// from direct Pod resource patching. The two paths that produce it are:
	//   - The first pods/resize attempt returns NotFound, then the direct resource
	//     patch fallback is rejected.
	//   - An earlier NotFound has enabled cached direct-patch mode, so a later
	//     resize skips pods/resize and its direct resource patch is rejected.
	// In both cases, the direct patch must return Invalid, Forbidden, BadRequest,
	// or MethodNotSupported. Conflicts, throttling, server errors, and timeouts
	// are not wrapped as ResizeNotSupportedError and remain retryable.
	// NotFound alone does not establish failure: a successful fallback continues
	// the update. Resize admission and kubelet feasibility failures belong to
	// InplaceUpdateRejected, not this class.
	InplaceUpdateUnsupportedResize
)

// Error carries the classification, message, and underlying cause of an in-place update failure.
// The underlying cause is accessible through Unwrap, errors.Is, and errors.As.
type Error struct {
	Class ErrorClass
	Cause error
	msg   string
}

func (e *Error) Error() string {
	switch {
	case e.msg != "" && e.Cause != nil:
		return e.msg + ": " + e.Cause.Error()
	case e.msg != "":
		return e.msg
	case e.Cause != nil:
		return e.Cause.Error()
	}
	return "in-place update failed"
}

func (e *Error) Unwrap() error { return e.Cause }

// NewError creates a classified error; cause is nil when there is no underlying cause.
// An empty msg preserves the underlying cause's original message.
func NewError(class ErrorClass, msg string, cause error) *Error {
	return &Error{Class: class, msg: msg, Cause: cause}
}

// ClassifyError preserves an explicit classification or classifies the underlying error.
// Resize support failures are distinct from other rejections, even when they wrap the same API status.
// Conflicts, throttling, timeouts, network errors, and unknown errors remain retryable.
// A nil error defaults to Retryable; callers must check for an error before applying failure policy.
func ClassifyError(err error) ErrorClass {
	var ie *Error
	if errors.As(err, &ie) {
		return ie.Class
	}
	var unsupportedResize *ResizeNotSupportedError
	if errors.As(err, &unsupportedResize) {
		return InplaceUpdateUnsupportedResize
	}
	var infeasibleResize *ResizeInfeasibleError
	if errors.As(err, &infeasibleResize) ||
		apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) ||
		apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsMethodNotSupported(err) {
		return InplaceUpdateRejected
	}
	return InplaceUpdateRetryable
}

const (
	// PodAnnotationInPlaceUpdateStateKey records the state of inplace-update.
	// The value of annotation is InPlaceUpdateState.
	PodAnnotationInPlaceUpdateStateKey string = "agents.kruise.io/inplace-update-state"
)

// InPlaceUpdateState records latest inplace-update state, including old statuses of containers.
type InPlaceUpdateState struct {
	// Revision is the updated revision hash.
	Revision string `json:"revision"`

	// UpdateTimestamp is the start time when the in-place update happens.
	UpdateTimestamp metav1.Time `json:"updateTimestamp"`

	// LastContainerStatuses records the before-in-place-update container statuses. It is a map from ContainerName
	// to InPlaceUpdateContainerStatus
	LastContainerStatuses map[string]InPlaceUpdateContainerStatus `json:"lastContainerStatuses"`

	// UpdateImages indicates there are images that should be in-place update.
	UpdateImages bool `json:"updateImages,omitempty"`

	// ImageSuperseded indicates that an image update was replaced on this Pod
	// while its target was not reported as running. The kubelet may still report
	// that image later, so a changed ImageID no longer proves that a target image
	// is running.
	ImageSuperseded bool `json:"imageSuperseded,omitempty"`

	// UpdateResources indicates there are resources that should be in-place update.
	UpdateResources bool `json:"updateResources,omitempty"`
}

// InPlaceUpdateContainerStatus records the statuses of the container that are mainly used
// to determine whether the InPlaceUpdate is completed.
type InPlaceUpdateContainerStatus struct {
	// ContainerID, Image and ImageID are the ones reported before the update.
	ContainerID string `json:"containerID,omitempty"`
	Image       string `json:"image,omitempty"`
	ImageID     string `json:"imageID,omitempty"`
	TargetImage string `json:"targetImage,omitempty"`
}

func GetPodInPlaceUpdateState(pod *corev1.Pod) (*InPlaceUpdateState, error) {
	logger := logf.FromContext(context.TODO()).WithValues("pod", klog.KObj(pod))

	if stateStr, ok := pod.Annotations[PodAnnotationInPlaceUpdateStateKey]; ok && stateStr != "" {
		state := &InPlaceUpdateState{}
		if err := json.Unmarshal([]byte(stateStr), state); err != nil {
			logger.Error(err, "Unmarshal pod annotation failed", "annotation", PodAnnotationInPlaceUpdateStateKey)
			return nil, err
		}
		return state, nil
	}
	return nil, nil
}

type InPlaceUpdateOptions struct {
	Box      *agentsv1alpha1.Sandbox
	Revision string
	Pod      *corev1.Pod
	// for future extensions of pod update behavior
	ExtensionAnnotations map[string]string
	// ResourceUpdateRequired means resource realization still needs to be observed; it does not
	// mean this call must write resources again.
	ResourceUpdateRequired bool
}

type GeneratePatchBodyFunc func(opts InPlaceUpdateOptions) (string, error)

type InPlaceUpdateControl struct {
	client.Client
	generatePatchBodyFunc GeneratePatchBodyFunc
	// useDirectResourcePatch is set to true after the first 404 from the pods/resize
	// subresource, indicating the cluster is K8s < 1.33 and all subsequent
	// resource resize calls should go directly through the spec patch path.
	useDirectResourcePatch atomic.Bool
}

func NewInPlaceUpdateControl(c client.Client, patchFunc GeneratePatchBodyFunc) *InPlaceUpdateControl {
	control := &InPlaceUpdateControl{
		Client:                c,
		generatePatchBodyFunc: patchFunc,
	}
	return control
}

func (c *InPlaceUpdateControl) generatePatchBody(opts InPlaceUpdateOptions) (string, error) {
	if c.generatePatchBodyFunc == nil {
		return DefaultGeneratePatchBodyFunc(opts)
	}
	return c.generatePatchBodyFunc(opts)
}

func (c *InPlaceUpdateControl) buildResizeContainers(opts InPlaceUpdateOptions) []corev1.Container {
	return DefaultBuildResizeContainers(opts)
}

func DefaultGeneratePatchBodyFunc(opts InPlaceUpdateOptions) (string, error) {
	box, pod, revision, extensionAnnotations := opts.Box, opts.Pod, opts.Revision, opts.ExtensionAnnotations
	state := &InPlaceUpdateState{
		Revision:              revision,
		UpdateTimestamp:       metav1.Now(),
		LastContainerStatuses: map[string]InPlaceUpdateContainerStatus{},
		UpdateResources:       opts.ResourceUpdateRequired,
	}
	labelsPatch := map[string]string{}
	if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != revision {
		labelsPatch[agentsv1alpha1.PodLabelTemplateHash] = revision
	}
	// container.name -> container
	originContainers := map[string]corev1.Container{}
	for i := range box.Spec.Template.Spec.Containers {
		obj := box.Spec.Template.Spec.Containers[i]
		originContainers[obj.Name] = obj
	}
	// Container status records new image baselines and preserves unfinished observations of earlier image updates.
	originStatus := map[string]corev1.ContainerStatus{}
	for _, status := range pod.Status.ContainerStatuses {
		originStatus[status.Name] = status
	}

	if box.Spec.Template != nil {
		for k, v := range box.Spec.Template.Labels {
			// Pod identity is stamped by the controller at Pod creation, not
			// carried by the template. A template value may be stale or empty
			// (older servers persisted an unresolved sandbox name on clone), and
			// patching it would repoint the Pod's identity away from its Sandbox.
			if agentsv1alpha1.IsPodIdentityLabel(k) {
				continue
			}
			if current, exists := pod.Labels[k]; !exists || current != v {
				labelsPatch[k] = v
			}
		}
	}

	patchSpec := corev1.PodSpec{}
	for i := range pod.Spec.Containers {
		container := pod.Spec.Containers[i]
		origin, ok := originContainers[container.Name]
		if !ok {
			continue
		}
		if origin.Image == container.Image {
			continue
		}
		patchContainer := corev1.Container{Name: container.Name}
		patchContainer.Image = origin.Image
		patchSpec.Containers = append(patchSpec.Containers, patchContainer)
		state.UpdateImages = true
		state.LastContainerStatuses[container.Name] = InPlaceUpdateContainerStatus{
			ContainerID: originStatus[container.Name].ContainerID,
			Image:       originStatus[container.Name].Image,
			ImageID:     originStatus[container.Name].ImageID,
			TargetImage: origin.Image,
		}
	}
	annotationsPatch := map[string]string{}
	if state.UpdateImages || state.UpdateResources {
		previous, err := GetPodInPlaceUpdateState(pod)
		if err != nil {
			return "", err
		}
		retainPendingUpdateObservations(state, previous, pod, originStatus)
		annotationsPatch[PodAnnotationInPlaceUpdateStateKey] = utils.DumpJson(state)
	}
	for k, v := range extensionAnnotations {
		annotationsPatch[k] = v
	}

	// Propagate template annotations to the pod, mirroring the label
	// propagation above. Only annotations whose values differ from the pod's
	// current ones are patched. This is an additive strategic merge that never
	// removes system-injected annotations (e.g., CNI status, in-place state).
	if box.Spec.Template != nil {
		for k, v := range box.Spec.Template.Annotations {
			if current, exists := pod.Annotations[k]; !exists || current != v {
				annotationsPatch[k] = v
			}
		}
	}

	if len(labelsPatch) == 0 && len(annotationsPatch) == 0 && len(patchSpec.Containers) == 0 {
		return "", nil
	}
	metadataPatch := map[string]any{}
	if len(labelsPatch) > 0 {
		metadataPatch["labels"] = labelsPatch
	}
	if len(annotationsPatch) > 0 {
		metadataPatch["annotations"] = annotationsPatch
	}
	patch := map[string]any{
		"metadata": metadataPatch,
	}
	if len(patchSpec.Containers) > 0 {
		patch["spec"] = map[string]any{
			"containers": patchSpec.Containers,
		}
	}
	return utils.DumpJson(patch), nil
}

// A new target replaces only observations rewritten in this round; retain other unapplied changes in the new state.
func retainPendingUpdateObservations(state, previous *InPlaceUpdateState, pod *corev1.Pod, originStatus map[string]corev1.ContainerStatus) {
	if previous == nil {
		return
	}
	if previous.UpdateResources && !isPodResourceResizeCompleted(pod) {
		state.UpdateResources = true
	}
	state.ImageSuperseded = previous.ImageSuperseded
	if previous.UpdateImages {
		for name, before := range previous.LastContainerStatuses {
			// Records with a target but no previous image predate ImageSuperseded,
			// so they may have superseded an unfinished update.
			if before.TargetImage != "" && before.Image == "" {
				state.ImageSuperseded = true
			}
			current, found := originStatus[name]
			if found && isContainerImageUpdateCompleted(current, before, previous.ImageSuperseded) {
				continue
			}
			if _, replaced := state.LastContainerStatuses[name]; replaced {
				state.ImageSuperseded = true
				continue
			}
			state.LastContainerStatuses[name] = before
			state.UpdateImages = true
		}
	}
}

// buildContainerResourcesMap builds a map from template containers.
func buildContainerResourcesMap(containers []corev1.Container) map[string]corev1.Container {
	result := make(map[string]corev1.Container, len(containers))
	for _, c := range containers {
		result[c.Name] = c
	}
	return result
}

// DefaultBuildResizeContainers generates the desired container resource changes for resize.
// It compares the current pod's container resources with the sandbox's container resources,
// and returns containers containing only the fields required by the resize patch:
//   - containers[].name, containers[].resources
//
// Only regular containers are processed; init containers are not resized.
// Returns nil if no resource changes are detected.
func DefaultBuildResizeContainers(opts InPlaceUpdateOptions) []corev1.Container {
	box, pod := opts.Box, opts.Pod
	if box.Spec.Template == nil {
		return nil
	}

	originContainers := buildContainerResourcesMap(box.Spec.Template.Spec.Containers)
	resizeContainers := make([]corev1.Container, 0, len(pod.Spec.Containers))
	changed := false
	for i := range pod.Spec.Containers {
		container := &pod.Spec.Containers[i]
		origin, ok := originContainers[container.Name]
		if !ok {
			continue
		}
		if IsResourceSatisfied(origin.Resources, container.Resources) {
			continue
		}
		resizeContainers = append(resizeContainers, corev1.Container{
			Name:      container.Name,
			Resources: origin.Resources,
		})
		changed = true
	}
	if !changed {
		return nil
	}
	return resizeContainers
}

// Resource writes carry only the target resources, not the other required fields of Container.
func resourceContainersPatch(resizeContainers []corev1.Container) []map[string]any {
	containers := make([]map[string]any, 0, len(resizeContainers))
	for _, c := range resizeContainers {
		// Encode only the resource fields, to avoid the required image field of Container leaking
		// into the resize request.
		containers = append(containers, map[string]any{"name": c.Name, "resources": c.Resources})
	}
	return containers
}

func buildResourcePatch(resizeContainers []corev1.Container) string {
	return utils.DumpJson(map[string]any{"spec": map[string]any{"containers": resourceContainersPatch(resizeContainers)}})
}

// CheckResizeQoSChange checks if applying the sandbox template resources to the pod
// would change the pod's QoS class. Returns the original and new QoS classes plus
// a boolean indicating whether a change would occur.
func CheckResizeQoSChange(box *agentsv1alpha1.Sandbox, pod *corev1.Pod) (orig, updated corev1.PodQOSClass, changed bool) {
	if box.Spec.Template == nil {
		return "", "", false
	}
	orig = computeQoSClass(pod)

	afterPod := pod.DeepCopy()
	changes := buildContainerResourcesMap(box.Spec.Template.Spec.Containers)
	for i := range afterPod.Spec.Containers {
		if change, ok := changes[afterPod.Spec.Containers[i].Name]; ok {
			afterPod.Spec.Containers[i].Resources = change.Resources
		}
	}
	updated = computeQoSClass(afterPod)
	return orig, updated, orig != updated
}

// CheckContainerMemoryDownscale returns an error when any target memory
// request or limit in the given resource lists is lower than the container's
// current memory. In-place memory downscale is not supported: a lower target
// would otherwise be silently treated as satisfied by the relaxed resource
// comparison used in the resize path.
func CheckContainerMemoryDownscale(container *corev1.Container, requests, limits corev1.ResourceList) error {
	if cur, ok := container.Resources.Requests[corev1.ResourceMemory]; ok && !cur.IsZero() {
		if target, has := requests[corev1.ResourceMemory]; has && !target.IsZero() && target.Cmp(cur) < 0 {
			return memoryDownscaleError("request", target, cur)
		}
	}
	if cur, ok := container.Resources.Limits[corev1.ResourceMemory]; ok && !cur.IsZero() {
		if target, has := limits[corev1.ResourceMemory]; has && !target.IsZero() && target.Cmp(cur) < 0 {
			return memoryDownscaleError("limit", target, cur)
		}
	}
	return nil
}

func memoryDownscaleError(kind string, target, cur resource.Quantity) error {
	return fmt.Errorf("target memory %s %s must not be lower than the current value %s: in-place memory downscale is not supported", kind, target.String(), cur.String())
}

// CheckMemoryDownscale returns an error if applying the sandbox template
// resources to the pod would lower any container's memory request or limit
// below its current value.
func CheckMemoryDownscale(box *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	if box.Spec.Template == nil {
		return nil
	}
	templateContainers := buildContainerResourcesMap(box.Spec.Template.Spec.Containers)
	for i := range pod.Spec.Containers {
		container := &pod.Spec.Containers[i]
		desired, ok := templateContainers[container.Name]
		if !ok {
			continue
		}
		if err := CheckContainerMemoryDownscale(container, desired.Resources.Requests, desired.Resources.Limits); err != nil {
			return fmt.Errorf("container %q: %w", container.Name, err)
		}
	}
	return nil
}

var zeroQuantity = resource.MustParse("0")

func isSupportedQoSComputeResource(name corev1.ResourceName) bool {
	return name == corev1.ResourceCPU || name == corev1.ResourceMemory
}

// processResourceList adds non-zero quantities for supported QoS compute
// resources from newList into list.
func processResourceList(list, newList corev1.ResourceList) {
	for name, quantity := range newList {
		if !isSupportedQoSComputeResource(name) {
			continue
		}
		if quantity.Cmp(zeroQuantity) == 1 {
			delta := quantity.DeepCopy()
			if _, exists := list[name]; !exists {
				list[name] = delta
			} else {
				delta.Add(list[name])
				list[name] = delta
			}
		}
	}
}

// getQOSResources returns the set of supported QoS resource names that have
// a quantity greater than zero.
func getQOSResources(list corev1.ResourceList) map[corev1.ResourceName]bool {
	qosResources := make(map[corev1.ResourceName]bool)
	for name, quantity := range list {
		if !isSupportedQoSComputeResource(name) {
			continue
		}
		if quantity.Cmp(zeroQuantity) == 1 {
			qosResources[name] = true
		}
	}
	return qosResources
}

// computeQoSClass determines the QoS class of a Pod following the same
// algorithm as upstream Kubernetes (qos.ComputePodQOS).
func computeQoSClass(pod *corev1.Pod) corev1.PodQOSClass {
	requests := corev1.ResourceList{}
	limits := corev1.ResourceList{}
	isGuaranteed := true

	if pod.Spec.Resources != nil {
		processResourceList(requests, pod.Spec.Resources.Requests)
		processResourceList(limits, pod.Spec.Resources.Limits)
		qosLimitResources := getQOSResources(pod.Spec.Resources.Limits)
		if !qosLimitResources[corev1.ResourceCPU] || !qosLimitResources[corev1.ResourceMemory] {
			isGuaranteed = false
		}
	} else {
		allContainers := make([]corev1.Container, 0, len(pod.Spec.Containers)+len(pod.Spec.InitContainers))
		allContainers = append(allContainers, pod.Spec.Containers...)
		allContainers = append(allContainers, pod.Spec.InitContainers...)

		for _, container := range allContainers {
			processResourceList(requests, container.Resources.Requests)
			qosLimitsFound := getQOSResources(container.Resources.Limits)
			processResourceList(limits, container.Resources.Limits)
			if !qosLimitsFound[corev1.ResourceCPU] || !qosLimitsFound[corev1.ResourceMemory] {
				isGuaranteed = false
			}
		}
	}

	if len(requests) == 0 && len(limits) == 0 {
		return corev1.PodQOSBestEffort
	}
	if isGuaranteed {
		for name, req := range requests {
			if lim, exists := limits[name]; !exists || lim.Cmp(req) != 0 {
				isGuaranteed = false
				break
			}
		}
	}
	if isGuaranteed && len(requests) == len(limits) {
		return corev1.PodQOSGuaranteed
	}
	return corev1.PodQOSBurstable
}

// Update delivers the target to the pod and returns the pod as last written, so
// the caller can observe completion against what was actually delivered. It
// returns nil when nothing needed writing.
func (c *InPlaceUpdateControl) Update(ctx context.Context, opts InPlaceUpdateOptions) (*corev1.Pod, error) {
	box, pod, revision := opts.Box, opts.Pod, opts.Revision
	logger := logf.FromContext(ctx).WithValues("sandbox", klog.KObj(box))

	current := pod.DeepCopy()
	// In-place update involves two sub-operations:
	//   1. Resource resize  — adjust compute resources via the pods/resize subresource.
	//   2. Metadata/image patch — update container images and the pod-template-hash annotation.
	//
	// The pod-template-hash annotation is the authoritative signal that the upgrade has completed.
	// If we patch first and resize subsequently fails, the hash already indicates "upgraded"
	// while resources remain at old values — an inconsistent state hard to detect and recover.
	//
	// Therefore we MUST perform resize first: only after resources are successfully adjusted
	// do we apply the metadata/image patch to finalize the upgrade.
	// A resize failure blocks the whole in-place update, including terminal
	// rejections such as an infeasible resize (ResizeInfeasibleError): the
	// error is returned before any image/metadata patch so the pod keeps its
	// consistent old spec, and callers fail fast on the terminal error instead
	// of retrying the rejected resize forever.
	// A successful write does not mean the target has taken effect; completion
	// is observed by IsInplaceUpdateCompleted.

	// Step 1: perform resize (resource adjustment)
	resizeContainers := c.buildResizeContainers(InPlaceUpdateOptions{
		Box: box,
		Pod: current,
	})
	resourceUpdateRequired := len(resizeContainers) > 0
	if len(resizeContainers) > 0 {
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			err := c.resizeContainers(ctx, logger, current, resizeContainers)
			if !apierrors.IsConflict(err) {
				return err
			}
			latestPod := &corev1.Pod{}
			if getErr := c.Get(ctx, client.ObjectKeyFromObject(current), latestPod); getErr != nil {
				return getErr
			}
			current = latestPod
			resizeContainers = c.buildResizeContainers(InPlaceUpdateOptions{
				Box: box,
				Pod: current,
			})
			resourceUpdateRequired = len(resizeContainers) > 0
			if len(resizeContainers) == 0 {
				return nil
			}
			logger.V(5).Info("inplace update pod resize conflict, retrying with latest resourceVersion", "resourceVersion", current.ResourceVersion)
			return err
		}); err != nil {
			return nil, err
		}
	}

	// Step 2: perform patch (image + metadata finalization)
	patchOpts := opts
	patchOpts.Pod = current
	// After a successful resize but a failed state write, retries have no resource write diff; restore resource observation nonetheless.
	patchOpts.ResourceUpdateRequired = resourceUpdateRequired || hasPendingResourceResize(current)
	patchBody, err := c.generatePatchBody(patchOpts)
	if err != nil {
		return nil, err
	}
	if patchBody != "" {
		if err := c.Patch(ctx, current, client.RawPatch(types.StrategicMergePatchType, []byte(patchBody))); err != nil {
			logger.Error(err, "inplace update pod patch failed")
			return nil, err
		}
	}

	if patchBody == "" && len(resizeContainers) == 0 {
		return nil, nil
	}
	logger.Info("inplace update pod success", "revision", revision, "patchBody", patchBody, "hasResizeContainers", len(resizeContainers) > 0)
	return current, nil
}

// Causes attached by the PodResizeValidator admission plugin (K8s >= 1.36) to
// Forbidden errors that terminally reject a pod resize: NodeCapacity when the
// resize exceeds the node's allocatable, UnsupportedPlatform when the node
// cannot do in-place resize at all.
const (
	resizeCauseNodeCapacity        metav1.CauseType = "NodeCapacity"
	resizeCauseUnsupportedPlatform metav1.CauseType = "UnsupportedPlatform"
)

// isResizeAdmissionRejection reports whether err is a synchronous terminal
// rejection of an infeasible resize by the PodResizeValidator admission plugin
// (K8s >= 1.36): a Forbidden error carrying a NodeCapacity or
// UnsupportedPlatform status cause.
func isResizeAdmissionRejection(err error) bool {
	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) || statusErr.ErrStatus.Reason != metav1.StatusReasonForbidden {
		return false
	}
	if statusErr.ErrStatus.Details == nil {
		return false
	}
	for _, cause := range statusErr.ErrStatus.Details.Causes {
		if cause.Type == resizeCauseNodeCapacity || cause.Type == resizeCauseUnsupportedPlatform {
			return true
		}
	}
	return false
}

// resizeContainers applies a resource resize to the pod. It patches the pods/resize subresource
// on K8s >= 1.33 (see https://kubernetes.io/blog/2025/05/16/kubernetes-v1-33-in-place-pod-resize-beta/),
// and falls back to a direct strategic merge patch on older versions (K8s 1.27-1.32).
// The detection result is cached so the subresource is only probed once per controller lifetime.
func (c *InPlaceUpdateControl) resizeContainers(ctx context.Context, logger klog.Logger, pod *corev1.Pod, resizeContainers []corev1.Container) error {
	resourcePatch := buildResourcePatch(resizeContainers)
	if !c.useDirectResourcePatch.Load() {
		err := c.SubResource("resize").Patch(ctx, pod, client.RawPatch(types.StrategicMergePatchType, []byte(resourcePatch)))
		if err == nil {
			logger.Info("inplace update pod resize succeeded via resize subresource patch (K8s >= 1.33)")
			return nil
		}
		switch {
		case apierrors.IsNotFound(err):
			// The pods/resize subresource was introduced in K8s 1.33. On K8s 1.27-1.32,
			// in-place pod vertical scaling is done by directly patching spec.containers[].resources.
			logger.Info("resize subresource not found, switching to direct resource patch (K8s < 1.33)")
			c.useDirectResourcePatch.Store(true)
		case isResizeAdmissionRejection(err):
			// K8s >= 1.36: the PodResizeValidator admission plugin rejects an infeasible
			// resize synchronously, before the kubelet is involved, so no infeasibility
			// signal is ever written to the pod status. The direct spec patch is not a fallback
			// here: from K8s 1.33 the API server only accepts resource changes through
			// the subresource, so the rejection is terminal.
			logger.Error(err, "inplace update pod resize rejected as infeasible via resize subresource patch")
			return &ResizeInfeasibleError{Err: err}
		case apierrors.IsForbidden(err):
			return NewError(InplaceUpdateRetryable, "", err)
		default:
			logger.Error(err, "inplace update pod resize failed via resize subresource patch")
			return err
		}
	}
	return c.patchPodResources(ctx, logger, pod, resizeContainers)
}

// patchPodResources applies a strategic merge patch to update pod resources directly.
func (c *InPlaceUpdateControl) patchPodResources(ctx context.Context, logger klog.Logger, pod *corev1.Pod, resizeContainers []corev1.Container) error {
	resourcePatch := buildResourcePatch(resizeContainers)
	if err := c.Patch(ctx, pod, client.RawPatch(types.StrategicMergePatchType, []byte(resourcePatch))); err != nil {
		// Only a permanent rejection means the cluster cannot resize in place;
		// conflicts and transient failures are returned as-is for retry.
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) ||
			apierrors.IsBadRequest(err) || apierrors.IsMethodNotSupported(err) {
			logger.Error(err, "direct resource patch rejected, in-place resize not supported")
			return &ResizeNotSupportedError{Err: err}
		}
		logger.Error(err, "direct resource patch failed")
		return err
	}
	logger.Info("inplace update pod resize succeeded via direct resource patch (K8s < 1.33)")
	return nil
}

// IsInplaceUpdateCompleted checks whether an in-place update has completed
// using the caller-parsed state. A missing state is complete; Ready remains an
// adapter responsibility.
func IsInplaceUpdateCompleted(ctx context.Context, pod *corev1.Pod, state *InPlaceUpdateState) (bool, error) {
	logger := logf.FromContext(ctx).WithValues("pod", klog.KObj(pod))

	// State may be nil for new pods already at the target revision or metadata-only
	// updates without prior in-place state. No image or resource update needs to be
	// observed; this does not imply Pod Ready. Annotation parse errors are handled
	// by the caller before checking completion.
	if state == nil {
		return true, nil
	}
	if state.UpdateImages && !isPodImageUpdateCompleted(pod, state) {
		logger.Info("pod container image inplace update is not completed yet")
		return false, nil
	}
	if state.UpdateResources && !isPodResourceResizeCompleted(pod) {
		if terminalErr := checkPodResizeInfeasible(pod); terminalErr != nil {
			return false, terminalErr
		}
		logger.Info("pod resize resources are not applied yet")
		return false, nil
	}
	return true, nil
}

func isPodImageUpdateCompleted(pod *corev1.Pod, state *InPlaceUpdateState) bool {
	statuses := make(map[string]corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for _, status := range pod.Status.ContainerStatuses {
		statuses[status.Name] = status
	}
	for name, previous := range state.LastContainerStatuses {
		current, ok := statuses[name]
		if !ok || !isContainerImageUpdateCompleted(current, previous, state.ImageSuperseded) {
			return false
		}
	}
	return true
}

func isContainerImageUpdateCompleted(current corev1.ContainerStatus, previous InPlaceUpdateContainerStatus, superseded bool) bool {
	if previous.TargetImage == "" {
		return current.ImageID != previous.ImageID
	}
	if current.State.Running == nil {
		return false
	}
	if sameImageReference(current.Image, previous.TargetImage) || hasTargetDigest(current.ImageID, previous.TargetImage) {
		return true
	}
	// The runtime may report a target tag as another tag of the same image. A
	// changed ImageID of a new container then shows that the target runs, unless
	// it is reported with the previous image or may run a superseded one.
	return !superseded && current.ContainerID != previous.ContainerID &&
		previous.Image != "" && !sameImageReference(current.Image, previous.Image) &&
		previous.ImageID != "" && current.ImageID != "" &&
		imageIDContent(current.ImageID) != imageIDContent(previous.ImageID)
}

// imageIDContent strips the repository from an image ID, because the runtime
// may report the same image under another repository.
func imageIDContent(imageID string) string {
	return imageID[strings.LastIndex(imageID, "@")+1:]
}

// hasTargetDigest reports whether imageID carries the digest that target is pinned to.
func hasTargetDigest(imageID, target string) bool {
	named, err := reference.ParseNormalizedNamed(target)
	if err != nil {
		return false
	}
	pinned, ok := named.(reference.Digested)
	return ok && imageIDContent(imageID) == pinned.Digest().String()
}

func sameImageReference(a, b string) bool {
	if a == b {
		return true
	}
	first, err := reference.ParseNormalizedNamed(a)
	if err != nil {
		return false
	}
	second, err := reference.ParseNormalizedNamed(b)
	return err == nil && reference.TagNameOnly(first).String() == reference.TagNameOnly(second).String()
}

// isPodResourceResizeCompleted checks whether the in-place resource resize has been
// fully applied by the kubelet. It compares each container's spec resources against
// the actual resources reported in status.containerStatuses[].resources, returning
// true only when all containers' status resources cover their spec.
func isPodResourceResizeCompleted(pod *corev1.Pod) bool {
	statusMap := make(map[string]*corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for i := range pod.Status.ContainerStatuses {
		statusMap[pod.Status.ContainerStatuses[i].Name] = &pod.Status.ContainerStatuses[i]
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		status, ok := statusMap[c.Name]
		if !ok || status.Resources == nil || !IsResourceSatisfied(c.Resources, *status.Resources) {
			return false
		}
	}
	return true
}

// hasPendingResourceResize restores resource observation from kubelet status when state is missing.
// Missing Resources alone does not imply a resize; avoid blocking metadata-only updates when resource status reporting is unsupported.
func hasPendingResourceResize(pod *corev1.Pod) bool {
	if isPodResourceResizeCompleted(pod) {
		return false
	}
	if pod.Status.Resize != "" {
		return true
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Status == corev1.ConditionTrue && (cond.Type == corev1.PodResizePending || cond.Type == corev1.PodResizeInProgress) {
			return true
		}
	}
	for _, container := range pod.Spec.Containers {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != container.Name {
				continue
			}
			if status.Resources != nil && !IsResourceSatisfied(container.Resources, *status.Resources) {
				return true
			}
			break
		}
	}
	return false
}

func checkPodResizeInfeasible(pod *corev1.Pod) error {
	for _, cond := range pod.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case corev1.PodResizePending:
			if cond.Reason == corev1.PodReasonInfeasible {
				return NewError(InplaceUpdateRejected, fmt.Sprintf("pod resize is infeasible: %s", cond.Message), nil)
			}
			if cond.Reason == corev1.PodReasonDeferred {
				return NewError(InplaceUpdateRejected, fmt.Sprintf("pod resize is deferred: %s", cond.Message), nil)
			}
		case corev1.PodResizeInProgress:
			if cond.Reason == corev1.PodReasonError {
				return NewError(InplaceUpdateRejected, fmt.Sprintf("pod resize error: %s", cond.Message), nil)
			}
		}
	}
	// Fallback compatibility check for older clusters (K8s 1.27-1.32) that still rely on the
	// deprecated pod.Status.Resize field.
	if pod.Status.Resize == corev1.PodResizeStatusInfeasible {
		return NewError(InplaceUpdateRejected, "pod resize is infeasible (status.resize)", nil)
	}
	if pod.Status.Resize == corev1.PodResizeStatusDeferred {
		return NewError(InplaceUpdateRejected, "pod resize is deferred (status.resize)", nil)
	}
	return nil
}

// IsResourceSatisfied checks whether the actual resources satisfy the desired resources.
// It only checks resources specified in 'desired' (the sandbox spec), ignoring extra resources
// in 'actual' (the pod) injected by the system (e.g., ephemeral-storage).
// It uses Quantity.Cmp() to handle different unit representations (e.g., "1" vs "1000m").
func IsResourceSatisfied(desired, actual corev1.ResourceRequirements) bool {
	if !isResourceListCovered(actual.Limits, desired.Limits) {
		return false
	}
	if !isResourceListCovered(actual.Requests, desired.Requests) {
		return false
	}
	return true
}

// ResourcesExactlyEqual checks whether the actual resources exactly match the desired resources.
// Unlike IsResourceSatisfied, this requires exact equality (not >=) and is used by callers
// that need to detect any resource drift, including when actual exceeds desired (e.g., VPA modifications).
func ResourcesExactlyEqual(desired, actual corev1.ResourceRequirements) bool {
	return isResourceListExactlyEqual(actual.Limits, desired.Limits) &&
		isResourceListExactlyEqual(actual.Requests, desired.Requests)
}

func isResourceListExactlyEqual(actual, expected corev1.ResourceList) bool {
	for name, expectedQ := range expected {
		actualQ, ok := actual[name]
		if !ok || actualQ.Cmp(expectedQ) != 0 {
			return false
		}
	}
	return true
}

// isResourceListCovered checks whether every resource in 'expected' is satisfied by 'actual'.
// It uses Cmp instead of equality because some environments round up or adjust container
// resources (e.g., Kubernetes CPU/memory normalization), so an exact match is too strict.
// A resource is considered covered when actualQ >= expectedQ.
func isResourceListCovered(actual, expected corev1.ResourceList) bool {
	for name, expectedQ := range expected {
		actualQ, ok := actual[name]
		if !ok || actualQ.Cmp(expectedQ) < 0 {
			return false
		}
	}
	return true
}

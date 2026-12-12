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
	"sync/atomic"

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
// possible on the current cluster. This is returned when both the pods/resize
// subresource (K8s 1.33+) and the direct spec patch fallback (K8s 1.27-1.32)
// fail, which typically means the InPlacePodVerticalScaling feature gate is
// not enabled.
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

	// UpdateResources indicates there are resources that should be in-place update.
	UpdateResources bool `json:"updateResources,omitempty"`
}

// InPlaceUpdateContainerStatus records the statuses of the container that are mainly used
// to determine whether the InPlaceUpdate is completed.
type InPlaceUpdateContainerStatus struct {
	ImageID string `json:"imageID,omitempty"`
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
	// ResourceUpdateRequired reports whether this update successfully issued a
	// resource resize that must be observed in container status.
	ResourceUpdateRequired bool
}

type GeneratePatchBodyFunc func(opts InPlaceUpdateOptions) string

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

func (c *InPlaceUpdateControl) generatePatchBody(opts InPlaceUpdateOptions) string {
	if c.generatePatchBodyFunc == nil {
		return DefaultGeneratePatchBodyFunc(opts)
	}
	return c.generatePatchBodyFunc(opts)
}

func (c *InPlaceUpdateControl) buildResizeContainers(opts InPlaceUpdateOptions) []corev1.Container {
	return DefaultBuildResizeContainers(opts)
}

func DefaultGeneratePatchBodyFunc(opts InPlaceUpdateOptions) string {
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
	// container.name -> imageId
	originStatus := map[string]string{}
	for _, status := range pod.Status.ContainerStatuses {
		originStatus[status.Name] = status.ImageID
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
			if pod.Labels[k] != v {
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
		imageId := originStatus[container.Name]
		state.LastContainerStatuses[container.Name] = InPlaceUpdateContainerStatus{ImageID: imageId}
	}
	annotationsPatch := map[string]string{}
	if state.UpdateImages || state.UpdateResources {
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
			if pod.Annotations[k] != v {
				annotationsPatch[k] = v
			}
		}
	}

	if len(labelsPatch) == 0 && len(annotationsPatch) == 0 && len(patchSpec.Containers) == 0 {
		return ""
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
	return utils.DumpJson(patch)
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
// Memory is never lowered, see resizeTargetResources.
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
			Resources: resizeTargetResources(container, origin.Resources),
		})
		changed = true
	}
	if !changed {
		return nil
	}
	return resizeContainers
}

// buildResourcePatch converts desired resize containers into a strategic merge patch
// used by both the pods/resize subresource and the direct pod patch fallback.
func buildResourcePatch(resizeContainers []corev1.Container) string {
	type containerPatch struct {
		Name      string                      `json:"name"`
		Resources corev1.ResourceRequirements `json:"resources"`
	}
	var containers []containerPatch
	for _, c := range resizeContainers {
		containers = append(containers, containerPatch{
			Name:      c.Name,
			Resources: c.Resources,
		})
	}
	patch := map[string]any{
		"spec": map[string]any{
			"containers": containers,
		},
	}
	return utils.DumpJson(patch)
}

// CheckResizeQoSChange checks if applying the sandbox template resources to the pod
// would change the pod's QoS class. Returns the original and new QoS classes plus
// a boolean indicating whether a change would occur.
// Memory is never lowered, see resizeTargetResources.
func CheckResizeQoSChange(box *agentsv1alpha1.Sandbox, pod *corev1.Pod) (orig, updated corev1.PodQOSClass, changed bool) {
	if box.Spec.Template == nil {
		return "", "", false
	}
	orig = computeQoSClass(pod)

	afterPod := pod.DeepCopy()
	templateContainers := buildContainerResourcesMap(box.Spec.Template.Spec.Containers)
	for i := range afterPod.Spec.Containers {
		if tmpl, ok := templateContainers[afterPod.Spec.Containers[i].Name]; ok {
			afterPod.Spec.Containers[i].Resources = resizeTargetResources(&afterPod.Spec.Containers[i], tmpl.Resources)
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

// resizeTargetResources returns the resources that a resize to the template applies
// to the container. In-place memory downscale is not supported, so a memory request
// or limit in the template that is below the current value is replaced by the current
// value.
func resizeTargetResources(container *corev1.Container, template corev1.ResourceRequirements) corev1.ResourceRequirements {
	target := *template.DeepCopy()
	raiseMemory(target.Requests, container.Resources.Requests)
	raiseMemory(target.Limits, container.Resources.Limits)
	// If the container has no memory limit yet, the template limit can be below
	// the request kept above. The API server rejects a limit below the request.
	raiseMemory(target.Limits, target.Requests)
	return target
}

// raiseMemory raises the memory in list to at least the memory in floor.
// It does nothing if one of the lists has no memory.
func raiseMemory(list, floor corev1.ResourceList) {
	memory, ok := list[corev1.ResourceMemory]
	if !ok {
		return
	}
	if minimum, ok := floor[corev1.ResourceMemory]; ok && memory.Cmp(minimum) < 0 {
		list[corev1.ResourceMemory] = minimum.DeepCopy()
	}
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

func (c *InPlaceUpdateControl) Update(ctx context.Context, opts InPlaceUpdateOptions) (bool, error) {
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
			return false, err
		}
	}

	// Step 2: perform patch (image + metadata finalization)
	patchOpts := opts
	patchOpts.Pod = current
	patchOpts.ResourceUpdateRequired = resourceUpdateRequired
	patchBody := c.generatePatchBody(patchOpts)
	if patchBody != "" {
		if err := c.Patch(ctx, current, client.RawPatch(types.StrategicMergePatchType, []byte(patchBody))); err != nil {
			logger.Error(err, "inplace update pod patch failed")
			return false, err
		}
	}

	if patchBody == "" && len(resizeContainers) == 0 {
		return false, nil
	}
	logger.Info("inplace update pod success", "revision", revision, "patchBody", patchBody, "hasResizeContainers", len(resizeContainers) > 0)
	return true, nil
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
// UnsupportedPlatform status cause. Transient Forbidden rejections from the
// same plugin, e.g. "not yet ready to handle request" while its node informer
// is still syncing, carry no such cause and must be retried by the caller.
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
			// signal is ever written to the pod status and returning the raw error would
			// make the reconcile retry forever. The direct spec patch is not a fallback
			// here: from K8s 1.33 the API server only accepts resource changes through
			// the subresource, so the rejection is terminal.
			logger.Error(err, "inplace update pod resize rejected as infeasible via resize subresource patch")
			return &ResizeInfeasibleError{Err: err}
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
		if apierrors.IsConflict(err) {
			logger.Error(err, "direct resource patch conflicted")
			return err
		}
		logger.Error(err, "direct resource patch failed, in-place resize not supported")
		return &ResizeNotSupportedError{Err: err}
	}
	logger.Info("inplace update pod resize succeeded via direct resource patch (K8s < 1.33)")
	return nil
}

// IsInplaceUpdateCompleted checks whether an in-place update has finished.
// Returns (true, nil) when all changes are applied.
// Returns (false, nil) when the update is still in progress.
// Returns (false, err) when a terminal failure is detected (e.g., resize infeasible)
// and the caller should fail fast instead of retrying.
func IsInplaceUpdateCompleted(ctx context.Context, pod *corev1.Pod) (bool, error) {
	logger := logf.FromContext(ctx).WithValues("pod", klog.KObj(pod))

	state, err := GetPodInPlaceUpdateState(pod)
	if state == nil || err != nil {
		return true, nil
	}
	if state.UpdateImages {
		if !isPodImageUpdateCompleted(pod, state) {
			logger.Info("pod container image inplace update is not completed yet")
			return false, nil
		}
	}
	if state.UpdateResources {
		if !isPodResourceResizeCompleted(pod) {
			if terminalErr := checkPodResizeInfeasible(pod); terminalErr != nil {
				return false, terminalErr
			}
			logger.Info("pod resize resources are not applied yet")
			return false, nil
		}
	}
	return true, nil
}

// isPodImageUpdateCompleted checks whether image updates have been applied by comparing
// each container's current ImageID against the ImageID recorded before the update.
// Returns true if all containers have a new (different) ImageID.
func isPodImageUpdateCompleted(pod *corev1.Pod, state *InPlaceUpdateState) bool {
	currentImageIDs := make(map[string]string, len(pod.Status.ContainerStatuses))
	for _, status := range pod.Status.ContainerStatuses {
		currentImageIDs[status.Name] = status.ImageID
	}
	for name, lastStatus := range state.LastContainerStatuses {
		if curID, ok := currentImageIDs[name]; !ok || curID == lastStatus.ImageID {
			return false
		}
	}
	return true
}

// isPodResourceResizeCompleted checks whether the in-place resource resize has been
// fully applied by the kubelet. It compares each container's spec resources against
// the actual resources reported in status.containerStatuses[].resources, returning
// true only when all containers' status resources match their spec.
func isPodResourceResizeCompleted(pod *corev1.Pod) bool {
	// container name -> container status
	statusMap := make(map[string]*corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for i := range pod.Status.ContainerStatuses {
		statusMap[pod.Status.ContainerStatuses[i].Name] = &pod.Status.ContainerStatuses[i]
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		status, ok := statusMap[c.Name]
		if !ok || status.Resources == nil {
			return false
		}
		if !IsResourceSatisfied(c.Resources, *status.Resources) {
			return false
		}
	}
	return true
}

// checkPodResizeInfeasible inspects the pod's resize-related conditions and
// the (deprecated) Resize status field to detect terminal resize failures.
// It returns a non-nil error describing the failure when:
//   - PodResizePending condition is True with reason Infeasible or Deferred
//   - PodResizeInProgress condition is True with reason Error
//   - pod.Status.Resize is Infeasible or Deferred (deprecated field, kept for compat)
func checkPodResizeInfeasible(pod *corev1.Pod) error {
	for _, cond := range pod.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case corev1.PodResizePending:
			if cond.Reason == corev1.PodReasonInfeasible {
				return fmt.Errorf("pod resize is infeasible: %s", cond.Message)
			}
			if cond.Reason == corev1.PodReasonDeferred {
				// Deferred means the resize fits the node in theory but cannot
				// be granted right now (e.g. other pods are consuming the
				// resources). For sandbox workloads we treat this as a terminal
				// failure so the caller can react quickly (reschedule, alert,
				// etc.) instead of waiting indefinitely for resources to free up.
				return fmt.Errorf("pod resize is deferred: %s", cond.Message)
			}
		case corev1.PodResizeInProgress:
			if cond.Reason == corev1.PodReasonError {
				return fmt.Errorf("pod resize error: %s", cond.Message)
			}
		}
	}
	// Fallback compatibility check for older clusters (K8s 1.27-1.32) that
	// still rely on the deprecated pod.Status.Resize field.
	if pod.Status.Resize == corev1.PodResizeStatusInfeasible {
		return fmt.Errorf("pod resize is infeasible (status.resize)")
	}
	if pod.Status.Resize == corev1.PodResizeStatusDeferred {
		return fmt.Errorf("pod resize is deferred (status.resize)")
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

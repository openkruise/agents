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
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	checkpointutils "github.com/openkruise/agents/pkg/controller/checkpoint"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
)

// PodGenerateArgs holds the arguments for PodGenerateFunc.
type PodGenerateArgs struct {
	Client    client.Client
	Box       *agentsv1alpha1.Sandbox
	NewStatus *agentsv1alpha1.SandboxStatus
	// IsResume indicates that this pod creation is a resume from a paused
	// state (deep hibernation). The generator uses this to inject resume-only
	// annotations (recover-from-instance-id, source-pod-uid, recreating)
	// from the sandbox status PodInfo, instead of relying on the sandbox
	// phase which may be Upgrading during an upgrade's Resuming stage.
	IsResume bool
	// ProbeManager renders the pod probe annotation for the auto-pause
	// probes declared on the sandbox.
	ProbeManager *PodProbeManager
	// RuntimeInjectionProfile is the profile the pod must be injected with. It
	// is set when a checkpoint pod template delta identifies the profile of the
	// pod being resumed (see sidecarutils.RuntimeInjectionProfileOfDelta); empty
	// means the profile is selected from the current configuration.
	RuntimeInjectionProfile string
}

// PodGenerateFunc generates a Pod from a Sandbox spec.
type PodGenerateFunc func(ctx context.Context, args PodGenerateArgs) (*corev1.Pod, error)

// CreatePodArgs holds the arguments for CreatePod.
type CreatePodArgs struct {
	Box              *agentsv1alpha1.Sandbox
	NewStatus        *agentsv1alpha1.SandboxStatus
	PodTemplateDelta *runtime.RawExtension
	CheckpointID     string
	// AdvertiseRuntimeTLS opts this pod creation into the runtime HTTPS
	// capability stamp (see stampRuntimeTLSAnnotation). Call sites that create
	// a pod from the current template (first creation, recreate upgrade) set
	// it. The resume-from-pause path leaves it false: a resumed sandbox was
	// already stamped at first creation (the stamp is write-once), and the
	// checkpoint delta applied on top of the template may override the sidecar
	// configuration, so the current template is not authoritative there.
	AdvertiseRuntimeTLS bool
	// IsResume indicates that this pod creation is a resume from a paused
	// state (deep hibernation). The generator uses this to inject resume-only
	// annotations (recover-from-instance-id, source-pod-uid, recreating)
	// from the sandbox status PodInfo, instead of relying on the sandbox
	// phase which may be Upgrading during an upgrade's Resuming stage.
	// Resume paths that recreate a brand-new pod with no underlying instance
	// to recover (Stop, Snapshot) leave it false: the resume-protocol
	// annotations would make VK skip the pod or try to recover a deleted
	// instance, so those paths use the normal creation flow.
	IsResume bool
}

// PodControl manages Pod creation for sandbox controllers.
type PodControl struct {
	client.Client
	apiReader                 client.Reader
	recorder                  record.EventRecorder
	generatePod               PodGenerateFunc
	probeManager              *PodProbeManager
	checkpointIDAnnotationKey string
	// advertiseRuntimeTLS is the cluster-level switch for the runtime HTTPS
	// capability stamp (see SetAdvertiseRuntimeTLS).
	advertiseRuntimeTLS bool
}

// NewPodControl creates a new PodControl.
func NewPodControl(cli client.Client, recorder record.EventRecorder, genFn PodGenerateFunc) *PodControl {
	return &PodControl{
		Client:       cli,
		apiReader:    cli,
		recorder:     recorder,
		generatePod:  genFn,
		probeManager: NewPodProbeManager(cli, recorder),
	}
}

// SetAPIReader supplies an uncached reader for Pod name conflicts.
func (c *PodControl) SetAPIReader(reader client.Reader) {
	c.apiReader = reader
}

// SetCheckpointIDAnnotationKey overrides the annotation key used to store the
// checkpoint ID on the Pod. This is configured via the controller flag
// --checkpoint-id-annotation-key. If not set, no checkpoint ID annotation
// is written to pods.
func (c *PodControl) SetCheckpointIDAnnotationKey(key string) {
	if key != "" {
		c.checkpointIDAnnotationKey = key
	}
}

// SetAdvertiseRuntimeTLS enables the runtime HTTPS capability stamp
// (AnnotationRuntimeTLSPort, see stampRuntimeTLSAnnotation) for the call sites
// that opt in via CreatePodArgs.AdvertiseRuntimeTLS. It is derived from the
// controller's own runtime client TLS material (--runtime-client-cert-dir):
// advertising a capability the controller itself cannot consume would only
// create sandboxes nobody can serve, so the client material is the single
// switch for both directions.
//
// Because the pod-side HTTPS server is configured out-of-band (the
// agent-runtime sidecar -enable-tls arguments and certificate mounts in the
// injection ConfigMap), enabling it remains an operator assertion: the
// injection ConfigMap must serve HTTPS *before* the controller is given its
// client certificates. The reverse order would stamp sandboxes whose pod
// listens on no HTTPS port, and the stamp is write-once with no self-healing.
func (c *PodControl) SetAdvertiseRuntimeTLS(enabled bool) {
	c.advertiseRuntimeTLS = enabled
}

// CreatePod generates and creates a Pod for the given sandbox.
func (c *PodControl) CreatePod(ctx context.Context, args CreatePodArgs) (*corev1.Pod, error) {
	box := args.Box

	if shouldInjectCABundles() {
		if err := identity.EnsureAllCACerts(ctx, c.Client, box, box.Namespace); err != nil {
			klog.FromContext(ctx).Error(err, "failed to ensure CA bundle secrets", "sandbox", klog.KObj(box))
			return nil, err
		}
	}

	// The checkpoint delta is the only source of the injection profile of a
	// resumed pod: it carries the runtime init container the paused pod was
	// injected with, and that container's env identifies the profile. Detect it
	// before generating the pod so the injection produces the same profile;
	// replaying containers of the other profile onto a freshly injected pod
	// would mix both topologies.
	var runtimeInjectionProfile string
	if args.PodTemplateDelta != nil && len(args.PodTemplateDelta.Raw) > 0 {
		profile, profileErr := sidecarutils.RuntimeInjectionProfileOfDelta(args.PodTemplateDelta.Raw)
		if profileErr != nil {
			klog.FromContext(ctx).Error(profileErr, "failed to detect the runtime injection profile from the checkpoint delta, selecting it from the configuration", "sandbox", klog.KObj(box))
		} else {
			runtimeInjectionProfile = profile
		}
	}

	pod, err := c.generatePod(ctx, PodGenerateArgs{Client: c.Client, Box: box, NewStatus: args.NewStatus, IsResume: args.IsResume, ProbeManager: c.probeManager, RuntimeInjectionProfile: runtimeInjectionProfile})
	if err != nil {
		klog.FromContext(ctx).Error(err, "failed to generate pod", "sandbox", klog.KObj(box))
		// Surface generation failures like creation failures: otherwise users
		// only see controller retries and logs.
		c.recorder.Event(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxReadyReasonPodCreateFailed,
			fmt.Sprintf("Failed to generate pod: %v", err))
		if args.NewStatus != nil {
			utils.SetSandboxCondition(args.NewStatus, metav1.Condition{
				Type:               string(agentsv1alpha1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
				Reason:             agentsv1alpha1.SandboxReadyReasonPodCreateFailed,
				Message:            utils.TruncateConditionMessage(err.Error()),
			})
		}
		return nil, err
	}

	// Set checkpoint ID annotation for CheckpointRestore upgrade.
	// The checkpoint controller uses this to restore the pod's writable layer.
	// Only set the annotation when a custom key is configured via the controller flag.
	if args.CheckpointID != "" && c.checkpointIDAnnotationKey != "" {
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[c.checkpointIDAnnotationKey] = args.CheckpointID
	}

	// Apply checkpoint pod template delta if present (resume path).
	// The delta is best-effort: a malformed or otherwise unappliable delta must
	// not block pod creation. Surface the failure via log + Warning event and
	// continue with the freshly generated pod spec.
	if args.PodTemplateDelta != nil {
		klog.V(5).InfoS("Pod spec before checkpoint delta", "sandbox", klog.KObj(box), "pod", utils.DumpJson(pod), "delta", string(args.PodTemplateDelta.Raw))
		if applyErr := checkpointutils.ApplyPodTemplateDelta(pod, *args.PodTemplateDelta); applyErr != nil {
			klog.FromContext(ctx).Error(applyErr, "failed to apply pod template delta from checkpoint, continuing without delta", "sandbox", klog.KObj(box))
			c.recorder.Event(box, corev1.EventTypeWarning, "CheckpointApplyFailed",
				fmt.Sprintf("Failed to apply checkpoint delta, continuing without it: %v", applyErr))
		} else {
			klog.V(5).InfoS("Pod spec after checkpoint delta", "sandbox", klog.KObj(box), "pod", utils.DumpJson(pod))
		}
	}

	// Stamp the runtime HTTPS capability onto the sandbox before the pod is
	// created: if the stamp fails the pod is not created and the whole creation
	// is retried, so a live pod always implies a sandbox that already
	// advertises its capabilities.
	if args.AdvertiseRuntimeTLS && c.advertiseRuntimeTLS {
		if err := c.stampRuntimeTLSAnnotation(ctx, box); err != nil {
			return nil, err
		}
	}

	// Keep using the fallback once the reconcile has recorded it. This makes
	// retries use the same name even if the original name becomes free.
	if box.Status.PodInfo.Name == fallbackPodName(box) {
		pod.Name = box.Status.PodInfo.Name
	}

	// The expectation is keyed on the Pod's own name, which the informer will report
	// back verbatim when the Pod arrives; deriving it from the Sandbox name would
	// silently desynchronise the expectation for a Sandbox bound to a Pod it does not
	// own by name.
	ScaleExpectation.ExpectScale(GetControllerKey(box), expectations.Create, pod.Name)
	// Trace the pod creation as a child span. No pod name attribute: the Reconcile
	// span already identifies the Sandbox the Pod was created for.
	ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerCreatePod)
	err = c.Create(ctx, pod)
	if err != nil {
		ScaleExpectation.ObserveScale(GetControllerKey(box), expectations.Create, pod.Name)
		if errors.IsAlreadyExists(err) {
			pod, err = c.resolvePodCreateConflict(ctx, args, pod, err)
			if err != nil {
				tracing.EndSpan(ctx, span, err)
				return nil, err
			}
		}
	}
	tracing.EndSpan(ctx, span, err)
	if err != nil {
		klog.FromContext(ctx).Error(err, "create pod failed", "sandbox", klog.KObj(box))
		c.recorder.Event(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxReadyReasonPodCreateFailed,
			fmt.Sprintf("Failed to create pod: %v", err))
		if args.NewStatus != nil {
			utils.SetSandboxCondition(args.NewStatus, metav1.Condition{
				Type:               string(agentsv1alpha1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
				Reason:             agentsv1alpha1.SandboxReadyReasonPodCreateFailed,
				Message:            utils.TruncateConditionMessage(err.Error()),
			})
		}
		return nil, err
	}
	if pod == nil {
		// Persist the selected name before creating under it on the next reconcile.
		return nil, nil
	}
	if args.NewStatus != nil && (args.NewStatus.PodInfo.Name != "" || pod.Name != box.Name) {
		args.NewStatus.PodInfo.Name = pod.Name
	}
	kvs := []any{"sandbox", klog.KObj(box), "pod", klog.KObj(pod)}
	if klog.V(5).Enabled() {
		kvs = append(kvs, "body", utils.DumpJson(pod))
	}
	klog.FromContext(ctx).Info("Create pod success", kvs...)
	return pod, nil
}

func (c *PodControl) resolvePodCreateConflict(ctx context.Context, args CreatePodArgs, desired *corev1.Pod, createErr error) (*corev1.Pod, error) {
	existing := &corev1.Pod{}
	key := client.ObjectKeyFromObject(desired)
	// The Pod may be missing from the cache even when the API server rejects
	// the create. Check the persisted Pod before using it or choosing a new name.
	if err := c.apiReader.Get(ctx, key, existing); err != nil {
		return nil, fmt.Errorf("read existing Pod %s after create conflict: %w", key, err)
	}
	if existing.DeletionTimestamp.IsZero() && metav1.IsControlledBy(existing, args.Box) {
		return existing, nil
	}
	if selected, err := c.selectFallbackPodName(ctx, args.Box, args.NewStatus, existing); err != nil || selected {
		return nil, err
	}
	return nil, fmt.Errorf("waiting for Pod name %s to become available: %w", key, createErr)
}

// selectFallbackPodName records a stable name when the default Pod still
// belongs to another live Sandbox. A prior generation or a deleting Pod can
// release the original name through normal deletion.
func (c *PodControl) selectFallbackPodName(ctx context.Context, box *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, pod *corev1.Pod) (bool, error) {
	if status == nil || pod.Name != box.Name || !pod.DeletionTimestamp.IsZero() {
		return false, nil
	}
	ref := metav1.GetControllerOfNoCopy(pod)
	if ref == nil || ref.Kind != sandboxControllerKind.Kind || ref.APIVersion != sandboxControllerKind.GroupVersion().String() ||
		ref.Name == box.Name || ref.UID == box.UID {
		return false, nil
	}
	owner := &agentsv1alpha1.Sandbox{}
	key := client.ObjectKey{Namespace: pod.Namespace, Name: ref.Name}
	// The owner is read through the API reader because the chosen fallback name
	// is persisted as the Sandbox's sticky Pod binding; a stale cache view must
	// not decide a binding this hard to undo.
	if err := c.apiReader.Get(ctx, key, owner); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read owner of conflicting Pod %s: %w", klog.KObj(pod), err)
	}
	if owner.UID != ref.UID || !owner.DeletionTimestamp.IsZero() {
		return false, nil
	}
	status.PodInfo.Name = fallbackPodName(box)
	return true, nil
}

func fallbackPodName(box *agentsv1alpha1.Sandbox) string {
	return "sbx-" + string(box.UID)
}

// stampSandboxPodIdentity replaces labels inherited from a template or donor.
// A Sandbox name may exceed the label-value limit, while its UID always fits.
func stampSandboxPodIdentity(pod *corev1.Pod, box *agentsv1alpha1.Sandbox) {
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[agentsv1alpha1.LabelSandboxUID] = string(box.UID)
	if len(validation.IsValidLabelValue(box.Name)) == 0 {
		pod.Labels[agentsv1alpha1.LabelSandboxName] = box.Name
	} else {
		delete(pod.Labels, agentsv1alpha1.LabelSandboxName)
	}
}

// stampRuntimeTLSAnnotation advertises the runtime HTTPS capability by
// persisting AnnotationRuntimeTLSPort on the sandbox with a meta patch.
// Because it runs before the pod Create call, the annotation is durable
// strictly earlier than any pod-derived status transition: an observer that
// sees the sandbox Ready is guaranteed to also see the capability annotation,
// without any pod->sandbox resync. The stamp is write-once and add-only: an
// already present annotation is never updated and never removed, so turning
// the switch off does not resync existing sandboxes — an already stamped
// sandbox keeps advertising HTTPS and the only remedies are a forward fix or
// clearing the annotation.
func (c *PodControl) stampRuntimeTLSAnnotation(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	// Only advertise the capability for sandboxes that actually get the
	// agent-runtime sidecar injected: the stamp is add-only, so advertising
	// HTTPS for a pod without the runtime sidecar would send TLS-capable
	// clients to a port nobody listens on, with no self-healing path.
	if !sidecarutils.IsRuntimeEnabled(box, agentsv1alpha1.RuntimeConfigForInjectAgentRuntime) {
		return nil
	}
	if _, ok := box.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort]; ok {
		// Write-once: never overwrite an already stamped capability.
		return nil
	}
	// Stamp box directly against a pre-mutation snapshot: a successful patch
	// leaves the in-memory sandbox already in sync for the rest of the
	// reconcile, and on failure the returned error aborts pod creation, so the
	// locally mutated object is discarded with the reconcile.
	patch := client.MergeFrom(box.DeepCopy())
	if box.Annotations == nil {
		box.Annotations = map[string]string{}
	}
	box.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort] = strconv.Itoa(runtimeclient.RuntimeTLSPort)
	if err := c.Patch(ctx, box, patch); err != nil {
		klog.ErrorS(err, "failed to stamp runtime TLS annotation on sandbox", "sandbox", klog.KObj(box))
		c.recorder.Event(box, corev1.EventTypeWarning, "RuntimeTLSStampFailed",
			fmt.Sprintf("Failed to stamp runtime TLS annotation: %v", err))
		return fmt.Errorf("failed to stamp runtime TLS annotation: %w", err)
	}
	klog.InfoS("stamped runtime TLS annotation on sandbox", "sandbox", klog.KObj(box))
	return nil
}

// shouldInjectCABundles is the cluster-level kill switch for the CA bundle
// ensure/inject pipeline. It only checks SecurityIdentityProviderGate; whether
// a particular sandbox actually needs a given CA spec is decided exclusively
// by that spec's EnabledFor predicate (bound via identity.BindCAEnabledFor at
// controller startup). Keeping the runtime-level decision in a single place
// avoids drift between the caller-side gate and the per-spec predicate.
func shouldInjectCABundles() bool {
	return utilfeature.DefaultFeatureGate.Enabled(features.SecurityIdentityProviderGate)
}

// runtimeAIOBuiltinRuntimes lists the built-in runtimes that can run inside the
// all-in-one container, in service order. It is controller policy: the injector
// only knows how to take each runtime over, and the RuntimeAIO feature gate
// decides whether a new pod selects that profile.
var runtimeAIOBuiltinRuntimes = []string{
	agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
	agentsv1alpha1.RuntimeConfigForInjectCsiMount,
	agentsv1alpha1.RuntimeConfigForInjectTrafficProxy,
}

// runtimeAIORuntimes returns the runtimes that support the all-in-one profile.
// The controller passes them regardless of the feature gate so that a resumed
// pod keeps the profile recorded in its checkpoint delta; the gate only decides
// whether a pod generated from the current configuration selects the profile.
func runtimeAIORuntimes() []string {
	return append([]string(nil), runtimeAIOBuiltinRuntimes...)
}

// GeneratePodFromSandbox creates a Pod object from a Sandbox spec and its template.
// It is the default PodGenerateFunc for the common control path and is responsible
// for generating the full pod (template + PVC volumes + sidecar/runtime injection).
func GeneratePodFromSandbox(ctx context.Context, args PodGenerateArgs) (*corev1.Pod, error) {
	pod, err := generateBasePodFromSandbox(ctx, args)
	if err != nil {
		return nil, err
	}
	// Inject sandbox runtime/CSI sidecars. The controller owns the RuntimeAIO
	// gate: the gate selects the all-in-one profile for new pods, while the
	// runtimes that support the profile stay available so a resume keeps the
	// profile recorded in its checkpoint delta. Generators owned by other
	// control modes invoke their own injection variant so that PodControl stays
	// generator-agnostic and does not double-inject.
	if err := sidecarutils.InjectSandboxRuntimes(ctx, args.Box, pod, args.Client, sidecarutils.RuntimeInjectionOptions{
		AIORuntimes:            runtimeAIORuntimes(),
		AllowAllInOneSelection: utilfeature.DefaultFeatureGate.Enabled(features.RuntimeAIOGate),
		ResumeProfile:          args.RuntimeInjectionProfile,
	}); err != nil {
		klog.FromContext(ctx).Error(err, "failed to inject pod template with csi sidecar or runtime sidecar", "sandbox", klog.KObj(args.Box))
		return nil, err
	}
	return pod, nil
}

// generateBasePodFromSandbox builds the pod template + PVC volumes from the sandbox
// spec without performing any sidecar/runtime injection. It is the shared building
// block for both the community generator (GeneratePodFromSandbox) and others, each of which decides which sidecar
// injection variant to apply afterwards.
func generateBasePodFromSandbox(ctx context.Context, args PodGenerateArgs) (*corev1.Pod, error) {
	cli, box := args.Client, args.Box
	var revision string
	if args.NewStatus != nil {
		revision = args.NewStatus.UpdateRevision
	}
	podTemplate, err := utils.GetTemplateSpec(ctx, cli, box.Namespace, &box.Spec.EmbeddedSandboxTemplate)
	if err != nil {
		if box.Spec.TemplateRef != nil {
			klog.FromContext(ctx).Error(err, "failed to get sandbox template", "sandbox", klog.KObj(box), "template", box.Spec.TemplateRef.Name)
		} else {
			klog.FromContext(ctx).Error(err, "failed to get sandbox template", "sandbox", klog.KObj(box))
		}
		return nil, err
	}
	if podTemplate == nil {
		return nil, fmt.Errorf("pod template not found in sandbox %s/%s", box.Namespace, box.Name)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       box.Namespace,
			Name:            box.Name,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)},
			Labels:          podTemplate.Labels,
			Annotations:     podTemplate.Annotations,
		},
		Spec: podTemplate.Spec,
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[utils.PodAnnotationCreatedBy] = utils.CreatedBySandbox
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[utils.PodLabelCreatedBy] = utils.CreatedBySandbox
	// todo, when resume, create Pod based on the revision from the paused state.
	pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = revision
	stampSandboxPodIdentity(pod, box)

	volumes := make([]corev1.Volume, 0, len(box.Spec.VolumeClaimTemplates))
	for _, template := range box.Spec.VolumeClaimTemplates {
		pvcName, err := GeneratePVCName(template.Name, box.Name)
		if err != nil {
			klog.FromContext(ctx).Error(err, "failed to generate PVC name", "sandbox", klog.KObj(box), "template", template.Name)
			return nil, err
		}
		volumes = append(volumes, corev1.Volume{
			Name: template.Name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
					ReadOnly:  false,
				},
			},
		})
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, volumes...)

	// Inject the kruise.io/podprobe annotation unless the pod is certain to land
	// on a real node: virtual-kubelet platforms read it at pod start, so it has to
	// be in place from creation. EnsureProbe picks the delivery mechanism once the
	// pod is scheduled.
	if args.ProbeManager != nil {
		args.ProbeManager.InjectProbe(ctx, box, pod)
	}

	return pod, nil
}

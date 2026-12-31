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

package validating

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/kubernetes/pkg/apis/core"
	corev1 "k8s.io/kubernetes/pkg/apis/core/v1"
	corevalidation "k8s.io/kubernetes/pkg/apis/core/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/autopause"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/templatebuild"
	webhookutils "github.com/openkruise/agents/pkg/webhook/utils"
)

type ValidatingHandler struct {
	Client  client.Client
	Decoder admission.Decoder
}

// +kubebuilder:webhook:path=/validate-sandboxtemplate,mutating=false,failurePolicy=fail,sideEffects=None,admissionReviewVersions=v1;v1beta1,groups=agents.kruise.io,resources=sandboxtemplates;sandboxtemplates/status,verbs=create;update,versions=v1alpha1,name=v-sbt.kb.io

func (h *ValidatingHandler) Path() string {
	return "/validate-sandboxtemplate"
}

func (h *ValidatingHandler) Enabled() bool {
	return true
}

func (h *ValidatingHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	obj := &agentsv1alpha1.SandboxTemplate{}
	if err := h.Decoder.Decode(req, obj); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	var errs field.ErrorList
	if req.Operation == admissionv1.Create {
		errs = append(errs, validateTemplateName(obj.Name, field.NewPath("metadata", "name"))...)
	}
	if req.Operation == admissionv1.Update {
		old := &agentsv1alpha1.SandboxTemplate{}
		if err := h.Decoder.DecodeRaw(req.OldObject, old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		errs = validateManagedUpdate(old, obj)
		// Ordinary templates skip full validation on update, but changes to
		// their spec must obey the same Reclaim rules as creation.
		ordinary := !sandboxtemplate.IsBuildVersion(old)
		specChanged := req.SubResource != "status" && !equality.Semantic.DeepEqual(old.Spec, obj.Spec)
		if ordinary && specChanged {
			errs = append(errs, validateTemplateReclaim(obj.Spec, field.NewPath("spec"))...)
		}
		if len(errs) > 0 {
			return admission.Errored(http.StatusUnprocessableEntity, errs.ToAggregate())
		}
		if ordinary || !specChanged {
			return admission.Allowed("")
		}
	}
	errs = append(errs, validateSandboxTemplateMetadata(obj.ObjectMeta, field.NewPath("metadata"))...)
	if sandboxtemplate.IsBuildVersion(obj) && !sandboxtemplate.IsSubmitted(obj) {
		errs = append(errs, validateDraftSpec(obj.Spec)...)
	} else {
		errs = append(errs, validateSandboxTemplateSpec(obj.Spec, field.NewPath("spec"))...)
		if sandboxtemplate.IsBuildVersion(obj) {
			errs = append(errs, validateBuildOptions(obj.Spec)...)
		}
	}
	if len(errs) > 0 {
		return admission.Errored(http.StatusUnprocessableEntity, errs.ToAggregate())
	}
	if req.Operation == admissionv1.Create && sandboxtemplate.IsBuildVersion(obj) {
		key := client.ObjectKey{Namespace: obj.Namespace, Name: obj.Labels[agentsv1alpha1.LabelTemplateName]}
		for _, resource := range []struct {
			kind   string
			object client.Object
		}{{"SandboxSet", &agentsv1alpha1.SandboxSet{}}, {"Checkpoint", &agentsv1alpha1.Checkpoint{}}} {
			if err := h.Client.Get(ctx, key, resource.object); err == nil {
				return admission.Errored(http.StatusConflict, fmt.Errorf("template name %q is occupied by %s", key.Name, resource.kind))
			} else if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
				return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("check template name: %w", err))
			}
		}
	}
	return admission.Allowed("")
}

func validateManagedUpdate(old, obj *agentsv1alpha1.SandboxTemplate) field.ErrorList {
	oldName, oldBuild := old.Labels[agentsv1alpha1.LabelTemplateName]
	newName, newBuild := obj.Labels[agentsv1alpha1.LabelTemplateName]
	if !oldBuild && !newBuild {
		return nil
	}
	if !oldBuild || !newBuild || oldName != newName {
		return field.ErrorList{field.Forbidden(field.NewPath("metadata", "labels").Key(agentsv1alpha1.LabelTemplateName), "template name is immutable; existing templates cannot be adopted")}
	}
	var errs field.ErrorList
	// Only the template-name label, Spec, and status.artifacts are frozen.
	// Metadata stays mutable on complete and deleting templates: tag
	// assignment patches the template-tags annotation on Ready builds.
	complete := sandboxtemplate.IsSubmitted(old)
	if !equality.Semantic.DeepEqual(old.Spec, obj.Spec) {
		switch {
		case complete || old.DeletionTimestamp != nil:
			errs = append(errs, field.Forbidden(field.NewPath("spec"), "finalized or deleting template spec is immutable"))
		case !sandboxtemplate.IsSubmitted(obj):
			errs = append(errs, field.Forbidden(field.NewPath("spec"), "Draft spec can change only during finalization"))
		case !equality.Semantic.DeepEqual(containerResources(old.Spec.Template), containerResources(obj.Spec.Template)):
			errs = append(errs, field.Forbidden(field.NewPath("spec", "template", "spec", "containers"), "reserved resource envelope is immutable"))
		case !equality.Semantic.DeepEqual(old.Spec.Runtimes, obj.Spec.Runtimes):
			errs = append(errs, field.Forbidden(field.NewPath("spec", "runtimes"), "reserved runtimes are immutable"))
		}
	}
	if len(old.Status.Artifacts) > 0 && !equality.Semantic.DeepEqual(old.Status.Artifacts, obj.Status.Artifacts) {
		errs = append(errs, field.Forbidden(field.NewPath("status", "artifacts"), "artifact references are immutable"))
	}
	return errs
}

func containerResources(template *v1.PodTemplateSpec) map[string]v1.ResourceRequirements {
	resources := make(map[string]v1.ResourceRequirements)
	if template != nil {
		for _, container := range template.Spec.Containers {
			resources[container.Name] = container.Resources
		}
	}
	return resources
}

func validateDraftSpec(spec agentsv1alpha1.SandboxTemplateSpec) field.ErrorList {
	p := field.NewPath("spec")
	if spec.Template == nil {
		return field.ErrorList{field.Required(p.Child("template"), "template is required")}
	}
	var errs field.ErrorList
	validationSpec := spec
	validationSpec.Template = spec.Template.DeepCopy()
	for i, container := range spec.Template.Spec.Containers {
		containerPath := p.Child("template", "spec", "containers").Index(i)
		if containerHasWorkload(container) {
			errs = append(errs, field.Forbidden(containerPath, "Draft cannot contain build input"))
		}
		if err := validateDraftResources(container.Resources); err != nil {
			errs = append(errs, field.Invalid(containerPath.Child("resources"), container.Resources, err.Error()))
		}
		// Draft omits images, but the remaining Pod template must still be valid.
		validationSpec.Template.Spec.Containers[i].Image = "draft"
	}
	return append(errs, validateSandboxTemplateSpec(validationSpec, p)...)
}

// containerHasWorkload reports whether the container already
// carries the submitted workload.
func containerHasWorkload(container v1.Container) bool {
	return container.Image != "" ||
		len(container.Command) > 0 ||
		len(container.Args) > 0 ||
		len(container.Env) > 0
}

// validateDraftResources checks that CPU and memory requests and limits
// are positive and equal, returning an error message otherwise.
func validateDraftResources(resources v1.ResourceRequirements) error {
	for _, name := range []v1.ResourceName{v1.ResourceCPU, v1.ResourceMemory} {
		request, limit := resources.Requests[name], resources.Limits[name]
		if request.Sign() <= 0 || limit.Sign() <= 0 || !request.Equal(limit) {
			return fmt.Errorf("%s requests and limits must be positive and equal", name)
		}
	}
	return nil
}

func validateBuildOptions(spec agentsv1alpha1.SandboxTemplateSpec) field.ErrorList {
	var errs field.ErrorList
	if spec.Checkpoint != nil && spec.Checkpoint.Enable {
		if len(spec.PersistentContents) == 0 {
			errs = append(errs, field.Required(field.NewPath("spec", "persistentContents"), "artifact capture requires a non-empty scope"))
		}
		for i, content := range spec.PersistentContents {
			if content != agentsv1alpha1.PersistentContentFilesystem && content != agentsv1alpha1.PersistentContentMemory {
				errs = append(errs, field.NotSupported(field.NewPath("spec", "persistentContents").Index(i), content, []string{agentsv1alpha1.PersistentContentFilesystem, agentsv1alpha1.PersistentContentMemory}))
			}
		}
	}
	options := spec.BuildOptions
	if options == nil {
		return errs
	}
	p := field.NewPath("spec", "buildOptions")
	if options.StartCommand != nil {
		errs = append(errs, field.Forbidden(p.Child("startCommand"), "not supported"))
	}
	if options.ReadyCommand != nil {
		errs = append(errs, field.Forbidden(p.Child("readyCommand"), "not supported"))
	}
	if len(options.Steps) > 0 && (spec.Checkpoint == nil || !spec.Checkpoint.Enable) {
		errs = append(errs, field.Forbidden(field.NewPath("spec", "checkpoint"), "steps require artifact capture"))
	}
	for i, step := range options.Steps {
		stepPath := p.Child("steps").Index(i)
		if (step.Command == nil) == (step.Copy == nil) {
			errs = append(errs, field.Invalid(stepPath, nil, "exactly one of command or copy is required"))
		}
		if command := step.Command; command != nil {
			if strings.TrimSpace(command.Command) == "" {
				errs = append(errs, field.Required(stepPath.Child("command", "command"), "command is required"))
			}
			if command.Cwd != "" && !path.IsAbs(command.Cwd) {
				errs = append(errs, field.Invalid(stepPath.Child("command", "cwd"), command.Cwd, "must be an absolute path"))
			}
		}
		if copy := step.Copy; copy != nil {
			errs = append(errs, validateCopyStep(copy, stepPath)...)
		}
	}
	return errs
}

// validateCopyStep checks that the COPY source stays inside the build
// context, the destination is absolute, and the archive key is a
// 64-character lowercase hex digest.
func validateCopyStep(copy *agentsv1alpha1.TemplateBuildCopy, stepPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	if !templatebuild.ValidCopySource(copy.Src) {
		errs = append(errs, field.Invalid(stepPath.Child("copy", "src"), copy.Src, "must remain inside the build context"))
	}
	if !path.IsAbs(copy.Dest) {
		errs = append(errs, field.Invalid(stepPath.Child("copy", "dest"), copy.Dest, "must be an absolute path"))
	}
	if copy.FilesHash == "" {
		errs = append(errs, field.Required(stepPath.Child("copy", "filesHash"), "filesHash is required"))
	} else if !templatebuild.ValidFilesHash(copy.FilesHash) {
		errs = append(errs, field.Invalid(stepPath.Child("copy", "filesHash"), copy.FilesHash, "must be a 64-character lowercase hex digest"))
	}
	return errs
}

// validateTemplateName ensures the name fits a label value, because sandbox
// delivery copies it into the LabelSandboxTemplate label. Create-only: names
// are immutable, so existing longer-named templates stay updatable.
// generateName requests arrive with the final name already populated: the
// apiserver generates it before validating admission.
func validateTemplateName(name string, fldPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	for _, msg := range utilvalidation.IsValidLabelValue(name) {
		errs = append(errs, field.Invalid(fldPath, name, msg+"; the name is used as the value of the "+agentsv1alpha1.LabelSandboxTemplate+" label on sandboxes"))
	}
	return errs
}

func validateSandboxTemplateMetadata(metadata metav1.ObjectMeta, fldPath *field.Path) field.ErrorList {
	var errList field.ErrorList
	errList = append(errList, validation.ValidateObjectMeta(&metadata, true, validation.NameIsDNSSubdomain, fldPath)...)
	if name, build := metadata.Labels[agentsv1alpha1.LabelTemplateName]; build {
		namePath := fldPath.Child("labels").Key(agentsv1alpha1.LabelTemplateName)
		for _, message := range utilvalidation.IsDNS1123Label(name) {
			errList = append(errList, field.Invalid(namePath, name, message))
		}
		if name == "tags" {
			errList = append(errList, field.Invalid(namePath, name, "name is reserved"))
		}
	}
	return errList
}

func validateLabelsAndAnnotations(metadata metav1.ObjectMeta, fldPath *field.Path) field.ErrorList {
	var errList field.ErrorList
	labelFld := fldPath.Child("labels")
	for k := range metadata.Labels {
		if strings.HasPrefix(k, agentsv1alpha1.E2BPrefix) {
			errList = append(errList, field.Invalid(labelFld.Key(k), k, "label cannot start with "+agentsv1alpha1.E2BPrefix))
		}
	}
	annoFld := fldPath.Child("annotations")
	for k := range metadata.Annotations {
		if strings.HasPrefix(k, agentsv1alpha1.E2BPrefix) {
			errList = append(errList, field.Invalid(annoFld.Key(k), k, "annotation cannot start with "+agentsv1alpha1.E2BPrefix))
		}
	}
	return errList
}

// A template used to create Sandboxes directly must satisfy the same
// Reclaim constraints as a SandboxSet.
func validateTemplateReclaim(spec agentsv1alpha1.SandboxTemplateSpec, fldPath *field.Path) field.ErrorList {
	return webhookutils.ValidateReclaimPauseStrategy(spec.PauseStrategy,
		len(spec.VolumeClaimTemplates), spec.Template, spec.PersistentContents, fldPath)
}

func validateSandboxTemplateSpec(spec agentsv1alpha1.SandboxTemplateSpec, fldPath *field.Path) field.ErrorList {
	var errList field.ErrorList
	errList = append(errList, autopause.ValidateProbes(spec.Probes, fldPath.Child("probes"))...)
	errList = append(errList, autopause.ValidateAutoPausePolicy(spec.AutoPausePolicy, spec.Probes, fldPath.Child("autoPausePolicy"))...)
	errList = append(errList, validateTemplateReclaim(spec, fldPath)...)
	if spec.Template == nil {
		return append(errList, field.Required(fldPath.Child("template"), "template is required"))
	}
	errList = append(errList, validateLabelsAndAnnotations(spec.Template.ObjectMeta, fldPath.Child("template"))...)
	errList = append(errList, validateSandboxPodTemplateSpec(spec, fldPath)...)
	return errList
}

func validateSandboxPodTemplateSpec(spec agentsv1alpha1.SandboxTemplateSpec, fldPath *field.Path) field.ErrorList {
	errList := field.ErrorList{}
	template := spec.Template.DeepCopy()
	coreTemplate := &core.PodTemplateSpec{}
	if len(spec.VolumeClaimTemplates) != 0 {
		errList = append(errList, webhookutils.ValidateVolumeClaimTemplateMounts(spec.Template, spec.VolumeClaimTemplates, fldPath)...)
		webhookutils.AppendVolumeClaimTemplateVolumes(template, spec.VolumeClaimTemplates)
	}
	if err := corev1.Convert_v1_PodTemplateSpec_To_core_PodTemplateSpec(template, coreTemplate, nil); err != nil {
		errList = append(errList, field.Invalid(fldPath.Child("template"), spec.Template, fmt.Sprintf("Convert_v1_PodTemplateSpec_To_core_PodTemplateSpec failed: %v", err)))
		return errList
	}
	errList = append(errList, corevalidation.ValidatePodTemplateSpec(coreTemplate, fldPath.Child("template"), webhookutils.DefaultPodValidationOptions)...)
	return errList
}

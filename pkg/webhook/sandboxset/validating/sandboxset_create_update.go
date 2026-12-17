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
	"regexp"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/kubernetes/pkg/apis/core"
	corev1conv "k8s.io/kubernetes/pkg/apis/core/v1"
	corevalidation "k8s.io/kubernetes/pkg/apis/core/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/autopause"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
	webhookutils "github.com/openkruise/agents/pkg/webhook/utils"
)

type SandboxSetValidatingHandler struct {
	Client    client.Client
	APIReader client.Reader
	Decoder   admission.Decoder
}

// +kubebuilder:webhook:path=/validate-sandboxset,mutating=false,failurePolicy=fail,sideEffects=None,admissionReviewVersions=v1;v1beta1,groups=agents.kruise.io,resources=sandboxsets,verbs=create;update,versions=v1alpha1,name=v-sbs.kb.io

func (h *SandboxSetValidatingHandler) Path() string {
	return "/validate-sandboxset"
}

func (h *SandboxSetValidatingHandler) Enabled() bool {
	return true
}

func (h *SandboxSetValidatingHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	obj := &agentsv1alpha1.SandboxSet{}
	err := h.Decoder.Decode(req, obj)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	var errList field.ErrorList
	errList = append(errList, validateSandboxSetMetadata(obj.ObjectMeta, field.NewPath("metadata"))...)
	errList = append(errList, validateSandboxSetSpec(obj.Spec, field.NewPath("spec"))...)
	templateRefChanged := true
	reclaimNewlyEnabled := false
	reclaim := obj.Spec.PauseStrategy != nil && obj.Spec.PauseStrategy.Type == agentsv1alpha1.PauseStrategyReclaim
	startupInputsChanged := req.Operation == admissionv1.Create
	if req.Operation == admissionv1.Update {
		old := &agentsv1alpha1.SandboxSet{}
		if err := h.Decoder.DecodeRaw(req.OldObject, old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		templateRefChanged = !equality.Semantic.DeepEqual(old.Spec.TemplateRef, obj.Spec.TemplateRef)
		// Enabling Reclaim also changes volume compatibility for an existing reference.
		reclaimNewlyEnabled = reclaim && (old.Spec.PauseStrategy == nil ||
			old.Spec.PauseStrategy.Type != agentsv1alpha1.PauseStrategyReclaim)
		startupInputsChanged = templateRefChanged || old.Spec.StartupMode != obj.Spec.StartupMode || !equality.Semantic.DeepEqual(old.Spec.Runtimes, obj.Spec.Runtimes)
	}
	if len(errList) > 0 {
		return admission.Errored(http.StatusUnprocessableEntity, errList.ToAggregate())
	}
	// Occupancy is a creation-time concern: names are immutable, so re-checking
	// an acknowledged pool on UPDATE would turn the create-time name race into
	// a permanent 409 lockout. Names that are not valid label values can never
	// equal the template-name label (DNS1123 label, <=63 chars), so the List is
	// skipped for them entirely.
	if req.Operation == admissionv1.Create && len(utilvalidation.IsValidLabelValue(obj.Name)) == 0 {
		versions := &agentsv1alpha1.SandboxTemplateList{}
		if err := h.Client.List(ctx, versions, client.InNamespace(obj.Namespace), client.MatchingFields{fieldindex.IndexNameForTemplateName: obj.Name}); err != nil {
			if !meta.IsNoMatchError(err) {
				return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("check pool name: %w", err))
			}
		} else if len(versions.Items) > 0 {
			return admission.Errored(http.StatusConflict, fmt.Errorf("name %q is occupied by template Builds", obj.Name))
		}
	}
	checkDeferred := startupInputsChanged && obj.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred && obj.Spec.Template == nil
	checkReclaim := reclaim && (templateRefChanged || reclaimNewlyEnabled)
	return h.validateReferencedTemplate(ctx, obj, checkDeferred, templateRefChanged, checkReclaim)
}

func (h *SandboxSetValidatingHandler) validateReferencedTemplate(ctx context.Context, obj *agentsv1alpha1.SandboxSet, checkDeferred, checkBinding, checkReclaim bool) admission.Response {
	// Unrelated updates must not depend on an already-bound template still existing.
	if obj.Spec.TemplateRef == nil || (!checkDeferred && !checkBinding && !checkReclaim) {
		return admission.Allowed("")
	}
	template := &agentsv1alpha1.SandboxTemplate{}
	key := client.ObjectKey{Namespace: obj.Namespace, Name: obj.Spec.TemplateRef.Name}
	var err error
	if checkDeferred && h.APIReader != nil {
		// Validating Deferred startup requires the template contents. A newly
		// created template may not have reached the cache yet.
		err = utils.GetFromInformerOrApiServer(ctx, template, key, h.Client, h.APIReader)
	} else {
		// Preserve the cache-only behavior of the ordinary binding guard.
		err = h.Client.Get(ctx, key, template)
	}
	refPath := field.NewPath("spec", "templateRef")
	if err != nil {
		switch {
		case !checkDeferred && (apierrors.IsNotFound(err) || meta.IsNoMatchError(err)):
			return admission.Allowed("")
		case apierrors.IsNotFound(err):
			return admission.Errored(http.StatusUnprocessableEntity, field.Invalid(refPath, key.Name, err.Error()))
		default:
			return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("read referenced template: %w", err))
		}
	}
	if checkReclaim && utils.PodTemplateHasPVC(template.Spec.Template) {
		return admission.Errored(http.StatusUnprocessableEntity, field.Forbidden(refPath,
			"pauseStrategy.type=Reclaim cannot use a template with PVC volumes"))
	}
	if checkDeferred {
		if errs := validateReferencedDeferredStartup(obj, template, refPath); len(errs) > 0 {
			return admission.Errored(http.StatusUnprocessableEntity, errs.ToAggregate())
		}
	}
	if checkBinding {
		// An existing binding can still be managed while its Version is not
		// Ready or is being deleted. Only apply this guard to new bindings;
		// controller validation is the steady-state backstop for /scale.
		if sandboxtemplate.IsBuildVersion(template) {
			if template.DeletionTimestamp != nil || !sandboxtemplate.IsStaticReady(template) {
				return admission.Errored(http.StatusUnprocessableEntity, field.Forbidden(refPath, "only Ready static Versions can be referenced"))
			}
		} else if template.DeletionTimestamp != nil {
			return admission.Errored(http.StatusUnprocessableEntity, field.Forbidden(refPath, "referenced template is being deleted"))
		}
	}
	return admission.Allowed("")
}

func validateReferencedDeferredStartup(obj *agentsv1alpha1.SandboxSet, template *agentsv1alpha1.SandboxTemplate, refPath *field.Path) field.ErrorList {
	errs := sidecarutils.ValidateDeferredStartup(obj.Spec.StartupMode, obj.Spec.Runtimes, template.Spec.Template, field.NewPath("spec"))
	for _, err := range errs {
		// Referenced template fields are not present in the admitted pool.
		if err.Field == "spec.template" || strings.HasPrefix(err.Field, "spec.template.") {
			err.Detail = fmt.Sprintf("referenced SandboxTemplate %s/%s, field %s: %s", template.Namespace, template.Name, err.Field, err.Detail)
			err.Field = refPath.String()
		}
	}
	return errs
}

func validateSandboxSetMetadata(metadata metav1.ObjectMeta, fldPath *field.Path) field.ErrorList {
	var errList field.ErrorList
	errList = append(errList, validation.ValidateObjectMeta(&metadata, true, validation.NameIsDNSSubdomain, fldPath)...)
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

func validateSandboxSetSpec(spec agentsv1alpha1.SandboxSetSpec, fldPath *field.Path) field.ErrorList {
	var errList field.ErrorList
	if spec.Replicas < 0 {
		errList = append(errList, field.Invalid(fldPath.Child("replicas"), spec.Replicas, "replicas cannot be negative"))
	}

	if spec.TemplateRef != nil && spec.EmbeddedSandboxTemplate.Template != nil {
		errList = append(errList, field.Invalid(fldPath.Child("templateRef"), spec.TemplateRef, "templateRef and podtemplate is mutual exclusive"))
	}

	if spec.EmbeddedSandboxTemplate.Template != nil {
		errList = append(errList, sidecarutils.ValidateDeferredStartup(spec.StartupMode, spec.Runtimes, spec.Template, fldPath)...)
		errList = append(errList, validateLabelsAndAnnotations(spec.Template.ObjectMeta, fldPath.Child("template"))...)
		errList = append(errList, validateSandboxSetPodTemplateSpec(spec, fldPath)...)
	}

	errList = append(errList,
		validateMaxUnavailable(spec.ScaleStrategy.MaxUnavailable, fldPath.Child("scaleStrategy.maxUnavailable"))...)
	errList = append(errList,
		validateMaxUnavailable(spec.UpdateStrategy.MaxUnavailable, fldPath.Child("updateStrategy.maxUnavailable"))...)

	errList = append(errList, autopause.ValidateProbes(spec.Probes, fldPath.Child("probes"))...)
	errList = append(errList, autopause.ValidateAutoPausePolicy(spec.AutoPausePolicy, spec.Probes, fldPath.Child("autoPausePolicy"))...)

	// A Reclaim pool is defined here, so the combinations it cannot honor are
	// rejected here rather than later, when every Sandbox the pool creates fails
	// its own admission.
	errList = append(errList, webhookutils.ValidateReclaimPauseStrategy(spec.PauseStrategy,
		len(spec.VolumeClaimTemplates), spec.Template, spec.PersistentContents, fldPath)...)

	return errList
}

// maxUnavailablePercentPattern matches percentage strings such as "70%". A
// leading sign, decimals, or extra whitespace are rejected so both the
// controller and defaulter can rely on a normalized form.
var maxUnavailablePercentPattern = regexp.MustCompile(`^([0-9]+)%$`)

// validateMaxUnavailable enforces that maxUnavailable is either a non-negative
// integer or a percentage string in the closed range [0%, 100%]. With this in
// place the controller can call intstr helpers without an error branch, so
// runtime spec validation and event emission can be removed.
func validateMaxUnavailable(v *intstrutil.IntOrString, fldPath *field.Path) field.ErrorList {
	if v == nil {
		return nil
	}
	var errList field.ErrorList
	switch v.Type {
	case intstrutil.Int:
		if v.IntVal < 0 {
			errList = append(errList, field.Invalid(fldPath, v.IntVal, "must be >= 0"))
		}
	case intstrutil.String:
		matches := maxUnavailablePercentPattern.FindStringSubmatch(v.StrVal)
		if matches == nil {
			errList = append(errList, field.Invalid(fldPath, v.StrVal,
				`must be a percentage in the form "<number>%" (e.g. "20%")`))
			return errList
		}
		percent, err := strconv.Atoi(matches[1])
		if err != nil || percent > 100 {
			errList = append(errList, field.Invalid(fldPath, v.StrVal, "must be within [0%, 100%]"))
		}
	default:
		errList = append(errList, field.Invalid(fldPath, v, "unsupported IntOrString type"))
	}
	return errList
}

func validateSandboxSetPodTemplateSpec(spec agentsv1alpha1.SandboxSetSpec, fldPath *field.Path) field.ErrorList {
	errList := field.ErrorList{}
	template := spec.Template.DeepCopy()
	coreTemplate := &core.PodTemplateSpec{}

	if len(spec.VolumeClaimTemplates) != 0 {
		errList = append(errList, webhookutils.ValidateVolumeClaimTemplateMounts(spec.Template, spec.VolumeClaimTemplates, fldPath)...)
		webhookutils.AppendVolumeClaimTemplateVolumes(template, spec.VolumeClaimTemplates)
	}
	if err := corev1conv.Convert_v1_PodTemplateSpec_To_core_PodTemplateSpec(template, coreTemplate, nil); err != nil {
		errList = append(errList, field.Invalid(fldPath.Child("template"), spec.Template, fmt.Sprintf("Convert_v1_PodTemplateSpec_To_core_PodTemplateSpec failed: %v", err)))
		return errList
	}
	errList = append(errList, corevalidation.ValidatePodTemplateSpec(coreTemplate, fldPath.Child("template"), webhookutils.DefaultPodValidationOptions)...)
	return errList
}

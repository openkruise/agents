/*
Copyright 2025.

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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

// SandboxUpdateOpsValidatingHandler handles validation for SandboxUpdateOps resources.
type SandboxUpdateOpsValidatingHandler struct {
	Client  client.Client
	Decoder admission.Decoder
}

// +kubebuilder:webhook:path=/validate-sandboxupdateops,mutating=false,failurePolicy=fail,sideEffects=None,admissionReviewVersions=v1;v1beta1,groups=agents.kruise.io,resources=sandboxupdateops,verbs=create;update,versions=v1alpha1,name=v-suo.kb.io

func (h *SandboxUpdateOpsValidatingHandler) Path() string {
	return "/validate-sandboxupdateops"
}

func (h *SandboxUpdateOpsValidatingHandler) Enabled() bool {
	return true
}

func (h *SandboxUpdateOpsValidatingHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	obj := &agentsv1alpha1.SandboxUpdateOps{}
	if err := h.Decoder.Decode(req, obj); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	switch req.Operation {
	case admissionv1.Create:
		return h.handleCreate(ctx, obj)
	case admissionv1.Update:
		return h.handleUpdate(req, obj)
	default:
		return admission.Allowed("")
	}
}

func (h *SandboxUpdateOpsValidatingHandler) handleCreate(ctx context.Context, obj *agentsv1alpha1.SandboxUpdateOps) admission.Response {
	var errList field.ErrorList
	specPath := field.NewPath("spec")

	// 1. Validate Selector is non-empty and valid
	if obj.Spec.Selector == nil {
		errList = append(errList, field.Required(specPath.Child("selector"), "selector is required"))
	} else {
		if _, err := metav1.LabelSelectorAsSelector(obj.Spec.Selector); err != nil {
			errList = append(errList, field.Invalid(specPath.Child("selector"), obj.Spec.Selector, err.Error()))
		}
	}

	// 2. Validate Lifecycle configuration
	if obj.Spec.Lifecycle != nil {
		lifecyclePath := specPath.Child("lifecycle")
		if obj.Spec.Lifecycle.PrePause != nil && obj.Spec.Lifecycle.PrePause.Exec == nil {
			errList = append(errList, field.Required(lifecyclePath.Child("prePause", "exec"), "exec is required when prePause is specified"))
		}
		if obj.Spec.Lifecycle.PostResume != nil && obj.Spec.Lifecycle.PostResume.Exec == nil {
			errList = append(errList, field.Required(lifecyclePath.Child("postResume", "exec"), "exec is required when postResume is specified"))
		}
		if obj.Spec.Lifecycle.PreUpgrade != nil && obj.Spec.Lifecycle.PreUpgrade.Exec == nil {
			errList = append(errList, field.Required(lifecyclePath.Child("preUpgrade", "exec"), "exec is required when preUpgrade is specified"))
		}
		if obj.Spec.Lifecycle.PostUpgrade != nil && obj.Spec.Lifecycle.PostUpgrade.Exec == nil {
			errList = append(errList, field.Required(lifecyclePath.Child("postUpgrade", "exec"), "exec is required when postUpgrade is specified"))
		}
	}

	// 3. Validate the update strategy: maxUnavailable, installer presence, and the
	// no-image-change rule for strategies that preserve the writable layer.
	errList = append(errList, h.validateUpdateStrategy(obj, specPath)...)

	// 4. Check for active (non-terminal) SandboxUpdateOps in the same namespace
	opsList := &agentsv1alpha1.SandboxUpdateOpsList{}
	if err := h.Client.List(ctx, opsList, client.InNamespace(obj.Namespace)); err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	for i := range opsList.Items {
		existing := &opsList.Items[i]
		if existing.Name == obj.Name {
			continue
		}
		if existing.Status.Phase != agentsv1alpha1.SandboxUpdateOpsCompleted &&
			existing.Status.Phase != agentsv1alpha1.SandboxUpdateOpsFailed {
			errList = append(errList, field.Forbidden(specPath, "there is an active SandboxUpdateOps in the same namespace: "+existing.Name))
			break
		}
	}

	if len(errList) > 0 {
		return admission.Errored(http.StatusUnprocessableEntity, errList.ToAggregate())
	}
	return admission.Allowed("")
}

// maxUnavailablePercentPattern matches unsigned integer percentage strings such as "50%".
// Leading signs, decimals, and whitespace are rejected so values stay within [0%, 100%].
var maxUnavailablePercentPattern = regexp.MustCompile(`^([0-9]+)%$`)

// validateUpdateStrategy validates maxUnavailable, installer configuration, and strategy-specific patch restrictions.
func (h *SandboxUpdateOpsValidatingHandler) validateUpdateStrategy(obj *agentsv1alpha1.SandboxUpdateOps, specPath *field.Path) field.ErrorList {
	var errList field.ErrorList
	strategy := obj.Spec.UpdateStrategy
	strategyPath := specPath.Child("updateStrategy")

	errList = append(errList, validateMaxUnavailable(strategy.MaxUnavailable, strategyPath.Child("maxUnavailable"))...)

	if strategy.PatchVersion != "" {
		for _, msg := range validation.IsValidLabelValue(strategy.PatchVersion) {
			errList = append(errList, field.Invalid(strategyPath.Child("patchVersion"), strategy.PatchVersion, msg))
		}
	}
	if strategy.Type == agentsv1alpha1.SandboxUpdateOpsStrategyInstallerUpdate {
		if strategy.PatchVersion == "" {
			errList = append(errList, field.Required(strategyPath.Child("patchVersion"), "patchVersion is required when updateStrategy.type is InstallerUpdate"))
		}
		if strategy.Installer == nil {
			errList = append(errList, field.Required(strategyPath.Child("installer"), "installer is required when updateStrategy.type is InstallerUpdate"))
		} else {
			errList = append(errList, validateInstallerSpec(strategy.Installer, strategyPath.Child("installer"))...)
		}
	} else if strategy.Installer != nil {
		errList = append(errList, field.Forbidden(strategyPath.Child("installer"), "installer is only allowed when updateStrategy.type is InstallerUpdate"))
	}

	if (strategy.Type == agentsv1alpha1.SandboxUpdateOpsStrategyCheckpointRestore ||
		strategy.Type == agentsv1alpha1.SandboxUpdateOpsStrategyInstallerUpdate) && len(obj.Spec.Patch.Raw) > 0 {
		patchTmpl := &corev1.PodTemplateSpec{}
		if err := json.Unmarshal(obj.Spec.Patch.Raw, patchTmpl); err != nil {
			errList = append(errList, field.Invalid(specPath.Child("patch"), obj.Spec.Patch, "failed to parse patch as PodTemplateSpec: "+err.Error()))
		} else if strategy.Type == agentsv1alpha1.SandboxUpdateOpsStrategyInstallerUpdate {
			errList = append(errList, validateInstallerTemplatePatch(obj.Spec.Patch.Raw, specPath.Child("patch"))...)
		} else if msg := validateNoImageChange(patchTmpl, strategy.Type); msg != "" {
			errList = append(errList, field.Forbidden(specPath.Child("patch"), msg))
		}
	}

	return errList
}

// validateMaxUnavailable ensures maxUnavailable is a non-negative integer or a
// percentage within [0%, 100%]. Zero remains valid for compatibility with
// controller fallback semantics in calculateMaxUnavailable.
func validateMaxUnavailable(v *intstrutil.IntOrString, fldPath *field.Path) field.ErrorList {
	if v == nil {
		return nil
	}
	var errList field.ErrorList
	switch v.Type {
	case intstrutil.Int:
		if v.IntVal < 0 {
			errList = append(errList, field.Invalid(fldPath, v.IntVal, "maxUnavailable is invalid: must be >= 0"))
		}
	case intstrutil.String:
		matches := maxUnavailablePercentPattern.FindStringSubmatch(v.StrVal)
		if matches == nil {
			errList = append(errList, field.Invalid(fldPath, v.StrVal,
				`maxUnavailable is invalid: must be a percentage in the form "<number>%" (e.g. "20%")`))
			return errList
		}
		percent, err := strconv.Atoi(matches[1])
		if err != nil || percent > 100 {
			errList = append(errList, field.Invalid(fldPath, v.StrVal, "maxUnavailable is invalid: percentage must be within [0%, 100%]"))
		}
	default:
		errList = append(errList, field.Invalid(fldPath, v, "maxUnavailable is invalid: unsupported IntOrString type"))
	}
	return errList
}

func validateInstallerTemplatePatch(raw []byte, path *field.Path) field.ErrorList {
	var patch map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &patch); err != nil {
		return field.ErrorList{field.Invalid(path, string(raw), "failed to parse metadata-only template patch: "+err.Error())}
	}
	if patch == nil {
		return field.ErrorList{field.Invalid(path, string(raw), "template patch must be an object")}
	}
	var errList field.ErrorList
	for key, fields := range patch {
		if key == "metadata" {
			if fields == nil {
				errList = append(errList, field.Forbidden(path.Child(key), "InstallerUpdate does not support metadata deletion or replacement"))
				continue
			}
			for name, value := range fields {
				if name == "creationTimestamp" && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
					continue
				}
				if name != "labels" && name != "annotations" {
					errList = append(errList, field.Forbidden(path.Child(key, name), "InstallerUpdate only supports template labels and annotations"))
					continue
				}
				var entries map[string]*string
				if err := json.Unmarshal(value, &entries); err != nil {
					errList = append(errList, field.Invalid(path.Child(key, name), string(value), err.Error()))
					continue
				}
				// Pod metadata synchronization is additive and cannot apply template removals.
				if entries == nil {
					errList = append(errList, field.Forbidden(path.Child(key, name), "InstallerUpdate does not support metadata deletion or replacement"))
				}
				for entry, entryValue := range entries {
					if entryValue == nil || strings.HasPrefix(entry, "$") {
						errList = append(errList, field.Forbidden(path.Child(key, name).Key(entry), "InstallerUpdate does not support metadata deletion or replacement"))
					}
				}
			}
			continue
		}
		// A marshaled metadata-only PodTemplateSpec carries an empty spec with containers:null.
		if key == "spec" && fields != nil && (len(fields) == 0 ||
			(len(fields) == 1 && bytes.Equal(bytes.TrimSpace(fields["containers"]), []byte("null")))) {
			continue
		}
		errList = append(errList, field.Forbidden(path.Child(key), "InstallerUpdate only supports metadata-only template patches"))
	}
	return errList
}

// validateInstallerSpec validates the fields of an installer configuration.
func validateInstallerSpec(installer *agentsv1alpha1.InstallerSpec, path *field.Path) field.ErrorList {
	var errList field.ErrorList

	if installer.Image == "" {
		errList = append(errList, field.Required(path.Child("image"), "installer.image is required"))
	}
	for i, cmd := range installer.Command {
		if cmd == "" {
			errList = append(errList, field.Invalid(path.Child("command").Index(i), cmd, "command elements must be non-empty"))
		}
	}
	if installer.TimeoutSeconds != nil && *installer.TimeoutSeconds < 1 {
		errList = append(errList, field.Invalid(path.Child("timeoutSeconds"), *installer.TimeoutSeconds, "timeoutSeconds must be positive"))
	}
	for _, env := range installer.Env {
		if strings.HasPrefix(env.Name, "SANDBOX_INSTALLER_") {
			errList = append(errList, field.Forbidden(path.Child("env").Key(env.Name), "env names with the SANDBOX_INSTALLER_ prefix are reserved for the controller"))
		}
	}
	if installer.SecurityContext != nil && installer.SecurityContext.Privileged != nil && *installer.SecurityContext.Privileged {
		errList = append(errList, field.Forbidden(path.Child("securityContext", "privileged"), "privileged installer containers are not allowed"))
	}

	return errList
}

// validateNoImageChange checks whether the given patch template modifies any container
// or init container image. Returns a non-empty string describing the violation if found.
func validateNoImageChange(tmpl *corev1.PodTemplateSpec, strategyType agentsv1alpha1.SandboxUpdateOpsStrategyType) string {
	for _, c := range tmpl.Spec.Containers {
		if c.Image != "" {
			return fmt.Sprintf("%s strategy does not support modifying container images (container %q)", strategyType, c.Name)
		}
	}
	for _, c := range tmpl.Spec.InitContainers {
		if c.Image != "" {
			return fmt.Sprintf("%s strategy does not support modifying init container images (container %q)", strategyType, c.Name)
		}
	}
	return ""
}

func (h *SandboxUpdateOpsValidatingHandler) handleUpdate(req admission.Request, newObj *agentsv1alpha1.SandboxUpdateOps) admission.Response {
	oldObj := &agentsv1alpha1.SandboxUpdateOps{}
	if err := h.Decoder.DecodeRaw(req.OldObject, oldObj); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	var errList field.ErrorList
	specPath := field.NewPath("spec")

	// Only allow changes to UpdateStrategy, Paused, and StateFilter
	if !reflect.DeepEqual(oldObj.Spec.Selector, newObj.Spec.Selector) {
		errList = append(errList, field.Forbidden(specPath.Child("selector"), "selector is immutable"))
	}
	if !reflect.DeepEqual(oldObj.Spec.Patch, newObj.Spec.Patch) {
		errList = append(errList, field.Forbidden(specPath.Child("patch"), "patch is immutable"))
	}
	if !reflect.DeepEqual(oldObj.Spec.Lifecycle, newObj.Spec.Lifecycle) {
		errList = append(errList, field.Forbidden(specPath.Child("lifecycle"), "lifecycle is immutable"))
	}
	if !reflect.DeepEqual(oldObj.Spec.UpdateStrategy.Installer, newObj.Spec.UpdateStrategy.Installer) {
		errList = append(errList, field.Forbidden(specPath.Child("updateStrategy", "installer"), "installer is immutable"))
	}
	if oldObj.Spec.UpdateStrategy.PatchVersion != newObj.Spec.UpdateStrategy.PatchVersion {
		errList = append(errList, field.Forbidden(specPath.Child("updateStrategy", "patchVersion"), "patchVersion is immutable"))
	}

	// Recreate and CheckpointRestore both replace the Pod, so switching between
	// them mid-flight is tolerated as before. InplaceUpdate instead drives the
	// sandbox through the in-place upgrade lifecycle, and already-patched
	// sandboxes would follow a different mechanism from unpatched ones, so any
	// switch to or from it is rejected.
	oldType, newType := oldObj.Spec.UpdateStrategy.Type, newObj.Spec.UpdateStrategy.Type
	if oldType != newType &&
		(oldType == agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate || newType == agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate) {
		errList = append(errList, field.Forbidden(specPath.Child("updateStrategy", "type"), "updateStrategy.type cannot be changed to or from InplaceUpdate"))
	}

	// updateStrategy.type stays mutable, so the strategy-level rules must hold
	// on update as well.
	errList = append(errList, h.validateUpdateStrategy(newObj, specPath)...)

	if len(errList) > 0 {
		return admission.Errored(http.StatusUnprocessableEntity, errList.ToAggregate())
	}
	return admission.Allowed("")
}

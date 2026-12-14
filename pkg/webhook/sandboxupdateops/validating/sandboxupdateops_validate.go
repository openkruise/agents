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
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	kjson "sigs.k8s.io/json"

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

	// 2. Validate MaxUnavailable if specified
	if obj.Spec.UpdateStrategy.MaxUnavailable != nil {
		if _, err := intstrutil.GetScaledValueFromIntOrPercent(
			intstrutil.ValueOrDefault(obj.Spec.UpdateStrategy.MaxUnavailable, intstrutil.FromInt(0)), 100, true); err != nil {
			errList = append(errList, field.Invalid(specPath.Child("updateStrategy", "maxUnavailable"), obj.Spec.UpdateStrategy.MaxUnavailable, "maxUnavailable is invalid"))
		}
	}

	// 3. Validate Lifecycle configuration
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

	// 4. Validate the patch itself. The controller applies it to every selected
	// sandbox's PodTemplateSpec, so a patch that cannot be applied fails on every
	// reconcile and keeps the ops in Updating, and an unknown or misplaced field
	// is silently dropped and the ops completes without changing anything.
	if len(obj.Spec.Patch.Raw) > 0 {
		if err := validateTemplatePatch(obj.Spec.Patch.Raw); err != nil {
			errList = append(errList, field.Invalid(specPath.Child("patch"), field.OmitValueType{},
				"patch must be a strategic merge patch of the sandbox spec.template (a PodTemplateSpec), field paths are relative to spec.patch: "+err.Error()))
		}
	}

	// 5. Validate the update strategy: installer presence and the
	// no-image-change rule for strategies that preserve the writable layer.
	errList = append(errList, h.validateUpdateStrategy(obj, specPath)...)

	// 6. Check for active (non-terminal) SandboxUpdateOps in the same namespace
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

// validateUpdateStrategy validates the installer configuration and strategy-specific patch restrictions.
func (h *SandboxUpdateOpsValidatingHandler) validateUpdateStrategy(obj *agentsv1alpha1.SandboxUpdateOps, specPath *field.Path) field.ErrorList {
	var errList field.ErrorList
	strategy := obj.Spec.UpdateStrategy
	strategyPath := specPath.Child("updateStrategy")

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

// validateTemplatePatch checks that raw is a strategic merge patch of a
// PodTemplateSpec, which is how the controller applies it to each sandbox's
// spec.template.
//
// The patch fields, with the values of list directives added to their lists,
// must decode into a PodTemplateSpec with no unknown fields and no type
// mismatches. Field names are matched case sensitively, as the API server
// does. The controller decodes the merged template without regard to case, so
// a field such as "Image" is ignored when the template already has "image" and
// is applied otherwise.
//
// The patch must then apply cleanly onto its own directive-free copy. Unlike
// an empty template, that copy contains every list the patch touches, so the
// strategic merge checks list elements, merge keys and directives here instead
// of failing on every reconcile.
func validateTemplatePatch(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var patch interface{}
	if err := dec.Decode(&patch); err != nil {
		return err
	}
	if _, ok := patch.(map[string]interface{}); !ok {
		return fmt.Errorf("patch must be a JSON object")
	}
	if err := checkPatchValues(patch, ""); err != nil {
		return err
	}

	typed, err := json.Marshal(copyPatch(patch, appendDirectiveValues))
	if err != nil {
		return err
	}
	strictErrs, err := kjson.UnmarshalStrict(typed, &corev1.PodTemplateSpec{})
	if err != nil {
		return err
	}
	if len(strictErrs) > 0 {
		msgs := make([]string, 0, len(strictErrs))
		for _, e := range strictErrs {
			msgs = append(msgs, e.Error())
		}
		return errors.New(strings.Join(msgs, "; "))
	}

	original, err := json.Marshal(copyPatch(patch, fillMissingLists))
	if err != nil {
		return err
	}
	return tryStrategicMerge(original, raw)
}

// tryStrategicMerge applies patch onto original as the controller does. The
// strategic merge can panic on malformed directive values. The known cases
// are rejected earlier by checkPatchValues; a panic from any other input is
// reported as an invalid patch instead of failing the admission request.
func tryStrategicMerge(original, patch []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cannot apply patch: %v", r)
		}
	}()
	_, err = strategicpatch.StrategicMergePatch(original, patch, &corev1.PodTemplateSpec{})
	return err
}

// checkPatchValues rejects values that the strategic merge cannot handle
// safely, and reports the first one in key order:
//   - No PodTemplateSpec list accepts a null element, and the strategic merge
//     panics on a list that starts with null.
//   - $retainKeys must list field names. The strategic merge panics on other
//     values.
//   - $deleteFromPrimitiveList removes scalar values. Given objects, the
//     strategic merge merges them into the list instead, which would bypass
//     the checks on list fields.
func checkPatchValues(v interface{}, path string) error {
	switch t := v.(type) {
	case map[string]interface{}:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			val := t[k]
			p := strings.TrimPrefix(path+"."+k, ".")
			switch {
			case k == "$retainKeys":
				if err := checkList(val, p, func(item interface{}) bool {
					_, ok := item.(string)
					return ok
				}, "a string"); err != nil {
					return err
				}
			case strings.HasPrefix(k, deleteFromPrimitiveListPrefix):
				if err := checkList(val, p, func(item interface{}) bool {
					switch item.(type) {
					case string, json.Number, bool:
						return true
					}
					return false
				}, "a string, number or boolean"); err != nil {
					return err
				}
			}
			if err := checkPatchValues(val, p); err != nil {
				return err
			}
		}
	case []interface{}:
		for i, val := range t {
			p := fmt.Sprintf("%s[%d]", path, i)
			if val == nil {
				return fmt.Errorf("%s: list element must not be null", p)
			}
			if err := checkPatchValues(val, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkList(v interface{}, path string, valid func(interface{}) bool, want string) error {
	list, ok := v.([]interface{})
	if !ok {
		return fmt.Errorf("%s: must be a list", path)
	}
	for i, item := range list {
		if !valid(item) {
			return fmt.Errorf("%s[%d]: must be %s", path, i, want)
		}
	}
	return nil
}

const (
	setElementOrderPrefix         = "$setElementOrder/"
	deleteFromPrimitiveListPrefix = "$deleteFromPrimitiveList/"
)

// copyMode tells copyPatch what to do with the values of the list directives
// $setElementOrder/<list> and $deleteFromPrimitiveList/<list>.
type copyMode int

const (
	// fillMissingLists puts the values under the list's name when the patch
	// does not carry that list, so the strategic merge checks the directives
	// as it would against a sandbox template that has the list.
	fillMissingLists copyMode = iota
	// appendDirectiveValues adds the values to the list, so a type check of
	// the copy also checks every directive value.
	appendDirectiveValues
)

// copyPatch returns a copy of a decoded strategic merge patch without the
// directive keys $patch, $retainKeys, $setElementOrder/<list> and
// $deleteFromPrimitiveList/<list>. They are valid in a patch but are not
// PodTemplateSpec fields. Any other key that starts with "$" is kept, so the
// strict decode rejects it as an unknown field. mode controls where the
// values of the list directives go.
func copyPatch(v interface{}, mode copyMode) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, val := range t {
			if !isPatchDirective(k) {
				out[k] = copyPatch(val, mode)
			}
		}
		extra := map[string][]interface{}{}
		for _, prefix := range []string{setElementOrderPrefix, deleteFromPrimitiveListPrefix} {
			for _, k := range slices.Sorted(maps.Keys(t)) {
				name, ok := strings.CutPrefix(k, prefix)
				if !ok {
					continue
				}
				if _, exists := out[name]; exists && mode == fillMissingLists {
					continue
				}
				if list, ok := t[k].([]interface{}); ok {
					extra[name] = append(extra[name], list...)
				} else {
					extra[name] = append(extra[name], t[k])
				}
			}
		}
		for name, values := range extra {
			if len(values) == 0 {
				continue
			}
			if existing, ok := out[name].([]interface{}); ok {
				values = append(slices.Clone(existing), copyPatch(values, mode).([]interface{})...)
				out[name] = values
				continue
			}
			if _, exists := out[name]; !exists {
				out[name] = copyPatch(values, mode)
			}
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, val := range t {
			out[i] = copyPatch(val, mode)
		}
		return out
	default:
		return v
	}
}

func isPatchDirective(key string) bool {
	return key == "$patch" || key == "$retainKeys" ||
		strings.HasPrefix(key, setElementOrderPrefix) ||
		strings.HasPrefix(key, deleteFromPrimitiveListPrefix)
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

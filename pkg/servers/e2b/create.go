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

package e2b

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/pausedretention"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

// noServerTimeout is used when the server should not impose its own deadline on
// the claim/clone/wait-ready phases of CreateSandbox. The operation is then
// bounded only by the client request context (cancellation). It is a far-future
// duration rather than a true infinity so that existing timeout handling
// (context deadlines, retry step counts, wait-ready polling) keeps working
// unchanged. ~100 years is indistinguishable from unlimited for any real
// request and stays well within time.Duration's int64 range (max ~292 years).
const noServerTimeout = 100 * 365 * 24 * time.Hour

const (
	createSourceTemplate   = "template"
	createSourceCheckpoint = "checkpoint"
)

// mapInfraErrorToApiError converts an infra-layer error to an ApiError with the
// appropriate HTTP status code based on managererrors.ErrorCode.
func mapInfraErrorToApiError(err error) *web.ApiError {
	// The create API maps validation/lookups to 400, quota misses to 403, and
	// everything else to 500.
	switch managererrors.GetErrCode(err) {
	case managererrors.ErrorBadRequest:
		return networkPolicyBadRequest(err)
	case managererrors.ErrorNotFound:
		return &web.ApiError{Code: http.StatusBadRequest, Message: err.Error()}
	case managererrors.ErrorConflict:
		return &web.ApiError{Code: http.StatusConflict, Message: err.Error()}
	case managererrors.ErrorQuotaExceeded:
		return &web.ApiError{Code: http.StatusForbidden, Message: err.Error()}
	default:
		// ErrorInternal, ErrorUnknown, or untyped errors (e.g., retry exhausted) → 500
		return &web.ApiError{Code: http.StatusInternalServerError, Message: err.Error()}
	}
}

// resolveServerTimeout maps an extension-provided seconds value to a server-side
// timeout. A positive value yields a finite timeout; an absent (zero) or
// non-positive value yields noServerTimeout.
func resolveServerTimeout(seconds int) time.Duration {
	if seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return noServerTimeout
}

// CreateSandbox allocates a Pod as a new sandbox
func (sc *Controller) CreateSandbox(r *http.Request) (web.ApiResponse[*models.Sandbox], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)
	user := GetUserFromContext(ctx)
	if user == nil {
		return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: "User is empty",
		}
	}
	request, parseErr := sc.parseCreateSandboxRequest(r)
	if parseErr != nil {
		return web.ApiResponse[*models.Sandbox]{}, parseErr
	}
	if mergeErr := sc.mergeVolumeMounts(ctx, &request, user); mergeErr != nil {
		return web.ApiResponse[*models.Sandbox]{}, mergeErr
	}
	domain, apiErr := sc.resolveSandboxDomain(r)
	if apiErr != nil {
		return web.ApiResponse[*models.Sandbox]{}, apiErr
	}
	templateID := request.TemplateID
	source, build, apiErr := sc.resolveCreateSource(ctx, user, templateID)
	if apiErr != nil {
		return web.ApiResponse[*models.Sandbox]{}, apiErr
	}
	switch source {
	case createSourceTemplate:
		log.Info("creating sandbox with claim", "templateID", templateID)
		return sc.createSandboxWithClaim(ctx, request, user, domain, build)
	case createSourceCheckpoint:
		log.Info("creating sandbox with clone", "templateID", templateID)
		return sc.createSandboxWithClone(ctx, request, user, domain, build)
	}
	return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
		Code:    http.StatusBadRequest,
		Message: "Template or Checkpoint not found",
	}
}

func (sc *Controller) resolveCreateSource(ctx context.Context, user *models.CreatedTeamAPIKey, templateID string) (string, *infra.TemplateBuild, *web.ApiError) {
	if err := ctx.Err(); err != nil {
		return "", nil, &web.ApiError{Code: http.StatusInternalServerError, Message: err.Error()}
	}
	namespace := sc.getNamespaceOfUser(user)
	log := klog.FromContext(ctx)
	log.Info("create sandbox request received", "templateID", templateID, "namespace", namespace)
	// Resolve Builds first so a legacy lookup cannot win a race against a name conflict.
	build, err := sc.manager.ResolveTemplateBuild(ctx, namespace, sandboxmanager.ResolveTemplateBuildOptions{
		Namespace: sc.templateNamespace(user), Name: strings.TrimSuffix(templateID, ":default"),
	})
	if err != nil {
		return "", nil, mapInfraErrorToApiError(err)
	}
	if build == nil {
		source, apiErr := sc.resolveLegacyCreateSource(ctx, namespace, templateID)
		return source, nil, apiErr
	}
	log.Info("resolved template build for sandbox creation", "namespace", build.Namespace, "template", build.Name, "buildID", build.BuildID, "captured", build.CheckpointID != "")
	if build.CheckpointID != "" {
		return createSourceCheckpoint, build, nil
	}
	return createSourceTemplate, build, nil
}

func (sc *Controller) resolveLegacyCreateSource(ctx context.Context, namespace, templateID string) (string, *web.ApiError) {
	lookupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Leave room for the final probe after the cache's five-second visibility window.
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	type lookupResult struct {
		kind  string
		found bool
		err   error
	}
	// Each lookup sends once, even when the request has already returned.
	results := make(chan lookupResult, 2)
	go func() {
		found, err := sc.manager.HasTemplate(lookupCtx, infra.HasTemplateOptions{Namespace: namespace, Name: templateID})
		results <- lookupResult{kind: createSourceTemplate, found: found, err: err}
	}()
	go func() {
		found, err := sc.manager.HasCheckpoint(lookupCtx, infra.HasCheckpointOptions{Namespace: namespace, CheckpointID: templateID})
		results <- lookupResult{kind: createSourceCheckpoint, found: found, err: err}
	}()
	var lookupErr *web.ApiError
	for remaining := 2; remaining > 0; remaining-- {
		select {
		case result := <-results:
			if err := ctx.Err(); err != nil {
				return "", &web.ApiError{Code: http.StatusInternalServerError, Message: err.Error()}
			}
			if result.err == nil && result.found {
				return result.kind, nil
			}
			if result.err != nil {
				klog.FromContext(ctx).Error(result.err, "failed to check create source", "source", result.kind, "templateID", templateID)
				if lookupErr == nil {
					lookupErr = &web.ApiError{Code: http.StatusInternalServerError, Message: "Failed to check " + result.kind}
				}
			}
		case <-ctx.Done():
			return "", &web.ApiError{Code: http.StatusInternalServerError, Message: ctx.Err().Error()}
		case <-timer.C:
			if err := ctx.Err(); err != nil {
				return "", &web.ApiError{Code: http.StatusInternalServerError, Message: err.Error()}
			}
			// The deadline bounds the API's wait. Either Infra lookup may still
			// be running. With no observed read error, an unresolved source
			// maps to the API's 400 not-found response.
			return "", lookupErr
		}
	}
	return "", lookupErr
}

func (sc *Controller) createSandboxWithClaim(ctx context.Context, request models.NewSandboxRequest, user *models.CreatedTeamAPIKey, domain string, build *infra.TemplateBuild) (web.ApiResponse[*models.Sandbox], *web.ApiError) {
	if request.Extensions.Name != "" || request.Extensions.GenerateName != "" {
		return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "sandbox-name and sandbox-generate-name are only supported for clone",
		}
	}
	log := klog.FromContext(ctx)
	claimStart := time.Now()

	// storageAuthAnnotation holds the annotation key-value pair built by the
	// BuildStorageAuthAnnotation hook (populated later, captured by reference).
	var storageAuthKey, storageAuthValue string

	infraOpts := infra.ClaimSandboxOptions{
		Options: claim.Options{
			Namespace:         sc.getNamespaceOfUser(user),
			Template:          request.TemplateID,
			User:              user.ID.String(),
			ClaimTimeout:      resolveServerTimeout(request.Extensions.TimeoutSeconds),
			MemoryPersistence: request.AutoPauseMemory,
			AccessToken:       config.NewDefaultAccessToken(),
			Modifier: func(sbx claim.Handle) error {
				sc.basicSandboxCreateModifier(ctx, sbx, request)
				sc.csiMountOptionsConfigRecord(ctx, sbx, request)
				sc.injectStorageAuthAnnotation(sbx, storageAuthKey, storageAuthValue)
				return nil
			},
			ReserveFailedSandboxFor: request.Extensions.ReserveFailedSandboxFor,
			CreateOnNoStock:         request.Extensions.CreateOnNoStock,
		},
		Network:       buildCreateNetworkOptions(request),
		TemplateBuild: build,
	}
	if build != nil {
		infraOpts.Namespace = build.Namespace
	}

	if !request.Extensions.SkipInitRuntime {
		infraOpts.InitRuntime = &config.InitRuntimeOptions{
			EnvVars:     request.EnvVars,
			AccessToken: infraOpts.AccessToken,
		}
	}

	if extension := request.Extensions.InplaceUpdate; extension.Image != "" || extension.Resources != nil {
		infraOpts.InplaceUpdate = &config.InplaceUpdateOptions{
			Image: extension.Image,
		}
		if extension.Resources != nil && (len(extension.Resources.Requests) > 0 || len(extension.Resources.Limits) > 0) {
			infraOpts.InplaceUpdate.Resources = &config.InplaceUpdateResourcesOptions{
				Requests: extension.Resources.Requests,
				Limits:   extension.Resources.Limits,
			}
		}
	}

	infraOpts.WaitReadyTimeout = resolveServerTimeout(request.Extensions.WaitReadySeconds)

	csiMount, err := sc.buildCSIMountOptions(ctx, request)
	if err != nil {
		return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}
	infraOpts.CSIMount = csiMount

	if csiMount != nil && csiutils.BuildStorageAuthAnnotation != nil {
		var authErr error
		storageAuthKey, storageAuthValue, authErr = csiutils.BuildStorageAuthAnnotation(ctx, sc.cache.GetClient(), request.Extensions.CSIMount.MountConfigs)
		if authErr != nil {
			log.Error(authErr, "failed to build storage auth annotation")
			return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
				Code:    http.StatusInternalServerError,
				Message: authErr.Error(),
			}
		}
	}

	opts := sandboxmanager.ClaimSandboxOptions{
		Infra: infraOpts,
		Quota: user.QuotaSpec.DeepCopy(),
	}

	sbx, err := sc.manager.ClaimSandbox(ctx, opts)
	if err != nil {
		log.Error(err, "sandbox creation failed")
		return web.ApiResponse[*models.Sandbox]{}, withSandboxResourceContext(mapInfraErrorToApiError(err), sbx)
	}
	log.Info("sandbox created", "id", sbx.GetSandboxID(), "sbx", klog.KObj(sbx),
		"resourceVersion", sbx.GetResourceVersion(), "totalCost", time.Since(claimStart))

	return web.ApiResponse[*models.Sandbox]{
		Code: http.StatusCreated,
		Body: sc.convertToE2BSandbox(sbx, infraOpts.AccessToken, domain),
	}, nil
}

func (sc *Controller) createSandboxWithClone(ctx context.Context, request models.NewSandboxRequest, user *models.CreatedTeamAPIKey, domain string, build *infra.TemplateBuild) (web.ApiResponse[*models.Sandbox], *web.ApiError) {
	log := klog.FromContext(ctx)
	start := time.Now()

	if request.Extensions.InplaceUpdate.Image != "" || request.Extensions.InplaceUpdate.Resources != nil {
		return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "InplaceUpdate is not supported for clone",
		}
	}

	// storageAuthKey/Value holds the annotation key-value pair built by the
	// BuildStorageAuthAnnotation hook (populated later, captured by reference).
	var storageAuthKey, storageAuthValue string

	infraOpts := infra.CloneSandboxOptions{
		Namespace:         sc.getNamespaceOfUser(user),
		User:              user.ID.String(),
		CheckPointID:      request.TemplateID,
		TemplateBuild:     build,
		CloneTimeout:      resolveServerTimeout(request.Extensions.TimeoutSeconds),
		MemoryPersistence: request.AutoPauseMemory,
		Modifier: func(sbx claim.Handle) error {
			sc.basicSandboxCreateModifier(ctx, sbx, request)
			sc.injectStorageAuthAnnotation(sbx, storageAuthKey, storageAuthValue)
			return nil
		},
		ReserveFailedSandboxFor: request.Extensions.ReserveFailedSandboxFor,
		Name:                    request.Extensions.Name,
		GenerateName:            request.Extensions.GenerateName,
		Network:                 buildCreateNetworkOptions(request),
	}
	infraOpts.WaitReadyTimeout = resolveServerTimeout(request.Extensions.WaitReadySeconds)

	csiMount, err := sc.buildCSIMountOptions(ctx, request)
	if err != nil {
		return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}

	// Persist the user-provided CSI mount config as raw JSON. During clone this
	// lets the request-supplied csi mount config take precedence over the
	// csi-volume-config restored from the checkpoint (see
	// prepareSandboxFromCheckpoint), keeping the persisted annotation consistent
	// with the mount actually performed so later re-mounts reuse the same config.
	if csiMount != nil {
		csiMountConfigRaw, err := json.Marshal(request.Extensions.CSIMount.MountConfigs)
		if err != nil {
			return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
				Code:    http.StatusInternalServerError,
				Message: fmt.Sprintf("failed to marshal csi mount config: %s", err.Error()),
			}
		}
		csiMount.MountOptionListRaw = string(csiMountConfigRaw)
	}
	infraOpts.CSIMount = csiMount

	if csiMount != nil && csiutils.BuildStorageAuthAnnotation != nil {
		var authErr error
		storageAuthKey, storageAuthValue, authErr = csiutils.BuildStorageAuthAnnotation(ctx, sc.cache.GetClient(), request.Extensions.CSIMount.MountConfigs)
		if authErr != nil {
			log.Error(authErr, "failed to build storage auth annotation")
			return web.ApiResponse[*models.Sandbox]{}, &web.ApiError{
				Code:    http.StatusInternalServerError,
				Message: authErr.Error(),
			}
		}
	}

	if build != nil {
		infraOpts.Namespace = build.Namespace
		infraOpts.CheckPointID = build.CheckpointID
		if !request.Extensions.SkipInitRuntime {
			infraOpts.InitRuntime = &config.InitRuntimeOptions{EnvVars: request.EnvVars, AccessToken: config.NewDefaultAccessToken()}
		}
	}
	opts := sandboxmanager.CloneSandboxOptions{
		Infra: infraOpts,
		Quota: user.QuotaSpec.DeepCopy(),
	}

	sbx, err := sc.manager.CloneSandbox(ctx, opts)
	if err != nil {
		log.Error(err, "sandbox clone failed")
		return web.ApiResponse[*models.Sandbox]{}, withSandboxResourceContext(mapInfraErrorToApiError(err), sbx)
	}
	log.Info("sandbox cloned", "id", sbx.GetSandboxID(), "sbx", klog.KObj(sbx),
		"resourceVersion", sbx.GetResourceVersion(), "totalCost", time.Since(start))

	return web.ApiResponse[*models.Sandbox]{
		Code: http.StatusCreated,
		Body: sc.convertToE2BSandbox(sbx, utils.GetAccessToken(sbx), domain),
	}, nil
}

func (sc *Controller) parseCreateSandboxRequest(r *http.Request) (models.NewSandboxRequest, *web.ApiError) {
	var request models.NewSandboxRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		return request, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}

	if len(request.VolumeMounts) > 0 {
		if err := models.ValidateVolumeMounts(request.VolumeMounts); err != nil {
			return request, &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: err.Error(),
			}
		}
	}

	if err := request.ParseExtensions(); err != nil {
		return request, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("Bad extension param: %s", err.Error()),
		}
	}

	request.Extensions.SecurityProfile = takeMetadataValue(request.Metadata, securityProfileMetadataKey)
	request.Extensions.SecurityRules = takeMetadataValue(request.Metadata, models.ExtensionKeySecurityRules)

	for k := range request.Metadata {
		if errLists := validation.IsQualifiedName(k); len(errLists) > 0 {
			return request, &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Unqualified metadata key [%s]: %s", k, strings.Join(errLists, ", ")),
			}
		}

		if !ValidateMetadataKey(k) {
			return request, &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Forbidden metadata key [%s]: cannot contain prefixes: %v", k, BlackListPrefix),
			}
		}
	}

	if request.Timeout == 0 {
		request.Timeout = models.DefaultTimeoutSeconds
	}

	if request.Timeout < models.DefaultMinTimeoutSeconds || request.Timeout > sc.maxTimeout {
		return request, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("timeout should between %d and %d", models.DefaultMinTimeoutSeconds, sc.maxTimeout),
		}
	}

	if network := request.Network; network != nil {
		if err := rejectUnsupportedNetworkFeatures(network.EgressProxy, network.MaskRequestHost); err != nil {
			return request, badRequest("%s", err)
		}
		if err := validateNetworkDestinations(network.AllowOut, network.DenyOut); err != nil {
			return request, badRequest("%s", err)
		}
	}

	headerRules, err := resolveSecurityRules(&request)
	if err != nil {
		return request, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}
	request.Extensions.NetworkHeaderRules = headerRules
	return request, nil
}

func buildCreateNetworkOptions(request models.NewSandboxRequest) *infra.SandboxNetworkOptions {
	extensions := request.Extensions
	// Keep empty options so delivery records annotation mode for later updates.
	options := &infra.SandboxNetworkOptions{
		NetworkConfig: infra.SandboxNetworkConfig{
			AllowInternetAccess: request.AllowInternetAccess,
			HeaderRules:         extensions.NetworkHeaderRules,
		},
	}
	if network := request.Network; network != nil {
		options.NetworkConfig.AllowOut = network.AllowOut
		options.NetworkConfig.DenyOut = network.DenyOut
	}
	if extensions.SecurityProfile != nil || extensions.SecurityRules != nil {
		options.SecurityProfile = &infra.SecurityProfileOptions{
			Profile: extensions.SecurityProfile,
			Rules:   extensions.SecurityRules,
		}
	}
	return options
}

// takeMetadataValue distinguishes an absent extension from an explicitly empty one.
func takeMetadataValue(metadata map[string]string, key string) *string {
	value, found := metadata[key]
	if !found {
		return nil
	}
	delete(metadata, key)
	return &value
}

func (sc *Controller) basicSandboxCreateModifier(ctx context.Context, sbx claim.Handle, request models.NewSandboxRequest) {
	log := klog.FromContext(ctx)
	annotations := sbx.GetAnnotations()
	// E2B-managed sandboxes persist paused-retention preference so later timeout
	// writes and controller auto-pause use the same policy. never-timeout keeps
	// deadline fields empty; the annotation is only policy state.
	now := time.Now()
	timeoutOptions := timeout.Options{}
	if !request.Extensions.NeverTimeout {
		retention, _ := pausedretention.ParseReservePausedSandboxDuration(request.Extensions.ReservePausedSandboxDuration)
		timeoutOptions = computeTimeoutOptions(request.AutoPause, now, request.Timeout, retention)
	}
	sbx.SetTimeout(timeoutOptions)
	log.Info("timeout options calculated", "options", timeoutOptions)

	// propagate annotations to sandbox
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration] = request.Extensions.ReservePausedSandboxDuration
	for k, v := range request.Metadata {
		annotations[k] = v
	}
	if request.Extensions.ReturnPodIP {
		annotations[models.ExtensionKeyReturnPodIP] = agentsv1alpha1.True
	}
	if request.AutoResume.Enabled {
		// The re-armed pause timeout only feeds the fresh PauseTime that the
		// gateway wake path writes for auto-pause sandboxes; shutdown-only
		// and never-timeout sandboxes never carry a PauseTime, so leave it
		// unset for them: their wakes must not re-arm auto-pause.
		var pauseTimeout time.Duration
		if request.AutoPause && !request.Extensions.NeverTimeout && request.Timeout > 0 {
			pauseTimeout = time.Duration(request.Timeout) * time.Second
		}
		sbx.EnableWakeOnIngressTraffic(pauseTimeout)
	} else {
		// This delivery does not enable wake-on-ingress traffic.
		sbx.ClearWakeOnIngressTraffic()
	}
	sbx.SetAnnotations(annotations)

	// propagate labels to sandbox metadata (does not affect pod template hash)
	labels := sbx.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	for k, v := range request.Extensions.Labels {
		labels[k] = v
	}

	sbx.SetLabels(labels)

	// Propagate request labels to the pod template metadata. This ensures the
	// sandbox hash includes the labels, and the controller patches the pod metadata
	// directly for metadata-only changes (no image/resources) without setting the
	// InplaceUpdate condition.
	claim.MergePodLabels(sbx, request.Extensions.Labels)
}

func (sc *Controller) csiMountOptionsConfigRecord(ctx context.Context, sbx claim.Handle, request models.NewSandboxRequest) {
	log := klog.FromContext(ctx)
	// fetch the csi mount config from request
	if len(request.Extensions.CSIMount.MountConfigs) == 0 {
		return
	}
	// marshal the csi mount confit to json
	csiMountConfigRaw, err := json.Marshal(request.Extensions.CSIMount.MountConfigs)
	if err != nil {
		log.Info("failed to marshal csi mount config", err)
		return
	}
	annotations := sbx.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	// record the csi mount config to annotation
	annotations[models.ExtensionKeyClaimWithCSIMount_MountConfig] = string(csiMountConfigRaw)
	sbx.SetAnnotations(annotations)
}

// mergeVolumeMounts resolves each volumeMount's volume name to its volume ID
// (the underlying PV name) through the user's PVC-created volumes and merges
// the mounts into the CSI mount configs parsed from metadata. A name that is
// not one of the caller's bound volumes is rejected with 400.
// On identical mountPath the metadata config wins (it may carry subPath /
// readOnly); a metadata config without pvName borrows the resolved volume ID
// of the volumeMount on the same path and is rejected when no such volumeMount
// exists. volumeMounts only contribute paths not already configured.
func (sc *Controller) mergeVolumeMounts(ctx context.Context, request *models.NewSandboxRequest, user *models.CreatedTeamAPIKey) *web.ApiError {
	if len(request.VolumeMounts) == 0 {
		return nil
	}
	log := klog.FromContext(ctx)
	namespace := sc.getNamespaceOfUser(user)
	if namespace == "" {
		namespace = sc.mgrOpts.SystemNamespace
	}

	volumes, err := sc.manager.ListVolumes(ctx, namespace, user.ID.String())
	if err != nil {
		log.Error(err, "Failed to list volumes for volumeMounts resolution", "namespace", namespace)
		return &web.ApiError{Code: http.StatusInternalServerError, Message: "Failed to list volumes"}
	}
	volumeIDs := make(map[string]string, len(volumes))
	for _, v := range volumes {
		volumeIDs[v.Name] = v.VolumeID
	}
	resolve := func(name string) (string, *web.ApiError) {
		id, ok := volumeIDs[name]
		if !ok {
			return "", &web.ApiError{Code: http.StatusBadRequest, Message: fmt.Sprintf("volume %q not found", name)}
		}
		return id, nil
	}

	namesByPath := make(map[string]string, len(request.VolumeMounts))
	for _, vm := range request.VolumeMounts {
		namesByPath[vm.Path] = vm.Name
	}
	seen := make(map[string]struct{}, len(request.Extensions.CSIMount.MountConfigs))
	for idx := range request.Extensions.CSIMount.MountConfigs {
		mc := &request.Extensions.CSIMount.MountConfigs[idx]
		seen[mc.MountPath] = struct{}{}
		if mc.PvName == "" {
			name, ok := namesByPath[mc.MountPath]
			if !ok {
				return &web.ApiError{Code: http.StatusBadRequest, Message: fmt.Sprintf("csi mount config at mountPath %q has no pvName and no matching volumeMount", mc.MountPath)}
			}
			id, apiErr := resolve(name)
			if apiErr != nil {
				return apiErr
			}
			mc.PvName = id
		}
	}
	for _, vm := range request.VolumeMounts {
		if _, ok := seen[vm.Path]; ok {
			continue
		}
		id, apiErr := resolve(vm.Name)
		if apiErr != nil {
			return apiErr
		}
		request.Extensions.CSIMount.MountConfigs = append(request.Extensions.CSIMount.MountConfigs, agentsv1alpha1.CSIMountConfig{
			PvName:    id,
			MountPath: vm.Path,
		})
	}
	return nil
}

// buildCSIMountOptions builds CSI mount options from the request's CSI mount
// configurations. Returns nil if no mounts are configured.
func (sc *Controller) buildCSIMountOptions(ctx context.Context, request models.NewSandboxRequest) (*config.CSIMountOptions, error) {
	if len(request.Extensions.CSIMount.MountConfigs) == 0 {
		return nil, nil
	}

	csiMountOptions := make([]config.MountConfig, 0, len(request.Extensions.CSIMount.MountConfigs))
	csiClient := csiutils.NewCSIMountHandler(sc.cache.GetClient(), sc.cache.GetAPIReader(), sc.storageRegistry, utils.DefaultSandboxDeployNamespace)
	for _, mountConfig := range request.Extensions.CSIMount.MountConfigs {
		driverName, publishRequest, err := csiClient.GenerateNodePublishVolumeRequest(ctx, mountConfig)
		if err != nil {
			return nil, err
		}
		csiMountOptions = append(csiMountOptions, config.MountConfig{
			Driver:         driverName,
			PublishRequest: publishRequest,
		})
	}

	return &config.CSIMountOptions{
		MountOptionList: csiMountOptions,
	}, nil
}

// injectStorageAuthAnnotation injects the storage-auth annotation into the sandbox
// when enterprise agent-identity credential metadata is available.
func (sc *Controller) injectStorageAuthAnnotation(sbx claim.Handle, key, value string) {
	if key == "" || value == "" {
		return
	}
	annotations := sbx.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[key] = value
	sbx.SetAnnotations(annotations)
}

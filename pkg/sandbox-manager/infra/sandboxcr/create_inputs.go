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

package sandboxcr

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/utils"
	annotationutils "github.com/openkruise/agents/pkg/utils/annotations"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	timeoututils "github.com/openkruise/agents/pkg/utils/timeout"
)

type createInputs struct {
	metadata        map[string]string
	labels          map[string]string
	returnSandboxIP bool
	lifecycle       infra.LifecycleOptions
	generateID      func() (string, error)
}

// applyCreateInputs sets the final identity and user choices before the pool
// update or create. Native ownership and claim fields are stamped separately.
func applyCreateInputs(sbx claim.Handle, inputs createInputs) error {
	labels := sbx.GetLabels()
	if labels == nil {
		labels = make(map[string]string, len(inputs.labels))
	}
	// Without a generator the immutable resource name determines the public ID.
	if inputs.generateID == nil {
		delete(labels, sandboxid.LabelKey)
	} else {
		id, err := inputs.generateID()
		if err != nil {
			return fmt.Errorf("generate sandbox ID: %w", err)
		}
		labels[sandboxid.LabelKey] = id
	}
	maps.Copy(labels, inputs.labels)
	sbx.SetLabels(labels)

	annotations := sbx.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string, len(inputs.metadata))
	}
	maps.Copy(annotations, inputs.metadata)
	if inputs.returnSandboxIP {
		annotations[v1alpha1.AnnotationReturnSandboxIP] = v1alpha1.True
	}
	if retention := inputs.lifecycle.PausedRetention; retention != nil {
		annotations[v1alpha1.AnnotationReservePausedSandboxDuration] = *retention
	}
	sbx.SetAnnotations(annotations)
	applyLifecycleOptions(sbx, inputs.lifecycle)
	claim.MergePodLabels(sbx, inputs.labels)
	return nil
}

func validateLifecycleTimeout(offsets *infra.SandboxTimeoutOffsets) error {
	if offsets == nil {
		return nil
	}
	if offsets.PauseAfter != nil && *offsets.PauseAfter < 0 {
		return managererrors.NewError(managererrors.ErrorBadRequest, "pauseAfter must not be negative")
	}
	if offsets.ShutdownAfter != nil && *offsets.ShutdownAfter < 0 {
		return managererrors.NewError(managererrors.ErrorBadRequest, "shutdownAfter must not be negative")
	}
	return nil
}

// Resolve relative timeouts for each candidate, so retries do not shorten
// the requested lifetime. Paused retention starts at the persisted pause time.
func applyLifecycleOptions(sbx claim.Handle, opts infra.LifecycleOptions) {
	var pauseAfter time.Duration
	if offsets := opts.RelativeTimeout; offsets != nil {
		anchor := time.Now()
		var deadlines timeoututils.Options
		if offsets.PauseAfter != nil {
			pauseAfter = *offsets.PauseAfter
			deadlines.PauseTime = timeoututils.NormalizeTime(anchor.Add(pauseAfter))
			anchor = deadlines.PauseTime
		}
		if offsets.ShutdownAfter != nil {
			deadlines.ShutdownTime = anchor.Add(*offsets.ShutdownAfter)
		}
		sbx.SetTimeout(deadlines)
	}
	if opts.WakeOnIngressTraffic {
		sbx.EnableWakeOnIngressTraffic(pauseAfter)
	} else {
		sbx.ClearWakeOnIngressTraffic()
	}
}

func validateUserMetadata(metadata, labels map[string]string) error {
	for key := range metadata {
		if annotationutils.IsBlackListed(key) {
			return managererrors.NewError(managererrors.ErrorBadRequest, "metadata key %q is reserved and cannot be set by users", key)
		}
	}
	for key := range labels {
		if annotationutils.IsBlackListed(key) {
			return managererrors.NewError(managererrors.ErrorBadRequest, "label key %q is reserved and cannot be set by users", key)
		}
	}
	return nil
}

// requestMounts is the mount resolution of one claim or clone request. Every
// attempt of the request reuses it, so mount resolution and storage
// authorization run once per request rather than once per attempt.
type requestMounts struct {
	options   *config.CSIMountOptions
	authKey   string
	authValue string
}

func (mounts requestMounts) applyStorageAuth(annotations map[string]string) {
	if mounts.authKey != "" && mounts.authValue != "" {
		annotations[mounts.authKey] = mounts.authValue
	}
}

// resolveRequestMounts authorizes and prepares the requested mounts against
// the caller's team namespace; authorization runs once per request before any
// mount is prepared.
func (i *Infra) resolveRequestMounts(ctx context.Context, callerNamespace string, mounts []infra.MountConfig) (requestMounts, error) {
	if len(mounts) == 0 {
		return requestMounts{}, nil
	}
	volumeIDs := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		volumeIDs = append(volumeIDs, mount.VolumeID)
	}
	if err := i.authorizeMountVolumes(ctx, callerNamespace, volumeIDs); err != nil {
		return requestMounts{}, err
	}
	configs := make([]v1alpha1.CSIMountConfig, 0, len(mounts))
	for _, mount := range mounts {
		configs = append(configs, v1alpha1.CSIMountConfig{
			MountID:    mount.MountID,
			PvName:     mount.VolumeID,
			MountPath:  mount.MountPath,
			SubPath:    mount.SubPath,
			ReadOnly:   mount.ReadOnly,
			Attributes: maps.Clone(mount.Attributes),
		})
	}
	raw, err := json.Marshal(configs)
	if err != nil {
		return requestMounts{}, fmt.Errorf("marshal csi mount config: %w", err)
	}
	options := &config.CSIMountOptions{MountOptionListRaw: string(raw)}
	handler := csiutils.NewCSIMountHandler(i.Cache.GetClient(), i.Cache.GetAPIReader(), i.StorageRegistry, utils.DefaultSandboxDeployNamespace)
	for _, mount := range configs {
		driver, request, err := handler.GenerateNodePublishVolumeRequest(ctx, mount)
		if err != nil {
			return requestMounts{}, managererrors.WrapError(managererrors.ErrorBadRequest, err, "%s", err)
		}
		options.MountOptionList = append(options.MountOptionList, config.MountConfig{Driver: driver, PublishRequest: request})
	}
	resolved := requestMounts{options: options}
	if csiutils.BuildStorageAuthAnnotation != nil {
		resolved.authKey, resolved.authValue, err = csiutils.BuildStorageAuthAnnotation(ctx, i.Cache.GetClient(), configs)
		if err != nil {
			return requestMounts{}, managererrors.WrapError(managererrors.ErrorInternal, err, "%s", err)
		}
	}
	return resolved, nil
}

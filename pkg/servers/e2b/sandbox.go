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

// Package e2b provides HTTP controllers for handling E2B sandbox requests.
package e2b

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils"
)

var (
	browserWebSocketReplacer = regexp.MustCompile(`^wss?://[^/]+`)
	// Pause applies its own phase and readiness checks after lookup.
	claimedSandboxStates = []string{
		sandboxstate.Running, sandboxstate.Paused,
		sandboxstate.Provisioning, sandboxstate.Expired, sandboxstate.Dead,
	}
	// List and Describe include provisioning instances.
	managedSandboxStates = []string{
		sandboxstate.Running, sandboxstate.Paused,
		sandboxstate.Provisioning,
	}
	liveSandboxStates = []string{sandboxstate.Running, sandboxstate.Paused}
	// Owners can also kill an expired instance while it awaits reclamation.
	deletableSandboxStates = append([]string{sandboxstate.Expired}, managedSandboxStates...)
)

func (sc *Controller) getSandboxOfUser(ctx context.Context, sandboxID string, expectedStates []string) (infra.Sandbox, *web.ApiError) {
	log := klog.FromContext(ctx).WithValues("sandboxID", sandboxID)
	log.Info("getting sandbox of user")
	user := GetUserFromContext(ctx)
	if user == nil {
		log.Error(nil, "user not found")
		return nil, &web.ApiError{
			Message: "User not found",
		}
	}
	getCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	sbx, err := sc.manager.GetSandbox(getCtx, user.ID.String(), expectedStates, infra.GetSandboxOptions{
		Namespace: sc.getNamespaceOfUser(user),
		SandboxID: sandboxID,
	})
	if err != nil {
		log.Error(err, "failed to get sandbox")
		return nil, &web.ApiError{
			Code:    getSandboxErrorCode(err),
			Message: fmt.Sprintf("Cannot get sandbox %s: %v", sandboxID, err),
		}
	}
	if utils.IsReservedFailedSandbox(sbx.GetLabels()) {
		log.Info("sandbox is reserved after failure")
		return nil, &web.ApiError{
			Code:    http.StatusNotFound,
			Message: fmt.Sprintf("Cannot get sandbox %s: sandbox not found", sandboxID),
		}
	}
	log.Info("sandbox found", "sandbox", klog.KObj(sbx))
	return sbx, nil
}

// getSandboxErrorCode maps a manager GetSandbox failure to the E2B HTTP
// boundary. Inconclusive reads and detected ID conflicts become 500. Other
// classified failures stay 404 on purpose:
//   - ErrorNotAllowed: another team owns the sandbox, so its existence must not
//     leak through a distinguishable status.
//   - ErrorBadRequest: the sandbox exists but is not in an accepted state; the
//     E2B contract has no 400 on these endpoints and SDK clients treat the
//     sandbox as gone.
func getSandboxErrorCode(err error) int {
	if managererrors.GetErrCode(err) == managererrors.ErrorInternal {
		return http.StatusInternalServerError
	}
	return http.StatusNotFound
}

func (sc *Controller) getNamespaceOfUser(user *models.CreatedTeamAPIKey) string {
	team := keys.TeamForKey(user)
	// Keys in the admin team can access resources in cluster scope
	if team.Name == models.AdminTeamName {
		return ""
	}
	return team.Name
}

func (sc *Controller) convertToE2BSandbox(sbx infra.Sandbox, accessToken, domain string) *models.Sandbox {
	sandbox := &models.Sandbox{
		SandboxID:       sbx.GetSandboxID(),
		TemplateID:      sbx.GetTemplate(),
		Domain:          domain,
		EnvdVersion:     "0.2.10",
		EnvdAccessToken: accessToken,
		// TrafficAccessToken is the transient access token minted during claim or
		// clone; it is empty unless the sandbox opted into access-token issuance, so
		// omitempty hides it on paths (list, etc.) that carry no token.
		TrafficAccessToken:           sbx.GetTrafficAccessToken(),
		TrafficAccessTokenExpiration: sbx.GetTrafficAccessTokenExpiration(),
	}
	state, _ := sbx.GetState()
	sandbox.State = e2bSandboxState(state)
	annotations := sbx.GetAnnotations()
	labels := sbx.GetLabels()

	sandbox.Metadata = make(map[string]string, len(annotations)+len(labels))

	// try to read labels as metadata for backward compatibility
	for key, val := range labels {
		if ValidateMetadataKey(key) {
			sandbox.Metadata[key] = val
		}
	}

	for key, val := range annotations {
		if ValidateMetadataKey(key) {
			sandbox.Metadata[key] = val
		}
	}
	if claimMethod, ok := labels[agentsv1alpha1.LabelSandboxClaimMethod]; ok {
		sandbox.Metadata[agentsv1alpha1.LabelSandboxClaimMethod] = claimMethod
	}
	if annotations[models.ExtensionKeyReturnPodIP] == agentsv1alpha1.True {
		if ip := sbx.GetIP(); ip != "" {
			sandbox.Metadata[models.MetadataKeyPodIP] = ip
		}
	}
	// Write protected resource context last so persisted metadata cannot spoof it.
	sandbox.Metadata[models.MetadataKeySandboxResource] = fmt.Sprintf("%s/%s", sbx.GetNamespace(), sbx.GetName())

	claimTime, err := sbx.GetClaimTime()
	if err != nil {
		sandbox.StartedAt = "<unknown>"
	} else {
		sandbox.StartedAt = claimTime.Format(time.RFC3339)
	}
	_, endAt := ParseTimeout(sbx)
	sandbox.EndAt = endAt.Format(time.RFC3339)
	lifecycle := sbx.GetLifecycle()
	if lifecycle.Timed {
		if onTimeout, ok := e2bOnTimeout(lifecycle.TimeoutAction); ok {
			sandbox.Lifecycle = &models.SandboxLifecycle{OnTimeout: onTimeout, AutoResume: lifecycle.WakeOnIngressTraffic}
		}
	}
	if lifecycle.PauseRetention > 0 {
		seconds := int64(lifecycle.PauseRetention / time.Second)
		if lifecycle.PauseRetention%time.Second != 0 {
			seconds++
		}
		sandbox.PausedRetentionSeconds = &seconds
	}
	if !lifecycle.ExpiresAt.IsZero() {
		expiresAt := lifecycle.ExpiresAt.UTC()
		sandbox.ExpiresAt = &expiresAt
	}
	sandbox.CPUCount, sandbox.MemoryMB, sandbox.DiskSizeMB = e2bResource(sbx.GetResource())
	return sandbox
}

// e2bSandboxState maps lifecycle states onto the two-state E2B schema.
// Expired and dead instances never reach responses: the management lookup
// treats them as missing and the list filter drops them.
func e2bSandboxState(state string) string {
	if state == sandboxstate.Paused {
		return models.SandboxStatePaused
	}
	return models.SandboxStateRunning
}

// e2bOnTimeout maps a backend runtime timeout action onto the E2B
// lifecycle.onTimeout value. It reports false when the E2B schema cannot
// express the action, so a backend value never reaches a response unchanged.
func e2bOnTimeout(action string) (string, bool) {
	switch action {
	case agentsv1alpha1.RuntimeTimeoutActionKill:
		return models.SandboxOnTimeoutKill, true
	case agentsv1alpha1.RuntimeTimeoutActionPause:
		return models.SandboxOnTimeoutPause, true
	}
	return "", false
}

// e2bResource renders a footprint as E2B display numbers. The limits-win /
// requests-fill rule lives on infra.SandboxResource.Effective; the only lossy
// step here is truncating milli-CPU to whole cores.
func e2bResource(resource infra.SandboxResource) (int64, int64, int64) {
	effective := resource.Effective()
	return e2bCPUCount(effective.CPUMilli), effective.MemoryMB, effective.DiskSizeMB
}

// e2bCPUCount renders milli-CPU as the whole-core count E2B reports;
// sub-core values truncate toward zero. Both the sandbox and template
// responses share this rule, so it has exactly one definition.
func e2bCPUCount(milliCPU int64) int64 {
	return milliCPU / 1000
}

func ValidateMetadataKey(key string) bool {
	for _, prefix := range BlackListPrefix {
		if strings.HasPrefix(key, prefix) {
			return false
		}
	}
	return true
}

func ParseTimeout(sbx infra.Sandbox) (autoPause bool, timeoutAt time.Time) {
	timeout := sbx.GetTimeout()
	if timeout.PauseTime.IsZero() {
		return false, timeout.ShutdownTime
	}
	return true, timeout.PauseTime
}

// resolveSandboxDomain maps adapter domain-resolution errors to the E2B HTTP
// boundary. Callers must invoke it before state-changing operations so that a
// bad request cannot leave behind a partially created or resumed sandbox.
func (sc *Controller) resolveSandboxDomain(r *http.Request) (string, *web.ApiError) {
	if sc.domain != "" {
		return sc.domain, nil
	}
	domain, err := sc.adapter.GetDomain(r.Host, r.URL.Path)
	if err != nil {
		return "", &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}
	return domain, nil
}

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
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"k8s.io/klog/v2"

	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
)

// DescribeSandbox returns details of a specific sandbox
func (sc *Controller) DescribeSandbox(r *http.Request) (web.ApiResponse[*models.Sandbox], *web.ApiError) {
	id := r.PathValue("sandboxID")
	log := klog.FromContext(r.Context())
	log.Info("describe sandbox", "id", id)

	sbx, err := sc.getSandboxOfUser(r.Context(), id, managedSandboxStates)
	if err != nil {
		log.Error(err, "failed to get sandbox", "id", id)
		return web.ApiResponse[*models.Sandbox]{}, err
	}
	domain, apiErr := sc.resolveSandboxDomain(r)
	if apiErr != nil {
		return web.ApiResponse[*models.Sandbox]{}, apiErr
	}

	sandbox := sc.convertToE2BSandbox(sbx, sandboxobservation.AccessToken(sbx), domain)

	// Query current network CRs and populate allowOut/denyOut.
	// Errors are logged but do not fail the describe request.
	if netConfig, netErr := sbx.SelectNetworkPolicy(r.Context()); netErr != nil {
		log.Error(netErr, "failed to query network config", "id", id)
	} else if netConfig != nil {
		sandbox.Network = &models.SandboxNetworkConfig{
			AllowOut: netConfig.AllowOut,
			DenyOut:  netConfig.DenyOut,
		}
	}

	return web.ApiResponse[*models.Sandbox]{
		Body: sandbox,
	}, nil
}

// DeleteSandbox deletes a specific sandbox
func (sc *Controller) DeleteSandbox(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	id := r.PathValue("sandboxID")
	log := klog.FromContext(r.Context())
	user := GetUserFromContext(r.Context())
	if user == nil {
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: "User not found",
		}
	}

	sbx, apiError := sc.getSandboxOfUser(r.Context(), id, deletableSandboxStates)
	if apiError != nil {
		if apiError.Code == http.StatusNotFound {
			log.Info("sandbox not found, just return success", "id", id)
			return web.ApiResponse[struct{}]{
				Code: http.StatusNoContent,
			}, nil
		}
		log.Error(apiError, "failed to get sandbox", "id", id)
		return web.ApiResponse[struct{}]{}, apiError
	}
	quotaSpec := user.QuotaSpec
	if quotaSpec != nil {
		quotaSpec = quotaSpec.DeepCopy()
	}
	if err := sc.manager.DeleteSandbox(r.Context(), sandboxmanager.DeleteSandboxOptions{
		Sandbox: sbx,
		User:    user.ID.String(),
		Quota:   quotaSpec,
	}); err != nil {
		log.Error(err, "failed to delete sandbox", "id", id)
		return web.ApiResponse[struct{}]{}, withSandboxResourceContext(&web.ApiError{
			Message: fmt.Sprintf("Failed to delete sandbox: %v", err),
		}, sbx)
	}

	log.Info("sandbox deleted", "id", id)
	return web.ApiResponse[struct{}]{
		Code: http.StatusNoContent,
	}, nil
}

func TimeAfterSeconds(now time.Time, afterSeconds int) time.Time {
	return now.Add(time.Duration(afterSeconds) * time.Second)
}

type browserHandShake struct {
	Browser              string `json:"Browser"`
	ProtocolVersion      string `json:"Protocol-Version"`
	UserAgent            string `json:"User-Agent"`
	V8Version            string `json:"V8-Version"`
	WebKitVersion        string `json:"WebKit-Version"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// The runtime runs user-controlled code; bound the handshake time and body
// size so one sandbox cannot hold a manager goroutine or exhaust its memory.
const (
	browserVersionTimeout   = 10 * time.Second
	browserVersionBodyLimit = 64 << 10
)

// BrowserUse is a cdp entry for browser_use to create a session
// Usage:
//
//	```python
//	browser_session = BrowserSession(cdp_url=f"https://api.{E2B_DOMAIN}/browser/{sandbox_id}")
//	```
func (sc *Controller) BrowserUse(r *http.Request) (web.ApiResponse[*browserHandShake], *web.ApiError) {
	sandboxID := r.PathValue("sandboxID")

	cdpPort, apiErr := parseCDPPort(r)
	if apiErr != nil {
		return web.ApiResponse[*browserHandShake]{}, apiErr
	}
	sbx, apiErr := sc.getSandboxOfUser(r.Context(), sandboxID, liveSandboxStates)
	if apiErr != nil {
		return web.ApiResponse[*browserHandShake]{}, apiErr
	}
	domain, apiErr := sc.resolveSandboxDomain(r)
	if apiErr != nil {
		return web.ApiResponse[*browserHandShake]{}, apiErr
	}
	// The public GET route also matches HEAD. Preserve the established HEAD
	// behavior: after the same parameter, identity, ownership and domain checks
	// it remains a 500 with no response body instead of becoming a new way to
	// read the version successfully.
	if r.Method == http.MethodHead {
		return web.ApiResponse[*browserHandShake]{}, withSandboxResourceContext(&web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: fmt.Sprintf("Failed to read browser version from sandbox port %d", cdpPort),
		}, sbx)
	}
	// Only a ready, running instance may be connected; a paused one passes the
	// live lookup but is rejected here.
	if state, _ := sbx.GetState(); state != sandboxstate.Running {
		return web.ApiResponse[*browserHandShake]{}, withSandboxResourceContext(&web.ApiError{
			Message: fmt.Sprintf("Failed to proxy request to sandbox port %d: sandbox is not running", cdpPort),
		}, sbx)
	}
	endpoint, err := connectionAddress(sbx.GetIP(), cdpPort)
	if err != nil {
		return web.ApiResponse[*browserHandShake]{}, withSandboxResourceContext(&web.ApiError{
			Message: fmt.Sprintf("Failed to proxy request to sandbox port %d: %v", cdpPort, err),
		}, sbx)
	}
	ctx, cancel := context.WithTimeout(r.Context(), browserVersionTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json/version", nil) // #nosec G704 -- target uses the authorized Sandbox IP and validated CDP port
	if err != nil {
		return web.ApiResponse[*browserHandShake]{}, withSandboxResourceContext(&web.ApiError{
			Message: fmt.Sprintf("Failed to create browser version request: %v", err),
		}, sbx)
	}
	response, err := http.DefaultClient.Do(request) // #nosec G704 -- URL uses the verified sandbox's IP and validated port
	if err != nil {
		return web.ApiResponse[*browserHandShake]{}, withSandboxResourceContext(&web.ApiError{
			Message: fmt.Sprintf("Failed to proxy request to sandbox port %d: %v", cdpPort, err),
		}, sbx)
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			klog.FromContext(r.Context()).Error(err, "Failed to close browser version response body")
		}
	}()
	body, err := io.ReadAll(io.LimitReader(response.Body, browserVersionBodyLimit))
	if err != nil {
		return web.ApiResponse[*browserHandShake]{}, withSandboxResourceContext(&web.ApiError{
			Message: fmt.Sprintf("Failed to read browser version response: %v", err),
		}, sbx)
	}
	var h browserHandShake
	if err := json.Unmarshal(body, &h); err != nil {
		return web.ApiResponse[*browserHandShake]{}, withSandboxResourceContext(&web.ApiError{
			Message: fmt.Sprintf("Failed to decode browser version response (code: %d): %v", response.StatusCode, err),
		}, sbx)
	}
	h.WebSocketDebuggerURL = browserWebSocketReplacer.ReplaceAllString(
		h.WebSocketDebuggerURL,
		fmt.Sprintf("wss://%s", sc.adapter.GetSandboxAddress(domain, r.URL.Path, sbx.GetSandboxID(), int32(cdpPort))), // #nosec G115 -- port range
	)
	return web.ApiResponse[*browserHandShake]{
		Code: response.StatusCode,
		Body: &h,
	}, nil
}

// connectionAddress builds the local CDP endpoint from the runtime IP.
func connectionAddress(ipValue string, port int) (string, error) {
	ip := net.ParseIP(ipValue)
	if ip == nil {
		return "", fmt.Errorf("sandbox has no valid connection IP")
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid sandbox connection port")
	}
	return "http://" + net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
}

func parseCDPPort(r *http.Request) (int, *web.ApiError) {
	portStr := r.URL.Query().Get("cdpPort")
	if portStr == "" {
		return models.CDPPort, nil
	}

	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("Invalid cdpPort: %s, must be an integer between 1 and 65535", portStr),
		}
	}

	return port, nil
}

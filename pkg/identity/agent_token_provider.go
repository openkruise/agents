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

package identity

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"path"
	"time"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/issuerclient"
	"github.com/openkruise/agents/pkg/sandboxid"
	agentsruntime "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/proto/envd/process"
)

// RegisterAgentTokenIssuer configures opted-in Sandbox identity at startup.
// Gateway tokens and non-opted-in calls still use the existing provider.
func RegisterAgentTokenIssuer(issuer *issuerclient.Client) {
	if issuer != nil {
		RegisterProvider(&agentTokenProvider{issuer: issuer, fallback: provider})
	}
}

type agentTokenProvider struct {
	issuer   *issuerclient.Client
	fallback IdentityProvider
}

func (p *agentTokenProvider) IssueToken(ctx context.Context, sbx *agentsv1alpha1.Sandbox, opts TokenOptions) (*TokenResponse, error) {
	if opts.Kind != TokenKindIDToken || !IsIDTokenRequested(sbx) {
		return p.fallback.IssueToken(ctx, sbx, opts)
	}
	resp, err := p.issuer.Issue(ctx, identityapi.IssueAgentTokenRequest{
		TokenType: identityapi.AgentTokenType,
		Agent: identityapi.AgentReference{
			Namespace: sbx.Namespace, AgentName: sbx.Annotations[AnnotationAgentName],
		},
		Sandbox: identityapi.SandboxReference{
			PodNamespace: sbx.Namespace, PodName: agentsv1alpha1.PodNameFor(sbx),
			SandboxID: sandboxid.Resolve(sbx), SandboxName: sbx.Name, SandboxUID: string(sbx.UID),
		},
	}, string(sbx.Status.PodInfo.PodUID), opts.renewAgentToken)
	if err != nil {
		return nil, err
	}
	return &TokenResponse{
		RequestID: resp.RequestID, AccessToken: string(resp.AccessToken), SandboxClientID: resp.SandboxClientID,
		AccessTokenExpiration: resp.AccessTokenExpiration.UTC().Format(time.RFC3339),
	}, nil
}

const trustedTokenParent = `
for d in / /var /var/opt; do
    [ ! -L "$d" ] && [ -d "$d" ] || exit 1
    [ "$(stat -c %u -- "$d")" = 0 ] || exit 1
    mode=$(stat -c %a -- "$d")
    [ "$((0$mode & 022))" = 0 ] || exit 1
done
parent=${1%/*}
[ ! -L "$parent" ] || exit 1
`

const stageAgentToken = trustedTokenParent + `
if [ ! -d "$parent" ]; then
    mkdir -m 700 -- "$parent" || [ -d "$parent" ]
fi
[ ! -L "$parent" ] && [ "$(stat -c '%u:%a' -- "$parent")" = 0:700 ] || exit 1
umask 077
set -C
: > "$1"
`

const publishAgentToken = trustedTokenParent + `
[ -d "$parent" ] && [ "$(stat -c '%u:%a' -- "$parent")" = 0:700 ] || exit 1
[ ! -L "$1" ] && [ -f "$1" ] && [ "$(stat -c '%u:%h' -- "$1")" = 0:1 ] || exit 1
chmod 600 -- "$1"
mv -fT -- "$1" "$2"
`

const removeStagedAgentToken = trustedTokenParent + `
[ -d "$parent" ] && [ "$(stat -c '%u:%a' -- "$parent")" = 0:700 ] || exit 1
rm -f -- "$1"
`

func (p *agentTokenProvider) PropagateSecurityToken(ctx context.Context, sbx *agentsv1alpha1.Sandbox, resp *TokenResponse, opts ...agentsruntime.Option) error {
	if !IsIDTokenRequested(sbx) {
		return p.fallback.PropagateSecurityToken(ctx, sbx, resp, opts...)
	}
	if resp == nil || resp.AccessToken == "" {
		return fmt.Errorf("cannot deliver an empty agent token")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	deliveryOption := agentsruntime.WithNoRedirects()
	if sbx.GetAnnotations()[agentsv1alpha1.AnnotationRuntimeTLSPort] != "" {
		deliveryOption = agentsruntime.WithRequiredTLS()
	}
	opts = append(append([]agentsruntime.Option(nil), opts...), deliveryOption)
	runtime := agentsruntime.NewRuntime(sbx, opts...)
	target := identityapi.AgentTokenFile
	staged := path.Join(path.Dir(target), ".agent-token-"+rand.Text())
	run := func(ctx context.Context, script string) error {
		result, err := runtime.Process().Run(ctx, agentsruntime.RunCommandRequest{
			ProcessConfig: &process.ProcessConfig{Cmd: "/bin/sh", Args: []string{"-eu", "-c", script, "agent-token", staged, target}},
			AuthUser:      "root", Timeout: 5 * time.Second, ProcessTimeout: 5 * time.Second,
			OutputOptions: agentsruntime.ProcessOutputOptions{MaxBytes: 128, SuppressResultLog: true},
		})
		if err != nil || !result.Exited || result.ExitCode != 0 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("runtime credential file operation failed")
		}
		return nil
	}
	if err := run(ctx, stageAgentToken); err != nil {
		return fmt.Errorf("prepare agent token file: %w", err)
	}
	result, err := runtime.Filesystem().Write(ctx, agentsruntime.WriteFileRequest{
		FilePath: staged, Content: []byte(resp.AccessToken), AuthUser: "root", Timeout: 5 * time.Second,
	})
	if err == nil && result.StatusCode >= http.StatusOK && result.StatusCode < http.StatusMultipleChoices {
		if err = run(ctx, publishAgentToken); err == nil {
			return nil
		}
		err = fmt.Errorf("publish agent token file: %w", err)
	} else {
		// Server-provided diagnostics may contain the uploaded token.
		err = fmt.Errorf("upload agent token file failed (HTTP status %d)", result.StatusCode)
		if ctx.Err() != nil {
			err = fmt.Errorf("upload agent token file: %w", ctx.Err())
		}
	}
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cleanupCancel()
	if cleanupErr := run(cleanupCtx, removeStagedAgentToken); cleanupErr != nil {
		return fmt.Errorf("%w; protected staging file cleanup failed: %w", err, cleanupErr)
	}
	return err
}

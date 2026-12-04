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

package agentidentity

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	agenttoken "github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
)

const controlPlaneURI = "spiffe://agents.kruise.io/control-plane/"

func isControlPlanePeer(state *tls.ConnectionState) bool {
	if state == nil || len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return false
	}
	uris := state.PeerCertificates[0].URIs
	if len(uris) != 1 {
		return false
	}
	switch uris[0].String() {
	case controlPlaneURI + "sandbox-manager", controlPlaneURI + "agent-sandbox-controller":
		return true
	default:
		return false
	}
}

func issueAgentTokenHandler(reader client.Reader, issuer *jwtissuer.Issuer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := setRequestID(w)
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if !isControlPlanePeer(r.TLS) {
			writeError(w, http.StatusForbidden, "untrusted control plane identity")
			return
		}
		var body identityapi.IssueAgentTokenRequest
		if err := decodeJSONRequest(w, r, 4096, map[string]any{
			"namespace": &body.Namespace, "sandbox_name": &body.SandboxName, "sandbox_uid": &body.SandboxUID,
		}); err != nil || len(validation.IsDNS1123Label(body.Namespace)) != 0 ||
			len(validation.IsDNS1123Subdomain(body.SandboxName)) != 0 || body.SandboxUID == "" {
			writeError(w, http.StatusBadRequest, "invalid sandbox reference")
			return
		}
		ctx := r.Context()
		var sbx agentsv1alpha1.Sandbox
		if err := reader.Get(ctx, client.ObjectKey{Namespace: body.Namespace, Name: body.SandboxName}, &sbx); err != nil {
			if !apierrors.IsNotFound(err) {
				klog.ErrorS(err, "Unable to read Sandbox for token issuance", "requestID", id)
			}
			writeError(w, http.StatusServiceUnavailable, "sandbox unavailable")
			return
		}
		if string(sbx.UID) != body.SandboxUID || !isLiveWorkload(&sbx) || !agenttoken.IsIDTokenRequested(&sbx) {
			writeError(w, http.StatusPreconditionFailed, "sandbox cannot receive an agent token")
			return
		}
		switch sbx.Status.Phase {
		case "", agentsv1alpha1.SandboxPending, agentsv1alpha1.SandboxRunning,
			agentsv1alpha1.SandboxResuming, agentsv1alpha1.SandboxUpgrading:
		default:
			writeError(w, http.StatusPreconditionFailed, "sandbox cannot receive an agent token")
			return
		}
		if sbx.Spec.Paused {
			writeError(w, http.StatusPreconditionFailed, "sandbox is paused")
			return
		}
		agentName := sbx.Annotations[agenttoken.AnnotationAgentName]
		var agent securityv1alpha1.AgentIdentity
		if err := reader.Get(ctx, client.ObjectKey{Namespace: sbx.Namespace, Name: agentName}, &agent); err != nil {
			if apierrors.IsNotFound(err) {
				writeError(w, http.StatusNotFound, "agent identity not found")
				return
			}
			klog.ErrorS(err, "Unable to read AgentIdentity for token issuance", "requestID", id)
			writeError(w, http.StatusServiceUnavailable, "agent identity unavailable")
			return
		}
		if !isAgentIdentityReady(&agent) {
			writeError(w, http.StatusPreconditionFailed, "agent identity is not ready")
			return
		}
		token, expiry, err := issuer.IssueAgentToken(jwtissuer.AgentBinding{
			Namespace: sbx.Namespace, AgentIdentityName: agentName, SandboxUID: string(sbx.UID),
		}, 0)
		if err != nil {
			klog.ErrorS(err, "Unable to sign agent token", "requestID", id)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		klog.InfoS("Issued agent token", "requestID", id, "sandbox", klog.KObj(&sbx), "sandboxUID", sbx.UID)
		writeJSONResponse(w, http.StatusOK, identityapi.IssueAgentTokenResponse{
			AgentToken: identityapi.Sensitive(token), ExpiresAt: expiry.UTC(), RequestID: id,
		})
	})
}

func setRequestID(w http.ResponseWriter) string {
	id := rand.Text()
	w.Header().Set("X-Request-ID", id)
	return id
}

// decodeJSONRequest accepts exactly one object and rejects unknown or duplicate keys.
func decodeJSONRequest(w http.ResponseWriter, r *http.Request, maxSize int64, fields map[string]any) error {
	if r.ContentLength > maxSize {
		return &http.MaxBytesError{Limit: maxSize}
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return errors.New("expected application/json")
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSize))
	first, err := d.Token()
	if err != nil {
		return err
	}
	if first != json.Delim('{') {
		return errors.New("expected a JSON object")
	}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok || fields[key] == nil {
			return errors.New("unknown or duplicate JSON key")
		}
		if err := d.Decode(fields[key]); err != nil {
			return err
		}
		delete(fields, key)
	}
	last, err := d.Token()
	if err != nil {
		return err
	}
	if last != json.Delim('}') {
		return errors.New("invalid JSON object")
	}
	if _, err := d.Token(); err == nil {
		return errors.New("unexpected trailing JSON content")
	} else if !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func requestBearerToken(r *http.Request) (string, error) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 || strings.Contains(values[0], ",") {
		return "", errors.New("expected one Authorization header")
	}
	return bearerToken(values[0])
}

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
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	authv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
)

const controlPlaneURI = "spiffe://agents.kruise.io/control-plane/"

type agentTokenHandler struct {
	client   client.Client
	issuer   *jwtissuer.Issuer
	mtlsOnly bool
	audience string
	admins   map[string]struct{}
}

func (h agentTokenHandler) acceptsControlPlanePeer(state *tls.ConnectionState) bool {
	if state == nil || len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return false
	}
	uris := state.PeerCertificates[0].URIs
	if len(uris) != 1 {
		return false
	}
	switch uris[0].String() {
	case controlPlaneURI + "agent-sandbox-controller":
		return true
	case controlPlaneURI + "sandbox-manager":
		return !h.mtlsOnly
	default:
		return false
	}
}

func (h agentTokenHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := setRequestID(w)
	if r.URL.Path != identityapi.AgentTokenPath {
		writeAgentTokenError(w, http.StatusNotFound, "NotFound", "unknown path")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAgentTokenError(w, http.StatusMethodNotAllowed, "InvalidMethod", "method not allowed")
		return
	}
	if !h.acceptsControlPlanePeer(r.TLS) {
		writeAgentTokenError(w, http.StatusForbidden, "NoPermission", "untrusted control plane identity")
		return
	}
	actions := r.Header.Values(identityapi.ActionHeader)
	if len(actions) != 1 || (actions[0] != identityapi.GetIdentityTokenAction && actions[0] != identityapi.RefreshTokenAction) {
		writeAgentTokenError(w, http.StatusBadRequest, "InvalidParameter", "invalid action")
		return
	}
	if !h.mtlsOnly && !h.authorize(w, r) {
		return
	}
	if actions[0] == identityapi.RefreshTokenAction {
		h.refresh(w, r)
		return
	}
	var body identityapi.IssueAgentTokenRequest
	if err := decodeJSONRequest(w, r, 4096, map[string]any{
		"tokenType": &body.TokenType, "agent": &body.Agent, "sandbox": &body.Sandbox,
	}); err != nil || !validIssueRequest(body) {
		writeAgentTokenError(w, http.StatusBadRequest, "InvalidParameter", "invalid agent or sandbox reference")
		return
	}
	var agent securityv1alpha1.AgentIdentity
	if err := h.client.Get(r.Context(), client.ObjectKey{Namespace: body.Agent.Namespace, Name: body.Agent.AgentName}, &agent); err != nil {
		if apierrors.IsNotFound(err) {
			writeAgentTokenError(w, http.StatusNotFound, "NotFound", "agent identity not found")
			return
		}
		klog.ErrorS(err, "Unable to read AgentIdentity for token issuance", "requestID", id)
		writeAgentTokenError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "agent identity unavailable")
		return
	}
	if !isAgentIdentityReady(&agent) {
		writeAgentTokenError(w, http.StatusPreconditionFailed, "FailedPrecondition", "agent identity is not ready")
		return
	}
	podUID, err := issuingPodUID(r.Context(), h.client, body.Sandbox)
	if err != nil {
		writeIssuingPodError(w, err)
		return
	}
	result, err := h.issuer.IssueAgentTokenPair(body, podUID)
	if err != nil {
		klog.ErrorS(err, "Unable to sign agent token", "requestID", id)
		writeAgentTokenError(w, http.StatusInternalServerError, "InternalError", "internal error")
		return
	}
	klog.InfoS("Issued agent token", "requestID", id, "sandbox", body.Sandbox.SandboxName, "sandboxUID", body.Sandbox.SandboxUID)
	result.RequestID = id
	writeJSONResponse(w, http.StatusOK, result)
}

func (h agentTokenHandler) authorize(w http.ResponseWriter, r *http.Request) bool {
	token, err := requestBearerToken(r)
	if err != nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeAgentTokenError(w, http.StatusUnauthorized, "Unauthorized", "missing or malformed bearer token")
		return false
	}
	review := &authv1.TokenReview{Spec: authv1.TokenReviewSpec{Token: token, Audiences: []string{h.audience}}}
	if err := h.client.Create(r.Context(), review); err != nil {
		// Do not log the review or upstream error: a diagnostic may echo the credential.
		writeAgentTokenError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "service account authentication unavailable")
		return false
	}
	if !review.Status.Authenticated || review.Status.Error != "" || !slices.Contains(review.Status.Audiences, h.audience) ||
		len(review.Status.User.Extra["authentication.kubernetes.io/pod-uid"]) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeAgentTokenError(w, http.StatusUnauthorized, "Unauthorized", "invalid service account token")
		return false
	}
	if _, ok := h.admins[review.Status.User.Username]; !ok {
		writeAgentTokenError(w, http.StatusForbidden, "NoPermission", "service account is not authorized to issue agent tokens")
		return false
	}
	return true
}

func validIssueRequest(req identityapi.IssueAgentTokenRequest) bool {
	return req.TokenType == identityapi.AgentTokenType && req.Agent.Namespace == req.Sandbox.PodNamespace &&
		len(validation.IsDNS1123Label(req.Agent.Namespace)) == 0 &&
		len(validation.IsDNS1123Subdomain(req.Agent.AgentName)) == 0 &&
		len(validation.IsDNS1123Subdomain(req.Sandbox.PodName)) == 0 &&
		len(validation.IsDNS1123Subdomain(req.Sandbox.SandboxName)) == 0 &&
		req.Sandbox.SandboxUID != "" && req.Sandbox.SandboxID != ""
}

func issuingPodMetadata() *metav1.PartialObjectMetadata {
	pod := &metav1.PartialObjectMetadata{}
	pod.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Pod"})
	return pod
}

var errInvalidIssuingPod = errors.New("pod does not match the sandbox instance")

func issuingPodUID(ctx context.Context, reader client.Reader, sandbox identityapi.SandboxReference) (string, error) {
	pod := issuingPodMetadata()
	if err := reader.Get(ctx, client.ObjectKey{Namespace: sandbox.PodNamespace, Name: sandbox.PodName}, pod); err != nil {
		return "", err
	}
	if pod.UID != "" && pod.DeletionTimestamp.IsZero() {
		for _, owner := range pod.OwnerReferences {
			groupVersion, err := schema.ParseGroupVersion(owner.APIVersion)
			if err == nil && groupVersion.Group == agentsv1alpha1.GroupVersion.Group && owner.Kind == "Sandbox" &&
				owner.Name == sandbox.SandboxName && string(owner.UID) == sandbox.SandboxUID && owner.Controller != nil && *owner.Controller {
				return string(pod.UID), nil
			}
		}
	}
	return "", errInvalidIssuingPod
}

func writeIssuingPodError(w http.ResponseWriter, err error) {
	if errors.Is(err, errInvalidIssuingPod) {
		writeAgentTokenError(w, http.StatusPreconditionFailed, "FailedPrecondition", "pod does not match the sandbox instance")
		return
	}
	if !apierrors.IsNotFound(err) {
		klog.ErrorS(err, "Unable to read Pod metadata for agent token", "requestID", w.Header().Get("X-Request-ID"))
	}
	writeAgentTokenError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "pod metadata unavailable")
}

func (h agentTokenHandler) refresh(w http.ResponseWriter, r *http.Request) {
	var body identityapi.RefreshAgentTokenRequest
	if err := decodeJSONRequest(w, r, 64<<10, map[string]any{
		"accessToken": &body.AccessToken, "refreshToken": &body.RefreshToken,
	}); err != nil || body.AccessToken == "" || body.RefreshToken == "" {
		writeAgentTokenError(w, http.StatusBadRequest, "InvalidParameter", "both tokens are required")
		return
	}
	var podErr error
	result, err := h.issuer.RefreshAgentTokenPair(body, func(ref identityapi.SandboxReference, uid string) error {
		var actual string
		actual, podErr = issuingPodUID(r.Context(), h.client, ref)
		if podErr == nil && actual != uid {
			podErr = errInvalidIssuingPod
		}
		return podErr
	})
	switch {
	case errors.Is(err, jwtissuer.ErrAgentTokenPairRejected):
		writeAgentTokenError(w, http.StatusUnauthorized, "Unauthorized", "invalid or expired token pair")
	case podErr != nil:
		writeIssuingPodError(w, podErr)
	case err != nil:
		klog.ErrorS(err, "Unable to refresh agent token", "requestID", w.Header().Get("X-Request-ID"))
		writeAgentTokenError(w, http.StatusInternalServerError, "InternalError", "internal error")
	default:
		result.RequestID = w.Header().Get("X-Request-ID")
		writeJSONResponse(w, http.StatusOK, result)
	}
}

func writeAgentTokenError(w http.ResponseWriter, status int, code, message string) {
	writeJSONResponse(w, status, identityapi.AgentTokenErrorResponse{
		RequestID: w.Header().Get("X-Request-ID"), Code: code, Message: message,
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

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
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-jose/go-jose/v4/jwt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	"github.com/openkruise/agents/pkg/agentidentity/authorization"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
	"github.com/openkruise/agents/pkg/identity/oidc"
)

// ExchangePrincipalTokenPath is where the ExchangePrincipalToken endpoint is
// served. It is item 2.7 of the phase plan and §7.3 of the proposal, built as
// plain HTTPS JSON rather than ConnectRPC per zmberg's "we can keep it
// simple, HTTPS is also acceptable" - the same choice IssueAgentToken (item
// 1.5) made. Named under /oauth2/ to sit alongside the OAuth callback path
// §7.5 defines, even though exchanging a Principal Token is not itself part
// of the OAuth2 authorization-code flow.
//
// This is a fixed top-level path on the combined mux AddIssuer builds, unlike
// DiscoveryPath and JWKSPath, which are served relative to the issuer URL's
// own base path so they stay reachable behind an ingress path prefix. If the
// issuer is ever deployed behind such a prefix, this path would need the same
// treatment; it is not given it here because nothing in this phase deploys
// one.
const ExchangePrincipalTokenPath = identityapi.ExchangePrincipalTokenPath

// maxExchangeRequestBodySize bounds the request body ExchangePrincipalToken
// will read. The body carries exactly one ID Token; even a large one is a few
// KiB of base64, so this is generous headroom rather than a tight fit.
const maxExchangeRequestBodySize = 16 << 10 // 16 KiB

// exchangePrincipalTokenHandler implements the ExchangePrincipalToken HTTP
// endpoint.
type exchangePrincipalTokenHandler struct {
	// reader is informer-backed, the same client AddIssuer and the other
	// controllers in this package read through: this handler runs on every
	// request, so a direct API read would put the apiserver in the hot path.
	reader client.Reader
	issuer *jwtissuer.Issuer
	// authorizer wraps reader. Held as its own field rather than constructed
	// per request, since nothing about it is request-scoped.
	authorizer *authorization.Authorizer
	// keys caches the JWKS of each issuer an ID token is verified against.
	keys    *jwksCache
	browser map[string]*browserClient
}

// newExchangePrincipalTokenHandler builds the handler. issuer must be
// non-nil: AddIssuer only ever constructs this handler once it already has a
// configured Issuer, so there is no opt-out path to thread through here.
func newExchangePrincipalTokenHandler(reader client.Reader, issuer *jwtissuer.Issuer) *exchangePrincipalTokenHandler {
	return &exchangePrincipalTokenHandler{
		reader:     reader,
		issuer:     issuer,
		authorizer: authorization.New(reader),
		keys:       newJWKSCache(),
	}
}

// ServeHTTP implements the exchange: verify the Agent Token in the
// Authorization header, authorize the exchange, verify the ID Token in the
// body, and mint a Principal Token.
//
// Authorization comes before the ID Token because it depends only on the
// verified Agent Token and reads nothing but the informer cache, while
// verifying the ID Token may call the issuer. An agent with no permission to
// exchange is refused without causing any outbound request.
//
// Status codes follow proposal §7.6's Connect error codes, mapped to the
// nearest HTTP equivalent since this is plain HTTPS JSON rather than
// ConnectRPC: unauthenticated -> 401, permission_denied -> 403,
// invalid_argument -> 400, unavailable -> 503, internal -> 500.
// failed_precondition maps to 412 here (an AgentIdentity, or the
// AgentAuthenticationConfig for the token's issuer, that exists but is not
// Ready), chosen over 409 because nothing about this request conflicts with
// another request in flight; it is the server-side state that is not yet in
// the precondition the request needs. An AgentIdentity that does not exist at
// all is a distinct case the proposal's own table does not fold into
// failed_precondition either (its own not_found code), so it is reported as
// 404.
//
// The outcomes section 9 asks to audit, a Principal Token issued and an
// exchange denied, are logged at the default level, naming the agent and its
// Sandbox and never a token or the user's subject.
//
// No response body here ever carries an internal error's own text, a token,
// or any other sensitive value: every message is one of the fixed strings
// below, and the real error is logged server-side only, consistent with the
// proposal's §9 requirement never to write tokens to logs and never to return
// internal detail to the caller.
func (h *exchangePrincipalTokenHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID := setRequestID(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx := r.Context()

	rawAgentToken, err := requestBearerToken(r)
	if err != nil {
		klog.V(4).InfoS("ExchangePrincipalToken rejected: missing or malformed Authorization header")
		writePrincipalTokenUnauthorized(w, "missing or malformed bearer token")
		return
	}

	agentClaims, err := h.issuer.VerifyAgentToken(rawAgentToken)
	if err != nil {
		klog.V(4).InfoS("ExchangePrincipalToken rejected: agent token did not verify", "requestID", requestID)
		writePrincipalTokenUnauthorized(w, "invalid agent token")
		return
	}
	namespace, agentIdentityName, sandboxUID := agentClaims.Namespace, agentClaims.AgentIdentityName, agentClaims.SandboxUID
	binding := jwtissuer.AgentBinding{Namespace: namespace, AgentIdentityName: agentIdentityName, SandboxUID: sandboxUID}

	var body identityapi.ExchangePrincipalTokenRequest
	if err := decodeJSONRequest(w, r, maxExchangeRequestBodySize, map[string]any{"id_token": &body.IDToken}); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusBadRequest, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "malformed request body")
		return
	}
	if body.IDToken == "" {
		writeError(w, http.StatusBadRequest, "id_token is required")
		return
	}

	if _, err := validateActiveWorkload(ctx, h.reader, binding); err != nil {
		if errors.Is(err, errInactiveWorkload) {
			writePrincipalTokenUnauthorized(w, "sandbox identity is no longer active")
		} else {
			klog.ErrorS(err, "ExchangePrincipalToken: could not read workload", "requestID", requestID)
			writeError(w, http.StatusInternalServerError, "internal error")
		}
		return
	}

	identity := &securityv1alpha1.AgentIdentity{}
	identityKey := client.ObjectKey{Namespace: namespace, Name: agentIdentityName}
	if err := h.reader.Get(ctx, identityKey, identity); err != nil {
		if apierrors.IsNotFound(err) {
			klog.V(4).InfoS("ExchangePrincipalToken rejected: AgentIdentity not found",
				"namespace", namespace, "agentIdentity", agentIdentityName)
			writeError(w, http.StatusNotFound, "agent identity not found")
			return
		}
		klog.ErrorS(err, "ExchangePrincipalToken: get AgentIdentity failed",
			"namespace", namespace, "agentIdentity", agentIdentityName)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !isAgentIdentityReady(identity) {
		klog.V(4).InfoS("ExchangePrincipalToken rejected: AgentIdentity not Ready",
			"namespace", namespace, "agentIdentity", agentIdentityName)
		writeError(w, http.StatusPreconditionFailed, "agent identity is not ready")
		return
	}

	decision, err := h.authorizer.Authorize(ctx, authorization.Request{
		Namespace:     namespace,
		AgentIdentity: agentIdentityName,
		Action:        securityv1alpha1.ActionExchangePrincipalToken,
		Resource:      "AgentIdentity/" + agentIdentityName,
	})
	if err != nil {
		klog.ErrorS(err, "ExchangePrincipalToken: authorization check failed",
			"namespace", namespace, "agentIdentity", agentIdentityName)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !decision.Allowed {
		klog.InfoS("ExchangePrincipalToken denied", "namespace", namespace,
			"agentIdentity", agentIdentityName, "sandboxUID", sandboxUID, "reason", decision.Reason, "requestID", requestID)
		writeError(w, http.StatusForbidden, "not permitted")
		return
	}

	verifiedID, err := verifyIDToken(ctx, h.reader, h.keys, namespace, identity, string(body.IDToken), h.browser)
	if err != nil {
		writeIDTokenFailure(w, err, namespace, agentIdentityName)
		return
	}

	principalToken, expiresAt, err := h.issuer.IssuePrincipalToken(jwtissuer.PrincipalBinding{
		IDToken: string(body.IDToken),
		Issuer:  verifiedID.Issuer,
		Subject: verifiedID.Subject,
		Agent:   binding,
	}, 0)
	if err != nil {
		klog.ErrorS(err, "ExchangePrincipalToken: issue principal token failed",
			"namespace", namespace, "agentIdentity", agentIdentityName)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	tokenID, err := issuedTokenID(principalToken)
	if err != nil {
		// The token was signed just above, so this is a bug rather than a
		// request failure. The audit record goes out without the jti.
		klog.ErrorS(err, "ExchangePrincipalToken: read the issued token's jti",
			"namespace", namespace, "agentIdentity", agentIdentityName)
	}
	klog.InfoS("ExchangePrincipalToken issued a principal token",
		"namespace", namespace, "agentIdentity", agentIdentityName, "sandboxUID", sandboxUID,
		"jti", tokenID, "userIssuer", verifiedID.Issuer, "expiresAt", expiresAt, "requestID", requestID)
	writeJSONResponse(w, http.StatusOK, identityapi.ExchangePrincipalTokenResponse{
		PrincipalToken: identityapi.Sensitive(principalToken),
		ExpiresAt:      expiresAt.UTC(),
		RequestID:      requestID,
	})
}

// isAgentIdentityReady reports whether identity's Ready condition describes
// its current generation and is True. Mirrors isAuthConfigReady: a bare
// Ready=True is not enough, since a status write can lag the generation it
// claims to describe.
func isAgentIdentityReady(identity *securityv1alpha1.AgentIdentity) bool {
	if !identity.DeletionTimestamp.IsZero() || identity.Status.ObservedGeneration != identity.Generation {
		return false
	}
	ready := apiMeta.FindStatusCondition(identity.Status.Conditions, securityv1alpha1.ConditionReady)
	return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == identity.Generation
}

// writeIDTokenFailure answers an ID Token that did not verify according to
// why, so a transient outage at the issuer is not reported as bad credentials
// that would send a client to discard a good token or log the user in again.
func writeIDTokenFailure(w http.ResponseWriter, err error, namespace, agentIdentityName string) {
	switch {
	case errors.Is(err, errIDTokenRejected):
		klog.V(4).InfoS("ExchangePrincipalToken rejected: ID token did not verify",
			"namespace", namespace, "agentIdentity", agentIdentityName, "requestID", w.Header().Get("X-Request-ID"))
		writePrincipalTokenUnauthorized(w, "invalid ID token")
	case errors.Is(err, errAuthConfigNotReady):
		klog.InfoS("ExchangePrincipalToken rejected: the ID token's authentication config is not ready",
			"namespace", namespace, "agentIdentity", agentIdentityName, "requestID", w.Header().Get("X-Request-ID"))
		writeError(w, http.StatusPreconditionFailed, "authentication config is not ready")
	case errors.Is(err, errIdentityProviderUnavailable):
		klog.InfoS("ExchangePrincipalToken: the ID token's issuer is unavailable",
			"namespace", namespace, "agentIdentity", agentIdentityName, "requestID", w.Header().Get("X-Request-ID"))
		writeError(w, http.StatusServiceUnavailable, "identity provider unavailable")
	default:
		klog.ErrorS(err, "ExchangePrincipalToken: verify ID token failed",
			"namespace", namespace, "agentIdentity", agentIdentityName)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// issuedTokenID reads the jti of a token this process has just signed, for
// the audit record. Nothing else relies on it, so the signature is not
// checked again.
func issuedTokenID(rawToken string) (string, error) {
	parsed, err := jwt.ParseSigned(rawToken, oidc.SignatureAlgorithms)
	if err != nil {
		return "", err
	}
	var claims jwt.Claims
	if err := parsed.UnsafeClaimsWithoutVerification(&claims); err != nil {
		return "", err
	}
	return claims.ID, nil
}

// bearerToken extracts the token from an "Authorization: Bearer <token>"
// header value. The scheme is matched case-insensitively, as RFC 7235
// section 2.1 requires of every authentication scheme.
func bearerToken(header string) (string, error) {
	scheme, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", errors.New("missing bearer token")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", errors.New("empty bearer token")
	}
	return token, nil
}

// writeError writes a fixed, non-sensitive error message as the JSON body.
func writeError(w http.ResponseWriter, status int, message string) {
	writeErrorAtLevel(w, status, message, 2)
}

func writePrincipalTokenUnauthorized(w http.ResponseWriter, message string) {
	writeErrorAtLevel(w, http.StatusUnauthorized, message, 0)
}

func writeErrorAtLevel(w http.ResponseWriter, status int, message string, level klog.Level) {
	requestID := w.Header().Get("X-Request-ID")
	reason := strings.ReplaceAll(strings.ToLower(message), " ", "_")
	klog.V(level).InfoS("Identity request rejected", "requestID", requestID, "status", status, "reason", reason)
	writeJSONResponse(w, status, identityapi.ErrorResponse{Error: message, Reason: reason, RequestID: requestID})
}

// writeJSONResponse writes body as the JSON response, after the status line
// is already decided.
func writeJSONResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		// The status and headers are already written, so there is nothing
		// useful left to tell the client. Matches jwtissuer's serveJSON,
		// which does the same for the same reason.
		klog.ErrorS(err, "ExchangePrincipalToken: failed to encode response body")
	}
}

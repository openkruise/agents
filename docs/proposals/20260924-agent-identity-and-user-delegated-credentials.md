# Agent identity and user-delegated credentials

> This proposal defines the current OAuth2 provider contract and identity flow. The [GitHub OAuth2 3LO user journey](./20260924-github-oauth2-3lo-user-journey.md) illustrates a historical integration and is not a supported setup guide for this implementation.

## 1. Summary

This proposal defines a community-oriented solution for Agent identity and user-delegated credentials. It addresses two problems:

1. Proving which Agent or Sandbox originated a request.
2. Allowing an Agent to obtain a token for a user's third-party resources on demand after the user grants authorization.

The initial scope covers Keycloak user login, Agent Tokens, Principal Tokens, and configuration-driven OAuth2 user delegation. It supports only web-based Agent applications that maintain their own user sessions: the user ID Token and Sandbox Agent Token converge in the same application process. An external portal paired with a headless Sandbox requires an additional one-time delegation protocol and is outside the initial scope.

## 2. Goals and scope

### 2.1 Goals

- Use Kubernetes custom resource definitions (CRDs) to declare trusted OpenID Connect (OIDC) issuers, Agent identities, role-based access control (RBAC), and OAuth providers.
- Issue a short-lived Agent Token for each Sandbox.
- Exchange a user ID Token and an Agent Token for a lifetime-bounded Principal Token (72 hours by default).
- Use the Principal Token to retrieve or establish the user's OAuth2 delegation through a configured CredentialProvider.
- Support token refresh, delegation invalidation, encrypted storage, and multi-replica consistency.
- Preserve extensibility across OAuth providers and storage backends.

### 2.2 Non-goals

- Using a platform login token as a delegated resource token.
- Allowing a large language model (LLM) to read, select, store, or refresh tokens.
- Returning a delegated Refresh Token to a Sandbox.
- Implementing cross-process user delegation between an external portal and a headless Sandbox in the initial release.
- Supporting machine-to-machine (M2M) credential flows in the initial release.

## 3. Architecture and core flow

### 3.1 Participants

| Participant | Responsibility |
|---|---|
| Keycloak | Authenticates end users and issues OIDC ID Tokens |
| agent-sandbox-controller | Requests, propagates, and refreshes Agent Tokens based on Sandboxes and AgentIdentities when using the community identity manager |
| Agent application | Maintains user sessions, calls the identity SDK, opens authorization pages, and retries in the background |
| agent-identity-manager | Verifies identities, issues Principal Tokens, enforces Agent RBAC, and manages OAuth2 sessions, delegations, and refresh |
| OAuth2 authorization server | Presents the consent page and issues Authorization Codes and resource tokens |
| Third-party resource API | Accepts delegated Access Tokens for the operations they authorize |

Dependencies remain explicit: APIs and SDKs consume identity and credential capabilities. sandbox-manager and the controller integrate through neutral interfaces without depending on each other or leaking protocol models into Sandbox backend infrastructure.

### 3.2 Trust boundaries

1. Keycloak proves the end-user identity, not the Agent identity.
2. An Agent Token proves the workload identity, not the end-user identity.
3. A Principal Token associates a verified user with an Agent. It does not establish consent for a third-party resource.
4. A delegated Access Token is used only with its intended third-party resource API.
5. Client Secrets and Refresh Tokens are never returned to browsers or Sandboxes.
6. The LLM selects tools but does not handle tokens.

### 3.3 OAuth2 delegation interaction overview

The complete interaction starts by establishing the Agent and user identities. The resulting Principal Token then authorizes the OAuth2 delegation flow.

```text
Browser               Agent App                 Keycloak             identity manager          OAuth2 provider
   |                       |                         |                         |                      |
1. |                       |<---------- Agent Token -------------------------|                      |
   |                       |   via control plane and Agent Token Source       |                      |
   |                       |                         |                         |                      |
2. |-- Sign in ----------->|                         |                         |                      |
   |                       |                         |                         |                      |
3. |<-- Redirect URL ------|                         |                         |                      |
   |                       |                         |                         |                      |
4. |----------------------------------------------->|                         |                      |
   |              Authenticate with Keycloak        |                         |                      |
   |                       |                         |                         |                      |
5. |<========== Redirect with Authorization Code ==|                         |                      |
   |                       |                         |                         |                      |
6. |-- Login callback ---->|                         |                         |                      |
   |                       |                         |                         |                      |
7. |                       |-- Exchange code ------>|                         |                      |
   |                       |<-- ID Token ------------|                         |                      |
   |                       |                         |                         |                      |
8. |-- Use a tool -------->|                         |                         |                      |
   |                       |                         |                         |                      |
9. |                       |---------------- ExchangePrincipalToken -------->|                      |
   |                       |                 Agent Token + ID Token           |                      |
   |                       |<--------------- Principal Token -----------------|                      |
   |                       |                         |                         |                      |
10.|                       |---------------- GetResourceOAuth2Token -------->|                      |
   |                       |                 Principal, Provider, scopes      |                      |
   |                       |<--------------- AuthorizationRequired -----------|                      |
   |                       |                 AuthorizationURL                  |                      |
   |                       |                         |                         |                      |
11.|<-- URL / UI event ----|                         |                         |                      |
   |                       |                         |                         |                      |
12.|-- Open the selected Provider's authorization URL ----------------------------------------------->|
   |                                 User grants consent                                              |
13.|<=========================== Redirect to the shared callback =====================================|
14.|-- GET /oauth2/callback (code, state, iss) -------------------------------->|                      |
15.|                       |                         |                         | Check iss and claim  |
   |                       |                         |                         |-- Exchange code ---->|
   |                       |                         |                         |<-- OAuth2 tokens ----|
   |                       |                         |                         | Verify and store     |
16.|<-- HTTP 200: authorization succeeded; try to close popup ------------------|                      |
17.|                       |---------------- Retry resource request --------->|                      |
   |                       |<--------------- TokenReady -----------------------|                      |
```

The browser follows the authorization server's redirect to the shared callback. The identity manager finds the Provider from the pending session, verifies the issuer, and saves the delegation after code exchange before showing success. The popup does not return to the Agent application. The Agent keeps its original login session and retries the same resource request in the background, without another click or Keycloak round trip.

## 4. Identity and token model

| Credential | Issuer | Consumer | Purpose |
|---|---|---|---|
| Keycloak ID Token | Keycloak | Agent application, identity manager | Proves the end-user identity |
| Agent Token | identity manager | Sandbox Agent | Proves the Agent or Sandbox workload identity |
| Principal Token | identity manager | identity manager resource endpoint | Associates a user with an Agent until expiry (72 hours by default) |
| OAuth2 Authorization Code | OAuth2 authorization server | identity manager callback | Exchanged once for a delegated credential |
| Delegated Access Token | OAuth2 authorization server | third-party resource API | Authorizes the Agent tool's resource calls |
| Delegated Refresh Token | OAuth2 authorization server, optional | identity manager | Renews the delegated Access Token |
| Sandbox Gateway Access Token | identity manager | Sandbox caller | Accesses Sandbox Gateway, independently of OAuth2 delegation |

An Agent Token must bind trusted Sandbox information. The authenticated control-plane caller supplies the AgentIdentity reference and Sandbox identity. The issuer verifies the Pod owner, reads the Pod UID, and signs the workload claims. Sandbox applications cannot assert those values themselves.

A Principal Token records a verified association between one user and one Agent. It does not record that the user has authorized any particular Provider: Provider authorization, Agent RBAC, and scopes are checked separately on every request.

It separates the identifier of a single token from the user identity used to find long-lived delegation records. Those are different things with different lifetimes, and conflating them forced one value to be both.

- **`jti` identifies the token.** It is fresh and random for every issuance. Re-exchanging, or the same user moving to another Sandbox, produces a different `jti`. Nothing looks a delegation up by it.
- **`userinfo` carries the user identity.** It holds the already-validated original ID Token under authenticated encryption, so the service can later decrypt it and recover the user's `iss` and `sub` rather than holding only an irreversible hash. The decryption key is held by the service alone and is managed separately from the JWT signing key.
- **`sub` is an opaque per-token subject.** It no longer needs to be stable across issuances, because it is no longer what locates a delegation.
- **`act` binds the Agent.** It carries `namespace` and `agent_identity_name` as separate claims derived from the verified Agent Token. The delegation key consumes both directly. Agent Tokens issued by the community control-plane endpoint no longer carry a Sandbox UID, so Principal Tokens exchanged from them omit `act.sandbox_uid`.
- **`aud` restricts the receiving service**, and the outer JWT remains signed.

The original `issuer`, `subject`, username, and email never appear in cleartext in the token. They are recoverable only by the service holding the `userinfo` decryption key.

The Credential API must still read the latest AgentRoleBinding for every request; historical authorization cannot be embedded permanently in a token.

A Principal Token lasts 72 hours by default and may outlive the ID Token it was exchanged from. The ID Token must be valid and unexpired at the moment of exchange, and the encrypted `userinfo` is a snapshot of that authentication rather than an extension of it: once issued, the Principal Token's own expiry governs, and the ID Token's expiry no longer does. This must not be read as prolonging the ID Token.

Disabling a user at the IdP does not revoke an already-issued Principal Token by `jti`. The resource endpoint enforces the token's own expiry; other JWT verification may allow up to one minute of clock skew. Each credential request rechecks the current Agent permissions and delegation. Changes to cluster authorization take effect once the serving replica's informer observes them. Sandbox pause, deletion, and reassignment do not revoke an already-issued Agent or Principal Token. The service cannot revoke a delegated Access Token that it has already returned.

Agent Tokens and Principal Tokens use asymmetric signatures, `kid`, and JSON Web Key Sets (JWKS). They may share a rotating key set, but `token_type` and distinct audiences must prevent interchangeability.

## 5. Kubernetes API design

### 5.1 Common conventions

All resources are namespaced CRDs in `security.agents.kruise.io/v1alpha1`. References are restricted to the same namespace by default. The API defines five resource kinds:

| Kind | Purpose |
|---|---|
| `AgentAuthenticationConfig` | Declares a trusted OIDC issuer |
| `AgentIdentity` | Declares a logical Agent and its allowed user authentication sources |
| `AgentRole` | Declares permitted identity and credential actions |
| `AgentRoleBinding` | Binds an AgentRole to an AgentIdentity |
| `CredentialProvider` | Declares a third-party OAuth client and user delegation policy |

All CRDs enable the status subresource. Common status fields include at least `observedGeneration` and `conditions`. `Ready=True` means the current generation passed validation and its dependencies are available. Status, events, and logs must not contain tokens, Authorization Codes, Client Secrets, complete `state` values, or Proof Key for Code Exchange (PKCE) verifiers.

### 5.2 AgentAuthenticationConfig

Key fields:

- `type` supports only `JWT` in the initial release.
- `jwt.discoveryUrl` must be an absolute HTTPS URL for an OIDC Discovery document.
- `jwt.certificateAuthority` optionally contains PEM-encoded CA certificates for this issuer's Discovery and JWKS HTTPS connections. If omitted, the system trust store is used; if set, only the supplied CAs are trusted for those connections. An edit takes effect through reconciliation without restarting the identity manager. This setting does not change the allowed network destinations or the trust store for other requests.
- `jwt.allowedAudience` contains 1 to 32 unique values.
- The controller obtains `issuer` and `jwks_uri` from Discovery. ID Token validation requires an exact `iss` match.

```yaml
apiVersion: security.agents.kruise.io/v1alpha1
kind: AgentAuthenticationConfig
metadata:
  name: keycloak
  namespace: team-a
spec:
  type: JWT
  jwt:
    discoveryUrl: https://keycloak.example.com/realms/agents/.well-known/openid-configuration
    allowedAudience:
      - sample-agent
```

### 5.3 AgentIdentity

Key fields:

- `authenticationRefs` references at least one `AgentAuthenticationConfig` in the same namespace.

The initial release does not expose a `tokenPolicy` in `AgentIdentity`. Server-side policy controls the lifetimes of Agent Tokens and Principal Tokens.

```yaml
apiVersion: security.agents.kruise.io/v1alpha1
kind: AgentIdentity
metadata:
  name: sample-agent
  namespace: team-a
spec:
  authenticationRefs:
    - apiGroup: security.agents.kruise.io
      kind: AgentAuthenticationConfig
      name: keycloak
```

A Sandbox selects an AgentIdentity through an annotation:

```yaml
metadata:
  annotations:
    security.agents.kruise.io/agent-name: sample-agent
```

The name must resolve to a Ready AgentIdentity in the current namespace. Otherwise, identity issuance fails and must not fall back to another token.

### 5.4 AgentRole

Supported actions:

| Action | Resource | Meaning |
|---|---|---|
| `ExchangePrincipalToken` | `*` only | Lets each bound AgentIdentity exchange a Principal Token using its own Agent Token |
| `GetResourceOAuth2Token` | `CredentialProvider/<name>` | Gets a resource token or creates an authorization session |

Rules have Allow semantics only. A request is denied when no rule matches. For exchange, the AgentRoleBinding determines which AgentIdentity receives the permission. The action has no separate resource target; `resources: ["*"]` is required. For credential access, the rule must name each allowed CredentialProvider exactly; wildcards are not allowed.

Named `AgentIdentity/<name>` exchange rules no longer grant permission. Before replacing one with `resources: ["*"]`, review its bindings so that only the intended identities receive the exchange permission.

```yaml
apiVersion: security.agents.kruise.io/v1alpha1
kind: AgentRole
metadata:
  name: sample-agent-role
  namespace: team-a
spec:
  rules:
    - actions:
        - ExchangePrincipalToken
      resources:
        - "*"
    - actions:
        - GetResourceOAuth2Token
      resources:
        - CredentialProvider/external-oauth
```

### 5.5 AgentRoleBinding

`agentRoleRef` and `agentIdentityRef` reference an AgentRole and AgentIdentity in the same namespace. Both references are immutable after creation. Each binding targets one AgentIdentity. Create multiple bindings when the same AgentIdentity needs multiple roles; their Allow rules are combined. After a binding is deleted, new requests stop using it once the serving replica's informer observes the change. Role and Binding status reports dependency readiness and does not grant permissions.

```yaml
apiVersion: security.agents.kruise.io/v1alpha1
kind: AgentRoleBinding
metadata:
  name: sample-agent-binding
  namespace: team-a
spec:
  agentRoleRef:
    apiGroup: security.agents.kruise.io
    kind: AgentRole
    name: sample-agent-role
  agentIdentityRef:
    name: sample-agent
```

### 5.6 CredentialProvider

Key fields:

- `type` supports only `oauth2` in the initial release.
- `grantType` supports only `userDelegation` in the initial release.
- Configure `discovery.issuer`, `discovery.authorizationEndpoint`, and `discovery.tokenEndpoint` for each authorization server. Use absolute HTTPS URLs without query, fragment, or user information. The `issuer` must exactly match the authorization response's RFC 9207 `iss`; it is an identifier, not a discovery or token URL.
- Register a confidential client that supports Authorization Code with S256 PKCE, `client_secret_basic`, and Bearer tokens. The manager does not select behavior based on the provider's name.
- Configure the deployment's `--oauth2-token-endpoints` as a comma-separated list of exact token endpoint URLs. An empty list permits no delegation traffic and does not disable Principal Token exchange. `Ready=True` and `status.callbackUrl` report local resource and Secret readiness; they do not confirm the endpoint is allowed at runtime, that the OAuth app has registered the redirect URI, or that the authorization server supports this contract.
- `clientSecret.secretKeyRef.name` and `key` reference a Kubernetes Secret in the same namespace.
- When `--encryption-key-dir` is set, configure `--issuer-url` as the identity manager's public HTTPS origin without a path prefix, for example `https://identity.example.com`. The manager serves `/oauth2/callback` at the root of this origin and uses the resulting URL for all providers in the deployment. The requirement applies even when `--oauth2-token-endpoints` is empty because the manager still initializes the callback at startup.
- For a ready provider, the controller reports that URL in the read-only `status.callbackUrl` field. Register that exact URL with the third-party OAuth app.
- `allowedScopes` must contain 1 to 32 unique values. Explicitly requested scopes must be a subset.

```yaml
apiVersion: security.agents.kruise.io/v1alpha1
kind: CredentialProvider
metadata:
  name: external-oauth
  namespace: team-a
spec:
  type: oauth2
  oauth2:
    grantType: userDelegation
    discovery:
      issuer: "https://auth.example.com"
      authorizationEndpoint: "https://auth.example.com/oauth2/authorize"
      tokenEndpoint: "https://auth.example.com/oauth2/token"
    client:
      clientId: <registered-client-id>
      clientSecret:
        secretKeyRef:
          name: external-oauth-client
          key: client-secret
    userDelegation:
      allowedScopes:
        - "read:items"
        - "write:items"
```

### 5.7 Validation and deletion

Admission validates structure, reference types, URLs, actions and resources, and OAuth2 field combinations. It does not perform network calls. The controller verifies dependency availability, loads Secrets, and updates Provider readiness.

- Deleting an AuthenticationConfig, Role, or AgentIdentity does not cascade to referring resources. Those resources transition to `Ready=False`.
- Deleting a RoleBinding stops granting permissions to new requests once observed by the serving replica.
- Deleting a CredentialProvider makes existing sessions and delegations unusable once observed. Recreating a Provider with the same name does not restore the old grant: each record is bound to the original Provider UID. A leader-only maintenance task reclaims orphaned records at startup, after observed deletion, and every minute. It lists only through the informer-backed client, confirms suspected orphans with a bounded, name-specific authoritative `Get`, and deletes with both Secret UID and `resourceVersion` preconditions. Normal requests do not bypass the cache. Unbound legacy records without ownership metadata are not guessed or deleted; abandoned sessions still expire normally.
- Deleting the Secret makes the Provider unavailable.

## 6. Protocol flows

### 6.1 Agent Token

When a Sandbox is created, claimed, resumed, cloned, or reconstructed at runtime, the control plane reads its namespace, AgentIdentity, and Sandbox UID from the trusted Sandbox object. It asks the identity manager to issue a short-lived Agent Token and propagates the token through a protected file, Container Storage Interface (CSI), or runtime RPC. The default read path is:

```text
/var/opt/sandbox/agent-token
```

Tokens must not be written to Sandbox CRs, annotations, events, logs, or ordinary environment variables. A clone must receive an independent token issued for its new Sandbox UID. The token is reissued and atomically replaced before expiration and after resume.

### 6.2 User login and Principal Token

A web-based Agent uses the Keycloak Authorization Code Flow to establish a user session. The login `state`, OIDC `nonce`, and PKCE values remain completely separate from the subsequent OAuth2 delegation session.

When an external credential is first required:

```text
Keycloak ID Token + Agent Token
  → ExchangePrincipalToken
  → Validate both tokens, AgentIdentity, and AgentRole
  → Principal Token
```

The user ID Token and Agent Token must converge in the Agent application process. An SDK client may be shared across the process, but the current user session must be passed through `context.Context` or an explicit parameter. It must not be stored in a shared mutable field.

### 6.3 Get a delegated OAuth2 token

`GetResourceOAuth2Token` returns one of two mutually exclusive results:

```text
TokenReady
  → Access Token, token type, expiration time, and granted scopes

AuthorizationRequired
  → Authorization URL and expiration time
```

`AuthorizationRequired` is a normal business result, not an authentication error. The SDK returns it to the Agent application. The application opens the authorization page and starts background retries. The SDK does not open a browser.

Background retries must:

- Call only the resource endpoint with the original Principal Token, user session, Provider, and scopes. Do not exchange a replacement Principal while waiting.
- Reuse an unexpired pending slot only for the same namespace, exact user issuer and subject, Principal `jti`, AgentIdentity, Provider, and normalized scope set.
- Use backoff with jitter.
- Stop at the earlier of the response `expires_at` and the request context deadline.
- Stop on `TokenReady`, cancellation, authorization timeout, or a non-retryable error.
- Never poll the callback endpoint or retry indefinitely.

### 6.4 OAuth session and callback

A session stores at least:

```text
state digest and encrypted OAuth2 authorization URL
PKCE verifier
namespace and Principal jti
AgentIdentity name and UID
exact userIssuer and userSubject
CredentialProvider name, UID and configuration fingerprint
requested scopes and redirect URI
created-at / expires-at
status / version
```

All OAuth clients served by the deployment register the same callback:

```text
https://identity.example.com/oauth2/callback
```

The pending slot binds a single Principal issuance; the standing delegation uses the exact user issuer and subject instead of that issuance's `jti`. Both come from the verified Principal Token, never from callback parameters.

The link opens the configured authorization endpoint directly. There is no prerequisite account mapping or second Keycloak login. The identity service neither sets nor reads an authorization cookie. It indexes the high-entropy `state` by digest and stores the authorization URL and PKCE verifier in the encrypted session.

The shared callback finds the pending attempt by `state` digest and loads its assigned Provider. Before claiming the attempt with compare-and-swap (CAS) or exchanging the code, it requires the response's `iss` to exactly match that Provider's configured issuer. The issuer in the response never selects a Provider or an endpoint. The manager then exchanges the code at the configured token endpoint using the stored PKCE verifier. The service uses the platform identity in the stored attempt; it does not verify the current browser against the app's login session. Treat the URL as sensitive: if another person opens it and grants consent, their third-party grant is stored for the original requester.

```text
Pending -- OAuth2 callback claims with CAS --> Exchanging
Exchanging -- exchange and encrypted persistence succeed --> Completed
Exchanging -- exchange or persistence fails --> Failed
```

Only an unexpired `Pending` session can transition to `Exchanging` at the callback. Rejected callbacks and replays do not redeem the code. Before exchange and again before persisting credentials, the service rechecks the AgentIdentity and its permissions, Provider identity and configuration, scopes, and pending-session expiry.

### 6.5 Token refresh and invalidation

Every delegation read checks the state, scopes, and Access Token expiration:

- If the token is valid, return `TokenReady`.
- If the token is near expiration and a Refresh Token exists, perform a singleflight refresh and update it atomically.
- If no Refresh Token exists or the OAuth provider returns `invalid_grant`, mark the delegation as requiring reauthorization and return a new `AuthorizationRequired` result.
- Require a Bearer token whose effective scope set exactly matches the original grant on refresh. An omitted `scope` retains the original grant. An invalid response, a changed scope set, or a temporary server failure does not produce a usable credential or clear the grant.
- This OAuth2 flow does not call a resource API to probe the token or the user's third-party account. It cannot detect immediate revocation of an already issued access token; only a refresh response such as `invalid_grant` can signal that the stored grant can no longer be renewed.

## 7. Service API contract

The token endpoints use HTTPS with `Content-Type: application/json`. Control-plane token responses and successful Principal Token exchange responses use `requestId`. Resource lookup responses and public token endpoint errors use `request_id`. Token endpoints also return `X-Request-ID`, and timestamps use UTC RFC 3339. The public listener serves discovery, JWKS, Principal exchange, resource lookup, and the OAuth2 callback. The control-plane listener serves only Agent Token issuance.

### 7.1 Sensitive fields

Go wire models wrap token and authorization URL fields in `tokenapi.Sensitive` to redact formatted and structured logs. JSON intentionally carries the actual value on the wire: never log request or response bodies, bearer headers, cookies, callback query strings, or redirect locations. Responses containing credentials or authorization links are not cacheable.

### 7.2 Issue Agent Tokens

The community listener routes by URL path and does not use an action header. It requires a certificate from the dedicated control-plane client CA with exactly one URI SAN: `spiffe://agents.kruise.io/control-plane/agent-sandbox-controller`. The sandbox-manager certificate is not authorized.

Set `--agent-token-issuer-url` to the control-plane listener's HTTPS origin. Configure the server CA bundle and the dedicated client certificate and key with `--agent-token-issuer-ca-file`, `--agent-token-issuer-client-cert-file`, and `--agent-token-issuer-client-key-file`. The client uses mTLS without a Bearer credential.

The community `POST /agent-tokens` request carries `tokenType: "Agent"`, `agent` (`namespace`, `agentName`), and `sandbox` (`podNamespace`, `podName`, `sandboxId`, `sandboxName`, `sandboxUid`). The server checks AgentIdentity readiness and verifies the Pod controller owner's Sandbox name and UID. It neither reads the Sandbox CR nor requires the Pod to be Ready. The control plane calls the same endpoint for initial issuance and replacement before expiration; no old token or separate refresh endpoint is needed.

HTTP 200 returns `requestId`, `accessToken`, and `accessTokenExpiration`. Errors carry `requestId`, `code`, `message`, and optional `reason`. In addition to the standard JWT claims, the signed Access Token carries `tokenType`, a fresh `tokenId`, and `sandboxId`. The SPIFFE-formatted `sub` names the AgentIdentity namespace and name and the Sandbox name. Pod metadata, Sandbox UID, and `sandboxClientId` are not Access Token claims. The default lifetime is one hour.

The Access Token is delivered through the TLS runtime API to `/var/opt/sandbox/agent-token`, and expiry is recorded only after a successful atomic replacement. Pod metadata is an informer snapshot, not an immediate revocation guarantee. Principal exchange, resource access, and the OAuth callback do not read or watch Sandbox CRs. They use the issued AgentIdentity and recheck current identity and authorization policy.

Upgrade the community control-plane caller and identity manager together. An older caller that expects a token pair cannot use the new response, and the identity manager does not serve `POST /` or `POST /agent-tokens/refresh`. Remove `--agent-envinfo-key-dir`, `--controlplane-mtls-only`, `--controlplane-service-account-audience`, and `--controlplane-admin-service-account` from existing community identity manager arguments if present. Principal Token exchange requires an Agent Token with audience `agent-identity-manager`. Tokens with the former audience are not accepted, even if they have not expired.

### 7.3 ExchangePrincipalToken

`POST /oauth2/exchange-principal-token` takes `Authorization: Bearer <agent-token>` and a JSON `userToken` field containing the user's OIDC ID Token. The caller cannot override the Agent or Sandbox identity.

HTTP 200 returns `accessToken` (the Principal Token), `accessTokenExpiration` (its expiration time), and `requestId`.

The server sets the Principal Token `aud` claim to `credential-provider`; callers cannot override it.

### 7.4 GetResourceOAuth2Token

`POST /oauth2/get-resource-oauth2-token` accepts only `Authorization: Bearer <principal-token>`. The JSON body contains `credential_provider_name` and optional `requested_scopes` (an array of strings).

A successful response contains `request_id` and exactly one of:

- `ready`: `access_token`, `token_type`, `expires_at` (or `null` if the server supplied no expiry), and `granted_scopes`.
- `authorization_required`: `authorization_url` at the selected Provider's authorization endpoint with state and S256 PKCE, and `expires_at`.

If `requested_scopes` is omitted or empty, all of the Provider's `allowedScopes` are requested. Explicit scopes must be a subset of `allowedScopes`. The manager compares exact, case-sensitive scope sets: an explicitly reported grant must match the request, regardless of order. A token response may omit `scope` when it is unchanged. Scope tokens follow RFC 6749's syntax and are separated by spaces; the manager does not infer scope implications or treat a comma as a separator.

### 7.5 OAuth callback

```http
GET /oauth2/callback?code=...&state=...&iss=...
GET /oauth2/callback?error=...&error_description=...&state=...&iss=...
```

A successful authorization response must carry the RFC 9207 `iss` for the server bound to `state`. Missing, repeated, or mismatched `iss` is rejected before redeeming the code. A response with `error` never redeems a code. The callback requires neither a cookie nor a bearer token. Extra parameters cannot override the destination or namespace, Provider, Principal, Agent, or Sandbox.

Only after the delegation is saved does the callback return a `200 OK` HTML confirmation that attempts to close the popup and offers manual closure. An invalid callback, denied authorization, or exchange or persistence failure returns a browser-readable message without closing the window. Neither result redirects to the app or contains OAuth material. There is no separate completion endpoint or failure status in the resource API. The original resource request continues to poll for `ready` and may time out if authorization does not succeed.

### 7.6 Error semantics

Public token endpoint errors return a non-sensitive `error`, a machine-readable `reason`, and `request_id`. Use the HTTP status to classify retries.

| HTTP status | Typical cause | Handling |
|---|---|---|
| `400` | Invalid JSON or disallowed scopes | Correct the request |
| `401` | Missing or invalid bearer; user issuer is not accepted | Ordinary resource calls may exchange again once; while waiting, stop |
| `403` | Caller or Agent is not permitted | Do not retry automatically |
| `404` | AgentIdentity or Provider not found | Check configuration |
| `405` | Wrong method | Use the allowed method |
| `412` | Dependency not ready or Sandbox fails an issuance precondition | Check readiness and configuration |
| `503` | Unavailable dependency or concurrent state change | Use bounded backoff where appropriate |
| `500` | Internal error | Use the request ID for diagnosis |

`authorization_required` is a typed result, not an error code.

## 8. Storage and consistency

### 8.1 Delegation key

A user delegation is isolated by:

```text
namespace
userIssuer
userSubject
agentIdentityName
credentialProviderName
```

The user identity comes from the decrypted `userinfo` claim, and the Agent identity from the signed `act` claim. Neither can be supplied by the caller.

The key deliberately excludes the token's own identifier, the token strings, and the Sandbox UID. Tokens are reissued and Sandboxes come and go, but the relationship this key names, that this user authorizes this Agent to use this Provider, does not change because of either. Including any of them would make the same user re-authorize after moving to another Sandbox.

Different Sandboxes representing the same AgentIdentity therefore reuse one delegation, while a different Agent, a different user, or the same subject from a different issuer each resolve to their own record. The issuer is part of the key because a subject is only unique within the issuer that assigned it.

Granted scopes are stored in the delegation record and checked on every request rather than being part of the key. A narrower request does not create a second standing record, and cannot receive an existing token with broader grants.

This is a logical key. It is not a proposal to expose raw user identifiers in Secret names or labels: an implementation derives a stable opaque name from these parts, and the parts must be length-prefixed before they are combined so that two different keys cannot collide into one record.

Every read is still authorized against the current Principal Token and the latest AgentRoleBinding.

### 8.2 Default implementation

The initial implementation persists OAuth sessions and user delegations in Kubernetes Secrets:

- Sessions and delegations use separate Secrets with stable types and labels. Non-sensitive ownership annotations retain the exact Provider namespace, name, and immutable UID for cleanup, including names too long for a label. Pending sessions retain the attempt's Provider UID.
- Tokens and PKCE verifiers are encrypted with authenticated encryption with associated data (AEAD) before storage.
- A single `--encryption-key-dir` enables Principal Token exchange and OAuth2 delegation. The identity manager loads one keyring from protected files to seal Principal Token `userinfo` and persisted OAuth sessions and delegations, separate from JWT signing. The keys must not be stored with the encrypted credential Secrets or mounted into Sandboxes.
- Ciphertext records include `key_id`, nonce, algorithm, and schema version.
- `resourceVersion` and compare-and-swap (CAS) operations handle races among callbacks, refreshes, and invalidations.
- RBAC grants access to these Secrets only to the identity manager ServiceAccount.
- Base64 is not encryption.

Large-scale deployments may provide a database or Vault Store adapter but must preserve the same encryption, concurrency, and deletion semantics.

### 8.3 Cache

- Authorization reads current informer state on each request; informer propagation is not a linearizable revocation guarantee.
- Persistent Store versions protect writes across replicas. Local singleflight only coalesces refresh requests within one replica.
- Refresh Tokens are never returned to the Agent.

## 9. Authorization and security requirements

Before returning a delegated Access Token, the service must confirm all of the following: the Principal Token is valid; the AgentIdentity is ready and still accepts the user issuer; the AgentRoleBinding is current; the Role explicitly permits the target Provider; and the user delegation and scopes are valid. Failure of any check prevents token disclosure.

The implementation must satisfy these security requirements:

1. Validate every JWT signature, issuer, audience, time claim, and allowed algorithm.
2. Give OAuth `state` high entropy, a short lifetime, and single-use semantics. Store the PKCE verifier only on the server.
3. Register the exact `status.callbackUrl` with each OAuth2 client. Before exchanging a code, require the response's `iss` to match the issuer of the Provider bound to `state`.
4. In the initial release, allow Client Secrets to reference only Kubernetes Secrets in the same namespace.
5. Never write tokens, codes, complete `state` values, verifiers, or Client Secrets to logs, status, or events.
6. Never return Refresh Tokens to Sandboxes.
7. Isolate delegations by namespace, exact user issuer and subject recovered from `userinfo`, and AgentIdentity; require exact CredentialProvider authorization. Neither per-token `sub` nor `jti` is the standing delegation key.
8. Obtain OIDC endpoints from trusted configuration. OAuth2 code exchange and refresh send credentials only to the exact token endpoint URLs listed in the deployment, using public HTTPS without proxies or redirects. Resolved addresses are checked before connecting. The authorization URL is opened in the browser; the manager does not call it.
9. Use atomic state transitions and concurrency control for token storage updates.
10. Generate audit records without sensitive values for all issuance, exchange, authorization, refresh, and invalidation operations.

## 10. Modules and repository integration

Suggested modules:

- `api/security/v1alpha1`: five CRDs.
- `cmd/agent-identity-manager`: dependency assembly, process startup, and health checks.
- identity: Agent Tokens, Principal Tokens, and JWKS.
- authorization: AgentRole and AgentRoleBinding evaluation.
- credential: Provider registry, user-defined OAuth endpoint configuration, OAuth sessions, callbacks, and delegations.
- storage: Session and Delegation interfaces plus the default Kubernetes Secret adapter.
- Go SDK: HTTPS JSON client, file Token Source, session-scoped Principal Token cache, and typed results.

The shared SDK client receives the current application session through context. Its bounded Principal cache and singleflight exchanges are isolated by session, ID Token digest, and Agent Token digest. On logout, `ClearUserSession` removes only that session's entries and detaches its in-flight exchanges; old results cannot refill the cleared cache or overwrite a newer entry, and other sessions are unaffected. The application must stop using the logged-out session: an already-started call may complete, and clearing local state does not revoke issued JWTs. Authorization waits use only the original Principal and stop when it is unavailable; they never exchange a replacement.

Reconcilers use informer-backed clients to read CRDs and Secrets, resolve dependencies, update status, and refresh caches. Admission webhooks do not perform network calls. OIDC Discovery, JWKS, and Provider initialization use timeouts, backoff, jitter, and idempotent operations.

The identity path extends the repository's `IdentityProvider` abstraction and Sandbox token issuance, propagation, and lifecycle integration points. The existing `TokenKindIDToken` maps to the Sandbox Agent Token. `TokenKindAccessToken` still represents a Sandbox Gateway Access Token and must not map to a delegated Access Token.

## 11. Release scope and implementation order

This capability is disabled by default and does not add a global feature gate. Only Sandboxes that explicitly set `security.agents.kruise.io/agent-name` enter the secure identity path. Once selected, the path must fail closed and must not fall back to a random token when the identity manager is unavailable.

Recommended implementation phases:

1. Agent identity: AgentIdentity, Agent Token, and Claim, Resume, and Clone integration.
2. Principal identity: AuthenticationConfig, Keycloak, Principal Token, Role, and Binding.
3. OAuth2 user delegation: CredentialProvider, session, `state`, PKCE, shared callback, issuer validation, code exchange, encrypted storage, and typed results.
4. Production readiness: refresh, delegation invalidation, concurrency control, key rotation, auditing, and high availability.
5. Extensions: external Store or Vault adapters.

Recommended deployment order:

1. Install the CRDs, webhooks, and RBAC.
2. Deploy `agent-identity-manager` with signing and encryption keys, the public HTTPS `--issuer-url`, and the exact approved `--oauth2-token-endpoints`.
3. Configure the controller's mTLS client for Agent Token issuance. Create the identity, RBAC, and Provider resources and wait until they are Ready.
4. Register each Provider's `status.callbackUrl` with its OAuth2 client and verify the authorization server returns RFC 9207 `iss`. Check code exchange and refresh with each Provider before enabling the flow for real traffic.

## 12. Testing and acceptance

Tests cover at least:

- CRD defaulting, validation, references, and Ready status.
- OIDC and JWKS validation and rotation.
- Agent and Principal claims, Pod owner mismatches at Agent Token issuance, and permission denials. Principal exchange and resource access work without a Sandbox CR.
- `IssueAgentToken → ExchangePrincipalToken → GetResourceOAuth2Token`.
- Initial authorization, Pending Session reuse, background retries, user denial, expiration, and callback replay.
- Two Providers sharing one callback: the stored session selects the Provider, and missing, repeated, or mismatched `iss` prevents code exchange.
- Exact granted scope checks at exchange and refresh, including omitted and explicitly empty `scope`.
- Token isolation under concurrent access by multiple users, AgentIdentities, and namespaces; one AgentIdentity must not reuse another AgentIdentity's delegation.
- SDK logout isolation: clearing one session does not discard another user's in-flight Principal; later calls cannot join an old exchange, old results cannot refill the cleared cache, and authorization waits stop without another exchange.
- Token refresh, `invalid_grant`, delegation invalidation, and CAS races.
- Redaction of Secret ciphertext, logs, status, events, and RPC error details.
- Claim, Clone, Resume, token refresh, and runtime reconstruction.
- Unchanged behavior for existing Sandboxes that do not enable identity features.

For acceptance, the user only completes Keycloak login and grants consent at the configured authorization server. The Agent must automatically receive `TokenReady` in the background and resume the original tool call. Deleting a Binding, Provider, or AgentIdentity must stop new access once the serving replica observes the change. A confirmed `invalid_grant` on refresh requires reauthorization; a temporary failure must not discard the stored grant. Validate runtime file permissions and checkpoint or restore behavior with the target envd and snapshot implementation before enabling identity-enabled checkpoint workloads.

## 13. Related design

This proposal is a concrete implementation of the broader ideas in [Agent dynamic identity: SPIFFE workload identity and OAuth 2.0 token exchange](./20260727-agent-dynamic-identity-spiffe-token-exchange.md). That design defines the overall direction for dynamic Agent identity, SPIFFE workload identity, and OAuth 2.0 Token Exchange. This proposal narrows the initial implementation to Keycloak user identity, Agent Tokens, Principal Tokens, configuration-driven OAuth2 user delegation, and the corresponding CRDs, service APIs, storage model, and security constraints.

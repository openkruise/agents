# Historical design: GitHub OAuth2 3LO user journey for Agent Sandbox

> This document records an earlier design. It is not a setup or upgrade guide and makes no compatibility promise for old delegations, tokens, or SDKs. For current behavior, see [Agent identity and user-delegated credentials](./20260924-agent-identity-and-user-delegated-credentials.md). Its [OAuth2 provider contract](./20260924-agent-identity-and-user-delegated-credentials.md#56-credentialprovider) requires RFC 9207 `iss` on the shared callback, S256 PKCE, and `client_secret_basic`. The GitHub OAuth App flow below does not meet that contract. The current manager does not probe GitHub accounts or translate GitHub scopes.

The earlier design follows Alice's user journey to illustrate how Agent Sandbox identifies a user, proves an Agent identity, and obtains separate authorization to access a third-party API.

Alice opens the Agent and signs in. The first time the Agent needs GitHub access, it offers a direct GitHub authorization link. After Alice authorizes, the popup follows GitHub's redirect to the credential provider, which exchanges the code and stores the delegation. The original Agent page stays open and resumes its pending request. Behind those actions, the system establishes three independent trust relationships. A Keycloak ID Token proves that the current user is Alice. An Agent Token in the Sandbox proves which Agent the current program represents. The identity manager exchanges both tokens for a lifetime-bounded Principal Token (72 hours by default) that proves Alice is delegating authority to that Agent. Finally, the credential provider uses the delegation proof to obtain Alice's GitHub Access Token so the tool can call the GitHub API.

```text
Alice signs in to Keycloak
        ↓
Agent obtains Alice's ID Token
        +
Sandbox already holds an Agent Token
        ↓
identity manager verifies both identities
        ↓
Issues a Principal Token
        ↓
credential provider finds or establishes Alice's GitHub authorization
        ↓
Returns a GitHub Access Token
        ↓
Agent tool calls the GitHub API
```

No single token applies throughout this chain. The ID Token, Agent Token, Principal Token, and GitHub Access Token serve user login, workload identity, internal delegation, and external resource access, respectively. They are not interchangeable and must not be sent to the wrong recipient.

## Platform preparation in the earlier design

The earlier design put OAuth client configuration in the hands of the platform administrator, not Alice. It assumed:

1. A Keycloak Realm for Agent user identities, with users created in Keycloak or synchronized from an external directory or identity provider (IdP).
2. An Agent application registered as a Keycloak client to obtain an ID Token through the Authorization Code Flow.
3. Separate encryption keyrings for credentials and Principal Token `userinfo`. The current manager instead uses one keyring loaded through `--encryption-key-dir` for both, separate from JWT signing keys. See the [current storage design](./20260924-agent-identity-and-user-delegated-credentials.md#82-default-implementation).
4. A platform-level GitHub OAuth App pointed at the identity service's public `/oauth2/callback`, rather than an ephemeral Sandbox endpoint.
5. A `CredentialProvider/github-3lo` configured with fixed GitHub endpoints, an OAuth App Client ID, a same-namespace Secret reference, and `allowedScopes`.
6. `AgentRole` and `AgentRoleBinding` grants to exchange Principal Tokens and use `CredentialProvider/github-3lo`, plus dedicated control-plane credentials for Agent Token issuance. The Agent received only the public HTTPS endpoint and its own login configuration, not the platform's Client Secrets.

The Agent's Keycloak client and the GitHub OAuth App were independent in this design: one handled user login and the other handled GitHub authorization. They did not share credentials, callbacks, or `state`.

## Participants and responsibilities

| Participant | Primary responsibility | Credentials held or processed |
|---|---|---|
| Alice's browser | Hosts login and GitHub authorization interactions and automatically sends the Agent Session Cookie | Session Cookie and a briefly visible Authorization Code |
| Keycloak | Authenticates Alice and issues an OIDC ID Token to the Agent | User account, ID Token, and optional login Refresh Token |
| Sandbox Controller | Requests and injects an Agent Token when identity is enabled | Agent identity configuration and Agent Token |
| Agent application | Maintains user sessions, selects and runs tools, and calls the identity SDK | Current user ID Token and Agent Token read source |
| identity manager | Verifies user and Agent identities, enforces authorization, and issues Principal Tokens | Keycloak trust configuration, Agent identities, and RBAC rules |
| credential provider | Manages third-party OAuth sessions and delegated credentials and returns resource Access Tokens | GitHub Client Secret, Access Token, and Refresh Token |
| GitHub Authorization Server | Presents authorization and exchanges an Authorization Code for tokens | GitHub user authorization, Authorization Code, Access Token, and Refresh Token |
| GitHub API | Returns GitHub resources that Alice can access | GitHub Access Token |

The initial release uses a web-based Agent application running in a Sandbox as its baseline. The same application maintains the Keycloak login session and reads the Sandbox Agent Token from a protected path, so it can exchange a Principal Token within one request. A headless Agent paired with an external portal follows the same token semantics but cannot directly forward a user ID Token across processes. That topology requires a one-time delegation handle or an equivalent future protocol and is outside the initial scope.

## Phase 1: The Sandbox obtains an Agent Token

When an opted-in Sandbox is delivered, the control plane authenticates to the dedicated mTLS listener, requests a token bound to that Sandbox UID, and writes it through the TLS runtime API. The Agent reads `/var/opt/sandbox/agent-token` via its Token Source; it does not store static credentials in the image or application configuration.

```text
Create or claim Sandbox
        ↓
Controller determines logical Agent and Sandbox metadata
        ↓
Controller requests an Agent Token from the identity manager
        ↓
identity manager returns a short-lived Agent Token
        ↓
Controller propagates the token to the Sandbox runtime
        ↓
Agent reads from the Agent Token Source
```

The Agent Token answers:

```text
"Which Agent is the caller, and in which Sandbox workload is it running?"
```

It does not contain Alice's login state and cannot independently represent Alice. The implementation defines the exact claims. Conceptually, they include the Agent identifier, Sandbox identifier, issuer, audience, and expiration. A receiving service must validate the signature, `iss`, `aud`, and `exp`, then match the workload identity in the token against the current request context.

When the Agent Token expires, the Agent Token Source or workload identity component renews it. Tool code must not store or refresh the Agent Token directly.

## Phase 2: Alice signs in through Keycloak

When Alice first visits a web-based Agent, the complete sequence begins with the home page request:

```text
1. The browser opens the Agent home page: GET /
2. The Agent returns a login page with a Login button
3. Alice clicks Login
4. The browser requests the Agent endpoint: GET /login
5. The Agent reads the Keycloak issuer
6. The Agent retrieves the OIDC Discovery configuration
7. The Agent obtains authorization_endpoint from the configuration
8. The Agent returns HTTP 302 with a Location header
9. The browser automatically redirects to Keycloak
10. Alice signs in to Keycloak
11. Keycloak redirects to the Agent with an Authorization Code
12. The Agent backend sends the code to the Keycloak Token Endpoint
13. Keycloak returns an ID Token and any other required tokens
14. The Agent creates a local session and returns its Session ID through Set-Cookie
```

A typical configuration is:

```yaml
sso:
  clientId: sample-agent
  clientSecret: ${KEYCLOAK_CLIENT_SECRET}
  issuer: https://keycloak.example.com/realms/agent
  redirectUri: https://agent.example.com/callback
```

The `issuer` lets the Agent locate the standard OIDC Discovery URL:

```text
https://keycloak.example.com/realms/agent/.well-known/openid-configuration
```

The Agent obtains the Authorization Endpoint, Token Endpoint, and JWKS URL from the Discovery document instead of hard-coding a Keycloak login page in application logic.

### ID Token and session

A Keycloak ID Token usually uses JWT format. The following example shows a decoded JWT payload, not a complete token string:

```json
{
  "iss": "https://keycloak.example.com/realms/agent",
  "sub": "4f64c78c-6d3f-4c14-8b91-e758174b7932",
  "name": "Alice",
  "email": "alice@example.com",
  "aud": "sample-agent",
  "exp": 1790123456
}
```

The Agent uses `iss + sub` as the stable user identifier. Names, email addresses, and usernames can change and are unsuitable as primary user keys.

After login, the Agent typically stores this server-side mapping:

```text
Session ID
  → Alice's stable user identifier
  → Alice's ID Token
  → Login token expiration information
```

The browser stores only a Session Cookie such as:

```http
Set-Cookie: sample_agent_sid=login-1001; Path=/; HttpOnly; Secure; SameSite=Lax
```

The browser automatically includes it in subsequent requests:

```http
Cookie: sample_agent_sid=login-1001
```

The Agent uses the Session ID to find Alice's identity information. The ID Token must not be exposed to frontend scripts as a plaintext cookie.

## Phase 3: A user request triggers a tool call

Alice enters:

```text
show me my top 3 github repos
```

Responsibilities are divided as follows:

```text
LLM
  → Only decides to invoke the inspect_github_repos tool

inspect_github_repos
  → Knows that github-3lo credentials are required before accessing GitHub

identity SDK
  → Exchanges, caches, and expires Principal Tokens

identity and credential services
  → Determine whether Alice has authorized GitHub and manage third-party tokens
```

The LLM does not determine whether a token exists, access Client Secrets, or construct identity manager protocol requests.

The mapping between a tool and `CredentialProvider/github-3lo` must be explicit in code or configuration. `AgentRole` only determines whether the Agent may use the CredentialProvider. It does not tell an arbitrary tool which Provider to select.

## Phase 4: Exchange a Principal Token on demand

Successful Alice login does not need to issue a Principal Token immediately. The SDK exchanges one on demand when a tool first needs to call a downstream service on Alice's behalf.

```text
Current request session
  → Alice's ID Token

Agent Token Source
  → sample-agent's Agent Token

ID Token + Agent Token
  → ExchangePrincipalToken
  → Principal Token
```

The identity manager performs two sets of validation during the exchange.

For the ID Token:

1. Validate its signature against the trusted Keycloak Discovery and JWKS configuration.
2. Validate claims such as `iss`, `aud`, `exp`, and `nbf`.
3. Identify Alice from `iss + sub`.

For the Agent Token:

1. Validate the signature, issuer, audience, and expiration.
2. Confirm the target Agent and validate the Sandbox or workload binding.
3. Find the bound `AgentRole` through `AgentRoleBinding`.
4. Confirm that a rule permits `ExchangePrincipalToken`.

After validation, the identity manager issues a Principal Token with a default lifetime of 72 hours. Conceptually, it states:

```text
Alice delegates authority to sample-agent
```

The following payload illustrates the earlier claim layout, including `act.sandbox_uid`. It is not the current Principal Token format; see the [current identity and token model](./20260924-agent-identity-and-user-delegated-credentials.md#4-identity-and-token-model). Angle-bracketed values are placeholders, not a usable token:

```json
{
  "iss": "https://identity.example.com",
  "sub": "<random-per-token-base64url-subject>",
  "jti": "<independent-random-base64url-token-id>",
  "aud": "credential-provider",
  "token_type": "principal",
  "userinfo": "<base64url-encoded-AEAD-envelope>",
  "act": {
    "sub": "agent:team-a:sample-agent",
    "namespace": "team-a",
    "agent_identity_name": "sample-agent",
    "sandbox_uid": "<kubernetes-sandbox-uid>"
  },
  "iat": 1790120000,
  "nbf": 1790120000,
  "exp": 1790379200
}
```

In this payload:

- `sub` and `jti` are independent random 128-bit values encoded as unpadded base64url, fresh for every issuance. Neither locates a standing delegation.
- `userinfo` contains the verified original ID Token and Alice's exact `iss + sub` under authenticated encryption. Its associated data binds it to `jti`; its keyring is separate from JWT signing and credential storage keys. External user identity fields never appear in cleartext.
- `act.namespace`, `act.agent_identity_name`, and `act.sandbox_uid` bind the verified workload. `act.sub` must agree with the structured Agent fields.
- `aud=credential-provider` and `token_type=principal` prevent use as an Agent Token or GitHub Access Token.
- `exp` is 72 hours after `iat` in this example. The original ID Token must be valid at exchange; once issued, the Principal Token's own expiry governs. Disabling Alice at Keycloak does not revoke an already-issued Principal Token.

### Why not always send the ID Token and Agent Token

Submitting both original tokens to every downstream service could express the same basic identities, but a Principal Token creates a clearer internal trust boundary:

1. The Keycloak ID Token has the Agent application as its `aud` and is unsuitable for broad propagation across internal services.
2. Downstream services do not need separate integrations with Keycloak and the Agent Token issuer.
3. The identity manager validates the original identities once and centralizes delegation and RBAC decisions.
4. Downstream services trust only the identity manager and validate a lifetime-bounded JWT issued for them; every credential request still checks current workload, permissions, and delegation.
5. A fixed `aud=credential-provider` prevents a Principal Token from being reused by another service.

In the initial release, the identity manager sets `aud` to `credential-provider`; the caller cannot select another audience.

A Principal Token is not a token type mandated by OAuth2 or OIDC. It is the platform's internal security envelope for a user delegation to an Agent.

## Phase 5: Request Alice's GitHub credentials

A tool ultimately makes a call similar to:

```text
result, err := identityClient.GetResourceOAuth2Token(ctx, "github-3lo")
```

`GetResourceOAuth2Token` is a high-level credential API defined by the platform, not a standard OAuth2 or OIDC interface. Standard protocols define primitives such as Authorization Endpoints, Token Endpoints, Authorization Codes, and Refresh Tokens. They do not define an operation that looks up user authorization by `github-3lo`, initiates authorization when needed, and returns a usable token. The initial platform release exposes an HTTPS JSON contract and a Go SDK.

The SDK performs these operations internally:

```text
1. Read Alice's session and ID Token from ctx
2. Read the Agent Token from the Agent Token Source
3. Look up the cached Principal Token for Alice
4. Exchange another Principal Token if none exists or it is near expiration
5. Request github-3lo credentials with the Principal Token
6. Return one of two mutually exclusive results:
   TokenReady: includes a usable Access Token
   AuthorizationRequired: includes authorization_url and expires_at
```

`AuthorizationRequired` is a normal business result, not `401` or a general service error. The SDK returns this result to the application layer but does not open a browser.

The request to the credential provider conveys:

```text
Principal Token: Alice delegates authority to sample-agent
CredentialProvider: github-3lo
```

At this stage, Alice's original ID Token and Agent Token are normally no longer sent to the credential provider. They are sent only to the identity manager when a Principal Token is missing or must be renewed.

The method signature above is illustrative SDK usage. The normative headers, request fields, and response structure are defined in [Agent identity and user-delegated credentials](./20260924-agent-identity-and-user-delegated-credentials.md#7-service-api-contract) and must not be inferred from the pseudocode.

## Phase 6: The credential provider checks authorization records

The credential provider validates the Principal Token signature, `iss`, `aud`, and `exp`, then confirms that the Agent may perform:

```yaml
rules:
  - actions:
      - ExchangePrincipalToken
    resources:
      - "*"
  - actions:
      - GetResourceOAuth2Token
    resources:
      - CredentialProvider/github-3lo
```

It then queries the delegation record by:

```text
Namespace
Alice's exact Keycloak issuer and subject
AgentIdentity: sample-agent
CredentialProvider: github-3lo
```

AgentIdentity is part of the delegation storage key and is restored from the current Principal Token rather than supplied by the caller. Sandbox identity is not part of the key, so replicas and replacement Sandboxes for `sample-agent` may reuse its delegation. A different AgentIdentity must establish its own delegation even when it runs in the same namespace for Alice and uses `github-3lo`. Every read is authorized against AgentRoleBindings as observed by the serving replica.

The query returns one of two mutually exclusive typed-result branches:

```text
Valid credentials exist
  → TokenReady
  → Return or refresh the GitHub Access Token

No valid credentials exist
  → Create a single-use OAuth authorization session
  → AuthorizationRequired
  → Return authorization_url and expires_at
```

## Phase 7: Complete GitHub authorization on first use

On the first call, the credential provider creates a short-lived OAuth session for Alice and stores:

```text
digest of random GitHub state
Alice's exact Keycloak issuer and subject, plus the original Principal jti
requesting AgentIdentity name and UID
Sandbox name and immutable UID
CredentialProvider name, UID and configuration fingerprint
requested scopes, GitHub callback URI, creation and expiration times
PKCE code_verifier and GitHub authorization URL, sealed at rest
```

The Agent frontend can open the GitHub URL returned in `authorization_required.authorization_url` in a popup, with a manual link if the browser blocks it. Alice can select any GitHub account she controls; the Principal Token identifies the platform user and Agent, not a GitHub account. There is no separate Keycloak confirmation and no identity-service authorization cookie. Alice must not share the link: the callback does not check the browser's Agent login, so someone else authorizing through the link would bind their GitHub account to Alice's pending delegation.

### Which service receives the GitHub callback

GitHub does not return the Authorization Code to an ephemeral Sandbox. The Redirect URI registered for the GitHub OAuth App points to the credential provider's stable public endpoint, for example:

```text
https://identity.example.com/oauth2/callback
```

One fixed endpoint allows a platform-level GitHub OAuth App to serve multiple namespaces and users. The credential provider hashes the high-entropy `state` value and finds the unique OAuth session. It then restores the namespace, CredentialProvider, Alice, AgentIdentity, and Sandbox UID from that session. The callback query must not supply this context. A production deployment may place a dedicated Callback Gateway in front of the endpoint, but the processing semantics remain unchanged.

The earlier design expected a GitHub callback like the following. The current manager rejects this request because it lacks the required RFC 9207 `iss`; see the [current callback contract](./20260924-agent-identity-and-user-delegated-credentials.md#75-oauth-callback).

```text
GET /oauth2/callback?code=<authorization-code>&state=<state>
```

1. The identity service would hash the callback `state`, find the unexpired attempt, and recheck the workload, permissions, Provider configuration, and scopes.
2. It would claim the attempt with compare-and-swap and exchange the code with the stored PKCE verifier. Duplicate callbacks could not exchange again.
3. It would verify the GitHub account and grants using GitHub's `/user` endpoint, recheck access and expiry, and store the delegation. This GitHub-specific probe was part of the earlier design; the current manager does not call `/user` or any other resource endpoint to verify grants.
4. On success, it would show a confirmation page, try to remove the OAuth query from the address bar, and attempt to close the popup. On failure, the popup would show an error and remain open. Neither result would redirect to the app.

The credential provider stores the complete credential set in encrypted form:

```text
Namespace + Alice's exact Keycloak issuer and subject + sample-agent + github-3lo
  → GitHub Access Token
  → Optional GitHub Refresh Token and Access Token expiry
  → GitHub account, scopes, Provider and AgentIdentity UIDs, and authorization state
```

A delegation record belongs only to the AgentIdentity in its storage key. Each read restores the current AgentIdentity and Sandbox from the Principal Token, requires the AgentIdentity to match the record, and reauthorizes the request against the latest AgentRoleBinding.

A Refresh Token is a sensitive renewal credential and stays in the identity service. No token may be written to logs, and Base64 encoding is not encryption.

### Do not confuse the two callbacks

| Callback | Source | Recipient | Purpose |
|---|---|---|---|
| Keycloak login callback | Keycloak | Web-based Agent application in the initial release | Exchanges a code for Alice's ID Token and establishes a login session |
| GitHub OAuth callback | GitHub, via the browser | `/oauth2/callback` on the identity service | Exchanges the code and stores the verified delegation |

The GitHub callback does not return to the Agent or alter its login session. Proxies and applications must not log callback queries, redirect locations, authorization headers, cookies, or request bodies carrying OAuth material.

## Phase 8: The Agent retries and resumes the tool call

When the Agent first receives `AuthorizationRequired`, it starts bounded background retries using the same `POST /oauth2/get-resource-oauth2-token` and request body. If authorization fails, the popup shows the failure; the polling API has no separate failure result, so the original turn may wait until its deadline. After the callback saves the delegation, a subsequent retry obtains the GitHub token:

```text
Agent calls WaitForResourceOAuth2Token(ctx, "github-3lo", result)
        ↓
SDK polls the resource endpoint with the original Principal Token
        ↓
credential provider checks Alice's GitHub delegation
        ↓
Still Pending: return AuthorizationRequired; Agent backs off and retries
Callback complete: return TokenReady(GitHub Access Token)
        ↓
Agent automatically resumes the original tool call
```

Background retries use the original Principal, user session, Provider, and scopes. The SDK uses backoff with jitter and stops at the earlier of `expires_at` and the context deadline. It also stops for `TokenReady`, cancellation, a missing or replaced original Principal, or a non-retryable error, including `401`; it does not exchange a different Principal while waiting.

The tool calls the resource API with the GitHub Access Token:

```http
GET /user/repos HTTP/1.1
Host: api.github.com
Authorization: Bearer <GitHub Access Token>
```

Token flows must remain distinct:

```text
Principal Token
Agent → identity/credential provider
Purpose: Proves that Alice delegates authority to sample-agent

GitHub Authorization Code
GitHub → credential provider callback
Purpose: Exchanged once for GitHub tokens

GitHub Access Token
Agent tool or controlled egress → GitHub API
Purpose: Accesses GitHub resources authorized by Alice

GitHub Refresh Token
Stored only by the credential provider
Purpose: Renews the GitHub Access Token
```

The Principal Token is not sent to GitHub. A GitHub Access Token cannot replace an Agent Token or Principal Token.

## Phase 9: Subsequent calls and token renewal

In the earlier design, later requests from Alice could reuse the delegation without another authorization page:

```text
1. SDK obtains or renews a Principal Token
2. credential provider finds Alice's sample-agent + github-3lo record
3. If necessary, refresh the Access Token and save the result with CAS
4. Confirm the GitHub account and actual scope grants with a bounded probe cache
5. Recheck workload, permissions and Provider configuration
6. Return the usable Access Token
7. Tool calls the GitHub API
```

The earlier design would clear a stored credential on a GitHub `/user` response of `401`, but not on `403`, `429`, or a network failure. The redesign removed the probe and its cache. The current manager handles refusal from the OAuth2 token endpoint under the [current refresh and invalidation rules](./20260924-agent-identity-and-user-delegated-credentials.md#65-token-refresh-and-invalidation); a resource API response does not drive that state change.

The earlier design also treated Provider deletion as invalidating its authorizations: recreating the same name would not restore them. Background maintenance would reclaim sessions and delegations for orphaned Provider UIDs, using Secret UID and version preconditions. Records without ownership metadata would not be assigned to an inferred Provider.

### Expiration handling for five token types

| Token | Recommended lifetime | Handler after expiration | Handling method |
|---|---:|---|---|
| Keycloak ID Token | Defined by Keycloak client policy | Agent login session | Renew through the login Refresh Token or single sign-on (SSO) session; require login again on failure |
| Agent Token | One hour by default | Agent Token Source | Renew through the identity system; business tools do not handle it directly |
| Principal Token | 72 hours by default | identity SDK | Exchange another token with a valid ID Token and Agent Token; generally no Refresh Token |
| GitHub Access Token | Defined by GitHub policy | credential provider | Return while valid; refresh with the GitHub Refresh Token after expiration |
| GitHub Refresh Token | Longer-lived than the Access Token | credential provider | Store securely and handle rotation; require reauthorization after invalidation |

For ordinary resource calls, the SDK uses the service's `expires_at` and can replace a Principal before expiration. On `401`, it clears the affected cache entry and exchanges at most once. The background wait does not do this.

## Earlier identity SDK design

The following pseudocode records the earlier SDK design, not a current SDK interface or compatibility guarantee. The [current HTTPS API contract](./20260924-agent-identity-and-user-delegated-credentials.md#7-service-api-contract) is defined separately.

In this design, an Agent shared one concurrency-safe `identityClient` across sessions and passed the current session through `context.Context` for each call:

```text
identityClient, err := identity.NewClient(
    identity.WithEndpoint(identityEndpoint),
    identity.WithAgentTokenSource(agentTokenSource),
)
```

Request handling example:

```text
func handleRequest(w http.ResponseWriter, r *http.Request) {
    session := sessionStore.Get(r)
    ctx := identity.WithUserSession(r.Context(), session)

    result, err := identityClient.GetResourceOAuth2Token(ctx, "github-3lo")
    if err != nil {
        // Handle login expiration, permission denial, or service failure.
        return
    }

    switch result.Kind {
    case identity.TokenReady:
        // Use result.AccessToken to call the GitHub API.
    case identity.AuthorizationRequired:
        // Send result.AuthorizationURL to the frontend and start bounded
        // background retries in the Agent.
    }
}
```

Responsibilities are divided as follows:

```text
Agent application
  → Maps Cookie to Session
  → Adds the current Session to ctx

identity SDK
  → Reads the current user ID Token from ctx
  → Reads the Agent Token from the Agent Token Source
  → Exchanges, caches, and renews Principal Tokens
  → Calls the credential provider
  → Re-exchanges a Principal Token at most once after expiration

Tool code
  → Declares that it needs github-3lo
  → Uses the returned GitHub Access Token to call GitHub
```

The Principal cache is keyed by digests of the application session ID, ID Token, and Agent Token. On logout, the application stops using the session and calls `ClearUserSession`; this removes only that session's process-local entries and detaches its in-flight exchanges. Later requests cannot join those old exchanges, and old results cannot refill the cleared cache or overwrite a newer entry. Other sessions are unaffected. An already-started call may still complete; clearing the cache does not cancel it or revoke issued JWTs. Background waits stop when their original Principal is no longer cached and never exchange a replacement. The current user must never be stored in a mutable field on the shared client.

When multiple Agent instances share sessions or require horizontal scaling, sessions and authorization state belong in shared storage that provides consistency and encryption, not only in the memory of one process.

## Earlier GitHub sequence

This diagram records the earlier callback without `iss` and the GitHub `/user` probe. It does not describe the current OAuth2 flow.

```mermaid
sequenceDiagram
    actor Alice
    participant Browser as Alice Browser
    participant Agent as Web Agent App
    participant Keycloak
    participant Identity as identity manager
    participant Credential as credential provider
    participant GitHubAuth as GitHub OAuth
    participant GitHubAPI as GitHub API

    Note over Agent,Identity: Sandbox already obtained an Agent Token through the controller

    Alice->>Browser: Open Agent home page
    Browser->>Agent: GET /
    Agent-->>Browser: Return page with Login button
    Alice->>Browser: Click Login
    Browser->>Agent: GET /login
    Agent-->>Browser: 302 redirect to Keycloak
    Browser->>Keycloak: Sign in as Alice
    Keycloak-->>Browser: Redirect to Agent with login code
    Browser->>Agent: GET /callback?code=...
    Agent->>Keycloak: Exchange code for tokens
    Keycloak-->>Agent: Alice ID Token
    Agent-->>Browser: Set-Cookie: Session ID

    Alice->>Agent: Request GitHub repositories
    Agent->>Agent: LLM selects inspect_github_repos
    Agent->>Identity: ID Token + Agent Token
    Identity->>Identity: Validate identities, workload, and RBAC
    Identity-->>Agent: Principal Token

    Agent->>Credential: Principal Token + github-3lo
    Credential->>Credential: Query Alice + sample-agent authorization record

    alt Alice authorizes for the first time
        Credential-->>Agent: AuthorizationRequired(GitHub URL, expiry)
        Agent-->>Browser: Open GitHub authorization link in a popup
        Note over Agent,Credential: Agent polls with the original Principal
        Browser->>GitHubAuth: Alice selects a GitHub account and authorizes
        GitHubAuth-->>Browser: Redirect with code and state
        Browser->>Credential: GET /oauth2/callback with code and state
        Credential->>Credential: Claim pending authorization once
        Credential->>GitHubAuth: Exchange code with PKCE
        GitHubAuth-->>Credential: Access Token and optional Refresh Token
        Credential->>GitHubAPI: Verify account and grants with /user
        Credential->>Credential: Recheck access and store Alice's encrypted delegation
        Credential-->>Browser: Show success and attempt to close popup
        Agent->>Credential: Retry the original resource request
    else Alice has already authorized
        Credential->>Credential: Check or refresh Access Token
    end

    Credential-->>Agent: TokenReady(GitHub Access Token)
    Agent->>GitHubAPI: Bearer GitHub Access Token
    GitHubAPI-->>Agent: Alice's repository data
    Agent-->>Alice: Display result
```

## Trust boundaries and security requirements

1. The Agent handles its own Keycloak login and keeps resource polling in the original application session. The identity service verifies the login ID Token at Principal exchange. GitHub and tool calls do not receive the Keycloak ID Token.
2. The identity manager is the sole issuer of internal Principal Tokens. Downstream services validate signatures against its fixed issuer and JWKS.
3. The credential provider must require `aud=credential-provider`; signature and expiration validation alone are insufficient.
4. ID Tokens, Agent Tokens, Principal Tokens, and GitHub tokens must travel over Transport Layer Security (TLS).
5. Client Secrets, Access Tokens, and Refresh Tokens must not appear in logs, events, or ordinary CR fields.
6. OAuth `state` must have high entropy, single-use semantics, a short lifetime, and binding to the original request. OIDC login must also validate `nonce` and use PKCE when supported.
7. The Redirect URI must exactly match the value registered with the GitHub OAuth App. The identity service responds on that callback URL and does not redirect the browser.
8. GitHub credentials must be encrypted at rest. Key Management Service (KMS) envelope encryption or an equivalent key-management scheme is recommended.
9. Sessions, Principal Token caches, and credential queries must be isolated by user. Delegations and delegation caches must also be isolated by AgentIdentity so that one AgentIdentity cannot reuse another AgentIdentity's authorization.
10. User logout must stop use of that session and clear related Principal cache entries. Cluster-side permission changes take effect when observed by the serving replica. The earlier design would detect GitHub revocation on a fresh probe and cache successful probes for up to 60 seconds. Neither behavior is part of the current manager.

## Common misconceptions

### The "3" in 3LO means three token types

It does not. The three parties in 3LO generally refer to the user, OAuth client, and authorization or resource server. The number is unrelated to how many token types appear in the system.

### A JWT payload is an ID Token

It is not. A JWT wraps `Header.Payload.Signature`; the payload is only its data section. ID Tokens, Agent Tokens, and Principal Tokens may all use JWT format but serve different purposes.

### A Principal Token can call GitHub

It cannot. A Principal Token proves an internal delegation. The GitHub API accepts only an Access Token issued by GitHub.

### A GitHub Refresh Token can call the GitHub API

It cannot. A Refresh Token is sent only to the GitHub Token Endpoint to obtain a new Access Token.

### AgentRole automatically selects github-3lo

It does not. AgentRole determines whether access is allowed. Tool code or configuration must still explicitly select `CredentialProvider/github-3lo`.

### Each session needs a separate identity client

It does not. Share one concurrency-safe client, pass the current session through `ctx`, and isolate caches by user and Agent.

### A Principal Token is a standard OAuth token

It is not. It is the platform's internal delegation credential. Its exchange semantics can draw from Token Exchange, but the platform must define its claims, API, and authorization rules.

## Boundary between standard protocols and platform-defined capabilities

Standard OAuth2 and OIDC cover:

- OIDC Discovery and JWKS.
- Authorization Code Flow.
- PKCE.
- Token Endpoint.
- Access Tokens and Refresh Tokens.
- Protocol foundations for standard Token Exchange.

The platform must define and implement:

- Agent Token issuance and injection.
- Delegation binding between a user ID Token and an Agent Token.
- Principal Token claims, audience, and lifetime.
- Authorization rules for `ExchangePrincipalToken`.
- The `GetResourceOAuth2Token("github-3lo")` API and SDK.
- `CredentialProvider` configuration parsing.
- OAuth session handling, one-time code exchange in the callback, and browser result pages.
- Encryption, storage, refresh, invalidation, and auditing for third-party credentials.

Calls in this document explain the user journey. The companion proposal defines normative service contracts, CRDs, error semantics, and security constraints.

## Flow summary

The earlier GitHub-specific flow can be condensed into nine steps:

```text
1. The platform configures Keycloak, a GitHub OAuth App, CredentialProvider,
   and Agent RBAC
2. The controller requests and injects an Agent Token for the Sandbox
3. Alice signs in through Keycloak; the Agent session stores Alice's ID Token
4. The LLM selects a tool that requires GitHub
5. The SDK exchanges Alice's ID Token + Agent Token for a Principal Token
6. The SDK requests CredentialProvider/github-3lo with the Principal Token
7. On first use, Alice opens GitHub directly and authorizes. The popup
   follows GitHub's redirect to the identity service, which exchanges the code,
   saves the delegation, and shows the result.
8. Background retries obtain a valid GitHub Access Token and resume the
   original tool call
9. The tool calls the GitHub API with the GitHub Access Token; the credential
   provider refreshes it on subsequent calls
```

The four essential statements are:

```text
An ID Token proves who the user is.
An Agent Token proves which Agent is calling.
A Principal Token proves that this user delegates authority to this Agent.
A GitHub Access Token lets a tool access GitHub resources authorized by that user.
```

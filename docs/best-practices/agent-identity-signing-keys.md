# Best Practice: Signing Keys for the Agent Identity Manager

This document covers the signing key the Agent Identity Manager uses to mint Agent Tokens: how to
generate one the manager accepts, how its key ID is derived, and what changes when it is replaced.

A sandbox opts into the identity path by setting the `security.agents.kruise.io/agent-name`
annotation. Once it does, the path fails closed: if the identity manager cannot mint a token, the
sandbox does not fall back to a random one.

> The manager reads this key but does not generate it. Key material is yours to create, store and
> rotate, because the manager must never be the only place a key exists.

## Prerequisites

1. `openssl` available locally, for generating keys
2. `kubectl` available with permission to create Secrets in the identity manager's namespace

## Step 1: Generate a signing key

Any of the following will produce a key the manager accepts. ECDSA P-256 is a reasonable default:
the tokens are small and the signatures are fast to verify.

```bash
# ECDSA P-256 (recommended)
openssl ecparam -name prime256v1 -genkey -noout -out signing.key

# ECDSA P-384 or P-521
openssl ecparam -name secp384r1 -genkey -noout -out signing.key
openssl ecparam -name secp521r1 -genkey -noout -out signing.key

# Ed25519
openssl genpkey -algorithm ed25519 -out signing.key

# RSA, 2048 bits minimum
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 -out signing.key
```

What is accepted, and what each key selects as its JWS algorithm:

| Key | Algorithm | Notes |
|---|---|---|
| ECDSA P-256 | `ES256` | recommended |
| ECDSA P-384 | `ES384` | |
| ECDSA P-521 | `ES512` | |
| Ed25519 | `EdDSA` | |
| RSA, 2048 bits or more | `RS256` | |

The algorithm is chosen from the key, never configured. Anything else is refused at startup rather
than at the first issuance: an unsupported ECDSA curve, an RSA key below 2048 bits, or a key type
the issuer does not know.

The 2048-bit RSA floor is enforced here deliberately. RFC 7518 section 3.3 requires it for `RS256`,
but a verifier that pairs on key type alone will happily accept a signature from a weaker key, so
the issuer declines to create the problem rather than relying on something downstream to notice.

PEM files in PKCS#8, PKCS#1 and SEC1 encodings are all read, so the key does not have to be
converted after generating it with any of the commands above.

## Step 2: Store the key as a Secret

```bash
kubectl create secret generic agent-identity-signing-key \
  --namespace sandbox-system \
  --from-file=tls.key=signing.key
```

Then project it into the identity manager as a read-only volume and point the manager at the
mounted path. Keep this Secret out of every sandbox: a sandbox holds the tokens minted for it, never
the key that minted them.

Restrict access with RBAC so only the identity manager's ServiceAccount can read it. A reader of
this Secret can mint a token for any agent in any namespace, which is strictly more than any single
agent token grants.

## Step 3: Confirm the derived key ID

The key ID is not configured. It is the RFC 7638 JWK thumbprint of the public key, SHA-256,
base64url encoded without padding. Every replica that loads the same key material therefore agrees
on the same `kid` without coordinating, and the `kid` changes if and only if the key does.

After the manager starts, the published key set shows the ID it derived:

```bash
curl -s https://<issuer-host>/jwks.json | jq '.keys[] | {kid, alg, kty}'
```

```json
{
  "kid": "m2B9UMeFGc61Hzo5xbryRGqoE1zqNjgYBjYSstD_Bj4",
  "alg": "ES256",
  "kty": "EC"
}
```

Every token the manager mints carries that `kid` in its JWS header, which is how a verifier picks
the right key out of the set. The discovery document is served alongside it:

```bash
curl -s https://<issuer-host>/.well-known/openid-configuration | jq
```

The `issuer` value in that document must match how callers actually reach the manager, because a
verifier compares it against the `iss` claim exactly. Configure the issuer URL as the externally
reachable address, not the address the pod binds to.

Only public key material is ever published. If a `d` field or any other private parameter appears in
the JWKS output, stop and treat it as an incident.

## Step 4: Replace the key

The manager loads one signing key from `--signing-key-file` at startup and publishes only its public
key in JWKS. After the manager restarts with a replacement key, tokens signed with the old key no
longer verify against the new JWKS, even if they have not expired. Verifiers that cache JWKS must
refresh it before they can accept tokens signed with the new key. The gateway loads JWKS at startup,
so it must be rolled after the new key is published.

## Step 5: Verify a minted token

For an Agent Token minted by the control-plane mTLS endpoint (`POST /agent-tokens`), verify the
signature with the public key selected by the JWT header's `kid` from the configured issuer's JWKS.
Then verify these claims:

| Claim | Expected value |
|---|---|
| `iss` | Exactly the configured issuer URL |
| `sub` | `spiffe://agentidentity.openkruise.io/ns/<namespace>/agent/<agent-identity-name>/sandbox/<sandbox-name>` |
| `aud` | Contains `agent-identity-manager` |
| `tokenType` | Exactly `Agent` (case-sensitive) |
| `tokenId` | An identifier generated for this issuance, prefixed with `agent_` |
| `sandboxId` | A non-empty Sandbox identifier, not the Kubernetes UID |
| `iat`, `nbf`, `exp` | All present and valid; the issuer sets `nbf` equal to `iat` |

The namespace and AgentIdentity name are part of `sub`, not separate claims. The endpoint checks
that the Pod's controller owner reference matches the Sandbox name and UID in the issuance request
before signing. The UID is not included in the JWT and is not required when verifying it.

Check `tokenType` and `aud` as well as the signature. A valid signature alone does not establish
that a token is an Agent Token intended for the Agent Identity Manager.

## Troubleshooting

| Symptom | Cause |
|---|---|
| Agent Identity Manager refuses to start, complaining about the key | Unsupported key type, an unsupported ECDSA curve, or an RSA key below 2048 bits |
| Agent Identity Manager refuses to start, complaining about the issuer URL | The issuer URL must be an absolute `https://` URL |
| Verifier rejects tokens after a key replacement | Tokens signed with the old key need to be reissued, or the verifier still has the old JWKS cached |
| Verifier rejects every token with an issuer mismatch | The configured issuer URL is not how callers actually reach the manager |
| `nbf` rejections on some replicas | Clock skew between the manager and the verifier beyond the verifier's tolerance |

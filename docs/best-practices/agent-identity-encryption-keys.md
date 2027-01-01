# Best Practice: Encryption Keys for the Agent Identity Manager

The Agent Identity Manager uses one encryption keyring to seal the `userinfo` claim in Principal Tokens
and the OAuth session and user delegation records it persists in Kubernetes Secrets. The records
contain sensitive data such as third-party access tokens, refresh tokens, and PKCE verifiers.
Base64 encoding alone would not protect these values from readers of the Secret.

JWT signing keys have a separate lifecycle; see [Signing Keys](agent-identity-signing-keys.md).

## Prerequisites

1. `openssl` available locally, for generating keys
2. A way to place files into the provider's filesystem that does not depend on read access to
   Secrets in `sandbox-system`, which the next section explains

## The one rule that shapes everything else

**The root key must not live in a Secret in `sandbox-system`.**

Session and delegation records are stored as Secrets in that namespace. A root key held in a Secret
beside them is reachable by exactly the same RBAC grant that reaches the ciphertext, so anyone able
to read the records could also read the key that decrypts them. Encrypting under it would protect
nothing.

The provider therefore reads keys from a mounted directory and never from the API server. How the
files arrive is a deployment decision and deliberately out of scope here. A CSI secret driver, a
KMS-backed projection, and a Secret in a namespace only the provider's ServiceAccount can read all
present a directory of files and all keep the key separable from the records.

The security property is **key custody**, not namespace placement. Putting the records somewhere
else would not help if the key followed them.

## Step 1: Generate a key

A root key is 32 raw bytes. AES-256 is not negotiable: a shorter key would silently select AES-128
or AES-192 from the same call, so the provider refuses anything that is not exactly 32 bytes.

```bash
openssl rand 32 > 2026-11
```

The file holds the raw bytes, not PEM and not base64. The file name is the key ID, which is
recorded in every record the key seals, so choose something an operator can reason about later. A
date is the usual choice because it makes the rotation order obvious.

## Step 2: Lay out the directory

```text
/etc/agent-identity/encryption/
├── active     # contains the text "2026-11"
├── 2026-11    # 32 raw bytes, seals new records
└── 2026-05    # 32 raw bytes, retained so older records still open
```

The `active` file contains a key ID, not key material. Every other file is a key.

```bash
printf '2026-11' > active
```

Point the provider at the directory:

```yaml
args:
  - --encryption-key-dir=/etc/agent-identity/encryption
```

This flag enables Principal Token exchange and initializes OAuth2 user delegation. Leaving it
unset disables both without affecting Agent Token issuance. A configured but missing or invalid
directory causes the Agent Identity Manager to fail at startup.

To allow authorization code exchange and token refresh, set `--oauth2-token-endpoints` to a
comma-separated list of full HTTPS token endpoint URLs, such as `https://oauth.example.com/token`.
Each `CredentialProvider`'s `spec.oauth2.discovery.tokenEndpoint` must match an entry exactly,
including its path. A hostname alone does not match a token endpoint with a path. Entries cannot
contain a query string, fragment, or user information. An empty list permits no token endpoint
requests but does not disable Principal Token exchange.

## Step 3: Confirm what loaded

The provider logs the active key ID at startup, not the key material:

```text
encryption keys loaded  activeKeyID=2026-11
```

A ciphertext sealed by that key carries the same ID, so it can be matched to the log without
decrypting anything.

## Step 4: Rotate the key

The Agent Identity Manager reads the directory at startup. Roll out each directory change to every replica
before proceeding to the next stage:

1. **Add the new key file.** Keep `active` pointing at the old key until all replicas can decrypt
   data sealed under the new key.
2. **Repoint `active` at the new key.** Newly issued Principal Tokens and new writes use it. Keep
   the old key loaded so existing ciphertext can still be opened.
3. **Remove the old key file** only after Principal Tokens and pending sessions sealed with it have
   expired and delegations sealed with it have been re-sealed or deleted.

Dropping a key early makes affected Principal Tokens unusable and can require users to authorize
again if a stored delegation can no longer be opened. It does not revoke tokens already issued by
an external OAuth2 authorization server.

## A note on key lifetime

Nothing counts how many records a key has sealed. The envelope uses a random 96-bit nonce, and
NIST SP 800-38D puts the safe ceiling for random nonces at 2^32 messages under one key. That
ceiling is a reason to rotate on a schedule rather than only after a suspected compromise.

## Troubleshooting

| Symptom | Cause |
|---|---|
| Agent Identity Manager refuses to start, complaining the directory is empty | The mount did not arrive, or arrived empty |
| Agent Identity Manager refuses to start, complaining about the `active` file | No `active` file, or it names a key with no file beside it |
| Agent Identity Manager refuses to start, complaining a key is the wrong length | A key file is not exactly 32 bytes, often from `echo` adding a newline or from base64 text rather than raw bytes |
| Records fail to open after a rotation | The old key file was removed before everything sealed under it was re-sealed |
| Records fail to open with no rotation involved | The record was moved between namespaces, principals, agents or providers; sealing binds a record to one address and moving it breaks authentication by design |
| Principal Token exchange and OAuth2 user delegation endpoints are unavailable | Check that `--encryption-key-dir` is set and the startup log reports the active key ID |
| Authorization code exchange or token refresh fails because the token endpoint is not allowed | Check that `--oauth2-token-endpoints` contains the provider's exact HTTPS token endpoint URL, including its path |

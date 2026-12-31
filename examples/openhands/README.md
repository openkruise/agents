# Running OpenHands Agent Sandbox

This example demonstrates how to deploy the **OpenHands Agent SDK** agent-server into an **OpenKruise Agents** pre-warmed pool, claim a sandbox from a driver machine through the E2B-compatible API, activate a session, start a conversation, and manage pause and resume.

OpenHands runs the agent and its tools **in a single process**. Once agent-server is placed inside the sandbox as a whole, the agent's terminal and file operations naturally run inside the sandbox, with no tool modifications required.

---

## 0. Basic Concepts

### OpenHands Agent SDK

The OpenHands Agent SDK is a Python library for building coding agents. It consists of four packages:

| Package | Responsibility |
|---|---|
| `openhands-sdk` | Core abstractions: Agent, Conversation, LLM, Tool, Workspace, Event |
| `openhands-tools` | Built-in tools: terminal, file editor, search, and more |
| `openhands-workspace` | Workspace implementations: local, remote API, and others |
| `openhands-agent-server` | Wraps the above into an HTTP + WebSocket service |

Requires **Python ≥ 3.12**. This example uses **1.68.0** (all four packages share the same version).

The SDK is a different artifact from the main OpenHands application: the application is a complete web product, while the SDK is a library you embed into your own program. This example integrates the SDK.

### Deployment Topology

This example runs the agent and its command execution backend inside the same sandbox, which follows the design direction of the OpenHands community.

The first principle in the official [Design Principles](https://docs.openhands.dev/sdk/arch/design) is "optional isolation over mandatory sandboxing":

> **Sandboxing should be opt-in, not universal.** When isolation is needed, the same stack can be transparently containerized, maintaining flexibility without complexity.

The official documentation gives two reasons for this direction. The first is alignment with the MCP execution model — MCP (Model Context Protocol, a tool integration protocol) assumes local execution and direct access to user environments:

> with the rise of the Model Context Protocol (MCP), which assumes local execution and direct access to user environments

Only when the agent and its tools share a process do the tools see the same environment the agent is in. The second reason is that isolation does not require splitting: when isolation is needed, containerize the whole stack together.

The official positioning of agent-server is consistent with this — it is the "server that runs inside sandbox".

### agent-server and Execution Topology

agent-server is a FastAPI service listening on port **8000** by default. It exposes REST endpoints for conversation management, bash commands, and file operations, plus a WebSocket event stream.

**The agent's reasoning loop and tool execution both run inside the agent-server process**:

```
Driver machine                        Sandbox
┌──────────────────────┐            ┌────────────────────────────────┐
│ Workspace            │  HTTP      │ agent-server                   │
│ RemoteConversation   │───────────▶│   ├─ Agent (reasoning loop)    │
│ (client proxy only)  │  WebSocket │   ├─ Terminal executor (tmux)  │
│                      │◀───────────│   └─ File editor executor      │
└──────────────────────┘   events   └────────────────────────────────┘
```

The `Conversation` object on the driver machine is a **remote proxy**; it does not run the agent itself.

### Startup Command and Runtime Identity

The official image has no `CMD`. Its entrypoint is `tini -- /usr/local/bin/openhands-agent-server`.

| Item | Value |
|---|---|
| Runtime identity | uid/gid **10001** |
| Working directory | `/` (the image pre-creates `/workspace/project`) |
| Listening port | 8000 |
| Bind address | **`0.0.0.0` when a session key is configured, otherwise `127.0.0.1`** |

**A session key is required.** Without one the server binds only to loopback and the gateway cannot reach it; passing `--host 0.0.0.0` explicitly without a key makes the server refuse to start.

Two keys are independent and both must be set:

| Environment variable | Purpose |
|---|---|
| `OH_SESSION_API_KEYS_0` | Validates the `X-Session-API-Key` header, protecting `/api/*` |
| `OH_SECRET_KEY` | Encrypts sensitive values stored with the conversation. **Must stay stable across restarts**, otherwise old ciphertext cannot be decrypted |

### Pre-warmed Pool and Deferred Init

agent-server natively supports a pre-warmed mode where the process starts first and configuration is injected later. Here `dormant` means the process is up but configuration has not been injected yet:

```
dormant ──(POST /api/init)──▶ initializing ──▶ ready
```

| State | `/health`, `/ready` | `GET /api/init` | `/api/*` |
|---|---|---|---|
| dormant | 200 | 200 `state: dormant` | **503** |
| initializing | 200 | 200 | **503** |
| ready | 200 | 200 `state: ready` | normal |

Enabled by `OH_DEFERRED_INIT=true`. Pool members have the service running before they are claimed; after a claim, a single `POST /api/init` injects the session-specific key and paths.

**To decide whether a sandbox is usable, request `/api/*`, not just `/ready`.** Before the sandbox is ready, `/health` and `/ready` already return 200; only `/api/*` returns 503.

### Data Persistence

agent-server writes conversation data under the process working directory:

```
workspace/
├── bash_events/
├── conversations/
└── project/
```

**These paths must live on a mounted volume.** Pause in this example uses the `Stop` strategy, which rebuilds the Pod. Content on the root filesystem is not preserved; only data on mounted volumes survives a pause.

Pin an absolute path with `OH_CONVERSATIONS_PATH` (for example `/workspace/conversations`) so a relative path cannot shift with the working directory.

---

## 1. Prerequisites

### 1.1 Connecting to OpenKruise Agents

You need a Kubernetes cluster with OpenKruise Agents installed, providing the `agents.kruise.io` CRDs and an E2B-compatible sandbox-manager endpoint. See [Installation](https://openkruise.io/kruiseagents/installation).

Configure the following on the driver machine:

```bash
export E2B_DOMAIN=<your-sandbox-domain>
export E2B_API_KEY=<your-e2b-api-key>
# If the endpoint uses a self-signed certificate, point to a bundle merged with the system CA
export SSL_CERT_FILE=/path/to/ca-combined.pem
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `E2B_DOMAIN` | Wildcard domain root of sandbox-manager, without the `*` |
| `E2B_API_KEY` | Read from the sandbox-manager runtime configuration Secret on the cluster side |
| `SSL_CERT_FILE` | Must be a merged file of "sandbox CA + system root certificates". Pointing only at the sandbox self-signed CA breaks public HTTPS |

For self-signed certificate setup, see [Using Self-Signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert).

### 1.2 Configuring Dynamic Storage

The workspace needs persistent storage. Create a StorageClass first:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: openhands-disk-sc
provisioner: <CSI-provider>
parameters:
  type: <disk-type>
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
allowVolumeExpansion: true
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `provisioner` | The disk CSI provisioner name for your platform |
| `parameters` | Disk type parameters, per your platform documentation |
| `volumeBindingMode: WaitForFirstConsumer` | Delayed binding: schedule the Pod first, then create the disk in the right zone |
| `reclaimPolicy` | `Delete` reclaims the disk when the sandbox is deleted; use `Retain` to keep the data |

### 1.3 Egress Gateway Certificate

The egress gateway intercepts TLS for domains on the credential injection allowlist. The sandbox must trust its CA, otherwise model calls fail certificate verification.

Extract the **certificate only** from the cluster (the Secret also holds a private key; take only `ca.crt`):

```bash
kubectl -n <egress-system-namespace> get secret agentio-mitm-ca \
  -o jsonpath='{.data.ca\.crt}' | base64 -d > mitm-ca.crt
```

Create a ConfigMap:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: oh-mitm-ca
  namespace: default
data:
  mitm-ca.crt: |
    -----BEGIN CERTIFICATE-----
    <certificate content from the previous step>
    -----END CERTIFICATE-----
```

```bash
kubectl apply -f oh-mitm-ca-configmap.yaml
```

---

## 2. Deploying the OpenHands Pre-warmed Pool

### 2.1 Bootstrap Keys

Pool members are dormant before being claimed, and they still need a session key so the server binds to `0.0.0.0`. This bootstrap key is **replaced wholesale** by a session-specific key at claim time.

```bash
kubectl -n default create secret generic openhands-bootstrap \
  --from-literal=bootstrap-session-key="$(openssl rand -hex 32)" \
  --from-literal=bootstrap-secret-key="$(openssl rand -hex 32)"
```

Deliver the `bootstrap-secret-key` value to a memory-backed file on the driver machine (mode 600) for authentication during activation:

```bash
# On the driver machine, read without echo after umask 077
umask 077
read -rs K; printf '%s' "$K" > /dev/shm/oh-bootstrap-key; unset K
chmod 600 /dev/shm/oh-bootstrap-key
```

The `X-Init-API-Key` header of `POST /api/init` takes the value of `OH_SECRET_KEY`, which is why `bootstrap-secret-key` is the value delivered here.

### 2.2 SandboxSet

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: openhands-sbs
  namespace: default
spec:
  replicas: 1
  pauseStrategy:
    type: Stop
  runtimes:
    - name: agent-runtime
    - name: traffic-proxy
  volumeClaimTemplates:
    - metadata:
        name: pvcdata
      spec:
        accessModes: ["ReadWriteOnce"]
        resources:
          requests:
            storage: 20Gi
        storageClassName: openhands-disk-sc
        volumeMode: Filesystem
  template:
    metadata:
      labels:
        app: openhands
        inject-model-key: "true"
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      hostname: openhands
      terminationGracePeriodSeconds: 30
      securityContext:
        fsGroup: 10001
      containers:
        - name: sandbox
          image: ghcr.io/openhands/agent-server:1.68.0-python
          imagePullPolicy: IfNotPresent
          workingDir: /workspace
          command: ["/bin/bash", "-c"]
          args:
            - |
              set -e
              mkdir -p /workspace/project /workspace/conversations
              chmod 2775 /workspace/project /workspace/conversations
              cat /etc/ssl/certs/ca-certificates.crt /etc/oh-ca/mitm-ca.crt > /tmp/oh-ca-combined.pem
              export SSL_CERT_FILE=/tmp/oh-ca-combined.pem
              export REQUESTS_CA_BUNDLE=/tmp/oh-ca-combined.pem
              export CURL_CA_BUNDLE=/tmp/oh-ca-combined.pem
              exec tini -- /usr/local/bin/openhands-agent-server --host 0.0.0.0 --port 8000
          resources:
            requests:
              cpu: "1"
              memory: 4Gi
            limits:
              cpu: "1"
              memory: 4Gi
          env:
            - name: OH_DEFERRED_INIT
              value: "true"
            - name: OH_SESSION_API_KEYS_0
              valueFrom:
                secretKeyRef:
                  name: openhands-bootstrap
                  key: bootstrap-session-key
            - name: OH_SECRET_KEY
              valueFrom:
                secretKeyRef:
                  name: openhands-bootstrap
                  key: bootstrap-secret-key
            - name: OH_ENABLE_VSCODE
              value: "false"
            - name: LITELLM_LOCAL_MODEL_COST_MAP
              value: "True"
            - name: OPENHANDS_SUPPRESS_BANNER
              value: "1"
          volumeMounts:
            - name: pvcdata
              mountPath: /workspace
            - name: mitm-ca
              mountPath: /etc/oh-ca
              readOnly: true
      volumes:
        - name: mitm-ca
          configMap:
            name: oh-mitm-ca
```

**Key Configuration Parameters:**

| Field | Description |
|---|---|
| `pauseStrategy.type: Stop` | **Must be set explicitly.** Without it, pausing waits synchronously for a snapshot that never arrives, the request is cut off by the gateway timeout, and subsequent resumes keep failing |
| `runtimes` | `agent-runtime` provides the E2B command and file APIs; `traffic-proxy` provides egress control and credential injection |
| `volumeClaimTemplates` | Generates a dedicated disk per sandbox, mounted at `/workspace`. **This is the only way to keep data across a pause** |
| `securityContext.fsGroup: 10001` | Matches the image runtime identity. Without it the mount point belongs to root and the agent cannot write |
| `chmod 2775` | `fsGroup` only makes the mount point itself writable; newly created subdirectories are 2755 without group write, so set this on the same line as `mkdir` |
| `command`/`args` | Only creates directories and merges the egress gateway certificate before `exec`-ing back into the official entrypoint |
| The three `*_CERT_FILE`/`*_CA_BUNDLE` variables | litellm, requests, and curl each use their own trust path; all must point at the merged bundle |
| `OH_ENABLE_VSCODE=false` | Turns off the VSCode service enabled by default in the image |
| `LITELLM_LOCAL_MODEL_COST_MAP=True` | Uses the local price table to avoid a network fetch at startup |

### 2.3 Configuring Credential Injection

Keep **only a placeholder key inside the sandbox**; the real model key is injected by the egress gateway. Store the real key in the egress proxy's system namespace first:

```bash
kubectl -n <egress-system-namespace> create secret generic openhands-model-key \
  --from-literal=apiKey=<real-model-api-key>
```

Then create a SecurityProfile:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: openhands-model-inject
  namespace: default
spec:
  priority: 1000
  selector:
    matchLabels:
      inject-model-key: "true"
  rules:
    - name: inject-model-key
      match:
        - domains:
            - <model-service-domain>
          schemes:
            - https
      actions:
        tokenTransformation:
          type: ApiKey
          disabled: false
          failStrategy: Block
          credentialRef:
            secret:
              name: openhands-model-key
              namespace: <egress-system-namespace>
          apiKey:
            targetHeaders:
              names:
                - authorization
            value:
              template: "Bearer {{ .Token }}"
```

**Key Configuration Parameters:**

| Field | Description |
|---|---|
| `selector` | Matches the Pod label `inject-model-key: "true"`, corresponding to the template labels in 2.2 |
| `credentialRef.secret.namespace` | **Must be the egress proxy's system namespace.** Placing it in a business namespace yields `credential unavailable` and blocks the request |
| Secret field name | When no field is specified explicitly, the value is read from **`apiKey`** |
| `failStrategy: Block` | Blocks the request when the credential cannot be read, instead of forwarding the original request |
| `value.template` | `{{ .Token }}` is the fixed form; the result is injected into the `authorization` header |

The authoritative signal that injection works is `outcome: mutated` naming this rule in the egress proxy audit log — not the model answering:

```bash
kubectl -n <egress-system-namespace> logs deploy/agentio-epe --tail=200 | grep tokentransform
```

### 2.4 Verifying Deployment

```bash
kubectl apply -f openhands-sandboxset.yaml
kubectl get sandboxset openhands-sbs
```

Expected output:

```
NAME            REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS
openhands-sbs   1          1           1                 1
```

The first image pull downloads about 1.5 GB; later members on the same node reuse the cache.

---

## 3. Claiming from the Pre-warmed Pool via the E2B SDK

### 3.1 Environment Setup

```bash
pip install e2b==2.50.0 openhands-sdk==1.68.0 openhands-tools==1.68.0
```

To stay compatible with the v1 API, the examples in this document pin `e2b==2.50.0`.

### 3.2 Gateway Access Token

The gateway enables access authentication by default (the Helm value `gateway.pluginConfig.enableAuth` defaults to `true`). **Every request reaching agent-server through the gateway must carry `X-Access-Token`**, whose value is the envd access token the SDK holds after a claim. Without it, every request returns `401 unauthorized: invalid or missing access token`.

The OpenHands SDK uses two independent channels, HTTP and WebSocket. Both need the header:

```python
import websockets
from openhands.sdk.workspace import RemoteWorkspace

TOKEN = {"v": ""}          # Fill with sbx._envd_access_token after the claim


class GatewayWorkspace(RemoteWorkspace):
    """HTTP channel: _headers is used for every REST request."""

    gateway_token: str = ""

    @property
    def _headers(self):
        headers = super()._headers
        if self.gateway_token:
            headers["X-Access-Token"] = self.gateway_token
        return headers


def patch_websocket_headers():
    """WebSocket channel: the SDK's connect() passes no headers and authenticates
    through a first-frame JSON message, so the header must be added client-side."""
    if getattr(websockets.connect, "_gw_patched", False):
        return
    orig = websockets.connect

    def patched(url, *a, **kw):
        if TOKEN["v"]:
            h = dict(kw.get("additional_headers") or {})
            h.setdefault("X-Access-Token", TOKEN["v"])
            kw["additional_headers"] = h
        return orig(url, *a, **kw)

    patched._gw_patched = True
    websockets.connect = patched
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| Token source | `sbx._envd_access_token`, readable right after `Sandbox.create()` returns |
| HTTP approach | Subclass `RemoteWorkspace` and override `_headers`. The `Conversation` factory checks `isinstance(RemoteWorkspace)`, so a subclass still qualifies |
| WebSocket approach | Wrap `websockets.connect` to inject `additional_headers` |
| What does not work | The `e2b-traffic-access-token` header applies only to JWT mode; `Sandbox.traffic_access_token` is empty in the default mode |

### 3.3 Claiming and Activating

A claim returns a dormant member, which needs the session-specific key injected:

```python
import json, secrets, urllib.request, urllib.error
from e2b import Sandbox

POOL = "openhands-sbs"
bootstrap = open("/dev/shm/oh-bootstrap-key").read().strip()

sbx = Sandbox.create(
    template=POOL,
    metadata={"e2b.agents.kruise.io/never-timeout": "true"},
)
TOKEN["v"] = sbx._envd_access_token
base = "https://%s" % sbx.get_host(8000)


def http(url, method="GET", body=None, headers=None):
    h = {"X-Access-Token": TOKEN["v"]}
    h.update(headers or {})
    req = urllib.request.Request(url, method=method,
        data=json.dumps(body).encode() if body is not None else None)
    for k, v in h.items():
        req.add_header(k, v)
    if body is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            return r.status, r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()


session_key = secrets.token_hex(32)
status, body = http(base + "/api/init", method="POST", body={
    "session_api_keys": [session_key],
    "secret_key": secrets.token_hex(32),
    "conversations_path": "/workspace/conversations",
}, headers={"X-Init-API-Key": bootstrap})
print(status, body)
```

Expected output:

```
200 {"state":"ready","error":null}
```

`session_api_keys` is a **wholesale replacement**: the bootstrap key stops working after this claim.

### 3.4 Configuring the Model

Keep only a placeholder key inside the sandbox; the real key is injected by the egress gateway configured in 2.3:

```python
from pydantic import SecretStr
from openhands.sdk import LLM

llm = LLM(
    usage_id="agent",
    model="openai/<model-name>",
    base_url="<model-api-url>",
    api_key=SecretStr("PLACEHOLDER-NOT-A-REAL-KEY"),
)
```

The domain in `base_url` must match `match.domains` in the SecurityProfile, otherwise the request is not injected.

---

## 4. Accessing the OpenHands Agent

### 4.1 Starting a Conversation

```python
from openhands.sdk import Conversation
from openhands.tools.preset.default import get_default_agent

patch_websocket_headers()
workspace = GatewayWorkspace(
    host=base, api_key=session_key,
    working_dir="/workspace/project", gateway_token=TOKEN["v"],
)
conversation = Conversation(
    agent=get_default_agent(llm=llm, cli_mode=True),
    workspace=workspace,
    delete_on_close=False,
)
conversation.send_message(
    "Create /workspace/project/FACTS.txt with the current hostname, then reply DONE.")
conversation.run()
```

Use a real file inside the sandbox as counter-evidence that the tools really run there:

```python
print(sbx.commands.run("cat /workspace/project/FACTS.txt", user="openhands").stdout)
```

Expected output contains the sandbox hostname `openhands`, and the file does not exist on the driver machine.

**`delete_on_close=False`**: the default `True` deletes the server-side conversation on `close()`, which must be turned off for pause experiments.

### 4.2 Security Probe

Run a payload-free authentication check after deployment:

```python
print(http(base + "/api/conversations/count"))                      # no session key
print(http(base + "/api/conversations/count",
           headers={"X-Session-API-Key": session_key}))             # this session's key
print(http(base + "/api/conversations/count",
           headers={"X-Session-API-Key": bootstrap}))               # bootstrap key
```

Expected output:

```
(401, ...)
(200, ...)
(401, ...)
```

The bootstrap key stops working after a claim; that is the expected behavior of this pre-warmed protocol.

---

## 5. Advanced Usage

### 5.1 Pause and Resume

An idle sandbox can be paused to release compute. Pausing uses the `Stop` strategy: **release compute, rebuild the Pod, keep only the data on mounted volumes**.

```python
sbx.pause()
sbx = Sandbox.connect(sbx.sandbox_id)
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `pause()` | Pauses the sandbox; measured at about **7 seconds** |
| `connect()` | Resumes it. A pool with a dedicated disk must re-attach the disk; measured at about **12 seconds** |
| Preserved across pause | **Files on mounted volumes**, plus the conversation and sandbox identity |
| Not preserved across pause | Files on the root filesystem, running processes, and memory state |

**You must re-activate after a resume.** The Pod is rebuilt, agent-server returns to dormant, and the session key injected at claim time is lost along with the memory:

```python
TOKEN["v"] = sbx._envd_access_token
session_key = secrets.token_hex(32)
status, body = http(base + "/api/init", method="POST", body={
    "session_api_keys": [session_key],
    "secret_key": secrets.token_hex(32),
    "conversations_path": "/workspace/conversations",
}, headers={"X-Init-API-Key": bootstrap})
```

After re-activation, create a conversation with the new key to continue working. Artifacts and conversation history on the mounted volume are still there.

**Sending a request immediately after entering pause is rejected quickly** with `503 sandbox_wake_failed` — the underlying teardown is still finishing. The client must back off and retry (about 10 seconds apart); do not treat the first 503 as a resume failure.

### 5.2 TTL Auto-Pause

Instead of managing pauses manually, let the sandbox pause on a TTL. Pass `lifecycle` when claiming:

```python
sbx = Sandbox.create(
    template=POOL,
    timeout=600,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `timeout` | Lifetime in seconds, **counted from the moment of the claim** |
| `lifecycle.on_timeout` | The action on expiry. **Write `"pause"` explicitly.** When omitted the API decides, and the current default is `kill`, which destroys the workspace on expiry |
| `lifecycle.auto_resume` | Must be `True` to allow traffic wake |
| `never-timeout` annotation | Mutually exclusive with TTL. With it set, the sandbox does not pause on TTL; pause timing is driven by a probe or an explicit call instead |

**`timeout` must be larger than the cold-start duration.** When the pool has no idle member, the claim waits for a new sandbox to pull its image and become ready, and that time counts against the TTL. Keeping pool capacity ≥ concurrent claims avoids this.

Verification:

```bash
kubectl get sbx <sandbox-name> -o jsonpath='{.status.conditions[?(@.type=="SandboxPaused")].status}{"\n"}'
```

Expected output (with `timeout=60`, after about 60 seconds):

```
True
```

### 5.3 Idle-Probe Auto-Pause

TTL pauses on a fixed timer; a probe pauses on real activity. Add a probe and an idle policy to the SandboxSet (**the following modifies fields of an existing SandboxSet; it is not a standalone resource**):

```yaml
spec:
  probes:
    - name: idle
      containerName: sandbox
      periodSeconds: 10
      timeoutSeconds: 5
      exec:
        command:
          - sh
          - -c
          - "if [ -n \"$(find /workspace/conversations -path '*/events/*' -type f -newermt '60 seconds ago' -print -quit 2>/dev/null)\" ]; then printf '%s' active; else printf '%s' inactive; fi"
  autoPausePolicy:
    pause:
      whenProbedIdleState:
        probe: idle
        messageRegex: "^inactive$"
        thresholdDuration: 30s
```

**Prerequisites**: OpenKruise is installed in the cluster, and the sandbox controller has the `KruiseIntegration` feature gate enabled (off by default). On regular nodes, probes run through PodProbeMarker and kruise-daemon; without both, probe conditions stay Unknown and pause decisions never fire.

The signal comes from how agent-server persists data: each event is written as one JSON file under `events/`, so "has a new event file appeared in the last 60 seconds" is equivalent to "is the agent working".

**Key Configuration Parameters:**

| Field | Description |
|---|---|
| `exec` | Only exec probes are supported. **Exit code 0 means the probe ran successfully; the business state goes to stdout** |
| The starting path of `find` | Must match the `conversations_path` passed during activation |
| `-path '*/events/*'` | **Must be restricted to the events directory.** `owner_lease.json` in the conversation directory is renewed periodically by the server; counting it as activity makes the probe report active forever |
| `messageRegex` | Matched against probe stdout; a match means idle |
| `thresholdDuration` | How long the sandbox must stay continuously idle before pausing. Required, with no default |

Verification:

```bash
kubectl get sbx <sandbox-name> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.message}{"\n"}{end}'
```

Expected output (while the agent is working):

```
ProbeValid=True
agents.kruise.io/idle=True active
```

Once idle, the message of the same condition becomes `inactive`, and the sandbox pauses after the message stays matched longer than `thresholdDuration`. Measured: the sandbox pauses about **96 seconds** after the last event is written, consistent with "60-second activity window + 30-second threshold + 10-second probe period".

### 5.4 Traffic Wake

agent-server listens on an HTTP port, so a paused sandbox can be **woken by an external request that also reaches the application**, without calling `Sandbox.connect()` first:

```python
import time

for attempt in range(15):
    status, body = http(base + "/api/init")
    if status == 200:
        break
    time.sleep(10)
print(body)
```

Expected output:

```
{"state":"dormant","error":null}
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `lifecycle.auto_resume=True` | Must be set at claim time, otherwise the gateway does not wake the sandbox |
| Gateway `enable-wake-on-traffic` | A cluster-level switch that must be true |
| The first request's response | `503` right after entering pause, but that request already triggered the wake; a backoff retry gets 200 |
| State after wake | **`dormant`**. Re-activate as in 5.1 before starting a conversation |
| Timer re-armed after wake | For a TTL sandbox the timer resets to wake time + **at least 300 seconds** |

**Close the conversation before testing "paused, then woken by the first request".** The `Conversation` WebSocket reconnects automatically, and a reconnect through the gateway is itself a traffic wake that brings the sandbox up early:

```python
conversation.close()      # With delete_on_close=False this only drops the connection
```

### 5.5 Image and Cold Start

The official image is about 1.5 GB. Landing on a node without a cache requires a full pull, and claim latency is then dominated by the image download. Recommendations:

- Keep enough replicas in the pre-warmed pool so claims land on ready members
- Pin the image tag to a specific version in production rather than a floating tag

---

## 6. Best Practices

1. **Pin versions**: use the same version for all four OpenHands packages; pin the E2B SDK to `2.50.0` for v1 API compatibility.
2. **Set both keys, and keep them separate**: `OH_SESSION_API_KEYS_0` handles API authentication, `OH_SECRET_KEY` handles at-rest encryption.
3. **Keep the real model key out of the sandbox**: put only a placeholder inside, store the real key in a Secret in the egress proxy's system namespace, and use `outcome: mutated` in the audit log as the signal that injection works.
4. **Add the gateway token on both channels**: subclass `RemoteWorkspace` for HTTP and wrap `websockets.connect` for WebSocket. Adding it on only one channel makes event subscription time out.
5. **Set `pauseStrategy: Stop` explicitly**: without it, pausing stalls waiting for a snapshot and neither pause nor resume works.
6. **Put everything you want to keep on a mounted volume**: the root filesystem and process state do not survive a pause. Both `fsGroup` and `chmod 2775` at directory creation are required.
7. **Re-activate after a resume**: the rebuilt Pod puts agent-server back into dormant, so you must `POST /api/init` again and create a conversation with a new key.
8. **Make the TTL larger than the cold-start duration**: `timeout` counts from the claim, and image pull time counts when the pool is empty.
9. **Write `pause` explicitly as the expiry action**: omitting `lifecycle.on_timeout` defaults to destruction, taking the workspace with it.
10. **Restrict the probe signal to event files**: `owner_lease.json` is renewed periodically by the server, and counting it as activity makes the probe always report busy.
11. **Clean up when done**: with `never-timeout` the sandbox is not reclaimed automatically; call `kill()` explicitly before the script exits.
12. **Run a payload-free security probe after deployment**: confirm that access without a key returns 401.

---

## 7. References

| Topic | Link |
|---|---|
| OpenHands SDK documentation | https://docs.openhands.dev/sdk |
| SDK architecture overview | https://docs.openhands.dev/sdk/arch/overview |
| SDK design principles | https://docs.openhands.dev/sdk/arch/design |
| Agent Server package | https://docs.openhands.dev/sdk/arch/agent-server |
| Deferred init for pre-warmed pools | https://docs.openhands.dev/sdk/guides/agent-server/deferred-init |
| OpenHands source code | https://github.com/OpenHands/software-agent-sdk |
| OpenKruise Agents installation | https://openkruise.io/kruiseagents/installation |
| OpenKruise Agents core concepts | https://openkruise.io/kruiseagents/core-concept |
| Using self-signed certificates | https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert |
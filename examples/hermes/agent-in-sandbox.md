# Running Hermes Agent Sandbox

This example demonstrates how to deploy [Hermes Agent](https://github.com/NousResearch/hermes-agent) via [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) and initialize Hermes Agent instances from a pre-warmed pool using the E2B SDK.

## 0. Basic Concepts

### Hermes Agent

`Hermes Agent` is an open-source AI agent runtime framework (agent harness) from Nous Research. It provides unified model access, tool calling, code execution, session memory management, and scheduled tasks, and ships an OpenAI-compatible API service for upstream applications to integrate with.

Deploying Hermes Agent through OpenKruise Agents gives each agent instance its own isolated sandbox. The entire agent runs inside the sandbox: the agent itself, its session data, and its tool execution all live in the same sandbox. You only request an instance from the cluster, inject configuration, and call the agent service.

### Process Supervision and Startup Command

s6 is a lightweight process supervision suite. It assigns a supervisor to each long-running process and restarts the process automatically when it exits. As PID 1 in a container, it also reaps zombie processes. The official Hermes Agent image bundles s6 for process supervision. PID 1 in the container is `s6-svscan`, and s6 supervises the main agent process.

You must explicitly specify gateway mode at startup:

```yaml
args: ["gateway", "run"]
```

If you omit this argument, the container enters an interactive terminal UI. There is no terminal inside the sandbox, so the UI exits immediately and the container appears to restart repeatedly. The image's `gateway install` and `gateway uninstall` depend on systemd and do not work in a container. Always use `gateway run`.

### Data Persistence

Hermes Agent stores configuration, session history, and Skills data under `/opt/data`. When a sandbox pauses, **only data on mounted volumes is retained**; the sandbox root filesystem and process memory are not (see [5.1 Pausing and Resuming](#51-pausing-and-resuming)). Choose where data lives based on its lifecycle needs:

| Storage | Suitable data | Lifecycle |
|---|---|---|
| Sandbox root filesystem | Intermediate artifacts of a single task | Lost when the sandbox pauses or is destroyed |
| Dedicated disk (`volumeClaimTemplates`) | Working data that must survive pause, such as session history, Skills, and model weight caches | Survives pause; released when the sandbox is destroyed |

To make `/opt/data` survive pause, mount a dedicated disk at that path. See [5.3 Mounting a Dedicated Disk](#53-mounting-a-dedicated-disk) for configuration.

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) is an open-source Kubernetes Operator for agent sandbox lifecycle management. It manages sandboxes with declarative custom resources and exposes an E2B-compatible interface, so applications can request and operate sandboxes with the native E2B SDK.

This article uses four of its capabilities:

| Capability | Description |
|---|---|
| Pre-warmed pool (Warm Pool) | Uses `SandboxSet` to pre-create standby instances. Claims complete in hundreds of milliseconds, avoiding a cold start on every session |
| Pause and resume | Pauses idle instances on demand to free compute, and resumes them when requests arrive. Supports TTL-based auto-pause and automatic wake-on-traffic |
| Storage extension | Uses `volumeClaimTemplates` to automatically create a dedicated disk per instance as a workspace that survives pause |
| Upgrade and image replacement | Uses `SandboxUpdateOps` to change instance specs or replace images in batches by label |

Code running inside a sandbox may come from untrusted sources. OpenKruise Agents' egress traffic control can replace credentials as requests leave the cluster, keeping the real API key out of the sandbox. See [3.5 Configuring Credential Injection](#35-configuring-credential-injection) for configuration.

---

## 1. Prerequisites

### 1.1 Cluster and Components

| Prerequisite | Requirement |
|---|---|
| Kubernetes | ≥ 1.28; **≥ 1.29** when using `agent-runtime` native sidecar injection |
| Helm | v3.5+ |
| cert-manager and trust-manager | Required when `enableTLS=true` |
| Namespace | `sandbox-system` must be created manually |

Add the chart repository:

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system
```

**Install the controller first, then the manager** — the controller provides the CRDs the manager depends on:

```bash
helm install agents-sandbox-controller openkruise/agents-sandbox-controller \
  -n sandbox-system \
  --version 0.6.0

helm install agents-sandbox-manager openkruise/agents-sandbox-manager \
  -n sandbox-system \
  --version 0.6.0 \
  --set e2b.domain=<your-domain> \
  --set e2b.adminApiKey=<your-api-key> \
  --set ingress.className=<your-ingress-class>
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `e2b.domain` | E2B protocol domain. The chart creates an Ingress for three hostnames: `api.<domain>`, `*.<domain>`, and `<domain>` |
| `e2b.adminApiKey` | E2B admin API key. For production, use a team-level key instead. See [API Keys and Teams](https://openkruise.io/kruiseagents/user-manuals/api-keys-and-teams) |
| `ingress.className` | The actual Ingress controller class name in your cluster, for example `nginx` |
| Installation order | The controller must precede the manager. The manager chart also deploys Sandbox Gateway; no separate installation is needed |
| Do not use server-side apply | At runtime the controller maintains the `template` annotation on webhook configurations under its own field manager. Installing with SSA hits a field-ownership conflict (`conflict with "manager"`). Helm 3 uses client-side apply by default; **do not add `--server-side`** |

The Ingress routes control-plane traffic (`api.<domain>`) to port 8080 of Sandbox Manager, and data-plane traffic (`<domain>` and `*.<domain>`) to port 7788 of Sandbox Gateway.

Credential injection in this article depends on the egress traffic control component. When using the Agentio stack embedded in the chart, add `--set agentio.enabled=true` when installing the manager (disabled by default).

For more details, see [Installation](https://openkruise.io/kruiseagents/installation).

### 1.2 Domain and Certificates

`sandbox-manager` needs a domain to expose the E2B-compatible interface, and services inside sandboxes are reached through subdomains of that domain. Prepare a domain and configure a wildcard certificate and DNS resolution.

This article uses `<your-domain>` as an example. When using a private domain, the client must be in a network that resolves that domain correctly.

For self-signed certificates, see [Accessing sandbox-manager via E2B Protocol with Self-Signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert) and [Managing sandbox-manager Self-Signed Certificates with cert-manager](https://openkruise.io/kruiseagents/best-practices/cert-manager).

### 1.3 Preparing Credential Secrets

Hermes Agent involves two kinds of credentials, stored in different places:

| Credential | Purpose | Location |
|---|---|---|
| `API_SERVER_KEY` | The **inbound** credential the Hermes API uses to verify callers | Injected into the container environment via a Secret when the pool is created |
| Model service API key | The **outbound** credential the agent uses to call the upstream model | Stored in a cluster-side Secret, replaced by the egress proxy, **never enters the sandbox** |

Create the inbound credential first. The Hermes Agent API service requires `API_SERVER_KEY` to be at least 16 characters. If you do not provide one, the image generates a random value at startup that callers cannot predict, so a pre-warmed pool must inject it at pool creation:

```bash
# Keep the key out of shell history and the process list: generate it into a file
openssl rand -hex 32 > ./api-server-key && chmod 600 ./api-server-key
kubectl create secret generic hermes-api-key --from-file=API_SERVER_KEY=./api-server-key
rm -f ./api-server-key
```

Then create the model credential Secret **in the namespace where the egress proxy runs**. The data key is fixed as `apiKey`. Put the real key in a file with an editor instead of on the command line:

```bash
install -m 600 /dev/null ./model-api-key   # now write the real key into this file with an editor
kubectl create secret generic hermes-llm-api-key \
  -n <egress-proxy-namespace> --from-file=apiKey=./model-api-key
rm -f ./model-api-key
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `<egress-proxy-namespace>` | The namespace where the egress traffic extension component (EPE / traffic-extension) is deployed. Run `kubectl get deploy -A` to find the component and determine the namespace |
| Why here | The egress proxy can only read Secrets within its permitted scope. If you place the Secret in a business namespace, credential retrieval fails and the request is blocked per `failStrategy: Block`, surfacing as a 403 from upstream |
| data key name | The `ApiKey` credential transformation always reads the `apiKey` key |
| Use a Secret, not plaintext | Keeps credentials out of the SandboxSet or SecurityProfile resource body |

### 1.4 Configuring Egress Policy (Optional)

Code running inside a sandbox may come from untrusted sources, so you should narrow its egress scope. `TrafficPolicy` selects sandboxes by Pod label and holds an ordered list of egress rules.

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: TrafficPolicy
metadata:
  name: hermes-agent-egress
  namespace: default
spec:
  selector:
    matchLabels:
      app: hermes-agent
  egress:
    rules:
      - action: allow
        to:
          - service:
              name: kube-dns
              namespace: kube-system
      - action: allow
        to:
          - cidr: <model-service-cidr>
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `action` | Only `allow` and `reject` exist; **there is no `deny`** |
| **Allowlist semantics** | Once a policy selects a Pod, **any egress traffic that matches no allow rule is rejected**. You do not need a catch-all deny; to permit everything, allow `cidr: 0.0.0.0/0` explicitly |
| You must allow DNS | Without allowing the `kube-dns` Service, hostname resolution fails and the agent cannot reach any service addressed by domain |
| Peer types in `to` | Supports `cidr`, `service`, `fqdn`, and `workload`. Multiple peers in one rule are ORed. `to` is optional in the CRD; declare an explicit peer, and use `cidr: 0.0.0.0/0` when you mean all destinations |
| `ports` | Optional; further restricts by protocol and port |
| Runtime dependency | The sandbox must carry `runtimes: [{name: traffic-proxy}]`; see [2.1](#21-deploying-via-sandboxset) |
| Scope | Pooled sandboxes become policy subjects **only after they are claimed** |
| Status | The CRD defines `status.conditions` (`Accepted`, `Programmed`), but no component in this repository populates them. **Do not rely on `kubectl get` to tell whether the policy took effect**; verify with real traffic |

After allowing only DNS and the model service CIDR as above, the sandbox is rejected when reaching other destinations. Verify with **real HTTP requests**, not TCP connection probes: the egress proxy transparently accepts local connections, so `connect()` always succeeds and does not prove end-to-end reachability.

For more details, see [Traffic Access Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control).

---

## 2. Deploying Hermes Agent Pre-warmed Pool

### 2.1 Deploying via SandboxSet

Create a SandboxSet to deploy the Hermes Agent pre-warmed pool:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: hermes-agent-sbs
  namespace: default
spec:
  replicas: 1
  pauseStrategy:
    type: Stop
  runtimes:
    - name: agent-runtime        # Inject the runtime component; E2B command and file APIs depend on it
    - name: traffic-proxy        # Inject the egress proxy; credential injection depends on it
  template:
    metadata:
      labels:
        app: hermes-agent
        inject-model-key: "true"  # Selected by the credential injection policy, see 3.5
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      dnsPolicy: ClusterFirst
      hostname: hermes
      containers:
        - name: sandbox
          # Image from the official Hermes Agent release
          image: nousresearch/hermes-agent:latest
          args: ["gateway", "run"]
          securityContext:
            readOnlyRootFilesystem: false
          env:
            # Bind all interfaces when serving the API externally, see Section 4
            - name: API_SERVER_HOST
              value: "0.0.0.0"
            - name: API_SERVER_KEY
              valueFrom:
                secretKeyRef:
                  name: hermes-api-key
                  key: API_SERVER_KEY
            # Explicitly override to avoid exposing cluster information
            - name: KUBERNETES_SERVICE_HOST
              value: ""
            - name: KUBERNETES_SERVICE_PORT
              value: ""
            - name: KUBERNETES_SERVICE_PORT_HTTPS
              value: ""
            - name: KUBERNETES_PORT
              value: ""
            - name: KUBERNETES_PORT_443_TCP
              value: ""
            - name: KUBERNETES_PORT_443_TCP_PROTO
              value: ""
            - name: KUBERNETES_PORT_443_TCP_ADDR
              value: ""
            - name: KUBERNETES_PORT_443_TCP_PORT
              value: ""
          resources:
            requests:
              cpu: 2
              memory: 4Gi
            limits:
              cpu: 2
              memory: 4Gi
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `args: ["gateway","run"]` | Starts in gateway mode. If omitted, the container enters an interactive UI, exits because there is no terminal, and appears to restart repeatedly |
| `runtimes: agent-runtime` | Injects the runtime component. Without it, the E2B command-execution and file read/write APIs are unavailable |
| `runtimes: traffic-proxy` | Injects the egress proxy. **You must declare it in the pool template** — a sidecar cannot be injected when an instance is claimed, so if the template omits it, credential injection never takes effect |
| `pauseStrategy.type: Stop` | Explicitly declares the pause strategy. Pausing frees compute and **retains only mounted-volume data**; the root filesystem and memory are not retained, and the Pod is rebuilt on resume |
| `securityContext.runAsUser` | Do not set it. The image validates the startup UID, and an unexpected UID causes startup failure. To change the run account, use the `HERMES_UID` / `HERMES_GID` environment variables |
| `API_SERVER_HOST` | The API service bind address; the image defaults to `127.0.0.1`. Set it to `0.0.0.0` when you need access from outside the cluster |
| `API_SERVER_KEY` | Injected via `secretKeyRef`. Note that `/opt/data/.env` is loaded as an override: if that file already contains a non-empty `API_SERVER_KEY`, it overrides the container environment variable |
| `resources.requests` | Must be set explicitly. This article uses the same values as `limits` |
| `replicas` | The number of pre-warmed instances. When the pool has no available instance, new requests go through a cold start and take significantly longer. Adjust based on concurrency |

`traffic-proxy` occupies ports `15001`, `15006`, `15012`, `15020`, `15021`, and `15090`, and runs as UID/GID `1337`. Do not let business containers listen on these ports or use that UID/GID.

**Shared credentials within the pool**: when the whole pool shares one Secret, instances share the same `API_SERVER_KEY`. Code inside a sandbox that reads it can try to access other instances. For multi-tenant production, use a separate credential per instance and restrict lateral access with an egress policy.

Using `latest` for the image makes it easy to follow upstream updates. For production, pin a specific version tag to avoid the image version changing when an instance is rebuilt. If your cluster pulls public images slowly, mirror the image to a registry the cluster can reach.

### 2.2 Verifying Deployment

```bash
kubectl apply -f hermes-agent-sbs.yaml

# Check pre-warmed pool status
kubectl get sbs hermes-agent-sbs
```

Expected output:

```
NAME               REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
hermes-agent-sbs   1          1           1                 1                          xxxxxxxx         90s
```

List available unclaimed instances:

```bash
kubectl get sbx -l agents.kruise.io/sandbox-pool=hermes-agent-sbs,agents.kruise.io/sandbox-claimed=false
```

Write multiple label conditions comma-separated in a single `-l`. If you use two `-l` flags, only the last one takes effect, and instances from other pre-warmed pools are listed too.

Expected output:

```
NAME                     STATUS    AGE   CLAIMED   SHUTDOWN_TIME   PAUSE_TIME   RECYCLEDCOUNT   MESSAGE
hermes-agent-sbs-xxxxx   Running   90s   false
```

Once the pool is ready, verify that two configurations actually took effect:

```bash
# 1. Process supervision: should print s6-svscan
kubectl exec <pod-name> -c sandbox -- ps -p 1 -o comm=

# 2. Restart count: RESTARTS should be 0
kubectl get pod -l app=hermes-agent
```

Item 1 should print `s6-svscan`. If PID 1 is not it, s6 has not taken over process supervision. If item 2 keeps increasing, first check whether `args` is missing.

---

## 3. Requesting Hermes Agent from Pre-warmed Pool via E2B SDK

You can connect the native E2B Python SDK and JavaScript SDK to `sandbox-manager` through the following environment variables. This section uses the Python SDK as an example.

### 3.1 Environment Setup

```bash
pip install "e2b==2.50.0" "e2b-code-interpreter==2.9.2"

export E2B_DOMAIN=<your-domain>
export E2B_API_KEY=<your-api-key>

# If using self-signed certificates
export SSL_CERT_FILE=/path/to/ca.pem
```

To stay compatible with the v1 API, the examples in this article pin `e2b==2.50.0`, the latest stable release where create and connect operations still use the v1 API. Starting from `e2b==2.51.0`, `Sandbox.create()` and `Sandbox.connect()` call the v2 API instead. Pin both package versions to avoid a dependency upgrade changing the API version.

### 3.2 Creating a Sandbox

Create `create_sandbox.py`:

```python
from e2b import Sandbox

# Claim an instance from the pre-warmed pool. never-timeout disables the default 300-second auto-recycle
sbx = Sandbox.create(
    template="hermes-agent-sbs",
    metadata={"e2b.agents.kruise.io/never-timeout": "true"},
)
print(f"Sandbox ID: {sbx.sandbox_id}")
```

Run:

```bash
python create_sandbox.py
```

Expected output:

```
Sandbox ID: default--hermes-agent-sbs-42vbd
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `template` | Pass the pre-warmed pool (SandboxSet) name, not the image name |
| `never-timeout` | Disables the default 300-second auto-recycle; required for long sessions |
| Sandbox ID | The format is `{Namespace}--{Sandbox Name}`. The controller randomly generates the 5-character suffix at the end of the Sandbox name. Use the full ID to access services inside the sandbox |
| Releasing an instance | Call `sbx.kill()` when done. A claimed instance does not return to the pool; if you do not release it, it keeps occupying capacity and forces later requests through a cold start |

The rest of this article uses the example `default--hermes-agent-sbs-42vbd`. Replace it with your own instance ID in practice.

When the pool has an available instance, claiming takes about 0.1 seconds; when none is available, a new instance is created and takes significantly longer. Set `replicas` based on concurrency.

If you want instances to pause automatically when idle and resume when requests arrive, see [5.2 TTL-based Auto-pause and Wake-on-traffic](#52-ttl-based-auto-pause-and-wake-on-traffic). Do not set `never-timeout` in that scenario.

### 3.3 Retrieving Sandbox Information

View details via kubectl:

```bash
kubectl describe sandbox hermes-agent-sbs-42vbd -n default
```

Expected output (excerpt):

```
Status:
  Phase:                   Running
  Pod Info:
    ...
```

### 3.4 Configuring the Model

Hermes Agent reaches model services through an OpenAI-compatible interface. The image points to OpenRouter by default. To connect your own model service or another provider, rewrite three configuration items and set the credential.

Code running inside a sandbox may come from untrusted sources, so **do not put the real API key in the sandbox**. Fill in only a placeholder here; the egress proxy injects the real credential when forwarding. See [3.5 Configuring Credential Injection](#35-configuring-credential-injection) for configuration.

Run inside the sandbox, replacing `<...>` with actual values:

```bash
export HERMES_HOME=/opt/data HOME=/opt/data

/opt/hermes/bin/hermes config set model.provider custom
/opt/hermes/bin/hermes config set model.base_url '<model-service-endpoint>'
/opt/hermes/bin/hermes config set model.default '<model-name>'
/opt/hermes/bin/hermes config set model.api_key 'PLACEHOLDER-NOT-A-REAL-KEY'
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `HERMES_HOME` and `HOME` | **You must export them explicitly**. The effective configuration is `$HERMES_HOME/config.yaml`, which is `/opt/data/config.yaml` inside the container. Commands run through the E2B command channel do not inherit container environment variables; without exporting, the value is written to another directory the gateway cannot read, surfacing as "configuration is set but the model service reports not connected" |
| `model.provider` | Set `custom`, which works for any OpenAI-compatible endpoint. Valid values are whatever `hermes doctor` reports; aliases in the config file comments are not necessarily valid |
| `model.base_url` | The OpenAI-compatible endpoint of the model service |
| `model.default` | The model name; use a value the endpoint provides |
| `model.api_key` | Fill in a **placeholder**, not the real key. `config set` writes this value to `HERMES_MODEL_API_KEY` in `/opt/data/.env`, and the config file keeps only the `${HERMES_MODEL_API_KEY}` reference |
| How to rewrite | Set each item with `config set`. The config file is large and full of comments; do not overwrite the whole file |
| Execution identity | Commands run as the `hermes` identity inside the image (uid 10000) |

After configuration, restart the gateway to apply it:

```bash
/command/s6-svc -r /run/hermes-service/gateway-default
```

The restart target is the profile gateway `gateway-default`, not `main-hermes`; use an absolute path for `s6-svc`. After the restart, the API service takes about 5–10 seconds to listen again. Clients should poll `/health` until it returns 200 before sending business requests. If you just changed the context configuration on the model service side, restart the gateway once more, because the gateway caches context-probe results.

**Two hard requirements for choosing a model service**: Hermes Agent requires a model context of at least 64,000 tokens and refuses to start the agent below that; the system prompt and tool definitions of a single request can total 30,000–40,000 tokens.

### 3.5 Configuring Credential Injection

Putting the real API key in the sandbox risks leakage. The OpenKruise Agents egress proxy can replace credentials when forwarding requests: **the sandbox holds only a placeholder, the real credential lives in a cluster-side Secret, and the proxy substitutes it before sending to the target service**. This is transparent to the application.

The credential Secret was already created in [1.3](#13-preparing-credential-secrets). This section creates the injection rule:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: hermes-llm-inject
  namespace: default
spec:
  selector:
    matchLabels:
      inject-model-key: "true"
  rules:
    - name: inject-model-key
      match:
        - domains:
            - "<model-service-domain>"
          schemes:
            - https
      actions:
        tokenTransformation:
          type: ApiKey
          failStrategy: Block
          credentialRef:
            secret:
              name: hermes-llm-api-key
              namespace: <egress-proxy-namespace>
          apiKey:
            targetHeaders:
              names:
                - authorization
            value:
              template: "Bearer {{ .Token }}"
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `selector` | Matches Pod labels. Put `inject-model-key: "true"` on the labels of the SandboxSet template; see [2.1](#21-deploying-via-sandboxset) |
| `domains` | The target service domain; supports `*.example.com` wildcards. Only matching domains are injected |
| `credentialRef.secret` | Points to the Secret created in [1.3](#13-preparing-credential-secrets). Set `namespace` explicitly to the namespace where the egress proxy runs |
| `targetHeaders.names` | The list of request headers to overwrite |
| `value.template` | A Go template. `{{ .Token }}` is the fixed form representing the real credential fetched from the Secret |
| `failStrategy` | How to handle credential retrieval failure. The default `Block` rejects the request; `Allow` passes the original request through |
| Number of rules | A single rule supports only one `tokenTransformation`. To inject different credentials for different domains, split into multiple rules |
| Direction | Applies only to **outbound** requests that pass through the egress proxy |

**HTTPS targets require the proxy to terminate TLS**. To rewrite the `authorization` header, the proxy must decrypt the traffic first. Confirm the target domain is within the egress gateway's TLS termination scope and that the sandbox trusts the gateway CA. **Do not replace CA trust with parameters that skip certificate verification.**

After configuration, fill in the placeholder inside the sandbox and restart the gateway per [3.4](#34-configuring-the-model), and conversation works normally — the sandbox holds no real credential; the request is completed only when it passes through the proxy.

To verify injection took effect, check the audit logs of the egress traffic extension component:

```bash
kubectl logs -n <egress-proxy-namespace> -l app.kubernetes.io/name=traffic-extension --tail=50
```

For a request that hit injection, `outcome` is `mutated`, and `actions` names the rule that matched. When the credential cannot be fetched, it is `blocked`; when nothing matched, it is `passthrough`. This is more direct than only looking at the model reply.

For more details, see [Credential Injection](https://openkruise.io/kruiseagents/user-manuals/security/credential-injection).

---

## 4. Accessing Hermes Agent

Hermes Agent provides an OpenAI-compatible API service inside the container, on port 8642 by default. After setting `API_SERVER_HOST=0.0.0.0` per [2.1](#21-deploying-via-sandboxset), you can reach it from outside the cluster through the gateway.

### 4.1 Via E2B Native Interface

URL format:

```
https://{port}-{sandbox-id}.{domain}/{path}
```

The health check endpoint needs no credential:

```bash
curl --cacert /path/to/ca.pem \
  "https://8642-default--hermes-agent-sbs-42vbd.<your-domain>/health"
```

Expected output:

```json
{"status": "ok", "platform": "hermes-agent", "version": "0.23.3"}
```

Other endpoints require the API credential, the value written into the Secret in [1.3](#13-preparing-credential-secrets):

```bash
export HERMES_API_KEY=<API_SERVER_KEY from the Secret>

curl --cacert /path/to/ca.pem \
  -H "Authorization: Bearer $HERMES_API_KEY" \
  "https://8642-default--hermes-agent-sbs-42vbd.<your-domain>/v1/models"
```

Expected output:

```json
{"object": "list", "data": [{"id": "hermes-agent", "object": "model", "owned_by": "hermes"}]}
```

The returned `data` holds the service name the gateway exposes, `hermes-agent` by default, taken from the profile name and overridable with the `API_SERVER_MODEL_NAME` environment variable. It occupies the `model` field of the OpenAI protocol for OpenAI-compatible frontends to select, and **is not the upstream model name** — the model actually used is decided by `model.default` in [3.4](#34-configuring-the-model). A missing or wrong credential returns 401.

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| Bind address | The gateway does not proxy loopback. A service bound to `127.0.0.1` returns 503 for external access; you must bind `0.0.0.0` |
| Claim state | Only claimed instances can be routed. Accessing an unclaimed pre-warmed pool member directly returns 502 |
| Authentication | Binding `0.0.0.0` does not disable authentication. Every endpoint except `/health` requires a Bearer credential |
| DNS resolution | When using a private domain, the client must be in a network that resolves that domain correctly |
| Service readiness | After the instance state becomes Running, the agent still needs a few seconds to start listening on the API. Access during this window returns 503; clients should poll `/health` until it returns 200 before sending business requests |

For production, restrict inbound sources and the sandbox egress scope. See [Traffic Access Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control).

### 4.2 Starting a Conversation

After connecting the model service per [3.4](#34-configuring-the-model) and [3.5](#35-configuring-credential-injection), you can interact with the agent through the OpenAI-compatible chat endpoint:

```bash
export HERMES_API_KEY=<API_SERVER_KEY from the Secret>

curl --cacert /path/to/ca.pem \
  -H "Authorization: Bearer $HERMES_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
        "model": "hermes-agent",
        "messages": [{"role": "user", "content": "Introduce yourself in one sentence in Chinese"}],
        "max_tokens": 256,
        "stream": false
      }' \
  "https://8642-default--hermes-agent-sbs-42vbd.<your-domain>/v1/chat/completions"
```

The reply is in `choices[0].message.content`, and `finish_reason` is `stop`.

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `model` | Fill in the service name the gateway exposes, `hermes-agent` by default, available from `/v1/models` in [4.1](#41-via-e2b-native-interface). It is not the upstream model name Hermes Agent actually calls; the real model is decided by `model.default` |
| `messages` | Pass the full multi-turn message array to keep context |
| Client timeout | A single request includes the system prompt and tool definitions, and its duration varies with model service compute. Use at least 180 seconds |

Multi-turn conversation and autonomous tool calling both work in this deployment, and **tool execution and artifacts stay inside the sandbox**, not on the client — the direct benefit of putting the entire agent in the sandbox.

When verifying tool calling, **do not trust the "created" claim in the model reply**; read the artifact back independently from outside the sandbox:

```bash
kubectl exec <pod-name> -c sandbox -- cat /tmp/oka-demo/keep.txt
```

Memory and Skills files produced by self-evolution live under `/opt/data`. That path is on the sandbox root filesystem and **is lost after pause**. To retain them across pause, mount a disk at `/opt/data` per [5.3 Mounting a Dedicated Disk](#53-mounting-a-dedicated-disk).

### 4.3 Via kubectl port-forward (Local Debugging)

```bash
kubectl port-forward hermes-agent-sbs-42vbd 18642:8642 -n default
```

Then access locally:

```bash
curl http://127.0.0.1:18642/health
```

The expected output matches [4.1](#41-via-e2b-native-interface). This method is for local debugging only and needs no domain or certificate.

---

## 5. Advanced Usage

### 5.1 Pausing and Resuming

Pausing an instance when a session is idle frees CPU and memory; resume it when requests arrive.

This article explicitly declares `pauseStrategy: {type: Stop}` in [2.1](#21-deploying-via-sandboxset). Under this strategy:

| Content | Retained? |
|---|---|
| Data on mounted volumes (PVC) | **Retained** |
| Sandbox root filesystem | Not retained |
| Process memory and running processes | Not retained |
| Sandbox identity (Sandbox ID) | **Retained** |

On resume, the controller rebuilds the Pod and processes start again. Therefore **state that must survive pause has to be written to a mounted volume**; see [5.3](#53-mounting-a-dedicated-disk).

Manual pause and resume:

```python
from e2b import Sandbox

sbx = Sandbox.connect("default--hermes-agent-sbs-42vbd")

# Pause to free compute
sbx.pause()

# Resume and reconnect
sbx = Sandbox.connect(sbx.sandbox_id)
```

Measured pause takes about 5–7 seconds and resume about 3 seconds. After resume the sandbox identity is unchanged, files on mounted volumes are still readable, and files on the root filesystem and the processes from before the pause are gone. Duration varies with instance state, so allow enough timeout on the caller side.

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| Pause strategy | Write `pauseStrategy: {type: Stop}` explicitly. The strategy decides what is retained; do not rely on the default |
| Long connections | After resume, long connections such as WebSocket, SSE, and gRPC do not recover automatically; the client must reconnect |
| Paused retention duration | Set via `e2b.agents.kruise.io/reserve-paused-sandbox-duration`, in Go duration format (write 7 days as `168h`; `7d` is not supported). Instances not resumed before expiry are deleted |
| Application state | Put session history, memory, and Skills on a mounted volume. The `prePause` hook can flush to disk before pause; see [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume) |

For more details, see [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume).

### 5.2 TTL-based Auto-pause and Wake-on-traffic

If you want the platform to pause automatically after a fixed duration and resume when requests arrive, pass `timeout` and `lifecycle` when creating the instance, and **do not set `never-timeout`**:

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="hermes-agent-sbs",
    timeout=600,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

The instance pauses automatically on expiry. Sending a request to the sandbox then triggers resume; **you do not need to call `connect()` first** — SDK command and file operations also go through the gateway and wake the instance.

```python
# Send a command directly without calling connect
print(sbx.commands.run("echo awake", user="hermes").stdout)
```

Expected output is `awake`, and the instance phase goes from `Paused` back to `Running`.

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `on_timeout` | Must be `pause`. The API default is `kill`, which destroys the instance if you do not set it |
| `auto_resume` | Set `True` to attach the gateway's wake-on-traffic rule. With `False`, wake-on-traffic does not work and requests report `healthy sandbox not found` |
| Gateway switch | Wake-on-traffic requires Sandbox Gateway to enable `enable-wake-on-traffic` |
| **The post-resume countdown has a 5-minute floor** | The first countdown at creation uses the `timeout` value; **after resume the countdown restarts with a 5-minute floor**, and values below 5 minutes are treated as 5 minutes. When observing the second pause, the window must exceed 300 seconds, or you will wrongly conclude the platform did not pause |
| **The client must retry** | Right after an instance transitions to paused, the underlying action may still be finishing, and a resume request at that moment is quickly rejected by the gateway with 503. Retry after a short wait and it succeeds |
| Relationship with `never-timeout` | The two are mutually exclusive. `never-timeout` prevents the pause-time field from being generated, disabling TTL-based auto-pause |

Check the gateway switch:

```bash
kubectl get cm envoy-config -n sandbox-system -o yaml | grep -A 1 wake-on-traffic
```

Expected output:

```
                              enable-wake-on-traffic: true
                              wake-timeout-seconds: 600
```

To observe whether pause triggers, read the phase and time fields with kubectl. Do not poll liveness with the SDK, because resume resets the countdown:

```bash
kubectl get sandbox <sandbox-name> -n default \
  -o jsonpath='{.status.phase}{"\n"}{.spec.pauseTime}{"\n"}'
```

After the expected TTL expires, `phase` changes from `Running` to `Paused`.

For more details, see [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume).

### 5.3 Mounting a Dedicated Disk

The sandbox root filesystem does not survive pause, so put data that must be retained on a dedicated disk. The controller automatically creates one disk per instance. Once mounted it is a real block device, not subject to the sandbox root filesystem's capacity limit.

Create a StorageClass first:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: hermes-disk-sc
provisioner: ****
parameters:
  type: *****
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
allowVolumeExpansion: true
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `provisioner` | The disk provider; fill in the actual CSI driver of your cluster |
| `parameters.type` | The disk type; use a value the provider supports |
| `volumeBindingMode: WaitForFirstConsumer` | Delayed binding: schedule the Pod first, then create the disk based on the availability zone |
| `reclaimPolicy` | With `Delete`, the disk is released when the PVC is deleted. With `Retain`, the disk is kept and not deleted, but the PVC is still cascade-deleted, and a new instance does not automatically take over that disk |

Then declare the volume template and mount point in the SandboxSet. The following **modifies fields of an existing object**; it is not a standalone manifest:

```yaml
spec:
  template:
    spec:
      securityContext:
        fsGroup: 10000
      containers:
        - name: sandbox
          volumeMounts:
            - name: pvcdata
              mountPath: /opt/data
  volumeClaimTemplates:
    - metadata:
        name: pvcdata
      spec:
        accessModes: ["ReadWriteOnce"]
        storageClassName: hermes-disk-sc
        resources:
          requests:
            storage: 20Gi
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `mountPath` | Must be an empty directory. Mounting at `/opt/data` makes Hermes configuration, sessions, and Skills survive pause |
| **`fsGroup`** | Set it to the GID of the sandbox execution identity; the Hermes image uses uid/gid 10000. Some images and mount paths leave a freshly formatted disk owned by root, so a non-root identity fails to write even though `mount` and `df` look normal. Setting `fsGroup` covers that case |
| Lifecycle | The controller creates a PVC named `pvcdata-<sandbox-name>` per instance, with its ownerReference pointing to that Sandbox. The PVC is cascade-deleted when the sandbox is deleted |
| Behavior across pause | After pause → resume, files on the disk remain; files on the root filesystem are lost |
| Suitable data | Working data that must survive pause. The disk is released when the sandbox is destroyed; it is **not persistent storage across instances** |

For more details, see [Volume Claim Templates](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template).

### 5.4 Upgrading and Replacing Images

Use `SandboxUpdateOps` to change instance specs or images in batches by label:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxUpdateOps
metadata:
  name: hermes-agent-image-update
  namespace: default
spec:
  selector:
    matchLabels:
      app: hermes-agent
  stateFilter:
    states: ["Running"]
  patch:
    spec:
      containers:
        - name: sandbox
          image: nousresearch/hermes-agent:<target-version>
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `selector` | Required; selects target instances by label |
| `patch` | A Strategic Merge Patch that modifies the sandbox template, not the SandboxSet itself |
| `stateFilter` | By default applies only to instances in the `Running` state |
| How it takes effect | Both spec changes and image replacement **rebuild the Pod**; process and memory state are not retained. Run during off-peak hours and write data that must be retained to a mounted volume beforehand |
| Concurrency limit | Only one **unfinished** `SandboxUpdateOps` is allowed per namespace at a time. `Completed` and `Failed` are terminal and do not block a new one; clean them up so they do not pile up |

After submitting, check the status:

```bash
kubectl get sandboxupdateops hermes-agent-image-update -n default -o jsonpath='{.status}'
```

In the expected output, `phase` is `Completed`, `updatedReplicas` equals the number of matched instances, and `failedReplicas` is 0.

For more details, see [Upgrade Sandboxes](https://openkruise.io/kruiseagents/user-manuals/sandbox-update).

---

## 6. Best Practices

1. **Startup command**: always specify `args: ["gateway","run"]` explicitly to start the agent in gateway mode.
2. **Run account**: do not set `securityContext.runAsUser`. Use `HERMES_UID` / `HERMES_GID` when you need to change the run account.
3. **Pause strategy and data placement**: declare `pauseStrategy: {type: Stop}` explicitly, and put data that must survive pause (sessions, memory, Skills) on a mounted volume. The root filesystem and process memory are not retained.
4. **Mounted volume permissions**: set `fsGroup` on the Pod to the GID of the sandbox execution identity, otherwise a non-root identity cannot write to a new disk.
5. **Command execution semantics**: commands inside the sandbox run one at a time; the working directory and environment variables do not persist across calls. Write state to a file when you need to pass it between commands.
6. **Long connections**: reconnect WebSocket, SSE, and gRPC actively after resume; do not assume connections recover with the instance.
7. **Credential boundary**: the real model API key **never enters the sandbox**; use egress proxy credential injection and keep only a placeholder in the sandbox, see [3.5](#35-configuring-credential-injection). Inject the Hermes API's own inbound credential via a Secret at pool creation; do not pass it through environment variables at claim time.
8. **The egress proxy must be declared in the pool template**: if `traffic-proxy` is missing from `runtimes`, it cannot be injected after claim, and credential injection never takes effect.
9. **Network isolation**: in production, use `TrafficPolicy` to narrow the sandbox egress scope, see [1.4](#14-configuring-egress-policy-optional), and block lateral access with separate network isolation. Keep application-layer authentication when exposing services externally.
10. **Image version**: pin the image version in production to avoid version drift when instances are rebuilt; write data that must be retained to a mounted volume before upgrading.
11. **Capacity and retention**: set the pre-warmed pool `replicas` based on concurrency and release instances promptly when done; set a retention duration for paused instances to avoid long-term storage occupancy.
12. **Model service selection**: choose a model that supports tool calling, with a context of at least 64,000 tokens, and estimate compute based on 30,000–40,000 tokens per request. See [3.4](#34-configuring-the-model).
13. **Separate inbound credential per instance**: sharing `API_SERVER_KEY` within the pool risks lateral access; for multi-tenant production, use a separate credential per instance.

---

## 7. References

The external documents referenced in this article are summarized below.

| Topic | Link | Referenced section |
|---|---|---|
| Upstream project | [Hermes Agent](https://github.com/NousResearch/hermes-agent) | 0 |
| Product overview | [OpenKruise Agents Core Concept](https://openkruise.io/kruiseagents/core-concept) | 0 |
| Installation | [Installation](https://openkruise.io/kruiseagents/installation) | 1.1 |
| Credential management | [API Keys and Teams](https://openkruise.io/kruiseagents/user-manuals/api-keys-and-teams) | 1.1 |
| Domain and certificates | [Accessing sandbox-manager via E2B Protocol with Self-Signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert) | 1.2 |
| Domain and certificates | [Managing sandbox-manager Self-Signed Certificates with cert-manager](https://openkruise.io/kruiseagents/best-practices/cert-manager) | 1.2 |
| Credential injection | [Credential Injection](https://openkruise.io/kruiseagents/user-manuals/security/credential-injection) | 3.5 |
| Network isolation | [Traffic Access Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control) | 1.4, 4.1, 6 |
| Pause and resume | [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume) | 5.1 |
| Auto pause and resume | [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume) | 5.2 |
| Dedicated disk | [Volume Claim Templates](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template) | 5.3 |
| Upgrade and image replacement | [Upgrade Sandboxes](https://openkruise.io/kruiseagents/user-manuals/sandbox-update) | 5.4 |

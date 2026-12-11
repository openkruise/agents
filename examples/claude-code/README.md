# Running the Claude Code Sandbox

This example demonstrates how to use [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) to deploy [Claude Code](https://github.com/anthropics/claude-code). Claim a Claude Code instance from a pre-warmed pool through the E2B SDK and execute programming tasks inside an isolated sandbox.

## 0. Basic Concepts

### Claude Code

`Claude Code` is an AI programming assistant from Anthropic that runs in the terminal. It can understand a codebase, edit files, execute commands, and complete multi-step workflows. It is distributed as the npm package `@anthropic-ai/claude-code`, its command-line entry point is `claude`, and it requires Node.js 22 or later. It executes shell commands and rewrites files on its own, which makes it a good fit for a sandbox: one independent instance per task, mutually isolated, with egress scope and credentials controlled on the cluster side.

In non-interactive mode, pass the task with `-p` and get structured results with `--output-format json`. In the response, `result` is the reply body, `session_id` is the session identifier, `is_error` indicates whether this turn failed, and `usage.output_tokens` is the number of output tokens for this turn:

```bash
claude -p "Reply with exactly two Chinese characters: 收到" --output-format json
```

This article pins the version to `2.1.330` and disables automatic updates so that behavior stays consistent after an instance is rebuilt.

### Sessions and Data Persistence

Claude Code writes state in three places:

| Path | Contents |
|---|---|
| `~/.claude/` | Settings, plugins, debug logs, and the session records under `projects/` |
| `~/.claude/projects/<transliterated-working-directory>/<session-id>.jsonl` | Session records; `--resume` relies on them to continue |
| `~/.claude.json` | Account and global configuration, **outside `~/.claude/`** |

The transliteration rule for the working directory replaces every `/` in the absolute path with `-`: `/opt/data/work` becomes `-opt-data-work`. `CLAUDE_CONFIG_DIR` can move the whole configuration directory elsewhere, but **once it is set, the authoritative location of the global configuration is `$CLAUDE_CONFIG_DIR/.claude.json`, no longer `$HOME/.claude.json`**; see [4.1](#41-background-tasks). When a sandbox is paused, **only data on the mounted volume is kept**; the root filesystem and processes are not (see [4.3](#43-pause-and-resume)). What must survive a pause is not only the session records but also the CLI itself — by default it is installed on the root filesystem and disappears after a resume. This article places all three on the volume, so the approach shown here needs no custom image:

| Contents | Path on the volume | How it is configured |
|---|---|---|
| The CLI itself and the npm global directory | `/opt/data/npm` | `npm install -g --prefix`, see [3.2](#32-claiming-an-instance-and-installing-claude-code) |
| HOME and the configuration directory | `/opt/data/home`, `/opt/data/home/.claude` | Pass `HOME` and `CLAUDE_CONFIG_DIR` through `envs`, see [3.3](#33-configuring-the-model) |
| Working directory and session records | `/opt/data/work` | `cd` inside the command, see [3.5](#35-starting-a-conversation) |

### Process Model

Claude Code does not listen on a TCP port; each session binds to a Unix socket. The sandbox therefore needs no exposed service port and no HTTP health-check endpoint — driving it turn by turn with the E2B SDK's `commands.run` is enough. The container only needs one long-running foreground process as a placeholder; this article uses `command: ["sleep", "infinity"]`, and `claude` is started on demand by the SDK. **Do not configure HTTP probes for this container**: `node:22-slim` has no endpoint such as `/health`, and failing probes make the Pod restart repeatedly. For long tasks, start a background session with `--bg` and let the CLI manage it; see [4.1](#41-background-tasks).

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) is an open-source Kubernetes Operator for Agent sandbox lifecycle management. It manages sandboxes with declarative custom resources and exposes an E2B-compatible interface, so applications can keep using the native E2B SDK to request and operate sandboxes. This article uses five of its capabilities:

| Capability | Description |
|---|---|
| Pre-warmed pool | Use `SandboxSet` to create standby instances in advance; claim one and use it immediately, avoiding a cold-start wait for every session |
| Pause and resume | Pause idle instances to release compute and resume them when a request arrives; supports TTL-based timed pausing and automatic resume on inbound traffic |
| Storage extension | Use `volumeClaimTemplates` to automatically create a dedicated disk for each instance as a workspace that survives pauses |
| Egress credential injection | Use `SecurityProfile` to replace credentials as requests leave the cluster; the real API Key never enters the sandbox |
| Upgrade and image replacement | Use `SandboxUpdateOps` to change instance specs or replace images in batches by label |

Code running inside a sandbox may come from untrusted sources, so this article also narrows its egress scope. **Once you declare `runtimes: [{name: traffic-proxy}]`, you must configure a `TrafficPolicy`**, otherwise all egress traffic is rejected — this is not an optional hardening step; see [1.4](#14-configuring-the-egress-policy).

---

## 1. Prerequisites

### 1.1 Cluster and Components

| Prerequisite | Requirement |
|---|---|
| Kubernetes and Helm | K8s ≥ 1.28; **≥ 1.29** when using `agent-runtime` native sidecar injection; Helm v3.5+ |
| cert-manager, namespace, and storage | cert-manager and trust-manager are required when `enableTLS=true`; `sandbox-system` must be created manually; a working CSI driver is also needed, see [2.1](#21-deploying-via-sandboxset) |

Add the chart repository, and **install the controller before the manager** — the controller provides the CRDs the manager depends on:

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system

helm install agents-sandbox-controller openkruise/agents-sandbox-controller \
  -n sandbox-system --version 0.6.0

helm install agents-sandbox-manager openkruise/agents-sandbox-manager \
  -n sandbox-system \
  --version 0.6.0 \
  --set e2b.domain=<your-domain> \
  --set e2b.adminApiKey=<your-api-key> \
  --set ingress.className=<your-ingress-class-name> \
  --set agentio.enabled=true
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `e2b.domain` and `ingress.className` | The former is the E2B protocol domain. The chart creates Ingresses for three hostnames — `api.<domain>`, `*.<domain>`, and `<domain>` — routing to port 8080 of Sandbox Manager and port 7788 of Sandbox Gateway respectively. The latter takes the actual Ingress controller class name of your cluster, for example `nginx` |
| `e2b.adminApiKey` | The E2B admin API Key. For production, prefer a team-level Key; see [API Keys and Teams](https://openkruise.io/kruiseagents/user-manuals/api-keys-and-teams) |
| `agentio.enabled` | **Must be set to `true` in this article** (disabled by default). Credential injection and the egress policy depend on the Agentio egress traffic stack embedded in the chart |
| Installation order and apply method | The controller must come before the manager. The manager chart also deploys Sandbox Gateway, so no separate installation is needed. At runtime the controller maintains the `template` annotation on the webhook configuration with its own field manager; installing with SSA hits a field ownership conflict (`conflict with "manager"`). Helm 3 uses client-side apply by default — **do not add `--server-side`**. For more details see [Installation](https://openkruise.io/kruiseagents/installation) |

### 1.2 Domain and Certificates

`sandbox-manager` needs a domain to expose the E2B-compatible interface, and services inside the sandbox are reached through subdomains of that domain. Prepare a domain and configure a wildcard certificate and DNS resolution; this article uses `<your-domain>` as the example. When using a private domain, the client must be in a network environment that resolves that domain correctly. When using a self-signed certificate, **merge the system root certificates and the sandbox CA into a single bundle**: `cat <system-root-ca-bundle> <sandbox-ca-path> > ca-combined.pem`. Pointing only at the sandbox CA makes the client stop trusting public certificates, so access to the npm registry and the model service both fail. `SSL_CERT_FILE` points at the merged file; see [3.1](#31-initializing-the-environment). For more details see [Accessing sandbox-manager via E2B Protocol with Self-Signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert) and [Managing sandbox-manager Self-Signed Certificates with cert-manager](https://openkruise.io/kruiseagents/best-practices/cert-manager).

### 1.3 Preparing the Credential Secret

Claude Code has only one class of credential to manage: the **egress** credential used to call the upstream model. It exposes no API service, so there is no inbound credential. The real API Key never enters the sandbox; it is stored as a cluster-side Secret and substituted by the egress proxy when forwarding, while the sandbox holds only a placeholder. Create the Secret **in the namespace where the egress proxy runs**, with the data key fixed to `apiKey`. Write the real key into a file with an editor rather than putting it on the command line:

```bash
install -m 600 /dev/null ./model-api-key   # then write the real key into this file with an editor
kubectl create secret generic claude-code-llm-api-key \
  -n <egress-proxy-namespace> --from-file=apiKey=./model-api-key
rm -f ./model-api-key
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `<egress-proxy-namespace>` | The namespace where the egress traffic extension component (traffic-extension) is deployed. Run `kubectl get deploy -A` to find that component and determine the namespace. With the chart defaults this namespace is `sandbox-system` |
| Why it goes here | The egress proxy can only read Secrets within its permitted scope. Placing it in a business namespace makes credential retrieval fail (`credential unavailable`) and blocks the request per `failStrategy: Block`, which surfaces as a 403 **from the proxy** (not from the upstream model service). Credential transformation of type `ApiKey` always reads the `apiKey` key. Writing via a file keeps the real key out of shell history and the process list, and keeps credentials out of the SandboxSet or SecurityProfile resource bodies |

### 1.4 Configuring the Egress Policy

**This section is not an optional step.** Once the pool template declares `runtimes: [{name: traffic-proxy}]`, the egress proxy captures all egress traffic from the sandbox; without allow rules compiled from a `TrafficPolicy`, the default is to reject. With the same pool, the same image, and the same execution identity, the only variable is whether a policy exists:

| Egress policy | DNS resolution | Model endpoint HTTPS | npm registry HTTPS |
|---|---|---|---|
| Not configured | Succeeds | `TypeError` | `TypeError` |
| allow `kube-dns` + allow `cidr: 0.0.0.0/0` | Succeeds | HTTP 400 (reachable) | HTTP 200 |

**Successful DNS resolution does not mean connectivity.** The criterion must be a real HTTP response, not `socket.connect()`: a transparent proxy accepts the local connection, so the probe always succeeds and has zero discriminating power. First get the path working with a policy that allows everything, then narrow it to production requirements:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: TrafficPolicy
metadata:
  name: claude-code-egress
  namespace: default
spec:
  selector:
    matchLabels:
      app: claude-code
  egress:
    rules:
      - action: allow
        to:
          - service:
              name: kube-dns
              namespace: kube-system
      - action: allow
        to:
          - cidr: 0.0.0.0/0
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `action` and allowlist semantics | `TrafficPolicy.spec.egress.rules[].action` accepts only `allow` and `reject` — **there is no `deny`**. Once a Pod is selected by a policy, any egress traffic that matches no allow rule is rejected, so **no catch-all deny is needed**; to allow all traffic, explicitly allow `cidr: 0.0.0.0/0`. You must explicitly allow the `kube-dns` Service, otherwise domain resolution fails and `claude` cannot reach any service addressed by domain name |
| Peer types under `to` and their scope | This article uses only `cidr` and `service`. Multiple peers within one rule are OR-ed; to express "all destinations", write `cidr: 0.0.0.0/0`. The sandbox must carry `runtimes: [{name: traffic-proxy}]` in the **pool template** — it cannot be injected after claiming. A pooled sandbox only becomes a policy target after it is claimed |
| Status and propagation window | No component in this repository writes the status of this object, so **you cannot use `kubectl get` to tell whether it took effect**; the only criterion is real traffic. After changing a policy, allow about 30 seconds for propagation before verifying. Testing after only 12 seconds mistakes "not yet propagated" for "policy not working" |

After applying, wait about 30 seconds and verify from inside the sandbox with a real HTTP request. The `sbx` below is the instance claimed in [3.2](#32-claiming-an-instance-and-installing-claude-code); run these commands at that point:

```python
probe = """node -e "fetch('https://<model-service-domain><anthropic-compatible-path>/v1/messages',{method:'POST',headers:{'content-type':'application/json',authorization:'Bearer placeholder'},body:'{}',signal:AbortSignal.timeout(15000)}).then(r=>console.log('MODEL_HTTP='+r.status)).catch(e=>console.log('MODEL_ERR='+e.name))" """
print(sbx.commands.run(probe, user="node", timeout=90).stdout)
```

Expected output is `MODEL_HTTP=400`. The 400 comes from the empty request body — **getting an HTTP status code at all proves the path is reachable**; when the policy rejects the request the output is `MODEL_ERR=TypeError`. Replace the URL with `https://registry.npmjs.org/@anthropic-ai/claude-code` and drop the POST parameters; the same method should yield `MODEL_HTTP=200` — `MODEL_HTTP` is a label hardcoded in the snippet and does not change with the target. In production, narrow the allow surface to DNS and the model service CIDR: keep the `kube-dns` rule above and replace the `cidr: 0.0.0.0/0` entry with the one below. **This modifies a field of an existing object**, it is not a complete manifest:

```yaml
      - action: allow
        to:
          - cidr: <model-service-cidr>
```

Fill `<model-service-cidr>` with the CIDR that the model service endpoint resolves to: resolve the domain inside the sandbox first to get the address, then fill in the range it actually belongs to. Installing Claude Code at runtime requires access to the npm registry; if you still need to install packages inside an instance after narrowing, temporarily allow the registry CIDR or switch to a pre-installed image. Combining this with `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` to disable telemetry-style requests reduces access outside the allowlist. After tightening, if only DNS is allowed, domains still resolve but HTTPS requests return `TypeError` — that is exactly what an effective allowlist looks like. For more details see [Traffic Access Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control).

---

## 2. Deploying the Claude Code Pre-warmed Pool

### 2.1 Deploying via SandboxSet

The Claude Code CLI, configuration, and working directory must all survive a pause, so **a dedicated disk is a requirement, not an optional optimization**. Create the StorageClass first:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: claude-code-disk-sc
provisioner: <your-csi-provisioner>
parameters:
  type: <disk-type-your-provider-supports>
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
allowVolumeExpansion: true
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `provisioner` and `parameters.type` | The former is the disk provider. Replace `<your-csi-provisioner>` with the CSI driver name of your cluster. The latter is the disk type. Replace `<disk-type-your-provider-supports>` with a value that provider supports |
| `volumeBindingMode` and `reclaimPolicy` | `WaitForFirstConsumer` delays binding: the Pod is scheduled first, then the disk is created according to the availability zone. With `Delete`, the disk is released when the PVC is deleted; switching to `Retain` only keeps the disk from being deleted — the PVC is still cascade-deleted and a new instance will not automatically take over that disk. `allowVolumeExpansion` permits later expansion, since the working directory accumulates artifacts as tasks run |

Then create the SandboxSet, declaring the volume template, mount point, and `fsGroup`:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: claude-code-sbs
  namespace: default
spec:
  replicas: 1
  pauseStrategy:
    type: Stop
  runtimes:
    - name: agent-runtime        # Injects the runtime component; the E2B command and file interfaces depend on it
    - name: traffic-proxy        # Injects the egress proxy; credential injection and the egress policy depend on it
  template:
    metadata:
      labels:
        app: claude-code
        inject-model-key: "true"  # Selected by the credential injection policy, see 3.4
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      dnsPolicy: ClusterFirst
      hostname: claude-code
      securityContext:
        fsGroup: 1000             # The GID of the node run-as identity; otherwise non-root cannot write to a new disk
      containers:
        - name: sandbox
          image: node:22-slim
          imagePullPolicy: IfNotPresent
          command: ["sleep", "infinity"]   # Long-running placeholder process; claude is started on demand by the SDK
          securityContext:
            readOnlyRootFilesystem: false
          volumeMounts:
            - name: pvcdata
              mountPath: /opt/data
          env:
            - name: DISABLE_AUTOUPDATER
              value: "1"
            # Explicitly overridden to avoid exposing cluster information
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
  volumeClaimTemplates:
    - metadata:
        name: pvcdata
      spec:
        accessModes: ["ReadWriteOnce"]
        storageClassName: claude-code-disk-sc
        resources:
          requests:
            storage: 20Gi
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `image` and `command` | `node:22-slim` meets Claude Code's Node ≥ 22 requirement and includes `/bin/bash` plus `cp`/`mv`/`mkdir`. `["sleep","infinity"]` is a long-running placeholder process; Claude Code does not listen on TCP, so the container does not need to run a service, and **do not configure HTTP probes** |
| `runtimes` | Without `agent-runtime`, the E2B command execution and file read/write interfaces are unavailable. `traffic-proxy` **must be declared in the pool template** — a sidecar cannot be injected once the instance is claimed, and omitting it means credential injection and the egress policy never take effect |
| `pauseStrategy.type: Stop` | Declares the pause strategy explicitly. Pausing releases compute and **keeps only mounted volume data**; the root filesystem and processes are not kept, and the Pod is rebuilt on resume |
| **`fsGroup` and `volumeClaimTemplates`** | `fsGroup: 1000` is the GID of the run-as identity `node`. Without it, a freshly formatted disk is owned by root: `mount` and `df` look perfectly normal, but non-root writes fail with `Permission denied`. The controller creates a PVC named `pvcdata-<sandbox-name>` for each instance, with an ownerReference pointing at that Sandbox, so it is cascade-deleted when the sandbox is deleted; `mountPath` must be an empty directory |
| `DISABLE_AUTOUPDATER` and `resources` | The former disables automatic updates and, together with pinning the version at install time, guarantees reproducibility. Container env does not reach `commands.run`, so it must be passed again through `envs`; see [3.3](#33-configuring-the-model). `requests` must be set explicitly; this article uses the same values as `limits`, and you can raise them for complex tasks |
| `replicas` | The number of pre-warmed instances. When the pool has no available instance, a new request goes through a cold start and takes significantly longer; adjust according to your concurrency |

The image `node:22-slim` creates the `node` user (uid/gid 1000) but sets no `USER`, so the container starts as root. This article selects `node` on every call with `user="node"`; the manifest sets no `runAsUser`. The npm global directory points at `/opt/data/npm` on the volume, and `fsGroup: 1000` makes it writable by `node`, so **installation and execution through the SDK do not need root**. The template label `inject-model-key: "true"` is what the SecurityProfile selector matches; see [3.4](#34-configuring-credential-injection). `traffic-proxy` runs under a separate UID/GID and occupies a set of data-plane reserved ports; the business container must not listen on those ports or use the same UID/GID. Check the actual values with `kubectl get cm sandbox-injection-config -n sandbox-system -o yaml`. For production, pre-install Claude Code into a custom image to skip runtime installation and remove the dependency on npm registry reachability; **do not place the pre-installed path under a volume mount point** (the mount would shadow the image content). Content in the image is restored anyway after the Pod is rebuilt — what is lost is only the runtime writable layer. Sessions, configuration, and the working directory still need to be placed on the volume. Pin the image version to a specific tag. For more details see [Volume Claim Templates](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template).

### 2.2 Verifying the Deployment

Replace `<your-csi-provisioner>` and `<disk-type-your-provider-supports>` with your cluster's values first. Then save the StorageClass manifest above as storageclass.yaml and the SandboxSet manifest above as sandboxset.yaml, and apply them:

```bash
kubectl apply -f storageclass.yaml
kubectl apply -f sandboxset.yaml
kubectl get sbs claude-code-sbs
```

Expected output:

```
NAME              REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
claude-code-sbs   1          1           1                 1                          xxxxxxxx         90s
```

List the available instances that have not been claimed, and check the volume and run-as identity. Write multiple label conditions comma-separated in a single `-l`; with two separate `-l` flags only the last one takes effect, which also lists instances from other pre-warmed pools:

```bash
kubectl get sbx -l agents.kruise.io/sandbox-pool=claude-code-sbs,agents.kruise.io/sandbox-claimed=false
kubectl get pvc pvcdata-claude-code-sbs-xxxxx
kubectl get pod claude-code-sbs-xxxxx -o jsonpath='{.spec.securityContext.fsGroup}{"\n"}'
kubectl get pod -l app=claude-code
```

The first command lists instances with `STATUS` `Running` and `CLAIMED` `false`. The PVC `STATUS` should be `Bound` and its `CAPACITY` `20Gi`. `fsGroup` should print `1000`. An empty value means it did not reach the Pod spec, and non-root writes will fail. `RESTARTS` in the last command should be 0. If it keeps growing, first check whether an HTTP probe was configured by mistake. Verify that the volume is truly writable as `node` after you claim an instance; see [3.2](#32-claiming-an-instance-and-installing-claude-code).

---

## 3. Using Claude Code via the E2B SDK

You can connect the native E2B Python SDK and JavaScript SDK to `sandbox-manager` with the following environment variables. This section uses the Python SDK as the example and consistently uses `from e2b import Sandbox`.

### 3.1 Initializing the Environment

```bash
pip install "e2b==2.50.0" "e2b-code-interpreter==2.9.2"

export E2B_DOMAIN=<your-domain>
export E2B_API_KEY=<your-api-key>
export SSL_CERT_FILE=/path/to/ca-combined.pem   # when using a self-signed certificate
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| SDK versions | Pin `e2b==2.50.0` and `e2b-code-interpreter==2.9.2` to stay compatible with the v1 API. These are the latest stable versions whose create and connect operations still use the v1 API; starting with `e2b==2.51.0`, `Sandbox.create()` and `Sandbox.connect()` call the v2 API. Pin both packages together so a dependency upgrade cannot change the API version |
| `E2B_DOMAIN`, `E2B_API_KEY`, and `SSL_CERT_FILE` | The domain carries **no `*` prefix** — use the bare domain. The Key looks like `e2b_` followed by hexadecimal characters; use a Team Key day to day, which is bound to a single namespace. `SSL_CERT_FILE` points at the bundle **merged** from the system root certificates and the sandbox CA; see [1.2](#12-domain-and-certificates) |

### 3.2 Claiming an Instance and Installing Claude Code

Claim an instance from the pre-warmed pool. `template` takes the pre-warmed pool (SandboxSet) name, not an image name. `never-timeout` disables the default 300-second automatic reclamation and must be set for long sessions. `request_timeout` is the client request timeout. When the pool has no available instance the request goes through a cold start, so leave plenty of headroom:

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="claude-code-sbs", timeout=3600, request_timeout=300,
    metadata={"e2b.agents.kruise.io/never-timeout": "true"},
)
print(sbx.sandbox_id)
```

Expected output is `default--claude-code-sbs-xxxxx`. The Sandbox ID format is `{Namespace}--{Sandbox name}`; the trailing 5-character suffix is randomly generated by the controller, and subsequent kubectl operations use the Sandbox name with the prefix removed. This article consistently uses `claude-code-sbs-xxxxx`; replace it with your own instance name in practice. Call `sbx.kill()` when you are done: a claimed instance is not returned to the pool, and not releasing it keeps consuming capacity. If you want instances to pause automatically when idle and resume automatically on request, see [4.4](#44-timed-auto-pause-and-traffic-triggered-resume); do not set `never-timeout` in that scenario.

**`commands.run` does not inherit container env, and `envs=` cannot change PATH.** This is the most common pitfall when installing onto the volume:

| Approach | Result |
|---|---|
| Variables written into the SandboxSet container `env` | Processes started by the SDK **cannot read them** |
| `envs={"HOME": "/opt/data/home"}` | **Takes effect**; `echo $HOME` inside the command returns that value |
| `envs={"PATH": "/opt/data/npm/bin:..."}` | **Ignored**; envd uses its own default PATH `/usr/local/bin:/usr/bin:/bin:/usr/local/games:/usr/games` |
| Running `command -v claude` right after installation | Exit code 1, not on the default PATH; the absolute path `/opt/data/npm/bin/claude --version` works fine |

So pass non-secret configuration through `envs=` on every call, while **PATH must be exported inside the command**, otherwise you get `claude: command not found`. Below, first confirm the volume is writable, then install the CLI onto the volume and verify the artifacts:

```python
PATH_PREFIX = "export PATH=/opt/data/npm/bin:$PATH; "

print(sbx.commands.run(
    "id; df -h /opt/data | tail -1; "
    "touch /opt/data/wtest && echo WRITE_OK && rm -f /opt/data/wtest; "
    "mkdir -p /opt/data/home /opt/data/work /opt/data/npm",
    user="node", timeout=60).stdout)

print(sbx.commands.run(PATH_PREFIX + """
npm install -g --prefix /opt/data/npm @anthropic-ai/claude-code@2.1.330 \
  --no-audit --no-fund > /opt/data/npm-install.log 2>&1
echo NPM_RC=$?; tail -6 /opt/data/npm-install.log
ls -l /opt/data/npm/bin; /opt/data/npm/bin/claude --version
claude --version; readlink -f $(command -v claude)
""", user="node", timeout=900).stdout)
```

Expected output:

```
uid=1000(node) gid=1000(node) groups=1000(node)
/dev/vdb        20G   24K   20G   1% /opt/data
WRITE_OK
NPM_RC=0
added 2 packages in 9s
total 0
lrwxrwxrwx 1 node node 60 Dec  7 10:00 claude -> ../lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe
2.1.330 (Claude Code)
2.1.330 (Claude Code)
/opt/data/npm/lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe
```

The device name, the `ls -l` columns, and the npm timing vary by environment. The criteria are `WRITE_OK`, `NPM_RC=0`, two version lines, and a `readlink` result under `/opt/data/npm`. The two version lines come from the absolute-path invocation and from `claude` after exporting PATH. If you see `Permission denied` instead of `WRITE_OK`, the Pod-level `fsGroup` did not take effect. Go back to [2.1](#21-deploying-via-sandboxset) and check.

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `--prefix /opt/data/npm` and the version | The global directory is placed on the volume, so no reinstallation is needed after a resume; the directory is writable by `node` thanks to `fsGroup`, so `user="node"` is enough and root is not required. Pin the version to `@2.1.330` rather than `@latest`, combined with `DISABLE_AUTOUPDATER=1`, to guarantee reproducibility |
| Log redirection | Write npm output to a file, then `echo NPM_RC=$?`. **Do not write `npm install ... \| tail -2`**: the pipeline exit code comes from `tail`, so an npm failure is masked as success |
| Success criteria | Verify the artifacts exist plus the absolute-path invocation prints a version number. The package ships platform-specific native binaries, so an install command returning 0 does not mean it is executable. Runtime installation depends on egress to the npm registry; a flaky path reports `ECONNRESET` — just retry, and for production pre-install into an image |

### 3.3 Configuring the Model

Put the persistence paths, model configuration, and a command wrapper function into a reusable module that later sections import directly. The configuration in `envs` must be passed on every call because `commands.run` does not inherit container env; `PATH_PREFIX` exists because `envs` cannot change PATH, so it must be exported inside the command. Create `cc_common.py`:

```python
WORKDIR = "/opt/data/work"
envs = {
    "HOME": "/opt/data/home",
    "CLAUDE_CONFIG_DIR": "/opt/data/home/.claude",
    "ANTHROPIC_AUTH_TOKEN": "FAKE_TOKEN_PLACEHOLDER_0000",
    "ANTHROPIC_BASE_URL": "https://<model-service-domain><anthropic-compatible-path>",
    "ANTHROPIC_MODEL": "<model-name>",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "<model-name>",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "<model-name>",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "<model-name>",
    "CLAUDE_CODE_SUBAGENT_MODEL": "<model-name>",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    "DISABLE_AUTOUPDATER": "1",
}
PATH_PREFIX = "export PATH=/opt/data/npm/bin:$PATH; "

def run(sbx, cmd, timeout=300):
    """Run everything as node, automatically adding the PATH prefix and the configuration above."""
    return sbx.commands.run(PATH_PREFIX + cmd, envs=envs, user="node", timeout=timeout)
```

**Key Configuration Parameters:**

| Variable | Description |
|---|---|
| `HOME` / `CLAUDE_CONFIG_DIR` | Both point onto the volume, so `~/.claude/` and the session records are written to the volume as well. `CLAUDE_CONFIG_DIR` also changes the authoritative location of the global configuration; see [4.1](#41-background-tasks) |
| **`ANTHROPIC_AUTH_TOKEN`** | Sends the `Authorization: Bearer <value>` request header; the value automatically gets the `Bearer ` prefix. Fill in a **placeholder** here — the real credential is substituted by the egress proxy, see [3.4](#34-configuring-credential-injection). `ANTHROPIC_API_KEY` sends the `x-api-key` header instead; this article overrides `authorization`, so `AUTH_TOKEN` is required and the two must not be mixed |
| `ANTHROPIC_BASE_URL` and `ANTHROPIC_MODEL` | The former is the root of an Anthropic-compatible endpoint. The CLI appends `/v1/messages`, so do not put `/v1` in this value. For the official Anthropic API the value is `https://api.anthropic.com`. For a gateway, use the path that gateway exposes for the Anthropic protocol; this article writes it as `<anthropic-compatible-path>`. The latter takes a specific model name supported by the model service. The model must support tool calling, otherwise file edits and commands cannot be executed |
| `ANTHROPIC_DEFAULT_*_MODEL` | Override the default models for the Haiku/Sonnet/Opus tiers respectively; when the endpoint does not offer a given tier, point them all at the same available model. `CLAUDE_CODE_SUBAGENT_MODEL` specifies the subagent model |
| The two switches and `envs` visibility | `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` disables non-essential outbound requests, pairing with the narrowed egress policy; `DISABLE_AUTOUPDATER` is already set in the container env, but `commands.run` cannot read it, so **it must be passed again here**. Create-time `envs` are recorded in the instance annotation `agents.kruise.io/init-runtime-request`; the `envs` passed to each `commands.run` are not. **Put only placeholder values and non-secret configuration in either place**, never real credentials |

Create the configuration directory and skip the official login onboarding. `hasCompletedOnboarding` is written to `$CLAUDE_CONFIG_DIR/.claude.json`; only when `CLAUDE_CONFIG_DIR` is unset does it land in `$HOME/.claude.json`. For the full meaning of each variable see [Claude Code environment variables](https://code.claude.com/docs/en/env-vars).

```python
from cc_common import run, WORKDIR

run(sbx, "mkdir -p /opt/data/home/.claude " + WORKDIR, timeout=60)
run(sbx, """printf '{"hasCompletedOnboarding":true}' > /opt/data/home/.claude/.claude.json""", timeout=60)
```

### 3.4 Configuring Credential Injection

The OpenKruise Agents egress proxy can replace credentials while forwarding requests: **the sandbox holds only a placeholder, the real credential is stored in a cluster-side Secret, and the proxy substitutes it before sending the request to the target service** — transparent to the application. The credential Secret was already created in [1.3](#13-preparing-the-credential-secret); this section creates the injection rule:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: claude-code-llm-inject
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
              name: claude-code-llm-api-key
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
| API group, `selector`, and `domains` | `SecurityProfile` belongs to `agents.kruise.io/v1alpha1` and carries credentials in an ordinary K8s Secret, with no extra identity object needed. `selector` matches Pod labels, so writing `inject-model-key: "true"` in the SandboxSet template labels is enough; see [2.1](#21-deploying-via-sandboxset). Target domains support the `*.example.com` wildcard, only matching domains are injected, and this article injects only for `https` |
| `credentialRef.secret` and `failStrategy` | The former points at the Secret created in [1.3](#13-preparing-the-credential-secret); **`namespace` must explicitly point at the namespace where the egress proxy runs**. Putting it in a business namespace means the credential cannot be fetched and the request is blocked per `Block`, surfacing as a 403 from the proxy. The latter decides what happens when credential retrieval fails: the default `Block` blocks the request, while `Allow` lets the original request through. The enum also has `Ignore`, which currently behaves the same as `Allow` |
| `targetHeaders`, `value.template`, and rule count | This article overrides `authorization`, matching the header sent by `ANTHROPIC_AUTH_TOKEN`. The template uses Go syntax, and `{{ .Token }}` is the fixed form representing the real credential fetched from the Secret. A single rule supports only one `tokenTransformation`; injecting different credentials for different domains requires separate rules. It applies only to **egress** requests that pass through the egress proxy |

**HTTPS targets require the proxy to terminate TLS.** To rewrite the `authorization` header the proxy must first decrypt the traffic. Make sure the target domain is within the egress gateway's TLS termination scope and that the sandbox trusts the gateway CA; **do not substitute flags that skip certificate verification for CA trust**. To verify that injection works, check the audit logs of the egress traffic extension component:

```bash
kubectl logs -n <egress-proxy-namespace> \
  -l app.kubernetes.io/name=traffic-extension --tail=3000 | grep claude-code-sbs-xxxxx
```

For a request that hit injection, `outcome` is `mutated` and `actions` names the rule that matched; when the credential cannot be fetched it is `blocked`, and when nothing matched it is `passthrough`. The expected counts for one normal conversation turn are `mutated=1 blocked=0 passthrough=0`, which is more direct than only looking at the model reply. Then confirm that no real key was written into the configuration directory. Run this through the SDK, not on the client:

```python
from cc_common import run, WORKDIR

print(run(sbx, "grep -rEc '(^|[^A-Za-z0-9_-])sk-[A-Za-z0-9_-]{16,}' /opt/data/home/.claude; echo GREP_RC=$?", timeout=60).stdout)
```

The expected count for every file is `0`, and `GREP_RC=1`. `grep` exits 1 when it selects no line, and `commands.run` raises `CommandExitException` on a non-zero exit code, so print the exit code explicitly with `; echo GREP_RC=$?`. `GREP_RC=2` is a real read error. The recursive scan already covers `.claude.json`, because `CLAUDE_CONFIG_DIR` puts that file inside `/opt/data/home/.claude`. The pattern matches `sk-` only at a line start or after a character outside `[A-Za-z0-9_-]`, followed by at least 16 characters. This avoids substrings such as `task-` and `disk-`, and also skips a key glued to a preceding word (`token_sk-...`). Lower the bound if your gateway issues shorter keys. For more details see [Credential Injection](https://openkruise.io/kruiseagents/user-manuals/security/credential-injection).

### 3.5 Starting a Conversation

Once the model and credentials are wired up, you can start a conversation. `cd` into the working directory inside the command first, so session records land in the expected place:

```python
import json
from cc_common import run, WORKDIR

result = json.loads(run(sbx,
    'cd %s && claude --dangerously-skip-permissions --output-format json '
    '-p "Reply with exactly two Chinese characters: 收到"' % WORKDIR, timeout=360).stdout)
print(result["result"], result["session_id"])
print(result["is_error"], result["usage"]["output_tokens"])
```

Expected output looks like `收到 xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx` and `False 12`; the reply `收到` is the Chinese word for "received".

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `cd` and `--dangerously-skip-permissions` | Session records are stored in per-working-directory subdirectories. Without `cd`, the "current directory" differs from the path where you later read back artifacts; see [3.7](#37-verifying-that-tools-really-execute-inside-the-sandbox). This flag skips per-action confirmation in unattended scenarios, paired with an egress policy to limit the blast radius; when you need a human gate, use [4.2](#42-human-approval-gate) instead |
| `--output-format json` and `timeout` | Get structured results. The success criterion is `is_error` being `false` **and** `usage.output_tokens` greater than 0 — do not rely on the process exit code alone. Set `timeout` according to the expected task duration; a foreground `-p` turn waits for all tool calls to finish before returning. The output may carry non-JSON leading lines; if parsing fails, scan backwards for the first line starting with `{` and then `json.loads` it |

### 3.6 Resuming a Session

Continue the conversation with the `session_id` returned by the previous turn so the model can reference earlier context:

```python
import json
from cc_common import run, WORKDIR

followup = json.loads(run(sbx,
    'cd %s && claude --dangerously-skip-permissions --output-format json '
    '--resume %s -p "Translate the two characters I just asked you to reply with into English. Reply with only the English word"'
    % (WORKDIR, result["session_id"]), timeout=360).stdout)
print(followup["result"])
print(run(sbx, "find /opt/data/home/.claude/projects -name '*.jsonl'", timeout=60).stdout)
```

Expected output is `Received` (the wording varies by model; the criterion is that it refers to the previous turn), plus the session record path `/opt/data/home/.claude/projects/-opt-data-work/<session-id>.jsonl`. The directory name `-opt-data-work` is exactly the transliteration of the working directory `/opt/data/work`. For multi-step tasks, reuse the session with `--resume` to avoid reloading context repeatedly; because the records are on the volume, this works across pauses too — see [4.3](#43-pause-and-resume).

### 3.7 Verifying That Tools Really Execute Inside the Sandbox

Let Claude Code create a file on its own, then read it back independently from outside the sandbox:

```python
from cc_common import run, WORKDIR

run(sbx, "rm -f %s/proof.txt" % WORKDIR, timeout=60)
run(sbx, 'cd %s && claude --dangerously-skip-permissions --output-format json '
         '-p "Create a file named proof.txt in the current directory with the content hello-neutral, then tell me you have created it"' % WORKDIR,
    timeout=360)
print(sbx.files.read(WORKDIR + "/proof.txt"))
```

Expected output is `hello-neutral`. The criterion is the real file content read back from outside the sandbox via `files.read` — **do not trust the model's claim that it "already created" the file**. The `cd` directory in the command must match the read-back path: the "current directory" the model refers to is its process's working directory, not your client's directory. `rm -f` any artifact with the same name first, so leftovers from a previous turn cannot make this turn look successful. Tool execution and artifacts both land inside the sandbox, not on the client.

### 3.8 Destroying the Instance

After the task finishes, call `sbx.kill()` to destroy it explicitly; the PVC is cascade-deleted with the sandbox. A claimed instance is not returned to the pool, and failing to release it keeps consuming capacity so later requests go through cold starts; instances paused under `never-timeout` are not automatically reclaimed either. When you are done with a pre-warmed pool used for verification, scale the replicas to 0: `kubectl scale sbs claude-code-sbs --replicas=0`.

---

## 4. Advanced Usage

### 4.1 Background Tasks

For long tasks, start a background session with `--bg`: the start command returns immediately, the task keeps running inside the instance, and you can check status and fetch output at any time. Unattended startup has four gates; missing any one produces `--bg with bypassPermissions requires accepting the disclaimer first`:

| Gate | Location |
|---|---|
| Skip-permissions mode accepted | `bypassPermissionsModeAccepted` in `$CLAUDE_CONFIG_DIR/settings.json` |
| Login onboarding completed | `hasCompletedOnboarding` in `$CLAUDE_CONFIG_DIR/.claude.json` |
| bypass mode accepted globally | `bypassPermissionsModeAccepted` in `$CLAUDE_CONFIG_DIR/.claude.json` |
| Working directory trusted | `projects.<working-directory>.hasTrustDialogAccepted` in `$CLAUDE_CONFIG_DIR/.claude.json` |

**The locations change with `CLAUDE_CONFIG_DIR`.** Once that variable is set, the authoritative location of the global configuration is `$CLAUDE_CONFIG_DIR/.claude.json`; writing these keys to `$HOME/.claude.json` will not be read — this is the most common failure when copying a setup that did not set `CLAUDE_CONFIG_DIR`.

```python
from cc_common import run, WORKDIR

run(sbx, "mkdir -p /opt/data/home/.claude " + WORKDIR, timeout=60)
run(sbx, """printf '{"bypassPermissionsModeAccepted":true}' > /opt/data/home/.claude/settings.json"""
         """ && printf '{"hasCompletedOnboarding":true,"bypassPermissionsModeAccepted":true,"projects":{"%s":{"hasTrustDialogAccepted":true}}}' > /opt/data/home/.claude/.claude.json""" % WORKDIR,
    timeout=60)
run(sbx, "rm -f %s/bg.txt" % WORKDIR, timeout=60)
print(run(sbx, 'cd %s && claude --bg --dangerously-skip-permissions -- '
               '"Run this command: sleep 40; echo done > %s/bg.txt. Reply DONE when it finishes."' % (WORKDIR, WORKDIR),
          timeout=180).stdout)
```

Expected output:

```
backgrounded · xxxxxxxx
  claude agents             list sessions
  claude attach xxxxxxxx    open in this terminal
  claude logs xxxxxxxx      show recent output
  claude stop xxxxxxxx      stop this session
```

Measured startup returns in 0.36 seconds. Reading the artifact immediately at this point yields `NOT_YET` (`cat /opt/data/work/bg.txt 2>/dev/null || echo NOT_YET`), which is exactly the criterion for background semantics: a foreground `-p` waits until all tool calls finish before returning. Check status, wait for completion, read the artifact, and fetch terminal output:

```python
import json, re, time

short_id = json.loads(run(sbx, "claude agents --json", timeout=90).stdout)[0]["id"]
deadline = time.time() + 600
while time.time() < deadline:
    sessions = json.loads(run(sbx, "claude agents --json --all", timeout=90).stdout)
    state = next((s["state"] for s in sessions if s["id"] == short_id), None)
    if state == "done":
        break
    if state in ("failed", "stopped"):
        raise RuntimeError("background session %s ended in state %s" % (short_id, state))
    if state is None:
        raise RuntimeError("background session %s disappeared" % short_id)
    time.sleep(5)
else:
    raise TimeoutError("background session %s did not finish in 600s" % short_id)
print(sbx.files.read(WORKDIR + "/bg.txt"))
logs = run(sbx, "claude logs %s" % short_id, timeout=90)
print(re.sub(r"\x1b\[[0-9;]*[A-Za-z]", "", logs.stdout))
```

`claude agents --json` returns an array whose first element is expected to have the fields `"kind": "background"`, `"state": "working"`, `"cwd": "/opt/data/work"`, and `"id": "xxxxxxxx"`. `state` takes the values `working`, `blocked`, `done`, `failed`, and `stopped`. `working` means the task is running. `blocked` means the session waits for input or approval; the loop keeps polling, so a session that stays blocked reaches the 600-second deadline. It becomes `done` on normal completion, and reading back the artifact should yield `done`. `failed` and `stopped` are end states that are not success; `stopped` also covers a session you ended with `claude stop`. The loop above raises immediately instead of waiting for the timeout. `--all` also lists finished sessions. The output of `claude logs` contains terminal control characters, so strip ANSI escape sequences before using it as a text criterion. For the full definition of CLI options see [CLI reference](https://code.claude.com/docs/en/cli-reference).

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `--bg` and `--` | `--bg` and `-p` are mutually exclusive: `-p` is a single foreground turn, `--bg` is a background session. The prompt is a positional argument and **must come after `--`**, otherwise a preceding variadic option swallows it as its value |
| Acceptance flag locations | Both files live inside `$CLAUDE_CONFIG_DIR`, not `$HOME`: `settings.json` holds `bypassPermissionsModeAccepted`, while `.claude.json` holds `hasCompletedOnboarding`, `bypassPermissionsModeAccepted`, and `hasTrustDialogAccepted` under `projects`. `hasTrustDialogAccepted` is recorded per working directory, and the key must exactly match the directory you `cd` into in the command. After the CLI runs it merges its own keys such as `numStartups` and `tipsHistory` into `.claude.json`; the keys you wrote are preserved |
| Relationship with pausing | Pausing rebuilds the Pod, so **running background processes are not preserved**. Session records are on the volume, so after a resume you can continue the conversation with `--resume`, but background tasks must be started again. `claude stop <id>` terminates a background session |

### 4.2 Human Approval Gate

Stop dangerous actions and wait for a human to approve them, using the Agent SDK's `canUseTool` hook. The SDK is installed on the volume, in the same container as `claude`:

```python
from cc_common import run, WORKDIR

run(sbx, "mkdir -p /opt/data/adapter", timeout=60)
print(run(sbx, "cd /opt/data/adapter && npm init -y >/dev/null 2>&1 && "
               "npm install @anthropic-ai/claude-agent-sdk@0.3.334 --no-audit --no-fund "
               "> /opt/data/sdk.log 2>&1; echo RC=$?; tail -2 /opt/data/sdk.log", timeout=900).stdout)
```

Expected output is `RC=0` and `added 105 packages in 30s`. Write the approval script to `/opt/data/adapter/approve.js`:

```javascript
const { query } = require('@anthropic-ai/claude-agent-sdk');
const decision = process.argv[2] || 'deny';   // For demonstration; replace it with your approval system in production

const canUseTool = async (toolName, input) => {
  console.log('APPROVAL_REQUEST tool=' + toolName + ' input=' + JSON.stringify(input));
  // Hand the request to a human or an approval system; set your own timeout and deny by default when nobody answers, so the task does not hang
  const verdict = await Promise.race([
    new Promise((r) => setTimeout(() => r(decision), 100)),
    new Promise((r) => { const t = setTimeout(() => r('deny'), 120000); t.unref(); }),
  ]);
  return verdict === 'allow' ? { behavior: 'allow', updatedInput: input }
                             : { behavior: 'deny', message: 'denied by operator' };
};

(async () => {
  for await (const m of query({
    prompt: 'Run this shell command: echo hi > /opt/data/work/ap.txt. Reply OK when it finishes.',
    options: { cwd: '/opt/data/work', permissionMode: 'default', canUseTool,
               pathToClaudeCodeExecutable: '/opt/data/npm/bin/claude' },
  })) {
    if (m.type === 'result') console.log('RESULT=' + m.result);
  }
})();
```

Save the script above as approve.js next to your driver script. The next block reads that local file into `APPROVE_JS` and writes it into the sandbox. Then run the allow and deny arms separately, always reading artifacts back from outside the sandbox:

```python
APPROVE_JS = open("approve.js", encoding="utf-8").read()   # save the script above as approve.js next to your driver script
sbx.files.write("/opt/data/adapter/approve.js", APPROVE_JS)

for arm in ("allow", "deny"):
    run(sbx, "rm -f %s/ap.txt" % WORKDIR, timeout=60)
    print(arm, run(sbx, "cd /opt/data/adapter && node approve.js %s" % arm, timeout=420).stdout)
    print(run(sbx, "cat %s/ap.txt 2>/dev/null || echo ABSENT" % WORKDIR, timeout=60).stdout)
```

Expected output:

```
allow APPROVAL_REQUEST tool=Bash input={"command":"echo hi > /opt/data/work/ap.txt","description":"..."}
RESULT=OK
hi
deny APPROVAL_REQUEST tool=Bash input={"command":"echo hi > /opt/data/work/ap.txt","description":"..."}
RESULT=<the model states the call was denied>
ABSENT
```

Both arms receive an approval request whose input carries the full `command` and `description`, enough for a human to make a decision. The allow arm produces the artifact, the deny arm does not, and the model reply explicitly states that it was denied.

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `canUseTool` and `permissionMode` | The callback fires before every tool call and returns `allow` or `deny`; the SDK handles the control-protocol handshake with the CLI. `permissionMode` must be a mode that asks, such as `default`, for `canUseTool` to be triggered; other values are `acceptEdits` / `plan` / `dontAsk` / `auto` / `bypassPermissions` |
| `pathToClaudeCodeExecutable` and `cwd` | The former points at `/opt/data/npm/bin/claude` **on the volume**; the SDK and the CLI must be in the same container. The latter must stay consistent with the working directory on the CLI side so artifact paths line up |
| Callback timeout and model configuration | Set a timeout in the callback itself and return `deny`, so that with no responder it **denies by default** instead of hanging. After a denial the model may retry, waiting another round each time, so total task duration can be several times the timeout value. Model configuration enters the node process through `envs` and is then inherited by the `claude` it starts |

To narrow the tool surface while keeping approval, pass CLI options through with `extraArgs`: append `extraArgs: { restricted: null, tools: 'Bash' },` to the `options` above. `restricted` removes the other built-in tools and confines file tools to the working directory, while `tools` names the tools to keep; both can be used together with `canUseTool`. For more details see [Claude Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview).

**This gate is not a security boundary against code inside the sandbox.** The callback runs in the same container and under the same UID as the agent. Code in the sandbox can read the approver's arguments and environment through `/proc/<pid>/cmdline` and `/proc/<pid>/environ`, rewrite `approve.js` on the writable volume, or start `claude --dangerously-skip-permissions` on its own. Use this pattern only to add a human checkpoint for a cooperative agent. To enforce approval against untrusted code, run the approval authority in a second container in the same Pod. Each container has its own PID namespace, so the agent cannot read the approver's environment. Keep the approval token only in that container and require it on every approve call. This article does not provide a verified manifest for that layout.

### 4.3 Pause and Resume

Pausing an instance when a session is idle releases CPU and memory, and it resumes when a request arrives. This article explicitly declared `pauseStrategy: {type: Stop}` in [2.1](#21-deploying-via-sandboxset); under that strategy:

| Contents | Preserved? |
|---|---|
| Data on the mounted volume (PVC) | **Preserved** |
| Sandbox root filesystem | Not preserved |
| Processes and memory state | Not preserved |
| Sandbox identity (Sandbox ID) | **Preserved** |

On resume the controller rebuilds the Pod. Because the CLI, HOME, and working directory are all on the volume, **no reinstallation is needed after a resume and sessions can be continued**; any state that must survive a pause has to be written to the mounted volume. First write two markers to observe the preservation scope, then pause:

```python
import json
from cc_common import run, WORKDIR

run(sbx, "printf 'volume-marker' > /opt/data/keep.txt; "
         "printf 'rootfs-marker' > /tmp/lost.txt", timeout=60)
sbx.pause()
```

Use `kubectl get sbx claude-code-sbs-xxxxx -n default -o jsonpath='{.status.phase}{"\n"}{.status.conditions[?(@.type=="SandboxPaused")].reason}{"\n"}'` to confirm the phase and pause reason; expected output is `Paused` and `StopPauseSucceed`. Resume and check the preservation scope. Rebuilding the Pod takes time, so the client needs retries:

```python
import time
from e2b import Sandbox

for attempt in range(6):
    try:
        sbx = Sandbox.connect("default--claude-code-sbs-xxxxx", timeout=3600)
        break
    except Exception as e:
        print("resume attempt %d failed: %s" % (attempt, e))
        if attempt == 5:
            raise
        time.sleep(10)   # Rebuilding the Pod takes time; wait 10 seconds and retry

print(run(sbx, "cat /opt/data/keep.txt", timeout=90).stdout)
print(run(sbx, "cat /tmp/lost.txt 2>/dev/null || echo ABSENT", timeout=90).stdout)
print(run(sbx, "claude --version", timeout=120).stdout)
```

Expected output in order: `volume-marker` (the marker on the volume is preserved), `ABSENT` (the root filesystem marker is gone), and `2.1.330 (Claude Code)` (the CLI is still available on the volume). Measured pause took 6.18 seconds and resume with a volume took 17.97 seconds. Resuming a pool with PVCs is slower than a pool without volumes, and the duration fluctuates with instance state, so leave ample timeout on the calling side. Continue a pre-pause session across the pause:

```python
print(json.loads(run(sbx,
    'cd %s && claude --dangerously-skip-permissions --output-format json '
    '--resume %s -p "Translate the two characters I just asked you to reply with into English. Reply with only the English word"'
    % (WORKDIR, result["session_id"]), timeout=360).stdout)["result"])
```

Expected output is `Roger` (the wording varies by model; the criterion is that it references the pre-pause context).

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| Pause strategy and `pause()` / `connect()` | Write `pauseStrategy: {type: Stop}` explicitly; the strategy determines the preservation scope, so do not rely on defaults. `pause()` blocks synchronously until the instance enters `Paused`; `connect()` resumes the instance. Right after a pause begins, the underlying action may still be finishing and the resume request is rejected quickly — wait a moment and retry, and it succeeds |
| Long-lived connections, background tasks, and retention duration | After a resume, long-lived connections such as WebSocket, SSE, and gRPC do not recover automatically; the client must reconnect. Running background processes are not preserved and must be started again; see [4.1](#41-background-tasks). The pause retention duration is set through `e2b.agents.kruise.io/reserve-paused-sandbox-duration` in Go duration format (write 7 days as `168h`; `7d` is not supported). Instances not resumed before expiry are deleted. For more details see [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume) |

### 4.4 Timed Auto-pause and Traffic-triggered Resume

If you want the platform to pause automatically after a fixed duration and resume automatically when a request arrives, pass `timeout` and `lifecycle` when creating the instance, and **do not set `never-timeout`**:

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="claude-code-sbs", timeout=420, request_timeout=300,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

When the timeout expires the instance pauses automatically. Sending a request to the sandbox at that point triggers a resume — **you do not need to call `connect()` first**: the SDK's command and file operations also go through the gateway and will resume the instance. The first resume attempt may be rejected quickly, so the client must retry:

```python
import time
from cc_common import run

def run_with_wake(cmd, timeout=120):
    for attempt in range(6):
        try:
            return run(sbx, cmd, timeout=timeout)
        except Exception as e:
            if attempt == 5 or "sandbox wake failed" not in str(e):
                raise
            time.sleep(10)   # Right after pausing, a resume is rejected quickly; wait 10 seconds and retry

print(run_with_wake("echo awake").stdout)
```

Expected output is `awake`, and the instance phase goes from `Paused` back to `Running`. Measured: the first resume was rejected within 0.05 seconds (`sandbox wake failed`), and retrying after 10 seconds succeeded, taking 17.68 seconds.

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `on_timeout` | Must be explicitly set to `pause`. The API default is `kill`, which destroys the instance if you leave it unset |
| `auto_resume` and the gateway switch | Setting `True` attaches the gateway's traffic-triggered resume rule; with `False`, traffic-triggered resume does not work and requests report `healthy sandbox not found`. Traffic-triggered resume requires Sandbox Gateway to enable `enable-wake-on-traffic` |
| **The post-resume countdown has a 5-minute floor** | The initial countdown at creation honors the configured `timeout`; **after a resume the countdown restarts with a 5-minute floor**, and values below 5 minutes are treated as 5 minutes. Measured: the new `pauseTime` after a resume was 401 seconds away. When observing the second pause, the window must exceed 300 seconds, otherwise you will wrongly conclude the platform did not pause |
| Relationship with `never-timeout` | The two are mutually exclusive. `never-timeout` prevents the pause-time field from being generated, which disables timed pausing |

Check the gateway switch and observe whether pausing is triggered. **Do not poll for liveness with the SDK** — that resets the countdown:

```bash
kubectl get cm envoy-config -n sandbox-system -o yaml | grep -A 1 wake-on-traffic
kubectl get sandbox claude-code-sbs-xxxxx -n default \
  -o jsonpath='{.status.phase}{"\n"}{.spec.pauseTime}{"\n"}'
```

Expected output includes `enable-wake-on-traffic: true`, plus the instance's `phase` and `pauseTime`. The `wake-timeout-seconds` in the same place is the gateway's upper bound for waiting for a resume to complete. **Its value differs by deployment configuration. Set it according to the instance's actual resume duration.** In this article a volume-backed instance takes about 18 seconds to resume. Set the upper bound clearly above that value. When the TTL expires, `phase` changes from `Running` to `Paused`. `pauseTime` is the moment computed from `timeout` at creation. For more details see [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume).

### 4.5 Upgrading and Replacing the Image

Use `SandboxUpdateOps` to modify instance specs or images in batches by label:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxUpdateOps
metadata:
  name: claude-code-res-update
  namespace: default
spec:
  selector:
    matchLabels:
      app: claude-code
  stateFilter:
    states: ["Running"]
  patch:
    spec:
      containers:
        - name: sandbox
          resources:
            requests:
              cpu: 1
              memory: 2Gi
            limits:
              cpu: 1
              memory: 2Gi
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `selector`, `patch`, and `stateFilter` | `selector` is required and selects target instances by label. `patch` is a Strategic Merge Patch that modifies the **sandbox template**, not the SandboxSet itself; `stateFilter` by default applies only to instances in the `Running` state. The controller skips SandboxSet-controlled pool members, so only a claimed instance is a valid target |
| How changes take effect and concurrency limits | Both spec changes and image replacement **rebuild the Pod**; processes and memory state are not preserved, so run them during off-peak hours and write any data that must be kept to the mounted volume beforehand. Claude Code in this article is installed on the volume, so it remains available after the Pod is rebuilt, but the new image must still satisfy Node ≥ 22. The validating webhook allows only one non-terminal `SandboxUpdateOps` per namespace. It rejects a new ops while any other ops in that namespace is not `Completed` or `Failed`. A just-created ops counts too: its phase is still empty. The rejection reads `there is an active SandboxUpdateOps in the same namespace: <name>`. The controller adds a second gate: it skips reconciling an ops while another one is `Updating`. Terminal ops do not block new ones, but clean them up promptly to avoid accumulation |

After submitting, check the ops status first, then read back the Pod spec:

```bash
kubectl get sandboxupdateops claude-code-res-update -n default \
  -o jsonpath='{.status.phase} {.status.replicas} {.status.updatedReplicas} {.status.failedReplicas}{"\n"}'
kubectl get pod claude-code-sbs-xxxxx -n default \
  -o jsonpath='{.spec.containers[?(@.name=="sandbox")].resources.requests.cpu}{"\n"}'
```

Expected output is `Completed 1 1 0` and `1`. The three counters are replicas/updatedReplicas/failedReplicas for the instances this ops selected. **Read back the Pod spec as well as the ops status to confirm the new value.** All-zero counters (`Completed 0 0 0`) mean the ops selected nothing to update. Common cases are: the target is still a SandboxSet-controlled pool member, which this controller excludes by design; or the sandbox template already matches the patch. Claim the instance first (see [3.2](#32-claiming-an-instance-and-installing-claude-code)) and make sure its phase is included in `stateFilter`. Image replacement is a variant of the same mechanism and also writes `patch.spec.containers[]`. **This modifies a field of an existing object**: just replace `patch` with the image:

```yaml
  patch:
    spec:
      containers:
        - name: sandbox
          image: node:<target-version>-slim
```

Before submitting for real, merge the `patch` fragment above into a complete manifest (give `metadata.name` a different value, for example `claude-code-image-update`) and run server-side validation first: `kubectl apply --dry-run=server -f <your-manifest-file>`; expected output is `sandboxupdateops.agents.kruise.io/<your-manifest-name> created (server dry run)`. For more details see [Upgrade Sandboxes](https://openkruise.io/kruiseagents/user-manuals/sandbox-update).

---

## 5. Best Practices

1. **Pin versions**: install `@anthropic-ai/claude-code@2.1.330` and set `DISABLE_AUTOUPDATER=1`; pin the SDKs to `e2b==2.50.0` and `e2b-code-interpreter==2.9.2` to guarantee reproducibility.
2. **Image selection**: use an image such as `node:22-slim` that satisfies Node ≥ 22 and includes `/bin/bash` plus `cp`/`mv`/`mkdir`. The container only needs `command: ["sleep","infinity"]` as a placeholder — **do not configure HTTP probes**. For production, pre-install Claude Code into the image to skip runtime installation and remove the dependency on npm registry reachability; do not place the pre-installed path under a volume mount point. Image content is restored anyway after the Pod is rebuilt — what needs to be placed on the volume is the sessions, configuration, and working directory.
3. **Persistence locations**: declare `pauseStrategy: {type: Stop}` explicitly, and put the CLI installation directory, HOME and the configuration directory, and the working directory all on the mounted volume. The root filesystem and processes do not survive a pause. Set `securityContext.fsGroup` on the Pod to the GID of the run-as identity (1000 in this article); without it, `mount` and `df` look normal but non-root writes fail with `Permission denied`.
4. **Container env does not reach `commands.run`**: pass non-secret configuration through `envs` on every call, including switches such as `DISABLE_AUTOUPDATER`. Passing PATH via `envs=` is ignored — **PATH must be `export`ed inside the command**, or use absolute paths. To judge installation success, verify that `/opt/data/npm/bin/claude` exists and that the absolute-path invocation prints a version number; do not use the exit code of `npm install ... | tail -2`, which comes from `tail` and masks failures.
5. **Credential boundary**: the real model API Key **never enters the sandbox**; use egress proxy credential injection and keep only a placeholder inside the sandbox. Create-time `envs` are recorded in instance annotations, so do not put real credentials there either. Create the Secret in the namespace where the egress proxy runs, point `credentialRef.secret.namespace` at it explicitly, and keep the data key fixed to `apiKey`; the wrong namespace yields a 403.
6. **Request headers and endpoints must align**: `ANTHROPIC_AUTH_TOKEN` sends `Authorization: Bearer`, `ANTHROPIC_API_KEY` sends `x-api-key`, and `targetHeaders.names` in the SecurityProfile must match accordingly. `ANTHROPIC_BASE_URL` is the endpoint root. The CLI appends `/v1/messages`, so do not add `/v1` to the base URL.
7. **The egress policy is not optional**: `traffic-proxy` in `runtimes` must be declared in the pool template, and it cannot be injected after claiming if omitted. Once declared, a `TrafficPolicy` is required, otherwise all egress is rejected; explicitly allow `kube-dns`. Being selected by an allowlist implies a default reject, so no catch-all deny is needed. The object has no status written to it — after a change, allow about 30 seconds for propagation and then verify with a real HTTP request; `socket.connect()` always succeeds under a transparent proxy and has no discriminating power.
8. **Use `--bg` for long tasks**: put the prompt after `--`; `--bg` and `-p` are mutually exclusive. Check status with `claude agents --json` and fetch output with `claude logs`, stripping ANSI control characters from the latter. Once `CLAUDE_CONFIG_DIR` is set, the acceptance flags are written to `$CLAUDE_CONFIG_DIR/settings.json` and `$CLAUDE_CONFIG_DIR/.claude.json`, not under `$HOME`.
9. **Add a human gate for dangerous actions**: approve each call with the Agent SDK's `canUseTool`, set `permissionMode` to `default`, give the callback its own timeout and return `deny` by default, and use `extraArgs` to narrow the tool surface. This gate is a checkpoint for a cooperative agent, not a boundary against untrusted code in the sandbox; see [4.2](#42-human-approval-gate).
10. **Judge by fields and real artifacts**: conversation success means `is_error` is false and `usage.output_tokens` is greater than 0; verify tool calls with file content read back independently from outside the sandbox, and keep the `cd` directory in the command consistent with the read-back path. For multi-step tasks, reuse the session with `--resume`; session records are on the volume, so this works across pauses too.
11. **Auto-pause requires an explicit pause**: `on_timeout` defaults to `kill`. The post-resume countdown has a 5-minute floor, the client needs retries, and observe pausing with kubectl rather than SDK liveness polling.
12. **Confirm upgrades by reading back the Pod**: the counters of `SandboxUpdateOps` report only the instances the ops selected. All-zero counters mean nothing was selected — a pool member that was never claimed, or a template that already matches the patch. Read back the Pod spec to confirm the new value. Only one non-terminal ops may exist per namespace: the webhook rejects a second one until the first reaches `Completed` or `Failed`.
13. **Capacity and release**: set the pre-warmed pool `replicas` according to your concurrency and call `kill()` promptly when done; set a retention duration for paused instances to avoid long-term storage occupancy, and scale the pool to 0 after verification.

---

## 6. References

The external documents referenced in this article are summarized below.

| Topic | Link | Referenced section |
|---|---|---|
| Upstream project | [Claude Code](https://github.com/anthropics/claude-code) | 0 |
| Product overview | [OpenKruise Agents Core Concept](https://openkruise.io/kruiseagents/core-concept) | 0 |
| Installation | [Installation](https://openkruise.io/kruiseagents/installation) | 1.1 |
| Credential management | [API Keys and Teams](https://openkruise.io/kruiseagents/user-manuals/api-keys-and-teams) | 1.1 |
| Domain and certificates | [Accessing sandbox-manager via E2B Protocol with Self-Signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert), [Managing sandbox-manager Self-Signed Certificates with cert-manager](https://openkruise.io/kruiseagents/best-practices/cert-manager) | 1.2 |
| Network isolation | [Traffic Access Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control) | 1.4 |
| Dedicated disk | [Volume Claim Templates](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template) | 2.1 |
| Claude Code environment variables | [Environment variables](https://code.claude.com/docs/en/env-vars) | 3.3 |
| Credential injection | [Credential Injection](https://openkruise.io/kruiseagents/user-manuals/security/credential-injection) | 3.4 |
| Claude Code CLI reference | [CLI reference](https://code.claude.com/docs/en/cli-reference) | 4.1 |
| Claude Agent SDK | [Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview) | 4.2 |
| Pause and resume | [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume) | 4.3 |
| Automatic pause and resume | [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume) | 4.4 |
| Upgrade and image replacement | [Upgrade Sandboxes](https://openkruise.io/kruiseagents/user-manuals/sandbox-update) | 4.5 |

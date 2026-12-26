# Running DeepSeek Harness Tool Execution in a Sandbox

This example demonstrates how to use [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) to connect the command and file execution backends of [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) (referred to as dsh below) to a sandbox: dsh itself runs on the host, tool calls actually land in the sandbox for execution, and agent-generated code only reaches the workspace inside the sandbox.

## 0. Basic Concepts

### What dsh Is

dsh is a command-line coding agent open-sourced by DeepSeek, written in Node.js, requiring Node ≥ 24.9. Its architectural philosophy is "everything is a plugin": every capability is a pluggable **seam**, declared as a service on the context, for example `ctx.subprocess` (subprocess) and `ctx.fs` (filesystem). A package that implements a seam is loaded as a plugin and registered as a service.

dsh organizes plugins through `profile`: a profile is an ordered set of plugin bundles, overlaid with the user patch layer to compose the final configuration. The `headless` profile is for "answer one task and exit": the answer goes to stdout and diagnostics go to stderr, which suits unattended orchestration.

### Execution Model and Tool Placement

This article keeps dsh itself on the host and only swaps the command and file execution backends to the sandbox.

| Component | Placement | Description |
|---|---|---|
| dsh itself, profile, session history | **Host** | Agent-generated code cannot touch these |
| Model API key, model calls | **Host** | Model requests are sent directly from the host; no model credentials inside the sandbox |
| `bash` / file read-write / edit tools | **Sandbox** | Commands and file operations actually land in the sandbox for execution |

**The filesystem and subprocess share one execution world and must be replaced together.** Replacing only the subprocess backend while the filesystem still points locally creates a split where "commands are in the sandbox, files are on the host", which shows up as a task hanging forever rather than erroring. The plugin in this article implements both `ctx.subprocess` and `ctx.fs` and shares the same sandbox instance.

dsh's execution layer is a swappable seam explicitly named in the official documentation; pointing the providers at a remote sandbox is the existing design intent:

> Filesystem and subprocess providers share one execution world, so pointing them at a remote sandbox moves Bash, PTY, and LSP with them, with no provider forks.

### Data Persistence

Sandbox pausing uses the `Stop` strategy: it releases compute and rebuilds the Pod, **preserving only data on mounted volumes**. Files on the root filesystem, running processes, and memory state are not preserved across pause.

Therefore the workspace must live on the dedicated disk created by `volumeClaimTemplates`. This article sets the sandbox workspace to `/opt/data/work`, which sits under the dedicated disk mount point `/opt/data`, so session artifacts are preserved across pause.

---

## 1. Prerequisites

### 1.1 Installing Node and dsh

dsh itself runs on the host and requires Node ≥ 24.9 and pnpm. Taking Linux x64 as an example, download the official prebuilt package and extract it into a dedicated directory:

```bash
# Download a Node version that satisfies engines (v26.15.0 in this example)
curl -sfL https://nodejs.org/dist/v26.15.0/node-v26.15.0-linux-x64.tar.xz -o node.tar.xz
mkdir -p ~/dsh-runtime/node && tar -xJf node.tar.xz -C ~/dsh-runtime/node --strip-components=1
export PATH=~/dsh-runtime/node/bin:$PATH
node -v   # Expected v26.15.0
npm install -g pnpm@9
```

Install dsh itself pinned to an exact version:

```bash
npm install -g @deepseek-ai/dsh@0.2.2-rc.5
dsh --version   # Expected 0.2.2-rc.5
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| Node version | ≥ 24.9 (required by dsh `engines`); this example uses v26.15.0 |
| Installation method | Extract the official prebuilt tarball into a dedicated directory to avoid package-manager build time |
| dsh version | Pin an exact version. dsh's `latest` is an rc release, and breaking changes are explicitly promised upstream; do not drift with `latest` in production |

The shebang of npm/npx is `#!/usr/bin/env node`, so make sure the target Node is first in PATH when invoking them, otherwise the wrong version is used.

### 1.2 Connecting to OpenKruise Agents

You need a Kubernetes cluster with OpenKruise Agents installed, providing the CRDs of the `agents.kruise.io` group (SandboxSet, Sandbox, etc.) and an E2B-compatible sandbox-manager endpoint. For installation, see [Installation](https://openkruise.io/kruiseagents/installation).

sandbox-manager exposes the E2B-compatible API through a domain name. Configure on the host:

```bash
export E2B_DOMAIN=<your-sandbox-domain>
export E2B_API_KEY=<your-e2b-api-key>
# If the endpoint uses a self-signed certificate, point to a bundle merged with the system CA
export NODE_EXTRA_CA_CERTS=/path/to/ca-combined.pem
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `E2B_DOMAIN` | The wildcard domain root of sandbox-manager, without the `*` |
| `E2B_API_KEY` | Read from the runtime configuration Secret of sandbox-manager on the cluster side |
| `NODE_EXTRA_CA_CERTS` | The Node-specific CA entry point. **Node does not read `SSL_CERT_FILE`** |

The CA bundle must be a merged file of "sandbox CA + system root certificates". Pointing only at the sandbox's self-signed CA breaks public HTTPS, causing model calls and plugin installation to fail. For self-signed certificate configuration, see [Using Self-signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert).

### 1.3 Configuring Dynamic Storage

The workspace needs persistent storage. First create a StorageClass:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: dsh-disk-sc
provisioner: <csi-provisioner>
parameters:
  type: <disk-type>
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
allowVolumeExpansion: true
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `provisioner` | The cloud disk CSI provisioner name of the platform you use |
| `parameters` | Cloud disk type parameters; fill in according to your platform's documentation |
| `volumeBindingMode: WaitForFirstConsumer` | Delayed binding: schedule the Pod first, then create the cloud disk based on the availability zone |
| `reclaimPolicy` | `Delete` means the cloud disk is reclaimed together when the sandbox is deleted; change to `Retain` to keep the data |

---

## 2. Deploying the Execution Environment Pre-warmed Pool

### 2.1 Deploying via SandboxSet

Create a SandboxSet to deploy the execution environment pre-warmed pool. dsh itself is not installed inside the sandbox; only an execution environment with a shell and coreutils is needed:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: dsh-sbs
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
        storageClassName: dsh-disk-sc
        resources:
          requests:
            storage: 20Gi
  template:
    metadata:
      labels:
        app: dsh
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      dnsPolicy: ClusterFirst
      hostname: sandbox
      terminationGracePeriodSeconds: 1
      securityContext:
        fsGroup: 1000
      containers:
        - name: sandbox
          image: e2bdev/code-interpreter:latest
          imagePullPolicy: IfNotPresent
          command: ["sh", "-c", "mkdir -p /opt/data/work && chmod 2775 /opt/data/work && exec sleep infinity"]
          securityContext:
            readOnlyRootFilesystem: false
          volumeMounts:
            - name: pvcdata
              mountPath: /opt/data
          resources:
            requests:
              cpu: 500m
              memory: 1Gi
            limits:
              cpu: 500m
              memory: 1Gi
          env:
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
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `runtimes: agent-runtime` | Injects envd; E2B's `commands.run` and `files` interfaces depend on it, and without it none of them work |
| `runtimes: traffic-proxy` | Injects the egress proxy, working with the TrafficPolicy in 2.2 to apply egress control to the sandbox |
| `pauseStrategy.type: Stop` | Explicitly declares the pause strategy. On pause it releases compute and rebuilds the Pod, preserving only mounted volume data |
| `volumeClaimTemplates` | Automatically creates a dedicated disk for each sandbox; the PVC is named `pvcdata-<sandbox-name>` and is cascade-reclaimed when the sandbox is deleted |
| `securityContext.fsGroup: 1000` | The value equals the uid the image runs as. Required for mounting volumes under a non-root identity, otherwise the mount looks normal but writes are denied |
| `command` | Creates the workspace directory and sets it to `2775`. **The container command runs as root**; a subdirectory created by `mkdir` has no group-write bit by default, while `fsGroup` only guarantees the mount point itself is writable. Without `2775`, the `bash` tool running as uid 1000 gets `Permission denied` when writing to the workspace |
| `hostname: sandbox` | The hostname inside the sandbox, used to confirm commands really land in the sandbox |
| `KUBERNETES_*` set to empty | Blocks the default API Server service discovery inside the sandbox |

The image must contain `/bin/bash` and coreutils such as `cp`/`mv`/`mkdir`/`stat`/`find`.

Using `latest` for the image makes it easy to follow upstream updates. In production, pin to a specific version tag to avoid the image version changing when instances are rebuilt. If the cluster pulls public images slowly, mirror the image into a registry the cluster can reach.

### 2.2 Configuring Egress Access

Once `runtimes: traffic-proxy` is declared, sandbox egress is determined by the TrafficPolicy. TrafficPolicy is an **allowlist model**: selected sandboxes deny all egress by default, and DNS and the required destinations must be explicitly allowed.

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: TrafficPolicy
metadata:
  name: dsh-egress
  namespace: default
spec:
  priority: 1000
  selector:
    matchLabels:
      app: dsh
  egress:
    rules:
      - action: reject
        to:
          - cidr: 100.100.100.200/32
      - action: allow
        to:
          - service:
              name: kube-dns
              namespace: kube-system
      - action: reject
        to:
          - cidr: 10.0.0.0/8
          - cidr: 172.16.0.0/12
          - cidr: 100.64.0.0/10
      - action: allow
        to:
          - cidr: 0.0.0.0/0
  ingress:
    rules:
      - action: allow
        from:
          - service:
              name: sandbox-gateway
              namespace: sandbox-system
          - service:
              name: sandbox-manager
              namespace: sandbox-system
          - service:
              name: sandbox-controller-manager-webhook-service
              namespace: sandbox-system
      - action: reject
        from:
          - cidr: 0.0.0.0/0
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `selector.matchLabels` | Selects the sandboxes labeled `app: dsh` by the pool template |
| Allow `kube-dns` | **DNS must be explicitly allowed**, otherwise domain resolution fails |
| Reject `100.100.100.200/32` | Blocks the instance metadata endpoint |
| Reject private CIDRs | Blocks sandbox access to the cluster's internal network; adjust to your actual CIDRs |
| Trailing `allow 0.0.0.0/0` | Allows the public internet. To tighten to specific destinations, replace this rule with concrete `cidr` or `service` entries |
| `ingress` allows three services | The gateway, manager, and controller webhook need to access the sandbox; all other inbound traffic is rejected |

Rules are matched in written order, so the private-network rejects must come before the public-internet allow.

### 2.3 Verifying Deployment

```bash
kubectl apply -f storageclass.yaml
kubectl apply -f trafficpolicy.yaml
kubectl apply -f sandboxset.yaml

# Check pre-warmed pool status
kubectl get sbs dsh-sbs

# Expected output
NAME      REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
dsh-sbs   1          1           1                 1                            xxxxxxxx         40s

# List available sandboxes (both conditions combined into a single -l)
kubectl get sbx -l agents.kruise.io/sandbox-pool=dsh-sbs,agents.kruise.io/sandbox-claimed=false

# Expected output
NAME            STATUS    AGE   CLAIMED   SHUTDOWN_TIME   PAUSE_TIME   RECYCLEDCOUNT   MESSAGE
dsh-sbs-xxxxx   Running   40s   false
```

Confirm the workspace is ready and writable by the exec identity:

```bash
kubectl exec dsh-sbs-xxxxx -c sandbox -- sh -c \
  'stat -c "%n %U:%G %a" /opt/data/work; su -s /bin/sh user -c "id; touch /opt/data/work/_t && echo WRITE_OK"'

# Expected output
# /opt/data/work root:user 2775
# uid=1000(user) gid=1000(user) groups=1000(user)
# WRITE_OK
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `stat` prints `2775` | The workspace directory has the group-write bit. If it is `2755`, the non-root exec identity cannot write into it |
| `su -s /bin/sh user -c` | **Writes must be verified as the exec identity**. `kubectl exec` defaults to root, and root writes always succeed, which masks permission problems |
| `user` | The exec username inside the image; replace it according to your actual image |

Tool calls run as that user through the E2B interface, which differs from the default root identity of `kubectl exec`; only verifying as the exec identity matches the real tool path.

---

## 3. Installing the Execution Backend Plugin

### 3.1 Remote Installation

The plugins are installed remotely from the `examples/dsh/plugin/` subdirectory of the OpenKruise Agents repository. `dsh plugin` passes arguments through to pnpm verbatim; the profile is the pnpm workspace root, so `add` must carry `-w`:

```bash
# Base dependencies and the headless bundle
dsh plugin --profile neutral add -w \
  '@deepseek-ai/cordis@~4.1.0' \
  '@deepseek-ai/dsh-subprocess@0.2.2-rc.5' \
  '@deepseek-ai/dsh-fs@0.2.2-rc.5' \
  '@deepseek-ai/dsh-fs-patch@0.2.2-rc.5' \
  '@deepseek-ai/dsh-bash-local@0.2.2-rc.5' \
  '@deepseek-ai/dsh-headless@0.2.2-rc.5' \
  'e2b@2.50.0'

# OKA execution backends (remote source)
dsh plugin --profile neutral add -w \
  'github:openkruise/agents#path:examples/dsh/plugin/subprocess-oka' \
  'github:openkruise/agents#path:examples/dsh/plugin/fs-oka'
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `--profile neutral` | The profile name; initialized automatically on first use |
| `-w` | The profile is the pnpm workspace root; omitting it reports `ERR_PNPM_ADDING_TO_ROOT` |
| `github:<org>/<repo>#path:<subdir>` | pnpm's GitHub monorepo subpath dependency, on the default branch |
| `e2b@2.50.0` | Pins the SDK version. From 2.51.0, create/connect switch to the v2 API, which is incompatible with the interfaces used in this article |

After installation, `dsh.profile.bundles` in `package.json` should contain `@deepseek-ai/dsh-base` and `@deepseek-ai/dsh-headless`.

### 3.2 Configuring the Profile

Edit `cordis.patch.yml` in the profile directory (not `cordis.yml`, which is an empty entry point; the configuration tree is composed by the patch layer):

```yaml
- id: subprocess
  disabled: true
- id: bash-sandbox
  disabled: true
- id: fs-sandbox
  disabled: true
- id: permission
  disabled: true
- insert:
    - id: subprocess-oka
      name: "@deepseek-ai/dsh-subprocess-oka"
      config:
        template: dsh-sbs
    - id: fs-oka
      name: "@deepseek-ai/dsh-fs-oka"
      config:
        workspaceRoot: /opt/data/work
    - id: bash-local
      name: "@deepseek-ai/dsh-bash-local"
- id: llm-pi-ai
  config:
    providers:
      oka:
        displayName: OKA proxy
        apiKeyEnv: DEEPSEEK_API_KEY
        api: openai-completions
        baseURL: https://<your-openai-compatible-endpoint>/v1
        models:
          - id: auto
- id: agent-default-model
  config:
    provider: oka
    model: auto
- id: working-directory
  config:
    defaultDirectory: /opt/data/work
- id: sandbox-policy
  config:
    workspaceRoot: /opt/data/work
```

**Key Configuration Parameters:**

| Configuration | Description |
|---|---|
| Disable `subprocess` / `fs-sandbox` / `bash-sandbox` | Turns off the local implementations and dsh's built-in process sandbox to avoid conflicts with the remote backends |
| `subprocess-oka.config.template` | The pre-warmed pool name, matching the SandboxSet in 2.1 |
| `fs-oka.config.workspaceRoot` | The workspace inside the sandbox; it must live on the dedicated disk and be writable by the exec identity |
| `working-directory.defaultDirectory` | The session's default working directory, matching `workspaceRoot` |
| `api: openai-completions` | A custom route must explicitly name the wire protocol; the field is `api`, not `protocol` |
| `agent-default-model.provider` | Must be changed to the custom route name, otherwise the native DeepSeek path is still used |
| `apiKeyEnv` | References the key by environment variable name; no value is written in the configuration |

The model key stays on the host; no model credentials are placed inside the sandbox:

```bash
export DEEPSEEK_API_KEY=<your-model-api-key>
export DEEPSEEK_BASE_URL=https://<your-openai-compatible-endpoint>/v1
```

The patch layer disables the built-in `permission` plugin, and `--approval-policy never` turns off approval interaction, so tool calls need no per-call confirmation. This is acceptable because commands and file operations all execute inside the sandbox, which provides the isolation boundary.

### 3.3 Verifying the Configuration Takes Effect

```bash
dsh --profile neutral --dump-config
```

Confirm three places in the output:

```yaml
- id: subprocess-oka
  name: '@deepseek-ai/dsh-subprocess-oka'
  config:
    template: dsh-sbs
- id: fs-oka
  name: '@deepseek-ai/dsh-fs-oka'
  config:
    workspaceRoot: /opt/data/work
```

And that `agent-default-model.config.provider` is `oka`. Configuring only the route without changing `agent-default-model.provider` leaves the agent on the native DeepSeek Messages protocol, resulting in 404.

---

## 4. Starting a Conversation

### 4.1 One-shot Headless Conversation

Start the task on the host. The working directory is specified by `working-directory.defaultDirectory` and is **resolved inside the sandbox**; no directory of the same name needs to exist on the host:

```bash
dsh --profile neutral --json --approval-policy never \
  'Use bash to run "echo DSH-OK && hostname && id", then write a file proof.txt with content HELLO-OKA, read it back, and report the content.'
```

**Expected output** (JSON stream, one event per line):

```json
{"type":"session","sessionId":"session-xxxx","cwd":"/opt/data/work"}
{"type":"tool_call","tool":"bash","input":{"command":"echo DSH-OK && hostname && id"}}
{"type":"tool_result","status":"completed","result":"DSH-OK\nsandbox\nuid=1000(user) gid=1000(user) groups=1000(user),0(root)\n"}
{"type":"tool_call","tool":"write","input":{"file_path":"proof.txt","content":"HELLO-OKA"}}
{"type":"status","phase":"turn_end","turn":1,"reason":{"kind":"completed"}}
```

`hostname` being `sandbox` and `uid=1000(user)` indicate the command really landed inside the sandbox. stderr prints the plugin's diagnostics for creating the sandbox:

```
[oka] creating sandbox template=dsh-sbs domain=<your-sandbox-domain>
[oka] sandbox ready <sandbox-id>
```

When the session ends, the plugin releases the sandbox automatically, leaving no instance that keeps incurring charges.

### 4.2 Verifying Tool Placement

Do not just trust the "created" claim in the model's reply. Use the real artifacts inside the sandbox as a counter-proof:

```bash
# There should be no artifact on the host (this path usually does not exist on the host at all)
cat /opt/data/work/proof.txt
# Expected: cat: /opt/data/work/proof.txt: No such file or directory
```

To still be able to enter the sandbox and check after the session ends, temporarily add `keepSandbox: true` to `subprocess-oka.config`, then connect to the same sandbox with the E2B SDK and read:

```python
from e2b import Sandbox

sbx = Sandbox.connect("<sandbox-id>")
print(sbx.commands.run("cat /opt/data/work/proof.txt").stdout)
# Expected: HELLO-OKA
print(sbx.commands.run("df /opt/data/work | tail -1").stdout)
# Expected: a block device starting with /dev/vd mounted at /opt/data, showing the artifact is on the dedicated disk
sbx.kill()
```

Remember to `kill()` after checking; with `keepSandbox` the sandbox is not reclaimed automatically.

---

## 5. Advanced Usage

### 5.1 Pausing and Resuming

When the sandbox is idle you can pause it to release compute, and resume it when needed. Pausing uses the `Stop` strategy: **it releases compute and rebuilds the Pod, preserving only data on mounted volumes**.

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="dsh-sbs",
    metadata={"e2b.agents.kruise.io/never-timeout": "true"},
)
sbx.commands.run("echo KEEP-OK > /opt/data/work/keep.txt")

sbx.pause()

# Resume: reconnect to the same sandbox
sbx = Sandbox.connect(sbx.sandbox_id)
print(sbx.commands.run("cat /opt/data/work/keep.txt").stdout)
# Expected: KEEP-OK

sbx.kill()
```

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| `e2b.agents.kruise.io/never-timeout: "true"` | Turns off the default reclaim countdown so long-lived sandboxes are not deleted automatically |
| `pause()` | Pauses; takes about **9 seconds** |
| `connect()` | Resumes. A pool with dedicated disks must re-attach the cloud disk, taking **11–21 seconds** |
| Preserved across pause | **Files on mounted volumes are preserved**; the session and sandbox identity continue |
| Not preserved across pause | Files on the root filesystem, running processes, and memory state. The Pod is rebuilt on resume, so temporary files outside the workspace must be regenerated |

**Sending a command immediately after entering pause is rejected quickly**, returning `503 sandbox_wake_failed` — the underlying layer is still finishing up. The client must retry with backoff (about 10 seconds between attempts); do not treat the first 503 as a resume failure:

```python
import time

for attempt in range(20):
    try:
        sbx = Sandbox.connect(sandbox_id)
        break
    except Exception:
        time.sleep(10)
```

To reuse the same sandbox in a dsh session, specify `sandboxId` in `subprocess-oka.config`; the plugin will `connect` instead of creating a new one:

```yaml
- id: subprocess-oka
  name: "@deepseek-ai/dsh-subprocess-oka"
  config:
    sandboxId: <sandbox-id>
```

### 5.2 Auto-pause and Wake-on-traffic

If you do not want to manage pausing manually, you can let the sandbox pause automatically by TTL and resume automatically when traffic arrives. Pass `lifecycle` at creation:

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="dsh-sbs",
    timeout=60,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `timeout` | Idle countdown in seconds; pauses automatically on expiry. With 60 seconds set, it enters pause after about 60 seconds |
| `lifecycle.on_timeout: "pause"` | The expiry action is pause rather than delete |
| `lifecycle.auto_resume: True` | Allows wake-on-traffic |

Resuming is done by the gateway: **just send a command directly to the paused sandbox**; no prior `connect` is needed, and no listening port inside the sandbox is required. The gateway must enable `enable-wake-on-traffic`.

```python
# The sandbox is paused; sending a command directly triggers a resume
print(sbx.commands.run("echo awake").stdout)
# Expected: awake
```

**After a resume the countdown has a 5-minute floor**: resuming resets the countdown to "resume time + 300 seconds", so the sandbox will not pause again shortly after resuming.

The first resume may likewise hit the `503 sandbox_wake_failed` from 5.1; retry with backoff in the same way.

### 5.3 Probe-driven Auto-pause

TTL pauses on a fixed countdown, unrelated to real activity. To make the sandbox pause based on "whether it is really idle", switch to probe-driven pausing.

**Prerequisite**: OpenKruise is installed in the cluster, and the sandbox controller has the `KruiseIntegration` feature gate enabled (off by default). Probes on ordinary nodes are executed through PodProbeMarker and kruise-daemon; without these two, the probe condition stays Unknown and the pause decision never triggers.

Add the probe and auto-pause policy to the SandboxSet (merge into the manifest from 2.1, then apply):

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
          - |
            busy=0
            for p in /proc/[0-9]*; do
              if tr '\0' ' ' < "$p/cmdline" 2>/dev/null | grep -q 'dsh-heartbea[t]'; then busy=1; break; fi
            done
            if [ "$busy" = 1 ]; then echo active;
            elif find /opt/data/work -maxdepth 1 -name '.dsh-heartbea[t]' -newermt '30 seconds ago' 2>/dev/null | grep -q .; then echo active;
            else echo inactive; fi
  autoPausePolicy:
    pause:
      whenProbedIdleState:
        probe: idle
        messageRegex: ^inactive$
        thresholdDuration: 30s
```

Enable the heartbeat file on the plugin side:

```yaml
- id: subprocess-oka
  name: "@deepseek-ai/dsh-subprocess-oka"
  config:
    template: dsh-sbs
    heartbeatFile: /opt/data/work/.dsh-heartbeat
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `heartbeatFile` | The plugin touches this file before and after every command. While a command runs, the wrapper process's command line contains this path, and the probe uses it to judge busy |
| Scanning `/proc/*/cmdline` | Judging busy does not depend on `pgrep`/`ps`; base images often do not ship procps |
| `dsh-heartbea[t]` character-class break | The probe's own command line also contains this pattern; writing it as a character class avoids self-matching that would make it always active |
| `find -newermt '30 seconds ago'` | A grace window right after a command finishes, as a fallback busy signal |
| `thresholdDuration: 30s` | Pauses only after inactive persists continuously for this duration |
| `messageRegex: ^inactive$` | Matches the probe's stdout; a hit counts as idle |

The heartbeat file lives on the workspace volume, so it is still there after resume. Once `heartbeatFile` is enabled, the plugin automatically attaches the wake-on-traffic rule, and the next command after a pause resumes the sandbox.

Verify the probe is accepted:

```bash
kubectl get sbx <sandbox-name> -o jsonpath='{.status.conditions[?(@.type=="ProbeValid")].status}'
# Expected output
# True
```

Start a long task (for example, have bash run `sleep 90`); the task should run to completion without being paused midway. After the task ends and both the grace window and the threshold have passed, the sandbox enters pause automatically:

```bash
kubectl get sbx <sandbox-name> -o jsonpath='{.status.phase}{"\n"}{.status.conditions[?(@.type=="agents.kruise.io/idle")].message}'
# Expected output
# Paused
# inactive
```

After that, sending a command directly triggers wake-on-traffic; no prior `connect` is needed.

**The busy signal must cover long commands**: looking only at the heartbeat file's mtime misjudges idle while a command is running (the file is stale during the command), interrupting long commands midway. The version above uses "the wrapper process is alive" as the primary signal and mtime as the fallback; neither can be omitted.

### 5.4 Concurrent Session Isolation

Each dsh session claims its own sandbox, and sessions are invisible to one another. Start two sessions in parallel to verify:

```bash
dsh --profile neutral --json --approval-policy never \
  'Use bash to run "echo ISO-A > /opt/data/work/marker.txt && cat /opt/data/work/marker.txt".' &

dsh --profile neutral --json --approval-policy never \
  'Use bash to run "echo ISO-B > /opt/data/work/marker.txt && cat /opt/data/work/marker.txt".' &

wait
```

The stderr of the two sessions will print **different** `sandbox ready <sandbox-id>`. Connect to the two sandboxes separately and check:

```python
from e2b import Sandbox

for sid in ("<sandbox-id-A>", "<sandbox-id-B>"):
    sbx = Sandbox.connect(sid)
    print(sbx.commands.run("cat /opt/data/work/marker.txt").stdout)
    sbx.kill()
```

**Expected output**: one sandbox has only `ISO-A`, the other has only `ISO-B`, and neither contains the other's marker in either direction; there is no `marker.txt` on the host.

| Item | Description |
|---|---|
| One session, one sandbox | The plugin claims a sandbox when each session first executes a tool, and reuses the same one within the session |
| Concurrent claim deduplication | Concurrent tool calls within the same session share a single claim and will not drain the pre-warmed pool |
| Reclaim on exit | The plugin releases the sandbox automatically when the session ends |
| Pre-warmed pool capacity | `replicas` must cover the number of concurrent sessions, otherwise some sessions fall onto the slow create-on-demand path |

### 5.5 Read-only Root Filesystem Hardening

Setting the sandbox root filesystem to read-only, leaving only the workspace volume and `/tmp` writable, limits agent-generated code from modifying the execution environment itself. Modify the following fields of the existing SandboxSet (not a separate resource; merge into the manifest from 2.1, then apply):

```yaml
spec:
  template:
    spec:
      containers:
        - name: sandbox
          securityContext:
            readOnlyRootFilesystem: true
          volumeMounts:
            - name: pvcdata
              mountPath: /opt/data
            - name: tmp
              mountPath: /tmp
      volumes:
        - name: tmp
          emptyDir: {}
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `readOnlyRootFilesystem: true` | The root filesystem is read-only; writing to `/` and `/usr/bin` returns `Read-only file system` |
| `tmp` emptyDir mounted at `/tmp` | envd and most tools depend on `/tmp` being writable, so it must get its own volume |
| `pvcdata` mounted at `/opt/data` | The workspace is still on the dedicated disk and is preserved across pause |

Verification:

```bash
kubectl exec <sandbox-name> -c sandbox -- sh -c \
  'echo T > /tmp/_t && echo TMP_OK; su -s /bin/sh user -c "echo W > /opt/data/work/_t && echo WS_OK"; touch /_x 2>&1 | head -1'

# Expected output
# TMP_OK
# WS_OK
# touch: cannot touch '/_x': Read-only file system
```

After hardening, the `bash` tool reads and writes normally inside the workspace, and the `files` interface writes to `/tmp` normally too. Scenarios that need to install dependencies at runtime are not suited to a read-only root filesystem — point the install prefix at the workspace volume.

---

## 6. Best Practices

1. **Put the workspace on a dedicated disk**: `Stop` pausing preserves only mounted volume data. Session artifacts, caches, and everything that must survive a pause belong under `/opt/data`; content on the root filesystem is not preserved after resume.
2. **Workspace directory permissions**: `fsGroup` only guarantees the mount point is writable. When the container command creates a subdirectory as root, you must explicitly `chmod 2775`, otherwise the `bash` tool running as a non-root identity cannot write into it.
3. **Replace the two providers as a pair**: `ctx.subprocess` and `ctx.fs` must point at the same sandbox instance; replacing only one makes the task hang.
4. **Keep credentials on the host**: the model key goes only into host environment variables; no model credentials are placed inside the sandbox.
5. **Tighten the egress allowlist**: in production, replace the trailing `allow 0.0.0.0/0` with the destinations actually needed, and keep the metadata endpoint and private-network reject rules.
6. **Pin versions**: pin exact versions for dsh itself, the seam definition packages, and the `e2b` SDK to avoid rc drift and v2 API incompatibility.
7. **Pre-warmed pool capacity**: `replicas` must at least cover the number of concurrent claims. When the pool has an idle member, a claim takes hundreds of milliseconds; when the pool is empty a sandbox must be created on demand, and the time rises to the minutes scale.
8. **Reclaim promptly**: after verification, scale the pool to 0 and explicitly delete paused sandboxes to avoid ongoing charges.

---

## 7. References

The external documents referenced in this article are summarized below.

| Topic | Link | Referenced sections |
|---|---|---|
| Upstream project | [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) | Introduction, 0 |
| Execution backend design | [dsh architecture documentation](https://github.com/deepseek-ai/deepseek-harness/blob/master/docs/architecture.md) | 0 |
| Product overview | [OpenKruise Agents core concepts](https://openkruise.io/kruiseagents/core-concept) | Introduction, 1.2 |
| Installation | [Installation](https://openkruise.io/kruiseagents/installation) | 1.2 |
| Domain and certificates | [Accessing sandbox-manager over the E2B protocol with a self-signed certificate](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert) | 1.2 |
| Dedicated disks | [Storage management](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template) | 1.3, 2.1 |
| Network isolation | [Traffic access control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control) | 2.2, 6 |
| Execution backend plugins | [plugin subdirectory](./plugin/) | 3.1 |
| Pausing and resuming | [Pausing and resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume) | 5.1 |
| Scheduled pause and wake-on-traffic | [Auto-pause and resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume) | 5.2, 5.3 |

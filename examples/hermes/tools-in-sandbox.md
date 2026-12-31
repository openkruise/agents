# Running Hermes Tool Execution in a Sandbox

This example demonstrates how to use [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) to provide an isolated tool execution environment for [Hermes Agent](https://github.com/NousResearch/hermes-agent). Hermes itself runs on a separate host outside the sandbox. Three kinds of tools run inside the sandbox: command execution, file operations, and code execution.

## 0. Basic Concepts

### Hermes Agent

`Hermes Agent` is an open-source AI agent harness from Nous Research. It provides unified model access, tool invocation, code execution, session memory management, and scheduled tasks. It also ships an OpenAI-compatible API service that upper-layer applications can integrate with.

It writes facts that span sessions into long-term memory files. It turns repeatedly used procedures into Skills, and picks them up directly the next time a similar task comes along. These artifacts accumulate over time and are expensive to rebuild.

### Two Deployment Modes

The difference is what runs inside the sandbox:

| Deployment mode | Inside the sandbox | Host |
|---|---|---|
| AgentInSandbox | The whole agent: sessions, memory, Skills, tool execution | Acts as a client |
| ToolsInSandbox (this article) | Tool execution only: commands, files, code | Runs the agent application itself and stores sessions, memory, Skills, and model credentials |

[Running Hermes Agent Sandbox](./agent-in-sandbox.md) covers AgentInSandbox. It fits delivering the agent itself as a service. ToolsInSandbox differs in three ways:

| Difference | AgentInSandbox | ToolsInSandbox |
|---|---|---|
| Pause | The whole agent pauses, so the assistant goes offline | Only the execution environment pauses; the assistant's API stays available |
| Credentials and long-term memory | Inside the sandbox; real model credentials must be injected through an egress proxy | Model and platform API keys stay on the host; long-term memory never enters the sandbox |
| Host requirements | Only a client that can call the API | A full Hermes runtime environment |

The two routes can coexist. The first delivers an agent service to external users. The second gives a local assistant an execution environment that can pause.

### Execution Model and Tool Placement

This article uses the execution backend plugin `openkruise_agent_sandbox`. It claims a sandbox from a pre-warmed pool through the E2B-compatible API and runs commands there.

Hermes uses a spawn-per-call execution model. Each command starts a new `bash -c`. The working directory and environment variables are written to a shell snapshot file inside the sandbox and reloaded before every command. No shell stays resident between commands, so the sandbox can pause between two commands.

| Item | Placement |
|---|---|
| Command execution, file read/write and search, code execution, background tasks | Sandbox |
| Session history, long-term memory, Skills source files, configuration, model credentials | Host |
| MCP stdio servers | Host |
| Working copies of Skills and cache, explicitly registered credential files | Authoritative copy on the host, synced into the sandbox |

Model and sandbox platform API keys never enter the sandbox. Working copies of Skills and cache are synced into the sandbox. Credential files that you or a Skill explicitly registers are also uploaded into the sandbox for Skills to use there. These files are uploaded only; they are never synced back. Do not register credentials that do not need to be in the sandbox.

**The sandbox workspace does not survive a pause.** The pause strategy in this article keeps only mounted volume data. The sandbox root filesystem and the shell snapshot are rebuilt on resume (see [5.1 Pausing and Resuming](#51-pausing-and-resuming)). What carries across a pause is **the session and the sandbox identity**, not workspace files. Put work data you need to keep on a mounted volume; see [5.5 Mounting a Dedicated Disk](#55-mounting-a-dedicated-disk).

This article covers three kinds of tools: command execution, file operations, and code execution. It uses the single-tenant mode, where one Hermes instance serves one user and each session claims its own sandbox. This keeps long-term memory, Skills, session recall, and delegation. Hosted multi-tenant mode turns these capabilities off. Browser and desktop tools need a local process streaming channel, so they are out of scope here.

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) is an open-source Kubernetes Operator for agent sandbox lifecycle management. It manages sandboxes through declarative custom resources and exposes an E2B-compatible API.

This article uses three of its capabilities:

| Capability | Description |
|---|---|
| Pre-warmed pool | Uses `SandboxSet` to create execution environments in advance. A claim takes hundreds of milliseconds, so no session waits for a cold start |
| Pausing and resuming | The plugin pauses idle execution environments on demand to release compute. The sandbox identity carries over unchanged on resume. Supports TTL-based auto-pause and automatic wake-on-traffic |
| Storage extension | Uses `volumeClaimTemplates` to create a dedicated disk for each instance automatically, as a workspace that survives a pause |

The host that runs Hermes only needs a Python environment that can reach the E2B-compatible API. It does not need Kubernetes credentials.

---

## 1. Prerequisites

### 1.1 Cluster and Components

| Prerequisite | Requirement |
|---|---|
| Kubernetes | ≥ 1.28; **≥ 1.29** when you use native sidecar injection for `agent-runtime` |
| Helm | v3.5+ |
| cert-manager and trust-manager | Required when `enableTLS=true` is enabled |
| Namespace | `sandbox-system` must be created manually |

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system

# Install the controller first; it provides the CRDs that the manager depends on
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
| `e2b.domain` | E2B protocol domain. The chart creates an Ingress for `api.<domain>`, `*.<domain>`, and `<domain>` |
| `ingress.className` | The actual Ingress controller class name in your cluster, for example `nginx` |
| Installation order | The controller must come before the manager. The manager chart also deploys Sandbox Gateway |
| Do not use server-side apply | The controller maintains the `template` annotation on the webhook configuration at runtime. Installing with SSA hits a field-ownership conflict. **Do not add `--server-side`** |

The sandboxes in this article mount no shared storage and use no egress credential injection. Model credentials stay on the host, so you do not need to enable the egress traffic control component.

For more details, see [Installation](https://openkruise.io/kruiseagents/installation).

### 1.2 Domain and Certificates

`sandbox-manager` needs a domain to expose the E2B-compatible API. Prepare a domain, then configure a wildcard certificate and DNS resolution for it.

This article uses `<your-domain>` as the example. If you use a private domain, the host must sit in a network that resolves that domain correctly.

If you use self-signed certificates, see [Accessing sandbox-manager via E2B Protocol with Self-Signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert) and [Managing sandbox-manager Self-Signed Certificates with cert-manager](https://openkruise.io/kruiseagents/best-practices/cert-manager).

### 1.3 Host Environment

The host is the machine that runs Hermes itself. It can be a cloud server, a development machine, or your laptop. It must resolve the sandbox-manager domain and reach its HTTPS endpoint.

**Python must be 3.14.** Hermes declares `requires-python` as `>=3.11,<3.15`, but all of its core dependencies carry the `python_version >= '3.14'` environment marker. Installing on 3.11 returns success yet leaves you an empty shell, and `hermes --version` still prints. The test is the N in `Resolved N packages` in the install log: 67 on 3.14, only 5 on 3.11.

```bash
uv python install 3.14
```

**`SSL_CERT_FILE` must point to a combined bundle.** When you use self-signed certificates, merge the system root certificates and the sandbox CA into one file, then point `SSL_CERT_FILE` at it:

```bash
# RHEL / CentOS family
cat /etc/pki/tls/certs/ca-bundle.crt <sandbox-ca>.pem > ~/ca-combined.pem

# Debian / Ubuntu family
cat /etc/ssl/certs/ca-certificates.crt <sandbox-ca>.pem > ~/ca-combined.pem

export SSL_CERT_FILE=~/ca-combined.pem
```

If you point it only at the sandbox CA, Python trusts that one certificate alone, and every public HTTPS request fails with `CERTIFICATE_VERIFY_FAILED`. After merging, check the certificate count and public network access:

```bash
grep -c 'BEGIN CERTIFICATE' ~/ca-combined.pem
python -c "import urllib.request; print(urllib.request.urlopen('https://pypi.org/simple/', timeout=20).status)"
```

The first command should print a number greater than 100. The second should print `200`. If it reports `CERTIFICATE_VERIFY_FAILED`, the bundle has no system root certificates.

### 1.4 Installing Hermes from Source

The `hermes-agent` package on PyPI has no execution backend extension point. The plugin in this article requires a source install.

```bash
git clone https://github.com/NousResearch/hermes-agent.git ~/hermes-agent
cd ~/hermes-agent
uv venv --python 3.14 .venv
uv pip install --python .venv/bin/python -e .
```

The install log should show `Resolved 67 packages`. If the number is much smaller, the interpreter is not 3.14. Go back to [1.3](#13-host-environment).

After installing, put the interpreter on your PATH. Run all later commands in that environment:

```bash
export PATH=~/hermes-agent/.venv/bin:$PATH
export HERMES_HOME=~/.hermes
hermes --version
```

The `Python:` line in the output should read 3.14.x.

### 1.5 Configuring the Model

Hermes reaches the model service through an OpenAI-compatible API. Model credentials stay in the profile files on the host and never enter the sandbox.

First write the key into the profile's `.env` and set its permissions to 600. **Do not put the key on the command line**; command-line arguments show up in the process list:

```bash
mkdir -p "$HERMES_HOME"
touch "$HERMES_HOME/.env" && chmod 600 "$HERMES_HOME/.env"
# Use an editor to write one line: HERMES_MODEL_API_KEY=<your-model-api-key>
```

Then set the non-secret configuration and let `model.api_key` reference that variable:

```bash
hermes config set model.provider custom
hermes config set model.base_url <your-model-service-base-url>
hermes config set model.default <model-name>
hermes config set model.api_key '${HERMES_MODEL_API_KEY}'
```

Read the configuration back and confirm it stores a reference, not plaintext:

```bash
grep -n 'api_key' "$HERMES_HOME/config.yaml"
```

Expected output: `api_key: ${HERMES_MODEL_API_KEY}`. `hermes config get model.api_key` resolves the variable and prints a masked value that keeps only the first and last 4 characters.

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `model.provider` | Set `custom` when you connect your own or a third-party OpenAI-compatible service |
| `model.base_url` | The OpenAI-compatible endpoint of the model service |
| `model.default` | The upstream model name. Choose a model that supports tool calling |
| Context length | Hermes requires a model context of at least 64,000 tokens and refuses to start below that. A single request includes the system prompt and tool definitions, on the order of 30,000–40,000 tokens |
| Credential placement | `$HERMES_HOME/.env`, permissions 600. The configuration holds only `${...}` references |

Before you wire things up, call the model endpoint directly, bypassing Hermes, and confirm it returns `tool_calls` consistently. Once that baseline passes, a Hermes-side failure to call tools can only be an integration problem.

### 1.6 Configuring Egress Policy (Optional)

The sandbox runs commands sent by the agent, and those commands may come from untrusted sources. Narrow its egress scope. `TrafficPolicy` selects sandboxes by Pod label and holds an ordered list of egress rules.

To enable it, first add the `traffic-proxy` runtime to the SandboxSet template in [2.1](#21-deploying-via-sandboxset):

```yaml
spec:
  runtimes:
    - name: agent-runtime
    - name: traffic-proxy
```

Then create the policy:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: TrafficPolicy
metadata:
  name: hermes-exec-egress
  namespace: default
spec:
  selector:
    matchLabels:
      app: hermes-exec
  egress:
    rules:
      - action: allow
        to:
          - service:
              name: kube-dns
              namespace: kube-system
      - action: allow
        to:
          - cidr: <allowed-cidr>
```

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `action` | Only `allow` and `reject` exist. **There is no `deny`** |
| **Allowlist semantics** | Once a Pod is selected by the policy, **any egress traffic that matches no allow rule is rejected**. You do not need a catch-all deny |
| DNS must be allowed | Hostname resolution fails if you do not allow the `kube-dns` Service |
| Peer types in `to` | Supports `cidr`, `service`, `fqdn`, and `workload`. Multiple peers in one rule are OR-ed |
| `traffic-proxy` must be declared in the pool template | A sidecar cannot be injected when an instance is claimed. If the template omits it, the policy does not take effect |
| Scope | A pooled sandbox becomes subject to the policy **only after it is claimed** |
| Status | The CRD defines `status.conditions` (`Accepted`, `Programmed`), but no component in this repository populates them. **Do not rely on `kubectl get` to tell whether the policy took effect**; only real traffic can |
| Ports and UID in use | `traffic-proxy` occupies `15001`, `15006`, `15012`, `15020`, `15021`, and `15090`, and runs as UID/GID `1337`. Your workload containers must avoid these |

Verify with **real HTTP requests**, not TCP connection probes. The egress proxy transparently accepts local connections, so `connect()` always succeeds and does not prove end-to-end reachability.

For more details, see [Traffic Access Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control).

---

## 2. Deploying Execution Environment Pre-warmed Pool

### 2.1 Deploying via SandboxSet

The execution environment runs tools only; it does not install Hermes itself. This article uses the official E2B `code-interpreter` image. It ships bash, common file tools, and Python 3, and it is small and starts fast. Sessions and memory live on the host, so the sandbox only needs a workspace.

Create a SandboxSet to deploy the execution environment pre-warmed pool:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: hermes-exec-sbs
  namespace: default
spec:
  replicas: 1
  pauseStrategy:
    type: Stop
  runtimes:
    - name: agent-runtime        # Injects the runtime components; the E2B command and file APIs depend on them
  template:
    metadata:
      labels:
        app: hermes-exec
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      dnsPolicy: ClusterFirst
      hostname: hermes-exec
      terminationGracePeriodSeconds: 1
      containers:
        - name: sandbox
          image: e2bdev/code-interpreter:latest
          imagePullPolicy: IfNotPresent
          securityContext:
            readOnlyRootFilesystem: false
          resources:
            requests:
              cpu: 2
              memory: 4Gi
            limits:
              cpu: 2
              memory: 4Gi
          env:
            # Explicit overrides to avoid exposing cluster information inside the sandbox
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
| `runtimes: agent-runtime` | Injects the runtime components. Without this entry the E2B command execution and file read/write APIs are unavailable |
| `pauseStrategy.type: Stop` | Declares the pause strategy explicitly. Pausing releases compute and **keeps only mounted volume data**. The root filesystem and memory are not kept, and the Pod is rebuilt on resume |
| `image` | Must contain `/bin/bash`, `cp`/`mv`/`mkdir`, `tar`, and `python3`. The code execution tool uses `python3`. Adding `git` and `ripgrep` is recommended |
| No `args` | The execution environment needs no startup command; it uses the image's default entrypoint |
| `resources.requests` | Must be set explicitly. This article uses the same values as `limits` |
| `replicas` | The number of pre-warmed instances. When the pool has no available instance, a create request goes through a cold start and takes significantly longer |

Using `latest` makes it easy to follow upstream updates. In production, pin a specific version tag so the image version does not change when an instance is rebuilt. If your cluster pulls public images slowly, copy the image to a registry the cluster can reach.

### 2.2 Verifying Deployment

```bash
kubectl apply -f hermes-exec-sbs.yaml

# Check the pre-warmed pool status
kubectl get sbs hermes-exec-sbs
```

Expected output:

```
NAME              REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
hermes-exec-sbs   1          1           1                 1                          xxxxxxxx         90s
```

List the available instances that are not claimed:

```bash
kubectl get sbx -l agents.kruise.io/sandbox-pool=hermes-exec-sbs,agents.kruise.io/sandbox-claimed=false
```

Write multiple label conditions in one `-l`, separated by commas. If you write two `-l` flags, only the last one takes effect, and instances from other pre-warmed pools are listed too.

Expected output:

```
NAME                    STATUS    AGE   CLAIMED   SHUTDOWN_TIME   PAUSE_TIME   RECYCLEDCOUNT   MESSAGE
hermes-exec-sbs-xxxxx   Running   90s   false
```

The image determines the execution identity. The `code-interpreter` image allows only the non-root `user` (uid 1000, `$HOME=/home/user`). The plugin's execution identity must match it; see [3.4](#34-configuration-options).

---

## 3. Installing the Execution Backend Plugin

### 3.1 Installation and Configuration

The plugin ships with this article in the `examples/hermes/plugin` subdirectory of the `openkruise/agents` repository. Install it directly from that subdirectory with the Hermes plugin install command. It is enabled as soon as the install finishes:

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --yes-deps --enable
```

The part after `#` is the subdirectory path inside the repository. `--yes-deps` lets dependency installation complete in a non-interactive environment, and `--enable` saves you a separate enable step. In production, add `--ref <40-char commit SHA>` to pin a specific commit.

Then select it as the execution backend and point it at the pre-warmed pool. The configuration keys follow the Hermes `terminal.*` naming:

```bash
hermes config set terminal.backend openkruise_agent_sandbox
hermes config set plugins.isolation in_process
hermes config set terminal.oka_sandbox_template hermes-exec-sbs
```

**`plugins.isolation` must be `in_process`.** Under `host` isolation the environment object cannot cross the host boundary, and creation is rejected.

Next configure the sandbox connection. `E2B_API_KEY` is resolved through the profile's secret store. With multiple profiles it never reads another account's key; in a single-profile deployment it still falls back to the process environment. Write it into `$HERMES_HOME/.env` (permissions 600) rather than relying only on the environment:

```bash
export E2B_DOMAIN=<your-domain>
# Use an editor to append one line to $HERMES_HOME/.env: E2B_API_KEY=<your-api-key>
```

`E2B_DOMAIN` and `SSL_CERT_FILE` can live in the process environment. Write them into your shell profile to persist them. Get the API key from sandbox-manager; a Team key is recommended. See [API Keys and Teams](https://openkruise.io/kruiseagents/user-manuals/api-keys-and-teams).

If the host has restricted egress and dependency preparation cannot complete, use `--no-deps` to install the plugin body only. It stays disabled after installation. Install the dependencies into the interpreter that runs Hermes, then enable it:

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --no-deps
uv pip install --python ~/hermes-agent/.venv/bin/python "e2b==2.50.0"
hermes plugins enable openkruise-agent-sandbox
```

### 3.2 Plugin Files and Dependencies

After installation the plugin directory is `$HERMES_HOME/plugins/openkruise-agent-sandbox`, with this structure:

```
openkruise-agent-sandbox/
├── plugin.yaml          Plugin declaration
├── pyproject.toml       Python dependency declaration
├── __init__.py          Registration entry point
├── provider.py          Backend provider: classification, health check, environment creation
├── env.py               Execution environment: command execution and idle cleanup
└── process_handle.py    Streaming process handle
```

`plugin.yaml` declares the plugin type, dependencies, and custom configuration keys:

```yaml
name: openkruise-agent-sandbox
label: OpenKruise Agents Sandbox
kind: backend
version: 0.1.0
requires_hermes: ">=0.22.3"
provides_tools: []
provides_hooks: []
config_keys:
  - terminal.oka_sandbox_template
  - terminal.oka_sandbox_user
  - terminal.oka_sandbox_ttl
  - terminal.oka_sandbox_never_timeout
python_dependencies:
  - "e2b==2.50.0"
```

The dependency declaration in `pyproject.toml` takes precedence over `python_dependencies`:

```toml
[project]
name = "hermes-openkruise-agent-sandbox"
version = "0.1.0"
requires-python = ">=3.11"
dependencies = [
    "e2b==2.50.0",
]
```

To stay compatible with the v1 API, this article pins `e2b==2.50.0`. It is the latest stable release where create and connect still use the v1 API. Starting from `e2b==2.51.0`, `Sandbox.create()` and `Sandbox.connect()` call the v2 API instead.

`requires-python` describes the plugin's own compatibility. Hermes itself needs 3.14; see [1.3](#13-host-environment).

The registration entry point does one thing: it hands the provider to Hermes.

```python
from .provider import OpenKruiseSandboxProvider

def register(ctx) -> None:
    ctx.register_terminal_environment_provider(OpenKruiseSandboxProvider())
```

### 3.3 Verifying the Plugin

```bash
hermes doctor | grep -i openkruise
```

Expected output:

```
  ✓ OpenKruise Agents Sandbox backend (configured)
```

`configured` means the plugin is loaded and all three items are in place: the pool name, the domain, and the API key. If any one is missing, the line does not appear.

### 3.4 Configuration Options

`terminal.*` in `config.yaml` takes precedence over environment variables of the same name.

| Config key | Environment variable | Default | Description |
|---|---|---|---|
| `terminal.oka_sandbox_template` | `OKA_SANDBOX_TEMPLATE` | Required | The SandboxSet name, not the image name |
| `terminal.oka_sandbox_user` | `OKA_SANDBOX_USER` | Empty | The execution identity inside the sandbox, shared by commands and file operations. For the `code-interpreter` image, set `user` or leave it empty |
| `terminal.oka_sandbox_ttl` | `OKA_SANDBOX_TTL` | `3600` | Sandbox TTL, in seconds |
| `terminal.oka_sandbox_never_timeout` | `OKA_SANDBOX_NEVER_TIMEOUT` | `true` | `true` lets the plugin pause at session cleanup; `false` lets the platform pause on TTL. See [5.2](#52-ttl-based-auto-pause) and [5.3](#53-wake-on-traffic) |
| `terminal.container_persistent` | — | `true` | `true` pauses the sandbox at idle cleanup; `false` destroys it |
| — | `E2B_DOMAIN` | Required | The sandbox-manager domain |
| — | `E2B_API_KEY` | Required | Resolved through the profile secret store |

`terminal.oka_sandbox_*` is already declared in `config_keys` in `plugin.yaml`, so `hermes config set` does not report an unrecognized key.

### 3.5 Core Implementation

An execution backend only needs to implement two methods: `_run_bash()` runs commands, and `cleanup()` handles idle cleanup. The `BaseEnvironment` base class provides command orchestration, shell snapshot replay, working directory return, and file fetching.

`_run_bash()` sends the command into the sandbox:

```python
def _run_bash(self, cmd_string: str, *, login: bool = False, timeout: int = 120,
              stdin_data: str | None = None):
    with self._lock:
        sandbox = self._sandbox
    if sandbox is None:
        raise RuntimeError("openkruise: sandbox is gone; the next command will recreate it")

    staged = None
    command = cmd_string
    if stdin_data:
        staged = self._staged_stdin_path()
        sandbox.files.write(staged, stdin_data.encode("utf-8", "surrogateescape"),
                            user=self._user)
        # files.write takes no mode argument, and chmod only succeeds as the file's
        # owner or root — so it runs through the same identity as the write.
        self._exec(f"chmod 600 {shlex.quote(staged)}")
        command = self._redirect_stdin_from_file(cmd_string, staged)

    # The SDK always spawns /bin/bash -l -c, so the requested login semantics are
    # expressed by an inner bash instead.
    shell_cmd = f"bash {'-l ' if login else ''}-c {shlex.quote(command)}"
    try:
        handle = sandbox.commands.run(shell_cmd, background=True,
                                      timeout=timeout or self.timeout, user=self._user)
    except Exception:
        if staged:
            with contextlib.suppress(Exception):
                sandbox.files.remove(staged, user=self._user)
        raise
    return StreamingProcessHandle(handle)
```

Three points:

- stdin goes to a temporary file and is then redirected. `files.write` has no mode argument, so a `chmod 600` follows the write, and chmod runs under the same identity as the write.
- The SDK always starts the process with `/bin/bash -l -c`. An inner `bash` wrapper expresses the login semantics.
- `background=True` makes output arrive in chunks, and `StreamingProcessHandle` writes each chunk to the pipe as it arrives. When a command times out, the output already produced is still retained.

`cleanup()` decides what happens to the sandbox when it goes idle:

```python
def cleanup(self, *, force_remove: bool = False) -> None:
    with self._lock:
        if self._sandbox is None:
            return
        try:
            self._sync_manager.sync_back()
        except Exception as exc:
            logger.warning("openkruise: sync_back failed: %s", exc)
        sandbox, sid = self._sandbox, self._sandbox_id
        try:
            if force_remove or not self._persistent:
                sandbox.kill()
                logger.info("openkruise: killed sandbox %s", sid)
            elif self._never_timeout:
                self._suspend(sandbox, sid)
            else:
                # Platform pauses on TTL; pausing here too would leave the original
                # TTL running against an already-paused sandbox.
                logger.info("openkruise: detached sandbox %s; platform idle pause applies", sid)
        except Exception as exc:
            # Keep the handle so a later cleanup can retry, and name the id: a sandbox
            # left Running under never-timeout has no deadline and keeps billing.
            logger.error("openkruise: cleanup failed for sandbox %s: %s; reclaim it manually",
                         sid, exc)
            return
        self._sandbox = None
```

`force_remove` matters: Hermes' own teardown passes `force_remove=True`, and it only forwards that argument when the signature accepts it. Without it the probe sandbox would only be paused and never reclaimed. `_suspend()` retries `pause()` a bounded number of times because a state transition that is still settling can make pause fail transiently. The full implementation is in [plugin/env.py](./plugin/env.py).

It first syncs the Skills and cache copies inside the sandbox back to the host, then pauses or destroys the sandbox according to the configuration.

Sandbox reuse filters by metadata: `Sandbox.list(query=SandboxQuery(metadata={...}))` finds an existing sandbox for the same session, then calls `connect()`. A paused sandbox is resumed at this step. If the platform has already reclaimed the sandbox, the plugin recreates it and reruns session initialization.

Credential boundary: the plugin unconditionally strips `E2B_API_KEY`, `E2B_ACCESS_TOKEN`, and `E2B_ADMIN_KEY` from every subprocess. **Do not pass secrets through `Sandbox.create(envs=...)`**. The value is persisted in plaintext into the Sandbox annotation `agents.kruise.io/init-runtime-request`, and anyone with permission to read the sandbox can read it. `commands.run(envs=...)` is not persisted to the Sandbox resource, but it is still visible inside the sandbox.

For the full code, see the [plugin subdirectory](./plugin/).

---

## 4. Starting a Conversation

### 4.1 One-shot Conversation

Pass the prompt with `--query-file`. The shell does not interpret the text, so quotes and backticks are preserved as written:

```bash
cat > prompt.txt <<'EOF'
Create the directory /tmp/demo and inside it create the file keep.txt with exactly one line: hello-sandbox
EOF

hermes chat --query-file prompt.txt --oneshot
```

The agent should call tools on its own to create the directory and the file, then print the session id and the tool call count at the end:

```
Messages:       4 (1 user, 2 tool calls)
```

`--oneshot` creates a new session every time, and therefore a new sandbox every time. Use `--resume` to keep the same session across processes. Multiple turns in one session reuse the same sandbox:

```bash
hermes chat --resume latest
```

### 4.2 Persistent Gateway and OpenAI-Compatible API

A one-shot conversation suits scripts and batch jobs. To keep the assistant online and callable by upper-layer applications, start a persistent gateway.

First write the API credential into `$HERMES_HOME/.env`, then start it:

```bash
# Use an editor to append one line to $HERMES_HOME/.env: API_SERVER_KEY=<random string of at least 16 characters>
export API_SERVER_ENABLED=true
export API_SERVER_HOST=127.0.0.1
export API_SERVER_PORT=8642

hermes gateway restart
```

`gateway restart` **runs in the foreground**. Open another terminal to send requests. `hermes chat` starts a gateway automatically, while `gateway run` exits immediately because another process already serves the same profile.

Use an authenticated endpoint as the readiness test. `/health` requires no authentication, so an old process also answers 200. If you rely on it, you will send the new credential to the old process:

```bash
export HERMES_API_KEY=<API_SERVER_KEY from .env>
curl -s -H "Authorization: Bearer $HERMES_API_KEY" http://127.0.0.1:8642/v1/models
```

Expected output:

```json
{"object": "list", "data": [{"id": "hermes-agent", "object": "model", "owned_by": "hermes"}]}
```

Without a credential the endpoint returns 401.

Start a conversation:

```bash
curl -s -H "Authorization: Bearer $HERMES_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"hermes-agent","messages":[{"role":"user","content":"Introduce yourself in one sentence in Chinese"}]}' \
  http://127.0.0.1:8642/v1/chat/completions
```

The reply is in `choices[0].message.content`.

**Key Configuration Parameters:**

| Parameter | Description |
|---|---|
| `model` | The service name the gateway exposes, `hermes-agent` by default, taken from the profile name. It is not the upstream model name; `model.default` determines the actual model |
| `API_SERVER_HOST` | This article binds `127.0.0.1` for local calls on the host only. The execution plane is inside the sandbox, so the gateway does not need external exposure |
| Client timeout | A single request includes the system prompt and tool definitions. Its duration varies with the model service's compute, so allow at least 180 seconds |
| Session persistence | The `X-Hermes-Session-Id` header pins the same sandbox. See [5.4](#54-session-persistence-and-sandbox-reuse) |

### 4.3 Verifying Tool Placement

Do not treat "created" in the model's reply as evidence. Read the artifact back independently from outside the sandbox. The plugin reads the API key from the profile, but a standalone script needs the process environment. Run this in a terminal where `E2B_DOMAIN`, `E2B_API_KEY`, and `SSL_CERT_FILE` are already exported:

```python
from e2b import Sandbox
from e2b.sandbox.sandbox_api import SandboxQuery

p = Sandbox.list(query=SandboxQuery(metadata={"hermes_backend": "openkruise_agent_sandbox"}))
items = []
while p.has_next:
    items += p.next_items()

for i in items:
    # connect() resumes a paused sandbox and restarts its countdown, so skip anything not running
    if str(i.state).lower() != "running":
        continue
    s = Sandbox.connect(i.sandbox_id)
    try:
        print(i.sandbox_id, s.files.read("/tmp/demo/keep.txt", user="user"))
    except Exception:
        print(i.sandbox_id, "no such artifact")
```

Only running sandboxes are read. Connecting to a paused one would wake it and reset its idle countdown, which is not a read-only operation.

One sandbox should read back `hello-sandbox`; the others do not have the file. Also run `ls /tmp/demo` on the host. It should report `No such file or directory`.

Together the two checks show that tool execution happened inside the sandbox: the artifact exists only in the sandbox, not on the host.

`SandboxPaginator` does not support direct iteration. Use `while p.has_next: p.next_items()` to drain it.

---

## 5. Advanced Usage

Run every Python snippet in this chapter in a terminal where `E2B_DOMAIN`, `E2B_API_KEY`, and `SSL_CERT_FILE` are already exported.

### 5.1 Pausing and Resuming

Pausing a sandbox releases its CPU and memory. Resume it when you need it again.

This article declares `pauseStrategy: {type: Stop}` explicitly in [2.1](#21-deploying-via-sandboxset). Under this strategy:

| Item | Preserved |
|---|---|
| Data on the mounted volume (PVC) | **Preserved** |
| Sandbox root filesystem (including workspace files and the shell snapshot) | Not preserved |
| Process memory and running processes | Not preserved |
| Sandbox identity (Sandbox ID) | **Preserved** |
| Session history, long-term memory, and Skills source files on the host | **Preserved** (unaffected by the sandbox lifecycle) |

To pause and resume manually, take the sandbox ID from the list in [4.3](#43-verifying-tool-placement):

```python
from e2b import Sandbox

sbx = Sandbox.connect("<your-sandbox-id>")

# Pause to release compute
sbx.pause()

# Resume and reconnect
sbx = Sandbox.connect(sbx.sandbox_id)
```

Measured pause takes about 4–7 seconds and resume about 3–11 seconds. The sandbox identity is unchanged after resume, and files on the mounted volume are still readable. **Both pause and resume durations vary with instance state, so allow enough timeout on the calling side.** Do not set it from the fastest run.

**The workspace is empty after resume.** In a measured run, reading back `/tmp/oka-r/a.txt`, written during the first conversation turn, after a pause returned `No such file or directory`. The shell snapshot files under `/home/user` disappeared as well, leaving only the image's own `.bashrc` and `.profile`. The next turn still continues the same session, because session history lives on the host, but the agent cannot see the files the previous turn left in the sandbox.

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| Pause strategy | Write `pauseStrategy: {type: Stop}` explicitly. The strategy determines what is preserved; do not rely on the default |
| What carries over | **The session and the sandbox identity** carry across a pause. Workspace files and the shell snapshot are not preserved |
| Where work data goes | Write artifacts that must survive a pause to a mounted volume. See [5.5](#55-mounting-a-dedicated-disk) |
| Long-lived connections | WebSocket, SSE, and gRPC do not recover automatically after resume. The client must reconnect |
| Paused retention period | Set it with `e2b.agents.kruise.io/reserve-paused-sandbox-duration`, in Go duration format (write 7 days as `168h`; `7d` is not supported). Instances not resumed before the deadline are deleted |
| Reclamation | Sandboxes paused under `never_timeout=true` are not reclaimed automatically. Call `kill()` explicitly after batch or one-shot calls |

For more details, see [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume).

### 5.2 TTL-based Auto-pause

If you want the platform to pause automatically after a fixed interval instead of relying on plugin cleanup, set `terminal.oka_sandbox_never_timeout` to `false`. The plugin passes `lifecycle={"on_timeout": "pause", "auto_resume": True}`, and the platform pauses when the TTL expires.

The TTL expires and the sandbox pauses regardless of whether a command is still running. Set `oka_sandbox_ttl` longer than your longest single command, or a long command gets frozen mid-run.

```bash
hermes config set terminal.oka_sandbox_never_timeout false
hermes config set terminal.oka_sandbox_ttl 600
```

**The countdown restarted after a resume has a 5-minute floor: it restarts using `max(your setting, 300s)`.** The first countdown at creation uses the value you set, so `ttl=60` pauses after about 60 seconds. After the sandbox is resumed, the countdown restarts from the resume time using `max(your setting, 300s)`. With the `ttl=600` set above, wait another 600 seconds for the second pause. Your observation window must exceed that value, or you will wrongly conclude that the platform did not pause.

Two fields must be set explicitly when you create a sandbox. The plugin already does this:

| Parameter | Requirement |
|---|---|
| `on_timeout` | Must be `pause`. The API default is `kill`, which destroys the workspace if you leave it unset |
| `auto_resume` | Set `True` to attach the gateway's wake-on-traffic rule. The gateway merges concurrent wake requests into one operation, so it coexists with the plugin's `connect()` without conflict |

To observe whether a pause fired, read the phase and time fields with kubectl. Do not poll for liveness with the SDK; a resume resets the countdown:

```bash
kubectl get sandbox <sandbox-name> -n default \
  -o jsonpath='{.status.phase}{"\n"}{.spec.pauseTime}{"\n"}'
```

After the TTL expires, `phase` should change from `Running` to `Paused`.

For more details, see [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume).

### 5.3 Wake-on-traffic

The execution environment sleeps; the assistant does not. With the default `terminal.oka_sandbox_never_timeout=true`, the plugin sets the `never-timeout` annotation on the sandbox to turn off the platform's TTL timer, then calls `pause()` itself at session cleanup. Send the next conversation turn as usual: the sandbox wakes automatically and its identity carries over unchanged. The gateway process, session history, and long-term memory on the host are unaffected throughout, and `/health` and `/v1/models` keep returning 200 while the sandbox is paused.

Verify with the phase change. Take the sandbox ID from the list in [4.3](#43-verifying-tool-placement):

```bash
# After the first conversation turn ends
kubectl get sandbox <sandbox-name> -n default -o jsonpath='{.status.phase}'

# Send the next turn as usual, without calling any resume API
hermes chat --resume latest --query-file prompt.txt

# During the conversation
kubectl get sandbox <sandbox-name> -n default -o jsonpath='{.status.phase}'
```

The first command should print `Paused`, and the third should print `Running`.

Traffic triggers the wake: a request reaching Sandbox Gateway wakes the sandbox. The SDK's `commands.run` and `files.write` also go through the gateway and also trigger a wake, so the caller does not need to `connect()` first.

Both prerequisites are required: the gateway must enable `enable-wake-on-traffic` (a gateway-level switch), and sandbox creation must pass `lifecycle.auto_resume=True`. The plugin passes the latter by default.

Check the gateway switch:

```bash
kubectl get cm envoy-config -n sandbox-system -o yaml | grep -A 1 wake-on-traffic
```

Expected output:

```
                              enable-wake-on-traffic: true
                              wake-timeout-seconds: 600
```

Verify the wake: pause the sandbox, then send a command directly without calling `connect()`.

```python
from e2b import Sandbox

sbx = Sandbox.connect("<your-sandbox-id>")
sbx.pause()

# Send a command directly, without connect
print(sbx.commands.run("echo awake", user="user").stdout)
```

Expected output: `awake`. The sandbox phase goes from `Paused` back to `Running`.

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| Relationship with `never-timeout` | Not mutually exclusive. A sandbox the plugin paused with `pause()` has an empty `spec.pauseTime`, and wake-on-traffic still works |
| `auto_resume=False` | Wake-on-traffic does not work. The request reports `healthy sandbox not found`, and the phase stays `Paused` |
| **The client must retry** | When an instance has just transitioned to paused, the underlying action may still be finishing. A wake request at that moment is quickly rejected by the gateway with 503. Wait briefly and retry, and it succeeds |
| `wake-timeout-seconds` | The upper bound on how long the gateway waits for the sandbox to become ready. On timeout it returns `503 sandbox wake failed` |
| Authentication | The gateway authenticates before it considers a wake. A missing or wrong credential returns 401, and the sandbox stays paused |
| Claim state | Applies only to claimed instances. Unclaimed pre-warmed pool members return 502 |
| Concurrent wakes | The gateway merges concurrent requests into one resume, so it coexists with the plugin's `connect()` without conflict |
| Timing after resume | For a sandbox paused by TTL, the countdown restarts after resume at the 5-minute floor. See [5.2](#52-ttl-based-auto-pause) |

For more details, see [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume).

### 5.4 Session Persistence and Sandbox Reuse

The gateway reuses sandboxes by session id. Send the `X-Hermes-Session-Id` header: the same header always lands on the same sandbox, and different headers each create their own:

```bash
curl -s -H "Authorization: Bearer $HERMES_API_KEY" \
  -H "Content-Type: application/json" \
  -H "X-Hermes-Session-Id: user-alice" \
  -d '{"model":"hermes-agent","messages":[{"role":"user","content":"Create the directory /tmp/alice and create the file mine.txt with exactly one line: alice"}]}' \
  http://127.0.0.1:8642/v1/chat/completions
```

Change `X-Hermes-Session-Id` to `user-bob` and send again, and a new sandbox is created. The two sandboxes cannot see each other's workspaces: alice's sandbox has only alice's files, and bob's sandbox has only bob's files. This holds in both directions.

In a measured run, the same header with different prompts left the sandbox set unchanged, and the second turn was clearly faster (3.7 seconds versus 10.2 seconds for the first). A different header added one sandbox.

Without the header, the session id is derived from the prompt content, and every request creates a new sandbox. To pin "one sandbox per user", you must send this header.

The sandbox metadata records which session owns it. Check it like this:

```python
from e2b import Sandbox

print(Sandbox.connect("<your-sandbox-id>").get_info().metadata.get("hermes_task_id"))
```

Expected output looks like `session:agent:main:api_server:dm:user-alice`.

**Key Configuration Parameters:**

| Item | Description |
|---|---|
| Session header | `X-Hermes-Session-Id`, assigned by the caller per user or per session |
| No header | The session id is derived from the prompt content, and each request creates a new sandbox |
| CLI path | `hermes chat --resume latest` keeps the same session across processes and reuses the same sandbox |
| **Probe sandbox** | The first prompt build in a process also creates a short-lived sandbox whose `hermes_task_id` is `prompt-backend-probe`. Hermes caches the probe result, so a long-lived gateway creates it once rather than per request, and this backend kills it when the probe finishes. To locate the session sandbox, match the `hermes_task_id` prefix `session:`; **do not take the first item in the list** |
| Cleanup | Sandboxes created by one-shot calls are not reclaimed automatically under `never_timeout=true`. Call `kill()` explicitly when you are done |

### 5.5 Mounting a Dedicated Disk

The sandbox root filesystem does not survive a pause. When you need to keep the work data the agent produces, create a dedicated disk for each instance automatically.

First create a StorageClass:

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

Then declare the volume template and mount point in the SandboxSet. The following **modifies fields on an existing object**; it is not a standalone manifest:

```yaml
spec:
  template:
    spec:
      securityContext:
        fsGroup: 1000
      containers:
        - name: sandbox
          volumeMounts:
            - name: pvcdata
              mountPath: /mnt/pvcdata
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
| `provisioner` / `parameters.type` | The disk provider and disk type. Fill them in according to the CSI driver your cluster actually uses |
| `mountPath` | Must be an empty directory. Have the agent write artifacts it needs to keep under this path |
| **`fsGroup`** | **Must be set** to the GID of the sandbox execution identity. A freshly formatted disk is owned by root, and without `fsGroup` a non-root identity gets `Permission denied` on write. The `code-interpreter` image runs as uid/gid 1000 |
| Lifecycle | The controller creates a PVC named `pvcdata-<sandbox-name>` for each instance, with an ownerReference pointing at that Sandbox. Deleting the sandbox cascades to the PVC, and under `reclaimPolicy: Delete` the disk is released with it |
| Behavior across a pause | In a measured pause → resume cycle, files on the disk were still there and files on the root filesystem were lost |
| Suitable data | Data that must survive a pause within one instance's lifecycle. **The disk is released when the sandbox is destroyed; it is not persistent storage across instances.** Long-term memory and session history still live on the host |

For more details, see [Volume Claim Templates](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template).

---

## 6. Best Practices

1. **Execution identity**: Set `terminal.oka_sandbox_user` according to the image. Use `user` for the `code-interpreter` image. Commands and file operations share the same identity.
2. **Credential boundary**: Keep the model key and the E2B key only in `$HERMES_HOME/.env` on the host, with permissions 600, and write only `${...}` references in the configuration. They never enter the sandbox. Register only credential files that Skills genuinely need inside the sandbox; those files are uploaded into the sandbox and never synced back. Do not pass secrets through `Sandbox.create(envs=...)`, because the value is persisted into the Sandbox annotation `agents.kruise.io/init-runtime-request` in plaintext.
3. **Pause strategy and data placement**: Declare `pauseStrategy: {type: Stop}` explicitly. Workspace files and the shell snapshot do not survive a pause. Write artifacts you need to keep to a mounted volume, and set `fsGroup` on the Pod.
4. **Pause timeout**: Both pause and resume durations vary with instance state. Budget the timeout on the calling side from the slowest run, not the fastest.
5. **Wake retry**: A wake request may return 503 right after an instance transitions to paused. The client must retry.
6. **Auto-pause floor**: With platform TTL auto-pause, the countdown restarts after a resume at the 5-minute floor. Both observation and alerting windows must exceed 300 seconds.
7. **Clean up promptly**: Sandboxes paused under `never_timeout=true` are not reclaimed automatically. Call `kill()` explicitly after batch and one-shot calls, and set a retention period for paused instances.
8. **State transfer**: The shell's working directory and environment variables do not carry across environment objects. Write state that must persist across commands to a file.
9. **Model selection**: Choose a model that supports tool calling, with a context of at least 64,000 tokens. Estimate compute at 30,000–40,000 tokens per request.
10. **Network isolation**: In production, use `TrafficPolicy` to narrow the sandbox's egress scope. See [1.6](#16-configuring-egress-policy-optional).

---

## 7. References

The external documents referenced in this article are listed below.

| Topic | Link | Referenced sections |
|---|---|---|
| Upstream project | [Hermes Agent](https://github.com/NousResearch/hermes-agent) | Introduction, 1.4 |
| Sister article | [Running Hermes Agent Sandbox](./agent-in-sandbox.md) | 0 |
| Product overview | [OpenKruise Agents Core Concept](https://openkruise.io/kruiseagents/core-concept) | 0 |
| Installation | [Installation](https://openkruise.io/kruiseagents/installation) | 1.1 |
| Domain and certificates | [Accessing sandbox-manager via E2B Protocol with Self-Signed Certificates](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert) | 1.2 |
| Domain and certificates | [Managing sandbox-manager Self-Signed Certificates with cert-manager](https://openkruise.io/kruiseagents/best-practices/cert-manager) | 1.2 |
| Credential management | [API Keys and Teams](https://openkruise.io/kruiseagents/user-manuals/api-keys-and-teams) | 3.1 |
| Execution backend plugin | [plugin subdirectory](./plugin/) | 3.5 |
| Pausing and resuming | [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume) | 5.1 |
| TTL auto-pause and wake-on-traffic | [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume) | 5.2, 5.3 |
| Dedicated disk | [Volume Claim Templates](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template) | 5.5 |
| Network isolation | [Traffic Access Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control) | 1.6, 6 |

# Running Agent Lightning Agent Training in a Sandbox

This example shows how to use [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) to provide an isolated agent-execution environment for [Agent Lightning](https://github.com/microsoft/agent-lightning) reinforcement-learning training. The trainer and model inference run on the GPU side, the gateway and controller run on the CPU side, and the complete agent harness executes rollouts inside sandboxes; the reward signal flows back through the gateway to the trainer to update model parameters.

## 0. Basic Concepts

### Agent Lightning and harnessed agentic RL

Agent Lightning is a lightweight agentic RL framework open-sourced by Microsoft. Its core idea is "harnessed agentic RL": an agent you already have (any framework, as long as it can send OpenAI-format HTTP requests) runs unchanged, while the framework intercepts model calls through a reverse proxy, records them as training data, and updates the model on GPU with verl.

The key mechanism in v1.0 is **zero SDK on the agent side**: you do not import any framework library into the agent code. You only point the OpenAI client's `base_url` at the gateway's rollout-specific proxy URL and POST a reward value to the event URL at the end; model calls are then automatically recorded as trajectories. This article uses the official `calc_x` example (AutoGen + MCP calculator solving math problems) as the harness.

### Three-component deployment architecture

Sandboxes provide only CPU + memory, no GPU. The Agent Lightning training chain naturally splits into three sides:

| Side | What runs | Resource |
|---|---|---|
| GPU side (outside sandbox) | Trainer (verl updates parameters), rollout inference engine (vLLM generates) | GPU |
| CPU side (outside sandbox) | API gateway (proxies model calls, stores trajectories), rollout controller (turns queued rollouts into real execution) | CPU |
| Agent environment (inside sandbox) | Complete harness process (loops model calls, executes tools), task environment | CPU + memory |

```text
┌──────────────────────┐      ┌──────────────────────┐      ┌──────────────────────────┐
│  GPU side (outside)  │      │  CPU side (outside)  │      │  Agent env (OKA sandbox) │
│                      │ poll │                      │ HTTP │                          │
│  verl trainer        │◄────►│  API gateway         │◄────►│  harness one-shot process │
│  vLLM inference      │ reg. │  (OpenAI proxy+trace)│outbd │  base_url -> gateway proxy│
│  weights / optimizer │reg.  │  rollout controller  │      │  POST reward at the end   │
│                      │      │  (claim/inject/free) │      │  CPU+memory, no inbound   │
└──────────────────────┘      └──────────────────────┘      └──────────────────────────┘
```

The agent inside the sandbox is **outbound-only, zero inbound**: it actively connects to the gateway's proxy URL to call the model and to the event URL to report the reward; neither the controller nor the trainer connects into the sandbox. So the sandbox needs no inbound business port, only outbound reachability to the gateway.

### Execution model

A rollout = one "complete execution of the harness against one task input", the basic unit of training data. GRPO derives N rollouts from the same task input to compare against each other, corresponding to N independent sandboxes.

| Content | Location |
|---|---|
| Complete harness process, tool subprocesses, task environment | Sandbox |
| Trainer, model weights, optimizer, vLLM inference engine | GPU side |
| API gateway, rollout controller, model and platform API keys | CPU side (outside sandbox) |

The controller maps each rollout to "claim a sandbox -> inject environment variables -> start the harness -> judge completion -> release the sandbox". The sandbox is long-lived and does not end when the command finishes; completion judgment and release are the controller's responsibility (see Section 3).

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/kruiseagents/architecture) is the OpenKruise community's open-source sandbox lifecycle management component. It provides declarative sandbox orchestration (SandboxSet / Sandbox and other CRDs) and an E2B-compatible northbound interface, giving each Sandbox an isolated execution environment on ordinary Kubernetes nodes, covering compute, network, and storage isolation. This article uses several of its capabilities:

| Capability | Use |
|---|---|
| Pre-warmed pool (SandboxSet) | Keep idle sandboxes ready; sub-second supply when rollouts claim concurrently |
| E2B-compatible interface | The controller claims sandboxes, injects env, runs the harness, and reads/writes files via the E2B SDK |
| Egress control and credential injection | An egress allowlist limits sandbox destinations to the gateway and necessary sources, narrowing the reward-hacking surface; real keys are injected by the egress gateway, never placed in the sandbox |
| Persistent disk | GPU training stack, datasets, and checkpoints live on a persistent disk. Pause keeps only disk data — the only way to retain state across pause |
| Auto pause and wake-on-traffic | Sandboxes auto-pause in rollout idle windows to release compute, and wake on the next claim's traffic |

For more, see [OpenKruise Agents Core Concepts](https://openkruise.io/kruiseagents/core-concept).

---

## 1. Preparation

### Cluster and components

You need a Kubernetes cluster with OpenKruise Agents installed (open-source Helm), plus a GPU node for the trainer. The GPU must meet the training image's CUDA requirement (Compute Capability ≥ 8.0, e.g. A10); a single 24GiB card runs a 0.5B-model smoke training. Label the GPU node (e.g. `workload=rl-training`); the training Pod schedules onto it via nodeSelector.

Install OpenKruise Agents (Sandbox Controller must precede Sandbox Manager — the former provides the CRDs the latter needs):

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system

helm install agents-sandbox-controller openkruise/agents-sandbox-controller \
  -n sandbox-system --version 0.6.0

helm install agents-sandbox-manager openkruise/agents-sandbox-manager \
  -n sandbox-system --version 0.6.0 \
  --set e2b.domain=<your-domain> \
  --set e2b.adminApiKey=<your-api-key> \
  --set ingress.className=nginx \
  --set agentio.enabled=true
```

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `e2b.domain` | E2B protocol domain; the Ingress creates routes for `api.<domain>`, `*.<domain>`, `<domain>` |
| `e2b.adminApiKey` | E2B admin API key; the controller claims sandboxes with it |
| `ingress.className` | Ingress controller class name (e.g. `nginx`); set per your cluster's Ingress implementation |
| `agentio.enabled=true` | Enables the egress-control and credential-injection data plane (off by default); used in Section 5 |

Do not use server-side apply (`--server-side`) for these two charts: the controller maintains the webhook's `template` annotation with its own field manager at runtime, and SSA causes field-ownership conflicts. For more, see [OpenKruise Agents Installation](https://openkruise.io/kruiseagents/installation).

### Domain certificate and ingress

The sandbox E2B ingress is exposed through a standard Ingress: `api.<domain>` routes to Sandbox Manager (control plane), `<domain>` and `*.<domain>` route to Sandbox Gateway (data plane). Install ingress-nginx and cert-manager and issue a certificate for the domain.

The controller and training Pod reach sandboxes through this domain and must trust the ingress certificate — merge the ingress CA into the trust bundle (see Section 3). For self-signed certificates, see [Self-Signed Certificate Configuration](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert).

### Training image and model

The official verl image is on Docker Hub (`verlai/verl:vllm017.latest`, with vLLM and CUDA). If the cluster cannot reach Docker Hub directly, first transfer the image to a registry the cluster can access, then reference the transferred address in the training Pod.

Download the model from HuggingFace and normalize it to a fixed path so the trainer and gateway agree:

```python
from huggingface_hub import snapshot_download
raw = snapshot_download("Qwen/Qwen2.5-0.5B-Instruct", cache_dir="/data/models")
import os
os.symlink(raw, "/data/models/Qwen2.5-0.5B-Instruct")   # canonical path, independent of the library's cache layout
```

For calc_x you can build a small simple-arithmetic parquet with `question`/`result` fields (`pandas.DataFrame.to_parquet`) for smoke tests; the official Calc-X dataset is described in the upstream repository.

### GPU training stack installation

Agent Lightning requires Python ≥ 3.12 and pins verl 0.8.0 as the training backend. Build an isolated environment with uv inside the training Pod, then run the upstream installation script:

```bash
pip install -q uv
uv venv --python /usr/bin/python3 /data/agl/.venv          # use uv venv when the image Python lacks ensurepip
VP=/data/agl/.venv/bin/python
export UV_DEFAULT_INDEX=https://pypi.org/simple/           # set a PyPI mirror reachable from your cluster
export UV_HTTP_TIMEOUT=300 UV_CONCURRENT_DOWNLOADS=8 UV_CACHE_DIR=/data/uv-cache
export CUDA_HOME=/usr/local/cuda MAX_JOBS=1
uv pip install --python $VP packaging ninja wheel setuptools
bash setup_verl.sh 0.8.0 cu129 /data/agl/.venv             # upstream script: vllm 0.22.0 + verl[mcore] 0.8.0 + flash-attn 2.8.3
```

`setup_verl.sh` comes from the Agent Lightning repository `scripts/`; it installs the pinned GPU stack per CUDA variant (cu129/cu130) and builds flash-attn from source. cu129 uses the system nvcc (must match torch's CUDA version); the driver version must support the corresponding CUDA.

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `uv venv` rather than `python3 -m venv` | Some image Pythons lack ensurepip and `python3 -m venv` fails; uv does not depend on it |
| `MAX_JOBS=1` | A single flash-attn nvcc compile can peak at ~10GiB; size parallelism by "per-process peak × parallelism + system headroom", not by CPU core count; serial compiling is safest on a single 30GiB node |
| Pod memory limit | Leave ≥ 20% headroom for the system (e.g. limit 26GiB on a 30GiB node) so compile-time memory pressure does not take down kubelet |
| `UV_HTTP_TIMEOUT=300` | Large dependency sets (torch at ~1GiB) fail under the default 30s timeout when the mirror is rate-limited |

flash-attn source compilation takes a while (on the order of 3 hours serial on a single 8-vCPU card); put the whole environment on a persistent disk (see Section 5) to avoid recompiling after node rebuilds.

### Dependency pin set

When stacking multiple frameworks, a later installer's dependency pins can break an earlier installer's compiled-extension ABI. After installing the GPU stack, pin the toolchain to a mutually compatible version set in one pass (run after the stack stage):

```bash
uv pip install --python $VP \
  "agentlightning==1.0.4" pandas "pyarrow==20.0.0" "ml_dtypes==0.5.1" \
  "transformers==4.57.6" "datasets==3.6.0"
```

**Key Configuration Parameters**

| Package | Pin | Reason |
|---|---|---|
| `numpy` | 1.26.4 (pinned by verl) | verl 0.8.0 requires numpy<2.0 |
| `ml_dtypes` | 0.5.1 | 0.7.0 requires numpy≥2.0, conflicting with verl; 0.5.1 is compatible with the numpy 1.x runtime |
| `pyarrow` | 20.0.0 | 27.0.0 requires numpy≥2.0; 20.0.0 is compatible with numpy 1.x, and HF datasets reads parquet through it |
| `transformers` | 4.57.6 | 5.x automatically pulls remote optimized kernels from HF Hub on `module.train()`, which fails on offline/restricted networks; 4.57.6 is vllm 0.22's original pin |
| `datasets` | 3.6.0 | 4.x needs huggingface-hub≥1.0, conflicting with the hub 0.36.2 that transformers 4.57.6 pulls down |

For more, see [Agent Lightning Installation](https://github.com/microsoft/agent-lightning/blob/main/docs/00-installation.md).

---

## 2. Deploy the Agent Pre-warmed Pool

The agent sandbox uses the `code-interpreter` image (with Python and bash). Deploy a SandboxSet pre-warmed pool:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: rl-agent
  namespace: default
spec:
  replicas: 8
  pauseStrategy:
    type: Stop
  persistentContents:
    - filesystem
  runtimes:
    - name: agent-runtime
    - name: traffic-proxy
  volumeClaimTemplates:
    - metadata:
        name: pvcdata
      spec:
        accessModes: ["ReadWriteOnce"]
        storageClassName: <disk-storage-class>
        resources:
          requests:
            storage: 20Gi
  template:
    metadata:
      labels:
        app: rl-agent
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      securityContext:
        fsGroup: 1000
      terminationGracePeriodSeconds: 1
      containers:
        - name: sandbox
          image: e2bdev/code-interpreter:latest
          imagePullPolicy: IfNotPresent
          command: ["sleep", "infinity"]
          volumeMounts:
            - name: pvcdata
              mountPath: /mnt/pvcdata
          resources:
            requests: {cpu: 1, memory: 2Gi}
            limits: {cpu: 1, memory: 2Gi}
```

`code-interpreter` uses the official E2B image `e2bdev/code-interpreter:latest` (Docker Hub). If the cluster cannot reach Docker Hub directly, transfer the image to an accessible registry first, then replace the `image` field.

Verify the deployment:

```bash
kubectl get sandboxset rl-agent
kubectl get sandboxes -l app=rl-agent
```

**Expected output**: the SandboxSet available replicas equal `replicas`, and sandboxes are `Running`.

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `runtimes: agent-runtime` | Enables the E2B-compatible interface (commands/files); without it harness execution is unavailable |
| `runtimes: traffic-proxy` | Enables the egress-control and credential-injection data plane (requires Helm `agentio.enabled=true`) |
| `pauseStrategy: Stop` | Pause releases compute and rebuilds the Pod, keeping only disk data (see Section 5) |
| `volumeClaimTemplates` + `fsGroup` | A persistent disk retains data across pause; `fsGroup` lets the non-root execution identity write the mount point |
| `replicas` | Pool capacity; recommend ≥ concurrent rollout claims (e.g. batch 4 × n 2 = 8) |

For more, see [OpenKruise Agents Core Concepts](https://openkruise.io/kruiseagents/core-concept).

---

## 3. Install the Rollout Controller Plugin

The upstream Agent Lightning controller supports only two execution backends: local subprocess (local) and native K8s Job (k8s). To run rollouts in OKA sandboxes, install an independent OKA controller plugin — it talks to the gateway over HTTP and operates sandboxes through the E2B SDK, **without modifying upstream source**.

### Get the plugin

The plugin code ships with this example under `examples/agent-lightning/plugin/` in the `openkruise/agents` repository. Fetch the plugin and harness code:

```bash
git clone --depth 1 https://github.com/openkruise/agents.git
cd agents/examples/agent-lightning/plugin
```

### E2B wiring

The controller connects to sandboxes through the E2B SDK. Install the SDK and configure domain, credentials, and CA:

```bash
pip install e2b==2.50.0
```

```python
import os
os.environ["E2B_DOMAIN"] = "<your-e2b-domain>"
os.environ["E2B_API_KEY"] = open("/data/e2b_key").read().strip()
os.environ["SSL_CERT_FILE"] = "/data/e2b_ca_bundle.pem"
```

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `e2b==2.50.0` | This example pins this version for v1 API compatibility |
| `E2B_API_KEY` | Read from a cluster Secret into the controller process; the controller is the trusted control side, no real key in the sandbox |
| `SSL_CERT_FILE` | Points to a merged CA bundle (system CA + sandbox ingress CA), otherwise the handshake reports UnknownIssuer |

Merge the CA bundle:

```bash
cat /etc/ssl/certs/ca-certificates.crt /data/oka-ca.pem > /data/e2b_ca_bundle.pem
```

### Core implementation

The plugin maps each rollout to "claim sandbox -> inject -> execute -> judge completion -> release", processing concurrently to match pool capacity:

```python
def run_rollout(r, pool):
    rid = r["rollout_id"]
    sbx = Sandbox.create(template=pool, metadata={"rollout_id": rid}, ...)
    try:
        gw("PATCH", f"/api/rollouts/{rid}", {"status": {"state": "running"}})
        sbx.files.write("/tmp/agl_env.sh", envfile)   # AGL_* and task params injected via file (mode 600)
        sbx.commands.run(DEPS, user="root", ...)       # install harness deps
        handle = sbx.commands.run(harness_cmd, background=True, user="root", ...)
        result = handle.wait()                         # collect exit code to judge completion
        gw("PATCH", f"/api/rollouts/{rid}",
           {"status": {"state": "succeeded" if result.exit_code == 0 else "failed"}})
    finally:
        sbx.kill()                                     # explicit release, also on failure paths

# Main loop: ThreadPoolExecutor(max_workers=workers) submits each queuing rollout concurrently;
# workers matches pool capacity; once patched to running it leaves queuing, so the next poll does not resubmit.
```

The full runnable implementation (trajectory-level deadline, PATH fix, error handling, and the concurrent main loop) is in `plugin/oka_reconciler.py`.

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `ThreadPoolExecutor` concurrency | **Must be concurrent with workers matching pool capacity.** Serial processing makes rollouts queue past the trainer's `rollout_timeout_seconds`; timed-out samples get reward 0, the group loses variance, and the gradient collapses to zero |
| `template=pool` | The pool name is passed explicitly via the template parameter (a pool name is not an E2B template; `Template.exists` returns False, and the image route would wrongly trigger a build) |
| Env via `files.write` | `create(envs=)` writes values verbatim into the Sandbox CR annotation; the gateway key etc. are injected via a file (mode 600), not into annotations |
| `GW_AGENT` uses the real gateway address | Inside the sandbox `127.0.0.1` points to the sandbox itself; the injected gateway address must be one the sandbox can reach |
| `background=True` + `handle.wait()` | Long rollouts use a background command + wait to collect the exit code; foreground run is bounded by SDK/gateway timeouts, and background output callbacks are ignored so wait must collect |
| `export PATH=/opt/venv/bin:$PATH` | The root session of `commands.run` does not carry the image venv on PATH; bare-name subprocesses in the harness (e.g. the MCP calculator uses `python`) would launch the system interpreter, so prepend PATH explicitly |
| Trajectory-level `deadline` | The total deadline covers dep install + execution; on expiry kill the sandbox rather than just the command; `finally` releases explicitly |
| `metadata` carries rollout_id | For execution evidence and leak patrols (delete over-age unowned sandboxes by prefix) |

For more, see [OpenKruise Agents Architecture](https://openkruise.io/kruiseagents/architecture).

---

## 4. Start Training

### Deploy the gateway and controller

The gateway (agl-server) and controller deploy on the CPU side. The gateway's default proxy model name must equal the model name the trainer registers:

```bash
agl-server port=8181 'key=${oc.env:AGL_KEY}' \
  default_proxy.model_name=/data/models/Qwen2.5-0.5B-Instruct
```

The controller has two placements: the native-Job baseline uses an in-cluster Pod (a dedicated ServiceAccount with only the necessary batch/jobs verbs); the OKA-sandbox route uses the independent plugin process from Section 3. Choose only one to consume rollouts, to avoid contention.

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `key=${oc.env:AGL_KEY}` | The gateway key is passed via an environment-variable resolver; zero keys in process arguments |
| `default_proxy.model_name` | Must equal the trainer's `--model` path (when the harness uses `model="auto"`, the gateway resolves it to this name) |
| Single-process gateway | Gateway state is all in-memory and single-process; a restart loses in-flight rollouts; smoke tests accept re-runs, long training adds process supervision |

### calc_x training configuration

Single-card smoke training (full script in References):

```bash
PYTORCH_ALLOC_CONF=expandable_segments:True \
.venv/bin/python examples/calc_x/train_calc_agent.py \
  --train-file /data/calcx/train.parquet --val-file /data/calcx/test.parquet \
  --model /data/models/Qwen2.5-0.5B-Instruct \
  --agl-base-url http://<gateway-address>:8181 \
  'agentlightning.agl_key=${oc.env:AGL_KEY}' \
  agentlightning.rollout_timeout_seconds=300 \
  data.train_batch_size=4 data.max_prompt_length=512 data.max_response_length=256 \
  actor_rollout_ref.rollout.n=2 \
  actor_rollout_ref.rollout.gpu_memory_utilization=0.25 \
  actor_rollout_ref.rollout.max_model_len=768 \
  actor_rollout_ref.rollout.max_num_seqs=8 \
  actor_rollout_ref.actor.ppo_mini_batch_size=2 \
  actor_rollout_ref.actor.fsdp_config.param_offload=False \
  actor_rollout_ref.actor.fsdp_config.optimizer_offload=False \
  actor_rollout_ref.ref.fsdp_config.param_offload=False \
  actor_rollout_ref.actor.checkpoint.save_contents=[hf_model] \
  trainer.n_gpus_per_node=1 trainer.nnodes=1 \
  'trainer.logger=[console]' trainer.total_training_steps=3 \
  trainer.resume_mode=disable trainer.save_freq=1 \
  trainer.default_local_dir=/data/ckpt
```

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `agentlightning.agl_key=${oc.env:AGL_KEY}` | The trainer key is passed via an environment-variable resolver; zero keys in process arguments |
| `fsdp_config.*offload=False` | The single-card example keeps model and optimizer on GPU to avoid CPU memory overflow |
| `rollout.gpu_memory_utilization=0.25` | Leaves GPU memory for training weights, coexisting with vLLM |
| `rollout.max_num_seqs=8` | Limits sampling concurrency to avoid vLLM warm-up memory peaks |
| `rollout.max_model_len=768` | Must be ≥ prompt + response length sum |
| `trainer.resume_mode=disable` | With a persisted checkpoint directory, auto-resume loads an existing checkpoint, decides training is already complete, and skips all steps; one-shot smoke tests must explicitly disable it |
| `checkpoint.save_contents=[hf_model]` | Saves HuggingFace-format weights for easy reload verification |

### Verify an effective update

After training, confirm parameters were actually updated in three steps:

1. **Optimization step and gradient**: the training log contains `training/global_step` and a non-zero `actor/grad_norm`, non-zero at every step.
2. **Weight difference**: compare base-model and checkpoint weights tensor by tensor, confirming non-zero change across all tensors.
3. **Reload and generate**: load the checkpoint weights and generate once, confirming no missing keys and normal output.

```python
from safetensors.torch import load_file
import glob
def load(d):
    t = {}
    for f in glob.glob(d + "/*.safetensors"): t.update(load_file(f))
    return t
base, ck = load("/data/models/Qwen2.5-0.5B-Instruct"), load("/data/ckpt/global_step_3/actor/huggingface")
common = set(base) & set(ck)
changed = sum(1 for k in common if base[k].shape == ck[k].shape and (base[k].float()-ck[k].float()).abs().max() > 0)
print("changed tensors:", changed, "/", len(common))
```

**Expected output**: `changed tensors` equals the total number of common tensors (all tensors changed).

### Verify rollouts execute in sandboxes

When rollouts execute through OKA sandboxes, the training log shows `AglRolloutManager: completed=N/N succeeded=N failed=0`, and each rollout carries a trajectory and reward (`n_rollouts_w_trace`, `n_rollouts_w_reward` equal the rollout count). The controller records the sandbox hostname and network IP as execution evidence and releases the sandbox explicitly afterward. `rollout_queue_wait_s/mean` should be far below `rollout_timeout_seconds` (queue wait is minimal when concurrency matches pool capacity).

For more, see [Agent Lightning Documentation](https://github.com/microsoft/agent-lightning/tree/main/docs).

---

## 5. Advanced Usage

### Egress control and credential injection

The harness inside the sandbox only needs to reach the gateway and the dependency-install mirror. Egress control limits sandbox destinations to necessary targets, narrowing the reward-hacking surface.

Egress control is declared with an `agents.kruise.io` group `TrafficPolicy`, requiring the `traffic-proxy` runtime and Helm `agentio.enabled=true`. It is an **allowlist model**: once a sandbox is selected, unlisted targets are denied by default, DNS must be explicitly allowed, and targets to allow come before the reject rule. The example below allows DNS, the gateway, and the mirror, and rejects other egress:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: TrafficPolicy
metadata:
  name: rl-agent-egress
spec:
  priority: 100
  selector:
    matchLabels:
      app: rl-agent
  egress:
    rules:
    - action: allow
      to:
      - service: {name: kube-dns, namespace: kube-system}
    - action: allow
      to:
      - service: {name: agl-gateway, namespace: default}
    - action: allow
      to:
      - cidr: <mirror-cidr>
    - action: reject
      to:
      - cidr: 0.0.0.0/0
  ingress:
    rules:
    - action: allow
      from:
      - service: {name: sandbox-gateway, namespace: sandbox-system}
      - service: {name: sandbox-manager, namespace: sandbox-system}
      - service: {name: sandbox-controller-manager-webhook-service, namespace: sandbox-system}
    - action: reject
      from:
      - cidr: 0.0.0.0/0
```

If a harness tool genuinely needs an external API (e.g. a retrieval service or private knowledge base), credential injection lets the sandbox call it without holding the real key: the sandbox holds only a placeholder key, and the egress gateway swaps the request header for the real key by domain. Credential injection is declared with a `SecurityProfile`, selecting sandboxes by label and matching targets by domain:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: retrieval-inject
spec:
  selector:
    matchLabels:
      inject-retrieval-key: "true"
  rules:
  - name: inject-retrieval-key
    match:
    - domains: ["<retrieval-service-domain>"]
      schemes: ["https"]
    actions:
      tokenTransformation:
        type: ApiKey
        apiKey:
          targetHeaders:
            names: ["authorization"]
          value:
            template: "Bearer {{ .Token }}"
        credentialRef:
          secret:
            name: retrieval-api-key
            namespace: <egress-proxy-system-namespace>   # real key in a Secret, not in the sandbox
        failStrategy: Block
```

**Key Configuration Parameters**

| Config | Description |
|---|---|
| `credentialRef.secret.namespace` | The Secret must live in the egress-proxy (EPE) system namespace; placing it in a business namespace yields 403 `credential unavailable` |
| `AGL_KEY` in the sandbox | It is the gateway's single key, not a model key, so it may enter the sandbox; but it propagates to harness subprocesses, so scenarios where the model writes bash need per-rollout isolation |
| `failStrategy: Block` | Blocks the request when the credential is unavailable, avoiding placeholder leakage |

After labeling the pool `inject-retrieval-key: "true"`, the sandbox requests the target API with a placeholder key and the egress gateway swaps the header for the real key from the Secret — the echoed Authorization is the real key, not the placeholder, proving the credential is injected by the gateway rather than held by the sandbox. For more, see [Credential Injection](https://openkruise.io/kruiseagents/user-manuals/security/credential-injection) and [Egress Control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control).

### Persistent disk

The pause strategy on this path is `Stop`: pause releases compute and wake rebuilds the Pod; **the sandbox default filesystem (rootfs) is not retained, only mounted-volume data is**. So a persistent disk is the only way to retain state across pause — the GPU training stack, datasets, and checkpoints must live on mounted volumes, not rootfs.

The `volumeClaimTemplates` in Section 2 already mounts a persistent disk per sandbox at `/mnt/pvcdata`. Two permission pitfalls:

- **`fsGroup` is required**: the in-sandbox execution identity is non-root (code-interpreter is uid 1000); without `fsGroup` the mount point looks normal but writes fail with `Permission denied`.
- **Subdirectories need explicit `chmod 2775`**: `fsGroup` only makes the mount point itself writable; subdirectories created by root inherit setgid but mode 2755 (no group-write bit), so the non-root identity still cannot write. Run `chmod 2775 <workspace>` on the same line as directory creation.

Write a marker file to the mounted volume and another to rootfs (`/tmp`) inside the sandbox, then `pause()` and `Sandbox.connect()` to wake — the disk marker reads back intact, the rootfs marker is gone. Installing the GPU training stack onto the mounted volume means an idempotent check skips compilation after node rebuilds, restoring in minutes on the next run.

### Auto pause and wake-on-traffic

Rollout idle windows can auto-pause sandboxes to release compute, waking on the next claim's traffic. Declare timeout pause and auto wake when creating a sandbox:

```python
s = Sandbox.create(template="rl-agent", timeout=60,
                   lifecycle={"on_timeout": "pause", "auto_resume": True})
```

After idle exceeds `timeout` the sandbox auto-pauses; the next command request triggers wake (the gateway needs `enable-wake-on-traffic`).

**Note**: wake on this path **rebuilds the Pod** — what resumes is the session and sandbox identity; rootfs and its processes are not retained, and the workspace is empty. Data to retain across pause must live on mounted volumes (see above). A command sent immediately after turning Paused may be quickly rejected (503); the client must wait and retry. You can also pause and wake manually:

```python
s.pause()                          # pause (Stop), release compute
s = Sandbox.connect(s.sandbox_id)  # wake, rebuild Pod, disk data retained
```

For more, see [Auto Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume).

### Concurrency and group consistency

When rollouts claim concurrently, pool capacity must be ≥ concurrency. With stock, claims are sub-second; an empty pool triggers cold creation with much higher latency. Set `replicas` per rollout concurrency, and scale to 0 after training.

When GRPO samples multiple trajectories for the same task, the group's initial state must be consistent. The calc_x environment is stateless (calculator tool), so the same image + pinned deps achieves group consistency; tasks with heavy per-task preparation (e.g. a per-instance repo) need a deterministic initialization script to make the group's initial state byte-identical.

---

## 6. Best Practices

1. **Split the three sides**: GPU side runs trainer and inference, CPU side runs gateway and controller, the sandbox runs only the complete harness; the sandbox is zero-inbound, outbound-only, and real model keys never enter it.
2. **Controller concurrency matches pool capacity**: rollout execution must be concurrent with workers ≥ pool capacity; serial processing lets queue wait consume the rollout timeout budget, surfacing as the subtle "all rollouts succeed but the training gradient is zero" failure. Judge by both `rollout_queue_wait` and per-step `grad_norm`.
3. **Trajectory-level deadline + explicit release**: the deadline covers dep install and execution; on expiry kill the sandbox; `finally` releases explicitly, including failure paths.
4. **Env via file injection**: `create(envs=)` lands verbatim in CR annotations; inject the gateway key etc. via `files.write` (mode 600); use a real reachable gateway address inside the sandbox, not 127.0.0.1.
5. **Prepend PATH for bare-name subprocesses**: the root session of `commands.run` lacks the image venv on PATH; bare-name subprocesses in the harness need explicit `export PATH=/opt/venv/bin:$PATH`.
6. **Pin dependencies to a compatible set in one pass**: stacking frameworks lets a later installer's pins break an earlier installer's compiled-extension ABI; pin numpy/ml_dtypes/pyarrow/transformers/datasets as a mutually compatible chain (see Section 1), running the tool stage after the stack stage.
7. **Size compile parallelism by memory**: a single flash-attn nvcc peaks high; set `MAX_JOBS` by "per-process peak × parallelism + system headroom", and leave ≥ 20% system headroom in the Pod memory limit so compile-time pressure does not take down kubelet.
8. **GPU stack on a persistent disk + idempotent setup**: persist expensive compile artifacts so node rebuilds need no recompile; one-shot smoke tests explicitly `resume_mode=disable` to avoid persisted checkpoints triggering auto-resume that silently skips training.
9. **Single card: disable CPU offload, leave memory headroom**: keep small-model weights and optimizer on GPU; `gpu_memory_utilization` 0.25, small `max_num_seqs`, `max_model_len` ≥ prompt + response sum.
10. **State on a persistent disk**: pause on this path keeps only disk data; datasets, checkpoints, and tool deps must live on mounted volumes; `fsGroup` required, subdirectories explicitly `chmod 2775`.
11. **Egress control narrows the hacking surface**: allowlist only the gateway and necessary mirrors; when a tool genuinely needs an external API, the real key lives in a Secret injected by the egress gateway, with only a placeholder in the sandbox.
12. **Pool capacity matches concurrency, scale to 0 when done**: `replicas` ≥ concurrent rollouts; scale to 0 after training to stop cost.
13. **Three-step verification of an effective update**: per-step non-zero gradient, all-tensor weight difference, and checkpoint reload generation — all three together confirm parameters were effectively updated.
14. **Pin SDK and framework versions**: the example pins `e2b==2.50.0` (v1 API compatibility), `agentlightning==1.0.4`, verl 0.8.0; pin versions in production, do not chase a drifting latest.

---

## 7. References

| Topic | Link | Sections |
|---|---|---|
| OpenKruise Agents Architecture | https://openkruise.io/kruiseagents/architecture | 0, 3 |
| OpenKruise Agents Core Concepts | https://openkruise.io/kruiseagents/core-concept | 0, 2 |
| OpenKruise Agents Installation | https://openkruise.io/kruiseagents/installation | 1 |
| Self-Signed Certificate Configuration | https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert | 1 |
| Auto Pause and Resume | https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume | 5 |
| Persistent Disk (volumeClaimTemplates) | https://openkruise.io/kruiseagents/user-manuals/volume-claim-template | 2, 5 |
| Credential Injection | https://openkruise.io/kruiseagents/user-manuals/security/credential-injection | 5 |
| Egress Control | https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control | 5 |
| Agent Lightning repository | https://github.com/microsoft/agent-lightning | 0, 1, 4 |
| Agent Lightning Installation | https://github.com/microsoft/agent-lightning/blob/main/docs/00-installation.md | 1 |
| Agent Lightning Examples | https://github.com/microsoft/agent-lightning/tree/main/docs | 4 |
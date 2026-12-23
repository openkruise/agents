# Running verl Tool Execution in a Sandbox

This example shows how to use [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) to provide an isolated tool-execution environment for [verl](https://github.com/volcengine/verl) reinforcement-learning training. The trainer and model inference run on the GPU side; code and tool calls the model generates during rollout execute inside sandboxes, and the reward signal flows back to the trainer to update model parameters.

## 0. Basic Concepts

### verl and agentic RL

`verl` is an open-source reinforcement-learning training framework for large models, supporting algorithms such as PPO and GRPO together with multi-turn tool calling (agentic RL). During training the model repeatedly "solves problems": it reads a task, generates an answer or a tool call, receives feedback, and updates its parameters accordingly.

The key to agentic RL is that **model-generated code must actually be executed**, rather than letting the model "imagine" the result. This calls for an isolated execution environment: model-generated code is untrusted — it may loop forever, reach out to external networks, or corrupt files — so it must run in a separate sandbox.

### Deployment architecture of training and execution

Sandboxes provide only CPU and memory, not GPU. The training pipeline therefore naturally splits into two sides:

| Side | What runs | Resources |
|---|---|---|
| GPU side (outside sandbox) | Trainer (updates parameters), rollout inference engine (vLLM/SGLang generation) | GPU |
| Execution environment (inside sandbox) | Model-generated code, tool commands, verifier code | CPU + memory |

In this example the trainer runs on the GPU side and claims sandboxes from a pre-warmed pool through the E2B-compatible interface to execute tools and verifiers. The model and sandbox-platform API keys stay on the trainer side; no real credentials are stored inside the sandbox.

```text
┌─────────────────────────────────┐               ┌─────────────────────────────────┐
│  GPU side (outside sandbox)     │               │  Execution env (OKA sandbox)    │
│                                 │  E2B-compat   │                                 │
│  Trainer (updates parameters)   │◄─────────────►│  Model-generated code / tools   │
│  Rollout engine (vLLM/SGLang)   │  claim / run  │  Verifier (checks answers)      │
│  Model weights / optimizer      │  / results    │                                 │
│  Model & platform API keys      │               │  CPU + memory, no real creds    │
└─────────────────────────────────┘               └─────────────────────────────────┘
```

### Execution model

verl's agent loop drives tool calling in multiple turns: the model generates a tool call → the tool executes in the sandbox → the result returns to the model → the model continues. This example registers a `run_code` tool with `@function_tool` to send model-generated Python code into the sandbox for execution; the verifier also runs inside the sandbox, ensuring that "the basis for verification cannot be tampered with by the model".

| Content | Location |
|---|---|
| Model-generated code, tool commands, verifier code | Sandbox |
| Trainer, model weights, optimizer state, model & platform API keys | GPU-side trainer |

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/kruiseagents/architecture) is the OpenKruise community's open-source sandbox lifecycle-management component. It provides declarative sandbox orchestration (CRDs such as SandboxSet / Sandbox / SandboxClaim) and an E2B-compatible northbound interface, giving each Sandbox an isolated execution environment on ordinary Kubernetes nodes, covering compute, network, and storage isolation. This example uses several of its capabilities:

| Capability | Purpose |
|---|---|
| Pre-warmed pool (SandboxSet) | Keeps idle sandboxes ready so concurrent rollout claims are served in hundreds of milliseconds |
| E2B-compatible interface | The trainer claims sandboxes, runs commands, and reads/writes files through the E2B SDK |
| Egress control and credential injection | An egress allowlist restricts sandbox destinations, narrowing the reward-hacking surface; when a tool genuinely needs an external API, the egress gateway injects credentials on demand so no real key lives in the sandbox |
| Independent disk persistence | Datasets, checkpoints, and tool dependencies live on an independent disk. Pause preserves only disk data — this is the only way to retain state across pause |
| Auto-pause and wake-on-traffic | Sandboxes auto-pause during idle rollout windows to release compute, and the next claim's traffic wakes them automatically |

See [OpenKruise Agents core concepts](https://openkruise.io/kruiseagents/core-concept) for more.

---

## 1. Prerequisites

### Cluster and components

You need a Kubernetes cluster with OpenKruise Agents installed (open-source Helm), plus a GPU node for the trainer. The GPU must meet the training image's CUDA requirement (Compute Capability ≥ 8.0, e.g. A10); a single card with 24GiB of VRAM is enough to run a 0.5B-model smoke training. Label the GPU node (e.g. `workload=rl-training`) so the training Pod schedules onto it via nodeSelector.

Install OpenKruise Agents (the Sandbox Controller must be installed before the Sandbox Manager, since it provides the CRDs the latter needs):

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

| Parameter | Description |
|---|---|
| `e2b.domain` | E2B protocol domain; the Ingress creates routes for `api.<domain>`, `*.<domain>`, and `<domain>` |
| `e2b.adminApiKey` | E2B admin API key; the trainer claims sandboxes with it |
| `ingress.className` | Ingress controller class name (e.g. `nginx`); set it to match your cluster's Ingress implementation |
| `agentio.enabled=true` | Enables the egress-control and credential-injection data plane (disabled by default); used in section 5 |

Do not use server-side apply (`--server-side`) for these two charts: the controller maintains the webhook `template` annotation at runtime under its own field manager, and SSA causes a field-ownership conflict. See [OpenKruise Agents installation](https://openkruise.io/kruiseagents/installation) for more.

### Domain certificate and ingress

The sandbox E2B entry is exposed through a standard Ingress: `api.<domain>` routes to the Sandbox Manager (control plane), while `<domain>` and `*.<domain>` route to the Sandbox Gateway (data plane). Install ingress-nginx and cert-manager, and issue a certificate for the domain.

The training Pod accesses sandboxes through this domain and must trust the ingress certificate — merge the ingress CA into the training Pod's trust bundle (see section 3). For a self-signed certificate, see [self-signed certificate configuration](https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert).

### Training image and model

The official verl image is on Docker Hub (`verlai/verl:vllm017.latest`, including vLLM and CUDA). If the cluster cannot reach Docker Hub directly, first mirror the image to a registry the cluster can access, then reference the mirrored address in the training Pod.

Download the model from HuggingFace:

```python
from huggingface_hub import snapshot_download
model_path = snapshot_download("Qwen/Qwen2.5-0.5B-Instruct", cache_dir="/data/model")
```

Preprocess the GSM8K dataset into verl's standard parquet (`prompt` / `reward_model.ground_truth` / `extra_info`); a small number of training samples is enough for a smoke run.

---

## 2. Deploying the Tool Execution Pre-warmed Pool

The tool-execution sandbox uses the `code-interpreter` image (with Python and bash). Deploy a SandboxSet pre-warmed pool:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: rl-tools
  namespace: default
spec:
  replicas: 2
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
        storageClassName: <disk-storageclass>
        resources:
          requests:
            storage: 20Gi
  template:
    metadata:
      labels:
        app: rl-tools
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

`code-interpreter` uses the official E2B image `e2bdev/code-interpreter:latest` (Docker Hub). If the cluster cannot reach Docker Hub directly, first mirror the image to a registry the cluster can access, then replace the `image` field.

Verify the deployment:

```bash
kubectl get sandboxset rl-tools
kubectl get sandboxes -l app=rl-tools
```

**Expected output**: the SandboxSet's available replicas equal `replicas`, and the sandboxes are `Running`.

**Key Configuration Parameters**

| Parameter | Description |
|---|---|
| `runtimes: agent-runtime` | Enables the E2B-compatible interface (commands/files); without it tool execution is unavailable |
| `runtimes: traffic-proxy` | Enables the egress-control and credential-injection data plane (requires Helm `agentio.enabled=true`) |
| `pauseStrategy: Stop` | Pause releases compute and rebuilds the Pod, preserving only disk data (see section 5) |
| `volumeClaimTemplates` + `fsGroup` | An independent disk retains data across pause; `fsGroup` lets the non-root execution identity inside the sandbox write to the mount point |
| `replicas` | Pre-warmed pool capacity; recommended ≥ the rollout concurrent-claim count |

---

## 3. Connecting the Trainer to Sandboxes

### E2B wiring

Inside the training Pod, connect to sandboxes through the E2B SDK. Install the SDK and configure the domain, credentials, and CA:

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

| Parameter | Description |
|---|---|
| `e2b==2.50.0` | This example pins the version to stay compatible with the v1 API |
| `E2B_API_KEY` | Read from a cluster Secret into the trainer process; the trainer is the trusted control side, and no real key is placed in the sandbox |
| `SSL_CERT_FILE` | Points to a merged CA bundle (system CA + sandbox ingress CA); otherwise the handshake fails with UnknownIssuer |

Merge the CA bundle:

```bash
cat /etc/ssl/certs/ca-certificates.crt /data/oka-ca.pem > /data/e2b_ca_bundle.pem
```

Verify the connection:

```python
from e2b import Sandbox
s = Sandbox.create(template="rl-tools", timeout=120, request_timeout=120)
r = s.commands.run("echo sandbox-ok && python3 --version", timeout=30, user="user")
print(r.stdout)
s.kill()
```

**Expected output**: `sandbox-ok` and the Python version number.

### Registering the sandbox tool

Register a `run_code` tool with `@function_tool` to send model-generated code into the sandbox for execution:

```python
import os, shlex
os.environ["E2B_DOMAIN"] = "<your-e2b-domain>"
os.environ["E2B_API_KEY"] = open("/data/e2b_key").read().strip()
os.environ["SSL_CERT_FILE"] = "/data/e2b_ca_bundle.pem"
from e2b import Sandbox
from verl.tools.function_tool import function_tool

@function_tool
def run_code(code: str) -> str:
    """Execute Python code in an isolated sandbox and return its output.

    Args:
        code: The Python code to execute in the sandbox.
    """
    s = Sandbox.create(template="rl-tools", timeout=120, request_timeout=120)
    try:
        r = s.commands.run("python3 -c " + shlex.quote(code), timeout=30, user="user")
        return ((r.stdout or "") + (r.stderr or ""))[:500] or "(no output)"
    finally:
        s.kill()
```

The tool signature and Google-style docstring are automatically inferred into an OpenAI tool schema and injected into the model prompt.

### Running the verifier in the sandbox

The custom reward function `compute_score` runs verifier code inside the sandbox, so the basis for verification cannot be tampered with by the model:

```python
def compute_score(data_source, solution_str, ground_truth, extra_info=None, **kwargs):
    s = str(solution_str); gt = str(ground_truth)
    sb = Sandbox.create(template="rl-tools", timeout=120, request_timeout=120)
    try:
        code = "ans=%r; resp=%r; print('MATCH' if ans in resp else 'NOMATCH')" % (gt, s[:1000])
        r = sb.commands.run("python3 -c " + shlex.quote(code), timeout=30, user="user")
        result = (r.stdout or "").strip()
    finally:
        sb.kill()
    return 1.0 if result == "MATCH" else 0.0
```

See [OpenKruise Agents architecture](https://openkruise.io/kruiseagents/architecture) for more.

---

## 4. Launching Training

### GRPO training configuration

Key configuration for single-card smoke training (full script in the references):

```bash
PYTORCH_ALLOC_CONF=expandable_segments:True python3 -m verl.trainer.main_ppo \
  algorithm.adv_estimator=grpo \
  custom_reward_function.path=/data/reward.py custom_reward_function.name=compute_score \
  data.train_files=/data/gsm8k/train.parquet data.val_files=/data/gsm8k/test.parquet \
  data.train_batch_size=4 data.max_prompt_length=256 data.max_response_length=256 \
  actor_rollout_ref.model.path=$MODEL_PATH \
  actor_rollout_ref.actor.fsdp_config.param_offload=False \
  actor_rollout_ref.actor.fsdp_config.optimizer_offload=False \
  actor_rollout_ref.actor.checkpoint.save_contents=["hf_model"] \
  actor_rollout_ref.rollout.name=vllm \
  actor_rollout_ref.rollout.gpu_memory_utilization=0.25 \
  actor_rollout_ref.rollout.max_model_len=512 \
  actor_rollout_ref.rollout.max_num_seqs=8 \
  actor_rollout_ref.rollout.n=2 \
  actor_rollout_ref.rollout.multi_turn.enable=True \
  actor_rollout_ref.rollout.agent.default_agent_loop=tool_agent \
  actor_rollout_ref.rollout.multi_turn.function_tool_path=/data/sandbox_tool.py \
  actor_rollout_ref.rollout.multi_turn.max_assistant_turns=3 \
  transfer_queue.enable=False \
  trainer.n_gpus_per_node=1 trainer.nnodes=1 \
  trainer.total_training_steps=2 trainer.save_freq=1 \
  trainer.default_local_dir=/data/ckpt
```

**Key Configuration Parameters**

| Parameter | Description |
|---|---|
| `agent.default_agent_loop=tool_agent` | **The key to enabling multi-turn tool calling.** The default `single_turn_agent` does not call tools; setting `multi_turn.enable=True` alone is not enough |
| `multi_turn.function_tool_path` | Points to the `run_code` tool file from section 3 |
| `fsdp_config.param_offload=False` | The single-card example keeps the model and optimizer on the GPU to avoid exceeding CPU memory |
| `rollout.gpu_memory_utilization=0.25` | Leaves VRAM for training weights to coexist with vLLM |
| `rollout.max_num_seqs=8` | Limits sampling concurrency to avoid an excessive VRAM peak during vLLM warmup |
| `transfer_queue.enable=False` | This example uses the verl 0.8.0 classic trainer |
| `checkpoint.save_contents=["hf_model"]` | Saves weights in HuggingFace format for easy reload verification |

### Verifying an effective update

After training, confirm in three steps that the parameters were actually updated:

1. **Optimization step and gradient**: the training log contains `training/global_step` and a non-zero `actor/grad_norm`.
2. **Weight difference**: compare base-model and checkpoint weights tensor by tensor, confirming non-zero changes.
3. **Reload and generate**: load the checkpoint weights and run one generation, confirming no missing keys and normal output.

```python
from safetensors.torch import load_file
import glob
def load(d):
    t = {}
    for f in glob.glob(d + "/*.safetensors"): t.update(load_file(f))
    return t
base, ck = load(MODEL_PATH), load("/data/ckpt/global_step_2/actor/huggingface")
changed = sum(1 for k in set(base) & set(ck)
              if base[k].shape == ck[k].shape and (base[k].float() - ck[k].float()).abs().max() > 0)
print("changed tensors:", changed)
```

**Expected output**: `changed tensors` greater than 0.

### Verifying tool execution in the sandbox

When multi-turn tool calling is active, the training log's `num_turns/mean` is greater than 2, and the `run_code` tool executes model-generated code inside the sandbox. You can log execution details (sandbox ID + code + output) inside the tool as execution evidence.

See the [verl documentation](https://verl.readthedocs.io/) for more.

---

## 5. Advanced Usage

### Egress control and credential injection

Model-generated code runs inside the sandbox and may try to look up answers online or call external services to inflate scores. Egress control restricts sandbox egress to necessary destinations, narrowing the reward-hacking surface.

Egress control is declared with a `TrafficPolicy` in the `agents.kruise.io` group, and requires the `traffic-proxy` runtime and Helm `agentio.enabled=true`. It is an **allowlist model**: once a sandbox is selected, destinations not listed are rejected by default, DNS must be explicitly allowed, and destinations to allow come before the reject rule. The example below allows only DNS and rejects all other egress:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: TrafficPolicy
metadata:
  name: rl-tools-egress
spec:
  selector:
    matchLabels:
      app: rl-tools
  egress:
    rules:
    - action: allow
      to:
      - service: {name: kube-dns, namespace: kube-system}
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

Measured comparison: without the reject rule the sandbox can reach an external API (HTTP 200); after applying the policy above the same request's connection is blocked (curl exit code 35, no HTTP response).

If a tool or verifier genuinely needs an external API (such as a retrieval service or private knowledge base), credential injection lets the sandbox call the external service without holding the real key: only a placeholder key lives in the sandbox, and the egress gateway replaces the request header with the real key by domain, so model-generated code still reads the placeholder value. Credential injection is declared with a `SecurityProfile`, selecting sandboxes by label and matching targets by domain:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: retrieval-inject
spec:
  selector:
    matchLabels:
      inject-retrieval-key: "true"   # select sandboxes that need injection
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
            namespace: <egress-proxy-system-namespace>   # real key stored in Secret, never in sandbox
        failStrategy: Block
```

**Key Configuration Parameters**

| Parameter | Description |
|---|---|
| `credentialRef.secret.namespace` | The Secret must live in the egress-proxy (EPE) system namespace; placing it in a business namespace yields 403 `credential unavailable` |
| `tokenTransformation.type: ApiKey` | Injects an API key; the real key is stored in a Secret, and only a placeholder lives in the sandbox |
| `failStrategy: Block` | Blocks the request when the credential cannot be fetched, preventing the placeholder from leaking out |

After labeling the sandbox pool with `inject-retrieval-key: "true"`, a request from the sandbox using a placeholder key has its header replaced by the egress gateway with the real key from the Secret — in measurement the echoed Authorization is already the real key rather than the placeholder, proving the credential is injected by the gateway rather than held by the sandbox. See [credential injection](https://openkruise.io/kruiseagents/user-manuals/security/credential-injection) and [traffic access control](https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control) for more.

### Independent disk persistence

The pause strategy on the neutral path is `Stop`: pause releases compute and wake rebuilds the Pod, so **the sandbox's default filesystem (rootfs) is not preserved — only data on mounted volumes survives**. An independent disk is therefore the only way to retain state across pause: datasets, checkpoints, and tool dependencies must all live on mounted volumes, not on the rootfs.

The `volumeClaimTemplates` in section 2 already mounts an independent disk to `/mnt/pvcdata` for each sandbox. Two permission pitfalls:

- **`fsGroup` is required**: the execution identity inside the sandbox is non-root (uid 1000 for code-interpreter). Without `fsGroup`, the mount point looks normal but writes fail with `Permission denied`.
- **Subdirectories need an explicit `chmod 2775`**: `fsGroup` only guarantees the mount point itself is writable; subdirectories created by the container as root inherit setgid but have mode 2755 (no group-write bit), so the non-root execution identity still cannot write into them. Add an explicit `chmod 2775 <workspace>` on the same line that creates the directory (idempotent, like `mkdir -p`).

Measured: writing a marker file to `/mnt/pvcdata` and another to the rootfs (`/tmp`) inside the sandbox, then `pause()` followed by `Sandbox.connect()` to wake — the disk marker reads back intact while the rootfs marker is gone. To share one dataset across multiple sandboxes, use `ReadWriteMany` shared storage such as NFS, with each sandbox mounting the same volume.

### Auto-pause and wake-on-traffic

During idle rollout windows, sandboxes can auto-pause to release compute, and the next claim's traffic wakes them automatically. Declare timeout-pause and auto-wake when creating the sandbox:

```python
s = Sandbox.create(
    template="rl-tools",
    timeout=60,                     # auto-pause after 60s idle
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

After idling beyond `timeout`, the sandbox auto-pauses; the next command request triggers wake (the gateway must have `enable-wake-on-traffic` enabled). Measured: created with `timeout=60` and left idle for 75s, the first `commands.run` wakes it successfully, and the marker written to disk before pause is intact.

**Note**: wake on the neutral path **rebuilds the Pod** — what continues is the session and sandbox identity; the rootfs and its processes are not preserved, and the workspace is empty. Data that must survive pause has to live on mounted volumes (see the previous section). You can also pause and wake manually:

```python
s.pause()                          # pause (Stop), release compute
s = Sandbox.connect(s.sandbox_id)  # wake, rebuild Pod, disk data preserved
```

See [auto-pause and resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume) for more.

### Concurrent provisioning

For concurrent rollout claims, the pre-warmed pool capacity must be ≥ the concurrency. Claims are served in hundreds of milliseconds when the pool has stock; an empty pool triggers cold creation, where latency rises sharply. Set `replicas` to match the rollout concurrency, and scale to 0 when training ends.

---

## 6. Best Practices

1. **Split training from execution**: run the trainer and inference on the GPU side; the sandbox runs only model-generated code and verifiers, with no real credentials inside.
2. **Switch the agent loop to enable tool calling**: set `agent.default_agent_loop=tool_agent`; enabling `multi_turn.enable` alone is not enough to trigger tool calls.
3. **Disable CPU offload on a single card**: keep weights and the optimizer on the GPU for small models, avoiding container restarts from exceeding CPU memory.
4. **Leave VRAM headroom**: set `gpu_memory_utilization` to 0.25–0.4 and `max_num_seqs` to a small value, leaving room for training weights and vLLM warmup.
5. **Run verifiers in the sandbox**: verifier code executes in the sandbox, isolating the basis for verification from the model's execution surface and reducing the reward-hacking surface.
6. **Narrow the hacking surface with egress control**: use an egress allowlist to restrict sandbox access to necessary destinations, preventing model-generated code from going online to inflate scores; when a tool genuinely needs an external API, store the real key in a Secret and let the egress gateway inject it by domain, keeping only a placeholder in the sandbox.
7. **Put state on an independent disk**: pause on the neutral path preserves only disk data, so datasets, checkpoints, and tool dependencies must live on mounted volumes; `fsGroup` is required, and subdirectories need an explicit `chmod 2775`.
8. **Match pool capacity to concurrency**: `replicas` ≥ the rollout concurrent-claim count; scale to 0 when training ends to stop cost.
9. **Pin the SDK version**: the example pins `e2b==2.50.0` to stay compatible with the v1 API.
10. **Verify an effective update in three steps**: optimization step + gradient, weight difference, and reload generation — only when all three are present confirm the parameters were effectively updated.

---

## 7. References

| Topic | Link | Sections |
|---|---|---|
| OpenKruise Agents architecture | https://openkruise.io/kruiseagents/architecture | 0, 3 |
| OpenKruise Agents core concepts | https://openkruise.io/kruiseagents/core-concept | 0, 2 |
| OpenKruise Agents installation | https://openkruise.io/kruiseagents/installation | 1 |
| Self-signed certificate configuration | https://openkruise.io/kruiseagents/best-practices/use-self-signed-cert | 1 |
| Auto-pause and resume | https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume | 5 |
| Independent disk (volumeClaimTemplates) | https://openkruise.io/kruiseagents/user-manuals/volume-claim-template | 2, 5 |
| Credential injection | https://openkruise.io/kruiseagents/user-manuals/security/credential-injection | 5 |
| Traffic access control | https://openkruise.io/kruiseagents/user-manuals/security/traffic-access-control | 5 |
| verl documentation | https://verl.readthedocs.io/ | 4 |
| verl repository | https://github.com/volcengine/verl | 0 |
# 运行 verl 工具执行沙箱

该示例演示如何通过 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 为 [verl](https://github.com/volcengine/verl) 强化学习训练提供隔离的工具执行环境。训练器与模型推理运行在 GPU 侧，模型在 rollout 中生成的代码与工具调用在沙箱中执行，奖励信号回传训练器更新模型参数。

## 0. 基本概念

### verl 与 agentic RL

`verl` 是开源的大模型强化学习训练框架，支持 PPO、GRPO 等算法与多轮工具调用（agentic RL）。训练时模型反复"做题"：读取任务、生成回答或工具调用、拿到反馈、据此更新参数。

agentic RL 的关键在于**模型生成的代码必须真的被执行**，而不是靠模型"想象"结果。这就需要一个隔离的执行环境：模型生成的代码不可信，可能死循环、可能访问外部网络、可能破坏文件，必须在独立沙箱里运行。

### 训练与执行环境的部署架构

沙箱只提供 CPU+内存，不提供 GPU。因此训练链路天然分成两侧：

| 侧 | 跑什么 | 资源 |
|---|---|---|
| GPU 侧（沙箱外） | 训练器（更新参数）、rollout 推理引擎（vLLM/SGLang 生成） | GPU |
| 执行环境（沙箱内） | 模型生成的代码、工具命令、验证器代码 | CPU+内存 |

本文中，训练器在 GPU 侧，经 E2B 兼容接口从预热池认领沙箱执行工具与验证器。模型与沙箱平台的 API Key 留在训练器侧，沙箱内不存放真实凭据。

```text
┌────────────────────────────────┐                ┌────────────────────────────────┐
│  GPU 侧（沙箱外）                │                │ 执行环境（OpenKruise Agents 沙箱）│
│                                │   E2B 兼容接口   │                               │
│  训练器（更新模型参数）            │◄──────────────►│  模型生成的代码 / 工具命令        │
│  rollout 推理引擎（生成回答）      │   认领 / 执行   │  验证器（校验答案对错）           │
│  模型权重 / 优化器状态            │   / 回传结果     │                               │
│  模型与平台 API Key              │                │  CPU + 内存，无真实凭据          │
└────────────────────────────────┘                └────────────────────────────────┘
```

### 执行模型

verl 的 agent loop 以多轮方式驱动工具调用：模型生成工具调用 → 工具在沙箱执行 → 结果回传模型 → 模型继续。本文用 `@function_tool` 注册一个 `run_code` 工具，把模型生成的 Python 代码送进沙箱执行；验证器同样在沙箱中运行，保证"验证依据不被模型篡改"。

| 内容 | 落点 |
|---|---|
| 模型生成的代码、工具命令、验证器代码 | 沙箱 |
| 训练器、模型权重、优化器状态、模型与平台 API Key | GPU 侧训练器 |

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/zh/kruiseagents/architecture) 是 OpenKruise 社区开源的沙箱生命周期管理组件，提供声明式沙箱编排（SandboxSet / Sandbox / SandboxClaim 等 CRD）与 E2B 兼容北向接口，在普通 Kubernetes 节点上为每个 Sandbox 提供隔离的执行环境，覆盖计算、网络、存储隔离。本文用到它的多项能力：

| 能力 | 用途 |
|---|---|
| 预热池（SandboxSet） | 提前备好空闲沙箱，rollout 并发认领时百毫秒级供给 |
| E2B 兼容接口 | 训练器经 E2B SDK 认领沙箱、执行命令、读写文件 |
| 出网管控与凭据注入 | 出网白名单限制沙箱访问目标，收窄奖励作弊面；工具确需外部 API 时由出口网关按需注入凭据，沙箱内不放真实 key |
| 独立云盘持久化 | 数据集、检查点、工具依赖放独立云盘。休眠只保留云盘数据，这是跨休眠保留状态的唯一手段 |
| 自动休眠与流量唤醒 | rollout 空闲窗口自动休眠释放算力，下次认领流量自动唤醒 |

更多说明参见 [OpenKruise Agents 核心概念](https://openkruise.io/zh/kruiseagents/core-concept)。

---

## 1. 准备工作

### 集群与组件

你需要一个 Kubernetes 集群，安装 OpenKruise Agents（开源 Helm），并准备一个 GPU 节点用于训练器。GPU 须满足训练镜像的 CUDA 要求（Compute Capability ≥ 8.0，如 A10）；单卡示例选 24GiB 显存即可跑通 0.5B 模型的冒烟训练。给 GPU 节点打标签（如 `workload=rl-training`），训练 Pod 通过 nodeSelector 调度到该节点。

安装 OpenKruise Agents（Sandbox Controller 须先于 Sandbox Manager 安装，前者提供后者所需的 CRD）：

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system

helm install agents-sandbox-controller openkruise/agents-sandbox-controller \
  -n sandbox-system --version 0.6.0

helm install agents-sandbox-manager openkruise/agents-sandbox-manager \
  -n sandbox-system --version 0.6.0 \
  --set e2b.domain=<你的域名> \
  --set e2b.adminApiKey=<你的APIKey> \
  --set ingress.className=nginx \
  --set agentio.enabled=true
```

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `e2b.domain` | E2B 协议域名，Ingress 为 `api.<域名>`、`*.<域名>`、`<域名>` 创建路由 |
| `e2b.adminApiKey` | E2B 管理 API Key，训练器经它认领沙箱 |
| `ingress.className` | Ingress 控制器类名（如 `nginx`），按集群 Ingress 实现填写 |
| `agentio.enabled=true` | 启用出网管控与凭据注入数据面（默认关闭），第 5 章用到 |

不要对这两个 chart 使用 server-side apply（`--server-side`）：controller 运行时以自有字段管理器维护 webhook 的 `template` 注解，SSA 会引发字段所有权冲突。更多说明参见 [OpenKruise Agents 安装](https://openkruise.io/zh/kruiseagents/installation)。

### 域名证书与入口

沙箱 E2B 入口经标准 Ingress 暴露：`api.<域名>` 路由到 Sandbox Manager（控制面），`<域名>` 与 `*.<域名>` 路由到 Sandbox Gateway（数据面）。安装 ingress-nginx 与 cert-manager，为域名签发证书。

训练 Pod 经该域名访问沙箱，须信任入口证书——把入口 CA 并入训练 Pod 的信任 bundle（见第 3 章）。若用自签名证书，参见 [自签名证书配置](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)。

### 训练镜像与模型

verl 官方镜像在 Docker Hub（`verlai/verl:vllm017.latest`，含 vLLM 与 CUDA）。集群若无法直连 Docker Hub，先把镜像转存到集群可访问的镜像仓库，再在训练 Pod 中引用转存后的地址。

模型从 HuggingFace 下载：

```python
from huggingface_hub import snapshot_download
model_path = snapshot_download("Qwen/Qwen2.5-0.5B-Instruct", cache_dir="/data/model")
```

GSM8K 数据集预处理为 verl 标准 parquet（`prompt`/`reward_model.ground_truth`/`extra_info`），训练集取少量样本即可冒烟。

---

## 2. 部署工具执行预热池

工具执行沙箱用 `code-interpreter` 镜像（含 Python 与 bash）。部署一个 SandboxSet 预热池：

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
        storageClassName: <云盘StorageClass>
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

`code-interpreter` 用 E2B 官方镜像 `e2bdev/code-interpreter:latest`（Docker Hub）。集群若无法直连 Docker Hub，先把镜像转存到集群可访问的镜像仓库，再替换 `image` 字段。

验证部署：

```bash
kubectl get sandboxset rl-tools
kubectl get sandboxes -l app=rl-tools
```

**预期输出**：SandboxSet 可用副本数等于 `replicas`，沙箱 `Running`。

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `runtimes: agent-runtime` | 启用 E2B 兼容接口（commands/files），缺它则工具执行不可用 |
| `runtimes: traffic-proxy` | 启用出网管控与凭据注入数据面（需 Helm `agentio.enabled=true`） |
| `pauseStrategy: Stop` | 休眠释放算力、重建 Pod，只保留云盘数据（见第 5 章） |
| `volumeClaimTemplates` + `fsGroup` | 独立云盘跨休眠保留数据；`fsGroup` 让沙箱内非 root 执行身份可写挂载点 |
| `replicas` | 预热池容量，建议 ≥ rollout 并发认领数 |

---

## 3. 训练器接入沙箱

### E2B 接线

训练 Pod 内经 E2B SDK 连接沙箱。安装 SDK 并配置域名、凭据、CA：

```bash
pip install e2b==2.50.0
```

```python
import os
os.environ["E2B_DOMAIN"] = "<你的E2B域名>"
os.environ["E2B_API_KEY"] = open("/data/e2b_key").read().strip()
os.environ["SSL_CERT_FILE"] = "/data/e2b_ca_bundle.pem"
```

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `e2b==2.50.0` | 为保持与 v1 API 兼容，本文示例固定该版本 |
| `E2B_API_KEY` | 从集群 Secret 读入训练器进程；训练器是可信控制侧，沙箱内不放真实 key |
| `SSL_CERT_FILE` | 指向合并 CA bundle（系统 CA + 沙箱入口 CA），否则握手报 UnknownIssuer |

合并 CA bundle：

```bash
cat /etc/ssl/certs/ca-certificates.crt /data/oka-ca.pem > /data/e2b_ca_bundle.pem
```

验证连接：

```python
from e2b import Sandbox
s = Sandbox.create(template="rl-tools", timeout=120, request_timeout=120)
r = s.commands.run("echo sandbox-ok && python3 --version", timeout=30, user="user")
print(r.stdout)
s.kill()
```

**预期输出**：`sandbox-ok` 与 Python 版本号。

### 注册沙箱工具

用 `@function_tool` 注册 `run_code` 工具，把模型生成的代码送进沙箱执行：

```python
import os, shlex
os.environ["E2B_DOMAIN"] = "<你的E2B域名>"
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

工具签名与 Google 风格 docstring 会被自动推断为 OpenAI 工具 schema，注入模型提示词。

### 验证器在沙箱执行

自定义奖励函数 `compute_score` 在沙箱中运行验证器代码，验证依据不被模型篡改：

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

更多说明参见 [OpenKruise Agents 架构](https://openkruise.io/zh/kruiseagents/architecture)。

---

## 4. 发起训练

### GRPO 训练配置

单卡冒烟训练的关键配置（完整脚本见参考文档）：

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

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `agent.default_agent_loop=tool_agent` | **启用多轮工具调用的关键**。默认 `single_turn_agent` 不调工具，仅设 `multi_turn.enable=True` 不够 |
| `multi_turn.function_tool_path` | 指向第 3 章的 `run_code` 工具文件 |
| `fsdp_config.param_offload=False` | 单卡示例把模型与优化器保留在 GPU，避免 CPU 内存超限 |
| `rollout.gpu_memory_utilization=0.25` | 给训练权重留出显存，与 vLLM 共存 |
| `rollout.max_num_seqs=8` | 限制采样并发，避免 vLLM 预热阶段显存峰值过高 |
| `transfer_queue.enable=False` | 本文示例使用 verl 0.8.0 经典训练器 |
| `checkpoint.save_contents=["hf_model"]` | 存 HuggingFace 格式权重，便于重载验证 |

### 验证有效更新

训练完成后，按三步确认参数确实被更新：

1. **优化步与梯度**：训练日志含 `training/global_step` 与非零 `actor/grad_norm`。
2. **权重差异**：逐张量比较基座模型与检查点权重，确认存在非零变化。
3. **重载生成**：加载检查点权重做一次生成，确认无缺失键且输出正常。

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

**预期输出**：`changed tensors` 大于 0。

### 验证工具在沙箱执行

多轮工具调用生效时，训练日志 `num_turns/mean` 大于 2，且 `run_code` 工具在沙箱中执行模型生成的代码。可在工具内记录执行日志（沙箱 ID + 代码 + 输出）作为执行证据。

更多说明参见 [verl 文档](https://verl.readthedocs.io/)。

---

## 5. 进阶使用

### 出网管控与凭据注入

模型生成的代码在沙箱内执行，可能试图联网查答案、调外部服务刷分。出网管控把沙箱出网限定在必要目标内，收窄奖励作弊面。

出网管控用 `agents.kruise.io` 组的 `TrafficPolicy` 声明，需启用 `traffic-proxy` runtime 与 Helm `agentio.enabled=true`。它是**白名单模型**：选中沙箱后默认拒绝未列出的目标，DNS 必须显式放行，需要放行的目标排在拒绝规则之前。下例只放行 DNS、拒绝其余出网：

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

实测对照：无拒绝规则时沙箱可访问外部 API（HTTP 200）；施加上述策略后同一请求连接被拦（curl 退出码 35、无 HTTP 响应）。

若工具或验证器确需访问某个外部 API（如检索服务、私有知识库），用凭据注入让沙箱能调外部服务又不持有真实 key：沙箱内只放占位 key，出口网关按域名把请求头换成真实 key，模型生成的代码读到的仍是占位值。凭据注入用 `SecurityProfile` 声明，按标签选中沙箱、按域名匹配目标：

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: retrieval-inject
spec:
  selector:
    matchLabels:
      inject-retrieval-key: "true"   # 选中需要注入的沙箱
  rules:
  - name: inject-retrieval-key
    match:
    - domains: ["<检索服务域名>"]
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
            namespace: <出口代理系统命名空间>   # 真实 key 存 Secret，不进沙箱
        failStrategy: Block
```

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `credentialRef.secret.namespace` | Secret 必须落出口代理（EPE）系统命名空间；放业务命名空间会 403 `credential unavailable` |
| `tokenTransformation.type: ApiKey` | 注入 API Key；真实 key 存 Secret，沙箱内只放占位值 |
| `failStrategy: Block` | 取不到凭据时阻断请求，避免占位值漏出 |

沙箱池打上 `inject-retrieval-key: "true"` 标签后，沙箱内用占位 key 请求目标 API，出口网关把请求头换成 Secret 里的真实 key——实测请求回显的 Authorization 已是真实 key 而非占位值，证明凭据由网关注入而非沙箱持有。更多说明参见 [凭据注入](https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection)与 [出网管控](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control)。

### 独立云盘持久化

中立路径的休眠策略是 `Stop`：休眠释放算力、唤醒重建 Pod，**沙箱默认文件系统（rootfs）不保留，只有挂载卷的数据保留**。因此独立云盘是跨休眠保留状态的唯一手段——数据集、检查点、工具依赖都要落挂载卷，不能放 rootfs。

第 2 章的 `volumeClaimTemplates` 已为每个沙箱挂一块独立云盘到 `/mnt/pvcdata`。两个易踩的权限点：

- **`fsGroup` 必填**：沙箱内执行身份是非 root（code-interpreter 为 uid 1000），不配 `fsGroup` 时挂载点看起来正常、写入却 `Permission denied`。
- **子目录要显式 `chmod 2775`**：`fsGroup` 只保证挂载点本身可写；容器以 root 建的子目录继承 setgid 但模式是 2755（无组写位），非 root 执行身份仍写不进去。建目录的同一行显式 `chmod 2775 <工作区>`（与 `mkdir -p` 一样幂等）。

实测：沙箱内向 `/mnt/pvcdata` 写标记文件、向 rootfs（`/tmp`）写另一标记，`pause()` 休眠后 `Sandbox.connect()` 唤醒——云盘标记完好读回，rootfs 标记消失。多沙箱共享同一数据集时，可用 NFS 等 `ReadWriteMany` 共享存储，各沙箱挂载同一卷。

### 自动休眠与流量唤醒

rollout 空闲窗口可让沙箱自动休眠释放算力，下次认领时流量自动唤醒。创建沙箱时声明超时休眠与自动唤醒：

```python
s = Sandbox.create(
    template="rl-tools",
    timeout=60,                     # 空闲 60s 后自动休眠
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

空闲超过 `timeout` 后沙箱自动休眠；下一次命令请求到达即触发唤醒（需网关开启 `enable-wake-on-traffic`）。实测：`timeout=60` 创建后静置 75s，首次 `commands.run` 即唤醒成功，休眠前写入云盘的标记完好。

**注意**：中立路径唤醒是**重建 Pod**——续接的是会话与沙箱身份，rootfs 与其中进程不保留，工作区为空。要跨休眠保留的数据必须落挂载卷（见上节）。也可手动休眠与唤醒：

```python
s.pause()                          # 休眠（Stop），释放算力
s = Sandbox.connect(s.sandbox_id)  # 唤醒，重建 Pod，云盘数据保留
```

更多说明参见 [自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume)。

### 并发供给

rollout 并发认领时，预热池容量须 ≥ 并发数。池有货时认领百毫秒级；池空触发冷创建，延迟显著上升。按 rollout 并发规模设置 `replicas`，训练结束缩 0。

---

## 6. 最佳实践建议

1. **切分训练与执行**：GPU 侧跑训练器与推理，沙箱只跑模型生成的代码与验证器，沙箱内不放真实凭据。
2. **启用工具调用须切 agent loop**：设置 `agent.default_agent_loop=tool_agent`，仅开 `multi_turn.enable` 不足以触发工具调用。
3. **单卡关 CPU offload**：小模型把权重与优化器留在 GPU，避免 CPU 内存超限导致容器重启。
4. **显存配额留余量**：`gpu_memory_utilization` 取 0.25~0.4，`max_num_seqs` 取小值，给训练权重与 vLLM 预热留空间。
5. **验证器进沙箱**：验证器代码在沙箱执行，验证依据与模型执行面隔离，降低奖励作弊面。
6. **出网管控收窄作弊面**：用出网白名单把沙箱访问限定在必要目标，防模型生成的代码联网刷分；工具确需外部 API 时，真实 key 存 Secret 由出口网关按域名注入，沙箱内只放占位 key。
7. **状态落独立云盘**：中立路径休眠只保留云盘数据，数据集、检查点、工具依赖必须落挂载卷；`fsGroup` 必填，子目录显式 `chmod 2775`。
8. **预热池容量匹配并发**：`replicas` ≥ rollout 并发认领数，训练结束缩 0 止损。
9. **固定 SDK 版本**：示例固定 `e2b==2.50.0` 以保持 v1 API 兼容。
10. **三步验证有效更新**：优化步+梯度、权重差异、重载生成，三者齐备才确认参数被有效更新。

---

## 7. 参考文档

| 主题 | 链接 | 引用章节 |
|---|---|---|
| OpenKruise Agents 架构 | https://openkruise.io/zh/kruiseagents/architecture | 0、3 |
| OpenKruise Agents 核心概念 | https://openkruise.io/zh/kruiseagents/core-concept | 0、2 |
| OpenKruise Agents 安装 | https://openkruise.io/zh/kruiseagents/installation | 1 |
| 自签名证书配置 | https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert | 1 |
| 自动休眠与唤醒 | https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume | 5 |
| 独立云盘（volumeClaimTemplates） | https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template | 2、5 |
| 凭据注入 | https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection | 5 |
| 出网管控 | https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control | 5 |
| verl 文档 | https://verl.readthedocs.io/ | 4 |
| verl 仓库 | https://github.com/volcengine/verl | 0 |
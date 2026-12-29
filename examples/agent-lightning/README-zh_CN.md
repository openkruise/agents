# 运行 Agent Lightning 智能体训练沙箱

该示例演示如何通过 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 为 [Agent Lightning](https://github.com/microsoft/agent-lightning) 强化学习训练提供隔离的智能体执行环境。训练器与模型推理运行在 GPU 侧，网关与控制器运行在 CPU 侧，完整的智能体外壳程序（harness）在沙箱中执行 rollout，奖励信号经网关回传训练器更新模型参数。

## 0. 基本概念

### Agent Lightning 与 harnessed agentic RL

Agent Lightning 是微软开源的轻量 agentic RL 框架。它的核心思路是「harnessed agentic RL」：你已有的智能体（任意框架，只要能发 OpenAI 格式的 HTTP 请求）原样运行，框架通过反向代理截获模型调用、录成训练数据，再用 verl 在 GPU 上更新模型。

v1.0 的关键机制是**智能体侧零 SDK**：不需要在智能体代码里 import 任何框架库，只要把 OpenAI 客户端的 `base_url` 指向网关的 rollout 专属代理 URL、结束时向事件 URL POST 一个奖励值，模型调用就被自动录成轨迹。本文用官方 `calc_x` 示例（AutoGen + MCP 计算器解数学题）作为 harness。

### 三组件部署架构

沙箱只提供 CPU+内存，不提供 GPU。Agent Lightning 的训练链路天然分成三方：

| 侧 | 跑什么 | 资源 |
|---|---|---|
| GPU 侧（沙箱外） | 训练器（verl 更新参数）、rollout 推理引擎（vLLM 生成） | GPU |
| CPU 侧（沙箱外） | API 网关（代理模型调用、存轨迹）、rollout 控制器（把排队 rollout 变成真实执行） | CPU |
| 智能体环境（沙箱内） | 完整 harness 进程（循环调模型、执行工具）、任务环境 | CPU+内存 |

```text
┌──────────────────────┐      ┌──────────────────────┐      ┌──────────────────────────┐
│  GPU 侧（沙箱外）      │      │  CPU 侧（沙箱外）      │      │ 智能体环境（OKA 沙箱）      │
│                      │ 轮询  │                      │ HTTP │                          │
│  verl 训练器          │◄────►│  API 网关             │◄────►│  harness 一次性进程        │
│  vLLM 推理引擎        │ 注册  │  （OpenAI 代理+轨迹）  │ 出站  │  base_url 指向网关代理     │
│  模型权重 / 优化器     │ 端点  │  rollout 控制器       │      │  结束 POST 奖励            │
│                      │      │  （领沙箱/注入/释放）   │      │  CPU+内存，零入站端口       │
└──────────────────────┘      └──────────────────────┘      └──────────────────────────┘
```

智能体在沙箱内**只出站、零入站**：它主动连网关的代理 URL 调模型、连事件 URL 报奖励，控制器与训练器都不连入沙箱。因此沙箱不需要任何入站业务端口，只需出网可达网关。

### 执行模型

一个 rollout = 一次「harness 对一条任务输入的完整执行」，是训练数据的基本单位。GRPO 同一条任务输入派生 N 个 rollout 互相比较，对应 N 个独立沙箱。

| 内容 | 落点 |
|---|---|
| 完整 harness 进程、工具子进程、任务环境 | 沙箱 |
| 训练器、模型权重、优化器、vLLM 推理引擎 | GPU 侧 |
| API 网关、rollout 控制器、模型与平台 API Key | CPU 侧（沙箱外） |

控制器把每个 rollout 映射为「领用一个沙箱 → 注入环境变量 → 启动 harness → 判定完成 → 释放沙箱」。沙箱是长驻的，命令跑完不会自己结束，完成判定与释放由控制器负责（见第 3 章）。

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/zh/kruiseagents/architecture) 是 OpenKruise 社区开源的沙箱生命周期管理组件，提供声明式沙箱编排（SandboxSet / Sandbox 等 CRD）与 E2B 兼容北向接口，在普通 Kubernetes 节点上为每个 Sandbox 提供隔离的执行环境，覆盖计算、网络、存储隔离。本文用到它的多项能力：

| 能力 | 用途 |
|---|---|
| 预热池（SandboxSet） | 提前备好空闲沙箱，rollout 并发认领时百毫秒级供给 |
| E2B 兼容接口 | 控制器经 E2B SDK 认领沙箱、注入环境变量、执行 harness、读写文件 |
| 出网管控与凭据注入 | 出网白名单限定沙箱只达网关与必要源，收窄奖励作弊面；真实 key 由出口网关注入，沙箱内不放 |
| 独立云盘持久化 | GPU 训练栈、数据集、检查点放独立云盘。休眠只保留云盘数据，这是跨休眠保留状态的唯一手段 |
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
| `e2b.adminApiKey` | E2B 管理 API Key，控制器经它认领沙箱 |
| `ingress.className` | Ingress 控制器类名（如 `nginx`），按集群 Ingress 实现填写 |
| `agentio.enabled=true` | 启用出网管控与凭据注入数据面（默认关闭），第 5 章用到 |

不要对这两个 chart 使用 server-side apply（`--server-side`）：controller 运行时以自有字段管理器维护 webhook 的 `template` 注解，SSA 会引发字段所有权冲突。更多说明参见 [OpenKruise Agents 安装](https://openkruise.io/zh/kruiseagents/installation)。

### 域名证书与入口

沙箱 E2B 入口经标准 Ingress 暴露：`api.<域名>` 路由到 Sandbox Manager（控制面），`<域名>` 与 `*.<域名>` 路由到 Sandbox Gateway（数据面）。安装 ingress-nginx 与 cert-manager，为域名签发证书。

控制器与训练 Pod 经该域名访问沙箱，须信任入口证书——把入口 CA 并入信任 bundle（见第 3 章）。若用自签名证书，参见 [自签名证书配置](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)。

### 训练镜像与模型

verl 官方镜像在 Docker Hub（`verlai/verl:vllm017.latest`，含 vLLM 与 CUDA）。集群若无法直连 Docker Hub，先把镜像转存到集群可访问的镜像仓库，再在训练 Pod 中引用转存后的地址。

模型从 HuggingFace 下载，并归一化到固定路径供训练器与网关对齐：

```python
from huggingface_hub import snapshot_download
raw = snapshot_download("Qwen/Qwen2.5-0.5B-Instruct", cache_dir="/data/models")
import os
os.symlink(raw, "/data/models/Qwen2.5-0.5B-Instruct")   # 规范路径，不依赖库的缓存布局
```

calc_x 数据集可按 `question`/`result` 字段自建少量简单算术 parquet（`pandas.DataFrame.to_parquet`）冒烟；官方 Calc-X 数据集见上游仓库说明。

### GPU 训练栈安装

Agent Lightning 要求 Python ≥ 3.12，训练后端钉 verl 0.8.0。在训练 Pod 内用 uv 建独立环境，再跑上游安装脚本：

```bash
pip install -q uv
uv venv --python /usr/bin/python3 /data/agl/.venv          # 镜像 Python 缺 ensurepip 时用 uv venv
VP=/data/agl/.venv/bin/python
export UV_DEFAULT_INDEX=https://pypi.org/simple/   # 按集群可达的 PyPI 镜像填写
export UV_HTTP_TIMEOUT=300 UV_CONCURRENT_DOWNLOADS=8 UV_CACHE_DIR=/data/uv-cache
export CUDA_HOME=/usr/local/cuda MAX_JOBS=1
uv pip install --python $VP packaging ninja wheel setuptools
bash setup_verl.sh 0.8.0 cu129 /data/agl/.venv             # 上游脚本：vllm 0.22.0 + verl[mcore] 0.8.0 + flash-attn 2.8.3
```

`setup_verl.sh` 来自 Agent Lightning 仓库 `scripts/`，按 CUDA 变体（cu129/cu130）安装钉版 GPU 栈并从源码构建 flash-attn。cu129 用系统 nvcc（须与 torch 的 CUDA 版本匹配）；驱动版本须支持对应 CUDA。

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `uv venv` 而非 `python3 -m venv` | 部分镜像的 Python 缺 ensurepip，`python3 -m venv` 会失败；uv 不依赖它 |
| `MAX_JOBS=1` | flash-attn 单个 nvcc 编译峰值内存可达 10GiB 量级，并行编译须按「单进程峰值×并行数+系统余量」核算，不能按 CPU 核数设；单卡 30GiB 节点串行编译最稳 |
| Pod 内存 limit | 给系统留 ≥ 20% 余量（如节点 30GiB 时 Pod limit 取 26GiB），避免编译期节点级内存耗尽波及 kubelet |
| `UV_HTTP_TIMEOUT=300` | 大依赖集（torch 1GiB 级）在镜像源限速下默认 30s 超时会失败 |

flash-attn 源码编译耗时较长（单卡 8 vCPU 串行约 3 小时量级），建议把整个环境放独立云盘持久化（见第 5 章），避免节点重建后重编。

### 依赖版本钉版集

多框架叠装时，后装者的依赖钉版会破坏先装者的编译型扩展 ABI。安装完 GPU 栈后，把工具链一次性钉到互相兼容的版本集（在栈段之后执行）：

```bash
uv pip install --python $VP \
  "agentlightning==1.0.4" pandas "pyarrow==20.0.0" "ml_dtypes==0.5.1" \
  "transformers==4.57.6" "datasets==3.6.0"
```

**关键配置说明**

| 包 | 钉版 | 原因 |
|---|---|---|
| `numpy` | 1.26.4（verl 钉） | verl 0.8.0 要求 numpy<2.0 |
| `ml_dtypes` | 0.5.1 | 0.7.0 要求 numpy≥2.0，与 verl 冲突；0.5.1 兼容 numpy 1.x 运行时 |
| `pyarrow` | 20.0.0 | 27.0.0 要求 numpy≥2.0；20.0.0 兼容 numpy 1.x，且 HF datasets 读 parquet 依赖它 |
| `transformers` | 4.57.6 | 5.x 在 `module.train()` 时自动从 HF Hub 拉远程优化算子，离线/受限网络会失败；4.57.6 是 vllm 0.22 原钉版 |
| `datasets` | 3.6.0 | 4.x 需 huggingface-hub≥1.0，与 transformers 4.57.6 拉低的 hub 0.36.2 冲突 |

更多说明参见 [Agent Lightning 安装文档](https://github.com/microsoft/agent-lightning/blob/main/docs/00-installation.md)。

---

## 2. 部署智能体预热池

智能体沙箱用 `code-interpreter` 镜像（含 Python 与 bash）。部署一个 SandboxSet 预热池：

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
        storageClassName: <云盘StorageClass>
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

`code-interpreter` 用 E2B 官方镜像 `e2bdev/code-interpreter:latest`（Docker Hub）。集群若无法直连 Docker Hub，先把镜像转存到集群可访问的镜像仓库，再替换 `image` 字段。

验证部署：

```bash
kubectl get sandboxset rl-agent
kubectl get sandboxes -l app=rl-agent
```

**预期输出**：SandboxSet 可用副本数等于 `replicas`，沙箱 `Running`。

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `runtimes: agent-runtime` | 启用 E2B 兼容接口（commands/files），缺它则 harness 执行不可用 |
| `runtimes: traffic-proxy` | 启用出网管控与凭据注入数据面（需 Helm `agentio.enabled=true`） |
| `pauseStrategy: Stop` | 休眠释放算力、重建 Pod，只保留云盘数据（见第 5 章） |
| `volumeClaimTemplates` + `fsGroup` | 独立云盘跨休眠保留数据；`fsGroup` 让沙箱内非 root 执行身份可写挂载点 |
| `replicas` | 预热池容量，建议 ≥ rollout 并发数（如 batch 4 × n 2 = 8） |

更多说明参见 [OpenKruise Agents 核心概念](https://openkruise.io/kruiseagents/core-concept)。

---

## 3. 安装 rollout 控制器插件

Agent Lightning 上游控制器只支持本机子进程（local）与原生 K8s Job（k8s）两种执行后端。要把 rollout 放进 OKA 沙箱，安装一个独立的 OKA 控制器插件——它经 HTTP 对接网关、经 E2B SDK 操作沙箱，**不改上游源码**。

### 获取插件

插件代码随本示例发布在 `openkruise/agents` 仓库 `examples/agent-lightning/plugin/`。拉取插件与 harness 代码：

```bash
git clone --depth 1 https://github.com/openkruise/agents.git
cd agents/examples/agent-lightning/plugin
```

### E2B 接线

控制器经 E2B SDK 连接沙箱。安装 SDK 并配置域名、凭据、CA：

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
| `E2B_API_KEY` | 从集群 Secret 读入控制器进程（可信控制侧），沙箱内不放真实 key |
| `SSL_CERT_FILE` | 指向合并 CA bundle（系统 CA + 沙箱入口 CA），否则握手报 UnknownIssuer |

合并 CA bundle：

```bash
cat /etc/ssl/certs/ca-certificates.crt /data/oka-ca.pem > /data/e2b_ca_bundle.pem
```

### 核心实现

插件把每个 rollout 映射为「领沙箱 → 注入 → 执行 → 判完成 → 释放」，并发处理匹配池容量：

```python
def run_rollout(r, pool):
    rid = r["rollout_id"]
    sbx = Sandbox.create(template=pool, metadata={"rollout_id": rid}, ...)
    try:
        gw("PATCH", f"/api/rollouts/{rid}", {"status": {"state": "running"}})
        sbx.files.write("/tmp/agl_env.sh", envfile)   # AGL_* 与任务参数经文件注入（600 权限）
        sbx.commands.run(DEPS, user="root", ...)       # 装 harness 依赖
        handle = sbx.commands.run(harness_cmd, background=True, user="root", ...)
        result = handle.wait()                         # 收退出码判完成
        gw("PATCH", f"/api/rollouts/{rid}",
           {"status": {"state": "succeeded" if result.exit_code == 0 else "failed"}})
    finally:
        sbx.kill()                                     # 显式释放，失败路径同样释放

# 主循环：ThreadPoolExecutor(max_workers=workers) 并发提交每个 queuing rollout，
# workers 匹配池容量；patch running 后即移出 queuing，下一轮不重复提交。
```

完整可运行实现（含轨迹级 deadline、PATH 修正、错误处理与并发主循环）见 `plugin/oka_reconciler.py`。

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `ThreadPoolExecutor` 并发 | **必须并发且 workers 匹配池容量**。串行处理会让 rollout 排队等待超过训练器的 `rollout_timeout_seconds`，超时样本被填奖励 0 → 组内无差异 → 梯度归零 |
| `template=pool` | 预热池名经 template 参数显式传入（池名不是 E2B 模板，`Template.exists` 返回 False，走 image 路线会误触发构建） |
| 环境变量经 `files.write` | `create(envs=)` 会明文写入沙箱 CR 注解；网关 key 等经文件注入（600 权限），不进注解 |
| `GW_AGENT` 用网关实际地址 | 沙箱内 `127.0.0.1` 指向沙箱自己，注入的网关地址必须是沙箱可达的实际地址 |
| `background=True` + `handle.wait()` | 长 rollout 用后台命令 + wait 收退出码；前台 run 受 SDK/网关超时限制，且 background 时输出回调被忽略须 wait 收 |
| `export PATH=/opt/venv/bin:$PATH` | `commands.run` 的 root 会话 PATH 不含镜像 venv，harness 的裸命令名子进程（如 MCP 计算器用 `python`）会拉起系统解释器，须显式补 PATH |
| 轨迹级 `deadline` | 总时限覆盖装依赖+执行全过程，到点 kill 沙箱而非只杀命令；`finally` 显式释放 |
| `metadata` 带 rollout_id | 供执行反证与泄漏巡检（按前缀删超龄无主沙箱） |

更多说明参见 [OpenKruise Agents 架构](https://openkruise.io/zh/kruiseagents/architecture)。

---

## 4. 发起训练

### 部署网关与控制器

网关（agl-server）与控制器部署在 CPU 侧。网关默认代理的模型名须与训练器注册的模型名一致：

```bash
agl-server port=8181 'key=${oc.env:AGL_KEY}' \
  default_proxy.model_name=/data/models/Qwen2.5-0.5B-Instruct
```

控制器有两种落位：原生 Job 基线用集群内 Pod（专用 ServiceAccount，仅 batch/jobs 必要动词）；OKA 沙箱路线用第 3 章的独立插件进程。两者只选其一消费 rollout，避免争抢。

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `key=${oc.env:AGL_KEY}` | 网关 key 经环境变量解析器传入，进程参数零密钥 |
| `default_proxy.model_name` | 须等于训练器 `--model` 路径（harness 用 `model="auto"` 时网关解析为此名） |
| 网关单进程 | 网关状态全内存、单进程，重启会丢进行中 rollout；冒烟接受重跑，长训练加进程守护 |

### calc_x 训练配置

单卡冒烟训练（完整脚本见参考文档）：

```bash
PYTORCH_ALLOC_CONF=expandable_segments:True \
.venv/bin/python examples/calc_x/train_calc_agent.py \
  --train-file /data/calcx/train.parquet --val-file /data/calcx/test.parquet \
  --model /data/models/Qwen2.5-0.5B-Instruct \
  --agl-base-url http://<网关地址>:8181 \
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

**关键配置说明**

| 配置 | 说明 |
|---|---|
| `agentlightning.agl_key=${oc.env:AGL_KEY}` | 训练器 key 经环境变量解析器传入，进程参数零密钥 |
| `fsdp_config.*offload=False` | 单卡示例把模型与优化器留在 GPU，避免 CPU 内存超限 |
| `rollout.gpu_memory_utilization=0.25` | 给训练权重留显存，与 vLLM 共存 |
| `rollout.max_num_seqs=8` | 限制采样并发，避免 vLLM 预热显存峰值过高 |
| `rollout.max_model_len=768` | 须 ≥ prompt+response 长度之和 |
| `trainer.resume_mode=disable` | 检查点目录持久化时，auto 续训会加载已有检查点判定训练已完成而跳过全部步骤；一次性冒烟须显式 disable |
| `checkpoint.save_contents=[hf_model]` | 存 HuggingFace 格式权重，便于重载验证 |

### 验证有效更新

训练完成后，按三步确认参数确实被更新：

1. **优化步与梯度**：训练日志含 `training/global_step` 与非零 `actor/grad_norm`，且逐步均非零。
2. **权重差异**：逐张量比较基座模型与检查点权重，确认全张量存在非零变化。
3. **重载生成**：加载检查点权重做一次生成，确认无缺失键且输出正常。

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

**预期输出**：`changed tensors` 等于同名张量总数（全张量变化）。

### 验证 rollout 在沙箱执行

rollout 经 OKA 沙箱执行时，训练日志 `AglRolloutManager: completed=N/N succeeded=N failed=0`，且每个 rollout 带轨迹与奖励（`n_rollouts_w_trace`、`n_rollouts_w_reward` 等于 rollout 数）。控制器侧记录沙箱主机名与沙箱网段 IP 作为执行证据，并在结束后显式释放沙箱。`rollout_queue_wait_s/mean` 应远低于 `rollout_timeout_seconds`（并发匹配池容量时排队等待极短）。

更多说明参见 [Agent Lightning 文档](https://github.com/microsoft/agent-lightning/tree/main/docs)。

---

## 5. 进阶使用

### 出网管控与凭据注入

harness 在沙箱内只需访问网关与装依赖的镜像源。出网管控把沙箱出网限定在必要目标内，收窄奖励作弊面。

出网管控用 `agents.kruise.io` 组的 `TrafficPolicy` 声明，需启用 `traffic-proxy` runtime 与 Helm `agentio.enabled=true`。它是**白名单模型**：选中沙箱后默认拒绝未列出的目标，DNS 必须显式放行，需要放行的目标排在拒绝规则之前。下例放行 DNS、网关与镜像源，拒绝其余出网：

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
      - cidr: <镜像源网段>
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

若 harness 的工具确需访问某个外部 API（如检索服务、私有知识库），用凭据注入让沙箱能调外部服务又不持有真实 key：沙箱内只放占位 key，出口网关按域名把请求头换成真实 key。凭据注入用 `SecurityProfile` 声明，按标签选中沙箱、按域名匹配目标：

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
| `AGL_KEY` 进沙箱 | 它是网关单钥而非模型 key，可进沙箱；但会透传给 harness 子进程，模型写 bash 的场景须补按 rollout 的隔离 |
| `failStrategy: Block` | 取不到凭据时阻断请求，避免占位值漏出 |

沙箱池打上 `inject-retrieval-key: "true"` 标签后，沙箱内用占位 key 请求目标 API，出口网关把请求头换成 Secret 里的真实 key——请求回显的 Authorization 已是真实 key 而非占位值，证明凭据由网关注入而非沙箱持有。更多说明参见 [凭据注入](https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection)与 [出网管控](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control)。

### 独立云盘持久化

中立路径的休眠策略是 `Stop`：休眠释放算力、唤醒重建 Pod，**沙箱默认文件系统（rootfs）不保留，只有挂载卷的数据保留**。因此独立云盘是跨休眠保留状态的唯一手段——GPU 训练栈、数据集、检查点都要落挂载卷，不能放 rootfs。

第 2 章的 `volumeClaimTemplates` 已为每个沙箱挂一块独立云盘到 `/mnt/pvcdata`。两个易踩的权限点：

- **`fsGroup` 必填**：沙箱内执行身份是非 root（code-interpreter 为 uid 1000），不配 `fsGroup` 时挂载点看起来正常、写入却 `Permission denied`。
- **子目录要显式 `chmod 2775`**：`fsGroup` 只保证挂载点本身可写；容器以 root 建的子目录继承 setgid 但模式是 2755（无组写位），非 root 执行身份仍写不进去。建目录的同一行显式 `chmod 2775 <工作区>`。

沙箱内向挂载卷写标记文件、向 rootfs（`/tmp`）写另一标记，`pause()` 休眠后 `Sandbox.connect()` 唤醒——云盘标记完好读回，rootfs 标记消失。把 GPU 训练栈装进挂载卷，节点重建后幂等检测命中即跳过编译，再次运行分钟级恢复。

### 自动休眠与流量唤醒

rollout 空闲窗口可让沙箱自动休眠释放算力，下次认领时流量自动唤醒。创建沙箱时声明超时休眠与自动唤醒：

```python
s = Sandbox.create(template="rl-agent", timeout=60,
                   lifecycle={"on_timeout": "pause", "auto_resume": True})
```

空闲超过 `timeout` 后沙箱自动休眠；下一次命令请求到达即触发唤醒（需网关开启 `enable-wake-on-traffic`）。

**注意**：中立路径唤醒是**重建 Pod**——续接的是会话与沙箱身份，rootfs 与其中进程不保留，工作区为空。要跨休眠保留的数据必须落挂载卷（见上节）。刚转 Paused 即发命令可能被快速拒绝（503），客户端须等待重试。也可手动休眠与唤醒：

```python
s.pause()                          # 休眠（Stop），释放算力
s = Sandbox.connect(s.sandbox_id)  # 唤醒，重建 Pod，云盘数据保留
```

更多说明参见 [自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume)。

### 并发供给与组一致性

rollout 并发认领时，预热池容量须 ≥ 并发数。池有货时认领百毫秒级；池空触发冷创建，延迟显著上升。按 rollout 并发规模设置 `replicas`，训练结束缩 0。

GRPO 同一任务采样多条轨迹时，组内初始状态须一致。calc_x 环境无状态（计算器工具），同一镜像 + 钉版依赖即可达成组内一致；重准备环境的任务（如按实例定制 repo）须用确定性初始化脚本保证组内初始状态逐字一致。

---

## 6. 最佳实践建议

1. **切分三方部署**：GPU 侧跑训练器与推理，CPU 侧跑网关与控制器，沙箱只跑完整 harness；沙箱零入站、纯出站，真实模型 key 不进沙箱。
2. **控制器并发匹配池容量**：rollout 执行必须并发且 workers ≥ 池容量；串行会让排队等待吃掉 rollout 超时预算，表现为「rollout 全成功但训练梯度归零」的隐蔽故障。判据须同时看 `rollout_queue_wait` 与逐步 `grad_norm`。
3. **轨迹级总时限 + 显式释放**：deadline 覆盖装依赖与执行全过程，到点 kill 沙箱；`finally` 显式释放，失败路径同样释放。
4. **环境变量经文件注入**：`create(envs=)` 明文落 CR 注解，网关 key 等经 `files.write`（600 权限）注入；沙箱内网关地址用实际可达地址，不能用 127.0.0.1。
5. **补 PATH 给裸命令名子进程**：`commands.run` 的 root 会话 PATH 不含镜像 venv，harness 内裸命令名子进程须显式 `export PATH=/opt/venv/bin:$PATH`。
6. **依赖版本一次性钉到兼容集**：多框架叠装时后装者钉版会破坏先装者编译型扩展 ABI；numpy/ml_dtypes/pyarrow/transformers/datasets 须整条链钉到互相兼容版本（见第 1 章钉版集），工具段在栈段之后执行。
7. **编译并行按内存核算**：flash-attn 单 nvcc 峰值内存大，`MAX_JOBS` 按「单进程峰值×并行数+系统余量」设，Pod 内存 limit 给系统留 ≥ 20% 余量，避免节点级内存耗尽波及 kubelet。
8. **GPU 栈放独立云盘 + 幂等 setup**：昂贵编译产物持久化，节点重建不必重编；一次性冒烟显式 `resume_mode=disable`，避免持久化检查点触发 auto 续训静默跳过。
9. **单卡关 CPU offload、显存留余量**：小模型权重与优化器留 GPU，`gpu_memory_utilization` 取 0.25、`max_num_seqs` 取小值，`max_model_len` ≥ prompt+response 之和。
10. **状态落独立云盘**：中立路径休眠只保留云盘数据，数据集、检查点、工具依赖必须落挂载卷；`fsGroup` 必填，子目录显式 `chmod 2775`。
11. **出网管控收窄作弊面**：白名单只放行网关与必要镜像源；工具确需外部 API 时真实 key 存 Secret 由出口网关注入，沙箱内只放占位 key。
12. **预热池容量匹配并发、用完缩 0**：`replicas` ≥ rollout 并发数，训练结束缩 0 止损。
13. **三步验证有效更新**：逐步非零梯度、全张量权重差异、检查点重载生成，三者齐备才确认参数被有效更新。
14. **固定 SDK 与框架版本**：示例固定 `e2b==2.50.0`（v1 API 兼容）、`agentlightning==1.0.4`、verl 0.8.0；生产锁版本，不追漂移的 latest。

---

## 7. 参考文档

| 主题 | 链接 | 引用章节 |
|---|---|---|
| OpenKruise Agents 架构 | https://openkruise.io/zh/kruiseagents/architecture | 0、3 |
| OpenKruise Agents 核心概念 | https://openkruise.io/kruiseagents/core-concept | 0、2 |
| OpenKruise Agents 安装 | https://openkruise.io/zh/kruiseagents/installation | 1 |
| 自签名证书配置 | https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert | 1 |
| 自动休眠与唤醒 | https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume | 5 |
| 独立云盘（volumeClaimTemplates） | https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template | 2、5 |
| 凭据注入 | https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection | 5 |
| 出网管控 | https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control | 5 |
| Agent Lightning 仓库 | https://github.com/microsoft/agent-lightning | 0、1、4 |
| Agent Lightning 安装文档 | https://github.com/microsoft/agent-lightning/blob/main/docs/00-installation.md | 1 |
| Agent Lightning 示例文档 | https://github.com/microsoft/agent-lightning/tree/main/docs | 4 |
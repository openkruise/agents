# 运行 Hermes 工具执行沙箱

该示例演示了如何通过 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 为 [Hermes Agent](https://github.com/NousResearch/hermes-agent) 提供隔离的工具执行环境。Hermes 本体运行在外部独立宿主机上，命令执行、文件操作与代码执行三类工具在沙箱中运行。

## 0. 基本概念

### Hermes Agent

`Hermes Agent` 是 Nous Research 开源的 AI Agent 运行框架（Agent Harness），提供统一的模型接入、工具调用、代码执行、会话记忆管理与定时任务能力，并自带一个 OpenAI 兼容的 API 服务供上层应用集成。

它把跨会话的事实写进长期记忆文件，把反复用到的做法固化成技能（Skills），下次遇到同类任务直接取用。这些产物随使用时间积累，重建成本高。

### 两种部署形态

区别在于沙箱里跑什么：

| 部署形态 | 沙箱内 | 宿主机 |
|---|---|---|
| AgentInSandbox | 整个 Agent：会话、记忆、技能、工具执行 | 作为客户端 |
| ToolsInSandbox（本文） | 只有工具执行：命令、文件、代码 | 部署 Agent 应用本体，存储会话、记忆、技能、模型凭据 |

[运行 Hermes Agent 沙箱](./agent-in-sandbox-zh_CN.md)介绍 AgentInSandbox，适合把 Agent 本身作为服务交付。ToolsInSandbox 的三个差异化价值：

| 差异 | AgentInSandbox | ToolsInSandbox |
|---|---|---|
| 休眠 | 整个 Agent 休眠，助理随之离线 | 只休眠执行环境，助理的接口持续可用 |
| 凭据与长期记忆 | 在沙箱内，真实模型凭据需经出口代理注入 | 模型与平台 API Key 留在宿主机，长期记忆不进沙箱 |
| 宿主机要求 | 只需一个能调 API 的客户端 | 需要一套 Hermes 运行环境 |

两条路线可以并存：前者对外交付 Agent 服务，后者给本地助理配可休眠的执行环境。

### 执行模型与工具落点

本文用执行后端插件 `openkruise_agent_sandbox`，经 E2B 兼容接口从预热池认领沙箱执行命令。

Hermes 的执行模型是 spawn-per-call：每条命令新起一个 `bash -c`，工作目录与环境变量写成沙箱内的快照文件，每条命令前重新加载。命令之间没有常驻 shell，因此沙箱可以在两条命令之间休眠。

| 内容 | 落点 |
|---|---|
| 命令执行、文件读写与搜索、代码执行、后台任务 | 沙箱 |
| 会话历史、长期记忆、技能源文件、配置、模型凭据 | 宿主机 |
| MCP stdio 服务器 | 宿主机 |
| 技能与 cache 的工作副本、显式注册的凭据文件 | 权威副本在宿主机，同步进沙箱 |

模型与沙箱平台的 API Key 不进沙箱。技能与 cache 的工作副本会同步进沙箱；你或技能显式注册的凭据文件也会上传进沙箱，供技能在沙箱内使用，这类文件只上传、不回传。不需要进沙箱的凭据就不要注册。

🔴 **沙箱工作区不跨休眠保留**。本文的休眠策略只保留挂载卷数据，沙箱根文件系统与 shell 快照在唤醒后重建（见 [5.1 休眠与唤醒](#51-休眠与唤醒)）。跨休眠续接的是**会话与沙箱身份**，不是工作区文件。需要保留的工作数据请落挂载卷，见 [5.5 挂载独立云盘](#55-挂载独立云盘)。

本文覆盖命令执行、文件操作与代码执行三类工具，采用单租户形态（一个 Hermes 实例服务一个用户，每个会话认领自己的沙箱），以保留长期记忆、技能、会话召回与委派——hosted 多租户模式会关闭这些能力。浏览器与桌面类工具需要本地进程串流通道，不在本文范围内。

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 是面向 Agent 沙箱生命周期管理的开源 Kubernetes Operator。它用声明式自定义资源管理沙箱，并对外提供 E2B 兼容接口。

本文用到它的三项能力：

| 能力 | 说明 |
|---|---|
| 预热池 Warm Pool | 用 `SandboxSet` 预先创建待命的执行环境，认领耗时百毫秒级，避免每次会话等待冷启动 |
| 休眠与唤醒 | 空闲的执行环境由插件按需休眠以释放算力，唤醒后沙箱身份原样续接。支持按 TTL 定时休眠与入站流量自动唤醒 |
| 存储扩展 | 用 `volumeClaimTemplates` 为每个实例自动创建独立云盘，作为跨休眠保留的工作区 |

运行 Hermes 的宿主机只需要一个能访问 E2B 兼容接口的 Python 环境，不需要 Kubernetes 凭据。

---

## 1. 准备工作

### 1.1 集群与组件

| 前置 | 要求 |
|---|---|
| Kubernetes | ≥ 1.28；使用 `agent-runtime` 原生 sidecar 注入时需 **≥ 1.29** |
| Helm | v3.5+ |
| cert-manager 与 trust-manager | 启用 `enableTLS=true` 时需要 |
| 命名空间 | `sandbox-system` 需手动创建 |

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system

# 先装控制器，它提供 manager 依赖的 CRD
helm install agents-sandbox-controller openkruise/agents-sandbox-controller \
  -n sandbox-system \
  --version 0.6.0

helm install agents-sandbox-manager openkruise/agents-sandbox-manager \
  -n sandbox-system \
  --version 0.6.0 \
  --set e2b.domain=<你的域名> \
  --set e2b.adminApiKey=<你的API Key> \
  --set ingress.className=<你的Ingress类名>
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `e2b.domain` | E2B 协议域名。chart 会为 `api.<域名>`、`*.<域名>` 与 `<域名>` 创建 Ingress |
| `ingress.className` | 集群实际的 Ingress 控制器类名，例如 `nginx` |
| 安装顺序 | 控制器必须先于 manager。manager chart 同时部署 Sandbox Gateway |
| 不要用服务端 apply | 控制器运行时维护 webhook 配置上的 `template` 注解，用 SSA 安装会撞字段所有权冲突。**不要加 `--server-side`** |

本文的沙箱不挂载共享存储、不做出口凭据注入，模型凭据留在宿主机，因此不需要启用出口流量管控组件。

更多说明参见[安装](https://openkruise.io/zh/kruiseagents/installation)。

### 1.2 域名与证书

`sandbox-manager` 需要一个域名对外提供 E2B 兼容接口。准备一个域名，并配置通配符证书与解析。

本文以 `<你的域名>` 为例。使用私网域名时，宿主机必须处于能正确解析该域名的网络环境中。

使用自签名证书时，参见[通过自签名证书以 E2B 协议访问 sandbox-manager](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)与[使用 cert-manager 管理自签证书](https://openkruise.io/zh/kruiseagents/best-practices/cert-manager)。

### 1.3 宿主机环境

宿主机是运行 Hermes 本体的机器，可以是一台云主机、一台开发机或你的笔记本。它需要能解析 sandbox-manager 域名并访问其 HTTPS 端点。

**Python 必须 3.14。** Hermes 的 `requires-python` 写 `>=3.11,<3.15`，但它的核心依赖都带 `python_version >= '3.14'` 环境标记。在 3.11 上安装会返回成功，却只装上一个空壳，`hermes --version` 照样能打印。判据是安装日志里 `Resolved N packages` 的 N：3.14 下为 67，3.11 下只有 5。

```bash
uv python install 3.14
```

**`SSL_CERT_FILE` 必须指向合并 bundle。** 使用自签名证书时，把系统根证书与沙箱 CA 合并成一个文件，再让 `SSL_CERT_FILE` 指向它：

```bash
# RHEL / CentOS 系
cat /etc/pki/tls/certs/ca-bundle.crt <沙箱CA>.pem > ~/ca-combined.pem

# Debian / Ubuntu 系
cat /etc/ssl/certs/ca-certificates.crt <沙箱CA>.pem > ~/ca-combined.pem

export SSL_CERT_FILE=~/ca-combined.pem
```

只指向沙箱 CA 时，Python 只信这一张证书，访问公网 HTTPS 全部报 `CERTIFICATE_VERIFY_FAILED`。合并后核对证书张数与公网访问：

```bash
grep -c 'BEGIN CERTIFICATE' ~/ca-combined.pem
python -c "import urllib.request; print(urllib.request.urlopen('https://pypi.org/simple/', timeout=20).status)"
```

第一条预期输出一个大于 100 的数。第二条预期输出 `200`；若报 `CERTIFICATE_VERIFY_FAILED`，说明 bundle 里没有系统根证书。

### 1.4 源码安装 Hermes

PyPI 上的 `hermes-agent` 没有执行后端扩展点，本文的插件需要源码安装。

```bash
git clone https://github.com/NousResearch/hermes-agent.git ~/hermes-agent
cd ~/hermes-agent
uv venv --python 3.14 .venv
uv pip install --python .venv/bin/python -e .
```

预期安装日志出现 `Resolved 67 packages`。若数量明显偏小，说明解释器不是 3.14，回到 [1.3](#13-宿主机环境)。

安装后把解释器放进 PATH，后续命令都在该环境下执行：

```bash
export PATH=~/hermes-agent/.venv/bin:$PATH
export HERMES_HOME=~/.hermes
hermes --version
```

预期输出中 `Python:` 一行为 3.14.x。

### 1.5 配置模型

Hermes 通过 OpenAI 兼容接口访问模型服务。模型凭据留在宿主机的 profile 文件里，不进沙箱。

先把 key 写进 profile 的 `.env`，权限设为 600。**不要把 key 写进命令行**，命令行参数会进入进程列表：

```bash
mkdir -p "$HERMES_HOME"
touch "$HERMES_HOME/.env" && chmod 600 "$HERMES_HOME/.env"
# 用编辑器写入一行：HERMES_MODEL_API_KEY=<你的模型API Key>
```

再设置非密配置，让 `model.api_key` 引用该变量：

```bash
hermes config set model.provider custom
hermes config set model.base_url <你的模型服务Base URL>
hermes config set model.default <模型名>
hermes config set model.api_key '${HERMES_MODEL_API_KEY}'
```

回读核对配置里存的是引用而不是明文：

```bash
grep -n 'api_key' "$HERMES_HOME/config.yaml"
```

预期输出 `api_key: ${HERMES_MODEL_API_KEY}`。`hermes config get model.api_key` 会解析该变量并打印掩码值，只保留首尾各 4 位。

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `model.provider` | 接自有或第三方 OpenAI 兼容服务时填 `custom` |
| `model.base_url` | 模型服务的 OpenAI 兼容端点 |
| `model.default` | 上游模型名。选择支持工具调用（tool calling）的模型 |
| 上下文长度 | Hermes 要求模型上下文不小于 64,000 tokens，小于该值会拒绝启动。单次请求含系统提示与工具定义，量级为 3–4 万 tokens |
| 凭据落点 | `$HERMES_HOME/.env`，权限 600。配置里只放 `${...}` 引用 |

接线前建议先绕过 Hermes 直打模型端点，确认它稳定返回 `tool_calls`。基线通过后，Hermes 侧不调工具就只能是接入问题。

### 1.6 配置出网策略（可选）

沙箱内运行的是 agent 发来的命令，可能来自不可信来源，建议收敛它的出网范围。`TrafficPolicy` 按 Pod 标签选中沙箱，持有一份有序的 egress 规则列表。

启用它需要先在 [2.1](#21-通过-sandboxset-部署) 的 SandboxSet 模板里追加 `traffic-proxy` 运行时：

```yaml
spec:
  runtimes:
    - name: agent-runtime
    - name: traffic-proxy
```

再创建策略：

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
          - cidr: <允许访问的网段>
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `action` | 只有 `allow` 与 `reject` 两种，**没有 `deny`** |
| **白名单语义** | Pod 被策略选中后，**未匹配任何 allow 规则的出网流量一律被拒绝**。不需要写兜底 deny |
| 必须放行 DNS | 不放行 `kube-dns` Service 时域名解析失败 |
| `to` 的 peer 类型 | 支持 `cidr`、`service`、`fqdn`、`workload`，同一规则内多个 peer 是 OR 关系 |
| `traffic-proxy` 必须在池模板声明 | 实例被认领时无法再注入 sidecar，模板漏配则策略不生效 |
| 生效范围 | 池化沙箱**只在被认领后**才成为策略作用对象 |
| 状态 | CRD 定义了 `status.conditions`（`Accepted`、`Programmed`），但本仓没有组件写入它们。**不能靠 `kubectl get` 判断是否生效**，判据只能是真实流量 |
| 端口与 UID 占用 | `traffic-proxy` 占用 `15001`、`15006`、`15012`、`15020`、`15021`、`15090`，以 UID/GID `1337` 运行，业务容器需避开 |

核对时用**真实 HTTP 请求**，不要用 TCP 连接探测：出口代理会透明接受本地连接，`connect()` 恒成功，不代表端到端可达。

更多说明参见[流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control)。

---

## 2. 部署执行环境预热池

### 2.1 通过 SandboxSet 部署

执行环境只跑工具，不装 Hermes 本体，本文用 E2B 官方的 `code-interpreter` 镜像——自带 bash、常用文件工具与 Python 3，镜像轻、启动快。会话与记忆都在宿主机，沙箱只需要一个工作区。

创建 SandboxSet 来部署执行环境预热池：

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
    - name: agent-runtime        # 注入运行时组件，E2B 命令与文件接口依赖它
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
            # 显式覆盖，避免向沙箱内暴露集群信息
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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `runtimes: agent-runtime` | 注入运行时组件。缺少该项时 E2B 的命令执行与文件读写接口不可用 |
| `pauseStrategy.type: Stop` | 显式声明休眠策略。休眠时释放算力，**只保留挂载卷数据**，根文件系统与内存不保留，唤醒时重建 Pod |
| `image` | 需含 `/bin/bash`、`cp`/`mv`/`mkdir`、`tar` 与 `python3`。`python3` 供代码执行工具使用，建议再带 `git` 与 `ripgrep` |
| 无 `args` | 执行环境不需要启动命令，沿用镜像默认入口 |
| `resources.requests` | 必须显式设置。本文与 `limits` 取相同值 |
| `replicas` | 预热实例数量。池中无可用实例时，新建请求会走冷启动，耗时显著增加 |

镜像使用 `latest` 便于跟随上游更新。生产环境建议固定到具体版本标签，避免实例重建时镜像版本发生变化。若集群拉取公网镜像较慢，可将镜像转存到集群可达的镜像仓库。

### 2.2 验证部署

```bash
kubectl apply -f hermes-exec-sbs.yaml

# 查看预热池状态
kubectl get sbs hermes-exec-sbs
```

预期输出：

```
NAME              REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
hermes-exec-sbs   1          1           1                 1                          xxxxxxxx         90s
```

查看未被认领的可用实例：

```bash
kubectl get sbx -l agents.kruise.io/sandbox-pool=hermes-exec-sbs,agents.kruise.io/sandbox-claimed=false
```

多个标签条件用逗号写在同一个 `-l` 里。写成两个 `-l` 时只有最后一个生效，会把其他预热池的实例一起列出来。

预期输出：

```
NAME                    STATUS    AGE   CLAIMED   SHUTDOWN_TIME   PAUSE_TIME   RECYCLEDCOUNT   MESSAGE
hermes-exec-sbs-xxxxx   Running   90s   false
```

执行身份由镜像决定。`code-interpreter` 镜像只允许非 root 的 `user`（uid 1000，`$HOME=/home/user`），插件的执行身份要与之匹配，见 [3.4](#34-配置项)。

---

## 3. 安装执行后端插件

### 3.1 安装与配置

插件随本文一起发布在 `openkruise/agents` 仓库的 `examples/hermes/plugin` 子目录。用 Hermes 的插件安装命令直接从该子目录安装，装完即启用：

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --yes-deps --enable
```

`#` 后面是仓库内的子目录路径。`--yes-deps` 让依赖安装在非交互环境下完成，`--enable` 省去单独的启用步骤。生产环境加 `--ref <40位commit SHA>` 锁到具体提交。

再选为执行后端并指向预热池。配置键沿用 Hermes 的 `terminal.*` 命名：

```bash
hermes config set terminal.backend openkruise_agent_sandbox
hermes config set plugins.isolation in_process
hermes config set terminal.oka_sandbox_template hermes-exec-sbs
```

**`plugins.isolation` 必须是 `in_process`。** `host` 隔离下环境对象无法跨宿主边界，创建会被拒绝。

接着配置沙箱连接。`E2B_API_KEY` 经 profile 的 secret store 解析：多 profile 下不会读到别的账号的 key，单 profile 部署时仍会回落进程环境变量。所以要写进 `$HERMES_HOME/.env`（权限 600），别只依赖进程环境：

```bash
export E2B_DOMAIN=<你的域名>
# 用编辑器往 $HERMES_HOME/.env 追加一行：E2B_API_KEY=<你的API Key>
```

`E2B_DOMAIN` 与 `SSL_CERT_FILE` 放进程环境即可，建议写进 shell profile 持久化。API Key 从 sandbox-manager 获取，建议使用 Team key，参见[API Key 与团队管理](https://openkruise.io/zh/kruiseagents/user-manuals/api-keys-and-teams)。

宿主机出网受限、依赖准备无法完成时，用 `--no-deps` 只装插件本体（装完处于禁用态），把依赖装进 Hermes 所在解释器后再启用：

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --no-deps
uv pip install --python ~/hermes-agent/.venv/bin/python "e2b==2.50.0"
hermes plugins enable openkruise-agent-sandbox
```

### 3.2 插件文件与依赖

装好后插件目录在 `$HERMES_HOME/plugins/openkruise-agent-sandbox`，结构如下：

```
openkruise-agent-sandbox/
├── plugin.yaml          插件声明
├── pyproject.toml       Python 依赖声明
├── __init__.py          注册入口
├── provider.py          后端提供者：分类、健康检查、创建环境
├── env.py               执行环境：命令执行与空闲收尾
└── process_handle.py    流式进程句柄
```

`plugin.yaml` 声明插件类型、依赖与自定义配置键：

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

`pyproject.toml` 的依赖声明优先于 `python_dependencies`：

```toml
[project]
name = "hermes-openkruise-agent-sandbox"
version = "0.1.0"
requires-python = ">=3.11"
dependencies = [
    "e2b==2.50.0",
]
```

为保持与 v1 API 兼容，本文固定使用 `e2b==2.50.0`，这是创建和连接操作仍使用 v1 API 的最新正式版本。自 `e2b==2.51.0` 起，`Sandbox.create()` 与 `Sandbox.connect()` 改为调用 v2 API。

`requires-python` 描述的是插件自身的兼容性；Hermes 本体需要 3.14，见 [1.3](#13-宿主机环境)。

注册入口只做一件事，把提供者交给 Hermes：

```python
from .provider import OpenKruiseSandboxProvider

def register(ctx) -> None:
    ctx.register_terminal_environment_provider(OpenKruiseSandboxProvider())
```

### 3.3 验证插件生效

```bash
hermes doctor | grep -i openkruise
```

预期输出：

```
  ✓ OpenKruise Agents Sandbox backend (configured)
```

`configured` 表示插件已加载，且池名、域名与 API Key 三项都已就位。缺任一项时该行不出现。

### 3.4 配置项

`config.yaml` 的 `terminal.*` 优先于同名环境变量。

| config 键 | 环境变量 | 默认 | 说明 |
|---|---|---|---|
| `terminal.oka_sandbox_template` | `OKA_SANDBOX_TEMPLATE` | 必填 | SandboxSet 名，不是镜像名 |
| `terminal.oka_sandbox_user` | `OKA_SANDBOX_USER` | 空 | 沙箱内执行身份，命令与文件操作共用。`code-interpreter` 镜像填 `user` 或留空 |
| `terminal.oka_sandbox_ttl` | `OKA_SANDBOX_TTL` | `3600` | 沙箱 TTL，单位秒 |
| `terminal.oka_sandbox_never_timeout` | `OKA_SANDBOX_NEVER_TIMEOUT` | `true` | `true` 由插件在会话收尾时休眠，`false` 由平台按 TTL 定时休眠，见 [5.2](#52-定时自动休眠) 与 [5.3](#53-流量唤醒) |
| `terminal.container_persistent` | — | `true` | `true` 时空闲收尾休眠沙箱，`false` 时销毁沙箱 |
| — | `E2B_DOMAIN` | 必填 | sandbox-manager 域名 |
| — | `E2B_API_KEY` | 必填 | 经 profile secret store 解析 |

`terminal.oka_sandbox_*` 已在 `plugin.yaml` 的 `config_keys` 中声明，`hermes config set` 不会提示未识别键。

### 3.5 核心实现

一个执行后端只需要实现两个方法：`_run_bash()` 执行命令，`cleanup()` 处理空闲收尾。命令编排、shell 快照重放、工作目录回传与文件拉取由 `BaseEnvironment` 基类提供。

`_run_bash()` 把命令送进沙箱：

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

三个要点：

- stdin 落成临时文件再重定向。`files.write` 没有 mode 参数，写入后补 `chmod 600`，且 chmod 与写入用同一身份。
- SDK 固定以 `/bin/bash -l -c` 起进程，login 语义由内层再包一层 `bash` 表达。
- `background=True` 让输出按 chunk 到达，`StreamingProcessHandle` 边到边写管道。命令超时时已产出的部分仍留得住。

`cleanup()` 决定空闲时沙箱的去向：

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

`force_remove` 很关键：Hermes 自身的 teardown 会传 `force_remove=True`，且只有签名接受该参数时才转发。缺了它，探测沙箱只会被 pause、永不回收。`_suspend()` 对 `pause()` 做有界重试，因为状态转换未收尾时 pause 可能瞬时失败。完整实现见 [plugin/env.py](./plugin/env.py)。

先把沙箱内的技能与缓存副本同步回宿主机，再按配置选择休眠或销毁。

沙箱复用按 metadata 过滤：`Sandbox.list(query=SandboxQuery(metadata={...}))` 命中同一会话的已有沙箱后 `connect()`，paused 的沙箱在这一步被唤醒。沙箱已被平台回收时重建并重跑会话初始化。

凭据边界：插件无条件从每个子进程剥离 `E2B_API_KEY`、`E2B_ACCESS_TOKEN` 与 `E2B_ADMIN_KEY`。**不要用 `Sandbox.create(envs=...)` 传密钥**，该值会明文持久化进沙箱注解 `agents.kruise.io/init-runtime-request`，有读沙箱权限即可读到。`commands.run(envs=...)` 不落沙箱资源，但在沙箱内仍可见。

完整代码见 [plugin 子目录](./plugin/)。

---

## 4. 发起对话

### 4.1 一次性对话

用 `--query-file` 传入提示词，文本不被 shell 解释，引号与反引号原样保留：

```bash
cat > prompt.txt <<'EOF'
请创建目录 /tmp/demo 并在其中建文件 keep.txt，内容恰好一行：hello-sandbox
EOF

hermes chat --query-file prompt.txt --oneshot
```

预期 agent 自主调用工具建目录与文件，末尾打印会话 id 与工具调用次数：

```
Messages:       4 (1 user, 2 tool calls)
```

`--oneshot` 每次新建会话，因而每次新建沙箱。跨进程保持同一会话用 `--resume`，同一会话的多轮对话复用同一个沙箱：

```bash
hermes chat --resume latest
```

### 4.2 常驻 gateway 与 OpenAI 兼容接口

一次性对话适合脚本与批处理。要让助理长期在线、供上层应用调用，起常驻 gateway。

先把 API 凭据写进 `$HERMES_HOME/.env`，再启动：

```bash
# 用编辑器往 $HERMES_HOME/.env 追加一行：API_SERVER_KEY=<不少于16字符的随机串>
export API_SERVER_ENABLED=true
export API_SERVER_HOST=127.0.0.1
export API_SERVER_PORT=8642

hermes gateway restart
```

`gateway restart` 是**前台运行**，另开一个终端发请求。`hermes chat` 会自动拉起一个 gateway，直接 `gateway run` 会因已有进程服务同一 profile 而立即退出。

就绪判据用需鉴权的接口。`/health` 不鉴权，旧进程也能答 200，用它判断会把新凭据打到旧进程上：

```bash
export HERMES_API_KEY=<.env 中的 API_SERVER_KEY>
curl -s -H "Authorization: Bearer $HERMES_API_KEY" http://127.0.0.1:8642/v1/models
```

预期输出：

```json
{"object": "list", "data": [{"id": "hermes-agent", "object": "model", "owned_by": "hermes"}]}
```

不带凭据时该接口返回 401。

发起对话：

```bash
curl -s -H "Authorization: Bearer $HERMES_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"hermes-agent","messages":[{"role":"user","content":"用一句中文介绍你自己"}]}' \
  http://127.0.0.1:8642/v1/chat/completions
```

回复在 `choices[0].message.content` 中。

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `model` | 填 gateway 对外提供的服务名，默认 `hermes-agent`，取自 profile 名。它不是上游模型名，实际模型由 `model.default` 决定 |
| `API_SERVER_HOST` | 本文绑 `127.0.0.1`，只供宿主机本地调用。执行面在沙箱里，gateway 不需要对外暴露 |
| 客户端超时 | 单次请求含系统提示与工具定义，耗时随模型服务算力变化，建议不小于 180 秒 |
| 会话保持 | 带 `X-Hermes-Session-Id` 头可钉住同一个沙箱，见 [5.4](#54-会话保持与沙箱复用) |

### 4.3 工具落点验证

模型回复里的「已创建」不作为判据。从沙箱外独立读回产物。插件从 profile 读 API Key，独立脚本需要进程环境，所以在已导出 `E2B_DOMAIN`、`E2B_API_KEY` 与 `SSL_CERT_FILE` 的终端里执行：

```python
from e2b import Sandbox
from e2b.sandbox.sandbox_api import SandboxQuery

p = Sandbox.list(query=SandboxQuery(metadata={"hermes_backend": "openkruise_agent_sandbox"}))
items = []
while p.has_next:
    items += p.next_items()

for i in items:
    # connect() 会唤醒 paused 沙箱并重设倒计时，所以跳过非 running 的
    if str(i.state).lower() != "running":
        continue
    s = Sandbox.connect(i.sandbox_id)
    try:
        print(i.sandbox_id, s.files.read("/tmp/demo/keep.txt", user="user"))
    except Exception:
        print(i.sandbox_id, "无该产物")
```

只读 running 的沙箱。对 paused 沙箱调 connect 会把它唤醒并重设空闲倒计时，那不是只读操作。

预期其中一个沙箱读回 `hello-sandbox`，其余沙箱没有该文件。同时在宿主机上执行 `ls /tmp/demo`，预期报 `No such file or directory`。

两条判据合起来说明工具执行发生在沙箱内：产物只在沙箱里，宿主机上没有。

`SandboxPaginator` 不支持直接迭代，要用 `while p.has_next: p.next_items()` 取完。

---

## 5. 进阶使用

本章的 Python 片段都在已导出 `E2B_DOMAIN`、`E2B_API_KEY` 与 `SSL_CERT_FILE` 的终端里执行。

### 5.1 休眠与唤醒

让沙箱休眠可以释放 CPU 与内存；需要时再唤醒。

本文在 [2.1](#21-通过-sandboxset-部署) 显式声明了 `pauseStrategy: {type: Stop}`。该策略下：

| 内容 | 是否保留 |
|---|---|
| 挂载卷（PVC）上的数据 | **保留** |
| 沙箱根文件系统（含工作区文件与 shell 快照） | 不保留 |
| 进程内存与运行中的进程 | 不保留 |
| 沙箱身份（Sandbox ID） | **保留** |
| 宿主机的会话历史、长期记忆、技能源文件 | **保留**（不受沙箱生命周期影响） |

手动休眠与唤醒，沙箱 ID 从 [4.3](#43-工具落点验证) 的列表取：

```python
from e2b import Sandbox

sbx = Sandbox.connect("<你的沙箱ID>")

# 休眠，释放算力
sbx.pause()

# 唤醒并重新连接
sbx = Sandbox.connect(sbx.sandbox_id)
```

实测休眠约 4–7 秒、唤醒约 3–11 秒，唤醒后沙箱身份不变，挂载卷上的文件仍可读。**休眠与唤醒耗时都随实例状态波动，调用侧请预留足够超时**，不要按最短一次的值设置。

🔴 **唤醒后工作区是空的**。实测把第一轮对话写下的 `/tmp/oka-r/a.txt` 在休眠后读回，得到 `No such file or directory`；`/home/user` 下的 shell 快照文件也一并消失，只剩镜像自带的 `.bashrc` 与 `.profile`。下一轮对话仍能续接同一会话（会话历史在宿主机），但 agent 看不到上一轮在沙箱里留下的文件。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| 休眠策略 | 显式写 `pauseStrategy: {type: Stop}`。策略决定保留范围，不要依赖默认值 |
| 续接范围 | 跨休眠续接的是**会话与沙箱身份**。工作区文件与 shell 快照不保留 |
| 工作数据落点 | 需要跨休眠保留的产物写入挂载卷，见 [5.5](#55-挂载独立云盘) |
| 长连接 | 唤醒后 WebSocket、SSE、gRPC 不会自动恢复，需客户端主动重连 |
| 休眠保留时长 | 通过 `e2b.agents.kruise.io/reserve-paused-sandbox-duration` 设置，取 Go duration 格式（7 天写 `168h`，不支持 `7d`），到期未唤醒的实例会被删除 |
| 回收 | `never_timeout=true` 下休眠的沙箱不自动回收。批量或一次性调用结束后显式 `kill()` |

更多说明参见[休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume)。

### 5.2 定时自动休眠

希望平台按固定时长自动休眠、不依赖插件收尾时，把 `terminal.oka_sandbox_never_timeout` 设为 `false`。插件传 `lifecycle={"on_timeout": "pause", "auto_resume": True}`，由平台按 TTL 到时休眠。

TTL 到点即休眠，不判断沙箱是否仍有命令在执行。把 `oka_sandbox_ttl` 设得比最长的单条命令更久，否则长命令会被中途冻结。

```bash
hermes config set terminal.oka_sandbox_never_timeout false
hermes config set terminal.oka_sandbox_ttl 600
```

**唤醒后重新计时的倒计时有 5 分钟下限：按 `max(设定值, 300s)` 重新计时。** 创建时的首次倒计时按设定值生效，设 `ttl=60` 约 60 秒后休眠。沙箱被唤醒后，倒计时从唤醒时刻按 `max(设定值, 300s)` 重新计时。按上面设置的 `ttl=600`，要再等 600 秒才会第二次休眠。观测窗口必须超过该值，否则会误判成平台没有休眠。

创建沙箱时两项必须显式设置，插件已按此实现：

| 参数 | 要求 |
|---|---|
| `on_timeout` | 必须设 `pause`。API 默认是 `kill`，不设会销毁工作区 |
| `auto_resume` | 设 `True`，挂载 gateway 的流量唤醒规则。gateway 把并发唤醒请求合并到同一次操作，与插件的 `connect()` 共存不冲突 |

观察休眠是否触发，用 kubectl 读相位与时间字段。不要用 SDK 轮询探活，唤醒会重设倒计时：

```bash
kubectl get sandbox <沙箱名称> -n default \
  -o jsonpath='{.status.phase}{"\n"}{.spec.pauseTime}{"\n"}'
```

预期 TTL 到点后 `phase` 从 `Running` 变为 `Paused`。

更多说明参见[自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume)。

### 5.3 流量唤醒

执行环境睡了、助理没睡。默认配置 `terminal.oka_sandbox_never_timeout=true` 下，插件给沙箱设 `never-timeout` 注解关掉平台的 TTL 计时器，在会话收尾时主动 `pause()`；下一轮对话照常发，沙箱自动唤醒，沙箱身份原样续接。宿主机上的 gateway 进程、会话历史与长期记忆全程不受影响，休眠期间 `/health` 与 `/v1/models` 持续返回 200。

用相位变化验证，沙箱 ID 从 [4.3](#43-工具落点验证) 的列表取：

```bash
# 第一轮对话结束后
kubectl get sandbox <沙箱名称> -n default -o jsonpath='{.status.phase}'

# 照常发下一轮对话，不调用任何唤醒接口
hermes chat --resume latest --query-file prompt.txt

# 对话期间
kubectl get sandbox <沙箱名称> -n default -o jsonpath='{.status.phase}'
```

预期第一条输出 `Paused`，第三条输出 `Running`。

唤醒由流量触发：请求到达 Sandbox Gateway 即唤醒沙箱。SDK 的 `commands.run` 与 `files.write` 同样经 gateway，同样触发唤醒，调用侧不必先 `connect()`。

两个前提缺一不可：Gateway 开启 `enable-wake-on-traffic`（gateway 级开关），且创建沙箱时传 `lifecycle.auto_resume=True`。插件已默认传入后者。

核对 gateway 开关：

```bash
kubectl get cm envoy-config -n sandbox-system -o yaml | grep -A 1 wake-on-traffic
```

预期输出：

```
                              enable-wake-on-traffic: true
                              wake-timeout-seconds: 600
```

验证唤醒：让沙箱休眠后直接发一条命令，不调用 `connect()`。

```python
from e2b import Sandbox

sbx = Sandbox.connect("<你的沙箱ID>")
sbx.pause()

# 不 connect，直接发命令
print(sbx.commands.run("echo awake", user="user").stdout)
```

预期输出 `awake`，沙箱相位从 `Paused` 回到 `Running`。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| 与 `never-timeout` 的关系 | 不互斥。插件主动 `pause()` 的沙箱 `spec.pauseTime` 为空，流量唤醒照样生效 |
| `auto_resume=False` | 流量唤醒不生效，请求报 `healthy sandbox not found`，相位保持 `Paused` |
| **客户端要带重试** | 实例刚转为休眠时底层动作可能仍在收尾，此时的唤醒请求会被网关快速拒绝并返回 503。稍等后重试即可成功 |
| `wake-timeout-seconds` | gateway 等待沙箱就绪的上限，超时返回 `503 sandbox wake failed` |
| 鉴权 | gateway 先鉴权再考虑唤醒。凭据缺失或错误返回 401，沙箱保持休眠 |
| 认领状态 | 只对已认领实例生效，未认领的预热池成员返回 502 |
| 并发唤醒 | gateway 把并发请求合并到同一次 resume，与插件的 `connect()` 共存不冲突 |
| 唤醒后计时 | 走 TTL 休眠的沙箱，唤醒后倒计时按 5 分钟下限重新计时，见 [5.2](#52-定时自动休眠) |

更多说明参见[自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume)。

### 5.4 会话保持与沙箱复用

gateway 按会话 id 复用沙箱。带上 `X-Hermes-Session-Id` 头，同一个头始终落在同一个沙箱，不同头各自新建：

```bash
curl -s -H "Authorization: Bearer $HERMES_API_KEY" \
  -H "Content-Type: application/json" \
  -H "X-Hermes-Session-Id: user-alice" \
  -d '{"model":"hermes-agent","messages":[{"role":"user","content":"请创建目录 /tmp/alice 并建文件 mine.txt，内容恰好一行：alice"}]}' \
  http://127.0.0.1:8642/v1/chat/completions
```

把 `X-Hermes-Session-Id` 换成 `user-bob` 再发一次，会新建一个沙箱。两个沙箱的工作区互不可见——alice 的沙箱只有 alice 的文件，bob 的沙箱只有 bob 的文件，双向都成立。

实测同一个头配不同提示词，沙箱集合不变，且第二轮明显更快（3.7 秒对首轮 10.2 秒）；换一个头则新增一个沙箱。

不带该头时，会话 id 从提示词内容派生，每个请求新建沙箱。要钉住「一个用户一个沙箱」，必须带这个头。

沙箱的 metadata 记录了会话归属，可据此核对：

```python
from e2b import Sandbox

print(Sandbox.connect("<你的沙箱ID>").get_info().metadata.get("hermes_task_id"))
```

预期输出形如 `session:agent:main:api_server:dm:user-alice`。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| 会话头 | `X-Hermes-Session-Id`，由调用方按用户或会话分配 |
| 不带头 | 会话 id 从提示词内容派生，每请求新建沙箱 |
| CLI 路径 | `hermes chat --resume latest` 跨进程保持同一会话，复用同一沙箱 |
| **探测沙箱** | 进程内首次构建 prompt 时会额外产生一个 `hermes_task_id` 为 `prompt-backend-probe` 的短命沙箱。Hermes 缓存探测结果，长驻 gateway 只探一次而非每请求一次，且本后端在探测结束时 kill 掉它。定位会话沙箱要按 `hermes_task_id` 前缀 `session:` 判定，**不能取列表第一个** |
| 清理 | 一次性调用产生的沙箱在 `never_timeout=true` 下不自动回收，用完显式 `kill()` |

### 5.5 挂载独立云盘

沙箱根文件系统不跨休眠保留。需要保留 agent 产出的工作数据时，为每个实例自动创建一块独立云盘。

先创建 StorageClass：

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

再在 SandboxSet 中声明卷模板与挂载点。以下是**修改现有对象的字段**，不是独立清单：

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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `provisioner` / `parameters.type` | 云盘提供方与云盘类型，按集群实际的 CSI 驱动填写 |
| `mountPath` | 必须是空目录。让 agent 把需要保留的产物写到该路径下 |
| **`fsGroup`** | **必须设置**，取沙箱执行身份的 GID。新格式化的云盘属主是 root，不配 `fsGroup` 时非 root 身份写入报 `Permission denied`。`code-interpreter` 镜像的执行身份是 uid/gid 1000 |
| 生命周期 | 控制器为每个实例创建名为 `pvcdata-<沙箱名>` 的 PVC，其 ownerReference 指向该 Sandbox。沙箱删除时 PVC 级联删除，`reclaimPolicy: Delete` 下云盘随之释放 |
| 跨休眠行为 | 实测休眠→唤醒后云盘上的文件仍在，根文件系统上的文件丢失 |
| 适用数据 | 单实例生命周期内需要跨休眠保留的数据。**云盘随沙箱销毁释放，不是跨实例的持久化存储**；长期记忆与会话历史仍在宿主机 |

更多说明参见[存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template)。

---

## 6. 最佳实践建议

1. **执行身份**：按镜像设定 `terminal.oka_sandbox_user`。`code-interpreter` 镜像用 `user`，命令与文件操作共用同一身份。
2. **凭据边界**：模型 key 与 E2B key 只放宿主机的 `$HERMES_HOME/.env`，权限 600，配置里只写 `${...}` 引用，不进沙箱。只注册技能确实要在沙箱内使用的凭据文件——它们会上传进沙箱且不回传。不要用 `Sandbox.create(envs=...)` 传密钥，该值会明文持久化进沙箱注解 `agents.kruise.io/init-runtime-request`。
3. **休眠策略与数据落点**：显式声明 `pauseStrategy: {type: Stop}`。工作区文件与 shell 快照不跨休眠保留，需要保留的产物写入挂载卷，并为 Pod 设置 `fsGroup`。
4. **休眠超时**：休眠与唤醒耗时都随实例状态波动。调用侧按最长一次预留超时，不要按最短一次设置。
5. **唤醒重试**：实例刚转休眠时唤醒请求可能返回 503，客户端必须带重试。
6. **定时休眠下限**：用平台 TTL 自动休眠时，唤醒后的倒计时按 5 分钟下限重新计时。观测与告警窗口都要超过 300 秒。
7. **及时清理**：`never_timeout=true` 下休眠的沙箱不自动回收。批量与一次性调用结束后显式 `kill()`，并为休眠实例设置保留时长。
8. **状态传递**：shell 的工作目录与环境变量不跨环境对象续接。需要跨命令保留的状态写入文件。
9. **模型选型**：选择支持工具调用（tool calling）的模型，上下文不小于 64,000 tokens，按单次请求 3–4 万 tokens 估算算力。
10. **网络隔离**：生产环境用 `TrafficPolicy` 收敛沙箱出网范围，见 [1.6](#16-配置出网策略可选)。

---

## 7. 参考文档

本文引用的外部文档汇总如下。

| 主题 | 链接 | 引用章节 |
|---|---|---|
| 上游项目 | [Hermes Agent](https://github.com/NousResearch/hermes-agent) | 导语、1.4 |
| 姊妹篇 | [运行 Hermes Agent 沙箱](./agent-in-sandbox-zh_CN.md) | 0 |
| 产品概述 | [OpenKruise Agents 核心概念](https://openkruise.io/zh/kruiseagents/core-concept) | 0 |
| 安装 | [安装](https://openkruise.io/zh/kruiseagents/installation) | 1.1 |
| 域名与证书 | [通过自签名证书以 E2B 协议访问 sandbox-manager](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert) | 1.2 |
| 域名与证书 | [使用 cert-manager 管理自签证书](https://openkruise.io/zh/kruiseagents/best-practices/cert-manager) | 1.2 |
| 凭据管理 | [API Key 与团队管理](https://openkruise.io/zh/kruiseagents/user-manuals/api-keys-and-teams) | 3.1 |
| 执行后端插件 | [plugin 子目录](./plugin/) | 3.5 |
| 休眠与唤醒 | [休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume) | 5.1 |
| 定时休眠与流量唤醒 | [自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume) | 5.2、5.3 |
| 独立云盘 | [存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template) | 5.5 |
| 网络隔离 | [流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control) | 1.6、6 |

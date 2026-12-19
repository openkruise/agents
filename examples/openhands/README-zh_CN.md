# 运行 OpenHands Agent 沙箱

本文介绍如何把 **OpenHands Agent SDK** 的 agent-server 部署到 **OpenKruise Agents** 预热池中，从驱动机通过 E2B 兼容接口认领沙箱、激活会话、发起对话，并管理休眠与唤醒。

OpenHands 的 agent 与工具在**同一进程内**执行，因此把 agent-server 整体放进沙箱后，agent 的终端与文件操作天然落在沙箱内，无需改造任何工具。

---

## 0. 基本概念

### OpenHands Agent SDK

OpenHands Agent SDK 是一套用于构建编码 agent 的 Python 库，由四个包组成：

| 包 | 职责 |
|---|---|
| `openhands-sdk` | 核心抽象：Agent、Conversation、LLM、Tool、Workspace、Event |
| `openhands-tools` | 内置工具：终端、文件编辑器、搜索等 |
| `openhands-workspace` | 工作区实现：本地、远程 API 等 |
| `openhands-agent-server` | 把上述能力包成 HTTP + WebSocket 服务 |

要求 **Python ≥ 3.12**。本文使用 **1.68.0**（四个包版本号一致）。

它与 OpenHands 主应用是不同产物：主应用是完整的 Web 产品，SDK 是可嵌入你自己程序的库。本文接入的是 SDK。

### 部署形态

本文采用 agent 和命令执行后端跑在同一个沙箱里的部署方式，因为这符合 OpenHands 官方社区的设计取向。官方[《Design Principles》](https://docs.openhands.dev/sdk/arch/design)的第一条原则是「隔离可选，而非强制沙箱」：

> **Sandboxing should be opt-in, not universal.** When isolation is needed, the same stack can be transparently containerized, maintaining flexibility without complexity.

官方采取这个方向有两条理由。一是与 MCP 的执行模型对齐——MCP（Model Context Protocol，一种工具接入协议）假设工具在本地执行、直接访问用户环境：

> with the rise of the Model Context Protocol (MCP), which assumes local execution and direct access to user environments

agent 与工具同进程，工具才看得到 agent 所在的那个环境。二是隔离不必靠拆分来换：需要隔离时把整个栈一起容器化即可。

官方对 agent-server 的定位与此一致——它就是「跑在沙箱里的服务」（server that runs inside sandbox）。

### agent-server 与执行拓扑

agent-server 是一个 FastAPI 服务，默认监听 **8000** 端口，提供会话管理、bash 命令、文件读写等 REST 接口，以及事件流 WebSocket。

**agent 的推理循环与工具执行都在 agent-server 进程内**：

```
驱动机                                沙箱
┌──────────────────────┐            ┌────────────────────────────────┐
│ Workspace            │  HTTP      │ agent-server                   │
│ RemoteConversation   │───────────▶│   ├─ Agent（推理循环）           │
│ （只是客户端代理）      │  WebSocket │   ├─ 终端执行器（tmux）          │
│                      │◀───────────│   └─ 文件编辑器执行器             │
└──────────────────────┘   事件流    └────────────────────────────────┘
```

驱动机上的 `Conversation` 对象是**远程代理**，本身不跑 agent。

### 启动命令与运行身份

官方镜像没有 `CMD`，入口是 `tini -- /usr/local/bin/openhands-agent-server`。

| 项 | 值 |
|---|---|
| 运行身份 | uid/gid **10001** |
| 工作目录 | `/`（镜像预创建 `/workspace/project`） |
| 监听端口 | 8000 |
| 绑定地址 | **配了会话密钥则绑 `0.0.0.0`，否则绑 `127.0.0.1`** |

**必须配会话密钥**：不配密钥时服务端只绑 loopback，网关无法连入；而显式 `--host 0.0.0.0` 且无密钥会拒绝启动。

两个密钥各自独立、都必须设置：

| 环境变量 | 作用 |
|---|---|
| `OH_SESSION_API_KEYS_0` | 校验请求头 `X-Session-API-Key`，保护 `/api/*` |
| `OH_SECRET_KEY` | 加密随会话存储的敏感值。**必须跨重启保持稳定**，否则旧密文不可解 |

### 暖池与延迟激活

agent-server 原生支持「先起进程、后注入配置」的暖池模式，其中 dormant 指「进程已经起好、配置还没注入」的待命状态：

```
dormant ──(POST /api/init)──▶ initializing ──▶ ready
```

| 状态 | `/health`、`/ready` | `GET /api/init` | `/api/*` |
|---|---|---|---|
| dormant | 200 | 200 `state: dormant` | **503** |
| initializing | 200 | 200 | **503** |
| ready | 200 | 200 `state: ready` | 正常 |

由 `OH_DEFERRED_INIT=true` 开启。预热池成员在认领前就已把服务起好，认领后只需一次 `POST /api/init` 注入本次会话专属的密钥与路径。

**判断沙箱能不能用，要请求 `/api/*`，不要只看 `/ready`。** 沙箱还没就绪时，`/health` 和 `/ready` 就已经返回 200 了，只有 `/api/*` 会返回 503。

### 数据持久化

agent-server 把会话数据写在进程工作目录下：

```
workspace/
├── bash_events/
├── conversations/
└── project/
```

**这些路径必须落在挂载卷上。** 本文的休眠采用 `Stop` 策略，Pod 会被重建，根文件系统上的内容不保留；只有挂载卷上的数据跨休眠存续。

用 `OH_CONVERSATIONS_PATH` 显式钉死绝对路径（如 `/workspace/conversations`），避免相对路径随工作目录变化产生歧义。

---

## 1. 准备工作

### 1.1 连接 OpenKruise Agents

你需要一个已安装 OpenKruise Agents 的 Kubernetes 集群，具备 `agents.kruise.io` 组的 CRD 与 E2B 兼容的 sandbox-manager 入口。安装方式参见 [安装](https://openkruise.io/zh/kruiseagents/installation)。

在驱动机上配置：

```bash
export E2B_DOMAIN=<你的沙箱域名>
export E2B_API_KEY=<你的E2B API Key>
# 入口若用自签证书，指向与系统 CA 合并后的 bundle
export SSL_CERT_FILE=/path/to/ca-combined.pem
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `E2B_DOMAIN` | sandbox-manager 的泛域名根，不带 `*` |
| `E2B_API_KEY` | 从集群侧 sandbox-manager 的运行时配置 Secret 中读取 |
| `SSL_CERT_FILE` | 必须是「沙箱 CA + 系统根证书」的合并文件。只指向沙箱自签 CA 会打断公网 HTTPS |

自签证书配置参见 [使用自签证书](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)。

### 1.2 配置动态存储

工作区需要持久化存储。先创建 StorageClass：

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: openhands-disk-sc
provisioner: <CSI提供方>
parameters:
  type: <云盘类型>
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
allowVolumeExpansion: true
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `provisioner` | 你所用平台的云盘 CSI provisioner 名 |
| `parameters` | 云盘类型参数，按平台文档填写 |
| `volumeBindingMode: WaitForFirstConsumer` | 延迟绑定，先调度 Pod 再按可用区创建云盘 |
| `reclaimPolicy` | `Delete` 表示沙箱删除时一并回收云盘；要保留数据改为 `Retain` |

### 1.3 出口网关证书

出口网关对凭据注入白名单内的域名做 TLS 拦截，沙箱必须信任其 CA，否则模型调用会因证书校验失败而报错。

从集群取出**只含证书**的 CA（该 Secret 另含私钥，只取 `ca.crt`）：

```bash
kubectl -n <出口代理命名空间> get secret agentio-mitm-ca \
  -o jsonpath='{.data.ca\.crt}' | base64 -d > mitm-ca.crt
```

建成 ConfigMap：

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: oh-mitm-ca
  namespace: default
data:
  mitm-ca.crt: |
    -----BEGIN CERTIFICATE-----
    <上一步取出的证书内容>
    -----END CERTIFICATE-----
```

```bash
kubectl apply -f oh-mitm-ca-configmap.yaml
```

---

## 2. 部署 OpenHands 预热池

### 2.1 bootstrap 密钥

暖池成员在认领前处于 dormant，此时也需要一个会话密钥才能让服务端绑 `0.0.0.0`。这个 bootstrap 密钥在认领时会被**整体替换**为本次会话专属密钥。

```bash
kubectl -n default create secret generic openhands-bootstrap \
  --from-literal=bootstrap-session-key="$(openssl rand -hex 32)" \
  --from-literal=bootstrap-secret-key="$(openssl rand -hex 32)"
```

把 `bootstrap-secret-key` 的值投递到驱动机内存盘（权限 600），供激活时鉴权使用：

```bash
# 驱动机上，umask 077 后以不回显方式读入
umask 077
read -rs K; printf '%s' "$K" > /dev/shm/oh-bootstrap-key; unset K
chmod 600 /dev/shm/oh-bootstrap-key
```

`POST /api/init` 的 `X-Init-API-Key` 头取的就是 `OH_SECRET_KEY`，因此这里投递的是 `bootstrap-secret-key`。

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

**关键配置说明：**

| 字段 | 说明 |
|---|---|
| `pauseStrategy.type: Stop` | **必须显式设置**。不配时休眠会同步等待一个不会到来的快照，请求被网关超时截断，此后唤醒持续失败 |
| `runtimes` | `agent-runtime` 提供 E2B 命令与文件接口；`traffic-proxy` 提供出网管控与凭据注入 |
| `volumeClaimTemplates` | 每个沙箱自动生成独立云盘，挂到 `/workspace`。**这是唯一跨休眠保留数据的手段** |
| `securityContext.fsGroup: 10001` | 与镜像运行身份一致。不配时挂载点属 root，agent 写不进去 |
| `chmod 2775` | `fsGroup` 只保证挂点本身可写，新建子目录是 2755 无组写位，必须与 `mkdir` 同行显式补 |
| `command`/`args` | 只为先建目录、并入出口网关证书，再 `exec` 回官方入口 |
| 三个 `*_CERT_FILE`/`*_CA_BUNDLE` | litellm、requests、curl 各走各的信任路径，都要指到合并 bundle |
| `OH_ENABLE_VSCODE=false` | 关掉镜像默认开启的 VSCode 服务 |
| `LITELLM_LOCAL_MODEL_COST_MAP=True` | 用本地价目表，避免启动时联网拉取 |

### 2.3 配置凭据注入

沙箱内**只放占位 key**，真实模型 key 由出口网关注入。先把真实 key 存到出口代理的系统命名空间：

```bash
kubectl -n <出口代理命名空间> create secret generic openhands-model-key \
  --from-literal=apiKey=<真实模型API Key>
```

再建 SecurityProfile：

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
            - <模型服务域名>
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
              namespace: <出口代理命名空间>
          apiKey:
            targetHeaders:
              names:
                - authorization
            value:
              template: "Bearer {{ .Token }}"
```

**关键配置说明：**

| 字段 | 说明 |
|---|---|
| `selector` | 匹配 Pod 标签 `inject-model-key: "true"`，与 2.2 的模板标签对应 |
| `credentialRef.secret.namespace` | **必须是出口代理的系统命名空间**。放业务命名空间会报 `credential unavailable` 并阻断请求 |
| Secret 字段名 | 不显式指定字段时按 **`apiKey`** 取值 |
| `failStrategy: Block` | 取不到凭据就阻断，不放行原始请求 |
| `value.template` | `{{ .Token }}` 是固定写法，注入到 `authorization` 头 |

生效判据是出口代理的审计日志出现 `outcome: mutated` 并点名本规则，不是模型能答话：

```bash
kubectl -n <出口代理命名空间> logs deploy/agentio-epe --tail=200 | grep tokentransform
```

### 2.4 验证部署

```bash
kubectl apply -f openhands-sandboxset.yaml
kubectl get sandboxset openhands-sbs
```

预期输出：

```
NAME            REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS
openhands-sbs   1          1           1                 1
```

首次拉取镜像约需 1.5 GB 下载时间；后续同节点成员复用缓存。

---

## 3. 通过 E2B SDK 从预热池申请

### 3.1 初始化环境

```bash
pip install e2b==2.50.0 openhands-sdk==1.68.0 openhands-tools==1.68.0
```

为保持与 v1 接口兼容，本文示例固定使用 `e2b==2.50.0`。

### 3.2 网关访问令牌

网关默认开启访问鉴权（Helm 的 `gateway.pluginConfig.enableAuth` 默认为 `true`）。**所有经网关到 agent-server 的请求都要带 `X-Access-Token`**，值取认领后 SDK 持有的 envd 访问令牌。不带时一律返回 `401 unauthorized: invalid or missing access token`。

OpenHands SDK 的 HTTP 与 WebSocket 是两条独立通道，都要补：

```python
import websockets
from openhands.sdk.workspace import RemoteWorkspace

TOKEN = {"v": ""}          # 认领后填入 sbx._envd_access_token


class GatewayWorkspace(RemoteWorkspace):
    """HTTP 通道：_headers 会用于所有 REST 请求。"""

    gateway_token: str = ""

    @property
    def _headers(self):
        headers = super()._headers
        if self.gateway_token:
            headers["X-Access-Token"] = self.gateway_token
        return headers


def patch_websocket_headers():
    """WebSocket 通道：SDK 的 connect() 不传 header，鉴权走首帧 JSON，
    因此只能在客户端补一层。"""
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

**关键配置说明：**

| 项 | 说明 |
|---|---|
| 令牌来源 | `sbx._envd_access_token`，`Sandbox.create()` 返回后即可读 |
| HTTP 接法 | 子类化 `RemoteWorkspace` 覆写 `_headers`。`Conversation` 工厂按 `isinstance(RemoteWorkspace)` 判定，子类仍然成立 |
| WebSocket 接法 | 包装 `websockets.connect` 注入 `additional_headers` |
| 不生效的做法 | `e2b-traffic-access-token` 头只用于 JWT 模式；`Sandbox.traffic_access_token` 在默认模式下为空 |

### 3.3 认领并激活

认领得到的是 dormant 成员，需注入本次会话专属密钥：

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

预期输出：

```
200 {"state":"ready","error":null}
```

`session_api_keys` 是**整体替换**，bootstrap 密钥在本次认领后即失效。

### 3.4 配置模型

沙箱内只放占位 key，真实 key 由 2.3 的出口网关注入：

```python
from pydantic import SecretStr
from openhands.sdk import LLM

llm = LLM(
    usage_id="agent",
    model="openai/<模型名>",
    base_url="<模型API地址>",
    api_key=SecretStr("PLACEHOLDER-NOT-A-REAL-KEY"),
)
```

`base_url` 的域名必须与 SecurityProfile 的 `match.domains` 一致，否则不会被注入。

---

## 4. 访问 OpenHands Agent

### 4.1 发起对话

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

用沙箱内的真实文件反证工具确实落在沙箱里：

```python
print(sbx.commands.run("cat /workspace/project/FACTS.txt", user="openhands").stdout)
```

预期输出包含沙箱主机名 `openhands`，且驱动机上不存在该文件。

**`delete_on_close=False`**：默认值 `True` 会在 `close()` 时删除服务端会话，做休眠实验时必须关掉。

### 4.2 安全探针

部署后跑一次免 payload 的鉴权检查：

```python
print(http(base + "/api/conversations/count"))                      # 无会话密钥
print(http(base + "/api/conversations/count",
           headers={"X-Session-API-Key": session_key}))             # 本次会话密钥
print(http(base + "/api/conversations/count",
           headers={"X-Session-API-Key": bootstrap}))               # bootstrap
```

预期输出：

```
(401, ...)
(200, ...)
(401, ...)
```

bootstrap 密钥在认领后失效，是这套暖池协议的预期行为。

---

## 5. 进阶使用

### 5.1 休眠与唤醒

沙箱空闲时可以休眠释放算力。休眠采用 `Stop` 策略：**释放算力、重建 Pod，只保留挂载卷上的数据**。

```python
sbx.pause()
sbx = Sandbox.connect(sbx.sandbox_id)
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `pause()` | 休眠，实测约 **7 秒** |
| `connect()` | 唤醒。带独立盘的池需重新挂载云盘，实测约 **12 秒** |
| 跨休眠保留 | **挂载卷上的文件**，以及会话与沙箱身份 |
| 跨休眠不保留 | 根文件系统上的文件、运行中的进程与内存状态 |

**唤醒后必须重新激活。** Pod 是重建的，agent-server 回到 dormant，认领时注入的会话密钥随内存一起失效：

```python
TOKEN["v"] = sbx._envd_access_token
session_key = secrets.token_hex(32)
status, body = http(base + "/api/init", method="POST", body={
    "session_api_keys": [session_key],
    "secret_key": secrets.token_hex(32),
    "conversations_path": "/workspace/conversations",
}, headers={"X-Init-API-Key": bootstrap})
```

重新激活后用新密钥建会话即可继续工作，挂载卷上的产物与会话历史都还在。

**刚转入休眠就立刻发请求会被快速拒绝**，返回 `503 sandbox_wake_failed`——底层仍在收尾。客户端必须退避重试（间隔约 10 秒），不要把首次 503 当成唤醒失败。

### 5.2 TTL 自动休眠

不想手动管理休眠时，可以让沙箱按 TTL 自动休眠。认领时传 `lifecycle`：

```python
sbx = Sandbox.create(
    template=POOL,
    timeout=600,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `timeout` | 存活秒数，**从认领时刻起算** |
| `lifecycle.on_timeout` | 到期动作，**必须显式写 `"pause"`**。不写时由 API 决定，当前默认是 `kill`，到期直接销毁工作区 |
| `lifecycle.auto_resume` | 置 `True` 才允许流量唤醒 |
| `never-timeout` 注解 | 与 TTL 互斥。设了它就不按 TTL 休眠，休眠时机改由探针或手动调用决定 |

**`timeout` 必须大于冷启动耗时**。池里没有空闲成员时，认领会等待新沙箱拉镜像就绪，这段时间算在 TTL 内。让池容量 ≥ 并发认领数即可避开。

验证：

```bash
kubectl get sbx <沙箱名> -o jsonpath='{.status.conditions[?(@.type=="SandboxPaused")].status}{"\n"}'
```

预期输出（`timeout=60` 时，约 60 秒后）：

```
True
```

### 5.3 空闲探针自动休眠

TTL 按固定时长休眠，探针按真实活动休眠。给 SandboxSet 加探针与空闲策略（**以下是修改现有 SandboxSet 的字段，不是独立资源**）：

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

**前置**：集群已安装 OpenKruise，且 sandbox controller 开启 `KruiseIntegration` feature gate（默认关闭）。普通节点上的探针经 PodProbeMarker 与 kruise-daemon 执行，缺这两项时探针条件恒为 Unknown，休眠决策不会触发。

判据来自 agent-server 的落盘方式：每个事件写成 `events/` 目录下的一个 JSON 文件，所以「最近 60 秒有没有新事件文件」就等于「有没有在干活」。

**关键配置说明：**

| 字段 | 说明 |
|---|---|
| `exec` | 只支持 exec 探针。**退出码 0 表示探针执行成功，业务状态放在 stdout** |
| `find` 的起始路径 | 必须与激活时传的 `conversations_path` 一致 |
| `-path '*/events/*'` | **必须限定到 events 目录**。会话目录下的 `owner_lease.json` 由服务端周期性续租，把它算作活动会让探针永远报 active |
| `messageRegex` | 匹配探针 stdout，匹配即视为空闲 |
| `thresholdDuration` | 连续空闲多久才休眠，必填，无默认值 |

验证：

```bash
kubectl get sbx <沙箱名> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.message}{"\n"}{end}'
```

预期输出（agent 正在干活时）：

```
ProbeValid=True
agents.kruise.io/idle=True active
```

空闲后同一条件的 message 变为 `inactive`，持续超过 `thresholdDuration` 后进入休眠。实测最后一次事件写入后约 **96 秒**休眠，与「60 秒活动窗口 + 30 秒阈值 + 10 秒探针周期」一致。

### 5.4 流量唤醒

agent-server 本身监听 HTTP 端口，所以休眠中的沙箱可以被**外部请求直接唤醒并落到应用**，不需要先调 `Sandbox.connect()`：

```python
import time

for attempt in range(15):
    status, body = http(base + "/api/init")
    if status == 200:
        break
    time.sleep(10)
print(body)
```

预期输出：

```
{"state":"dormant","error":null}
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `lifecycle.auto_resume=True` | 认领时必须置 True，否则网关不做唤醒 |
| 网关 `enable-wake-on-traffic` | 集群级开关，需为 true |
| 首个请求的返回 | 刚转休眠时是 `503`，但该请求已触发唤醒；退避重试后拿到 200 |
| 唤醒后的状态 | **`dormant`**，需按 5.1 重新激活才能发起对话 |
| 唤醒后重新计时 | TTL 沙箱唤醒后倒计时重置为唤醒时刻 + **至少 300 秒** |

**测「休眠后由首个请求唤醒」时，要先关闭会话。** `Conversation` 的 WebSocket 会断线自动重连，重连请求经网关就等于一次流量唤醒，会把沙箱提前唤醒：

```python
conversation.close()      # delete_on_close=False 时只断连接，不删服务端会话
```

### 5.5 镜像与冷启动

官方镜像约 1.5 GB。落到无缓存的节点时需要完整拉取，认领耗时会主要由拉镜像构成。建议：

- 预热池保持足够副本，让认领落在已就绪成员上
- 生产环境把镜像 tag 钉到具体版本，不用浮动标签

---

## 6. 最佳实践建议

1. **版本钉死**：四个 OpenHands 包用同一版本号；E2B SDK 固定 `2.50.0` 以保持 v1 接口兼容。
2. **两个密钥都要设且分开**：`OH_SESSION_API_KEYS_0` 管接口鉴权，`OH_SECRET_KEY` 管落盘加密。
3. **真实模型 key 不进沙箱**：沙箱内只放占位值，真实 key 存出口代理系统命名空间的 Secret，由网关注入，并以审计日志 `outcome: mutated` 为生效判据。
4. **网关令牌两条通道都要补**：HTTP 子类化 `RemoteWorkspace`，WebSocket 包装 `websockets.connect`。只补一条会在订阅事件时超时。
5. **显式写 `pauseStrategy: Stop`**：不配会卡在等待快照，休眠与唤醒都不可用。
6. **要保留的数据一律落挂载卷**：根文件系统与进程状态不跨休眠。`fsGroup` 与建目录时的 `chmod 2775` 缺一不可。
7. **唤醒后重新激活**：Pod 重建后 agent-server 回到 dormant，必须重新 `POST /api/init` 并用新密钥建会话。
8. **TTL 取值大于冷启动耗时**：`timeout` 从认领时刻起算，池空时拉镜像的时间算在内。
9. **到期动作显式写 `pause`**：不写 `lifecycle.on_timeout` 时默认销毁，工作区一并丢失。
10. **探针判据只看事件文件**：`owner_lease.json` 由服务端周期性续租，算进活动会让探针永远判忙。
11. **用完即清理**：`never-timeout` 下沙箱不自动回收，脚本结束前显式 `kill()`。
12. **部署后跑一次免 payload 安全探针**：确认无密钥访问返回 401。

---

## 7. 参考文档

| 内容 | 链接 |
|---|---|
| OpenHands SDK 文档 | https://docs.openhands.dev/sdk |
| SDK 架构总览 | https://docs.openhands.dev/sdk/arch/overview |
| SDK 设计原则 | https://docs.openhands.dev/sdk/arch/design |
| Agent Server 包 | https://docs.openhands.dev/sdk/arch/agent-server |
| 暖池延迟激活 | https://docs.openhands.dev/sdk/guides/agent-server/deferred-init |
| OpenHands 源码 | https://github.com/OpenHands/software-agent-sdk |
| OpenKruise Agents 安装 | https://openkruise.io/zh/kruiseagents/installation |
| OpenKruise Agents 核心概念 | https://openkruise.io/zh/kruiseagents/core-concept |
| 使用自签证书 | https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert |
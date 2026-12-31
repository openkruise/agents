# 运行 DeepSeek Harness 工具执行沙箱

该示例演示如何通过 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 把 [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness)（下文简称 dsh）的命令与文件执行后端接入沙箱：dsh 本体运行在宿主机上，工具调用真正落进沙箱执行，agent 生成的代码只触达沙箱内的工作区。

## 0. 基本概念

### dsh 是什么

dsh 是 DeepSeek 开源的命令行编码 Agent，用 Node.js 编写，要求 Node ≥ 24.9。它的架构哲学是「一切皆插件」：每个能力是一个可插拔的**接缝**（seam），声明为上下文上的一个服务，例如 `ctx.subprocess`（子进程）、`ctx.fs`（文件系统）。实现某个接缝的包作为插件加载，注册成服务。

dsh 通过 `profile` 组织插件：一个 profile 是一组有序的插件 bundle，叠加用户 patch 层合成最终配置。`headless` profile 用于「回答一个任务后退出」，答案走 stdout、诊断走 stderr，适合无人值守编排。

### 执行模型与工具落点

本文把 dsh 本体留在宿主机上，只把命令与文件执行后端换成沙箱。

| 组件 | 落点 | 说明 |
|---|---|---|
| dsh 本体、profile、会话历史 | **宿主机** | agent 生成的代码碰不到这些 |
| 模型 API Key、模型调用 | **宿主机** | 模型请求从宿主机直发，沙箱内无任何模型凭据 |
| `bash` / 文件读写 / 编辑工具 | **沙箱** | 命令与文件操作真正落沙箱执行 |

**文件系统与子进程共享同一个执行世界，必须一起替换。** 只换子进程后端而文件系统仍指本地，会造成「命令在沙箱、文件在宿主机」的撕裂，表现为任务一直挂起而不是报错。本文的插件同时实现 `ctx.subprocess` 与 `ctx.fs`，并共用同一个沙箱实例。

dsh 的执行层是官方文档显式命名的可换接缝，把 provider 指向远端沙箱是既有设计意图：

> Filesystem and subprocess providers share one execution world, so pointing them at a remote sandbox moves Bash, PTY, and LSP with them, with no provider forks.

### 数据持久化

沙箱休眠采用 `Stop` 策略：释放算力、重建 Pod，**只保留挂载卷上的数据**。根文件系统上的文件、运行中的进程与内存状态都不跨休眠保留。

因此工作区必须落在 `volumeClaimTemplates` 创建的独立盘上。本文把沙箱工作区设为 `/opt/data/work`，它位于独立盘挂载点 `/opt/data` 之下，会话产物跨休眠保留。

---

## 1. 准备工作

### 1.1 安装 Node 与 dsh

dsh 本体运行在宿主机上，需要 Node ≥ 24.9 与 pnpm。以 Linux x64 为例，下载官方预编译包解压到专用目录：

```bash
# 下载满足 engines 的 Node 版本（示例为 v26.15.0）
curl -sfL https://nodejs.org/dist/v26.15.0/node-v26.15.0-linux-x64.tar.xz -o node.tar.xz
mkdir -p ~/dsh-runtime/node && tar -xJf node.tar.xz -C ~/dsh-runtime/node --strip-components=1
export PATH=~/dsh-runtime/node/bin:$PATH
node -v   # 预期 v26.15.0
npm install -g pnpm@9
```

钉确切版本安装 dsh 本体：

```bash
npm install -g @deepseek-ai/dsh@0.2.2-rc.5
dsh --version   # 预期 0.2.2-rc.5
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| Node 版本 | ≥ 24.9（dsh `engines` 要求）；示例使用 v26.15.0 |
| 安装方式 | 官方预编译 tarball 解压到专用目录，避免包管理器编译耗时 |
| dsh 版本 | 钉确切版本。dsh 的 `latest` 是 rc 版，官方承诺破坏性变更，生产不要随 `latest` 漂移 |

npm/npx 的 shebang 是 `#!/usr/bin/env node`，调用时务必让目标 Node 在 PATH 最前，否则会用错版本。

### 1.2 连接 OpenKruise Agents

你需要一个已安装 OpenKruise Agents 的 Kubernetes 集群，具备 `agents.kruise.io` 组的 CRD（SandboxSet、Sandbox 等）与 E2B 兼容的 sandbox-manager 入口。安装方式参见 [安装](https://openkruise.io/zh/kruiseagents/installation)。

sandbox-manager 通过一个域名暴露 E2B 兼容 API。在宿主机上配置：

```bash
export E2B_DOMAIN=<你的沙箱域名>
export E2B_API_KEY=<你的E2B API Key>
# 入口若用自签证书，指向与系统 CA 合并后的 bundle
export NODE_EXTRA_CA_CERTS=/path/to/ca-combined.pem
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `E2B_DOMAIN` | sandbox-manager 的泛域名根，不带 `*` |
| `E2B_API_KEY` | 从集群侧 sandbox-manager 的运行时配置 Secret 中读取 |
| `NODE_EXTRA_CA_CERTS` | Node 专用的 CA 入口。**Node 不读 `SSL_CERT_FILE`** |

CA bundle 必须是「沙箱 CA + 系统根证书」的合并文件。只指向沙箱自签 CA 会打断公网 HTTPS，导致模型调用与插件安装失败。自签证书配置参见 [使用自签证书](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)。

### 1.3 配置动态存储

工作区需要持久化存储。首先创建 StorageClass：

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: dsh-disk-sc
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
| `volumeBindingMode: WaitForFirstConsumer` | 延迟绑定，先调度 Pod 再根据可用区创建云盘 |
| `reclaimPolicy` | `Delete` 表示沙箱删除时一并回收云盘；要保留数据改为 `Retain` |

---

## 2. 部署执行环境预热池

### 2.1 通过 SandboxSet 部署

创建 SandboxSet 部署执行环境预热池。沙箱内不安装 dsh 本体，只需要一个带 shell 与 coreutils 的执行环境：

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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `runtimes: agent-runtime` | 注入 envd，E2B 的 `commands.run` 与 `files` 接口依赖它，缺省则全部不可用 |
| `runtimes: traffic-proxy` | 注入出网代理，配合 2.2 的 TrafficPolicy 管控沙箱出网 |
| `pauseStrategy.type: Stop` | 显式声明休眠策略。休眠时释放算力、重建 Pod，只保留挂载卷数据 |
| `volumeClaimTemplates` | 为每个沙箱自动创建独立云盘，PVC 名为 `pvcdata-<沙箱名>`，随沙箱删除级联回收 |
| `securityContext.fsGroup: 1000` | 值等于镜像运行 uid。非 root 身份挂卷必填，否则挂载看起来正常但写入被拒 |
| `command` | 建工作区目录并设为 `2775`。**容器 command 以 root 执行**，`mkdir` 建出的子目录默认没有组写位，而 `fsGroup` 只保证挂点本身可写；不设 `2775` 时以 uid 1000 执行的 `bash` 工具写工作区会 `Permission denied` |
| `hostname: sandbox` | 沙箱内主机名，用于确认命令确实落在沙箱 |
| `KUBERNETES_*` 置空 | 阻断沙箱内对 API Server 的默认服务发现 |

镜像需含 `/bin/bash` 与 `cp`/`mv`/`mkdir`/`stat`/`find` 等 coreutils。

镜像使用 `latest` 便于跟随上游更新。生产环境建议固定到具体版本标签，避免实例重建时镜像版本发生变化。若集群拉取公网镜像较慢，可将镜像转存到集群可达的镜像仓库。

### 2.2 配置出网访问

声明 `runtimes: traffic-proxy` 后，沙箱出网由 TrafficPolicy 决定。TrafficPolicy 是**白名单模型**：被选中的沙箱默认拒绝一切出网，必须显式放行 DNS 与所需目的地。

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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `selector.matchLabels` | 选中池模板打了 `app: dsh` 标签的沙箱 |
| 放行 `kube-dns` | **DNS 必须显式放行**，否则域名解析失败 |
| 拒 `100.100.100.200/32` | 阻断实例元数据端点 |
| 拒私网网段 | 阻断沙箱访问集群内网；按你的实际网段调整 |
| 末尾 `allow 0.0.0.0/0` | 放行公网。要收紧到指定目的地，把这条换成具体的 `cidr` 或 `service` |
| `ingress` 放行三个服务 | 网关、manager 与 controller webhook 需要访问沙箱；其余入向拒绝 |

规则按书写顺序匹配，私网拒绝必须排在公网放行之前。

### 2.3 验证部署

```bash
kubectl apply -f storageclass.yaml
kubectl apply -f trafficpolicy.yaml
kubectl apply -f sandboxset.yaml

# 查看预热池状态
kubectl get sbs dsh-sbs

# 预期输出
NAME      REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
dsh-sbs   1          1           1                 1                            xxxxxxxx         40s

# 查看可用的沙箱（两个条件合并进同一个 -l）
kubectl get sbx -l agents.kruise.io/sandbox-pool=dsh-sbs,agents.kruise.io/sandbox-claimed=false

# 预期输出
NAME            STATUS    AGE   CLAIMED   SHUTDOWN_TIME   PAUSE_TIME   RECYCLEDCOUNT   MESSAGE
dsh-sbs-xxxxx   Running   40s   false
```

确认工作区已就绪且对执行身份可写：

```bash
kubectl exec dsh-sbs-xxxxx -c sandbox -- sh -c \
  'stat -c "%n %U:%G %a" /opt/data/work; su -s /bin/sh user -c "id; touch /opt/data/work/_t && echo WRITE_OK"'

# 预期输出
# /opt/data/work root:user 2775
# uid=1000(user) gid=1000(user) groups=1000(user)
# WRITE_OK
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `stat` 输出 `2775` | 工作区目录有组写位。若是 `2755`，非 root 执行身份写不进去 |
| `su -s /bin/sh user -c` | **必须以执行身份验写入**。`kubectl exec` 默认是 root，root 写入恒成功，会掩盖权限问题 |
| `user` | 镜像内的执行用户名，按实际镜像替换 |

工具调用经 E2B 接口以该用户身份执行，与 `kubectl exec` 的默认 root 身份不同；只有按执行身份验证才与真实工具路径一致。

---

## 3. 安装执行后端插件

### 3.1 远程安装

插件从 OpenKruise Agents 仓库的 `examples/dsh/plugin/` 子目录远程安装。`dsh plugin` 把参数原样转给 pnpm，profile 是 pnpm workspace 根，`add` 必须带 `-w`：

```bash
# 基础依赖与 headless bundle
dsh plugin --profile neutral add -w \
  '@deepseek-ai/cordis@~4.1.0' \
  '@deepseek-ai/dsh-subprocess@0.2.2-rc.5' \
  '@deepseek-ai/dsh-fs@0.2.2-rc.5' \
  '@deepseek-ai/dsh-fs-patch@0.2.2-rc.5' \
  '@deepseek-ai/dsh-bash-local@0.2.2-rc.5' \
  '@deepseek-ai/dsh-headless@0.2.2-rc.5' \
  'e2b@2.50.0'

# OKA 执行后端（远程来源）
dsh plugin --profile neutral add -w \
  'github:openkruise/agents#path:examples/dsh/plugin/subprocess-oka' \
  'github:openkruise/agents#path:examples/dsh/plugin/fs-oka'
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `--profile neutral` | profile 名，首次使用自动初始化 |
| `-w` | profile 是 pnpm workspace 根，缺省报 `ERR_PNPM_ADDING_TO_ROOT` |
| `github:<org>/<repo>#path:<subdir>` | pnpm 的 GitHub monorepo 子路径依赖，默认分支 |
| `e2b@2.50.0` | 钉住 SDK 版本。2.51.0 起 create/connect 改用 v2 API，与本文接口不兼容 |

装好后 `package.json` 的 `dsh.profile.bundles` 应含 `@deepseek-ai/dsh-base` 与 `@deepseek-ai/dsh-headless`。

### 3.2 配置 profile

编辑 profile 目录下的 `cordis.patch.yml`（不是 `cordis.yml`，后者是空入口，配置树由 patch 层合成）：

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
        baseURL: https://<你的OpenAI兼容端点>/v1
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

**关键配置说明：**

| 配置 | 说明 |
|---|---|
| 禁用 `subprocess` / `fs-sandbox` / `bash-sandbox` | 关掉本地实现与 dsh 自带的进程沙箱，避免与远端后端冲突 |
| `subprocess-oka.config.template` | 预热池名，与 2.1 的 SandboxSet 一致 |
| `fs-oka.config.workspaceRoot` | 沙箱内工作区，必须落在独立盘上且对执行身份可写 |
| `working-directory.defaultDirectory` | 会话默认工作目录，与 `workspaceRoot` 一致 |
| `api: openai-completions` | 自定义 route 必须显式命名 wire protocol，字段名是 `api` 不是 `protocol` |
| `agent-default-model.provider` | 必须改为自定义 route 名，否则仍走原生 DeepSeek 路径 |
| `apiKeyEnv` | 按环境变量名引用 Key，配置里不写值 |

模型 Key 放在宿主机上，沙箱内不放任何模型凭据：

```bash
export DEEPSEEK_API_KEY=<你的模型API Key>
export DEEPSEEK_BASE_URL=https://<你的OpenAI兼容端点>/v1
```

patch 层禁用了内置 `permission` 插件，`--approval-policy never` 关闭审批交互，两者使工具调用无需逐次确认。这样做的前提是命令与文件操作都在沙箱内执行，隔离边界由沙箱承担。

### 3.3 验证配置生效

```bash
dsh --profile neutral --dump-config
```

在输出中确认三处：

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

以及 `agent-default-model.config.provider` 为 `oka`。只配 route 不改 `agent-default-model.provider`，agent 仍走原生 DeepSeek Messages 协议导致 404。

---

## 4. 发起对话

### 4.1 一次性 headless 对话

在宿主机上发起任务。工作目录由 `working-directory.defaultDirectory` 指定，**在沙箱内解析**，宿主机上不需要存在同名目录：

```bash
dsh --profile neutral --json --approval-policy never \
  'Use bash to run "echo DSH-OK && hostname && id", then write a file proof.txt with content HELLO-OKA, read it back, and report the content.'
```

**预期输出**（JSON 流，逐行事件）：

```json
{"type":"session","sessionId":"session-xxxx","cwd":"/opt/data/work"}
{"type":"tool_call","tool":"bash","input":{"command":"echo DSH-OK && hostname && id"}}
{"type":"tool_result","status":"completed","result":"DSH-OK\nsandbox\nuid=1000(user) gid=1000(user) groups=1000(user),0(root)\n"}
{"type":"tool_call","tool":"write","input":{"file_path":"proof.txt","content":"HELLO-OKA"}}
{"type":"status","phase":"turn_end","turn":1,"reason":{"kind":"completed"}}
```

`hostname` 为 `sandbox`、`uid=1000(user)` 表明命令确实落在沙箱内。stderr 会打出插件建沙箱的诊断：

```
[oka] creating sandbox template=dsh-sbs domain=<你的沙箱域名>
[oka] sandbox ready <沙箱ID>
```

会话结束时插件自动释放沙箱，不会留下持续计费的实例。

### 4.2 验证工具落点

不要只采信模型回复里的「已创建」。用沙箱内的真实产物反证：

```bash
# 宿主机上不应有产物（该路径在宿主机上通常根本不存在）
cat /opt/data/work/proof.txt
# 预期：cat: /opt/data/work/proof.txt: No such file or directory
```

要在会话结束后仍能进沙箱核对，临时在 `subprocess-oka.config` 加 `keepSandbox: true`，再用 E2B SDK 连上同一个沙箱读取：

```python
from e2b import Sandbox

sbx = Sandbox.connect("<沙箱ID>")
print(sbx.commands.run("cat /opt/data/work/proof.txt").stdout)
# 预期：HELLO-OKA
print(sbx.commands.run("df /opt/data/work | tail -1").stdout)
# 预期：以 /dev/vd 开头的块设备挂在 /opt/data，表明产物在独立盘上
sbx.kill()
```

核对完记得 `kill()`，`keepSandbox` 下沙箱不会自动回收。

---

## 5. 进阶使用

### 5.1 休眠与唤醒

沙箱空闲时可以休眠释放算力，需要时再唤醒。休眠采用 `Stop` 策略：**释放算力、重建 Pod，只保留挂载卷上的数据**。

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="dsh-sbs",
    metadata={"e2b.agents.kruise.io/never-timeout": "true"},
)
sbx.commands.run("echo KEEP-OK > /opt/data/work/keep.txt")

sbx.pause()

# 唤醒：重新连接同一个沙箱
sbx = Sandbox.connect(sbx.sandbox_id)
print(sbx.commands.run("cat /opt/data/work/keep.txt").stdout)
# 预期：KEEP-OK

sbx.kill()
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `e2b.agents.kruise.io/never-timeout: "true"` | 关闭默认回收倒计时，长沙箱不被自动删除 |
| `pause()` | 休眠，耗时约 **9 秒** |
| `connect()` | 唤醒。带独立盘的池需重新挂载云盘，耗时 **11～21 秒** |
| 跨休眠保留 | **挂载卷上的文件保留**；会话与沙箱身份延续 |
| 跨休眠不保留 | 根文件系统上的文件、运行中的进程与内存状态。唤醒后 Pod 是重建的，工作区之外的临时文件需重新生成 |

**刚转入休眠就立刻发命令会被快速拒绝**，返回 `503 sandbox_wake_failed`——底层仍在收尾。客户端必须退避重试（间隔约 10 秒），不要把首次 503 当成唤醒失败：

```python
import time

for attempt in range(20):
    try:
        sbx = Sandbox.connect(sandbox_id)
        break
    except Exception:
        time.sleep(10)
```

要在 dsh 会话里复用同一个沙箱，在 `subprocess-oka.config` 指定 `sandboxId`，插件会 `connect` 而不是新建：

```yaml
- id: subprocess-oka
  name: "@deepseek-ai/dsh-subprocess-oka"
  config:
    sandboxId: <沙箱ID>
```

### 5.2 自动休眠与流量唤醒

不想手动管理休眠时，可以让沙箱按 TTL 自动休眠、有流量时自动唤醒。创建时传 `lifecycle`：

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="dsh-sbs",
    timeout=60,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `timeout` | 空闲倒计时秒数，到期自动休眠。设 60 秒时约 60 秒后进入休眠 |
| `lifecycle.on_timeout: "pause"` | 到期动作是休眠而不是删除 |
| `lifecycle.auto_resume: True` | 允许流量唤醒 |

唤醒由网关完成：**对已休眠的沙箱直接发命令即可**，不需要先 `connect`，也不需要沙箱内有监听端口。网关需开启 `enable-wake-on-traffic`。

```python
# 沙箱已休眠，直接发命令即触发唤醒
print(sbx.commands.run("echo awake").stdout)
# 预期：awake
```

**唤醒后倒计时有 5 分钟下限**：唤醒会把倒计时重置为「唤醒时刻 + 300 秒」，所以唤醒后短时间内不会再次休眠。

首次唤醒同样可能遇到 5.1 的 `503 sandbox_wake_failed`，按同样方式退避重试。

### 5.3 探针驱动自动休眠

TTL 按固定倒计时休眠，与真实活动无关。要让沙箱按「是否真的空闲」休眠，改用探针驱动。

**前置**：集群已安装 OpenKruise，且 sandbox controller 开启 `KruiseIntegration` feature gate（默认关闭）。普通节点上的探针经 PodProbeMarker 与 kruise-daemon 执行，缺这两项时探针条件恒为 Unknown，休眠决策不会触发。

在 SandboxSet 上加探针与自动休眠策略（合并进 2.1 的清单后 apply）：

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

插件侧开启心跳文件：

```yaml
- id: subprocess-oka
  name: "@deepseek-ai/dsh-subprocess-oka"
  config:
    template: dsh-sbs
    heartbeatFile: /opt/data/work/.dsh-heartbeat
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `heartbeatFile` | 插件在每条命令前后 touch 该文件。命令执行期间 wrapper 进程的命令行含该路径，探针据此判忙 |
| 扫 `/proc/*/cmdline` | 判忙不依赖 `pgrep`/`ps`，基础镜像常不带 procps |
| `dsh-heartbea[t]` 字符类断开 | 探针自身的命令行也含该模式，写成字符类可避免自匹配导致恒为 active |
| `find -newermt '30 seconds ago'` | 命令刚结束的宽限窗口，兜底判忙 |
| `thresholdDuration: 30s` | 连续 inactive 达此时长才休眠 |
| `messageRegex: ^inactive$` | 匹配探针 stdout，命中即计入空闲 |

心跳文件放在工作区卷上，唤醒后仍在。开启 `heartbeatFile` 后插件会自动挂载流量唤醒规则，休眠后下一条命令即唤醒。

验证探针被接受：

```bash
kubectl get sbx <沙箱名> -o jsonpath='{.status.conditions[?(@.type=="ProbeValid")].status}'
# 预期输出
# True
```

发起一个长任务（例如让 bash 跑 `sleep 90`），任务应完整跑完不被中途休眠；任务结束、宽限窗口与阈值都过后，沙箱自动进入休眠：

```bash
kubectl get sbx <沙箱名> -o jsonpath='{.status.phase}{"\n"}{.status.conditions[?(@.type=="agents.kruise.io/idle")].message}'
# 预期输出
# Paused
# inactive
```

此后直接发命令即触发流量唤醒，无需先 `connect`。

**判忙信号必须能覆盖长命令**：只看心跳文件 mtime 会在命令执行期间误判空闲（命令进行中文件是 stale 的），把长命令中途打断。上面的写法以「wrapper 进程存活」为主信号、mtime 为兜底，两者缺一不可。

### 5.4 并发会话隔离

每个 dsh 会话各自认领一个沙箱，会话之间互不可见。并行发起两个会话即可验证：

```bash
dsh --profile neutral --json --approval-policy never \
  'Use bash to run "echo ISO-A > /opt/data/work/marker.txt && cat /opt/data/work/marker.txt".' &

dsh --profile neutral --json --approval-policy never \
  'Use bash to run "echo ISO-B > /opt/data/work/marker.txt && cat /opt/data/work/marker.txt".' &

wait
```

两个会话的 stderr 会打出**不同的** `sandbox ready <沙箱ID>`。分别连上这两个沙箱核对：

```python
from e2b import Sandbox

for sid in ("<沙箱ID-A>", "<沙箱ID-B>"):
    sbx = Sandbox.connect(sid)
    print(sbx.commands.run("cat /opt/data/work/marker.txt").stdout)
    sbx.kill()
```

**预期输出**：一个沙箱只有 `ISO-A`，另一个只有 `ISO-B`，双向都不含对方的标记；宿主机上没有 `marker.txt`。

| 项 | 说明 |
|---|---|
| 一会话一沙箱 | 插件在每个会话首次执行工具时认领沙箱，会话内复用同一个 |
| 并发认领去重 | 同一会话内的并发工具调用共用一次认领，不会抢空预热池 |
| 退出回收 | 会话结束时插件自动释放沙箱 |
| 预热池容量 | `replicas` 要覆盖并发会话数，否则部分会话落到现建慢路径 |

### 5.5 只读根文件系统加固

把沙箱根文件系统设为只读，只留工作区卷与 `/tmp` 可写，可以限制 agent 生成的代码改动执行环境本身。修改现有 SandboxSet 的以下字段（不是独立资源，合并进 2.1 的清单后 apply）：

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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `readOnlyRootFilesystem: true` | 根文件系统只读，写 `/` 与 `/usr/bin` 返回 `Read-only file system` |
| `tmp` emptyDir 挂 `/tmp` | envd 与多数工具依赖 `/tmp` 可写，必须单独给卷 |
| `pvcdata` 挂 `/opt/data` | 工作区仍在独立盘上，跨休眠保留 |

验证：

```bash
kubectl exec <沙箱名> -c sandbox -- sh -c \
  'echo T > /tmp/_t && echo TMP_OK; su -s /bin/sh user -c "echo W > /opt/data/work/_t && echo WS_OK"; touch /_x 2>&1 | head -1'

# 预期输出
# TMP_OK
# WS_OK
# touch: cannot touch '/_x': Read-only file system
```

加固后 `bash` 工具在工作区内正常读写，`files` 接口写 `/tmp` 也正常。需要运行时安装依赖的场景不适合只读根文件系统——把安装前缀指到工作区卷上。

---

## 6. 最佳实践建议

1. **工作区落独立盘**：`Stop` 休眠只保留挂载卷数据。会话产物、缓存与需要跨休眠保留的一切都要放在 `/opt/data` 之下，根文件系统上的内容唤醒后不保留。
2. **工作区目录权限**：`fsGroup` 只保证挂点可写。容器 command 以 root 建子目录时，必须显式 `chmod 2775`，否则以非 root 身份执行的 `bash` 工具写不进去。
3. **两个 provider 成对替换**：`ctx.subprocess` 与 `ctx.fs` 必须指向同一个沙箱实例，只换其一会让任务挂起。
4. **凭据留在宿主机**：模型 Key 只放宿主机环境变量，沙箱内不放任何模型凭据。
5. **出网白名单收紧**：生产环境把末尾的 `allow 0.0.0.0/0` 换成实际需要的目的地，并保留元数据端点与私网拒绝规则。
6. **钉版本**：dsh 本体、seam 定义包与 `e2b` SDK 都钉确切版本，避免 rc 漂移与 v2 API 不兼容。
7. **预热池容量**：`replicas` 至少覆盖并发认领数。池内有空闲成员时认领是百毫秒级，池空需现建，耗时上升到分钟级。
8. **及时回收**：验证完把池缩到 0，休眠态沙箱显式删除，避免持续计费。

---

## 7. 参考文档

本文引用的外部文档汇总如下。

| 主题 | 链接 | 引用章节 |
|---|---|---|
| 上游项目 | [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) | 导语、0 |
| 执行后端设计 | [dsh 架构文档](https://github.com/deepseek-ai/deepseek-harness/blob/master/docs/architecture.md) | 0 |
| 产品概述 | [OpenKruise Agents 核心概念](https://openkruise.io/zh/kruiseagents/core-concept) | 导语、1.2 |
| 安装 | [安装](https://openkruise.io/zh/kruiseagents/installation) | 1.2 |
| 域名与证书 | [通过自签名证书以 E2B 协议访问 sandbox-manager](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert) | 1.2 |
| 独立云盘 | [存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template) | 1.3、2.1 |
| 网络隔离 | [流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control) | 2.2、6 |
| 执行后端插件 | [plugin 子目录](./plugin/) | 3.1 |
| 休眠与唤醒 | [休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume) | 5.1 |
| 定时休眠与流量唤醒 | [自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume) | 5.2、5.3 |

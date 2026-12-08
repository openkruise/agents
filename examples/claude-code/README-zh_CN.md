# 运行 Claude Code 沙箱

该示例演示了如何通过 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 部署 [Claude Code](https://github.com/anthropics/claude-code)。通过 E2B SDK 从预热池中认领 Claude Code 实例，在独立沙箱内执行编程任务。

## 0. 基本概念

### Claude Code

`Claude Code` 是 Anthropic 推出的 AI 编程助手，运行在终端里，能理解代码库、编辑文件、执行命令并完成多步工作流。它以 npm 包 `@anthropic-ai/claude-code` 分发，命令行入口是 `claude`，要求 Node.js 不低于 22。它会自主执行 shell 命令并改写文件，因此适合放进沙箱：每个任务一个独立实例，互相隔离，出网范围与凭据都由集群侧管控。

非交互模式用 `-p` 传入任务，`--output-format json` 拿到结构化结果，返回的 `result` 是回复正文、`session_id` 是会话标识、`is_error` 标识本轮是否失败、`usage.output_tokens` 是本轮输出 token 数：

```bash
claude -p "只回复两个字：收到" --output-format json
```

本文把版本钉在 `2.1.330` 并关闭自动更新，保证实例重建后行为一致。

### 会话与数据持久化

Claude Code 把状态写在三处：

| 路径 | 内容 |
|---|---|
| `~/.claude/` | 设置、插件、调试日志，以及 `projects/` 下的会话记录 |
| `~/.claude/projects/<工作目录转写>/<session-id>.jsonl` | 会话记录，`--resume` 靠它续接 |
| `~/.claude.json` | 账号与全局配置，**在 `~/.claude/` 之外** |

工作目录转写规则是把绝对路径里的 `/` 换成 `-`：`/opt/data/work` 对应 `-opt-data-work`。`CLAUDE_CONFIG_DIR` 可以把配置目录整体搬走，但**设了它之后全局配置的权威落点是 `$CLAUDE_CONFIG_DIR/.claude.json`，不再是 `$HOME/.claude.json`**，见 [4.1](#41-后台任务)。沙箱休眠时**只保留挂载卷上的数据**，根文件系统与进程都不保留（见 [4.3](#43-休眠与唤醒)）。需要跨休眠保留的不只是会话记录，还有 CLI 本体——它默认装在根文件系统上，唤醒后会消失。本文把三样东西全部放到卷上，因此本文的方案无需自建镜像：

| 内容 | 卷上路径 | 配置方式 |
|---|---|---|
| CLI 本体与 npm 全局目录 | `/opt/data/npm` | `npm install -g --prefix`，见 [3.2](#32-申请实例并安装-claude-code) |
| HOME 与配置目录 | `/opt/data/home`、`/opt/data/home/.claude` | 经 `envs` 传 `HOME` 与 `CLAUDE_CONFIG_DIR`，见 [3.3](#33-配置模型) |
| 工作目录与会话记录 | `/opt/data/work` | 命令内 `cd`，见 [3.5](#35-发起对话) |

### 进程形态

Claude Code 不监听 TCP 端口，每个会话绑定一个 Unix socket，因此沙箱不需要暴露服务端口，也不需要 HTTP 健康检查端点，用 E2B SDK 的 `commands.run` 逐轮驱动即可。容器只需要一个常驻前台进程占位，本文用 `command: ["sleep", "infinity"]`，`claude` 由 SDK 按需拉起。**不要给这个容器配 HTTP 探针**：`node:22-slim` 内没有 `/health` 一类的端点，探针失败会让 Pod 反复重启。长任务用 `--bg` 起后台会话，由 CLI 自己管理，见 [4.1](#41-后台任务)。

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 是面向 Agent 沙箱生命周期管理的开源 Kubernetes Operator。它用声明式自定义资源管理沙箱，并对外提供 E2B 兼容接口，应用侧沿用原生 E2B SDK 即可申请与操作沙箱。本文用到它的五项能力：

| 能力 | 说明 |
|---|---|
| 预热池 | 用 `SandboxSet` 预先创建待命实例，认领即用，避免每次会话都等待冷启动 |
| 休眠与唤醒 | 空闲实例休眠以释放算力，有请求时再唤醒，支持按 TTL 定时休眠与入站流量自动唤醒 |
| 存储扩展 | 用 `volumeClaimTemplates` 为每个实例自动创建独立云盘，作为跨休眠保留的工作区 |
| 出口凭据注入 | 用 `SecurityProfile` 在请求离开集群时替换凭据，真实 API Key 不进沙箱 |
| 升级与镜像替换 | 通过 `SandboxUpdateOps` 按标签批量变更实例规格或替换镜像 |

沙箱内运行的代码可能来自不可信来源，因此本文同时收敛它的出网范围。**声明了 `runtimes: [{name: traffic-proxy}]` 就必须配 `TrafficPolicy`**，否则全部出网流量会被拒绝——这不是可选的加固项，见 [1.4](#14-配置出网策略)。

---

## 1. 准备工作

### 1.1 集群与组件

| 前置 | 要求 |
|---|---|
| Kubernetes 与 Helm | K8s ≥ 1.28，使用 `agent-runtime` 原生 sidecar 注入时需 **≥ 1.29**；Helm v3.5+ |
| cert-manager、命名空间与存储 | 启用 `enableTLS=true` 时需要 cert-manager 与 trust-manager；`sandbox-system` 需手动创建；另需一个可用的 CSI 驱动，见 [2.1](#21-通过-sandboxset-部署) |

添加 chart 仓库，并**先装控制器再装 manager**——控制器提供 manager 依赖的 CRD：

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system

helm install agents-sandbox-controller openkruise/agents-sandbox-controller \
  -n sandbox-system --version 0.6.0

helm install agents-sandbox-manager openkruise/agents-sandbox-manager \
  -n sandbox-system \
  --version 0.6.0 \
  --set e2b.domain=<你的域名> \
  --set e2b.adminApiKey=<你的API Key> \
  --set ingress.className=<你的Ingress类名> \
  --set agentio.enabled=true
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `e2b.domain` 与 `ingress.className` | 前者是 E2B 协议域名，chart 会为 `api.<域名>`、`*.<域名>` 与 `<域名>` 三条主机名创建 Ingress，分别路由到 Sandbox Manager 的 8080 与 Sandbox Gateway 的 7788 端口；后者填集群实际的 Ingress 控制器类名，例如 `nginx` |
| `e2b.adminApiKey` | E2B 管理 API Key。生产环境建议改用团队级 Key，见[API Key 与团队管理](https://openkruise.io/zh/kruiseagents/user-manuals/api-keys-and-teams) |
| `agentio.enabled` | **本文必须设为 `true`**（默认关闭）。凭据注入与出网策略依赖 chart 内嵌的 Agentio 出口流量栈 |
| 安装顺序与 apply 方式 | 控制器必须先于 manager，manager chart 同时部署 Sandbox Gateway，无需单独安装。控制器在运行时以自己的字段管理器维护 webhook 配置上的 `template` 注解，用 SSA 安装会撞字段所有权冲突（`conflict with "manager"`），Helm 3 默认客户端 apply，**不要加 `--server-side`**。更多说明参见[安装](https://openkruise.io/zh/kruiseagents/installation) |

### 1.2 域名与证书

`sandbox-manager` 需要一个域名对外提供 E2B 兼容接口，沙箱内的服务也通过该域名的子域访问。准备一个域名并配置通配符证书与解析，本文以 `<你的域名>` 为例；使用私网域名时客户端必须处于能正确解析该域名的网络环境中。使用自签名证书时，把系统根证书与沙箱 CA **合并成一个 bundle**：`cat <系统根证书bundle> <沙箱CA路径> > ca-combined.pem`。只指向沙箱 CA 会让客户端不再信任公网证书，访问 npm registry 与模型服务都会失败。`SSL_CERT_FILE` 指向合并后的文件，见 [3.1](#31-初始化环境)。更多说明参见[通过自签名证书以 E2B 协议访问 sandbox-manager](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)与[使用 cert-manager 管理自签证书](https://openkruise.io/zh/kruiseagents/best-practices/cert-manager)。

### 1.3 准备凭据 Secret

Claude Code 只有一类凭据需要管理：调用上游模型的**出口**凭据。它不对外提供 API 服务，因此没有入向凭据。真实 API Key 不进沙箱，而是存成集群侧 Secret 由出口代理在转发时替换，沙箱内只持占位符。Secret **建在出口代理所在的命名空间**，data 键固定为 `apiKey`；真实 key 用编辑器写进文件，不要放命令行：

```bash
install -m 600 /dev/null ./model-api-key   # 接着用编辑器把真实 key 写进这个文件
kubectl create secret generic claude-code-llm-api-key \
  -n <出口代理命名空间> --from-file=apiKey=./model-api-key
rm -f ./model-api-key
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `<出口代理命名空间>` | 部署出口流量扩展组件（traffic-extension）的命名空间，用 `kubectl get deploy -A` 找到该组件即可确定。按 chart 默认值，该命名空间是 `sandbox-system` |
| 为什么放这里 | 出口代理只能读取其许可范围内的 Secret。放在业务命名空间时取凭据会失败（`credential unavailable`），并按 `failStrategy: Block` 阻断请求，表现为**代理**返回 403（不是上游模型服务返回的）。`ApiKey` 类型的凭据转换固定读 `apiKey` 键。用文件写入避免真实 key 进入 shell history 与进程列表，也避免凭据出现在 SandboxSet 或 SecurityProfile 资源体中 |

### 1.4 配置出网策略

**这一节不是可选步骤。** 池模板声明 `runtimes: [{name: traffic-proxy}]` 后，出口代理会捕获沙箱的全部出网流量；没有 `TrafficPolicy` 编译出的放行规则时默认拒绝。同一池、同一镜像、同一执行身份下，唯一变量是有没有策略：

| 出网策略 | DNS 解析 | 模型端点 HTTPS | npm registry HTTPS |
|---|---|---|---|
| 未配置 | 成功 | `TypeError` | `TypeError` |
| allow `kube-dns` + allow `cidr: 0.0.0.0/0` | 成功 | HTTP 400（可达） | HTTP 200 |

**DNS 能解析不代表能连。** 判据必须是真实 HTTP 响应，不能用 `socket.connect()`：透明代理会接受本地连接，探测恒成功，零判别力。先用一份放行全部的策略把链路打通，再按生产要求收敛：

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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `action` 与白名单语义 | `TrafficPolicy.spec.egress.rules[].action` 只有 `allow` 与 `reject` 两种，**没有 `deny`**。Pod 被策略选中后，未匹配任何 allow 规则的出网流量一律被拒绝，**不需要写兜底 deny**；要放行全部流量就显式 allow `cidr: 0.0.0.0/0`。必须显式放行 `kube-dns` Service，否则域名解析失败，`claude` 连不上任何按域名访问的服务 |
| `to` 的 peer 类型与生效范围 | 本文只用 `cidr` 与 `service`，同一规则内多个 peer 是 OR 关系，要表达「全部目的地」就写 `cidr: 0.0.0.0/0`。沙箱必须在**池模板**里带 `runtimes: [{name: traffic-proxy}]`，认领后无法补注入；池化沙箱只在被认领后才成为策略作用对象 |
| 状态与下发窗口 | 本仓没有组件写入该对象的 status，**不能靠 `kubectl get` 判断是否生效**，判据只能是真实流量。改完策略要留约 30 秒传播时间再验证，只等 12 秒就测会把「尚未下发」误判成「策略不生效」 |

apply 后等约 30 秒，在沙箱内用真实 HTTP 请求核对。下面的 `sbx` 是 [3.2](#32-申请实例并安装-claude-code) 认领到的实例，本节命令届时执行：

```python
probe = """node -e "fetch('https://<模型服务域名><Anthropic兼容路径>/v1/messages',{method:'POST',headers:{'content-type':'application/json',authorization:'Bearer placeholder'},body:'{}',signal:AbortSignal.timeout(15000)}).then(r=>console.log('MODEL_HTTP='+r.status)).catch(e=>console.log('MODEL_ERR='+e.name))" """
print(sbx.commands.run(probe, user="node", timeout=90).stdout)
```

预期输出 `MODEL_HTTP=400`。返回 400 是因为请求体为空，**能拿到 HTTP 状态码就说明链路可达**；被策略拒绝时输出是 `MODEL_ERR=TypeError`。把 URL 换成 `https://registry.npmjs.org/@anthropic-ai/claude-code` 并去掉 POST 参数，同法预期输出 `MODEL_HTTP=200`——`MODEL_HTTP` 是代码里写死的标签，不随目标改变。生产环境把放行面收敛到 DNS 与模型服务网段：保留上面的 `kube-dns` 规则，把 `cidr: 0.0.0.0/0` 那条换成下面这条。**这是修改现有对象的字段**，不是完整清单：

```yaml
      - action: allow
        to:
          - cidr: <模型服务网段>
```

`<模型服务网段>` 填模型服务 endpoint 解析到的网段，先在沙箱内解析域名拿到地址再按实际归属填写。运行时安装 Claude Code 需要访问 npm registry，收敛后若还要在实例内装包，需临时放行 registry 网段或改用预装镜像。配合 `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` 关闭遥测一类请求可减少白名单外的访问。收紧后只放行 DNS 时域名仍能解析，但 HTTPS 请求返回 `TypeError`，这正是白名单生效的样子。更多说明参见[流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control)。

---

## 2. 部署 Claude Code 预热池

### 2.1 通过 SandboxSet 部署

Claude Code 的 CLI、配置与工作目录都要跨休眠保留，因此**独立云盘是必需项，不是可选优化**。先创建 StorageClass：

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: claude-code-disk-sc
provisioner: <你的CSI驱动provisioner>
parameters:
  type: <提供方支持的云盘类型>
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
allowVolumeExpansion: true
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `provisioner` 与 `parameters.type` | 前者是云盘提供方，把 `<你的CSI驱动provisioner>` 换成集群实际的 CSI 驱动名；后者是云盘类型，把 `<提供方支持的云盘类型>` 换成该提供方支持的取值 |
| `volumeBindingMode` 与 `reclaimPolicy` | `WaitForFirstConsumer` 延迟绑定，先调度 Pod 再根据可用区创建云盘。`Delete` 时 PVC 删除后云盘随之释放；改为 `Retain` 只保留云盘不删除，PVC 仍会级联删除，新实例不会自动接管该盘。`allowVolumeExpansion` 允许后续扩容，工作目录会随任务累积产物 |

再创建 SandboxSet，声明卷模板、挂载点与 `fsGroup`：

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
    - name: agent-runtime        # 注入运行时组件，E2B 命令与文件接口依赖它
    - name: traffic-proxy        # 注入出口代理，凭据注入与出网策略依赖它
  template:
    metadata:
      labels:
        app: claude-code
        inject-model-key: "true"  # 供凭据注入策略选中，见 3.4
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      dnsPolicy: ClusterFirst
      hostname: claude-code
      securityContext:
        fsGroup: 1000             # 取运行身份 node 的 GID，否则非 root 写不进新盘
      containers:
        - name: sandbox
          image: node:22-slim
          imagePullPolicy: IfNotPresent
          command: ["sleep", "infinity"]   # 常驻占位进程，claude 由 SDK 按需拉起
          securityContext:
            readOnlyRootFilesystem: false
          volumeMounts:
            - name: pvcdata
              mountPath: /opt/data
          env:
            - name: DISABLE_AUTOUPDATER
              value: "1"
            # 显式覆盖，避免暴露集群信息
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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `image` 与 `command` | `node:22-slim` 满足 Claude Code 的 Node ≥ 22 要求，且含 `/bin/bash` 与 `cp`/`mv`/`mkdir`。`["sleep","infinity"]` 是常驻占位进程，Claude Code 不监听 TCP，容器不需要跑服务，**也不要配 HTTP 探针** |
| `runtimes` | `agent-runtime` 缺失时 E2B 的命令执行与文件读写接口不可用；`traffic-proxy` **必须在池模板里声明**，实例被认领时无法再注入 sidecar，漏配则凭据注入与出网策略永不生效 |
| `pauseStrategy.type: Stop` | 显式声明休眠策略。休眠时释放算力，**只保留挂载卷数据**，根文件系统与进程不保留，唤醒时重建 Pod |
| **`fsGroup` 与 `volumeClaimTemplates`** | `fsGroup: 1000` 取运行身份 `node` 的 GID。不配时新格式化的云盘属主是 root，`mount` 与 `df` 看起来完全正常，但非 root 写入报 `Permission denied`。控制器为每个实例创建名为 `pvcdata-<沙箱名>` 的 PVC，ownerReference 指向该 Sandbox，沙箱删除时级联删除；`mountPath` 必须是空目录 |
| `DISABLE_AUTOUPDATER` 与 `resources` | 前者关闭自动更新，配合安装时钉版保证可复现；容器 env 不进 `commands.run`，还需经 `envs` 再传一次，见 [3.3](#33-配置模型)。`requests` 必须显式设置，本文与 `limits` 取相同值，复杂任务可上调 |
| `replicas` | 预热实例数量。池中无可用实例时新建请求走冷启动，耗时显著增加，按并发量调整 |

镜像 `node:22-slim` 创建了 `node` 用户（uid/gid 1000），但没有设置 `USER`，容器默认以 root 启动。本文每次调用都用 `user="node"` 选择该身份，清单里没有设 `runAsUser`。npm 全局目录指到卷上的 `/opt/data/npm`，`fsGroup: 1000` 让该目录对 `node` 可写，因此**经 SDK 的安装与运行不需要 root**。模板 labels 上的 `inject-model-key: "true"` 供 SecurityProfile 的 selector 选中，见 [3.4](#34-配置凭据注入)。`traffic-proxy` 以独立 UID/GID 运行并占用一组数据面保留端口，业务容器不要监听这些端口或使用同一 UID/GID，实际取值用 `kubectl get cm sandbox-injection-config -n sandbox-system -o yaml` 查看。生产环境建议把 Claude Code 预装进自定义镜像，省掉运行时安装并摆脱对 npm registry 可达性的依赖；**预装路径不要放在卷挂载点下**（挂载会遮蔽镜像内容），镜像里的内容在 Pod 重建后本就恢复，丢失的只是运行时写入层。会话、配置与工作目录仍需落卷。镜像版本固定到具体标签。更多说明参见[存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template)。

### 2.2 验证部署

先把 `<你的CSI驱动provisioner>` 与 `<提供方支持的云盘类型>` 换成集群实际取值，再把上面的 StorageClass 清单存成 storageclass.yaml，SandboxSet 清单存成 sandboxset.yaml，然后应用：

```bash
kubectl apply -f storageclass.yaml
kubectl apply -f sandboxset.yaml
kubectl get sbs claude-code-sbs
```

预期输出：

```
NAME              REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
claude-code-sbs   1          1           1                 1                          xxxxxxxx         90s
```

查看未被认领的可用实例，并核对卷与运行身份。多个标签条件用逗号写在同一个 `-l` 里，写成两个 `-l` 时只有最后一个生效，会把其他预热池的实例一起列出来：

```bash
kubectl get sbx -l agents.kruise.io/sandbox-pool=claude-code-sbs,agents.kruise.io/sandbox-claimed=false
kubectl get pvc pvcdata-claude-code-sbs-xxxxx
kubectl get pod claude-code-sbs-xxxxx -o jsonpath='{.spec.securityContext.fsGroup}{"\n"}'
kubectl get pod -l app=claude-code
```

预期第一条列出 `STATUS` 为 `Running`、`CLAIMED` 为 `false` 的实例。PVC 的 `STATUS` 应为 `Bound`，`CAPACITY` 为 `20Gi`。`fsGroup` 应输出 `1000`。为空说明它没写进 Pod 规格，非 root 写入会失败。最后一条的 `RESTARTS` 应为 0。持续增长时先检查是否误配了 HTTP 探针。卷是否真的可写，要在认领实例后以 `node` 身份验证，见 [3.2](#32-申请实例并安装-claude-code)。

---

## 3. 通过 E2B SDK 使用 Claude Code

你可以通过以下环境变量将原生 E2B Python SDK 与 JavaScript SDK 连接到 `sandbox-manager`。本节以 Python SDK 为例，统一用 `from e2b import Sandbox`。

### 3.1 初始化环境

```bash
pip install "e2b==2.50.0" "e2b-code-interpreter==2.9.2"

export E2B_DOMAIN=<你的域名>
export E2B_API_KEY=<你的API Key>
export SSL_CERT_FILE=/path/to/ca-combined.pem   # 使用自签名证书时
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| SDK 版本 | 固定 `e2b==2.50.0` 与 `e2b-code-interpreter==2.9.2`，保持与 v1 API 兼容。这是创建和连接操作仍使用 v1 API 的最新正式版本；自 `e2b==2.51.0` 起 `Sandbox.create()` 与 `Sandbox.connect()` 改为调用 v2 API。两个包一起钉版，避免依赖升级改变接口版本 |
| `E2B_DOMAIN`、`E2B_API_KEY` 与 `SSL_CERT_FILE` | 域名**不带 `*` 前缀**，填裸域名。Key 形如 `e2b_` 加十六进制字符，日常用 Team Key，它绑定单个命名空间。`SSL_CERT_FILE` 指向系统根证书与沙箱 CA **合并后**的 bundle，见 [1.2](#12-域名与证书) |

### 3.2 申请实例并安装 Claude Code

从预热池认领实例。`template` 传预热池（SandboxSet）名称，不是镜像名。`never-timeout` 关闭默认 300 秒自动回收，长会话必须设置。`request_timeout` 是客户端请求超时。池中无可用实例时走冷启动，要留足余量：

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="claude-code-sbs", timeout=3600, request_timeout=300,
    metadata={"e2b.agents.kruise.io/never-timeout": "true"},
)
print(sbx.sandbox_id)
```

预期输出 `default--claude-code-sbs-xxxxx`。Sandbox ID 格式为 `{Namespace}--{Sandbox名称}`，末尾 5 位后缀由控制器随机生成，后续 kubectl 操作用去掉前缀的 Sandbox 名。本文统一沿用 `claude-code-sbs-xxxxx`，实际操作时替换为你的实例名。用完调用 `sbx.kill()`：已认领的实例不会退回池中，不释放会持续占用容量。若希望实例空闲时自动休眠、有请求时自动唤醒，见 [4.4](#44-定时自动休眠与流量唤醒)，那种场景下不要设置 `never-timeout`。

**`commands.run` 不继承容器 env，而且 `envs=` 改不了 PATH。** 这是落卷安装最容易踩的坑：

| 做法 | 结果 |
|---|---|
| 变量写进 SandboxSet 容器 `env` | SDK 起的进程**读不到** |
| `envs={"HOME": "/opt/data/home"}` | **生效**，命令内 `echo $HOME` 得到该值 |
| `envs={"PATH": "/opt/data/npm/bin:..."}` | **被忽略**，envd 用自己的默认 PATH `/usr/local/bin:/usr/bin:/bin:/usr/local/games:/usr/games` |
| 装好后直接 `command -v claude` | 退出码 1，不在默认 PATH 上；用绝对路径 `/opt/data/npm/bin/claude --version` 则正常 |

所以非密配置经 `envs=` 每次传入，而 **PATH 必须在命令内导出**，否则报 `claude: command not found`。下面先确认卷可写，再把 CLI 装到卷上并校验产物：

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

预期输出：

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

设备名、`ls -l` 的列与 npm 耗时随环境而变。判据是 `WRITE_OK`、`NPM_RC=0`、两行版本号，以及 `readlink` 结果落在 `/opt/data/npm` 下。两行版本号分别来自绝对路径调用与导出 PATH 后的 `claude`。出现 `Permission denied` 而不是 `WRITE_OK`，说明 Pod 级 `fsGroup` 没生效，回到 [2.1](#21-通过-sandboxset-部署) 检查。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `--prefix /opt/data/npm` 与版本 | 全局目录落到卷上，唤醒后无需重装；目录经 `fsGroup` 对 `node` 可写，因此用 `user="node"` 即可，不需要 root。版本钉 `@2.1.330` 而非 `@latest`，配合 `DISABLE_AUTOUPDATER=1` 保证可复现 |
| 日志重定向 | 把 npm 输出写进文件再 `echo NPM_RC=$?`。**不要写 `npm install ... \| tail -2`**：管道退出码取自 `tail`，npm 失败会被掩盖成成功 |
| 判成功的依据 | 校验产物存在 + 绝对路径调用能输出版本号。该包按平台分发原生二进制，安装命令返回 0 不等于可执行。运行时安装依赖 npm registry 出网，链路抖动时会报 `ECONNRESET`，重试即可，生产环境建议预装进镜像 |

### 3.3 配置模型

把持久化路径、模型配置与一个命令包装函数放进复用模块，后续各节直接导入。`envs` 里的配置每次调用都要传入，因为 `commands.run` 不继承容器 env；`PATH_PREFIX` 则是因为 `envs` 改不了 PATH，必须在命令内导出。创建 `cc_common.py`：

```python
WORKDIR = "/opt/data/work"
envs = {
    "HOME": "/opt/data/home",
    "CLAUDE_CONFIG_DIR": "/opt/data/home/.claude",
    "ANTHROPIC_AUTH_TOKEN": "FAKE_TOKEN_PLACEHOLDER_0000",
    "ANTHROPIC_BASE_URL": "https://<模型服务域名><Anthropic兼容路径>",
    "ANTHROPIC_MODEL": "<模型名>",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "<模型名>",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "<模型名>",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "<模型名>",
    "CLAUDE_CODE_SUBAGENT_MODEL": "<模型名>",
    "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    "DISABLE_AUTOUPDATER": "1",
}
PATH_PREFIX = "export PATH=/opt/data/npm/bin:$PATH; "

def run(sbx, cmd, timeout=300):
    """统一以 node 身份执行，自动带上 PATH 前缀与上面的配置。"""
    return sbx.commands.run(PATH_PREFIX + cmd, envs=envs, user="node", timeout=timeout)
```

**关键配置说明：**

| 变量 | 说明 |
|---|---|
| `HOME` / `CLAUDE_CONFIG_DIR` | 都指到卷上，`~/.claude/` 与会话记录随之落卷。`CLAUDE_CONFIG_DIR` 同时改变全局配置的权威落点，见 [4.1](#41-后台任务) |
| **`ANTHROPIC_AUTH_TOKEN`** | 发送 `Authorization: Bearer <值>` 请求头，值自动加 `Bearer ` 前缀。这里填**占位符**，真实凭据由出口代理替换，见 [3.4](#34-配置凭据注入)。`ANTHROPIC_API_KEY` 发的是 `x-api-key` 头，本文覆写 `authorization`，因此必须用 `AUTH_TOKEN`，两者不能混用 |
| `ANTHROPIC_BASE_URL` 与 `ANTHROPIC_MODEL` | 前者填 Anthropic 兼容端点的根地址。CLI 会自己拼 `/v1/messages`，所以这个值里不要带 `/v1`。用官方 Anthropic API 时填 `https://api.anthropic.com`；用网关时填该网关为 Anthropic 协议暴露的路径，本文写作 `<Anthropic兼容路径>`。后者填模型服务支持的具体模型名，模型必须支持工具调用（tool calling），否则无法执行文件编辑与命令 |
| `ANTHROPIC_DEFAULT_*_MODEL` | 分别覆盖 Haiku/Sonnet/Opus 三档默认模型，端点不提供对应档位时全部指向同一个可用模型。`CLAUDE_CODE_SUBAGENT_MODEL` 指定子代理模型 |
| 两个开关与 `envs` 的可见性 | `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` 关闭非必要出站请求，配合收敛后的出网策略；`DISABLE_AUTOUPDATER` 在容器 env 里已设，但 `commands.run` 读不到，**必须在这里再传一次**。创建时传入的 `envs` 会记录在实例注解 `agents.kruise.io/init-runtime-request` 里，每轮 `commands.run` 传入的 `envs` 不落注解。**两处都只放占位值与非密配置**，不要放真实凭据 |

建好配置目录并跳过官方登录引导。`hasCompletedOnboarding` 写在 `$CLAUDE_CONFIG_DIR/.claude.json`；未设置 `CLAUDE_CONFIG_DIR` 时落点才是 `$HOME/.claude.json`。各变量的完整含义参见 [Claude Code 环境变量](https://code.claude.com/docs/en/env-vars)。

```python
from cc_common import run, WORKDIR

run(sbx, "mkdir -p /opt/data/home/.claude " + WORKDIR, timeout=60)
run(sbx, """printf '{"hasCompletedOnboarding":true}' > /opt/data/home/.claude/.claude.json""", timeout=60)
```

### 3.4 配置凭据注入

OpenKruise Agents 的出口代理可以在转发请求时替换凭据：**沙箱内只持占位符，真实凭据存集群侧 Secret，由代理替换后再发往目标服务**，对应用透明。凭据 Secret 已在 [1.3](#13-准备凭据-secret) 创建，本节创建注入规则：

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
            - "<模型服务域名>"
          schemes:
            - https
      actions:
        tokenTransformation:
          type: ApiKey
          failStrategy: Block
          credentialRef:
            secret:
              name: claude-code-llm-api-key
              namespace: <出口代理命名空间>
          apiKey:
            targetHeaders:
              names:
                - authorization
            value:
              template: "Bearer {{ .Token }}"
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| API 组、`selector` 与 `domains` | `SecurityProfile` 属 `agents.kruise.io/v1alpha1`，用普通 K8s Secret 承载凭据，不需要额外的身份对象。`selector` 匹配 Pod 标签，把 `inject-model-key: "true"` 写在 SandboxSet 模板的 labels 上即可，见 [2.1](#21-通过-sandboxset-部署)。目标域名支持 `*.example.com` 通配，只有匹配的域名会被注入，本文只注入 `https` |
| `credentialRef.secret` 与 `failStrategy` | 前者指向 [1.3](#13-准备凭据-secret) 创建的 Secret，**`namespace` 必须显式指向出口代理所在命名空间**，放业务命名空间会取不到凭据并按 `Block` 阻断，表现为代理返回 403。后者决定取凭据失败时的处理，默认 `Block` 阻断请求，设为 `Allow` 则放行原始请求。枚举里另有 `Ignore`，当前行为与 `Allow` 相同 |
| `targetHeaders`、`value.template` 与规则数量 | 本文覆写 `authorization`，与 `ANTHROPIC_AUTH_TOKEN` 发出的头一致。模板是 Go 语法，`{{ .Token }}` 是固定写法，代表从 Secret 取到的真实凭据。单条规则只支持一个 `tokenTransformation`，不同域名注入不同凭据要拆成多条规则；只对经出口代理的**出口**请求生效 |

**HTTPS 目标需要代理终止 TLS。** 代理要改写 `authorization` 头必须先解密流量，请确认目标域名已纳入出口网关的 TLS 终止范围，且沙箱信任网关 CA，**不要用跳过证书校验的参数替代 CA 信任**。验证注入是否生效，看出口流量扩展组件的审计日志：

```bash
kubectl logs -n <出口代理命名空间> \
  -l app.kubernetes.io/name=traffic-extension --tail=3000 | grep claude-code-sbs-xxxxx
```

命中注入的请求 `outcome` 为 `mutated`，`actions` 中会点名命中的规则；取不到凭据时为 `blocked`，未命中时为 `passthrough`。一轮正常对话的预期计数是 `mutated=1 blocked=0 passthrough=0`，这比只看模型回复更直接。再确认真实 key 没有落进配置目录。这条要经 SDK 在沙箱内执行，不是在客户端执行：

```python
from cc_common import run, WORKDIR

print(run(sbx, "grep -rEc '(^|[^A-Za-z0-9_-])sk-[A-Za-z0-9_-]{16,}' /opt/data/home/.claude; echo GREP_RC=$?", timeout=60).stdout)
```

预期每个文件的计数都是 `0`，且 `GREP_RC=1`。`grep` 没匹配到任何行时退出码为 1，而 `commands.run` 遇到非 0 退出码会抛 `CommandExitException`，所以要用 `; echo GREP_RC=$?` 把退出码显式打出来。`GREP_RC=2` 才是真实读取错误。递归扫描已经覆盖 `.claude.json`，因为 `CLAUDE_CONFIG_DIR` 把该文件放在 `/opt/data/home/.claude` 里面。正则只在行首、或 `sk-` 前一个字符不属于 `[A-Za-z0-9_-]` 时匹配，且后接至少 16 个字符。这样能避开 `task-`、`disk-` 一类子串，也会漏掉紧贴前缀的 key（如 `token_sk-...`）。若你的网关签发更短的 key，把下限调低。更多说明参见[凭据注入](https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection)。

### 3.5 发起对话

接好模型与凭据后即可对话。命令内先 `cd` 到工作目录，让会话记录落在预期位置：

```python
import json
from cc_common import run, WORKDIR

result = json.loads(run(sbx,
    'cd %s && claude --dangerously-skip-permissions --output-format json '
    '-p "只回复两个字：收到"' % WORKDIR, timeout=360).stdout)
print(result["result"], result["session_id"])
print(result["is_error"], result["usage"]["output_tokens"])
```

预期输出形如 `收到 xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx` 与 `False 12`。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `cd` 与 `--dangerously-skip-permissions` | 会话记录按工作目录分目录存放，不 `cd` 时「当前目录」与你后续读回产物的路径不一致，见 [3.7](#37-验证工具真在沙箱内执行)。该 flag 在无人值守场景下跳过逐次确认，搭配出网策略限定影响面；需要人工卡点时改用 [4.2](#42-人工审批卡点) |
| `--output-format json` 与 `timeout` | 拿结构化结果，成功判据是 `is_error` 为 `false` **且** `usage.output_tokens` 大于 0，不要只看进程退出码。`timeout` 按任务预期耗时设置，前台 `-p` 一轮内会等所有工具调用结束才返回。输出可能带非 JSON 的前置行，解析失败时从后往前找第一行以 `{` 开头的内容再 `json.loads` |

### 3.6 续接会话

用上一轮返回的 `session_id` 继续对话，模型能引用前文：

```python
import json
from cc_common import run, WORKDIR

followup = json.loads(run(sbx,
    'cd %s && claude --dangerously-skip-permissions --output-format json '
    '--resume %s -p "把我刚才让你回复的那两个字翻译成英文，只回复英文单词"'
    % (WORKDIR, result["session_id"]), timeout=360).stdout)
print(followup["result"])
print(run(sbx, "find /opt/data/home/.claude/projects -name '*.jsonl'", timeout=60).stdout)
```

预期输出 `Received`（措辞随模型而变，判据是它引用了上一轮的内容），以及会话记录路径 `/opt/data/home/.claude/projects/-opt-data-work/<session-id>.jsonl`。目录名 `-opt-data-work` 就是工作目录 `/opt/data/work` 的转写结果。多步骤任务用 `--resume` 复用会话，避免重复加载上下文；因为记录在卷上，跨休眠同样有效，见 [4.3](#43-休眠与唤醒)。

### 3.7 验证工具真在沙箱内执行

让 Claude Code 自主创建文件，再从沙箱外独立读回：

```python
from cc_common import run, WORKDIR

run(sbx, "rm -f %s/proof.txt" % WORKDIR, timeout=60)
run(sbx, 'cd %s && claude --dangerously-skip-permissions --output-format json '
         '-p "在当前目录建一个文件 proof.txt，内容写 hello-neutral，然后告诉我你建好了"' % WORKDIR,
    timeout=360)
print(sbx.files.read(WORKDIR + "/proof.txt"))
```

预期输出 `hello-neutral`。判据是 `files.read` 从沙箱外读回的真实文件内容，**不采信模型回复里的「已创建」**。命令里的 `cd` 目录必须与读回路径一致：模型说的「当前目录」是它进程的工作目录，不是你客户端的目录。先 `rm -f` 掉同名产物，避免上一轮残留让本轮误判为成功。工具执行与产物都落在沙箱内，不落在客户端。

### 3.8 销毁实例

任务结束后调用 `sbx.kill()` 显式销毁，PVC 随沙箱级联删除。已认领的实例不会退回池中，不释放会持续占用容量使后续请求走冷启动；`never-timeout` 下休眠的实例也不会自动回收。验证用的预热池用完把副本数缩到 0：`kubectl scale sbs claude-code-sbs --replicas=0`。

---

## 4. 进阶使用

### 4.1 后台任务

长任务用 `--bg` 起后台会话：启动命令立即返回，任务在实例内继续执行，你随时查状态、取输出。无人值守启动有四道门槛，缺一条就报 `--bg with bypassPermissions requires accepting the disclaimer first`：

| 门槛 | 落点 |
|---|---|
| 跳过权限模式已被接受 | `$CLAUDE_CONFIG_DIR/settings.json` 的 `bypassPermissionsModeAccepted` |
| 登录引导已完成 | `$CLAUDE_CONFIG_DIR/.claude.json` 的 `hasCompletedOnboarding` |
| 全局接受 bypass 模式 | `$CLAUDE_CONFIG_DIR/.claude.json` 的 `bypassPermissionsModeAccepted` |
| 工作目录已被信任 | `$CLAUDE_CONFIG_DIR/.claude.json` 的 `projects.<工作目录>.hasTrustDialogAccepted` |

**落点随 `CLAUDE_CONFIG_DIR` 改变。** 设了该变量后全局配置的权威落点是 `$CLAUDE_CONFIG_DIR/.claude.json`，往 `$HOME/.claude.json` 写这些键不会被读到——这是照搬未设 `CLAUDE_CONFIG_DIR` 的写法时最常见的失败原因。

```python
from cc_common import run, WORKDIR

run(sbx, "mkdir -p /opt/data/home/.claude " + WORKDIR, timeout=60)
run(sbx, """printf '{"bypassPermissionsModeAccepted":true}' > /opt/data/home/.claude/settings.json"""
         """ && printf '{"hasCompletedOnboarding":true,"bypassPermissionsModeAccepted":true,"projects":{"%s":{"hasTrustDialogAccepted":true}}}' > /opt/data/home/.claude/.claude.json""" % WORKDIR,
    timeout=60)
run(sbx, "rm -f %s/bg.txt" % WORKDIR, timeout=60)
print(run(sbx, 'cd %s && claude --bg --dangerously-skip-permissions -- '
               '"执行命令：sleep 40; echo done > %s/bg.txt。完成后回复 DONE。"' % (WORKDIR, WORKDIR),
          timeout=180).stdout)
```

预期输出：

```
backgrounded · xxxxxxxx
  claude agents             list sessions
  claude attach xxxxxxxx    open in this terminal
  claude logs xxxxxxxx      show recent output
  claude stop xxxxxxxx      stop this session
```

启动实测 0.36 秒返回。此时立刻读产物会得到 `NOT_YET`（`cat /opt/data/work/bg.txt 2>/dev/null || echo NOT_YET`），这正是后台语义的判据：前台 `-p` 会等到工具调用全部结束才返回。查状态、等结束、读产物、取终端输出：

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

`claude agents --json` 返回一个数组，首元素的预期字段是 `"kind": "background"`、`"state": "working"`、`"cwd": "/opt/data/work"`、`"id": "xxxxxxxx"`。`state` 的取值是 `working` / `blocked` / `done` / `failed` / `stopped`。`working` 表示任务在跑。`blocked` 表示会话在等输入或审批，循环会继续轮询，一直 blocked 会走到 600 秒超时。正常结束变为 `done`，产物读回预期 `done`。`failed` 与 `stopped` 是非成功终态，`stopped` 也包含你用 `claude stop` 主动结束的会话；上面的循环会直接抛错，不会空等到超时。`--all` 一并列出已结束的会话。`claude logs` 的输出含终端控制字符，做文本判据前先剥离 ANSI 转义序列。CLI 选项的完整定义参见 [CLI reference](https://code.claude.com/docs/en/cli-reference)。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `--bg` 与 `--` | `--bg` 与 `-p` 互斥：`-p` 是前台单轮，`--bg` 是后台会话。prompt 是位置参数，**必须放在 `--` 之后**，否则会被前面的变长选项当成取值吞掉 |
| 接受态落点 | 两个文件都在 `$CLAUDE_CONFIG_DIR` 内，不是 `$HOME`：`settings.json` 放 `bypassPermissionsModeAccepted`，`.claude.json` 放 `hasCompletedOnboarding`、`bypassPermissionsModeAccepted` 与 `projects` 下的 `hasTrustDialogAccepted`。`hasTrustDialogAccepted` 按工作目录记录，键必须与命令里 `cd` 的目录完全一致。CLI 运行后会把自己的 `numStartups`、`tipsHistory` 等键合并进 `.claude.json`，你写入的键会保留 |
| 与休眠的关系 | 休眠会重建 Pod，**运行中的后台进程不保留**。会话记录在卷上，唤醒后可用 `--resume` 续接对话，但后台任务需要重新发起。`claude stop <id>` 可终止后台会话 |

### 4.2 人工审批卡点

危险动作停下来等人批准，用 Agent SDK 的 `canUseTool` 钩子。SDK 装在卷上，与 `claude` 同一容器：

```python
from cc_common import run, WORKDIR

run(sbx, "mkdir -p /opt/data/adapter", timeout=60)
print(run(sbx, "cd /opt/data/adapter && npm init -y >/dev/null 2>&1 && "
               "npm install @anthropic-ai/claude-agent-sdk@0.3.334 --no-audit --no-fund "
               "> /opt/data/sdk.log 2>&1; echo RC=$?; tail -2 /opt/data/sdk.log", timeout=900).stdout)
```

预期输出 `RC=0` 与 `added 105 packages in 30s`。落盘审批脚本 `/opt/data/adapter/approve.js`：

```javascript
const { query } = require('@anthropic-ai/claude-agent-sdk');
const decision = process.argv[2] || 'deny';   // 演示用，生产里换成你的审批系统

const canUseTool = async (toolName, input) => {
  console.log('APPROVAL_REQUEST tool=' + toolName + ' input=' + JSON.stringify(input));
  // 把请求交给人或审批系统；自设超时，无人应答时默认拒绝，不要让任务挂起
  const verdict = await Promise.race([
    new Promise((r) => setTimeout(() => r(decision), 100)),
    new Promise((r) => { const t = setTimeout(() => r('deny'), 120000); t.unref(); }),
  ]);
  return verdict === 'allow' ? { behavior: 'allow', updatedInput: input }
                             : { behavior: 'deny', message: 'denied by operator' };
};

(async () => {
  for await (const m of query({
    prompt: '执行 shell 命令：echo hi > /opt/data/work/ap.txt 。完成后回复 OK。',
    options: { cwd: '/opt/data/work', permissionMode: 'default', canUseTool,
               pathToClaudeCodeExecutable: '/opt/data/npm/bin/claude' },
  })) {
    if (m.type === 'result') console.log('RESULT=' + m.result);
  }
})();
```

先把上面的脚本存成驱动脚本同目录下的 approve.js。下面这段读取该本地文件得到 `APPROVE_JS`，再写进沙箱，然后分别跑放行与拒绝两臂，产物一律从沙箱外读回：

```python
APPROVE_JS = open("approve.js", encoding="utf-8").read()   # 把上面的脚本存成驱动脚本同目录下的 approve.js
sbx.files.write("/opt/data/adapter/approve.js", APPROVE_JS)

for arm in ("allow", "deny"):
    run(sbx, "rm -f %s/ap.txt" % WORKDIR, timeout=60)
    print(arm, run(sbx, "cd /opt/data/adapter && node approve.js %s" % arm, timeout=420).stdout)
    print(run(sbx, "cat %s/ap.txt 2>/dev/null || echo ABSENT" % WORKDIR, timeout=60).stdout)
```

预期输出：

```
allow APPROVAL_REQUEST tool=Bash input={"command":"echo hi > /opt/data/work/ap.txt","description":"..."}
RESULT=OK
hi
deny APPROVAL_REQUEST tool=Bash input={"command":"echo hi > /opt/data/work/ap.txt","description":"..."}
RESULT=<模型说明该调用被拒绝>
ABSENT
```

两臂都收到审批请求，入参带完整的 `command` 与 `description`，够人做判断。放行臂产物生成，拒绝臂产物不生成，模型回复里会明说被拒。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `canUseTool` 与 `permissionMode` | 每次工具调用前触发回调，返回 `allow` 或 `deny`，SDK 负责与 CLI 的控制协议握手。`permissionMode` 必须是 `default` 这类需要询问的模式，`canUseTool` 才会被触发；取值还有 `acceptEdits` / `plan` / `dontAsk` / `auto` / `bypassPermissions` |
| `pathToClaudeCodeExecutable` 与 `cwd` | 前者指向**卷上**的 `/opt/data/npm/bin/claude`，SDK 与 CLI 必须在同一容器；后者与 CLI 侧的工作目录保持一致，产物路径才对得上 |
| 回调超时与模型配置 | 回调自己设超时并返回 `deny`，让无人应答时**默认拒绝**而不是挂起。模型收到拒绝后可能重试，每次重试再等一轮，任务总耗时会是超时值的数倍。模型配置经 `envs` 进入 node 进程，再继承给它拉起的 `claude` |

把工具面收窄同时保留审批，用 `extraArgs` 透传 CLI 选项，在上面的 `options` 里追加 `extraArgs: { restricted: null, tools: 'Bash' },`。`restricted` 移除其余内置工具、把文件工具限制在工作目录内，`tools` 点名保留需要的工具，两者与 `canUseTool` 可以同时使用。更多说明参见 [Claude Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview)。

**这个卡点不是针对沙箱内代码的安全边界。** 回调与 agent 在同一容器、同一 UID 下运行。沙箱内的代码可以通过 `/proc/<pid>/cmdline` 与 `/proc/<pid>/environ` 读到审批进程的参数与环境变量，可以改写卷上可写的 `approve.js`，也可以自己拉起 `claude --dangerously-skip-permissions`。这个写法只适合给「配合的 agent」加人工检查点。要对不可信代码强制审批，把审批权威放进同 Pod 的第二个容器：每个容器有独立的 PID 命名空间，agent 读不到审批容器的环境变量。审批令牌只放在该容器内，每次批准调用都校验它。本文不提供该形态的已验证清单。

### 4.3 休眠与唤醒

会话空闲时让实例休眠可以释放 CPU 与内存，有请求时再唤醒。本文在 [2.1](#21-通过-sandboxset-部署) 显式声明了 `pauseStrategy: {type: Stop}`，该策略下：

| 内容 | 是否保留 |
|---|---|
| 挂载卷（PVC）上的数据 | **保留** |
| 沙箱根文件系统 | 不保留 |
| 进程与内存状态 | 不保留 |
| 沙箱身份（Sandbox ID） | **保留** |

唤醒时控制器重建 Pod。因为 CLI、HOME 与工作目录都在卷上，**唤醒后无需重装，会话也能续接**；需要跨休眠保留的状态必须写到挂载卷。先写两个标记观察保留范围，再休眠：

```python
import json
from cc_common import run, WORKDIR

run(sbx, "printf 'volume-marker' > /opt/data/keep.txt; "
         "printf 'rootfs-marker' > /tmp/lost.txt", timeout=60)
sbx.pause()
```

用 `kubectl get sbx claude-code-sbs-xxxxx -n default -o jsonpath='{.status.phase}{"\n"}{.status.conditions[?(@.type=="SandboxPaused")].reason}{"\n"}'` 确认相位与休眠原因，预期输出 `Paused` 与 `StopPauseSucceed`。唤醒并核对保留范围，重建 Pod 需要时间，客户端要带重试：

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
        time.sleep(10)   # 重建 Pod 需要时间，等 10 秒重试

print(run(sbx, "cat /opt/data/keep.txt", timeout=90).stdout)
print(run(sbx, "cat /tmp/lost.txt 2>/dev/null || echo ABSENT", timeout=90).stdout)
print(run(sbx, "claude --version", timeout=120).stdout)
```

预期依次输出 `volume-marker`（卷上标记保留）、`ABSENT`（根文件系统标记丢失）、`2.1.330 (Claude Code)`（CLI 仍在卷上可用）。实测休眠 6.18 秒、带卷唤醒 17.97 秒。带 PVC 的池唤醒比无卷池慢，耗时随实例状态波动，调用侧请预留足够超时。跨休眠续接休眠前的会话：

```python
print(json.loads(run(sbx,
    'cd %s && claude --dangerously-skip-permissions --output-format json '
    '--resume %s -p "把我刚才让你回复的那两个字翻译成英文，只回复英文单词"'
    % (WORKDIR, result["session_id"]), timeout=360).stdout)["result"])
```

预期输出 `Roger`（措辞随模型而变，判据是它引用了休眠前的上下文）。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| 休眠策略与 `pause()` / `connect()` | 显式写 `pauseStrategy: {type: Stop}`，策略决定保留范围，不要依赖默认值。`pause()` 同步阻塞到实例进入 `Paused`；`connect()` 唤醒实例，刚转入休眠时底层动作可能仍在收尾，唤醒请求会被快速拒绝，稍等后重试即可成功 |
| 长连接、后台任务与保留时长 | 唤醒后 WebSocket、SSE、gRPC 等长连接不会自动恢复，需客户端主动重连；运行中的后台进程不保留，需重新发起，见 [4.1](#41-后台任务)。休眠保留时长通过 `e2b.agents.kruise.io/reserve-paused-sandbox-duration` 设置，取 Go duration 格式（7 天写 `168h`，不支持 `7d`），到期未唤醒的实例会被删除。更多说明参见[休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume) |

### 4.4 定时自动休眠与流量唤醒

若希望平台按固定时长自动休眠、并在有请求时自动唤醒，创建实例时传 `timeout` 与 `lifecycle`，**不要设置 `never-timeout`**：

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="claude-code-sbs", timeout=420, request_timeout=300,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

到期后实例自动休眠。此时向沙箱发送请求即可触发唤醒，**不必先调用 `connect()`**——SDK 的命令与文件操作同样经网关，也会唤醒实例。首次唤醒可能被快速拒绝，客户端必须带重试：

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
            time.sleep(10)   # 刚休眠时唤醒会被快速拒绝，等 10 秒重试

print(run_with_wake("echo awake").stdout)
```

预期输出 `awake`，实例相位从 `Paused` 回到 `Running`。实测首次唤醒在 0.05 秒内被拒（`sandbox wake failed`），等 10 秒重试即成功，耗时 17.68 秒。

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `on_timeout` | 必须显式设 `pause`。API 默认是 `kill`，不设会销毁实例 |
| `auto_resume` 与网关开关 | 设 `True` 挂载网关的流量唤醒规则，设为 `False` 时流量唤醒不生效，请求报 `healthy sandbox not found`。流量唤醒要求 Sandbox Gateway 开启 `enable-wake-on-traffic` |
| **唤醒后倒计时有 5 分钟下限** | 创建时的首次倒计时按 `timeout` 设定值生效；**唤醒后重新计时取 5 分钟下限**，小于 5 分钟的值按 5 分钟处理。实测唤醒后新的 `pauseTime` 距当时 401 秒。观测第二次休眠时窗口必须超过 300 秒，否则会误判成平台没有休眠 |
| 与 `never-timeout` 的关系 | 两者互斥。`never-timeout` 会阻止生成休眠时间字段，使定时休眠失效 |

核对网关开关，并观察休眠是否触发。**不要用 SDK 轮询探活**，那会重设倒计时：

```bash
kubectl get cm envoy-config -n sandbox-system -o yaml | grep -A 1 wake-on-traffic
kubectl get sandbox claude-code-sbs-xxxxx -n default \
  -o jsonpath='{.status.phase}{"\n"}{.spec.pauseTime}{"\n"}'
```

预期输出含 `enable-wake-on-traffic: true`，以及实例的 `phase` 与 `pauseTime`。同一处的 `wake-timeout-seconds` 是网关等待唤醒完成的上限。**取值随部署配置而不同，要按实例实际唤醒耗时设置。** 本文带卷实例唤醒约 18 秒，该上限要明显大于它。TTL 到点后 `phase` 从 `Running` 变为 `Paused`。`pauseTime` 是创建时按 `timeout` 算出的时刻。更多说明参见[自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume)。

### 4.5 升级与镜像替换

通过 `SandboxUpdateOps` 按标签批量修改实例的规格或镜像：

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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `selector`、`patch` 与 `stateFilter` | `selector` 必填，按标签选择目标实例。`patch` 是 Strategic Merge Patch，修改的是**沙箱模板**，不是 SandboxSet 本身；`stateFilter` 默认只作用于 `Running` 状态的实例。控制器会跳过 SandboxSet 控制的池成员，只有已认领实例才是合法目标 |
| 生效方式与并发限制 | 规格变更与镜像替换都会**重建 Pod**，进程与内存状态不保留，请在业务低峰执行并提前把需要保留的数据写入挂载卷。本文的 Claude Code 装在卷上，重建 Pod 后仍可用，但新镜像必须仍满足 Node ≥ 22。校验 webhook 只允许同一命名空间存在一个非终态的 `SandboxUpdateOps`。只要该命名空间里还有别的 ops 不是 `Completed` 或 `Failed`，新建就会被拒绝。刚创建的 ops 也算：它的相位还是空值。报错原文是 `there is an active SandboxUpdateOps in the same namespace: <name>`。控制器另有一层闸：另一个 ops 处于 `Updating` 时跳过本次 reconcile。终态 ops 不阻塞新建，但建议及时清理以免堆积 |

提交后先看 ops 状态，再回读 Pod 规格：

```bash
kubectl get sandboxupdateops claude-code-res-update -n default \
  -o jsonpath='{.status.phase} {.status.replicas} {.status.updatedReplicas} {.status.failedReplicas}{"\n"}'
kubectl get pod claude-code-sbs-xxxxx -n default \
  -o jsonpath='{.spec.containers[?(@.name=="sandbox")].resources.requests.cpu}{"\n"}'
```

预期输出 `Completed 1 1 0` 与 `1`。三个计数分别是本次 ops 选中实例的 replicas/updatedReplicas/failedReplicas。**判生效要同时回读 Pod 规格与 ops 状态。** 计数全为 0（`Completed 0 0 0`）表示这次没有选中任何要更新的实例，常见情况有两种：目标仍是 SandboxSet 控制的池成员，控制器按设计排除；或沙箱模板本来就等于补丁。先认领实例（见 [3.2](#32-申请实例并安装-claude-code)），并确认其相位在 `stateFilter` 内。替换镜像是同机制的变体，同样写 `patch.spec.containers[]`。**这是修改现有对象的字段**，把 `patch` 换成镜像即可：

```yaml
  patch:
    spec:
      containers:
        - name: sandbox
          image: node:<目标版本>-slim
```

正式提交前，把上面的 `patch` 片段合并进一份完整清单（`metadata.name` 另取一个，例如 `claude-code-image-update`），先做服务端校验：`kubectl apply --dry-run=server -f <你的清单文件>`，预期输出 `sandboxupdateops.agents.kruise.io/<你的清单名> created (server dry run)`。更多说明参见[升级沙箱](https://openkruise.io/zh/kruiseagents/user-manuals/sandbox-update)。

---

## 5. 最佳实践建议

1. **固定版本**：安装时钉 `@anthropic-ai/claude-code@2.1.330` 并设 `DISABLE_AUTOUPDATER=1`；SDK 固定 `e2b==2.50.0` 与 `e2b-code-interpreter==2.9.2`，保证可复现。
2. **镜像选型**：用 `node:22-slim` 一类满足 Node ≥ 22 且含 `/bin/bash` 与 `cp`/`mv`/`mkdir` 的镜像。容器只需 `command: ["sleep","infinity"]` 占位，**不要配 HTTP 探针**。生产环境把 Claude Code 预装进镜像，省掉运行时安装并摆脱对 npm registry 可达性的依赖；预装路径不要放在卷挂载点下，镜像内容在 Pod 重建后本就恢复，需要落卷的是会话、配置与工作目录。
3. **持久化落点**：显式声明 `pauseStrategy: {type: Stop}`，并把 CLI 安装目录、HOME 与配置目录、工作目录全部放到挂载卷上。根文件系统与进程不跨休眠保留。为 Pod 设置 `securityContext.fsGroup` 取运行身份的 GID（本文是 1000），不配时 `mount` 与 `df` 看着正常，非 root 写入却报 `Permission denied`。
4. **容器 env 不进 `commands.run`**：非密配置经 `envs` 每次传入，`DISABLE_AUTOUPDATER` 这类开关也要再传一次。`envs=` 传 PATH 会被忽略，**PATH 必须在命令内 `export`** 或用绝对路径。判安装成功要校验 `/opt/data/npm/bin/claude` 存在且绝对路径调用能输出版本号，不要用 `npm install ... | tail -2` 的退出码，它取自 `tail`，会掩盖失败。
5. **凭据边界**：真实模型 API Key **不进沙箱**，走出口代理凭据注入，沙箱内只放占位符；创建时传入的 `envs` 会记录在实例注解里，同样不要放真实凭据。Secret 建在出口代理所在命名空间，`credentialRef.secret.namespace` 显式指向它，data 键固定 `apiKey`，放错命名空间会 403。
6. **请求头与端点要对齐**：`ANTHROPIC_AUTH_TOKEN` 发 `Authorization: Bearer`，`ANTHROPIC_API_KEY` 发 `x-api-key`，SecurityProfile 的 `targetHeaders.names` 必须与之一致；`ANTHROPIC_BASE_URL` 填端点根地址，CLI 会自己拼 `/v1/messages`，不要在基址里加 `/v1`。
7. **出网策略不是可选项**：`runtimes` 里的 `traffic-proxy` 必须在池模板声明，漏配时认领后无法补注入。声明后必须配 `TrafficPolicy`，否则全部出网被拒；显式放行 `kube-dns`，白名单选中即隐式默认拒绝，不需要兜底 deny。对象没有 status 写入，改完留约 30 秒下发窗口再用真实 HTTP 请求核对，`socket.connect()` 在透明代理下恒成功，没有判别力。
8. **长任务用 `--bg`**：prompt 放在 `--` 之后，`--bg` 与 `-p` 互斥。用 `claude agents --json` 查状态、`claude logs` 取输出，后者需剥离 ANSI 控制字符。设了 `CLAUDE_CONFIG_DIR` 后，接受态键写在 `$CLAUDE_CONFIG_DIR/settings.json` 与 `$CLAUDE_CONFIG_DIR/.claude.json`，不是 `$HOME` 下。
9. **危险动作加人工卡点**：用 Agent SDK 的 `canUseTool` 逐次审批，`permissionMode` 设 `default`，回调自设超时并默认返回 `deny`，可用 `extraArgs` 收窄工具面。该卡点是给配合的 agent 用的检查点，不是针对沙箱内不可信代码的边界，见 [4.2](#42-人工审批卡点)。
10. **判据读字段与真实产物**：对话成功看 `is_error` 为 false 且 `usage.output_tokens` 大于 0；工具调用用沙箱外独立读回的文件内容验证，命令里的 `cd` 目录要与读回路径一致。多步任务用 `--resume` 复用会话，会话记录在卷上，跨休眠同样有效。
11. **自动休眠要显式 pause**：`on_timeout` 默认是 `kill`。唤醒后倒计时有 5 分钟下限，客户端要带重试，观察休眠用 kubectl 而不是 SDK 探活。
12. **升级判生效回读 Pod**：`SandboxUpdateOps` 的计数只统计本次选中的实例。计数全为 0 表示没选中任何目标——可能是未认领的池成员，也可能是模板已等于补丁。回读 Pod 规格确认新值。同一命名空间只能存在一个非终态 ops：第一个未到 `Completed` 或 `Failed` 前，webhook 会拒绝新建第二个。
13. **容量与释放**：按并发量设置预热池 `replicas`，用完及时 `kill()`；为休眠实例设置保留时长，避免长期占用存储，验证完把池缩到 0。

---

## 6. 参考文档

本文引用的外部文档汇总如下。

| 主题 | 链接 | 引用章节 |
|---|---|---|
| 上游项目 | [Claude Code](https://github.com/anthropics/claude-code) | 0 |
| 产品概述 | [OpenKruise Agents 核心概念](https://openkruise.io/zh/kruiseagents/core-concept) | 0 |
| 安装 | [安装](https://openkruise.io/zh/kruiseagents/installation) | 1.1 |
| 凭据管理 | [API Key 与团队管理](https://openkruise.io/zh/kruiseagents/user-manuals/api-keys-and-teams) | 1.1 |
| 域名与证书 | [通过自签名证书以 E2B 协议访问 sandbox-manager](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)、[使用 cert-manager 管理自签证书](https://openkruise.io/zh/kruiseagents/best-practices/cert-manager) | 1.2 |
| 网络隔离 | [流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control) | 1.4 |
| 独立云盘 | [存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template) | 2.1 |
| Claude Code 环境变量 | [Environment variables](https://code.claude.com/docs/en/env-vars) | 3.3 |
| 凭据注入 | [凭据注入](https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection) | 3.4 |
| Claude Code CLI 参考 | [CLI reference](https://code.claude.com/docs/en/cli-reference) | 4.1 |
| Claude Agent SDK | [Agent SDK](https://code.claude.com/docs/en/agent-sdk/overview) | 4.2 |
| 休眠与唤醒 | [休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume) | 4.3 |
| 自动休眠与唤醒 | [自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume) | 4.4 |
| 升级与镜像替换 | [升级沙箱](https://openkruise.io/zh/kruiseagents/user-manuals/sandbox-update) | 4.5 |

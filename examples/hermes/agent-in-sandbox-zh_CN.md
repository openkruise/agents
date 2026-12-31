# 运行 Hermes Agent 沙箱

该示例演示了如何通过 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 部署 [Hermes Agent](https://github.com/NousResearch/hermes-agent)。通过 E2B SDK 从预热池中获取 Hermes Agent 实例并进行初始化。

## 0. 基本概念

### Hermes Agent

`Hermes Agent` 是 Nous Research 开源的 AI Agent 运行框架（Agent Harness），提供统一的模型接入、工具调用、代码执行、会话记忆管理与定时任务能力，并自带一个 OpenAI 兼容的 API 服务供上层应用集成。

通过 OpenKruise Agents 部署 Hermes Agent，可以为每个 Agent 实例提供独立的沙箱环境，互相隔离。整个 Agent 运行在沙箱中，Agent 本体、会话数据与工具执行过程都在同一个沙箱内。你只需向集群申请实例、注入配置、调用 Agent 服务。

### 进程管理与启动命令

s6 是一个轻量的进程管理套件，为每个需要长驻的进程配一个监管者，进程退出后自动拉起；作为容器 1 号进程时还负责回收僵尸进程。Hermes Agent 官方镜像已内置 s6 用于进程管理。容器 1 号进程是 `s6-svscan`，Agent 主进程由 s6 监管看护。

启动时必须显式指定网关模式：

```yaml
args: ["gateway", "run"]
```

省略该参数时，容器会进入交互式终端界面。沙箱内没有终端，界面随即退出，表现为容器反复重启。镜像内的 `gateway install` 与 `gateway uninstall` 依赖 systemd，在容器中不可用，请一律使用 `gateway run`。

### 数据持久化

Hermes Agent 把配置、会话历史与技能数据都放在 `/opt/data`。沙箱休眠时**只保留挂载卷上的数据**，沙箱根文件系统与进程内存不保留（见 [5.1 休眠与唤醒](#51-休眠与唤醒)）。因此按数据的生命周期需求选择落点：

| 存储 | 适用数据 | 生命周期 |
|---|---|---|
| 沙箱根文件系统 | 单次任务的中间产物 | 随沙箱休眠或销毁丢失 |
| 独立云盘（`volumeClaimTemplates`） | 需要跨休眠保留的工作数据，例如会话历史、技能、模型权重缓存 | 跨休眠保留，随沙箱销毁释放 |

需要让 `/opt/data` 跨休眠保留时，把独立云盘挂到该路径，配置方法见 [5.3 挂载独立云盘](#53-挂载独立云盘)。

### OpenKruise Agents

[OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 是面向 Agent 沙箱生命周期管理的开源 Kubernetes Operator。它用声明式自定义资源管理沙箱，并对外提供 E2B 兼容接口，应用侧沿用原生 E2B SDK 即可申请与操作沙箱。

本文用到它的四项能力：

| 能力 | 说明 |
|---|---|
| 预热池 Warm Pool | 用 `SandboxSet` 预先创建待命实例，认领耗时百毫秒级，避免每次会话都等待冷启动 |
| 休眠与唤醒 | 空闲实例按需休眠以释放算力，有请求时再唤醒。支持按 TTL 定时休眠与入站流量自动唤醒 |
| 存储扩展 | 用 `volumeClaimTemplates` 为每个实例自动创建独立云盘，作为跨休眠保留的工作区 |
| 升级与镜像替换 | 通过 `SandboxUpdateOps` 按标签批量变更实例规格或替换镜像 |

沙箱内运行的代码可能来自不可信来源。OpenKruise Agents 的出口流量管控可以在请求离开集群时替换凭据，让真实 API Key 不进沙箱，配置方法见 [3.5 配置凭据注入](#35-配置凭据注入)。

---

## 1. 准备工作

### 1.1 集群与组件

| 前置 | 要求 |
|---|---|
| Kubernetes | ≥ 1.28；使用 `agent-runtime` 原生 sidecar 注入时需 **≥ 1.29** |
| Helm | v3.5+ |
| cert-manager 与 trust-manager | 启用 `enableTLS=true` 时需要 |
| 命名空间 | `sandbox-system` 需手动创建 |

添加 chart 仓库：

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm repo update
kubectl create ns sandbox-system
```

**先装控制器，再装 manager**——控制器提供 manager 依赖的 CRD：

```bash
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
| `e2b.domain` | E2B 协议域名。chart 会为 `api.<域名>`、`*.<域名>` 与 `<域名>` 三条主机名创建 Ingress |
| `e2b.adminApiKey` | E2B 管理 API Key。生产环境建议改用团队级 Key，见[API Key 与团队管理](https://openkruise.io/zh/kruiseagents/user-manuals/api-keys-and-teams) |
| `ingress.className` | 集群实际的 Ingress 控制器类名，例如 `nginx` |
| 安装顺序 | 控制器必须先于 manager。manager chart 同时部署 Sandbox Gateway，无需单独安装 |
| 不要用服务端 apply | 控制器在运行时以自己的字段管理器维护 webhook 配置上的 `template` 注解，用 SSA 安装会撞字段所有权冲突（`conflict with "manager"`）。Helm 3 默认客户端 apply，**不要加 `--server-side`** |

Ingress 把控制面流量（`api.<域名>`）路由到 Sandbox Manager 的 8080 端口，把数据面流量（`<域名>` 与 `*.<域名>`）路由到 Sandbox Gateway 的 7788 端口。

本文的凭据注入依赖出口流量管控组件。使用 chart 内嵌的 Agentio 栈时，安装 manager 需追加 `--set agentio.enabled=true`（默认关闭）。

更多说明参见[安装](https://openkruise.io/zh/kruiseagents/installation)。

### 1.2 域名与证书

`sandbox-manager` 需要一个域名对外提供 E2B 兼容接口，沙箱内的服务也通过该域名的子域访问。准备一个域名，并配置通配符证书与解析。

本文以 `<你的域名>` 为例。使用私网域名时，客户端必须处于能正确解析该域名的网络环境中。

使用自签名证书时，参见[通过自签名证书以 E2B 协议访问 sandbox-manager](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert)与[使用 cert-manager 管理自签证书](https://openkruise.io/zh/kruiseagents/best-practices/cert-manager)。

### 1.3 准备凭据 Secret

Hermes Agent 涉及两类凭据，落点不同：

| 凭据 | 用途 | 落点 |
|---|---|---|
| `API_SERVER_KEY` | Hermes API 校验调用方的**入向**凭据 | 建池时经 Secret 注入容器环境 |
| 模型服务 API Key | Agent 调用上游模型的**出口**凭据 | 存集群侧 Secret，由出口代理替换，**不进沙箱** |

先创建入向凭据。Hermes Agent 的 API 服务要求 `API_SERVER_KEY` 不少于 16 字符。未提供时镜像会在启动时自行生成一个随机值，调用方无法预知，因此预热池场景必须在建池时注入：

```bash
# 让 key 不进 shell history 与进程列表：先生成到文件
openssl rand -hex 32 > ./api-server-key && chmod 600 ./api-server-key
kubectl create secret generic hermes-api-key --from-file=API_SERVER_KEY=./api-server-key
rm -f ./api-server-key
```

再创建模型凭据 Secret，**建在出口代理所在的命名空间**，data 键固定为 `apiKey`。真实 key 用编辑器写进文件，不要放命令行：

```bash
install -m 600 /dev/null ./model-api-key   # 接着用编辑器把真实 key 写进这个文件
kubectl create secret generic hermes-llm-api-key \
  -n <出口代理命名空间> --from-file=apiKey=./model-api-key
rm -f ./model-api-key
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `<出口代理命名空间>` | 部署出口流量扩展组件（EPE / traffic-extension）的命名空间。用 `kubectl get deploy -A` 找到该组件即可确定 |
| 为什么放这里 | 出口代理只能读取其许可范围内的 Secret。放在业务命名空间时，取凭据会失败并按 `failStrategy: Block` 阻断请求，表现为上游返回 403 |
| data 键名 | `ApiKey` 类型的凭据转换固定读 `apiKey` 键 |
| 用 Secret 而非明文 | 避免凭据出现在 SandboxSet 或 SecurityProfile 资源体中 |

### 1.4 配置出网策略（可选）

沙箱内运行的代码可能来自不可信来源，建议收敛它的出网范围。`TrafficPolicy` 按 Pod 标签选中沙箱，持有一份有序的 egress 规则列表。

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: TrafficPolicy
metadata:
  name: hermes-agent-egress
  namespace: default
spec:
  selector:
    matchLabels:
      app: hermes-agent
  egress:
    rules:
      - action: allow
        to:
          - service:
              name: kube-dns
              namespace: kube-system
      - action: allow
        to:
          - cidr: <模型服务网段>
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `action` | 只有 `allow` 与 `reject` 两种，**没有 `deny`** |
| **白名单语义** | Pod 被策略选中后，**未匹配任何 allow 规则的出网流量一律被拒绝**。不需要写兜底 deny；要放行全部流量，显式 allow `cidr: 0.0.0.0/0` |
| 必须放行 DNS | 不放行 `kube-dns` Service 时域名解析失败，Agent 连不上任何按域名访问的服务 |
| `to` 的 peer 类型 | 支持 `cidr`、`service`、`fqdn`、`workload`，同一规则内多个 peer 是 OR 关系。CRD 里 `to` 可选；请显式声明 peer，要表达「全部目的地」就写 `cidr: 0.0.0.0/0` |
| `ports` | 可选，按协议与端口进一步限定 |
| 依赖运行时 | 沙箱必须带 `runtimes: [{name: traffic-proxy}]`，见 [2.1](#21-通过-sandboxset-部署) |
| 生效范围 | 池化沙箱**只在被认领后**才成为策略作用对象 |
| 状态 | CRD 定义了 `status.conditions`（`Accepted`、`Programmed`），但本仓没有组件写入它们。**不能靠 `kubectl get` 判断是否生效**，判据只能是真实流量 |

按上例只放行 DNS 与模型服务网段后，沙箱访问其他目的地会被拒绝。核对时用**真实 HTTP 请求**，不要用 TCP 连接探测：出口代理会透明接受本地连接，`connect()` 恒成功，不代表端到端可达。

更多说明参见[流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control)。

---

## 2. 部署 Hermes Agent 预热池

### 2.1 通过 SandboxSet 部署

创建 SandboxSet 来部署 Hermes Agent 预热池：

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: hermes-agent-sbs
  namespace: default
spec:
  replicas: 1
  pauseStrategy:
    type: Stop
  runtimes:
    - name: agent-runtime        # 注入运行时组件，E2B 命令与文件接口依赖它
    - name: traffic-proxy        # 注入出口代理，凭据注入依赖它
  template:
    metadata:
      labels:
        app: hermes-agent
        inject-model-key: "true"  # 供凭据注入策略选中，见 3.5
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      dnsPolicy: ClusterFirst
      hostname: hermes
      containers:
        - name: sandbox
          # 镜像来源 Hermes Agent 官方发布
          image: nousresearch/hermes-agent:latest
          args: ["gateway", "run"]
          securityContext:
            readOnlyRootFilesystem: false
          env:
            # 对外提供 API 服务时绑定全部网卡，详见第 4 节
            - name: API_SERVER_HOST
              value: "0.0.0.0"
            - name: API_SERVER_KEY
              valueFrom:
                secretKeyRef:
                  name: hermes-api-key
                  key: API_SERVER_KEY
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
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `args: ["gateway","run"]` | 以网关模式启动。省略时容器进入交互式界面，因无终端而退出，表现为反复重启 |
| `runtimes: agent-runtime` | 注入运行时组件。缺少该项时 E2B 的命令执行与文件读写接口不可用 |
| `runtimes: traffic-proxy` | 注入出口代理。**必须在池模板里声明**——实例被认领时无法再注入 sidecar，模板漏配则凭据注入永不生效 |
| `pauseStrategy.type: Stop` | 显式声明休眠策略。休眠时释放算力，**只保留挂载卷数据**，根文件系统与内存不保留，唤醒时重建 Pod |
| `securityContext.runAsUser` | 不要设置。镜像对启动 UID 有校验，非预期 UID 会导致启动失败。调整运行账号请使用 `HERMES_UID` / `HERMES_GID` 环境变量 |
| `API_SERVER_HOST` | API 服务绑定地址，镜像默认 `127.0.0.1`。需要从集群外访问时设为 `0.0.0.0` |
| `API_SERVER_KEY` | 经 `secretKeyRef` 注入。注意 `/opt/data/.env` 以覆盖方式加载，若该文件中已存在非空 `API_SERVER_KEY`，它会覆盖容器环境变量的值 |
| `resources.requests` | 必须显式设置。本文与 `limits` 取相同值 |
| `replicas` | 预热实例数量。池中无可用实例时，新建请求会走冷启动，耗时显著增加。按并发量调整 |

`traffic-proxy` 会占用端口 `15001`、`15006`、`15012`、`15020`、`15021`、`15090`，并以 UID/GID `1337` 运行。业务容器不要监听这些端口，也不要使用该 UID/GID。

**池内共享凭据**：整池共用一个 Secret 时，实例间共享同一 `API_SERVER_KEY`，沙箱内的代码读到后可尝试访问其他实例。多租户生产环境建议每实例独立凭据，并用出网策略限制横向访问。

镜像使用 `latest` 便于跟随上游更新。生产环境建议固定到具体版本标签，避免实例重建时镜像版本发生变化。若集群拉取公网镜像较慢，可将镜像转存到集群可达的镜像仓库。

### 2.2 验证部署

```bash
kubectl apply -f hermes-agent-sbs.yaml

# 查看预热池状态
kubectl get sbs hermes-agent-sbs
```

预期输出：

```
NAME               REPLICAS   AVAILABLE   UPDATEDREPLICAS   UPDATEDAVAILABLEREPLICAS   UPDATEREVISION   AGE
hermes-agent-sbs   1          1           1                 1                          xxxxxxxx         90s
```

查看未被认领的可用实例：

```bash
kubectl get sbx -l agents.kruise.io/sandbox-pool=hermes-agent-sbs,agents.kruise.io/sandbox-claimed=false
```

多个标签条件用逗号写在同一个 `-l` 里。写成两个 `-l` 时只有最后一个生效，会把其他预热池的实例一起列出来。

预期输出：

```
NAME                     STATUS    AGE   CLAIMED   SHUTDOWN_TIME   PAUSE_TIME   RECYCLEDCOUNT   MESSAGE
hermes-agent-sbs-xxxxx   Running   90s   false
```

池就绪后，再核对两项配置是否真正生效：

```bash
# 1. 进程管理：应输出 s6-svscan
kubectl exec <Pod名称> -c sandbox -- ps -p 1 -o comm=

# 2. 重启次数：RESTARTS 应为 0
kubectl get pod -l app=hermes-agent
```

第 1 项预期输出 `s6-svscan`。若 1 号进程不是它，说明 s6 没有接管进程管理。第 2 项若持续增长，先检查 `args` 是否漏配。

---

## 3. 通过 E2B SDK 从预热池申请 Hermes Agent

你可以通过以下环境变量将原生 E2B Python SDK 与 JavaScript SDK 连接到 `sandbox-manager`。本节以 Python SDK 为例。

### 3.1 初始化环境

```bash
pip install "e2b==2.50.0" "e2b-code-interpreter==2.9.2"

export E2B_DOMAIN=<你的域名>
export E2B_API_KEY=<你的API Key>

# 使用自签名证书时
export SSL_CERT_FILE=/path/to/ca.pem
```

为保持与 v1 API 兼容，本文示例固定使用 `e2b==2.50.0`，这是创建和连接操作仍使用 v1 API 的最新正式版本。自 `e2b==2.51.0` 起，`Sandbox.create()` 与 `Sandbox.connect()` 改为调用 v2 API。请同时固定两个包的版本，避免依赖升级改变接口版本。

### 3.2 创建 Sandbox

创建 `create_sandbox.py`：

```python
from e2b import Sandbox

# 从预热池获取实例。never-timeout 关闭默认的 300 秒自动回收
sbx = Sandbox.create(
    template="hermes-agent-sbs",
    metadata={"e2b.agents.kruise.io/never-timeout": "true"},
)
print(f"Sandbox ID: {sbx.sandbox_id}")
```

执行：

```bash
python create_sandbox.py
```

预期输出：

```
Sandbox ID: default--hermes-agent-sbs-42vbd
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `template` | 传预热池（SandboxSet）名称，不是镜像名 |
| `never-timeout` | 关闭默认 300 秒自动回收，长会话必须设置 |
| Sandbox ID | 格式为 `{Namespace}--{Sandbox名称}`，Sandbox 名末尾的 5 位后缀由控制器随机生成。访问沙箱内服务时需要使用完整 ID |
| 释放实例 | 用完调用 `sbx.kill()`。已认领的实例不会退回池中，不释放会持续占用容量，使后续请求走冷启动 |

本文后续统一沿用示例 `default--hermes-agent-sbs-42vbd`，实际操作时请替换为你的实例 ID。

池中有可用实例时获取耗时约 0.1 秒；没有可用实例时会新建，耗时显著增加。请按并发量设置 `replicas`。

若希望实例空闲时自动休眠、有请求时自动唤醒，见 [5.2 定时自动休眠与流量唤醒](#52-定时自动休眠与流量唤醒)，那种场景下不要设置 `never-timeout`。

### 3.3 获取 Sandbox 信息

通过 kubectl 查看详情：

```bash
kubectl describe sandbox hermes-agent-sbs-42vbd -n default
```

预期输出（节选）：

```
Status:
  Phase:                   Running
  Pod Info:
    ...
```

### 3.4 配置模型

Hermes Agent 通过 OpenAI 兼容接口访问模型服务。镜像默认指向 OpenRouter，接入自有模型服务或其他模型服务商时，改写三项配置并设置凭据。

沙箱内运行的代码可能来自不可信来源，**真实 API Key 不要放进沙箱**。这里只填占位符，真实凭据由出口代理在转发时注入，配置方法见 [3.5 配置凭据注入](#35-配置凭据注入)。

在沙箱内执行，`<...>` 替换为实际值：

```bash
export HERMES_HOME=/opt/data HOME=/opt/data

/opt/hermes/bin/hermes config set model.provider custom
/opt/hermes/bin/hermes config set model.base_url '<模型服务端点>'
/opt/hermes/bin/hermes config set model.default '<模型名>'
/opt/hermes/bin/hermes config set model.api_key 'PLACEHOLDER-NOT-A-REAL-KEY'
```

**关键配置说明：**

| 项 | 说明 |
|---|---|
| `HERMES_HOME` 与 `HOME` | **必须显式导出**。生效配置是 `$HERMES_HOME/config.yaml`，容器内即 `/opt/data/config.yaml`。通过 E2B 命令通道执行时不继承容器环境变量，不导出会写入另一个目录，网关读不到，表现为「配置已设置却报未连接模型服务」 |
| `model.provider` | 填 `custom`，适用于任何 OpenAI 兼容端点。合法取值以 `hermes doctor` 的输出为准，配置文件注释中的别名不一定有效 |
| `model.base_url` | 模型服务的 OpenAI 兼容端点 |
| `model.default` | 模型名，按端点提供的取值填写 |
| `model.api_key` | 填**占位符**，不是真实 Key。`config set` 会把该值写入 `/opt/data/.env` 的 `HERMES_MODEL_API_KEY`，配置文件只保留 `${HERMES_MODEL_API_KEY}` 引用 |
| 改写方式 | 用 `config set` 逐项设置。配置文件体量大且含大量注释，不要整份覆盖 |
| 执行身份 | 命令以镜像内的 `hermes` 身份执行（uid 10000） |

配置完成后重启网关使其生效：

```bash
/command/s6-svc -r /run/hermes-service/gateway-default
```

重启对象是 profile 网关 `gateway-default`，不是 `main-hermes`；`s6-svc` 需使用绝对路径。重启后 API 服务需要约 5–10 秒才恢复监听，客户端应轮询 `/health` 至 200 后再发起业务请求。若刚调整过模型服务侧的上下文配置，需再重启一次网关，网关会缓存上下文探测结果。

**模型服务选型的两条硬性要求**：Hermes Agent 要求模型上下文不小于 64,000 tokens，低于该值会拒绝启动 Agent；单次请求的系统提示与工具定义合计可达 3–4 万 tokens。

### 3.5 配置凭据注入

把真实 API Key 放进沙箱存在泄露风险。OpenKruise Agents 的出口代理可以在转发请求时替换凭据：**沙箱内只持占位符，真实凭据存集群侧 Secret，由代理替换后再发往目标服务**，对应用透明。

凭据 Secret 已在 [1.3](#13-准备凭据-secret) 创建。本节创建注入规则：

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SecurityProfile
metadata:
  name: hermes-llm-inject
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
              name: hermes-llm-api-key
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
| `selector` | 匹配 Pod 标签。把 `inject-model-key: "true"` 写在 SandboxSet 模板的 labels 上即可，见 [2.1](#21-通过-sandboxset-部署) |
| `domains` | 目标服务域名，支持 `*.example.com` 通配。只有匹配的域名会被注入 |
| `credentialRef.secret` | 指向 [1.3](#13-准备凭据-secret) 创建的 Secret。`namespace` 显式指定为出口代理所在命名空间 |
| `targetHeaders.names` | 要覆写的请求头列表 |
| `value.template` | Go 模板，`{{ .Token }}` 是固定写法，代表从 Secret 取到的真实凭据 |
| `failStrategy` | 取凭据失败时的处理，默认 `Block` 阻断请求；设为 `Allow` 则放行原始请求 |
| 规则数量 | 单条规则只支持一个 `tokenTransformation`。不同域名注入不同凭据要拆成多条规则 |
| 作用方向 | 只对经出口代理的**出口**请求生效 |

**HTTPS 目标需要代理终止 TLS**。代理要改写 `authorization` 头，必须先解密流量。请确认目标域名已纳入出口网关的 TLS 终止范围，且沙箱信任网关 CA。**不要用跳过证书校验的参数替代 CA 信任。**

配置完成后，按 [3.4](#34-配置模型) 在沙箱内填入占位符并重启网关，即可正常对话——沙箱内没有真实凭据，请求经代理时才被补全。

验证注入是否生效，看出口流量扩展组件的审计日志：

```bash
kubectl logs -n <出口代理命名空间> -l app.kubernetes.io/name=traffic-extension --tail=50
```

命中注入的请求 `outcome` 为 `mutated`，`actions` 中会点名命中的规则；取不到凭据时为 `blocked`，未命中时为 `passthrough`。这比只看模型回复更直接。

更多说明参见[凭据注入](https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection)。

---

## 4. 访问 Hermes Agent

Hermes Agent 在容器内提供 OpenAI 兼容的 API 服务，默认端口 8642。按 [2.1](#21-通过-sandboxset-部署) 设置 `API_SERVER_HOST=0.0.0.0` 后，可从集群外经网关访问。

### 4.1 通过 E2B 原生接口访问

URL 格式：

```
https://{port}-{sandbox-id}.{域名}/{path}
```

健康检查接口不需要凭据：

```bash
curl --cacert /path/to/ca.pem \
  "https://8642-default--hermes-agent-sbs-42vbd.<你的域名>/health"
```

预期输出：

```json
{"status": "ok", "platform": "hermes-agent", "version": "0.23.3"}
```

其余接口需要携带 API 凭据，即 [1.3](#13-准备凭据-secret) 中写入 Secret 的值：

```bash
export HERMES_API_KEY=<Secret 中的 API_SERVER_KEY>

curl --cacert /path/to/ca.pem \
  -H "Authorization: Bearer $HERMES_API_KEY" \
  "https://8642-default--hermes-agent-sbs-42vbd.<你的域名>/v1/models"
```

预期输出：

```json
{"object": "list", "data": [{"id": "hermes-agent", "object": "model", "owned_by": "hermes"}]}
```

返回的 `data` 中是网关对外提供的服务名，默认 `hermes-agent`，取自 profile 名，可用 `API_SERVER_MODEL_NAME` 环境变量覆盖。它占用 OpenAI 协议 `model` 字段的位置，供兼容 OpenAI 的前端选择，**不是上游模型名**——实际使用的模型由 [3.4](#34-配置模型) 的 `model.default` 决定。凭据缺失或错误时返回 401。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| 绑定地址 | 网关不代理 loopback。服务绑 `127.0.0.1` 时外部访问返回 503，必须绑 `0.0.0.0` |
| 认领状态 | 只有已认领的实例可被路由。直接访问未认领的预热池成员返回 502 |
| 鉴权 | 绑定 `0.0.0.0` 不会放开鉴权。除 `/health` 外均需 Bearer 凭据 |
| 域名解析 | 使用私网域名时，客户端需处于可正确解析该域名的网络环境中 |
| 服务就绪 | 实例状态变为 Running 后，Agent 还需数秒才完成 API 监听。此期间访问返回 503，客户端应轮询 `/health` 至 200 后再发起业务请求 |

生产环境请限制入站来源与沙箱出网范围，参见[流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control)。

### 4.2 发起对话

按 [3.4](#34-配置模型) 与 [3.5](#35-配置凭据注入) 接好模型服务后，即可通过 OpenAI 兼容的对话接口与 Agent 交互：

```bash
export HERMES_API_KEY=<Secret 中的 API_SERVER_KEY>

curl --cacert /path/to/ca.pem \
  -H "Authorization: Bearer $HERMES_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
        "model": "hermes-agent",
        "messages": [{"role": "user", "content": "用一句中文介绍你自己"}],
        "max_tokens": 256,
        "stream": false
      }' \
  "https://8642-default--hermes-agent-sbs-42vbd.<你的域名>/v1/chat/completions"
```

回复在 `choices[0].message.content` 中，`finish_reason` 为 `stop`。

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `model` | 填网关对外提供的服务名，默认 `hermes-agent`，可从 [4.1](#41-通过-e2b-原生接口访问) 的 `/v1/models` 获取。它不是 Hermes Agent 真实调用的上游模型名，实际模型由 `model.default` 决定 |
| `messages` | 传入完整的多轮消息数组即可保持上下文 |
| 客户端超时 | 单次请求包含系统提示与工具定义，耗时随模型服务算力变化，建议不小于 180 秒 |

多轮对话与自主工具调用在本部署环境下均可正常发挥，且**工具执行与产物都落在沙箱内**，不落在客户端——这是把整个 Agent 放进沙箱的直接收益。

验证工具调用时，**不要采信模型回复里的「已创建」**，要从沙箱外独立读回产物：

```bash
kubectl exec <Pod名称> -c sandbox -- cat /tmp/oka-demo/keep.txt
```

自我进化产生的记忆与技能文件位于 `/opt/data`。该路径在沙箱根文件系统上，**休眠后会丢失**；需要跨休眠保留时按 [5.3 挂载独立云盘](#53-挂载独立云盘) 把云盘挂到 `/opt/data`。

### 4.3 通过 kubectl port-forward 访问（本地调试）

```bash
kubectl port-forward hermes-agent-sbs-42vbd 18642:8642 -n default
```

然后在本地访问：

```bash
curl http://127.0.0.1:18642/health
```

预期输出与 [4.1](#41-通过-e2b-原生接口访问) 一致。该方式仅用于本地调试，不需要域名与证书。

---

## 5. 进阶使用

### 5.1 休眠与唤醒

会话空闲时让实例休眠，可以释放 CPU 与内存；有请求时再唤醒。

本文在 [2.1](#21-通过-sandboxset-部署) 显式声明了 `pauseStrategy: {type: Stop}`。该策略下：

| 内容 | 是否保留 |
|---|---|
| 挂载卷（PVC）上的数据 | **保留** |
| 沙箱根文件系统 | 不保留 |
| 进程内存与运行中的进程 | 不保留 |
| 沙箱身份（Sandbox ID） | **保留** |

唤醒时控制器重建 Pod，进程重新启动。因此**需要跨休眠保留的状态必须写到挂载卷上**，见 [5.3](#53-挂载独立云盘)。

手动休眠与唤醒：

```python
from e2b import Sandbox

sbx = Sandbox.connect("default--hermes-agent-sbs-42vbd")

# 休眠，释放算力
sbx.pause()

# 唤醒并重新连接
sbx = Sandbox.connect(sbx.sandbox_id)
```

实测休眠约 5–7 秒、唤醒约 3 秒，唤醒后沙箱身份不变，挂载卷上的文件仍可读，根文件系统上的文件与休眠前的进程都不在了。耗时随实例状态波动，调用侧请预留足够超时。

**关键配置说明：**

| 项 | 说明 |
|---|---|
| 休眠策略 | 显式写 `pauseStrategy: {type: Stop}`。策略决定保留范围，不要依赖默认值 |
| 长连接 | 唤醒后 WebSocket、SSE、gRPC 等长连接不会自动恢复，需客户端主动重连 |
| 休眠保留时长 | 通过 `e2b.agents.kruise.io/reserve-paused-sandbox-duration` 设置，取 Go duration 格式（7 天写 `168h`，不支持 `7d`），到期未唤醒的实例会被删除 |
| 应用状态 | 把会话历史、记忆与技能落到挂载卷；`prePause` 钩子可用于休眠前刷盘，见[休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume) |

更多说明参见[休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume)。

### 5.2 定时自动休眠与流量唤醒

若希望平台按固定时长自动休眠、并在有请求时自动唤醒，创建实例时传 `timeout` 与 `lifecycle`，**不要设置 `never-timeout`**：

```python
from e2b import Sandbox

sbx = Sandbox.create(
    template="hermes-agent-sbs",
    timeout=600,
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
```

到期后实例自动休眠。此时向沙箱发送请求即可触发唤醒，**不必先调用 `connect()`**——SDK 的命令与文件操作同样经网关，也会唤醒实例。

```python
# 不调用 connect，直接发命令
print(sbx.commands.run("echo awake", user="hermes").stdout)
```

预期输出 `awake`，实例相位从 `Paused` 回到 `Running`。

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `on_timeout` | 必须设 `pause`。API 默认是 `kill`，不设会销毁实例 |
| `auto_resume` | 设 `True`，挂载网关的流量唤醒规则。设为 `False` 时流量唤醒不生效，请求报 `healthy sandbox not found` |
| 网关开关 | 流量唤醒要求 Sandbox Gateway 开启 `enable-wake-on-traffic` |
| **唤醒后倒计时有 5 分钟下限** | 创建时的首次倒计时按 `timeout` 设定值生效；**唤醒后重新计时取 5 分钟下限**，小于 5 分钟的值按 5 分钟处理。观测第二次休眠时窗口必须超过 300 秒，否则会误判成平台没有休眠 |
| **客户端要带重试** | 实例刚转为休眠时底层动作可能仍在收尾，此时的唤醒请求会被网关快速拒绝并返回 503。稍等后重试即可成功 |
| 与 `never-timeout` 的关系 | 两者互斥。`never-timeout` 会阻止生成休眠时间字段，使定时休眠失效 |

核对网关开关：

```bash
kubectl get cm envoy-config -n sandbox-system -o yaml | grep -A 1 wake-on-traffic
```

预期输出：

```
                              enable-wake-on-traffic: true
                              wake-timeout-seconds: 600
```

观察休眠是否触发，用 kubectl 读相位与时间字段。不要用 SDK 轮询探活，唤醒会重设倒计时：

```bash
kubectl get sandbox <沙箱名称> -n default \
  -o jsonpath='{.status.phase}{"\n"}{.spec.pauseTime}{"\n"}'
```

预期 TTL 到点后 `phase` 从 `Running` 变为 `Paused`。

更多说明参见[自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume)。

### 5.3 挂载独立云盘

沙箱根文件系统不跨休眠保留，需要保留的数据放独立云盘。控制器为每个实例自动创建一块云盘，挂载后是真实块设备，不受沙箱根文件系统的容量限制。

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

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `provisioner` | 云盘提供方，按集群实际的 CSI 驱动填写 |
| `parameters.type` | 云盘类型，按提供方支持的取值填写 |
| `volumeBindingMode: WaitForFirstConsumer` | 延迟绑定，先调度 Pod 再根据可用区创建云盘 |
| `reclaimPolicy` | `Delete` 时 PVC 删除后云盘随之释放；改为 `Retain` 只保留云盘不删除，PVC 仍会级联删除，新实例不会自动接管该盘 |

再在 SandboxSet 中声明卷模板与挂载点。以下是**修改现有对象的字段**，不是独立清单：

```yaml
spec:
  template:
    spec:
      securityContext:
        fsGroup: 10000
      containers:
        - name: sandbox
          volumeMounts:
            - name: pvcdata
              mountPath: /opt/data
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
| `mountPath` | 必须是空目录。挂到 `/opt/data` 即让 Hermes 的配置、会话与技能跨休眠保留 |
| **`fsGroup`** | 取沙箱执行身份的 GID，Hermes 镜像是 uid/gid 10000。部分镜像与挂载路径下，新格式化的云盘属主是 root，非 root 身份写入会失败，而 `mount` 与 `df` 看起来完全正常；设 `fsGroup` 可覆盖这种情况 |
| 生命周期 | 控制器为每个实例创建名为 `pvcdata-<沙箱名>` 的 PVC，其 ownerReference 指向该 Sandbox。沙箱删除时 PVC 级联删除 |
| 跨休眠行为 | 休眠→唤醒后云盘上的文件仍在，根文件系统上的文件丢失 |
| 适用数据 | 需要跨休眠保留的工作数据。云盘随沙箱销毁释放，**不是跨实例的持久化存储** |

更多说明参见[存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template)。

### 5.4 升级与镜像替换

通过 `SandboxUpdateOps` 按标签批量修改实例的规格或镜像：

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxUpdateOps
metadata:
  name: hermes-agent-image-update
  namespace: default
spec:
  selector:
    matchLabels:
      app: hermes-agent
  stateFilter:
    states: ["Running"]
  patch:
    spec:
      containers:
        - name: sandbox
          image: nousresearch/hermes-agent:<目标版本>
```

**关键配置说明：**

| 参数 | 说明 |
|---|---|
| `selector` | 必填，按标签选择目标实例 |
| `patch` | Strategic Merge Patch，修改的是沙箱模板，不是 SandboxSet 本身 |
| `stateFilter` | 默认只作用于 `Running` 状态的实例 |
| 生效方式 | 规格变更与镜像替换都会**重建 Pod**，进程与内存状态不保留。请在业务低峰执行，并提前把需要保留的数据写入挂载卷 |
| 并发限制 | 同一命名空间同时只能有一个**未完成**的 `SandboxUpdateOps`。`Completed` 与 `Failed` 是终态，不阻塞新建；建议及时清理以免堆积 |

提交后核对状态：

```bash
kubectl get sandboxupdateops hermes-agent-image-update -n default -o jsonpath='{.status}'
```

预期输出中 `phase` 为 `Completed`，`updatedReplicas` 等于命中的实例数，`failedReplicas` 为 0。

更多说明参见[升级沙箱](https://openkruise.io/zh/kruiseagents/user-manuals/sandbox-update)。

---

## 6. 最佳实践建议

1. **启动命令**：始终显式指定 `args: ["gateway","run"]`，以网关模式启动 Agent。
2. **运行账号**：不要设置 `securityContext.runAsUser`。需要调整运行账号时使用 `HERMES_UID` / `HERMES_GID`。
3. **休眠策略与数据落点**：显式声明 `pauseStrategy: {type: Stop}`，并把需要跨休眠保留的数据（会话、记忆、技能）放到挂载卷上。根文件系统与进程内存不保留。
4. **挂载卷权限**：为 Pod 设置 `fsGroup`，取沙箱执行身份的 GID，否则非 root 身份无法写入新云盘。
5. **命令执行语义**：沙箱内的命令按次执行，工作目录与环境变量不跨调用保留。需要跨命令传递状态时请写入文件。
6. **长连接**：唤醒后主动重连 WebSocket、SSE 与 gRPC，不要假设连接随实例一起恢复。
7. **凭据边界**：真实模型 API Key **不进沙箱**，走出口代理凭据注入，沙箱内只放占位符，见 [3.5](#35-配置凭据注入)。Hermes API 自身的入向凭据经 Secret 在建池时注入，不要在认领时通过环境变量传入。
8. **出口代理必须在池模板声明**：`runtimes` 里的 `traffic-proxy` 漏配时，认领后无法补注入，凭据注入永不生效。
9. **网络隔离**：生产环境用 `TrafficPolicy` 收敛沙箱出网范围，见 [1.4](#14-配置出网策略可选)，并用独立网络隔离阻断横向访问。对外暴露服务时保留应用层鉴权。
10. **镜像版本**：生产环境固定镜像版本，避免实例重建时版本漂移；升级前把需保留的数据落到挂载卷。
11. **容量与保留期**：按并发量设置预热池 `replicas`，用完及时释放实例；为休眠实例设置保留时长，避免长期占用存储。
12. **模型服务选型**：选择支持工具调用（tool calling）的模型，上下文不小于 64,000 tokens，并按单次请求 3–4 万 tokens 的量级估算算力，详见 [3.4](#34-配置模型)。
13. **每实例独立入向凭据**：池内共享 `API_SERVER_KEY` 时存在横向访问风险，多租户生产环境建议为每个实例使用独立凭据。

---

## 7. 参考文档

本文引用的外部文档汇总如下。

| 主题 | 链接 | 引用章节 |
|---|---|---|
| 上游项目 | [Hermes Agent](https://github.com/NousResearch/hermes-agent) | 0 |
| 产品概述 | [OpenKruise Agents 核心概念](https://openkruise.io/zh/kruiseagents/core-concept) | 0 |
| 安装 | [安装](https://openkruise.io/zh/kruiseagents/installation) | 1.1 |
| 凭据管理 | [API Key 与团队管理](https://openkruise.io/zh/kruiseagents/user-manuals/api-keys-and-teams) | 1.1 |
| 域名与证书 | [通过自签名证书以 E2B 协议访问 sandbox-manager](https://openkruise.io/zh/kruiseagents/best-practices/use-self-signed-cert) | 1.2 |
| 域名与证书 | [使用 cert-manager 管理自签证书](https://openkruise.io/zh/kruiseagents/best-practices/cert-manager) | 1.2 |
| 凭据注入 | [凭据注入](https://openkruise.io/zh/kruiseagents/user-manuals/security/credential-injection) | 3.5 |
| 网络隔离 | [流量访问控制](https://openkruise.io/zh/kruiseagents/user-manuals/security/traffic-access-control) | 1.4、4.1、6 |
| 休眠与唤醒 | [休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume) | 5.1 |
| 自动休眠与唤醒 | [自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume) | 5.2 |
| 独立云盘 | [存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template) | 5.3 |
| 升级与镜像替换 | [升级沙箱](https://openkruise.io/zh/kruiseagents/user-manuals/sandbox-update) | 5.4 |

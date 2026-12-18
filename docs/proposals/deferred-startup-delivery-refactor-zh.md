# Deferred 启动交付重构：职责、发布与应用验收

> 状态：本地实现的架构评审稿。本文描述本次 Deferred 重构的目标和实现边界，不代表集群验收结果。建议从第 2 节职责边界、第 5 节探针契约和第 7 节三张时序图开始看。
>
> 基线：社区工作分支 `feat/deferred-startup-wiring`（起草时 `afd697b0`）。本文补充[动态环境变量注入提案](./20260701-dynamic-env-injection.md)，不替代其公开 API 和 wrapper 契约。

## 1. 目标与边界

在 `startupMode: Deferred` 下，预热 Pod 可以先具备申领条件，同时主容器等待本次交付的环境变量和命令。重构要解决两个问题：**谁可以放行业务进程**，以及**什么证据足以宣告交付成功**。首次交付继续由 claim/clone 路径负责；同一 Sandbox 曾经完成首次发布之后，因生命周期动作需要在当前 Pod 恢复启动数据，由 Sandbox controller 负责。另一条路径只能核对已发生的发布并补账，不能接手执行。

- 覆盖 Deferred 热池申领、预选与冷建、checkpoint clone，以及同一 Sandbox 的 resume、重建或 upgrade 引起的 replay。独立 `SandboxClaim` controller 仍是一批一次性的 claim 执行方，不接管已完成 claim 的 Sandbox 生命周期。
- 不新增首次交付协调器，不把 claim/clone 搬进 Sandbox controller。保持现有 `API → Manager → Infra` 分层；共享代码可提供输入校验、目标围栏、发布和验收原语，但不决定业务归属，不引入 controller 对 Manager/Infra 的反向依赖。
- `Immediate` 的池筛选、等待 Ready、初始化和交付契约保持不变。保留现有 quota/admission、身份和 token API、授权及错误映射；不更改路由健康语义，不发明新的公开健康或幂等 API，也不扩展到 HTTP/TCP/gRPC 应用探针、sidecar 探针或持续健康监控。

## 2. 路径与写入权限

现有入口保留在 [claim engine](../../pkg/lifecycle/claim/engine.go)、[checkpoint clone](../../pkg/sandbox-manager/infra/sandboxcr/clone.go) 和 [Sandbox controller initializer](../../pkg/controller/sandbox/core/sandbox_initializer.go)。现有 [runtime 发布](../../pkg/utils/runtime/env_inject.go) 与 [Pod wrapper 接线](../../pkg/controller/sandbox/core/envs_wrap.go) 提供复用点。重构在这些入口之间划清执行和补账，不让共享 helper 自行选择 owner，也不把现有发布 helper 的成功返回当成应用验收通过。

| 路径 | 何时拥有执行权 | 可以做什么 | 不能做什么 |
| --- | --- | --- | --- |
| claim（独立 `SandboxClaim` 或 Manager 经 `sandboxcr`）／clone（包括 checkpoint 来源） | 已锁定／新建 Sandbox，执行该次首次交付 | 使用封存请求，按现有顺序完成初始化及交付前步骤，发布启动数据并执行本次验收；已有同一绑定续做入口时仍走原路径 | 不接手 controller 的生命周期 replay；已发布或发布结果不明时不得把错误标成可换实例重试 |
| Sandbox controller | 证据表明首次发布已完成，并且是同一 Sandbox 的生命周期动作需要处理当前 Pod | 复用已封存请求，执行所需的 replay；若已从恢复现场确认发布，补当前 Pod 的发布账，不重复放行 | 首次交付未完成或归属不明时，不代做初始化、发 token、挂载或发布，不启动对方的健康验收 |
| 任一非 owner 路径 | 可观察到可信的当前 Pod 发布证据 | 只读核验；回读到匹配证据后，在围栏和 CAS 下补写发布完成账 | 不写启动文件、不发健康 challenge、不清理在途 staging、不重跑有副作用的步骤，不从 `Ready` 推断交付归属 |

判定 ownership 不能只看 `Running`、当前 Pod UID 与旧记录不同、或某个条件为 Pending。**绑定成立、首次发布成立、当前 Pod 发布成立**是三件事。首次发布尚无可信证据时，即使换 Pod，也不自动转为 replay。已有同一绑定续做入口才由原执行路径继续；没有续做入口时保留现场，不让 controller 越权，也不承诺外围 API 可以透明续做。`SandboxClaim` 已 `Completed` 时仍不重新进入申领，TTL 清理 Claim 不回收 Sandbox。

## 3. 封存绑定请求，围栏当前 Pod

### 3.1 封存请求

绑定成功是从候选竞争进入固定目标的边界。热池用现有带 `resourceVersion` 的锁定写，冷建/clone 用现有创建写；该写同时落下归属与可恢复的启动请求。逻辑上的 **sealed bound request** 至少包括 Sandbox UID（新建时由创建结果取得）、绑定归属、已校验的 `envVars` 和命令 argv（保留缺省与指定语义）、既有 runtime 初始化及其他可重放依赖的配置引用。即使无用户 env/command 或 `SkipInit`，Deferred 也必须有可辨识的空请求，仍须放行 wrapper。

以现有 `AnnotationInitRuntimeRequest` 和关联的绑定元数据为基础；沿用既有 CSI 配置记录及凭据管理，不为此把临时流量 token 或完整 API 请求另行持久化。封存是语义约束，不是再引入一个公开字段：同一绑定内读取冻结输入，不从重试 payload、变化后的 Claim/模板或缓存旧对象重新拼出请求。发布账字段可以推进，不得顺带改写 payload；遇到缺失、无法解码或绑定/封存内容冲突应显式失败。保留既有 env/argv 校验、大小上限及参数边界；日志、事件和指标不输出 env 值、命令正文、token 或探针输出。

### 3.2 候选筛选与执行前置条件

池筛选保留现有可用库存、推测申领、滚动版本优先级和无库存冷建策略，但 Deferred 的候选还要和**自身物化出来的启动契约**相容。过滤已绑定、删除中、生命周期不可交付、模板或 claim-time resize/镜像变更不兼容的对象。对已经有 Pod 的热候选还应识别旧 wrapper、缺少必需埋点或不可达的目标；已知不兼容的候选在锁定前跳过，不能把本来配置了应用探针的旧库存降级为无探针。滚动中先选目标 revision；旧 revision 只有在启动模式、实际 Pod、所选探针能力和请求均兼容时才可继续走现有回退。预选/冷建没有可检查的 Pod 时，到执行前必须补齐同样的验证。

执行方在等待、发布前及收据/状态落账时校验同一逻辑目标，而非仅看 Pod 名或 Sandbox 为 `Running`：

| 检查 | 允许继续的证据 |
| --- | --- |
| Sandbox 绑定和新鲜度 | UID、封存请求和归属匹配；对象可交付，未删除、未暂停或过期；满足现有写入 expectations，且 `status.observedGeneration` 已追到当前 `metadata.generation`。旧缓存不能覆盖已锁定的新快照。 |
| 当前 Pod 的身份与可达性 | Pod 的 controller owner 类型、名字、UID 指向当前 Sandbox，同 namespace 且 UID 非空；Pod 为当前 Pod、非删除中、IP/现有 runtime transport 可用。沿用该路径所需的 Pod/runtime 前置就绪；这不是应用就绪。使用当前 Pod 的端点而不是 resume 前状态里的 IP。 |
| revision 和原地变更 | Pod 模板 hash/revision 与该 Sandbox 当前应交付的 revision 一致（不同于池排序的 `SandboxSet.status.updateRevision`）；claim-time 镜像/resize 的 in-place update 已实际完成。正在更新则等待；失败、不支持、或目标被替换时停止原尝试，不向旧 Pod 发布、不把旧结果记入新 Pod。 |

判断使用 informer、expectations 及带旧版本前置条件的 Patch，不以额外 live `List` 回避缓存一致性。发生 Pod 替换、revision/封存请求变化或者读写冲突后必须重验。Kubernetes 对象更新与 runtime 文件写入不是同一个事务；前后检查和当前 runtime 目标确认是必需的，单凭同名、IP 或 `.env_ready` 的内容不能解决目标串用。任何无法证明目标身份的结果按未确认证据处理。

**不支持 Deferred 的同 Pod recycle。** 同一个 Sandbox UID、Pod UID 和文件目录不能区分回收前后的两次用户交付；清文件也无法撤销已 exec 的进程。需要新交付就使用新 Sandbox，而不是清除标记重新出租原 Pod。保留独立 Sandbox controller 对其他模式的原有 recycle；sandbox-manager 部署本就没有 recycle 语义，不加兼容分支。

## 4. 原子放行与发布恢复

沿用 `/mnt/envd/claim/.env_ready`，内容仍为**稳定 Sandbox UID**。同 Sandbox 的 snapshot resume 可以保留进程和文件，不能仅因为 Pod UID 变了就把合法标记当作别人的；checkpoint clone 获得新 Sandbox UID，绝不能接受源 Sandbox 的标记。**当前 Pod UID 围栏**用于发布账、runtime 目标核验和后面的健康收据，不把它塞进 `.env_ready`，也不能用 wrapper 旧兼容变量的值冒充真实 Pod UID。

沿用现有同卷 staging 和单发布者提交：准备私有 staging，在其中写完整的 `env.sh`、可选 `cmd.sh` 和信号；提交时校验文件、权限和绑定，在锁内置换完整载荷、移除不应存在的旧脚本，最后原子 rename `.env_ready`。匹配信号已经存在时不改写已发布数据。**原子性是 wrapper 可见的放行边界，不是文件系统与 API Server 的分布式事务，也不是进程恰好启动一次的保证。** 提交之前进程不得读取半成品作为启动输入；提交之后不可试图撤回标记来回滚应用。

用现有 `StartupDelivered`/`StartupPodUID` 表示确认过的发布账：仅在同一 Sandbox、封存请求和当前 Pod 围栏仍匹配时做 CAS。旧 Pod 的账可以证明首次曾发布，不能证明本 Pod 已发布。两类确认分别处理：发布 RPC 终态或目标上的匹配标记确认了**发布**；独立的 post-publication receipt 才确认**应用验收**。健康失败不得擦除发布账；反之，有发布账也不能跳过本次应该执行的应用验收。

| 状态 | 可用证据与恢复动作 |
| --- | --- |
| **确认未发布** | 尚未 dispatch commit，或有可靠终态和目标证据确认没有进行中的提交、没有匹配信号。仅 owner 可按现有策略在同一绑定内重试，或经原有清理/保留策略结束；只有确定安全、原策略允许才可重新选取。 |
| **确认已发布** | 对该目标的 commit 明确完成，或在可信当前 Pod 读到同 Sandbox UID 的最终标记并通过围栏。RPC 丢响应、staging 清理失败、API 补账冲突不改变发布事实；重新核验后只补账，不再发布。在 snapshot 恢复上允许识别同一 Sandbox 已带入的最终标记，不能用源 Sandbox 的标记通过 clone。 |
| **发布结果未知** | commit 已发出但无可靠终态、验证读失败、可能仍在 commit、目标换代或来源不明。一次“没读到标记”不证明否定。保留绑定和现场，不删 Sandbox、不退回库存、不重新选取。只有同一目标已持久化 `Prepared`、且读回成功但未匹配时，owner 才可由既有锁保护的原子协议重新尝试发布；其他情况只核验，不盲目清理在途 staging。 |

实现使用现有 init annotation 内的 `startupAttempt` 作为最小、非公开的准备账，不复制凭据，也没有新增 CRD 状态：

| 记录 | 含义和接手策略 |
| --- | --- |
| `startupAttempt: {}` | 新绑定，尚无执行方写入准备意图。可以通过 CAS 进入准备；不需要对未初始化 envd 发起读回。 |
| 已记录 `PodUID + revision`，未标 `prepared` | 可能已执行 `/init`、签发或传播 token、挂载；无匹配发布标记时保留绑定，不自动重跑整段准备。这里换取的是安全性，不是更强的自动恢复。 |
| 同一目标已标 `prepared` | 发布前步骤已确认完成。不再重跑初始化；如读到匹配信号，只补账；如读回明确未匹配，可用现有同卷锁、同目标的原子发布协议重试**发布本身**，不把缺失视为可删除的证据。读失败或目标变化则保留。 |
| 已发布 | 清除准备账；`StartupDelivered`、`StartupPodUID` 和独立的 `StartupHealthPending` 记录后续动作。 |
| 旧绑定无 `startupAttempt` 且没有完成账 | 先查信号。读不到时，仅允许不涉及 `/init`、token 或 CSI 的纯发布路径继续，不能从“没有字段”推断有副作用的准备从未运行。 |

## 5. 应用验收：选项 2

| 观察量 | 它能证明什么 | 它不能证明什么 |
| --- | --- | --- |
| `Pod Ready` / 预热可用 | kubelet 当时满足 readiness 条件；Deferred wrapper 放行前可短路返回成功，envd readiness 也可以只表明运维通道可用 | 主进程已被放行，或已执行过发布后的应用探针 |
| `Sandbox Ready` / `RuntimeInitialized` | 现有 controller 根据 Pod 和初始化围栏投影出的状态；已绑定 Deferred 必须有当前 Pod 的发布账才能解除发布围栏 | 属于本次交付的应用探针结果，不能作为 challenge 的替代物 |
| `start-triggered`（已触发启动） | 启动数据已发布，wrapper 获得放行。主进程可以读取数据并尝试 exec，也可能刚启动就退出 | 应用已实际 exec、仍存活或已接受流量；不承诺健康 |
| 应用探针验收通过 | 当前 Pod 的主容器在发布后运行了选定的真实命令，并返回本次验收的匹配收据 | 全局或持续健康；不升级成新的路由/流量 SLA |

这里的 `launched` 若出现在交付讨论里，只指**门禁已解除、启动已触发**，不是进程存活证明。对于有合格应用探针的请求，交付 owner 必须等本次探针通过才报告交付验收成功；不能把 `Sandbox Ready`、发布账成功或 kubelet `Started` 当成这份验收证据。无合格探针则只承诺 `start-triggered`，不合成健康成功。

### 5.1 确定验收探针

1. 首选**主容器上符合现有 wrapper 范围的应用 `readinessProbe.exec`**，使用模板中的原始 argv。
2. 没有合格的应用 readiness 时，回退到**主容器上的应用 `startupProbe.exec`**。预热门禁前原 startup probe 可能已经被短路并停止运行；不能等待 kubelet 重跑它。生成 request-driven 的 synthetic exec readiness hook，在收到挑战时用原 startup probe 命令做验收，不把它解释为长期 readiness 定义。
3. 两者都没有时，只交付启动触发。非 exec 健康探针、runtime/envd 端口探针、liveness 以及其他容器的探针，一律不是应用验收来源；保持现有允许的非应用探针行为。
4. 若已选定的应用 exec 探针缺少埋点、命令无法执行，或不能在主容器以等价语义执行，**显式失败**。不要把旧 Pod 的缺少埋点解释为无探针，也不要在已选 readiness 失败时改试 startup、envd 或 liveness。命令执行并返回不健康可以在本次 deadline 内继续采样，未通过就失败。

现有模板可能保留面向 runtime 端口的原生 readiness，而 startup exec 仍符合 fallback 条件。Pod 只有一个 readiness 槽位；本轮保留原生 readiness，不覆盖其契约；这类组合明确报“配置了应用探针但未接入发布后验收”，不会静默降级。可将应用 exec readiness 配置为正式的验收探针，避免两个检查争用同一个 readiness 槽位。

### 5.2 实现：kubelet 执行，控制面核对回执

- **Pod 生成时接线。** Deferred Pod 在物化时选定探针：已有应用 exec readiness 则给它接上 wrapper 的收据逻辑；startup fallback 则生成 request-driven synthetic exec readiness。原 `startupProbe` 仍按现有预热语义接线。主容器用独立的 Downward API `metadata.uid` 值提供**真实 Pod UID**，与 `.env_ready` 使用的 Sandbox UID 分开。需要确保 Pod 轮换/snapshot 恢复时取到新的 UID，不依赖旧进程环境。使用 kubelet 已有 exec 机制，不引入 `pods/exec` RBAC、新的 exec 协议或由 envd 执行业务探针。
- **确认发布之后发新挑战。** owner 通过当前 Pod 的现有 runtime 文件通道（保留现有 TLS/鉴权选择），在已有共享 envd 卷写小型 challenge，绑定当前 Pod UID 和新 nonce，并核验封存请求对应的目标。每次新验收使用新 nonce；同一次轮询不换 nonce。不能由预热 Pod Ready、旧 probe 成功或只读补账方制造 challenge。
- **在主容器内执行并回执。** wrapper 先核验当前发布标记、challenge 及本 Pod UID，再加载同一份 claim env，按当前 wrapper 约定保留原 argv 与执行上下文，运行真实命令。只有成功才原子写入与该 challenge 对应的 receipt，至少含目标 Pod UID 和 nonce；预热短路、缺少 challenge、失败、超时、探针被停止，以及不匹配的文件一律不得产生成功回执。普通 exec readiness 的原有探针结果仍应保留；synthetic hook 仅为请求驱动的验收，不在未请求时重复执行 startup 命令。
- **在现有 deadline 内读证据。** 控制面复用原 transport 轮询收据；只接受发布后发起、目标 Pod 及 nonce 均匹配、目标围栏未变化的完整收据；旧 probe 回执、恢复卷带来的旧文件、不同 nonce 的重叠尝试，以及晚到或来自旧 Pod 的成功都不能用来完成本次验收。不能把“文件能读”“kubelet 旧 Ready”或“envd 活着”当成成功。

实现使用共享卷内 `.health_request`、`.health_receipt`，两者内容形如 `<PodUID>:<nonce>`；通过同目录临时文件和 rename 提交回执。控制面观察到主容器 ID 更换时更新挑战，写回时再次核验容器 ID、Sandbox generation、Pod UID 和 revision。回执用于区分交付尝试和防止接受陈旧结果，并非针对同一工作负载的密码学证明。普通 readiness 继续由 kubelet 管理；startup-only 的合成检查仅为验收挑战服务，匹配回执出现后不再重复该挑战。

## 6. Deadline、失败和调用结果

首次交付服从现有 claim/clone 请求的有效 deadline；生命周期 replay 服从现有生命周期控制的预算。首次交付在原有 `WaitReadyTimeout` 的剩余预算内等待健康，并受请求 context 限制；恢复由原 claim 的超时策略与本轮等待预算共同约束，不放宽既有 `/init`、token、CSI 或发布调用的超时策略。控制面的单次文件调用和 poll 间隔按剩余时间裁剪；kubelet 的探针调度和超时仍由 Pod 配置约束，不能延长控制面的等待预算。保留原有取消语义。deadline 到期后不接受迟到收据完成原请求，不起新 mutating attempt。若另有既存的、带独立小预算的补账 reconcile，可继续**只读核验和补账**，不能继续后台验收或代为交付。

| 错误发生在哪一侧 | 本次调用与后续处理 |
| --- | --- |
| 绑定前或确认未发布 | 沿用既有冲突、取消、候选重试及清理/保留策略。错误应区分无兼容库存、目标未追上、原地更新失败和已配置的探针不可执行；不无限轮询。 |
| 发布未知 | 结束当前等待或在预算内核验；报告发布未确认，保留 Sandbox 绑定、归属与既有资源计量，不触发替换或 admission 释放。 |
| 已发布，补账失败 | 返回或重试补账错误，不撤回启动；已确认的发布事实决定保留策略，即使健康还没来得及执行。 |
| 已发布，探针不通过／不可执行／等不到匹配回执／请求取消 | **本次健康验收失败，Sandbox 仍然 bound**。不删除或重选，不重放首次交付，不撤销现存挂载或凭据，不因调用失败释放该绑定的 quota/admission。后续显式删除、到期或生命周期动作仍走原有规则。 |

对 `SandboxClaim`，批次进度、`Completed` 与被绑定对象的保留要分开核算，避免失败分支把同一份配额或 claim 额度当成空缺，再补另一个已发布实例。对 Manager/Infra，错误不得带可换实例重试标记；沿用现有 API 错误映射，原因可区分发布未知、已发布但验收失败等阶段，但不承诺新增响应字段或让所有客户端都拿到一个成功对象。需在测试中核对上层错误路径不会在 Infra 选择保留后另行清理。

## 7. 关键时序

### 7.1 首次交付：热池 claim、冷建和 clone 共用边界

```mermaid
sequenceDiagram
    participant Q as Claim 或 Clone 执行方
    participant A as API Server 和缓存
    participant C as Sandbox controller
    participant V as 当前 Pod 的 envd 文件通道
    participant W as 主容器 wrapper 和 kubelet exec

    Q->>A: 筛选并锁定候选，或创建新的 Sandbox<br/>同时封存绑定请求
    C->>A: 确保当前 Pod，推进必要的 in-place update
    W->>W: 等待发布信号，预热探针可短路
    Q->>A: 等待当前 Pod 与目标 revision，核验 owner 和 generation
    Q->>V: 按既有顺序初始化、处理凭据和挂载<br/>仅执行本路径所需步骤
    Q->>V: staging 完整脚本，最后原子发布 .env_ready
    V-->>W: 同一 Sandbox UID 的标记放行启动
    V-->>Q: 发布确认，或在原目标围栏内读回确认
    Q->>A: CAS 记账 StartupDelivered 和当前 Pod UID
    opt Sandbox controller 先看到可信发布证据
        C->>V: 只读核验当前目标的最终标记
        C->>A: 仅补同一 Pod 的发布账
    end
    alt 没有合格应用 exec 探针
        Q-->>Q: 结束为 start-triggered，不声明应用健康
    else 有合格应用 exec 探针
        Q->>V: 发布后写入当前 Pod UID 和新 nonce 的 challenge
        W->>V: 仅当真实探针成功时写匹配 receipt
        Q->>V: 在同一 deadline 内读回并核验 receipt
        alt 目标与回执均匹配
            Q-->>Q: 本次应用验收通过
        else 验收失败或超时
            Q-->>Q: 返回失败，保留已绑定的 Sandbox
        end
    end
```

### 7.2 丢响应或补账冲突：非 owner 不接管首次交付

```mermaid
sequenceDiagram
    participant O as 首次交付 owner
    participant V as 当前 Pod 文件通道
    participant C as Sandbox controller（非 owner）
    participant A as API Server

    O->>V: dispatch 发布提交
    Note over O,V: 此时提交可能尚未执行，也可能已完成且响应丢失
    O->>V: 在原目标围栏下核验最终标记
    C->>V: 可只读查询同一目标的最终标记
    alt 确认当前目标已发布
        O->>A: CAS 记录发布账
        opt 原写入冲突或 owner 已退出
            C->>A: 重验绑定与 Pod UID，仅补发布账
        end
        Note over O,C: 发布补账不等于健康验收，不新发健康挑战
    else 有可靠终态确认未发布
        O->>O: 由 owner 按原策略决定安全重试或结束
    else 原目标匹配且 Prepared，读回没有匹配信号
        O->>V: 仅由 owner 重试同一原子发布，不重做准备
    else 无法确认或丢失原目标
        O->>O: 保留绑定和现场，报告发布未知
        C->>C: 只读观察，不接手、不重发 commit、不清理
    end
```

### 7.3 已交付 Sandbox 的 resume／重建／upgrade

```mermaid
sequenceDiagram
    participant C as Sandbox controller（replay owner）
    participant A as API Server 和缓存
    participant V as 当前 Pod 的 envd 文件通道
    participant W as 主容器 wrapper 和 kubelet exec

    C->>A: 确认同一 Sandbox 首次已发布，等待生命周期目标 Pod
    C->>V: 按当前 Pod UID 围栏核验原有发布标记
    alt 恢复现场保留了可信的同 Sandbox UID 标记
        C->>A: 补当前 Pod 的发布账，不重放发布
    else 确认新目标尚未发布
        C->>V: 用同一封存请求恢复 runtime、凭据和挂载等必要前置
        C->>V: staging 并原子发布，确认后写发布账
        V-->>W: wrapper 获得放行
        C->>A: CAS 记当前 Pod UID
    else 发布状态不明
        C->>C: 保留绑定和现场，不越过未知提交
    end
    Note over C,W: 已交付 Sandbox 的 replay 沿用现有 Ready / hooks，不发首次交付健康挑战
```

生命周期图不改变 resume 的 hook/API 时序。无新 Pod 的原地恢复继续走原路径；首次交付者如果仍需健康验收，则对当前 Pod 发新挑战，不能使用 snapshot 带来的旧回执。

## 8. 发布和回滚计划

1. **先验证配套版本。** 先在单独的 Deferred 测试池验证带新 wrapper 的 runtime 镜像、物化 Pod 的控制器和发挑战的 control plane 端协作。覆盖独立 `SandboxClaim`、Manager 热池/冷建/clone、Sandbox controller replay，以及原有 TLS 与非 TLS 配置。不要求集群新增 `pods/exec` 权限。机器或测试集群跑通不等于所有后端都通过。
2. **按库存和绑定拆开灰度。** 对未申领库存，升级后的控制面不能把历史 Pod 的旧 Ready 当作验收；对配置应用 exec 探针但缺少新接线的库存，隔离或按原滚动策略替换，需要时使用兼容的新库存/冷建。对已绑定的 Pod，不批量重启、不清发布标记、不要求重新 claim；保留现有会话和发布账。生命周期产生新目标 Pod 时再按适配后的规则接线。旧 snapshot 如何获得新 wrapper/真实 Pod UID 要单测和现场测，不能补齐时显式失败，不能改成成功。
3. **观察再扩大。** 按阶段观察目标等待、发布耗时、发布未知、补账冲突、应用探针不可执行／失败／超时；检查是否有异常增删、重复绑定或 quota 漂移。按 owner/阶段/稳定错误类聚合，不把 UID、nonce 或用户 payload 做指标标签。混合版本未能安全分流时不对相应的 Deferred 池开放新交付。
4. **回滚以保全现有绑定为先。** 先停止向不兼容路径接新 Deferred 交付，让在途操作完成或保守落在未知状态；保留已绑定对象、封存请求和文件。回滚必须确认旧消费者能安全处理已写记录和已生成 Pod，尤其不能把未知当未发布，或退回以旧 `Ready` 冒充健康成功。若不能安全混跑，限制该池的交付并在确认现场后再恢复，不自动删旧实例或迁移其会话。`Immediate` 池不参加该灰度。

## 9. PR #1251 失败注入与回归矩阵

矩阵按**用户看到的交付结果**和**必须精确控制的失败窗口**组织。不是版本 × 场景的笛卡尔积：社区 Kubernetes 1.32、1.35、1.37 通用工作流跑同一套稳定场景；需要支持 checkpoint/snapshot 或 sandbox-manager 的场景，放到对应拓扑验证，不用 Stop 或独立 Claim 冒充。

- **E2E**：真实集群、controller、runtime 和 kubelet；用 Claim API 触发并观察交付。**注入 E2E**：保留真实 Pod/runtime 或 controller，在指定边界注入故障；逐列写清哪些部分是替身。
- **定向测试**：fake client、受控 HTTP/进程、脚本测试。精准覆盖 informer、错误码和调用次数；不把它们标成集群 E2E。标有 **缺口** 的场景不计入覆盖。
- **通过标准**：成功看 Claim 是否真正交付、Sandbox/Pod UID 和 revision、应用首次启动/探针标记；失败看是否在正确阶段终止、是否仍占原槽，以及是否误删/多领/重复执行。`Completed` 可能表示超时，Pod `Ready` 可能仅表示预热门禁已通过，两者都不能单独作为成功依据。
- 下表“已有/新增”描述测试代码，不是运行结果。R05、R06、H04 三个竞态先以定向测试在原实现上稳定复现，再随修复转绿；对应注入 E2E 与修复一起进入必跑项。

### 9.1 启动契约、兼容性与原评审问题

集群场景名在 [Deferred E2E](../../test/e2e/sandboxclaim_deferred_startup_test.go) 搜索；表中可使用稳定的子串定位。独立 Claim 的共通用例见 [SandboxClaim E2E](../../test/e2e/sandboxclaim_test.go)。

| ID | PR 改动与触发条件 | 必验结果 | 已有证据与缺口 |
| --- | --- | --- | --- |
| D01 | `Immediate` 对照；Deferred warm、空池冷建、预选 warm | Immediate 保持原命令、申领前启动，不再加启动侧读；Deferred 申领前不启动，warm 复用 Pod，cold 只创建所需实例 | E2E：`starts an Immediate template before claim`、`claim-time startup`、`cold-creates a Deferred sandbox`；预选及 Immediate 读路径由 E2B/engine 定向测试验，不算本套集群覆盖 |
| D02 | inline/templateRef、两个池共用一个模板、连续申领；空 env/argv、仅 Args、命令覆盖、`SkipInitRuntime` | 各池和实例的 `.env_ready`、env/argv 隔离；空输入也放行；多行、引号、空参数不变形；跳过 `/init` 不跳过发布，SDK 环境与主进程环境隔离 | E2E：`claim-time startup` 表、`preserves quoted multiline and empty argv`、`keeps launcher environment isolated`、`isolates startup files between consecutive claims`、`keeps two templateRef pools` |
| D03 | webhook 校验、runtime 提供缺省 `/mnt/envd`；templateRef 查不到/查询错误 | 不接受非 root、只读、非 per-Pod `emptyDir`、嵌套遮蔽或缺 runtime；省略 mount 时由 runtime 正确物化；非法输入和查找失败区分（422/503），只有 cache miss 才走兜底查询 | E2E：`rejects invalid claims`、`rejects invalid Deferred pool configuration`、`rejects an explicitly non-root Deferred pool`；注入 mount 和错误分类看 `TestGenerateDeferredPod`、`TestDeferredTemplateRefAdmission`。**缺口**：真实 admission webhook 的 503 注入 |
| D04 | `ywExcellent`：恢复未完成交付不额外占槽；两次 ownership 读取之间 A 的 Ready 翻转，或真的少一个 B | 单副本始终只有 A；双副本只有在确实缺槽时才领 B，即使 A 的 Claim 状态尚未记账；同时核对 owner、UID 集合和补领数 | `TestEnsureClaimResumesInterruptedStartup` 覆盖 Ready 写入延迟；E2E `claims three distinct warm replicas` 是正常批次，健康超时用例覆盖已绑定未交付的不补领。**缺口**：单独注入 A 在两次读取之间 `Ready → NotReady`，加反向翻转和两副本真实缺槽对照；不能把正常批次当作该竞态已测 |
| D05 | `ywExcellent`：claim-time 原地更新，旧 Pod 仍 Ready 但镜像/resize 尚未生效 | 等当前 generation、revision 和真实容器更新完成再发布；同 Pod UID；业务首次启动只能来自目标镜像；失败或不支持不能放行 | 新增 E2E：`launches the application only after a claim-time in-place image update`；`TestDeferredStartupStartsInplaceUpdateBeforeDelivery`、`TestWaitForSandboxReadyDeferredStartup` 精确检查旧 imageID/标签和更新中状态。**缺口**：Deferred 联合 resize 失败的真实集群路径 |
| D06 | `ywExcellent`：Deferred 不允许旧 Pod 回池；绑定后先 Running 后交付 | 不擦除旧请求后将现有 Pod 给下一租户；首个 Running 不能代替交付门禁；Immediate 对照不变 | `TestDeferredSandboxCannotReturnPreviousDeliveryToPool`、`TestEnsureSandboxRunningDeferredFirstReady`；E2E `passes exec readiness and liveness before claim` 和健康等待覆盖阶段顺序。**缺口**：真实 recycle 请求的 Deferred/Immediate 对照 |
| D07 | `ywExcellent`：冷建/clone 后首次 informer miss；对象删除或同名替换 | 首次 miss 等到原 UID，不能误重创；真的删除、UID/owner 不匹配或终止中的 Pod 不参与原交付 | `TestCloneDeferredStartupDelivery` 的 `successful create survives the first informer miss`，`TestWaitForSandboxReadyDeferredStartup`、`TestRecordStartupDelivered`。E2E 冷建是无故障对照；Stop 替换 E2E 覆盖新旧 Pod，不模拟 informer miss |
| D08 | `ywExcellent`：旧 generation 的失败、暂态 `Unschedulable`、当前 generation 的明确终止 | 旧状态不短路；暂态恢复后成功、持续不可调度按 deadline 超时；真实终止失败快速返回；三者不误发布 | `TestWaitForSandboxReadyDeferredStartup`、`TestSandboxReadyFailureMessage`。**缺口**：真实 scheduler 路径，可用专用节点标签先无匹配、观测 `Unschedulable` 再开放；另有始终不开放的超时对照，不复用健康超时用例 |
| D09 | `ywExcellent`：池已改配置，但原 binding 仍需恢复；Immediate/Deferred 混合库存 | 恢复按已绑定 Sandbox 的封存请求，不按新池重新校验；带命令不领不兼容库存，可按策略冷建；无命令仍兼容合格库存 | `TestEnsureClaimResumesInterruptedStartup` 的 pool probe 改动子例、`TestPickAnAvailableSandbox_CandidateCompatibilityUsesCandidateSpec`；**缺口**：真实池滚动变更形成混合库存，再做带/不带命令及池配置变化后的恢复 |
| D10 | 交付前置顺序、失败分支、TTL 和上层计费 | `/init` → token/CSI 等前置 → 应用放行；已发布/未知不删除、不释放 admission、不换实例；确认未发布才走既有清理；完成 Claim 的 TTL 不删除已交付 Sandbox | E2E：`deletes a known failed warm Pod`、`preserves a never-timeout claimed sandbox`、Claim TTL 用例；`TestClaimStartupReleaseOrdering`、`TestCloneDeferredStartupDelivery`、`TestClearFailedSandboxDeletionOutcome` 验证调用顺序、保留和释放；本套独立 Claim E2E 不验证 manager quota、token、CSI 或 mTLS 次数 |

### 9.2 发布恢复、生命周期与新增竞态

| ID | 故障时间点与注入方式 | 必验结果 | 已有证据与缺口 |
| --- | --- | --- | --- |
| R01 | staging 写失败/脚本缺失、commit 锁被持有；杀死或保留锁持有者 | 不消费半成品；活的 publisher 不被清理；明确失败可仅重试发布；能读回匹配 marker 时只补账 | E2E：`recovers startup publication after killing a lock holder`、`retries only publication after one known exit 42`、`ignores a stale readiness file`；`TestInjectStartupData`、`TestStartupPublicationLock`、`TestStartupCommitRechecksPublishedGeneration` 验调用和原子边界 |
| R02 | commit 结果未知；read-back 缺失/被拒绝；marker 已落盘但 PATCH 丢失、冲突或被拒绝 | 只有匹配 Sandbox UID 的 marker 能证明已发布；已发布只补账，不重跑 `/init`/token/CSI；未知保留实例，不能转成可删除的失败 | E2E：锁忙保留、`recovers an initial completion record before Stop resume`（重建补账输入）；实际断流/Forbidden/CAS 由 `TestClaimStartupReleaseOrdering`、`TestInitializeDeferredStartup`、`TestRecordStartupDelivered` 精确注入 |
| R03 | 重启恢复持久 `StartupAttempt` 的不同阶段 | 尚未准备可正常走流程；开始准备但无法核实保留；Prepared 只能在匹配目标上继续发布；已经确认发布只做补账/等待健康 | `TestResumeDeferredClaim`、`TestEnsureClaimResumesInterruptedStartup`；**缺口**：可控 checkpoint 的真实 controller 重启并对子阶段逐一对账，不能用随机 kill 碰窗口 |
| R04 | Stop/Resume 与 Recreate 更换 Pod；Snapshot 恢复合法 marker；clone 从源快照拿到旧 marker | 保持封存 env/argv；新 Pod 得到独立记账，旧 Pod 回执不覆盖；同 Sandbox 的 Snapshot marker 可用于补账；clone 不接受源 Sandbox UID 的 marker | E2E：`replays claim env and command after Stop pause and resume`、`... after a Recreate upgrade`、`fences delayed startup completion across Stop resume`；Snapshot/clone 定向见 `TestInitializeDeferredStartup`、`TestDeferredCheckpointClaimCanPublishBeforeSandboxReady`、`TestCloneDeferredStartupDelivery`。**缺口**：真实 Snapshot backend 上的 resume 和 clone |
| **R05** | **晚回执 × 同 Pod 新 revision**：真实 K8s 将 `r1 → r2`，保留同一 Pod UID；再直接调用生产 `RecordStartupDelivered` 模拟旧 writer | 拒绝旧 writer，不设置 `StartupDelivered` 或清除旧 attempt；同时证明新 revision/镜像已生效。**修复**：记账前同时核对 Sandbox generation、`UpdateRevision` 与 Pod 的 template hash，不再只看 Pod UID | **新增注入 E2E**：`rejects delayed startup publication for an older revision on the same Pod`；定向红测 `TestRecordStartupDeliveredRejectsLateRevision`。与 D05 互补：测的是回执记账，不是模拟实际旧运行时的整条提交 RPC |
| **R06** | **replay commit 未确认 × 状态丢失**：Stop 后 readiness gate 暂扣新 Pod；`flock` 返回 75 并记次数；观察 `StartupPublicationUncertain` 后恢复旧状态，并把 CSI/token 配置改成一旦重放就会失败 | 新 Pod 保留；状态在时只读回不重放。**修复**：Sandbox 控制器的 replay 也写入持久 `StartupAttempt`——`/init`、token、CSI 之前记 `Prepared=false`，之后记 `Prepared=true`；状态丢失后，未完成的 attempt 视为无法核实并保留，已完成的 attempt 只重试幂等的发布（commit 可再来一次），不重跑 `/init`、token、CSI | **新增注入 E2E**：`does not replay an uncertain resume publication after losing the controller status`，用 status PATCH 模拟状态丢失，不停 controller。定向红测 `TestInitializeDeferredStartup/replay does not repeat init when publication and status responses are lost` 实测第二次 `/init`、staging 和 commit；该 fixture 未实测 token 或 CSI 被重复调用 |

### 9.3 Application Health（`zmberg`）

| ID | 路径与故障 | 必验结果 | 已有证据与缺口 |
| --- | --- | --- | --- |
| H01 | readiness 优先，startup-only fallback，无合格 probe（liveness-only、runtime TCP 或无 probe） | 有合格应用 probe：release 后必须得到本次成功回执才计入 Claim；无合格 probe：只等 release；liveness 可触发自愈，不作为交付证据 | E2E：`waits for a real application probe`（warm/readiness、cold/startup-only）、`passes exec readiness and liveness before claim`、无 probe 的 `claim-time startup`；`TestWrapMainContainerWithRunWithEnvs`、`TestWaitForDeferredStartupHealth` 精确校验接线和选择；不声明四种 warm/cold × readiness/startup 组合全跑 |
| H02 | 配置了应用 probe 但无法接线；应用 probe 未通过或超时 | 接线错误明确返回，不能静默退成只发布；有真实发布 marker 后超时，Claim `TimedOut=True` 且不计成功；保留原 owner/UID/发布账，不换实例或重放前置 | 新增 E2E：`retains the original binding and publication after the application health deadline`（默认不保留失败实例策略下，真实 kubelet probe 始终不通过，只启动一次，原绑定仍保留）；接线和 SDK/manager/clone 清理与调用次数由定向测试验，不将此 E2E 算作 manager 端到端演练 |
| H03 | 旧 nonce、不同 Pod、Snapshot 带旧 receipt，或命令非零/短路/超时 | 预热 Ready 和旧 receipt 都不算健康；只认当前 challenge；未得到匹配成功不能过门禁 | `TestDeferredApplicationProbeReceipt`、`TestWaitForDeferredStartupHealth`；E2E 成功用例在明确开放 probe 前断言未交付。**缺口**：Snapshot 后陈旧 receipt 的真实 backend 路径 |
| **H04** | **旧健康回执 × 同 Pod 容器重启 × informer 滞后**：代理截住真实 kubelet 的新 receipt；触发 liveness 重启，确认同 UID、不同 `ContainerID`、应用第二次 boot，再给旧视图的 waiter 返回 receipt | 旧容器的成功不得清除 `StartupHealthPending`；没有新容器的匹配证明，不能交付。**修复**：接受回执、清除健康门禁之前，绕过 informer 直读 API server 确认当前运行容器的 `ContainerID` 仍是产生该回执的那个；不一致则等下一轮用新 challenge 重新确认 | **新增注入 E2E**：`rejects a health receipt from before an in-place container restart`，Pod reader 刻意返回旧快照；定向红测 `TestWaitForStartupHealthRejectsReceiptAfterContainerRestart`。与普通同 Pod restart/replay 用例不同，单纯重启不覆盖此窗口 |

### 9.4 执行与验收顺序

1. **先跑定向用例**：R05、R06、H04 曾在旧实现上因“错误接受旧回执”或“确实重复调用”失败，现随修复转绿，作为回归守卫。D04 的受控两次读取应作为 ownership 修复的必测项（重点包括真实缺槽允许补领）。冷建 API 已持久化但丢响应、informer 同时缺失的通用歧义，不由 D04 解决，单独跟踪。
2. **再跑集群注入与对照**：先聚焦三个 `deferred-startup-race`，确认每条的故障点确实发生；再跑 `Sandbox Deferred Startup` 全套，重点确认 D05/H02 正反例。使用社区分支的 `hack/run-agents-e2e-test.sh --focus 'Sandbox Deferred Startup'`；也可对编译完成的 E2E 测试二进制用 `-ginkgo.label-filter=deferred-startup-race` 做定向运行。
3. **最后跑通用 CI 与独立拓扑**：相同用例跑社区通用 K8s 矩阵；真实 checkpoint/clone、manager API/quota、scheduler 转圜、混合库存作为明确的后续缺口，不计入当前已覆盖集群场景。报告分开列编译/定向测试/目标集群结果。

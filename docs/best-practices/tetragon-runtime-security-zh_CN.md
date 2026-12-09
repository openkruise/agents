# 使用 Tetragon 增强沙箱内核级运行时安全

[English](tetragon-runtime-security.md)

AI 编码与工具调用类智能体会在沙箱内执行动态生成的命令、安装依赖、读写本地文件并发起网络连接。将 [OpenKruise Agents（OKA）](../../README.md) 与 [Cilium Tetragon](https://tetragon.io/docs/) 结合，能够把 OKA 的沙箱池化生命周期、网关流量治理与 Tetragon 基于 eBPF 的沙箱内核态可观测及同步阻断能力深度协同起来。

## OKA 与 Tetragon 的互补优势

在微虚机隔离的 OKA `SandboxSet` 沙箱池中集成 Tetragon，能够形成四项单一组件无法独立提供的架构互补优势：

1. **“网关出站 + 沙箱内核”双边界纵深防御：** OKA 的 [`TrafficPolicy` 与 `SecurityProfile`](../proposals/20260521-traffic-policy-and-security-profile.md) 在 `sandbox-gateway` 侧管控 L4/L7 出站访问与凭证代填（防止密钥落盘与非法外联）；而 Tetragon 覆盖网关无法触达的**沙箱内部内核行为**——包括异常子进程派生、本地或挂载卷敏感文件篡改与删除、提权/调试类系统调用，以及未遂的网络连接尝试。
2. **借助 `SandboxSet` 预热池消除 eBPF 冷启动延迟：** Tetragon 启动、解析内核 BTF 并编译挂载多条 eBPF `TracingPolicy` 通常需要数秒时间。依托 OKA `SandboxSet` 的预热池机制，配合原生 Sidecar 的 `startupProbe` 就绪门控，eBPF 探针在沙箱进入预热池（`Ready`/`Available`）**之前**即已全部挂载完毕；上层业务通过 `SandboxClaim` 认领沙箱时，可直接获得**亚秒级分配且已完成内核防护武装**的热沙箱。
3. **跨 `agent-runtime`（`envd`）的完整 Agent 调用链血缘：** OKA 控制器会自动向沙箱注入 `agent-runtime` 原生 sidecar（运行 `envd`），外部通过 `sandbox-manager` 或 Agent SDK 下发的代码与命令均由 `envd` 派生执行。将 `tetragon` 置于 `initContainers` 首位，可确保 eBPF `execve` 探针先于 `agent-runtime` 就绪，从而把 `envd → shell/解释器 → 子进程工具` 整条 Agent 执行因果链完整串联起来。
4. **按 `SandboxSet` 定制差异化安全水位并随沙箱干净回收：** 不同风险等级的 `SandboxSet`（例如“执行不可信代码的强管控池”与“内部自动化测试的纯审计池”）可分别挂载各自独立的 `ConfigMap` `TracingPolicy`，无需集群级 CRD 或 Operator 权限；当沙箱使用完毕被 OKA 销毁回收时，独立的微虚机内核及其加载的 eBPF 状态也随之彻底销毁。

## 选择合适的部署形态

由于 Tetragon 将 eBPF 程序加载到承载容器的 Linux 内核上，按底层内核隔离拓扑划分，**实际上只有两种 Tetragon 部署架构**：

| 底层内核拓扑 | 推荐的 Tetragon 部署架构 | 适用原因与安全边界 |
|---|---|---|
| **共享宿主机内核**（多个 Pod 共用工作节点的同一个宿主机 Linux 内核，如常规 `runc` 容器） | [上游节点级 `DaemonSet` + Operator](https://tetragon.io/docs/installation/kubernetes/) | 单个节点级 sensor 即可观测宿主机上所有容器并自动关联 Kubernetes 元数据。**不要**在共享内核节点上运行特权单 Pod Tetragon sidecar：其 eBPF 探针与 `Sigkill`/`Override` 作用于整个宿主机内核，会影响同节点的其他工作负载。 |
| **单 Pod 独占虚拟机内核**（每个沙箱 Pod 运行在独立微虚机中，拥有隔离的 guest Linux 内核） | **单沙箱独立 sidecar**（本指南） | 宿主机上的 `DaemonSet` 无法穿透观测微虚机内部的 guest 内核（在无节点的 Serverless 集群中甚至无法调度）。将 Tetragon 放进每个 VM 隔离的沙箱 Pod 内，可将 eBPF 探针与处置动作严格收敛在该沙箱自身的 guest 内核中。 |

在 Kubernetes 集群中，为沙箱 Pod 申请**单 Pod 独占虚拟机内核**通常有两种调度入口——**两者的区别仅在于 Kubernetes 调度声明方式，一旦微虚机启动，Pod 内部运行的 Tetragon Sidecar 架构、策略配置与运行时行为完全一致**：

- **标准工作节点集群（`RuntimeClass`）：** 集群具备可见的工作节点并安装了 VM 容器运行时（如 Kata Containers、Cloud Hypervisor 或 Firecracker），Pod 通过 `spec.runtimeClassName` 选择该运行时。部署前请向平台确认该 `RuntimeClass` 为每个 Pod 分配独立 VM，且允许 guest 内运行特权容器并加载 eBPF。
- **Serverless 虚拟节点集群（`virtual-kubelet`）：** Serverless 容器平台不暴露物理工作节点（通常也不暴露 `RuntimeClass` 对象），Pod 通过平台算力类型标签及 `nodeSelector`/`tolerations` 获取独立微虚机（详见文末[附录](#附录虚拟节点调度与外部日志采集示例)）。

> **注意：** 在 OKA `SandboxSet` 中，`spec.runtimes: [{name: agent-runtime}]` 用于注入 OKA 业务运行时组件（`envd`），**不决定**底层的容器或虚拟机运行时。Pod 标签、PID 命名空间或未经核实的 `RuntimeClass` 名称本身都不构成内核隔离边界。

## 单沙箱 Sidecar 架构设计

参考清单 [`sandboxset.yaml`](tetragon-runtime-security/sandboxset.yaml) 运行在单个 VM 隔离的沙箱 Pod 内，不依赖集群级 Tetragon Operator、CRD、RBAC 或任何 `hostPath` 挂载：

```text
┌─ Sandbox Pod（独占 1 台微虚机 / 1 个 Linux guest 内核）──────────────────────┐
│                                                                             │
│  initContainers（restartPolicy: Always —— Kubernetes 原生 Sidecar）          │
│  ├─ 1. tetragon（guest 内特权，--enable-k8s-api=false）                      │
│  │     • 在 guest 内自动挂载本地 bpffs（/sys/fs/bpf）、tracefs 与 cgroup2    │
│  │     • 从 ConfigMap 只读目录（/etc/tetragon/tetragon.tp.d）加载策略        │
│  │     • startupProbe 在所有策略均处于 enabled 后才放行后续容器启动           │
│  │     • 将轮转 JSON 审计事件写入 emptyDir（/var/log/tetragon）              │
│  └─ 2. agent-runtime（由 OKA SandboxSet 控制器自动注入）                     │
│                                                                             │
│  containers                                                                 │
│  ├─ agent          非特权业务容器                                            │
│  └─ export-stdout  将 /var/log/tetragon/tetragon.log 实时转发至 stdout       │
└─────────────────────────────────────────────────────────────────────────────┘
```

以下三项设计保证了方案在不同 Kubernetes 集群与 Serverless 微虚机环境间的通用性：

1. **零控制面依赖的独立 sensor（`--enable-k8s-api=false`）：** 审计与处置策略通过 `ConfigMap` 只读挂载，禁用 `automountServiceAccountToken`，并关闭 gRPC 管理端口（`--server-address=`），防止共享同一 Pod 网络的业务进程在运行时篡改策略。Tetragon 直接在沙箱虚拟机内挂载本地 `bpffs`，严禁通过 `hostPath` 挂载宿主机节点的 `/sys/fs/bpf`。
2. **原生 Sidecar 启动顺序门控（`initContainers` + `startupProbe`）：** 各容器保持独立的 PID 命名空间（不开启 `shareProcessNamespace: true`，避免业务容器内 `uid=0` 进程向 sensor 发送信号），因此 Tetragon 启动时扫描 `/proc` 只能看到自身容器。将 `tetragon` 声明为第一个原生 sidecar（Kubernetes `1.29+`）并配置指标 `startupProbe`，可确保所有 `TracingPolicy` 全部加载就绪后才启动 `agent-runtime` 和 `agent`，从第一条 `execve` 起完整建立业务进程血缘；一旦策略不兼容或加载失败，Pod 会保持 `Init:0/2` 阻断启动（fail-closed）。
3. **平台无关的 `stdout` 事件导出链路：** `export-stdout` 将 JSON 日志流实时输出到标准输出，任何标准 Kubernetes 日志采集器（Fluent Bit、Vector、OpenTelemetry Collector 或云厂商 stdout 采集器）均可直接接入。注意外部采集器附加的 Pod UID 与 namespace 标识的是**导出日志的沙箱 Pod**；事件体内的 `node_name` 与 base64 编码的 `exec_id` 记录沙箱主机名及进程血缘。

## 前置条件

- Kubernetes `1.29+`（支持原生 sidecar 容器 `initContainers[].restartPolicy: Always`），已安装 OKA `SandboxSet` 控制器并配置好 `agent-runtime`。
- 已核实为单 Pod 独占虚拟机的运行时（`RuntimeClass` 或虚拟节点算力类型），且 guest Linux 内核满足：
  - 提供 BTF 类型文件 `/sys/kernel/btf/vmlinux`
  - 允许 guest 内的 `privileged: true` sidecar 加载 eBPF 程序并挂载本地 `bpffs`、`tracefs`（或回退 `debugfs`）与 `cgroup2`
  - 示例 `syscall-audit` 策略基于 `x86_64` 系统调用符号（`__x64_sys_setuid`、`__x64_sys_ptrace`；迁移到 `arm64` 前需先适配符号名与参数 ABI）
- 业务镜像包含 `bash`（OKA `agent-runtime` 会向 `agent` 容器注入 `bash /mnt/envd/envd-run.sh` 的 `postStart` 钩子，不含 `bash` 的精简 Alpine 镜像会触发 `FailedPostStartHook`）。
- 本地已安装 `kubectl` 与 `jq`。

## 步骤一：以纯审计模式部署

在仓库根目录下准备独立测试命名空间，并创建只读审计策略 [`policies-audit.yaml`](tetragon-runtime-security/policies-audit.yaml)：

```bash
cd docs/best-practices/tetragon-runtime-security
NS=oka-tetragon-test
SET=oka-tetragon-audit
LABEL=app.kubernetes.io/name=tetragon
WORK=$(mktemp -d)
AUDIT=$WORK/audit.yaml

kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -n "$NS" -f policies-audit.yaml
```

根据集群的沙箱调度方式二选一。两种方式都会把最终生效的纯审计清单保存为 `$AUDIT`，便于后续声明式回滚。

**方式 A —— 标准 Kubernetes `RuntimeClass`：** 将模板中故意设为非法的占位符 `REPLACE_WITH_GUEST_RUNTIME` 替换为平台确认的 VM `RuntimeClass` 名称（保留占位符可防止误提交时回退到默认共享内核运行时）：

```bash
kubectl get runtimeclass -o custom-columns=NAME:.metadata.name,HANDLER:.handler
GUEST_RUNTIME_CLASS=your-verified-vm-runtimeclass
kubectl get runtimeclass "$GUEST_RUNTIME_CLASS" &&
  sed "s/REPLACE_WITH_GUEST_RUNTIME/$GUEST_RUNTIME_CLASS/" sandboxset.yaml > "$AUDIT" &&
  kubectl apply -n "$NS" -f "$AUDIT"
```

**方式 B —— 虚拟节点微虚机平台（`virtual-kubelet`）：** 移除 `runtimeClassName` 并合并平台的单 Pod 微虚机调度标签与容忍配置（此处以参考补丁 [`acs/placement.patch.yaml`](tetragon-runtime-security/acs/placement.patch.yaml) 为例）：

```bash
kubectl get nodes -l type=virtual-kubelet
kubectl patch --local -f sandboxset.yaml --type=merge --patch-file=acs/placement.patch.yaml -o yaml > "$AUDIT" &&
  kubectl apply -n "$NS" -f "$AUDIT"
```

## 步骤二：验证策略就绪与审计事件流

等待 `SandboxSet` 控制器拉起预热沙箱 Pod，并核对调度结果（`RuntimeClass` 核对 `CLASS` 列，虚拟节点核对 `NODE` 列）：

```bash
kubectl get pods -n "$NS" -l "$LABEL" -o custom-columns=NAME:.metadata.name,CLASS:.spec.runtimeClassName,NODE:.spec.nodeName
POD=$(kubectl get pods -n "$NS" -l "$LABEL" -o jsonpath='{.items[0].metadata.name}')
kubectl wait -n "$NS" --for=condition=Ready "pod/$POD" --timeout=3m
kubectl logs -n "$NS" "$POD" -c tetragon | grep 'Added TracingPolicy with success'
kubectl exec -n "$NS" "$POD" -c export-stdout -- wget -qO- http://127.0.0.1:2112/metrics | grep '^tetragon_tracingpolicy_loaded'
```

正常情况下，`network-audit`、`file-audit`、`syscall-audit` 三项策略均已加载，指标显示 `tetragon_tracingpolicy_loaded{state="enabled"} 3`，且 `error` 与 `load_error` 均为 `0`。若 Pod 停留在 `Init:0/2` 或 `Init:CrashLoopBackOff`，可通过 `kubectl describe pod -n "$NS" "$POD"` 和 `kubectl logs -n "$NS" "$POD" -c tetragon` 排查：

- **`bpffs` 挂载失败：** 检查沙箱虚拟机是否允许在 `/sys/fs/bpf` 挂载 `bpf` 文件系统。切勿改用 `hostPath` 挂载宿主机节点的 `/sys/fs/bpf`。
- **探针挂载失败：** 检查 guest 内是否存在 `/sys/kernel/btf/vmlinux`，并核对探针内核符号与架构版本是否匹配。

在 `agent` 容器中执行一次外部命令 `/bin/echo`（不要使用 shell 内建的 `echo`），并创建、删除一个带唯一标记的文件，随后轮询 `export-stdout` 直至两类标记事件全部刷出（上限 60 秒）：

```bash
TAG=oka-$(date +%s)
kubectl exec -n "$NS" "$POD" -c agent -- /bin/echo "$TAG"
kubectl exec -n "$NS" "$POD" -c agent -- bash -c 'f=/var/opt/oka-test/$1; echo test > "$f" && rm "$f"' -- "$TAG"

for _ in $(seq 1 20); do
  kubectl logs -n "$NS" "$POD" -c export-stdout --since=5m > "$WORK/events.jsonl"
  jq -ne --arg t "$TAG" 'any(inputs; .process_exec.process.arguments == $t)' "$WORK/events.jsonl" >/dev/null &&
    jq -ne --arg t "$TAG" 'any(inputs; .process_kprobe.policy_name == "file-audit" and (.process_kprobe.args | tostring | contains($t)))' "$WORK/events.jsonl" >/dev/null &&
    break
  sleep 3
done
jq -c --arg t "$TAG" '
  select(
    .process_exec.process.arguments == $t or
    (.process_kprobe.policy_name == "file-audit" and (.process_kprobe.args | tostring | contains($t)))
  )' "$WORK/events.jsonl"
```

> **为什么使用轮询而非固定短时间等待？** 当触发事件的短命父进程（例如 `kubectl exec` 触发的 `runc exec`）运行在 sidecar 的 PID 命名空间之外时，Tetragon 用户态 `eventcache` 会按 `--event-cache-retries × --event-cache-retry-delay`（默认 30 秒）重试回查父进程元数据，随后在零 ring-buffer 丢包的情况下刷出事件。使用有界轮询既能在事件快速刷出时立即返回，也能避免固定短等待造成假阴性。

输出中应同时包含 `/bin/echo` 的 `process_exec` 事件，以及 `file-audit` 策略产生的写入权限检查（`security_file_permission`，mask `2`）和文件删除（`security_inode_unlink`）事件。解读审计记录时需注意各内核挂点的语义边界：

| 采集源 / 内核挂点 | 记录内容 | 语义与观测边界 |
|---|---|---|
| 基础进程探针（`execve` / `exit`） | 进程路径、命令行参数、UID、启动时间及 `exec_id` 父子进程链 | 在 Tetragon 加载前已存在于容器 PID 命名空间之外的早期 guest 守护进程不包含 `execve` 血缘。 |
| `security_file_permission`、`security_inode_unlink` | `/etc/`、`/var/opt/oka-test/`、`/root/.ssh/` 下的写/追加权限检查（`MAY_WRITE=2`、`MAY_APPEND=8`）及文件 `unlink` | 权限检查通过不代表后续写入一定落盘；`unlink` 基于 `dentry` 解析路径（可能同时观测到容器视图与 overlayfs 视图路径），不覆盖 `rename`、`rmdir` 或 `truncate`。 |
| `tcp_connect`、`tcp_close` | 出站 TCP 连接发起与关闭时的五元组及状态 | 记录连接尝试（无论握手是否成功）；不覆盖 UDP、应用层报文内容或流量字节数。 |
| `__x64_sys_setuid`、`__x64_sys_ptrace` | `setuid` 身份切换与 `ptrace` 调试参数 | 仅覆盖所声明的两个 `x86_64` 系统调用；容器初始化工具（如 `runc`）正常启动时也可能触发 `setuid`。 |

## 步骤三：用双沙箱验证内核隔离边界

在多租户池化场景上线前，先在未分配给业务的测试池中验证不同沙箱的事件互不串流。将 `SandboxSet` 扩容至 `2` 个副本，向平台核实两个 Pod UID 映射至不同的 VM ID，并在 guest 内对比 `/proc/sys/kernel/random/boot_id`（共享同一 Linux 内核的容器始终返回相同的 `boot_id`，独立启动的 guest VM 内核则生成不同的 UUID）：

```bash
kubectl patch -n "$NS" sandboxset "$SET" --type=merge -p '{"spec":{"replicas":2}}'
GEN=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.metadata.generation}')
until [ "$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.status.observedGeneration}:{.status.availableReplicas}')" = "$GEN:2" ]; do
  sleep 3
done
read -r A B < <(kubectl get pods -n "$NS" -l "$LABEL" -o jsonpath='{.items[0].metadata.name} {.items[1].metadata.name}')

kubectl exec -n "$NS" "$A" -c agent -- cat /proc/sys/kernel/random/boot_id
kubectl exec -n "$NS" "$B" -c agent -- cat /proc/sys/kernel/random/boot_id

TAG=scope-$(date +%s)
kubectl exec -n "$NS" "$A" -c agent -- /bin/echo "$TAG-A"
kubectl exec -n "$NS" "$B" -c agent -- /bin/echo "$TAG-B"

for _ in $(seq 1 20); do
  kubectl logs -n "$NS" "$A" -c export-stdout --since=5m > "$WORK/$A.jsonl"
  kubectl logs -n "$NS" "$B" -c export-stdout --since=5m > "$WORK/$B.jsonl"
  jq -ne --arg m "$TAG-A" 'any(inputs; ((.process_exec.process.binary // "") | endswith("/echo")) and .process_exec.process.arguments == $m)' "$WORK/$A.jsonl" >/dev/null &&
    jq -ne --arg m "$TAG-B" 'any(inputs; ((.process_exec.process.binary // "") | endswith("/echo")) and .process_exec.process.arguments == $m)' "$WORK/$B.jsonl" >/dev/null &&
    break
  sleep 3
done
for p in "$A" "$B"; do
  jq -s --arg p "$p" --arg a "$TAG-A" --arg b "$TAG-B" '
    [.[] | select((.process_exec.process.binary // "") | endswith("/echo")) | .process_exec.process.arguments]
    | {pod:$p, A:(index($a) != null), B:(index($b) != null)}' "$WORK/$p.jsonl"
done
```

预期结果：

- Pod `A` 输出 `{"pod": "<A>", "A": true, "B": false}`，且 `boot_id` 与 `B` 不同。
- Pod `B` 输出 `{"pod": "<B>", "A": false, "B": true}`，且 `boot_id` 与 `A` 不同。
- 窗口前后两个 Pod 的 `tetragon_observer_ringbuf_events_lost_total` 与 `tetragon_notify_overflowed_events_total` 增量均为 `0`（若未采到本方标记则结果无效，需重新测量）。在物理机 `RuntimeClass` 集群验证时，建议将两个测试 Pod 调度到同一物理节点，避免跨节点调度掩盖共享内核误配置。

## 步骤四：可选的内核态处置与声明式回滚

确认审计与隔离边界符合预期后，可对高置信度规则开启内核态处置。[`policies-enforce.yaml`](tetragon-runtime-security/policies-enforce.yaml) 同时演示了 Tetragon 的两类内核态处置动作：

| 处置动作 | 内核机制与前提条件 | 命中后的行为特征 |
|---|---|---|
| **`Override`**（`argError: -1` / `-EPERM`） | 在内核态同步改写目标函数的返回值。对于 LSM `security_*` 钩子（`syscall: false` 的 `kprobes`），Tetragon 利用 BPF `fmod_ret` trampoline 实现（Tetragon 启动日志显示 `fmodret: true`，Linux `5.7+` `x86_64` / `6.0+` `arm64` 且具备 BTF 时可用，无需内核开启 `CONFIG_BPF_KPROBE_OVERRIDE`）。注意：`syscall: true` 的 `kprobes` 仍依赖 `bpf_override_return`，且 Tetragon `v1.7.0` 暂不支持在 `fentries` 上开启 `Override`。 | **事前同步拒绝：** `security_inode_unlink` 直接向 VFS 层返回 `-EPERM`，`rm` 报错 `Operation not permitted`，**受保护文件完好保留**，且不会导致常驻 Agent 主进程崩溃。 |
| **`Sigkill`** | 通过 `bpf_send_signal` 向命中进程投递 `SIGKILL`（`signal: true`，Linux `5.3+`）。 | **异步终止进程：** 挂在 `security_bprm_check` 时，新程序在返回用户态执行前即被终止（退出码 `137`）；但若单独挂在 `security_inode_unlink` 等 VFS 钩子上，内核会先完成文件删除，返回用户态时 `SIGKILL` 才生效——需要真正阻断落盘动作且 guest 内核支持 `fmodret` 时应使用 `Override`。 |

> **规则作用范围提醒：** 示例中的两条规则均基于路径字符串匹配（对 `/shred`、`/insmod` 等可执行路径做 `Postfix` 后缀匹配，对 `/var/opt/oka-protected/` 做 `Prefix` 前缀匹配）。重命名二进制文件、在受保护目录外创建硬链接，或改用 `rename`/`truncate` 等路径均可能绕过单点路径规则。应将内核态处置作为虚拟机隔离边界之内的纵深防护护栏，而非替代虚拟机隔离本身。

创建 [`policies-enforce.yaml`](tetragon-runtime-security/policies-enforce.yaml)，并基于之前保存的 `$AUDIT` 渲染补丁 [`enable-enforcement.patch.json`](tetragon-runtime-security/enable-enforcement.patch.json)（补丁会先校验 `initContainers[0].name == "tetragon"` 再追加策略挂载）。注意：由于 `$WORK/enforce.yaml` 基于 `$AUDIT` 渲染，若刚执行完步骤三的双副本测试，此处 `apply` 也会把 `spec.replicas` 从 `2` 改回 `1`：

```bash
kubectl apply -n "$NS" -f policies-enforce.yaml
kubectl patch --local -f "$AUDIT" --type=json --patch-file=enable-enforcement.patch.json -o yaml > "$WORK/enforce.yaml" &&
  kubectl apply -n "$NS" -f "$WORK/enforce.yaml"
```

在 `SandboxSet` 滚动替换期间，旧版本 Pod 在新 Pod 就绪前仍保持 `Ready` 状态，直接按 `$LABEL` 取 `.items[0]` 可能会误取到只加载了 3 项策略的旧版本 Pod。因此应先等待 `status.observedGeneration` 追平且目标副本数已全部切换至最新 `status.updateRevision`，再按 `agents.kruise.io/template-hash=$REV` 精确选取新版本 Pod：

```bash
GEN=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.metadata.generation}')
DESIRED=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.spec.replicas}')
until [ "$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.status.observedGeneration}:{.status.replicas}:{.status.updatedAvailableReplicas}')" = "$GEN:$DESIRED:$DESIRED" ]; do
  sleep 3
done
REV=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.status.updateRevision}')
POD=$(kubectl get pods -n "$NS" -l "$LABEL,agents.kruise.io/template-hash=$REV" -o jsonpath='{.items[0].metadata.name}')
kubectl exec -n "$NS" "$POD" -c export-stdout -- wget -qO- http://127.0.0.1:2112/metrics | grep '^tetragon_tracingpolicy_loaded'

# 1. 验证敏感二进制后缀 Sigkill（将无害的 /bin/echo 复制为 /var/opt/oka-test/shred）
kubectl exec -n "$NS" "$POD" -c agent -- bash -c 'cp /bin/echo /var/opt/oka-test/shred && /var/opt/oka-test/shred demo; echo exit=$?'

# 2. 验证受保护目录 Override（-EPERM 内核态同步拒绝删除）
kubectl exec -n "$NS" "$POD" -c agent -- bash -c 'echo precious > /var/opt/oka-protected/keep.txt && rm /var/opt/oka-protected/keep.txt; echo exit=$?; cat /var/opt/oka-protected/keep.txt'

for _ in $(seq 1 20); do
  kubectl logs -n "$NS" "$POD" -c export-stdout --since=5m > "$WORK/enforce-events.jsonl"
  jq -ne 'any(inputs; .process_kprobe.policy_name == "enforce-destructive" and .process_kprobe.action == "KPROBE_ACTION_SIGKILL")' "$WORK/enforce-events.jsonl" >/dev/null &&
    jq -ne 'any(inputs; .process_kprobe.policy_name == "enforce-destructive" and .process_kprobe.action == "KPROBE_ACTION_OVERRIDE")' "$WORK/enforce-events.jsonl" >/dev/null &&
    break
  sleep 3
done
jq -c '
  .process_kprobe
  | select(.policy_name == "enforce-destructive")
  | {function: .function_name, action: .action, binary: .process.binary}' "$WORK/enforce-events.jsonl"
```

确认以下三项结果：

1. `/var/opt/oka-test/shred` 在打印 `demo` 之前即被终止（`exit=137`），`export-stdout` 记录 `security_bprm_check` 的 `KPROBE_ACTION_SIGKILL` 事件。
2. `rm /var/opt/oka-protected/keep.txt` 报错 `Operation not permitted`（`exit=1`），`keep.txt` 内容 `precious` 完好保留，`export-stdout` 记录 `security_inode_unlink` 的 `KPROBE_ACTION_OVERRIDE` 事件。
3. 若目标 guest 内核在 `kubectl logs -n "$NS" "$POD" -c tetragon` 中显示 `fmodret: false`，`startupProbe` 会将 Pod 拦截在 `Init:CrashLoopBackOff` 而不会带病运行，此时可将规则中的 `Override` 调整为 `Sigkill` 或直接回滚至 `$AUDIT`。

### 回滚与环境清理

由于 `ConfigMap` 的 `subPath` 挂载不支持热更新 Tetragon 策略，回滚时应直接重新 `apply` 纯审计清单 `$AUDIT`。待替换 Pod 全部就绪且策略数恢复为 `3` 后，再删除处置 `ConfigMap`（注意已被业务认领的存量沙箱在回收前仍保持原有配置）：

```bash
kubectl apply -n "$NS" -f "$AUDIT"
GEN=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.metadata.generation}')
DESIRED=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.spec.replicas}')
until [ "$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.status.observedGeneration}:{.status.replicas}:{.status.updatedAvailableReplicas}')" = "$GEN:$DESIRED:$DESIRED" ]; do
  sleep 3
done
kubectl delete -n "$NS" -f policies-enforce.yaml --ignore-not-found
```

清理整个测试环境前请先导出需要留存的日志：

```bash
kubectl delete -n "$NS" sandboxset "$SET" --ignore-not-found
kubectl delete -n "$NS" -f policies-audit.yaml -f policies-enforce.yaml --ignore-not-found
kubectl delete namespace "$NS" --ignore-not-found
```

## 附录：虚拟节点调度与外部日志采集示例

在无法调度 `DaemonSet` 且未暴露 `RuntimeClass` 的 Serverless 虚拟节点平台上，可通过平台调度补丁与标准 `stdout` 日志采集器直接复用同一套单沙箱 sidecar 清单。[`acs/`](tetragon-runtime-security/acs/) 目录提供了面向阿里云 Agent Sandbox 容器版的参考配置：

- **虚拟节点调度补丁（[`acs/placement.patch.yaml`](tetragon-runtime-security/acs/placement.patch.yaml)）：** 移除 `runtimeClassName`，设置 `agent-sandbox` 算力类型标签，并将 Pod 约束在 `virtual-kubelet` 节点上。将此模式适配到任意虚拟节点平台时：
  - **在真实沙箱 Pod 上验证特权准入策略：** 虚拟节点平台通常在底层创建微虚机实例阶段（而非 Kubernetes API 准入阶段）校验 `privileged: true` 与细粒度 `capabilities.add` 规则，`kubectl apply --dry-run=server` 通过并不代表实例一定允许启动。
  - **核对 guest 内核 BPF 特性开关：** 通过 `kubectl logs -n "$NS" "$POD" -c tetragon` 中的 `BPF detected features` 日志（如 `fmodret` 与 `signal`）确认当前 guest 内核支持的处置动作（`Override` 或 `Sigkill`）。若挂载了当前内核不支持的策略，原生 sidecar 的 `startupProbe` 会将 Pod 保持在 `Init` 状态，防止业务进程在无保护状态下启动。
- **外部 `stdout` 日志持久化采集（[`acs/sls-logconfig.yaml`](tetragon-runtime-security/acs/sls-logconfig.yaml)）：** 若集群已有标准 `stdout` 采集链路（如 Fluent Bit、Vector 或 OpenTelemetry Collector），直接复用即可。对于部署了阿里云日志服务（SLS）采集控制器的集群，[`acs/sls-logconfig.yaml`](tetragon-runtime-security/acs/sls-logconfig.yaml) 提供了采集 `export-stdout` JSON 事件的可选 `AliyunLogConfig` 示例（`kubectl apply -f acs/sls-logconfig.yaml`；若修改了 `$NS`，需同步更新 `K8sNamespaceRegex`）。验证入库时请在目标 logstore 中联合检索测试标记、Pod 名称与命名空间字段——仅凭 CRD 状态为 `OK` 或导出字节计数增长不能证明日志已入库。清理测试环境时执行 `kubectl delete -f acs/sls-logconfig.yaml`。

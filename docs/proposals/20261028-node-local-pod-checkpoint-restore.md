---
title: Node-Local Pod Checkpoint and Restore
authors:
  - "@zmberg"
reviewers:
  - "@TBD"
creation-date: 2026-10-28
last-updated: 2026-12-01
status: experimental
see-also:
  - "/docs/proposals/20260915-checkpoint-api-extension.md"
---

# Node-Local Pod Checkpoint and Restore

## Summary

A Sandbox that pauses today loses everything the agent had in memory: the pod is
deleted and the next resume starts a fresh process tree. This proposal keeps
that state by dumping the paused pod to the local disk of the node it ran on,
and by scheduling the resumed pod back to the same node so the dump can be read
again. 可选 OSS 存储允许 agent 将完整产物复制到其他恢复节点；containerd/Kata
仍然只根据 checkpoint ID 读取本地目录。

The dump itself is performed by the container runtime through the Kubernetes
v1.37 CRI `CheckpointPod` RPC. The Sandbox controller stays declarative: it
records the intent in a `Checkpoint` CR, and a new per-node DaemonSet, the
checkpoint agent, is the only component that talks to the CRI.

The restore path is not implemented in this repository. The controller hands the
checkpoint identifier to the runtime through a pod annotation; the containerd
and Kata side that consumes it is out of scope.

## Motivation

`PauseStrategy: Stop` is the only strategy the common Sandbox control implements.
It trades all in-memory state for the ability to release the pod's resources,
which is the wrong trade for a long-running coding agent: the model context,
the warmed language server, and the open shell sessions are exactly what makes
a resumed sandbox useful.

Kubernetes v1.37 ships the `CheckpointPod` CRI RPC, which lets a runtime dump a
whole pod sandbox. For a Kata pod this is a VM-level dump, so the restored
sandbox resumes the guest rather than restarting it. The declarative
`PodCheckpoint` API of KEP-5823 that would normally drive this RPC is targeted
at v1.38 and is not merged, so the orchestration has to live in this project
for now.

## Goals

- Persist the full state of a hibernating Sandbox, memory included, without
  requiring remote storage.
- Keep CRI access confined to a node-local component with a node-scoped cache
  and node-scoped permissions.
- Make the node that holds the artifacts an explicit part of the Checkpoint
  status, so the resume path can honour it.
- Pin the resumed pod back to that node through the scheduler, not around it.
- 保留未配置 OSS 时的节点本地行为及现有非 OSS Remote 后端。
- 配置 OSS 后支持跨节点预取，完整校验并发布本地产物后才创建恢复 Pod。

## Non-Goals

- 远端按需读取、内存懒加载及 VM 产物格式转换；本阶段完整下载后恢复。
- The containerd annotation adapter and the Kata `RestoreSandbox` work that
  consume the restore annotation.
- Checkpointing a pod with more than one checkpointable container, or a pod
  carrying probes. The first stage targets a single-container Kata sandbox.
- Garbage collecting artifacts left behind by a node that never comes back.
- Adopting the community `PodCheckpoint` CRD. The `Checkpoint` CR remains the
  transitional API until KEP-5823 stabilizes.

## API Contract

`CheckpointSource` is a discriminated union keyed by `type`. A new `Local`
member locates artifacts on one node's disk:

```go
const CheckpointSourceTypeLocal CheckpointSourceType = "Local"

// LocalCheckpointSource locates checkpoint artifacts on a node's local disk.
type LocalCheckpointSource struct {
    // NodeName is the node that holds the checkpoint artifacts.
    NodeName string `json:"nodeName"`

    // Path is the absolute directory of the artifacts on NodeName.
    Path string `json:"path"`
}
```

Both members are now mutually exclusive and mandatory for their discriminator,
enforced by CEL on the union: `local` must be set when `type` is `Local` and
must be absent otherwise, and symmetrically for `remote`. The previous schema
only required `remote` to be present for type `Remote`, so a `Local` location is
the first one the API server can fully validate.

`status.checkpointLocation` is written by the component that owns the artifacts.
For a node-local checkpoint that is the checkpoint agent, and the value is the
agent's claim on the work:

```yaml
status:
  phase: Creating
  checkpointId: cp-7f3a1c2e-...
  checkpointLocation:
    type: Local
    local:
      nodeName: node-a
      path: /var/lib/kruise-agents/checkpoints/cp-7f3a1c2e-...
```

No new field is added to `CheckpointSpec`. Which node runs the dump is a
consequence of where the target pod is, not a user input.

The union member is named `Local` rather than the `NodeLocal` of KEP-5823. The
`Checkpoint` CR is already a transitional API with its own field names, and
`Local` matches the naming of the existing `Remote` member; renaming is part of
the eventual migration to the community API, not of this change.

## Pause Flow

`PauseStrategy: Hibernate` becomes functional in the common Sandbox control. It
reuses the checkpoint pause path the Sandbox-level control already had:

1. The Sandbox controller creates a `Checkpoint` CR owned by the Sandbox, with
   `persistentContents` derived from `sandbox.spec.persistentContents`. The
   Paused condition moves to `CheckpointCreating`.
2. The pod is kept alive. Deleting it first would leave nothing to dump.
3. The checkpoint agent on the node running the target pod claims the
   Checkpoint by publishing a `Local` location, then performs the dump.
4. Once the Checkpoint reaches `Succeeded`, the pause resumes its normal course
   and deletes the pod.

A cluster without the checkpoint agent deployed keeps the pause waiting in
`CheckpointCreating`. This is deliberate: silently degrading to `Stop` would
discard the state the user explicitly asked to preserve, and the stuck
condition names the missing component. There is no feature gate — a Sandbox only
reaches this path by asking for `Hibernate`.

## Checkpoint Agent

The agent is a DaemonSet with no leader election: each instance owns the pods of
its own node, so the instances partition the work by construction.

Ownership is derived from the pod cache rather than from a separate assignment
protocol. The manager restricts the pod cache to `spec.nodeName == $NODE_NAME`,
which both bounds the agent's memory and answers the ownership question: a
Checkpoint whose target pod is not in this cache belongs to another node's
agent. On top of that, a pod is only eligible when its `RuntimeClass` is in the
configured allow-list, because the dump only works on a runtime that implements
`CheckpointPod`.

A reconcile proceeds as follows:

- **Claim.** A Checkpoint with no location and an eligible local pod gets a
  `Local` location and a checkpoint ID derived from its UID. Publishing the
  destination before writing anything means a crash mid-dump still leaves an
  owner for the artifacts.
- **Execute.** The claiming agent takes the Checkpoint finalizer, creates the
  artifact directory, resolves the ready pod sandbox and its running containers
  over the CRI, and calls `CheckpointPod` with that directory as `outputPath`.
  A pod-info-only checkpoint skips the dump entirely.
- **Record.** On success the agent computes the pod template delta against the
  owning Sandbox and writes the terminal phase. On failure it reclaims the
  directory it created and records `Failed` with the reason, rather than leaving
  a partial dump behind.
- **Release.** On deletion the owning agent removes the directory and drops the
  finalizer. An agent that does not own the location leaves both alone, so the
  node that holds the artifacts is the only one that can delete them.

`CheckpointPod` requires the output directory to exist, to be empty, and to be
owned by the caller, and requires the container ID list to be exactly the
containers being dumped. The agent therefore resets the directory before each
attempt and fails the whole selection when a requested container is not
running, instead of dumping a subset.

The checkpoint ID is used as a single path element under the configured root and
is rejected if it is not, which keeps a malformed status field from escaping the
root. The CRI response carries no digest. OSS 模式由 agent 计算文件及清单摘要。

The agent mounts the CRI socket and the artifact root from the host. The root
must be mounted at the same path inside the container as on the host, because
that path is handed to the runtime and resolved in the host's mount namespace.
The artifacts contain guest memory, so the directory is created without
world-readable permissions and the agent runs as root to be able to read it
back.

## Resume Flow

When a Hibernate-paused Sandbox resumes and its pod is gone, the controller
reads the resume data from the Sandbox's checkpoints in one list: the pod
template delta that rebuilds the spec drift, the checkpoint ID, and — only for a
`Local` location — the node name. The same data feeds the `CheckpointRestore`
recreate upgrade.

The checkpoint ID reaches the runtime as a pod annotation whose key is
configured by the controller's `--checkpoint-id-annotation-key` flag. Without
that flag no annotation is written, so the restore path stays inert until a
cluster opts in.

A node-local checkpoint constrains where the pod may run. The pod is pinned with
a required node affinity term on the `metadata.name` field rather than by
setting `spec.NodeName`:

```go
req := corev1.NodeSelectorRequirement{
    Key:      "metadata.name",
    Operator: corev1.NodeSelectorOpIn,
    Values:   []string{nodeName},
}
```

Keeping the pod in the scheduler matters for failure behavior. A cordoned,
drained, or exhausted node leaves the pod `Pending` with the usual scheduling
events, whereas a direct node binding hands the kubelet a pod it can only
reject. The requirement is ANDed into every existing node selector term, since
terms are ORed against each other; preferred terms are left untouched.

## OSS 存储与跨节点恢复

### 配置与信任边界

checkpoint-agent 在启动时配置以下参数；不配置 OSS 时保持 Local 模式：

```text
--oss-endpoint=https://oss-cn-hangzhou-internal.aliyuncs.com
--oss-region=cn-hangzhou
--oss-bucket=<private-bucket>
--oss-prefix=<cluster-unique-prefix>
--oss-credentials-file=/etc/checkpoint-oss/credentials.json
--oss-transfer-timeout=20m
--oss-max-checkpoint-bytes=68719476736
```

凭证文件是包含 `accessKeyId`、`accessKeySecret` 和可选 `securityToken` 的 JSON，
每次传输重新读取，支持挂载 Secret 的 AK/STS 轮换。未指定文件时使用
`ALIBABA_CLOUD_ACCESS_KEY_ID`、`ALIBABA_CLOUD_ACCESS_KEY_SECRET` 和
`ALIBABA_CLOUD_SECURITY_TOKEN`。本阶段不自动调用 STS，也不自动接入 RRSA。
禁止把凭证写进 Checkpoint、Pod annotation 或日志。

同一存储域的源节点和恢复节点必须配置相同 Bucket/Prefix，并使用相同的
checkpoint-root。Endpoint 必须是 HTTPS origin，下载仅接受配置派生的
`oss://<bucket>` 和 `<prefix>/<namespace>/cp-<Checkpoint UID>`，不执行用户输入的 URL。
Bucket 必须私有并配置服务端加密、访问审计及适当保留策略。最小 RAM 权限包括
目标前缀的 PutObject/GetObject/DeleteObject、ListObjects，以及 multipart 的
InitiateMultipartUpload/UploadPart/CompleteMultipartUpload/AbortMultipartUpload。
针对异常退出遗留的未完成 multipart，需配置 Bucket 生命周期清理。

Checkpoint status、准备 Pod 的 owner/就绪 annotation 及 checkpoint-root 是可信控制面，
须限制其写权限；SHA256 是完整性校验，不是对任意租户输入的身份认证。
agent RBAC 新增 Pods `patch` 用于发布准备就绪，仍不授予创建业务 Pod 的权限。

### 捕获与发布

1. agent 仍以 Local location 认领源节点，同时固定 `status.remoteDestination`。
2. RPC 前持久化目录外的磁盘 receipt 和 Pod delta；成功后固定 Captured 结果。
3. 逐文件上传，32 MiB 起使用 multipart；`.agent-manifest.json` 最后发布。
4. 清单记录 Checkpoint UID、文件/目录路径、长度、权限及逐文件 SHA256。
   `RemoteCheckpointSource.sha256` 固定清单摘要。拒绝路径遍历、符号链接和特殊文件。
5. 所有上传完成后才将 location 切到 Remote 并标记 Succeeded，之后才允许删除源 Pod。
   上传错误保留 Captured receipt 和 Creating 状态，重试不重复执行 CheckpointPod。
   重启时若 RPC 结果不确定，则记录 Failed，禁止覆盖同一个 checkpoint 的产物。

普通文件按完整逻辑字节上传，没有实现 sparse 编码或压缩；64 GiB 默认限制是逻辑
总大小，不是实际占盘量。每份清单限制 4 MiB、10000 条目。

### 恢复准备

1. controller 读取 Succeeded 的 OSS checkpoint，使用最终 Pod spec 构造准备 Pod。
   准备 Pod 保留资源、卷、RuntimeClass、亲和性、调度门禁和节点约束，但全部容器
   替换为 pause 镜像，不带恢复 annotation，不执行业务命令，且不进入普通就绪端点。
2. scheduler 选择带 `agents.kruise.io/checkpoint=true` 的兼容节点；节点 agent
   下载到私有临时目录，验证清单/文件摘要及长度，Sync 后 Rename 原子发布。
   下载期间容器运行时看不到不完整目录。全零块以空洞写入，保持稀疏落盘。
3. agent 发布 `preparePodUID:nodeName:manifestSHA256` 就绪值；controller 验证
   所有权、节点 Ready 且未 cordon，以 UID/resourceVersion 删除前置条件消费就绪值。
   缓存重建前 agent 必须用乐观锁撤销旧就绪值；撤销与消费互斥，informer 中的旧值
   不能放行恢复，也不能在已消费或删除中的准备 Pod 上重建缓存。
4. controller 创建带 checkpoint ID annotation 和目标节点 required affinity 的
   真正恢复 Pod，仍由 scheduler 调度。准备阶段失败不会降级为冷启动。

普通 Hibernate 唤醒、暂停后升级唤醒及 CheckpointRestore recreate upgrade 共用门禁。
`--checkpoint-id-annotation-key` 在 OSS 恢复时必须配置；准备镜像可通过
controller 的 `--checkpoint-prepare-image` 覆盖。

两次调度没有原子资源交接，资源争用或节点在交接后失效会使恢复 Pod Pending，
不会迁到未下载产物的节点；本阶段不自动迁移已创建的恢复 Pod。
准备 Pod最长存活 20 分钟，失败后重建；传输 timeout应与此生命周期匹配。
部署侧必须让注入 webhook 排除准备 Pod，并避免通过 `publishNotReadyAddresses`
将准备 Pod 接入业务 Service。CPU/VMM/runtime 版本、RuntimeClass 和卷的可移植性
仍由部署保证；复制目录不会自动使 hostPath、本地 PVC 或异构 VM 变得可迁移。

### 回收与验证

已发布的 Remote checkpoint 可由同一存储域的任一 agent 删除远端对象并释放 finalizer，
不依赖源节点在线。本地 receipt 扫描在对应 Checkpoint UID 已不存在时回收缓存，
不按 TTL 淘汰活跃快照；启动时清理上次异常退出的下载/receipt 临时目录。
尚未完成上传的 Local checkpoint 仍归源节点所有，源节点永久丢失时需要人工处理
finalizer 和部分远端产物；不可把未发布产物当作可恢复快照。

单元测试使用真实 OSS SDK 配合本地 HTTPS 服务验证协议、校验和与重试，不能证明
真实 OSS 权限或 VM 恢复可用。上线前仍需在兼容的两台节点上验证：上传成功后暂停、
源节点不可用时下载并恢复、guest 进程和文件状态连续，以及失败时不创建恢复 Pod。

## Risks and Mitigations

**Local 模式的 artifacts are tied to one node.** If that node never returns, the
restored pod stays `Pending` indefinitely and the state is unrecoverable. This
is inherent to node-local storage and is the main reason the union is
extensible: a remote or PVC-backed source removes the constraint without
changing the Checkpoint contract. Operators who cannot accept it should keep
using `Stop`.

**Local 模式没有跨节点回收。** Artifacts are reclaimed
through the Checkpoint finalizer, which requires the owning agent to run. A
Checkpoint whose node is permanently gone keeps its finalizer, and the disk
space is only reclaimed when the node is. Cleaning this up needs a node-liveness
signal the agent does not currently have.

**Local 模式没有 dump integrity check。** `CheckpointPodResponse` is empty;
OSS 模式由 agent 校验清单及逐文件 SHA256，但不验证 VM 产物的语义可恢复性。

**Agent cache footprint.** The pod cache is node-scoped, but the Checkpoint and
Sandbox caches are cluster-wide, so every agent holds every Checkpoint and
Sandbox in the cluster. This is acceptable at current object counts and is the
first thing to narrow if it is not.

**The runtime side does not exist yet.** The CRI RPC is defined in v1.37, but
the containerd implementation tracked by containerd#13979 is not merged, and
Kata has no `RestoreSandbox`. Until both land, a cluster can create checkpoints
only against a runtime that has been patched, which is why the agent is gated on
an explicit `RuntimeClass` allow-list and an explicit node label.

**Dump duration.** A VM-level dump takes minutes and holds the pause open for
that long. A single RPC is bounded by `--checkpoint-timeout`, and the dump runs
at most once per Checkpoint: the terminal status write has to survive the
resource version bumped by the finalizer patch, otherwise the reconcile requeues
and pays for a second dump.

## Alternatives

**Drive the dump from the Sandbox controller.** It would avoid a new component,
but it would give a cluster-wide controller a CRI socket on every node and would
make the controller's blast radius the whole cluster. A DaemonSet keeps the
privileged surface per-node and its failure domain with it.

**Bind the restored pod with `spec.NodeName`.** Simpler, and it guarantees the
node, but it bypasses scheduler admission: an unschedulable node yields a pod
the kubelet rejects instead of a `Pending` pod with a diagnosable reason.

**Wait for the community `PodCheckpoint` API.** It is the long-term target, but
it is not merged and its fields are still moving. The existing `Checkpoint` CR
already carries the pause and upgrade flows, so extending its status union is
the smaller step and keeps the migration additive.

**Add a feature gate for Hibernate.** Rejected because `PauseStrategy` is
already the user's explicit opt-in, and a gate would turn a missing agent into a
silent fallback to `Stop`.

## Upgrade Strategy

The API change is additive: `Local` is a new union member and a new enum value,
so existing `Remote` locations and clusters that never set a location are
unaffected. The new CEL rules only constrain objects that set a union member
inconsistent with their discriminator, which no existing writer does.

Running the checkpoint agent requires Go 1.26 and `k8s.io/cri-api` v0.37.1,
which raised the toolchain for the whole repository. No existing component
changed behavior as a result.

Enabling the feature in a cluster is three independent steps: label the nodes
whose runtime implements `CheckpointPod`, deploy the DaemonSet from
`config/checkpoint-agent`, and set `--checkpoint-id-annotation-key` on the
controller once a runtime can consume the annotation. A Sandbox only uses any of
it by selecting `PauseStrategy: Hibernate`.

## Test Plan

Unit tests cover the agent reconcile table — claim, dump, terminal recording,
deletion, and the rejection paths for a foreign node, an ineligible
`RuntimeClass`, a missing ready sandbox, a failing `CheckpointPod`, a
path-escaping checkpoint ID, and a misconfigured artifact root — plus the CRI
helpers that resolve the sandbox and container IDs and build the filters.

Controller-side tests cover the pause strategy dispatch, the node name reported
by `GetCheckpointResumeData` for a local versus a remote location, and the node
pinning applied at pod creation, including the merge into pre-existing affinity
terms and the absence of `spec.NodeName`.

End-to-end validation requires a runtime that implements `CheckpointPod` and is
therefore out of scope for CI.

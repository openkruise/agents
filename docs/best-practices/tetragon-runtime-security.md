# Kernel-Level Sandbox Runtime Security with Tetragon

[简体中文](tetragon-runtime-security-zh_CN.md)

AI coding and tool-use agents execute dynamically generated commands, install dependencies, modify local files, and open network connections inside sandboxes. Combining [OpenKruise Agents (OKA)](../../README.md) with [Cilium Tetragon](https://tetragon.io/docs/) pairs OKA's sandbox lifecycle and network governance with eBPF-based in-sandbox kernel observability and enforcement.

## Why OKA and Tetragon Complement Each Other

Running Tetragon inside VM-isolated OKA `SandboxSet` pools creates four architectural synergies that neither component provides alone:

1. **Gateway + guest-kernel defense-in-depth:** OKA [`TrafficPolicy` and `SecurityProfile`](../proposals/20260521-traffic-policy-and-security-profile.md) govern outbound L4/L7 traffic and credential proxying at `sandbox-gateway`, whereas Tetragon audits and enforces **in-sandbox execution**—process spawning, sensitive local or mounted file writes and unlinks, privilege/debugging syscalls, and socket attempts that never leave the sandbox.
2. **Zero eBPF cold-start penalty via `SandboxSet` warm pools:** Parsing kernel BTF and attaching multiple eBPF `TracingPolicy` programs takes several seconds at container startup. Because OKA `SandboxSet` maintains pre-warmed sandboxes and the native sidecar `startupProbe` gates Pod readiness on policy load, callers claiming a sandbox via `SandboxClaim` get sub-second allocation with kernel sensors already armed.
3. **Unbroken agent process lineage across `agent-runtime` (`envd`):** OKA automatically injects `agent-runtime` (`envd`) to execute commands and code dispatched through `sandbox-manager` and agent SDKs. Starting `tetragon` as the first native sidecar ensures eBPF `execve` hooks attach **before** `agent-runtime` boots, preserving the full causal chain (`envd` → shell or interpreter → child binaries).
4. **Per-pool policy granularity and clean ephemeral teardown:** Different `SandboxSet` pools (for example, an untrusted public code-execution pool versus an internal automation pool) can mount distinct `ConfigMap` `TracingPolicy` profiles without cluster-wide CRDs or Operator privileges. When OKA recycles or deletes a sandbox, the dedicated microVM kernel and its loaded eBPF programs are destroyed together.

## Choosing the Right Deployment Model

Because Tetragon attaches eBPF programs to the Linux kernel executing the container, there are **two distinct Tetragon deployment architectures** depending on kernel isolation:

| Kernel topology | Tetragon deployment model | Operational boundary |
|---|---|---|
| **Shared host kernel** (multiple Pods share a worker node's Linux kernel, such as standard `runc` containers) | [Upstream node-level `DaemonSet` + Operator](https://tetragon.io/docs/installation/kubernetes/) | One node-level sensor observes all containers on the host with Kubernetes metadata enrichment. **Do not** run a privileged per-Pod Tetragon sidecar on a shared kernel: its eBPF probes and `Sigkill`/`Override` actions apply kernel-wide and can affect neighboring Pods. |
| **Dedicated per-Pod guest VM kernel** (each sandbox Pod runs in its own microVM with an isolated Linux guest kernel) | **Per-sandbox standalone sidecar** (this guide) | Host-level `DaemonSet`s cannot inspect a guest VM kernel (and cannot schedule onto node-less serverless clusters). Running Tetragon inside each VM-isolated Pod scopes eBPF sensors and enforcement strictly to that single sandbox's guest kernel. |

In Kubernetes, clusters typically provision a **dedicated per-Pod guest VM kernel** in one of two scheduling ways—**once the microVM boots, the Tetragon sidecar architecture, policies, and runtime behavior inside the Pod are identical**:

- **Standard worker nodes (`RuntimeClass`):** Physical or cloud worker nodes expose a VM-backed container runtime (such as Kata Containers, Cloud Hypervisor, or Firecracker) selected via `spec.runtimeClassName`. Confirm with your platform operator that the `RuntimeClass` allocates one VM per Pod and permits guest-local privileged containers and eBPF.
- **Serverless virtual nodes (`virtual-kubelet`):** Serverless container platforms expose virtual nodes rather than schedulable worker hosts (and often omit `RuntimeClass` objects). Pods request a dedicated microVM via platform compute-class labels plus `nodeSelector`/`tolerations` (see the [Appendix](#appendix-virtual-node-placement-and-log-shipping-examples)).

> **Important:** In an OKA `SandboxSet`, `spec.runtimes: [{name: agent-runtime}]` configures the OKA workload runtime injection (`envd`), **not** the underlying OCI or VM container runtime. Pod labels, PID namespaces, or an unverified `RuntimeClass` name do not by themselves establish a kernel boundary.

## Architecture of the Per-Sandbox Sidecar

The reference [`sandboxset.yaml`](tetragon-runtime-security/sandboxset.yaml) runs inside a single VM-isolated sandbox Pod without any cluster-wide Tetragon Operator, CRDs, RBAC, or `hostPath` volumes:

```text
┌─ Sandbox Pod (1 dedicated microVM / 1 guest Linux kernel) ──────────────────┐
│                                                                             │
│  initContainers (restartPolicy: Always — Kubernetes Native Sidecars)        │
│  ├─ 1. tetragon (privileged inside guest, --enable-k8s-api=false)           │
│  │     • Mounts guest-local bpffs (/sys/fs/bpf), tracefs, and cgroup2        │
│  │     • Loads TracingPolicies from ConfigMap (/etc/tetragon/tetragon.tp.d) │
│  │     • startupProbe gates Pod boot until all policies report enabled      │
│  │     • Writes rotated JSON events to emptyDir (/var/log/tetragon)         │
│  └─ 2. agent-runtime (injected by OKA SandboxSet controller)                │
│                                                                             │
│  containers                                                                 │
│  ├─ agent          Unprivileged workload container                          │
│  └─ export-stdout  Streams /var/log/tetragon/tetragon.log to stdout         │
└─────────────────────────────────────────────────────────────────────────────┘
```

Three design choices make this portable across Kubernetes clusters and serverless microVM providers:

1. **Standalone, zero-control-plane sensor (`--enable-k8s-api=false`):** Policies mount as read-only files from a `ConfigMap`, `automountServiceAccountToken` is disabled, and the gRPC management server is turned off (`--server-address=`) so workload processes on the shared Pod network cannot alter policies at runtime. Tetragon mounts `bpffs` inside the guest VM directly—never expose a host node's `/sys/fs/bpf` via `hostPath`.
2. **Native sidecar startup ordering (`initContainers` + `startupProbe`):** Because containers in the Pod keep separate PID namespaces (avoiding `shareProcessNamespace: true`, which would allow a `uid=0` workload process to send signals to the sensor), Tetragon's initial `/proc` scan only sees its own container. Running `tetragon` as the first native sidecar (`Kubernetes 1.29+`) with a metrics `startupProbe` guarantees that every `TracingPolicy` is active **before** `agent-runtime` and `agent` start, so their process trees are captured via `execve` hooks from the first instruction—and the Pod fails closed (`Init:0/2`) if any policy fails to load.
3. **Vendor-neutral `stdout` event pipeline:** `export-stdout` tails the JSON audit log to standard output so any Kubernetes log shipper (Fluent Bit, Vector, OpenTelemetry Collector, or cloud stdout collectors) can forward events to external storage. Note that Pod UID and namespace tags added by an external log collector identify the *exporting* Pod; within the event payload, `node_name` and base64-encoded `exec_id` record the sandbox hostname and process lineage.

## Prerequisites

- Kubernetes `1.29+` (for native sidecar containers, `initContainers[].restartPolicy: Always`) with OKA `SandboxSet` controller and `agent-runtime` installed.
- A verified per-Pod guest VM runtime (`RuntimeClass` or virtual-node compute class) whose guest Linux kernel provides:
  - BTF type information at `/sys/kernel/btf/vmlinux`
  - Permission inside the guest for a `privileged: true` sidecar to load eBPF programs and mount guest-local `bpffs`, `tracefs` (or `debugfs` fallback), and `cgroup2`
  - `x86_64` syscall symbols for the sample `syscall-audit` policy (`__x64_sys_setuid`, `__x64_sys_ptrace`; adjust symbols and argument ABI before porting to `arm64`)
- A workload image containing `bash` (OKA `agent-runtime` injects a `bash /mnt/envd/envd-run.sh` `postStart` hook into `agent`, so pure `sh`/Alpine images without `bash` will fail `FailedPostStartHook`).
- `kubectl` and `jq` on your workstation.

## Step 1: Deploy in Audit Mode

From the repository root, create an isolated test namespace and apply the read-only [`policies-audit.yaml`](tetragon-runtime-security/policies-audit.yaml) `ConfigMap`:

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

Select the placement block matching your cluster. Both render the final audit manifest to `$AUDIT` so it can be reused for declarative rollback later.

**Option A — Standard Kubernetes `RuntimeClass`:** Replace the intentionally invalid `REPLACE_WITH_GUEST_RUNTIME` placeholder with a platform-verified VM `RuntimeClass` (keeping the placeholder in the template prevents accidental deployment onto a default shared-kernel runtime).

```bash
kubectl get runtimeclass -o custom-columns=NAME:.metadata.name,HANDLER:.handler
GUEST_RUNTIME_CLASS=your-verified-vm-runtimeclass
kubectl get runtimeclass "$GUEST_RUNTIME_CLASS" &&
  sed "s/REPLACE_WITH_GUEST_RUNTIME/$GUEST_RUNTIME_CLASS/" sandboxset.yaml > "$AUDIT" &&
  kubectl apply -n "$NS" -f "$AUDIT"
```

**Option B — Virtual-node microVM platforms (`virtual-kubelet`):** Patch out `runtimeClassName` and attach your provider's per-Pod VM placement selector and tolerations (shown here using the reference [`acs/placement.patch.yaml`](tetragon-runtime-security/acs/placement.patch.yaml)):

```bash
kubectl get nodes -l type=virtual-kubelet
kubectl patch --local -f sandboxset.yaml --type=merge --patch-file=acs/placement.patch.yaml -o yaml > "$AUDIT" &&
  kubectl apply -n "$NS" -f "$AUDIT"
```

## Step 2: Verify Policy Readiness and the Audit Stream

Wait for the `SandboxSet` controller to provision a warm sandbox Pod and confirm its placement (`CLASS` for `RuntimeClass`, or `NODE` on a virtual node):

```bash
kubectl get pods -n "$NS" -l "$LABEL" -o custom-columns=NAME:.metadata.name,CLASS:.spec.runtimeClassName,NODE:.spec.nodeName
POD=$(kubectl get pods -n "$NS" -l "$LABEL" -o jsonpath='{.items[0].metadata.name}')
kubectl wait -n "$NS" --for=condition=Ready "pod/$POD" --timeout=3m
kubectl logs -n "$NS" "$POD" -c tetragon | grep 'Added TracingPolicy with success'
kubectl exec -n "$NS" "$POD" -c export-stdout -- wget -qO- http://127.0.0.1:2112/metrics | grep '^tetragon_tracingpolicy_loaded'
```

All three audit policies (`network-audit`, `file-audit`, and `syscall-audit`) should load with `tetragon_tracingpolicy_loaded{state="enabled"} 3` and `0` in `error` or `load_error`. If the Pod remains in `Init:0/2` or `Init:CrashLoopBackOff`, inspect `kubectl describe pod -n "$NS" "$POD"` and `kubectl logs -n "$NS" "$POD" -c tetragon`:

- **`bpffs` mount failure:** Confirm that the guest VM allows mounting `bpf` at `/sys/fs/bpf`. Do not work around this by mounting the host node's `/sys/fs/bpf` via `hostPath`.
- **Probe attach failure:** Verify `/sys/kernel/btf/vmlinux` exists inside the guest and check the kernel symbol names against your guest architecture and kernel version.

Trigger a controlled process execution (`/bin/echo`, rather than the shell builtin) and a file write + unlink inside `agent`, then poll `export-stdout` until both markers flush (up to 60 seconds):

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

> **Why poll instead of a fixed short sleep?** When a short-lived parent process (such as `runc exec` triggered by `kubectl exec`) runs outside the sidecar's PID namespace, Tetragon's userspace `eventcache` retries parent metadata lookup for `--event-cache-retries × --event-cache-retry-delay` (30 seconds by default) before emitting the event without ring-buffer loss. Polling avoids false negatives from fixed short sleeps while exiting immediately when events flush quickly.

You should observe one `process_exec` record for `/bin/echo` and `process_kprobe` records from `file-audit` (`security_file_permission` with mask `2` for write, followed by `security_inode_unlink`). Interpret each sensor source within its kernel-hook semantics:

| Sensor / Hook | Observed Events | Operational Boundaries |
|---|---|---|
| Base process sensor (`execve` / `exit`) | Process execution, arguments, UID, start time, and `exec_id` parent chain | Processes started before Tetragon attaches (such as early guest daemons outside container PID namespaces) lack `execve` lineage. |
| `security_file_permission`, `security_inode_unlink` | Write/append permission checks (`MAY_WRITE=2`, `MAY_APPEND=8`) under `/etc/`, `/var/opt/oka-test/`, `/root/.ssh/`; file `unlink` calls | A permission check does not prove the subsequent write succeeded. `unlink` resolves `dentry` paths (which may appear under both container and overlayfs root paths) and does not cover `rename`, `rmdir`, or `truncate`. |
| `tcp_connect`, `tcp_close` | Outbound TCP connection attempts (`AF_INET`/`AF_INET6` endpoints) and socket closes | Logs connection attempts regardless of handshake success; does not capture UDP, L7 payloads, or byte counts. |
| `__x64_sys_setuid`, `__x64_sys_ptrace` | Privilege-change (`setuid`) and process-debugging (`ptrace`) syscall arguments | Scoped to two `x86_64` syscalls; legitimate container initialization (`runc`) may also invoke `setuid`. |

## Step 3: Verify the Per-Sandbox Kernel Boundary Across Two Guests

Before relying on per-sandbox sidecars in multi-tenant pools, verify on an unclaimed test pool that events from one sandbox never appear in another sandbox's stream. Scale the `SandboxSet` to `2` replicas, confirm with your platform that the two Pod UIDs map to distinct VMs (and check `/proc/sys/kernel/random/boot_id` inside each guest—containers sharing a Linux kernel always report the same `boot_id`, whereas independent guest VM boots generate distinct UUIDs):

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

Expected output:

- Pod `A` reports `{"pod": "<A>", "A": true, "B": false}` and a distinct `boot_id`.
- Pod `B` reports `{"pod": "<B>", "A": false, "B": true}` and a distinct `boot_id`.
- Both Pods report `0` delta on `tetragon_observer_ringbuf_events_lost_total` and `tetragon_notify_overflowed_events_total` over the test window (a missing local marker is inconclusive and must be re-run). When testing on bare-metal `RuntimeClass` clusters, pin both Pods to the same worker node so multi-node scheduling cannot mask a shared-kernel misconfiguration.

## Step 4: Optional In-Kernel Enforcement and Declarative Rollback

Once audit and isolation checks pass, you can layer in-kernel enforcement for high-confidence rules. Tetragon offers two complementary kernel enforcement actions, both demonstrated in [`policies-enforce.yaml`](tetragon-runtime-security/policies-enforce.yaml):

| Enforcement Action | Kernel Mechanism & Prerequisites | Behavior on Match |
|---|---|---|
| **`Override`** (`argError: -1` / `-EPERM`) | Modifies the hooked function's return value synchronously in-kernel. On LSM `security_*` hooks (`kprobes` with `syscall: false`), Tetragon uses BPF `fmod_ret` trampolines (`fmodret: true` in Tetragon startup logs, supported on Linux `5.7+` `x86_64` / `6.0+` `arm64` with BTF even when `CONFIG_BPF_KPROBE_OVERRIDE` is disabled). Note: `Override` on `syscall: true` kprobes requires `bpf_override_return`, and `Override` on `fentries` is not yet supported in Tetragon `v1.7.0`. | **Pre-execution denial:** `security_inode_unlink` returns `-EPERM` directly to the VFS layer, `rm` exits with `Operation not permitted`, and **the protected file remains intact** without crashing a long-lived agent process. |
| **`Sigkill`** | Queues `SIGKILL` via `bpf_send_signal` (`signal: true`, Linux `5.3+`). | **Asynchronous process termination:** On `security_bprm_check`, the newly executed binary is killed (`exit 137`) before entering userspace. On VFS hooks like `security_inode_unlink`, however, `Sigkill` alone delivers `SIGKILL` *after* the kernel finishes unlinking the file—use `Override` when synchronous denial is required and supported by the guest kernel. |

> **Scope reminder:** Both sample rules match path strings (`Postfix` on executable paths such as `/shred` or `/insmod`, and `Prefix` on `/var/opt/oka-protected/`). Renaming a binary, creating hardlinks outside the prefix, or modifying data via `rename`/`truncate` can bypass a single path hook. Use enforcement policies as targeted guardrails inside a VM boundary, not as a replacement for VM isolation.

Apply [`policies-enforce.yaml`](tetragon-runtime-security/policies-enforce.yaml) and patch `$AUDIT` with [`enable-enforcement.patch.json`](tetragon-runtime-security/enable-enforcement.patch.json) (which verifies `initContainers[0].name == "tetragon"` before mounting `40-enforce-destructive.yaml`). Note that because `$WORK/enforce.yaml` is rendered from `$AUDIT`, it also sets `spec.replicas` back to `1` if you scaled to `2` in Step 3:

```bash
kubectl apply -n "$NS" -f policies-enforce.yaml
kubectl patch --local -f "$AUDIT" --type=json --patch-file=enable-enforcement.patch.json -o yaml > "$WORK/enforce.yaml" &&
  kubectl apply -n "$NS" -f "$WORK/enforce.yaml"
```

During a `SandboxSet` rolling update, old-revision Pods remain `Ready` while replacement Pods initialize, so selecting `.items[0]` by `$LABEL` alone can inspect an old 3-policy Pod. Wait until `status.observedGeneration` catches up and all desired replicas are on the new `status.updateRevision`, then select by `agents.kruise.io/template-hash=$REV`:

```bash
GEN=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.metadata.generation}')
DESIRED=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.spec.replicas}')
until [ "$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.status.observedGeneration}:{.status.replicas}:{.status.updatedAvailableReplicas}')" = "$GEN:$DESIRED:$DESIRED" ]; do
  sleep 3
done
REV=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.status.updateRevision}')
POD=$(kubectl get pods -n "$NS" -l "$LABEL,agents.kruise.io/template-hash=$REV" -o jsonpath='{.items[0].metadata.name}')
kubectl exec -n "$NS" "$POD" -c export-stdout -- wget -qO- http://127.0.0.1:2112/metrics | grep '^tetragon_tracingpolicy_loaded'

# 1. Test binary suffix Sigkill (copies harmless /bin/echo to /var/opt/oka-test/shred)
kubectl exec -n "$NS" "$POD" -c agent -- bash -c 'cp /bin/echo /var/opt/oka-test/shred && /var/opt/oka-test/shred demo; echo exit=$?'

# 2. Test protected directory Override (-EPERM synchronous denial)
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

Verify three outcomes:

1. `/var/opt/oka-test/shred` is killed (`exit=137`) without printing `demo`, and `export-stdout` logs `KPROBE_ACTION_SIGKILL` on `security_bprm_check`.
2. `rm /var/opt/oka-protected/keep.txt` fails with `Operation not permitted` (`exit=1`), `keep.txt` still contains `precious`, and `export-stdout` logs `KPROBE_ACTION_OVERRIDE` on `security_inode_unlink`.
3. If your guest kernel reports `fmodret: false` in `kubectl logs -n "$NS" "$POD" -c tetragon`, the `startupProbe` will hold the Pod in `Init:CrashLoopBackOff` rather than running with a broken policy—switch `action: Override` to `action: Sigkill` (or roll back to `$AUDIT`).

### Roll Back or Clean Up

Because `ConfigMap` `subPath` mounts do not hot-reload Tetragon policies in place, roll back declaratively by re-applying the saved `$AUDIT` manifest. Once replacement Pods report `3` enabled policies, remove the enforcement `ConfigMap` (note that already-claimed sandboxes continue running their previous template until recycled):

```bash
kubectl apply -n "$NS" -f "$AUDIT"
GEN=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.metadata.generation}')
DESIRED=$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.spec.replicas}')
until [ "$(kubectl get -n "$NS" sandboxset "$SET" -o jsonpath='{.status.observedGeneration}:{.status.replicas}:{.status.updatedAvailableReplicas}')" = "$GEN:$DESIRED:$DESIRED" ]; do
  sleep 3
done
kubectl delete -n "$NS" -f policies-enforce.yaml --ignore-not-found
```

To remove the entire test environment (export any logs you wish to retain first):

```bash
kubectl delete -n "$NS" sandboxset "$SET" --ignore-not-found
kubectl delete -n "$NS" -f policies-audit.yaml -f policies-enforce.yaml --ignore-not-found
kubectl delete namespace "$NS" --ignore-not-found
```

## Appendix: Virtual-Node Placement and Log Shipping Examples

On serverless virtual-node platforms where `DaemonSet`s cannot schedule and `RuntimeClass` is not exposed, you can adapt the same per-sandbox sidecar manifest with provider-specific placement patches and standard `stdout` collectors. The [`acs/`](tetragon-runtime-security/acs/) directory provides reference examples for Alibaba Cloud Agent Sandbox (Container Edition):

- **Virtual-node placement ([`acs/placement.patch.yaml`](tetragon-runtime-security/acs/placement.patch.yaml)):** Clears `runtimeClassName`, sets the `agent-sandbox` compute-class label, and constrains scheduling to `virtual-kubelet` nodes. When adapting this pattern to any virtual-node provider:
  - **Verify privilege policy on a live Pod:** Virtual-node providers commonly enforce `privileged: true` versus fine-grained `capabilities.add` rules during VM provisioning rather than in Kubernetes API admission; a successful `kubectl apply --dry-run=server` does not guarantee the sandbox will start.
  - **Verify guest kernel BPF features:** Check the `BPF detected features` line in `kubectl logs -n "$NS" "$POD" -c tetragon` (for example, `fmodret` and `signal`) to confirm which enforcement actions (`Override` versus `Sigkill`) the guest kernel supports. If an unsupported policy is mounted, the native sidecar `startupProbe` keeps the Pod in `Init` rather than starting an unprotected workload.
- **External `stdout` log collection ([`acs/sls-logconfig.yaml`](tetragon-runtime-security/acs/sls-logconfig.yaml)):** Reuse your cluster's existing `stdout` pipeline (such as Fluent Bit, Vector, or OpenTelemetry Collector) whenever possible. For clusters running the Alibaba Cloud Simple Log Service (SLS) log controller, [`acs/sls-logconfig.yaml`](tetragon-runtime-security/acs/sls-logconfig.yaml) provides an optional `AliyunLogConfig` collecting `export-stdout` JSON events (`kubectl apply -f acs/sls-logconfig.yaml`; update `K8sNamespaceRegex` if you change `$NS`). Query the destination logstore for your test marker together with Pod name and namespace metadata—a CRD status of `OK` or an increasing export byte counter alone does not confirm ingestion. Remove it with `kubectl delete -f acs/sls-logconfig.yaml` during cleanup.

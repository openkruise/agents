# Control HTTP requests in a running sandbox with OpenShell

A weekly reporting task can read one report. What happens when it follows
a link to the monthly report or tries to write back to the same service?
This example runs four requests in one OpenKruise Agents sandbox. The
OpenShell proxy applies [weekly.yaml](weekly.yaml) to each request. The
test compares the client response with the reports service's access log.

| Request in order | Client response | New origin entries |
| --- | --- | --- |
| `GET /reports/weekly` | 200, `weekly` | 1 |
| `GET /reports/monthly` | 403, `policy_denied` | 0 |
| `POST /reports/weekly` | 403, `policy_denied` | 0 |
| `GET /reports/weekly` again | 200, `weekly` | 1 |

The verifier uses `kubectl exec` to run curl with an explicit HTTP proxy
at `127.0.0.1:3128`. Curl stands in for the agent. The proxy cannot
identify executables, so the policy uses `/**` for all its clients.
It cannot control direct connections. Keep platform egress controls for
untrusted code.

The [proposal](../../docs/proposals/20261221-openshell-policy-governance.md)
describes how SandboxClaim and E2B allocate sandboxes. This walkthrough
uses SandboxClaim with `skipInitRuntime: true` because the template has
no agent-runtime. Neither allocation path calls OpenShell Prover.

## Prepare the proxy and policy

Run these commands in `examples/openshell` with Bash, `jq`, `shasum`,
`kubectl` and an [OpenShell checkout](https://github.com/ai-openshell/openshell/tree/cc422a58be8d32c3909c9ac1679cb73506bd102e).
The proxy uses two files. The renderer copies the Rego file from the
OpenShell checkout. You do not need to build OpenShell or run a gateway.

| Source | Read-only path in the proxy | Purpose |
| --- | --- | --- |
| OpenShell's [sandbox-policy.rego](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-supervisor-network/data/sandbox-policy.rego#L560-L570) | `/policy/sandbox-policy.rego` | Match the request against the configured rules. |
| This example's [weekly.yaml](weekly.yaml) | `/policy/data.yaml` | Grant `GET /reports/weekly` on the reports service. |

```bash
export OPENSHELL_ROOT=/path/to/openshell
git -C "$OPENSHELL_ROOT" rev-parse HEAD
# Expected revision: cc422a58be8d32c3909c9ac1679cb73506bd102e
work=$(mktemp -d)
bash render.sh --runtime-only "$OPENSHELL_ROOT" "$work/weekly"
```

In this mode [render.sh](render.sh) checks the SHA-256 digests of the
fixed weekly policy and Rego rules. It packages them in an immutable
ConfigMap. The [template](sandbox.yaml.tmpl) mounts it read-only in the
proxy. The renderer only writes local files. To compare a task policy
against a team boundary, see [Optional policy review](#optional-policy-review).

## Allocate and test the sandbox

Use a disposable Kubernetes 1.33+ test cluster with a Linux amd64 node,
the `cluster.local` DNS suffix, and the OpenKruise Agents SandboxSet,
SandboxClaim and Sandbox controllers. Allow the test Pod to resolve cluster
DNS and reach the reports Service on port 8080. You need permission to
create the resources, read Pod logs and run `kubectl exec`.

Check the current context. Use a **new** namespace named `openshell-reports`,
as both policies include the Service's full DNS name. Stop if the namespace
exists. Limit write access to the operator for the duration of the test.

```bash
kubectl config current-context
(
  set -e
  kubectl create namespace openshell-reports
  kubectl -n openshell-reports create -f origin.yaml
  kubectl -n openshell-reports wait --for=condition=Ready pod/reports --timeout=2m
  kubectl -n openshell-reports create -f "$work/weekly/policy.json"
  kubectl -n openshell-reports create -f "$work/weekly/sandbox.yaml"
  bash verify.sh "$work/weekly"
)
```

The set keeps zero warm replicas. The claim requests one sandbox on demand.
[verify.sh](verify.sh) waits for `claimedReplicas` to reach one because a
timeout can also produce `Completed`. It checks the stored files, follows the
Sandbox's Pod UID and checks the proxy's read-only volume mount. It then
sends four requests through the proxy and checks the response bodies and
the [origin](origin.yaml) log. Run it once per fresh namespace.

```text
/proc/1/status: uid/gid 65534, empty capabilities, no_new_privs, seccomp filter
/proc/self/status: uid/gid 65534, empty capabilities, no_new_privs, seccomp filter
Reporter root filesystem is read-only
GET /reports/weekly -> 200
GET /reports/monthly -> 403
POST /reports/weekly -> 403
GET /reports/weekly -> 200
Only the two weekly reads reached the origin.
```

For a timeout, inspect the claim's events. For an unexpected response,
check the origin log. Both denials must contain `policy_denied`. A
connection failure does not count.

```bash
kubectl -n openshell-reports describe sandboxclaim.agents.kruise.io weekly
kubectl -n openshell-reports logs reports
```

## Clean up

Delete only the disposable namespace you created for this run. Deleting
the claim alone leaves the allocated sandbox running.

```bash
kubectl delete namespace openshell-reports
```

## Process restrictions

Before sending requests, the verifier checks PID 1 and an exec process
in the reporter. It expects UID and GID 65534, five empty capability
sets, `NoNewPrivs: 1`, `Seccomp: 2` and a read-only root mount. A mismatch
stops the test. The container runtime applies these restrictions. The
verifier observes them after startup in a trusted image.

[RuntimeDefault](https://kubernetes.io/docs/tutorials/security/seccomp/)
varies by runtime. Filter mode does not identify the active rules. To
require an observed denial, append `--require-unshare-denial` to the
`verify.sh` command. It checks the pinned BusyBox applet's `unshare(0)`
call, which requests no new namespace. A missing applet or a successful
call fails this optional check.

The separate [Linux amd64 launcher](process/README.md) adds a seccomp
filter to the reporting task and its descendants. Independent exec
sessions keep the runtime baseline. The HTTP proxy makes the network
decisions in both experiments.

## Optional policy review

An operator or CI job can check the task policy against the team boundary
in [reports.yaml](reports.yaml) offline. Build [OpenShell Prover](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-prover-cli/README.md)
from the same checkout. Use a new output directory.

```bash
export PATH="$OPENSHELL_ROOT/target/debug:$PATH"
bash render.sh "$OPENSHELL_ROOT" "$work/reviewed"
jq '{result, coverage}' "$work/reviewed/proof.json"
```

Without `--runtime-only`, the renderer requires `within_boundary` and
coverage of `network_l4` and `network_rest`. A failed or missing prover
stops rendering. With the supplied files, both modes produce the same
`policy.json` and `sandbox.yaml`. The proof stays local.

Reverse the inputs to request both reads under a weekly-only boundary:

```bash
openshell-prover check reports.yaml --boundary weekly.yaml --output json
```

Expect exit code 1, `exceeds_boundary` and `GET /reports/monthly` as the
counterexample. This result explains the policy difference. The running
proxy decides whether each HTTP request may proceed.

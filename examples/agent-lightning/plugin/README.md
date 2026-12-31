# Agent Lightning OKA Rollout Controller Plugin

[Chinese](README-zh_CN.md)

This plugin maps [Agent Lightning](https://github.com/microsoft/agent-lightning) rollouts onto OpenKruise Agents sandboxes: each rollout "claims a sandbox -> injects environment variables -> starts the harness -> judges completion by exit code -> releases the sandbox". It talks to the Agent Lightning API gateway over HTTP and to sandboxes through the E2B-compatible SDK, and **does not modify any upstream Agent Lightning source**.

See the companion article [Running Agent Lightning Agent Training in a Sandbox](../README.md).

## Files

| File | Purpose |
|---|---|
| `oka_reconciler.py` | Controller main program: polls the gateway for queued rollouts and claims sandboxes concurrently |
| `agent_code/calc_agent.py` | Upstream calc_x example harness (AutoGen + MCP calculator), kept verbatim |
| `agent_code/eval_utils.py` | Upstream calc_x answer-comparison helper, kept verbatim |

## Prerequisites

- OpenKruise Agents installed and an agent pre-warmed pool deployed (SandboxSet with `agent-runtime`).
- The Agent Lightning gateway (agl-server) running; both the controller and the sandboxes can reach it.
- The controller is the trusted control side: the E2B admin key and gateway key stay in the controller process; **no real credentials are placed inside sandboxes**.

## Install

```bash
pip install e2b==2.50.0
```

## Environment Variables

| Variable | Required | Description |
|---|---|---|
| `E2B_DOMAIN` | yes | E2B protocol domain of your OpenKruise Agents deployment |
| `E2B_API_KEY` | yes | E2B admin API key (read from a cluster Secret; never put it in a sandbox) |
| `SSL_CERT_FILE` | yes | Merged CA bundle (system CA + sandbox ingress CA), otherwise the handshake reports UnknownIssuer |
| `AGL_KEY` | yes | Agent Lightning gateway bearer key |
| `AGL_GW_AGENT` | yes | Gateway URL reachable **from inside the sandbox** (not 127.0.0.1, which points to the sandbox itself) |
| `AGL_GW_LOCAL` | no | Gateway URL the controller itself uses (default `http://127.0.0.1:8181`) |
| `AGL_CODE_DIR` | no | Harness code directory (default `./agent_code`) |
| `AGL_PIP_INDEX` | no | PyPI index used to install harness deps in the sandbox (default `https://pypi.org/simple/`; set a mirror reachable from your cluster) |

## Run

```bash
export E2B_DOMAIN=<your-domain>
export E2B_API_KEY=$(cat /data/e2b_key)
export SSL_CERT_FILE=/data/e2b_ca_bundle.pem
export AGL_KEY=$(cat /data/agl_key)
export AGL_GW_AGENT=http://<gateway-address>:8181

python oka_reconciler.py --pool rl-agent --workers 8
```

`--workers` must match the pool capacity; `--once` processes the current queued batch then exits (for smoke tests).

## Design Notes

- **Concurrency matches pool capacity**: rollouts are processed concurrently with a thread pool. Serial processing makes rollouts queue past the trainer's `rollout_timeout_seconds`; timed-out samples get reward 0, the group loses variance, and the gradient collapses to zero.
- **Env injected through a file**: `create(envs=)` writes values verbatim into the Sandbox CR annotation, so the gateway key and task parameters are written to an env file via `files.write` (mode 600), not into annotations.
- **Completion by exit code**: long rollouts use `background=True` + `handle.wait()` to collect the exit code; the sandbox is long-lived and does not end when the command finishes.
- **Trajectory-level deadline + explicit release**: the deadline covers dep install plus harness run; on expiry the sandbox is killed; `finally` releases explicitly, including on failure paths.
- **PATH fix**: the root session of `commands.run` does not inherit the image venv on PATH; the harness spawns bare-name subprocesses (the MCP calculator uses `python`), so prepend `export PATH=/opt/venv/bin:$PATH`.
- **Execution evidence**: the run records the sandbox hostname and network IP (`SBX_HOST`/`SBX_IP`), proving the harness really executed inside the sandbox.

## References

- [Running Agent Lightning Agent Training in a Sandbox](../README.md)
- [OpenKruise Agents Architecture](https://openkruise.io/kruiseagents/architecture)
- [Agent Lightning repository](https://github.com/microsoft/agent-lightning)
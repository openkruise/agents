# openkruise-agent-sandbox

A terminal execution backend plugin for Hermes Agent. It puts **command execution, file tools, and code execution** into an [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) sandbox, while **Hermes memory, sessions, Skills, and model credentials stay on the host**.

Backend name: `openkruise_agent_sandbox`

Companion article: [Running Hermes Tool Execution in a Sandbox](../tools-in-sandbox.md) ([中文](../tools-in-sandbox-zh_CN.md)).

---

## Why Integrate This Way

Hermes uses a **spawn-per-call** execution model. Each command starts a new `bash -c`. The base class writes shell state (env / functions / aliases) to a snapshot file inside the sandbox and re-sources it before every command. The cwd comes back through a stdout marker.

No shell stays resident between commands, and nothing depends on a long-lived connection. The sandbox can therefore pause between two commands. What the host keeps is completely unaffected by the sandbox lifecycle: session history, long-term memory, self-evolution artifacts, and the model API key.

**The sandbox workspace does not survive a pause.** The `pauseStrategy: {type: Stop}` used by the companion article keeps only mounted volume data. The sandbox root filesystem, including workspace files and the shell snapshot, is rebuilt on resume. What carries across a pause is **the session and the sandbox identity**. Put work data you need to keep on a mounted volume.

---

## Prerequisites

1. **A SandboxSet (pre-warmed pool)** with `runtimes: [{name: agent-runtime}]` configured. Without it, the command and file APIs are all unavailable. You can use the manifest from [section 2.1](../tools-in-sandbox.md#21-deploying-via-sandboxset) of the companion article.
2. The image contains `/bin/bash`, `cp`/`mv`/`mkdir`, `python3` (needed by the code execution tool), and `tar`. Adding `git` and `ripgrep` is recommended.
3. The host resolves the sandbox-manager domain, and `E2B_DOMAIN` / `E2B_API_KEY` are in place. With a self-signed certificate, `SSL_CERT_FILE` must point to a **combined bundle** (system root certificates + sandbox CA; see the installation section below).
4. **Python 3.14**. Hermes declares `requires-python` as `>=3.11,<3.15`, but every core dependency carries a `python_version >= '3.14'` marker. On 3.11/3.12/3.13, `pip install` "succeeds" but installs none of the core dependencies, and you get an empty shell. The check is the N in `Resolved N packages` in the install log: 67 under 3.14, only 5 under 3.11.
5. Your Hermes version must include the terminal backend plugin extension point (`register_terminal_environment_provider`). **`hermes-agent` 0.19.0 on PyPI does not have this extension point.** Install from source or use a newer release.

---

## Installation

Install from the subdirectory of this repository:

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --yes-deps --enable
```

The part after `#` is the subdirectory path inside the repository. In production, add `--ref <40-char-commit-sha>` to pin a specific commit.

You can also put this directory into the plugin directory and enable it:

```bash
mkdir -p ~/.hermes/plugins
cp -r plugin ~/.hermes/plugins/openkruise-agent-sandbox
hermes plugins enable openkruise-agent-sandbox
```

Select it as the terminal backend and point it at the pre-warmed pool:

```bash
hermes config set terminal.backend openkruise_agent_sandbox
hermes config set plugins.isolation in_process
hermes config set terminal.oka_sandbox_template <your-sandbox-set-name>
```

**`plugins.isolation` must be `in_process`.** Under `host` isolation the environment object cannot cross the host boundary, and creation is rejected.

Credentials:

```bash
export E2B_DOMAIN=<sandbox-manager-domain>
# With a self-signed certificate, SSL_CERT_FILE must point to a combined bundle of "system root certificates + sandbox CA".
#    It must not point to the sandbox CA alone. Otherwise every public HTTPS request from Python fails certificate verification,
#    and Hermes PM reports CERTIFICATE_VERIFY_FAILED when it prepares dependencies.
# RHEL / CentOS family:
cat /etc/pki/tls/certs/ca-bundle.crt <sandbox-ca>.pem > /path/ca-combined.pem
# Debian / Ubuntu family:
# cat /etc/ssl/certs/ca-certificates.crt <sandbox-ca>.pem > /path/ca-combined.pem
export SSL_CERT_FILE=/path/ca-combined.pem
# Write E2B_API_KEY into the current profile's .env (permissions 600); do not put it only in the process environment
```

`E2B_API_KEY` is resolved per profile through `get_secret()`. With multiple profiles it never reads another account's key. In a single-profile deployment `get_secret()` still falls back to the process environment, so write the key into `$HERMES_HOME/.env` (permissions 600) instead of relying only on the environment. Use a Team key, not an admin key.

Verify:

```bash
hermes doctor | grep -i openkruise
#   ✓ OpenKruise Agents Sandbox backend (configured)
```

`configured` means the plugin is loaded and all three items are in place: the pool name, the domain, and the API key.

---

## Configuration Options

`terminal.*` in `config.yaml` takes precedence over environment variables of the same name.

| Config key | Environment variable | Default | Description |
|---|---|---|---|
| `terminal.oka_sandbox_template` | `OKA_SANDBOX_TEMPLATE` | **Required** | The SandboxSet name, not the image name |
| `terminal.oka_sandbox_user` | `OKA_SANDBOX_USER` | Empty (the SDK default identity) | The execution identity inside the sandbox, shared by commands and file operations. **It depends on the image**: the `code-interpreter` image allows only the non-root `user`. Setting `root` reports `fork/exec /bin/sh: operation not permitted` |
| `terminal.oka_sandbox_ttl` | `OKA_SANDBOX_TTL` | `3600` | Sandbox TTL, in seconds |
| `terminal.oka_sandbox_never_timeout` | `OKA_SANDBOX_NEVER_TIMEOUT` | `true` | `true` = the plugin drives the pause; `false` = the platform pauses automatically on TTL |
| `terminal.container_persistent` | — | `true` | `true` pauses the sandbox at idle cleanup; `false` destroys the sandbox |

The four `terminal.oka_sandbox_*` keys are already declared in `config_keys` in `plugin.yaml`.

### Who Drives the Pause

Both modes pass `lifecycle={"on_timeout":"pause", "auto_resume":True}`.

**`never_timeout=true` (default)**: the plugin sets the `never-timeout` annotation to turn off the platform idle timer, and `cleanup()` calls `pause()` itself. The next conversation turn wakes the sandbox automatically, and the sandbox identity carries over.
The cost: if `cleanup()` does not run (the process is force-killed), the sandbox is not reclaimed automatically. Hermes' own teardown passes `force_remove=True`, which this backend honors by calling `kill()`; outside that path, call `kill()` explicitly for batch or one-shot calls.

**`never_timeout=false`**: `cleanup()` only syncs files and then detaches. The platform pauses on TTL.
**`on_timeout` must be set to `pause` explicitly.** The API default is `kill`, which destroys the instance if you leave it unset.
**The 5-minute floor applies only to the countdown restarted after a resume.** The first creation uses the value you set. After a resume the countdown restarts from the resume time using `max(your setting, 300s)`; with the default `oka_sandbox_ttl` of 3600 that is resume time + 3600s.

### Wake-on-traffic

`auto_resume=True` attaches the gateway's wake-on-traffic rule. **It is not mutually exclusive with `never-timeout`**: after a manual `pause()`, sending `commands.run` directly without `connect()` still wakes the sandbox. The prerequisite is that the gateway has `enable-wake-on-traffic` turned on.

When an instance has just transitioned to paused, the underlying action may still be finishing. A wake request at that moment is quickly rejected by the gateway with 503. **The client must retry.**

`_ensure_sandbox_ready()` still calls `connect()` explicitly. This does not conflict with concurrent wake-on-traffic: the gateway merges concurrent requests into one resume.

---

## Implementation Notes

| Point | Approach | Reason |
|---|---|---|
| Execution primitives | Implement only `_run_bash()` + `cleanup()` and inherit `BaseEnvironment` | The base class already provides `execute()`, snapshot replay, the cwd marker, and `fetch_file()` |
| Process handle | Write your own `StreamingProcessHandle` | The handle shipped with Hermes writes to the pipe once, after the command ends. `TimeoutException` **carries no stdout/stderr itself**, so only writing each chunk to the pipe as it arrives keeps partial output on a timeout |
| login semantics | Wrap an inner `bash [-l] -c` | The SDK hardcodes `/bin/bash -l -c`, so the outer login cannot be turned off |
| stdin | Stage a temporary file + `chmod 600` + `exec 0<` | The version reported by the sandbox envd is below the SDK's native stdin threshold |
| File permissions | Run `chmod` after the write | `files.write` takes no mode argument. **The chmod identity must be the file's owner or root** |
| Sandbox reuse | `Sandbox.list(metadata={hermes_backend, hermes_task_id})` → `connect()` | Metadata filtering really works server-side, so no bookkeeping file on the host is needed |
| Sandbox gone | Recreate it and rerun `init_session()` | The platform may reclaim the sandbox |
| Idle cleanup | `sync_back()` → `pause()` or `kill()` | Sync the Skills and cache copies back to the host first |
| Cancellation | Kill only the process for this command | Stopping the whole sandbox costs one pause/resume and affects other commands |
| Module imports | Try `terminal_backends.*` first, then fall back to `tools.environments.*` | Hermes ships these modules under two layouts; both are supported |

**Credential boundary**: the model key and the E2B key both stay on the host. `strip_env_keys` unconditionally strips `E2B_API_KEY` / `E2B_ACCESS_TOKEN` / `E2B_ADMIN_KEY` from every subprocess.
**Do not pass any secret through `Sandbox.create(envs=...)`.** The value is persisted in plaintext into the Sandbox annotation `agents.kruise.io/init-runtime-request`, and anyone with `get sandbox` permission can read it. `commands.run(envs=...)` is not persisted to the Sandbox resource, but it is still visible inside the sandbox; keep secrets out of both.

Working copies of Skills and cache, plus credential files registered by a Skill or configured explicitly in config, are synced into the sandbox. **Credential files are uploaded only; they are never synced back.** Do not register credentials that do not need to be in the sandbox.

---

## Scope Trade-offs

### Single-tenant Only, Not Hosted Multi-tenant

Hermes hosted scopes support one Hermes serving N tenants, with one sandbox per tenant. This plugin **does not implement** them, for two reasons:

1. **It gives up the core features of Hermes.** Under a hosted scope, all `HOST_FEATURES` are turned off, including `builtin_memory`, `skills`, `session_recall`, and `delegation`. Long-term memory and self-evolution are exactly what set Hermes apart from other harnesses.
2. **There is no ready answer for the long-lived process surface.** The hosted interface requires `execute/cleanup/start_process/attach_process/stop_process/stop_idle` to all accept `scope=`, while the long-lived process surface depends on `exec_prefix()` returning a **local argv prefix**. The E2B-compatible surface has no local CLI.

### No Browser / computer_use / Bot Desktop in the First Release

These tools are **REFUSED outright for a backend that does not declare `supports_streams`**; they do not fall back to the host. Supporting them means implementing `exec_prefix()` and shipping desktop streaming components in the sandbox image.

### MCP stdio Servers Stay on the Host

This is an existing Hermes mechanism: `mcp_tool.py` uses `stdio_client` from the official MCP SDK to start a **local subprocess**, which does not go through the terminal env. So MCP tools do not follow into the sandbox.

### Two Kinds of Background

| Capability | Mechanism | This plugin |
|---|---|---|
| `terminal(background=true)` (the agent's background tasks) | `process_registry` uses nohup + a receipt file + `execute()` polling | It goes through `execute()` |
| `start_process` / `attach_process` / `stop_process` | Requires `exec_prefix()` to return a local argv prefix | **Unavailable**; raises `NotImplementedError` |

The latter is the shape used by desktop streaming and by running an MCP server inside the sandbox. A pure SDK backend has no argv prefix, and the built-in Daytona/Modal/Vercel backends do not provide one either.

---

## Two Usage Boundaries

**1. One sandbox per session.** The Hermes `task_id` is session-level (shaped like `session:agent:main:local:dm:local-<id>`), so each new session creates a sandbox. "One sandbox per user" holds only with a **stable session** (a long-lived gateway session carrying `X-Hermes-Session-Id`). `hermes chat --oneshot` creates a new one every time.
With `never_timeout=true`, **one-shot calls accumulate sandboxes that are not reclaimed automatically**. You must call `kill()` explicitly in batch or test scenarios.

**2. Shell state does not carry across environment objects.** Rebuilding the environment object after idle reclamation reinitializes the shell: cwd returns to home, and exports are cleared. This is existing Hermes semantics, and the built-in Daytona backend behaves the same way.

---

## Alternative Installation Path with Restricted Network

`hermes plugins enable` makes the PM prepare an isolated runtime, which downloads a managed CPython from github. **With restricted network, this step stalls for a long time or reports certificate errors**, and `enable` has no switch to skip dependency preparation.

Alternative path (when you have already installed the dependencies by hand):

```bash
# 1. Install the dependencies into the interpreter that runs Hermes
uv pip install --python <hermes-agent-dir>/.venv/bin/python "e2b==2.50.0"
# 2. Install the plugin body with --no-deps, then write the plugin into the enabled list (plugins.enabled in config.yaml)
hermes plugins install openkruise/agents#examples/hermes/plugin --no-deps
# 3. Verify
hermes doctor    # should show ✓ OpenKruise Agents Sandbox backend (configured)
```

**Caution:** This path **bypasses the PM's dependency preparation and consent flow**. Use it only in a controlled environment where you have confirmed the dependencies are satisfied.

---

## License

Apache-2.0

# dsh OKA Execution Backend Plugins

These two packages connect the command and file execution backends of [dsh (DeepSeek Harness)](https://github.com/deepseek-ai/deepseek-harness) to OpenKruise Agents sandboxes, using the E2B JS SDK `2.50.0` underneath.

For the full deployment and usage steps, see [Running DeepSeek Harness Tool Execution in a Sandbox](../README.md).

## Packages

| Package | Seam implemented | Description |
|---|---|---|
| `subprocess-oka` | `ctx.subprocess` | Commands execute inside the sandbox. One-shot exec semantics; `cwd` and `envs` are passed explicitly on every call |
| `fs-oka` | `ctx.fs` | File operations land in the sandbox. **Shares the same sandbox instance** with `subprocess-oka` |

The two packages must be installed together and enabled together. Replacing only one creates a split where "commands are in the sandbox, files are on the host", which shows up as a task hanging rather than erroring.

## Installation

```bash
dsh plugin --profile <profile-name> add -w \
  'github:openkruise/agents#path:examples/dsh/plugin/subprocess-oka' \
  'github:openkruise/agents#path:examples/dsh/plugin/fs-oka'
```

`dsh plugin` passes arguments through to pnpm verbatim. The profile is the pnpm workspace root, so `add` must carry `-w`.

## Configuration

Configure in the profile's `cordis.patch.yml`:

```yaml
- insert:
    - id: subprocess-oka
      name: "@deepseek-ai/dsh-subprocess-oka"
      config:
        template: dsh-sbs
    - id: fs-oka
      name: "@deepseek-ai/dsh-fs-oka"
      config:
        workspaceRoot: /opt/data/work
```

### subprocess-oka

| Key | Default | Description |
|---|---|---|
| `template` | `dsh-sbs` | The pre-warmed pool (SandboxSet) name |
| `sandboxId` | None | If given, `connect` reuses that sandbox instead of creating a new one |
| `keepSandbox` | `false` | When `true`, the sandbox is not released at session end, which is convenient for gathering evidence or reuse; **it must be explicitly killed when done** |
| `heartbeatFile` | None | If given, the file is touched before and after every command so the pool probe can judge busy/idle; the wake-on-traffic rule is attached as well |

The sandbox connects to sandbox-manager through the `E2B_DOMAIN` and `E2B_API_KEY` environment variables. Claims carry `e2b.agents.kruise.io/never-timeout: "true"`, and release at session end is handled by the `ctx.effect` hook.

### fs-oka

| Key | Default | Description |
|---|---|---|
| `workspaceRoot` | `/tmp` | The default workspace inside the sandbox. Relative paths are resolved against it; **it must point to a directory that really exists inside the sandbox and is writable by the exec identity** |

Implements `stat`/`lstat`/`readText`/`readBytes`/`readByteRange`/`listDir`/`writeText`/`editText`/`patchText`/`deleteFile`/`moveFile`. `writeText`/`editText`/`patchText`/`deleteFile` support the `expected.version` version guard and throw `FS_STALE_VERSION` on conflict; `createIfAbsent` throws `FS_ALREADY_EXISTS` when the target already exists.

## Implementation Scope

- Covers `bash` and the file read/write, edit, patch, move, and delete tools. `spawnTerminal` is outside this provider's implementation scope; dsh's default headless profile does not register the terminal tool, so the default integration is unaffected.
- Search tools require `ripgrep` inside the image; preinstall it as needed when building the execution environment image.
- This provider is not confining: the sandbox itself is the isolation boundary, and the `sandboxPolicy` parameter is ignored.
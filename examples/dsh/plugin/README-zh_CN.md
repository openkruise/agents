# dsh OKA 执行后端插件

这两个包把 [dsh（DeepSeek Harness）](https://github.com/deepseek-ai/deepseek-harness) 的命令与文件执行后端接到 OpenKruise Agents 沙箱，底层使用 E2B JS SDK `2.50.0`。

完整部署与使用步骤见 [运行 dsh 工具执行沙箱](../README-zh_CN.md)。

## 包

| 包 | 实现的接缝 | 说明 |
|---|---|---|
| `subprocess-oka` | `ctx.subprocess` | 命令在沙箱内执行。一次性 exec 语义，每次调用显式传 `cwd` 与 `envs` |
| `fs-oka` | `ctx.fs` | 文件操作落沙箱。与 `subprocess-oka` **共用同一个沙箱实例** |

两个包必须一起装、一起启用。只替换其一会造成「命令在沙箱、文件在宿主机」的撕裂，表现为任务挂起而不是报错。

## 安装

```bash
dsh plugin --profile <profile名> add -w \
  'github:openkruise/agents#path:examples/dsh/plugin/subprocess-oka' \
  'github:openkruise/agents#path:examples/dsh/plugin/fs-oka'
```

`dsh plugin` 把参数原样转给 pnpm。profile 是 pnpm workspace 根，`add` 必须带 `-w`。

## 配置

在 profile 的 `cordis.patch.yml` 里配置：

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

| 键 | 默认 | 说明 |
|---|---|---|
| `template` | `dsh-sbs` | 预热池（SandboxSet）名 |
| `sandboxId` | 无 | 给定则 `connect` 复用该沙箱，而不是新建 |
| `keepSandbox` | `false` | `true` 时会话结束不释放沙箱，便于取证或复用；**用完须显式 kill** |
| `heartbeatFile` | 无 | 给定则每次命令前后 touch 该文件，供池探针判定忙闲；同时挂载流量唤醒规则 |

沙箱通过环境变量 `E2B_DOMAIN` 与 `E2B_API_KEY` 连接 sandbox-manager。认领时带 `e2b.agents.kruise.io/never-timeout: "true"`，会话结束由 `ctx.effect` 钩子释放。

### fs-oka

| 键 | 默认 | 说明 |
|---|---|---|
| `workspaceRoot` | `/tmp` | 沙箱内默认工作区。相对路径按它解析，**必须指向沙箱内真实存在且对执行身份可写的目录** |

实现了 `stat`/`lstat`/`readText`/`readBytes`/`readByteRange`/`listDir`/`writeText`/`editText`/`patchText`/`deleteFile`/`moveFile`。`writeText`/`editText`/`patchText`/`deleteFile` 支持 `expected.version` 版本守卫，冲突抛 `FS_STALE_VERSION`；`createIfAbsent` 撞已存在抛 `FS_ALREADY_EXISTS`。

## 实现范围

- 覆盖 `bash` 与文件读写、编辑、patch、移动、删除工具。`spawnTerminal` 不在本 provider 的实现范围内；dsh 默认 headless profile 不注册 terminal 工具，默认接入不受影响。
- 搜索类工具需要镜像内有 `ripgrep`，构建执行环境镜像时按需预装。
- 本 provider 非 confining：沙箱本身即隔离边界，`sandboxPolicy` 参数被忽略。
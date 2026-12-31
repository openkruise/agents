# openkruise-agent-sandbox

Hermes Agent 的终端执行后端插件：把**命令执行、文件工具、代码执行**放进 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 沙箱，而 Hermes 的**记忆、会话、Skills 与模型凭据留在宿主**。

backend 名：`openkruise_agent_sandbox`

配套文章：[运行 Hermes 工具执行沙箱](../tools-in-sandbox-zh_CN.md)（[English](../tools-in-sandbox.md)）。

---

## 为什么这样接

Hermes 的执行抽象是 **spawn-per-call**：每条命令新起一个 `bash -c`，shell 状态（env / 函数 / 别名）由基类写成沙箱内的快照文件，每条命令前 re-source，cwd 靠 stdout marker 回传。

命令之间没有常驻 shell，也不依赖长连接，所以沙箱可以在两条命令之间休眠。宿主侧保留的东西因此完全不受沙箱生命周期影响：会话历史、长期记忆、自我进化产物、模型 API key。

🔴 **沙箱工作区不跨休眠保留**。配套文章使用的 `pauseStrategy: {type: Stop}` 只保留挂载卷数据，沙箱根文件系统（含工作区文件与 shell 快照）在唤醒时重建。跨休眠续接的是**会话与沙箱身份**。需要保留的工作数据请落挂载卷。

---

## 前置

1. **一个 SandboxSet（预热池）**，必须配 `runtimes: [{name: agent-runtime}]`——否则命令与文件 API 全不可用。可直接用配套文章 [2.1 节](../tools-in-sandbox-zh_CN.md#21-通过-sandboxset-部署)的清单。
2. 镜像含 `/bin/bash`、`cp`/`mv`/`mkdir`、`python3`（代码执行工具需要）、`tar`；建议再带 `git` 与 `ripgrep`。
3. 宿主机能解析 sandbox-manager 域名，且 `E2B_DOMAIN` / `E2B_API_KEY` 就位。自签证书需 `SSL_CERT_FILE` 指向**合并 bundle**（系统根证书 + 沙箱 CA，见下方安装节）。
4. **Python 3.14**。Hermes 的 `requires-python` 虽写 `>=3.11,<3.15`，但核心依赖全部带 `python_version >= '3.14'` 标记——在 3.11/3.12/3.13 上 `pip install` 会「成功」但一个核心依赖都不装，得到空壳。判据是安装日志里 `Resolved N packages` 的 N（3.14 下为 67，3.11 下只有 5）。
5. Hermes 版本需含 terminal backend 插件扩展点（`register_terminal_environment_provider`）。**PyPI 上的 `hermes-agent` 0.19.0 没有该扩展点**，需源码安装或较新的 release。

---

## 安装

从本仓库子目录安装：

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --yes-deps --enable
```

`#` 后面是仓库内的子目录路径。生产环境加 `--ref <40位commit SHA>` 锁到具体提交。

也可以直接把本目录放进插件目录后启用：

```bash
mkdir -p ~/.hermes/plugins
cp -r plugin ~/.hermes/plugins/openkruise-agent-sandbox
hermes plugins enable openkruise-agent-sandbox
```

选为终端后端并指向预热池：

```bash
hermes config set terminal.backend openkruise_agent_sandbox
hermes config set plugins.isolation in_process
hermes config set terminal.oka_sandbox_template <你的 SandboxSet 名>
```

🔴 `plugins.isolation` 必须是 `in_process`。`host` 隔离下环境对象无法跨宿主边界，创建会被拒绝。

凭据：

```bash
export E2B_DOMAIN=<sandbox-manager 域名>
# 🔴 自签证书时，SSL_CERT_FILE 必须指向「系统根证书 + 沙箱 CA」的合并 bundle，
#    不能只指向沙箱 CA —— 否则 Python 访问公网 HTTPS 全部证书校验失败，
#    Hermes PM 准备依赖时会报 CERTIFICATE_VERIFY_FAILED。
# RHEL / CentOS 系：
cat /etc/pki/tls/certs/ca-bundle.crt <沙箱CA>.pem > /path/ca-combined.pem
# Debian / Ubuntu 系：
# cat /etc/ssl/certs/ca-certificates.crt <沙箱CA>.pem > /path/ca-combined.pem
export SSL_CERT_FILE=/path/ca-combined.pem
# E2B_API_KEY 写进当前 profile 的 .env（权限 600），不要只放进程环境
```

`E2B_API_KEY` 经 `get_secret()` 按 profile 解析。多 profile 下不会读到别的账号的 key；单 profile 部署时 `get_secret()` 仍会回落进程环境变量，所以要把 key 写进 `$HERMES_HOME/.env`（权限 600），别只放进程环境。建议用 Team key，不用 admin key。

核对：

```bash
hermes doctor | grep -i openkruise
#   ✓ OpenKruise Agents Sandbox backend (configured)
```

`configured` 表示插件已加载，且池名、域名与 API Key 三项都已就位。

---

## 配置项

`config.yaml` 的 `terminal.*` 优先于同名环境变量。

| config 键 | 环境变量 | 默认 | 说明 |
|---|---|---|---|
| `terminal.oka_sandbox_template` | `OKA_SANDBOX_TEMPLATE` | **必填** | SandboxSet 名（不是镜像名） |
| `terminal.oka_sandbox_user` | `OKA_SANDBOX_USER` | 空（SDK 默认身份） | 沙箱内执行身份，命令与文件操作共用。**取决于镜像**：`code-interpreter` 镜像只允许非 root 的 `user`，填 `root` 会报 `fork/exec /bin/sh: operation not permitted` |
| `terminal.oka_sandbox_ttl` | `OKA_SANDBOX_TTL` | `3600` | 沙箱 TTL，秒 |
| `terminal.oka_sandbox_never_timeout` | `OKA_SANDBOX_NEVER_TIMEOUT` | `true` | `true`=插件驱动休眠；`false`=平台按 TTL 自动休眠 |
| `terminal.container_persistent` | — | `true` | `true` 时空闲收尾休眠沙箱，`false` 时销毁沙箱 |

四个 `terminal.oka_sandbox_*` 键已在 `plugin.yaml` 的 `config_keys` 中声明。

### 休眠由谁驱动

两种模式都传 `lifecycle={"on_timeout":"pause", "auto_resume":True}`。

**`never_timeout=true`（默认）**：设 `never-timeout` 注解关掉平台空闲计时器，由 `cleanup()` 主动 `pause()`。下次对话自动唤醒，沙箱身份续接。
代价：`cleanup()` 若未能执行（进程被强杀），沙箱不会自动回收。Hermes 自身的 teardown 会传 `force_remove=True`，本后端据此走 `kill()`；该路径之外的批量或一次性调用仍须显式 `kill()`。

**`never_timeout=false`**：`cleanup()` 只同步文件后脱开，由平台按 TTL 休眠。
🔴 `on_timeout` 必须显式设 `pause`——API 默认是 `kill`，不设会销毁实例。
🔴 **5 分钟下限只作用于唤醒后重新计时的倒计时**。首次创建按设定值生效；唤醒后倒计时从唤醒时刻按 `max(设定值, 300s)` 重新计时——默认 `oka_sandbox_ttl` 为 3600 时是唤醒时刻 + 3600s。

### 流量唤醒

`auto_resume=True` 挂载 gateway 的流量唤醒规则，**与 `never-timeout` 不互斥**：手动 `pause()` 后不 `connect()` 直接发 `commands.run` 也能唤醒。前提是 gateway 开了 `enable-wake-on-traffic`。

🔴 实例刚转为休眠时底层动作可能仍在收尾，此时唤醒请求会被网关快速拒绝并返回 503，**客户端必须带重试**。

`_ensure_sandbox_ready()` 仍显式 `connect()`，与流量唤醒并发不冲突——gateway 把并发请求合并到同一次 resume。

---

## 实现要点

| 点 | 做法 | 原因 |
|---|---|---|
| 执行原语 | 只实现 `_run_bash()` + `cleanup()`，继承 `BaseEnvironment` | 基类已提供 `execute()`、快照重放、cwd marker、`fetch_file()` |
| 进程句柄 | 自写 `StreamingProcessHandle` | Hermes 自带的句柄只在命令结束后一次性写管道；而 `TimeoutException` **本身不携带 stdout/stderr**，所以只有在 chunk 到达时就写进管道，超时才留得下部分输出 |
| login 语义 | 内层再包一层 `bash [-l] -c` | SDK 硬编码 `/bin/bash -l -c`，无法关闭外层 login |
| stdin | 落临时文件 + `chmod 600` + `exec 0<` | 沙箱 envd 报告的版本低于 SDK 原生 stdin 门槛 |
| 文件权限 | write 后补 `chmod` | `files.write` 无 mode 参数。**chmod 身份必须是文件属主或 root** |
| 沙箱复用 | `Sandbox.list(metadata={hermes_backend, hermes_task_id})` → `connect()` | metadata 过滤服务端真生效，不需要宿主簿记文件 |
| 沙箱消失 | 重建 + 重跑 `init_session()` | 平台可能回收沙箱 |
| 空闲收尾 | `sync_back()` → `pause()` 或 `kill()` | 先把技能与缓存副本同步回宿主 |
| 取消 | 只 kill 这条命令的进程 | 停整个沙箱要付一次 pause/resume，且波及其他命令 |
| 模块导入 | 先试 `terminal_backends.*`，回落 `tools.environments.*` | Hermes 有两种模块布局，两种都支持 |

**凭据边界**：模型 key 与 E2B key 都在宿主。`strip_env_keys` 无条件从每个子进程剥离 `E2B_API_KEY` / `E2B_ACCESS_TOKEN` / `E2B_ADMIN_KEY`。
🔴 **不要用 `Sandbox.create(envs=...)` 传任何密钥**——该值会明文持久化进沙箱注解 `agents.kruise.io/init-runtime-request`，有 `get sandbox` 权限即可读。`commands.run(envs=...)` 不落沙箱资源，但在沙箱内仍可见，两者都不要放密钥。

技能与 cache 的工作副本、以及技能注册或 config 显式配置的凭据文件会同步进沙箱，**凭据文件只上传、不回传**。不需要进沙箱的凭据就不要注册。

---

## 范围取舍

### 只做单租户，不做 hosted 多租户

Hermes 的 hosted scopes 支持「一个 Hermes 服务 N 个租户，每人一个沙箱」。本插件**不实现**，两个原因：

1. **会牺牲 Hermes 的核心特性。** hosted scope 下 `HOST_FEATURES` 全部关闭，包括 `builtin_memory`、`skills`、`session_recall`、`delegation`。长期记忆与自我进化正是 Hermes 区别于其他 harness 的地方。
2. **长驻进程面没有现成解。** hosted 接口要求 `execute/cleanup/start_process/attach_process/stop_process/stop_idle` 全部接受 `scope=`，而长驻进程面依赖 `exec_prefix()` 返回一个**本地 argv 前缀**。E2B 兼容面没有本地 CLI。

### 首版不做浏览器 / computer_use / Bot Desktop

这些工具对**未声明 `supports_streams` 的后端直接 REFUSED**，不是回落宿主。要支持就得实现 `exec_prefix()` 并让沙箱镜像带上桌面串流组件。

### MCP stdio 服务器仍在宿主

这是 Hermes 的既有机制：`mcp_tool.py` 用官方 MCP SDK 的 `stdio_client` 起**本地子进程**，不经 terminal env。所以 MCP 工具不会跟随进沙箱。

### 两种「后台」要分清

| 能力 | 机制 | 本插件 |
|---|---|---|
| `terminal(background=true)`（agent 的后台任务） | `process_registry` 用 nohup + 回执文件 + `execute()` 轮询 | 走的就是 `execute()` |
| `start_process` / `attach_process` / `stop_process` | 需要 `exec_prefix()` 返回本地 argv 前缀 | **不可用**，抛 `NotImplementedError` |

后者是桌面串流与「MCP server 跑在沙箱内」用的形状。纯 SDK 后端没有 argv 前缀，内置 Daytona/Modal/Vercel 后端同样不提供它。

---

## 两条使用边界

**① 每个会话一个沙箱。** Hermes 的 `task_id` 是会话级的（形如 `session:agent:main:local:dm:local-<id>`），所以每个新会话建一个沙箱。「一个用户一个沙箱」只在**稳定 session**（gateway 长会话带 `X-Hermes-Session-Id`）下成立；`hermes chat --oneshot` 每次新建。
🔴 配合 `never_timeout=true`，**一次性调用会累积沙箱且不自动回收**。批量或测试场景必须显式 `kill()`。

**② shell 状态不跨环境对象续接。** 空闲回收后重建环境对象会重新初始化 shell（cwd 回 home、export 清空）。这是 Hermes 既有语义，内置 Daytona 相同。

---

## 网络受限时的安装替代路径

`hermes plugins enable` 会让 PM 准备一个隔离 runtime，期间要从 github 下载托管 CPython。**网络受限时这一步会长时间卡住或报证书错误**，且 `enable` 没有跳过依赖准备的开关。

替代路径（依赖已手动装好时）：

```bash
# 1. 先把依赖装进 Hermes 所在的解释器
uv pip install --python <hermes-agent 目录>/.venv/bin/python "e2b==2.50.0"
# 2. 用 --no-deps 装插件本体，再直接把插件写进启用列表（config.yaml 的 plugins.enabled）
hermes plugins install openkruise/agents#examples/hermes/plugin --no-deps
# 3. 核对
hermes doctor    # 应显示 ✓ OpenKruise Agents Sandbox backend (configured)
```

⚠️ 这条路径**绕过了 PM 的依赖准备与 consent 流程**，只适合依赖已确认满足的受控环境。

---

## 许可

Apache-2.0

# Agent Lightning OKA Rollout 控制器插件

[English](README.md)

本插件把 [Agent Lightning](https://github.com/microsoft/agent-lightning) 的 rollout 映射到 OpenKruise Agents 沙箱执行：每个 rollout「领用一个沙箱 → 注入环境变量 → 启动 harness → 按退出码判定完成 → 释放沙箱」。它经 HTTP 对接 Agent Lightning 网关、经 E2B 兼容 SDK 操作沙箱，**不修改任何上游 Agent Lightning 源码**。

配套文章见上级目录 [运行 Agent Lightning 智能体训练沙箱](../README-zh_CN.md)。

## 文件

| 文件 | 用途 |
|---|---|
| `oka_reconciler.py` | 控制器主程序：轮询网关排队 rollout，并发领沙箱执行 |
| `agent_code/calc_agent.py` | 上游 calc_x 示例 harness（AutoGen + MCP 计算器），原样保留 |
| `agent_code/eval_utils.py` | 上游 calc_x 答案比对工具，原样保留 |

## 前置

- 已安装 OpenKruise Agents 并部署智能体预热池（SandboxSet，含 `agent-runtime`）。
- Agent Lightning 网关（agl-server）已运行，控制器可达网关、沙箱也可达网关。
- 控制器是可信控制侧：E2B 管理 key 与网关 key 留在控制器进程，**沙箱内不放真实凭据**。

## 安装

```bash
pip install e2b==2.50.0
```

## 环境变量

| 变量 | 必需 | 说明 |
|---|---|---|
| `E2B_DOMAIN` | 是 | OpenKruise Agents 的 E2B 协议域名 |
| `E2B_API_KEY` | 是 | E2B 管理 API Key（从集群 Secret 读入，不进沙箱） |
| `SSL_CERT_FILE` | 是 | 合并 CA bundle（系统 CA + 沙箱入口 CA），否则握手报 UnknownIssuer |
| `AGL_KEY` | 是 | Agent Lightning 网关 bearer key |
| `AGL_GW_AGENT` | 是 | **沙箱内可达**的网关地址（不能用 127.0.0.1，沙箱内它指向沙箱自己） |
| `AGL_GW_LOCAL` | 否 | 控制器自己调网关的地址（默认 `http://127.0.0.1:8181`） |
| `AGL_CODE_DIR` | 否 | harness 代码目录（默认 `./agent_code`） |
| `AGL_PIP_INDEX` | 否 | 沙箱内装依赖的 PyPI 源（默认 `https://pypi.org/simple/`，按集群可达镜像填写） |

## 运行

```bash
export E2B_DOMAIN=<你的域名>
export E2B_API_KEY=$(cat /data/e2b_key)
export SSL_CERT_FILE=/data/e2b_ca_bundle.pem
export AGL_KEY=$(cat /data/agl_key)
export AGL_GW_AGENT=http://<网关地址>:8181

python oka_reconciler.py --pool rl-agent --workers 8
```

`--workers` 须匹配预热池容量；`--once` 处理当前排队批次后退出（冒烟用）。

## 设计要点

- **并发匹配池容量**：用线程池并发处理 rollout。串行会让 rollout 排队等待超过训练器的 `rollout_timeout_seconds`，超时样本被填奖励 0，组内失去差异、梯度归零。
- **环境变量经文件注入**：`create(envs=)` 会明文写入沙箱 CR 注解，故网关 key 与任务参数经 `files.write` 写环境文件（600 权限），不进注解。
- **退出码判完成**：长 rollout 用 `background=True` + `handle.wait()` 收退出码；沙箱长驻，命令跑完不会自己结束。
- **轨迹级总时限 + 显式释放**：deadline 覆盖装依赖与执行全过程，到点 kill 沙箱；`finally` 显式释放，失败路径同样释放。
- **补 PATH**：`commands.run` 的 root 会话 PATH 不含镜像 venv，harness 的裸命令名子进程（MCP 计算器用 `python`）须显式 `export PATH=/opt/venv/bin:$PATH`。
- **执行反证**：运行时记录沙箱主机名与网段 IP（`SBX_HOST`/`SBX_IP`），证明 harness 真在沙箱内执行。

## 参考

- [运行 Agent Lightning 智能体训练沙箱](../README-zh_CN.md)
- [OpenKruise Agents 架构](https://openkruise.io/zh/kruiseagents/architecture)
- [Agent Lightning 仓库](https://github.com/microsoft/agent-lightning)
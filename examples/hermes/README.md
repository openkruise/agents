# Hermes Agent

[Hermes Agent](https://github.com/NousResearch/hermes-agent) is an open-source AI agent harness from Nous Research. It provides unified model access, tool calling, code execution, session memory and scheduled tasks, and ships an OpenAI-compatible API service.

This directory shows two ways to run Hermes on [OpenKruise Agents](https://openkruise.io/kruiseagents/core-concept) sandboxes. They differ in **what runs inside the sandbox**:

| Example | Inside the sandbox | On the host | Best for |
|---|---|---|---|
| [AgentInSandbox](./agent-in-sandbox.md) | The whole agent: sessions, memory, skills, tool execution | Acts as a client | Delivering the agent itself as a service, one isolated instance per user |
| [ToolsInSandbox](./tools-in-sandbox.md) | Tool execution only: commands, files, code | Runs the agent, stores sessions, memory, skills and model credentials | Giving a local assistant an isolated, pausable execution environment |

The two approaches can coexist.

## Documentation

| Language | AgentInSandbox | ToolsInSandbox |
|---|---|---|
| English | [Running Hermes Agent Sandbox](./agent-in-sandbox.md) | [Running Hermes Tool Execution in a Sandbox](./tools-in-sandbox.md) |
| 中文 | [运行 Hermes Agent 沙箱](./agent-in-sandbox-zh_CN.md) | [运行 Hermes 工具执行沙箱](./tools-in-sandbox-zh_CN.md) |

## Execution backend plugin

[`plugin/`](./plugin/) contains `openkruise-agent-sandbox`, the Hermes execution backend plugin used by ToolsInSandbox. Install it directly from this repository subdirectory:

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --yes-deps --enable
```

Plugin documentation: [English](./plugin/README.md) · [中文](./plugin/README-zh_CN.md)

## Related documentation

- [OpenKruise Agents core concepts](https://openkruise.io/kruiseagents/core-concept)
- [Installation](https://openkruise.io/kruiseagents/installation)
- [Pausing and Resuming](https://openkruise.io/kruiseagents/user-manuals/pause-resume)
- [Automatic Pause and Resume](https://openkruise.io/kruiseagents/user-manuals/auto-pause-resume)
- [Volume Claim Templates](https://openkruise.io/kruiseagents/user-manuals/volume-claim-template)

---

# Hermes Agent（中文）

[Hermes Agent](https://github.com/NousResearch/hermes-agent) 是 Nous Research 开源的 AI Agent 运行框架（Agent Harness），提供统一的模型接入、工具调用、代码执行、会话记忆管理与定时任务能力，并自带一个 OpenAI 兼容的 API 服务。

本目录给出两种把 Hermes 部署到 [OpenKruise Agents](https://openkruise.io/zh/kruiseagents/core-concept) 沙箱的方式，按**沙箱里跑什么**区分：

| 示例 | 沙箱内 | 宿主机 | 适合 |
|---|---|---|---|
| [AgentInSandbox](./agent-in-sandbox-zh_CN.md) | 整个 Agent：会话、记忆、技能、工具执行 | 作为客户端 | 把 Agent 本身作为服务交付，每个用户一个独立实例 |
| [ToolsInSandbox](./tools-in-sandbox-zh_CN.md) | 只有工具执行：命令、文件、代码 | 部署 Agent 本体，存储会话、记忆、技能、模型凭据 | 给本地助理配一个隔离、可休眠的执行环境 |

两条路线可以并存。

## 文档

| 语言 | AgentInSandbox | ToolsInSandbox |
|---|---|---|
| 中文 | [运行 Hermes Agent 沙箱](./agent-in-sandbox-zh_CN.md) | [运行 Hermes 工具执行沙箱](./tools-in-sandbox-zh_CN.md) |
| English | [Running Hermes Agent Sandbox](./agent-in-sandbox.md) | [Running Hermes Tool Execution in a Sandbox](./tools-in-sandbox.md) |

## 执行后端插件

[`plugin/`](./plugin/) 是 ToolsInSandbox 用到的 Hermes 执行后端插件 `openkruise-agent-sandbox`，可随 `hermes plugins install` 直接从本仓库子目录安装：

```bash
hermes plugins install openkruise/agents#examples/hermes/plugin --yes-deps --enable
```

插件说明：[English](./plugin/README.md) · [中文](./plugin/README-zh_CN.md)

## 相关文档

- [OpenKruise Agents 核心概念](https://openkruise.io/zh/kruiseagents/core-concept)
- [安装](https://openkruise.io/zh/kruiseagents/installation)
- [休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/pause-resume)
- [自动休眠与唤醒](https://openkruise.io/zh/kruiseagents/user-manuals/auto-pause-resume)
- [存储管理](https://openkruise.io/zh/kruiseagents/user-manuals/volume-claim-template)

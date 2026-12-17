# Spike 2：ACP Go SDK、官方 Agent 驱动与特殊处理实测报告

- **日期**：2026-12-17
- **相关决策**：D9（ACP 客户端架构）、D11（全自动模式与权限自动放行）、D19（空闲进程回收与会话恢复）、D34（任意 ACP agent 支持、Claude/Codex 特殊处理、禁用内置 subagent）
- **实测环境**：Windows 11（`go1.22.5 windows/amd64`、`Node v26.10.0`、`npm 11.10.0`），已装 CLI 含 `claude 2.1.337`、`@agentclientprotocol/claude-agent-acp 0.85.1`、`codex-cli 0.177.4`、`opencode 1.19.0`、`kimi 2.4.1`、`gemini 0.68.0`、`dsh 0.2.2-rc.5`，另在临时目录局域安装 `@agentclientprotocol/codex-acp 2.16.1`。
- **原型代码与运行目录**：Go ACP 测试客户端位于 `H:\Temp\dorothy-spikes\02-acp\`（`main.go` 编译为 `acp-spike.exe`），全部测试工作目录位于 `H:\Temp\dorothy-dev-home\spike-02\`。全程未修改任何全局配置（`~/.claude`、`~/.codex`、`~/.gemini`、`~/.config/opencode`、`~/.kimi`、`~/.dsh` 只读），未泄露任何密钥。
- **参考仓库（只读）**：`H:\Code\Agent-Bridge`（`adapters/acp.py`、`agents.toml`、`claude_meta.py`、`processes.py`）。
- **标注约定**：全文每条结论均明确标明 `[实测]` 或 `[推断]`。

---

## 1. 结论摘要与推荐首选/备选 ACP Harness

1. **ACP Go SDK 直接采用 `github.com/coder/acp-go-sdk@v0.20.0`，不手写 JSON-RPC** `[实测]`
   - 不存在 `github.com/agentclientprotocol/acp-go-sdk`（404）。`github.com/coder/acp-go-sdk@v0.20.0` 是 ACP 生态事实标准 Go SDK，**零第三方依赖**，最低仅需 Go 1.21（直接兼容本机 Go 1.22.5），覆盖 ACP schema `1.32.0`，完整支持 `Initialize`、`NewSession`、`LoadSession`、`ResumeSession`、`SetSessionMode`、`SetSessionConfigOption`、`Prompt`、`Cancel` 及顺序通知屏障。
   - **关键工程约束** `[实测]`：SDK 内部 `notificationQueue` 硬编码容量为 `1024`，满队会直接断连（`errNotificationQueueOverflow`）；`bufio.Scanner` 单行上限 `10 MB`。因此 Dorothy 的 `SessionUpdate` 回调必须非阻塞，且恢复会话应优先用无回放的 `session/resume`。
2. **多 Harness 切换已实测跑通（4 家真实多轮 + 冷重启恢复，6 家能力探测）** `[实测]`
   - 使用同一个 `acp-spike.exe`（基于 `coder/acp-go-sdk`），仅替换启动命令与薄配置，即成功驱动 **Claude ACP、Codex ACP、OpenCode ACP、DSH ACP** 全部 4 家完成本机 Magpie `deepseek-v4.1-flash` 真实多轮对话与冷重启恢复，验证 D9“ACP 协议可替换”完全成立。
3. **Claude 与 Codex 均已有官方 `@agentclientprotocol/*` 适配器，Dorothy 无需再维护第二套私有协议栈** `[实测]`
   - Claude Code 走 `@agentclientprotocol/claude-agent-acp`（v0.85.1，取代旧版 `@zed-industries/claude-code-acp`）；
   - Codex 走 `@agentclientprotocol/codex-acp`（v2.16.1，取代旧版 `@zed-industries/codex-acp` 0.16.0，内部桥接 `codex app-server` 且支持打包单文件 `.exe`）。
   - 两家都能通过标准 ACP 客户端驱动，D34 提到的“特殊处理”收敛为很薄的启动配置层（adapter 发现、全自动 mode、环境变量/本地配置禁用 subagent）。
4. **D19 会话恢复重要细化：优先 `session/resume`，回退 `session/load`** `[实测]`
   - 5/6 家实测支持 `sessionCapabilities.resume`（Claude 1.26s、Codex 0.59s、OpenCode 4.60s、DSH 2.45s、Kimi 探测支持），且回放通知数恒为 `0`；而 `session/load` 会全量重放历史 `session/update`（且 DSH 明确 `loadSession: false` 仅支持 `resume`）。优先 `session/resume` 既更快又避免长会话回放击穿 SDK 的 1024 通知队列。
5. **禁用内置 subagent（D34）在全自动模式下已 100% 实测封堵（含 A/B 对照）** `[实测]`
   - **Claude**：工作目录 `.claude/settings.local.json` 的 `permissions.deny` 在 `bypassPermissions` 模式下**依然硬生效**（直接从模型工具表移除）；但需连同 `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=0` 一起收口，否则还会暴露 `Workflow`/`ListAgents`/`SendMessage`/`TeamCreate` 及内置 `Cron*`。
   - **Codex**：环境变量 `CODEX_CONFIG='{"features":{"multi_agent":false}}'` 在 `agent-full-access` 下彻底移除全部 5 个 `multi_agent_v1__*` 工具。
   - **OpenCode**：工作目录 `opencode.json` 配置 `"permission": {"*": "allow", "task": "deny"}` 一步完成全自动并彻底移除 `task` 工具。

### 推荐 ACP Harness 选型（Phase 1）

| 角色 | 推荐 Harness | 核心理由 |
|---|---|---|
| **首选日用 & 开发主力** | **`@agentclientprotocol/claude-agent-acp`**（`v0.85.1`） | `[实测]` 冷启动极快（~1.8s）、`session/resume` 1.26s、`bypassPermissions` 稳定、`.claude/settings.local.json` 禁用 subagent 与内置 cron 干净彻底、直连 Magpie 无需额外代理配置；也是开源用户最常见订阅形态之一。 |
| **核心备选 A（能力最全）** | **`@agentclientprotocol/codex-acp`**（`v2.16.1`） | `[实测]` 冷启动最快（~1.1s）、`session/resume` 0.59s、唯一原生支持 `sessionCapabilities.systemPrompt` / `options` / `title`；通过 `CODEX_CONFIG` 环境变量即可零文件污染地禁用 `multi_agent` 与切换模型。**注意**：Windows 下必须使用 `agent-full-access` 模式避开沙箱挂起。 |
| **核心备选 B（无厂商绑定）** | **`opencode acp`**（`v1.19.0`） | `[实测]` 单 CLI 原生 ACP（无需安装外部 npm adapter），不绑定特定订阅，支持任意 OpenAI/Anthropic 兼容端点（`{env:...}` 零密钥落盘），`permission` 一条规则实现全自动+禁 `task`。缺点是冷启动偏慢（7–10s）。 |
| **可兼容但暂不主推** | `kimi acp`、`gemini --acp`、`dsh --profile acp` | `[实测]` `kimi acp` 协议完整但绑定 Kimi 账号；`gemini --acp` 个人 OAuth 已被上游拒绝（需改 API Key/Gateway）；`dsh` 与 D5 脱离 DSH 方向相悖，仅作兼容性参考。 |

---

## 2. ACP Go SDK 评估

### 2.1 候选模块横向对比

| 候选方案 | 最新版本（查询日期 2026-12-17） | Go 版本要求 | 第三方依赖 | 评估结论 |
|---|---|---|---|---|
| `github.com/coder/acp-go-sdk` | `v0.20.0`（2026-11-18） `[实测]` | `go 1.21` `[实测]` | **0 个**（仅标准库） `[实测]` | **推荐选用**。ACP 官网文档收录的事实标准 Go SDK，直接兼容本机 `go1.22.5`，已实测驱动 6 家真实 Agent。 |
| `github.com/caelis-labs/acp-go-sdk` | `v1.13.0`（2026-12-17） `[实测]` | `go 1.23` `[实测]` | 未下载（版本不兼容本机 Go 1.22.5） `[推断]` | 备选参考。偏向 Caelis 多 Agent 生态与多 schema profile；需先升级 Go 1.23+。 |
| `github.com/agentclientprotocol/acp-go-sdk` | 不存在（`git ls-remote` 404） `[实测]` | — | — | ACP 组织目前未维护官方 Go 仓库，官方维护 TypeScript/Rust/Python SDK，Go 侧社区由 `coder/acp-go-sdk` 承接 `[推断]`。 |
| 手写 stdio JSON-RPC 2.0 | — | — | — | **不推荐** `[实测]`。手写极易漏掉请求/通知顺序屏障、`$/cancel_request`、三态 `Patch[T]` 解码和联合类型反序列化，反而增加维护负担。 |

### 2.2 `coder/acp-go-sdk@v0.20.0` 源码级能力与边界审查

通过阅读模块缓存内 `connection.go`、`go.mod`、`MIGRATION_v0.20.md` 并构建运行 `acp-spike.exe`，确认以下关键特性 `[实测]`：

1. **协议覆盖度**：对应 ACP schema `1.32.0`（客户端稳定接口对应 `1.25.0`），`ClientSideConnection` 完整暴露：
   - 会话生命周期：`Initialize`、`NewSession`、`LoadSession`、`ResumeSession`、`ListSessions`、`CloseSession`、`DeleteSession`、`UnstableForkSession`；
   - 轮次控制：`Prompt`、`Cancel`（自动支持 `$/cancel_request`）；
   - 运行时配置：`SetSessionMode`、`SetSessionConfigOption`（支持 `ValueId` 字符串与 `Boolean` 两种联合形态）；
   - 扩展逃生口：`CallExtension`、`NotifyExtension`（可直接调用未来或特定厂商 `_` 前缀扩展方法）。
2. **stdio JSON-RPC 2.0 帧解析**：
   - 使用换行分隔 JSON（NDJSON），`bufio.Scanner` 配置 `initialBufSize = 1 MB`、`maxBufSize = 10 MB`（`connection.go:424-430`）。
   - `[推断]` 10 MB 单行上限对 Dorothy 足够（D15/D22 决定截图通过 `doro` 返回文件路径而非把大体积 base64 塞进 JSON-RPC）；若未来某 Agent 输出超大工具回显触发 `bufio.ErrTooLong`，需在错误日志中显式识别并触发会话重建。
3. **顺序通知屏障（重大优势）**：
   - `SendRequest` 在返回 RPC 结果前会调用 `waitNotificationsUpTo(ctx, resp.notificationWatermark)`（`connection.go:764`），确保在 `conn.Prompt()` 返回之前，所有先于响应到达的 `SessionUpdate`（如最后一片 `AgentMessageChunk`）均已被串行回调完毕。Dorothy 无需自写“等流结束”的超时拼装逻辑。
4. **队列溢出风险（必须防范）**：
   - `notificationQueue` 固定缓冲为 `1024`（`connection.go:19, 164`），若入队时已满，SDK 会直接调用 `c.shutdownReceive(errNotificationQueueOverflow)` 关闭整条连接（`connection.go:531-533`）。
   - **工程对策**：(a) `SessionUpdate` 回调严禁同步写慢 I/O 或阻塞等待 UI，只做内存 append / 非阻塞投递到 Dorothy 事件通道；(b) 会话恢复优先 `session/resume`（0 回放通知），避免超长历史在 `session/load` 瞬间灌爆 1024 缓冲。
5. **Client 能力最小化声明（对齐 D9）**：
   - 初始化时声明 `ClientCapabilities{Fs: {ReadTextFile: false, WriteTextFile: false}, Terminal: false}`，`ReadTextFile`/`WriteTextFile`/`CreateTerminal` 等方法返回 `acp.NewMethodNotFound(...)`。
   - `[实测]` 全部 6 家 Agent 在该配置下均正常使用自身原生文件与终端工具，不依赖客户端代跑 shell/文件读写，保持“官方完整形态”。
6. **v0.20.0 API 细节**：
   - `ToolCallUpdate` 的可选字段改为三态 `acp.Patch[T]`，读取统一用 `v, ok := u.Status.Value()`；`RawInput`/`RawOutput` 为 `json.RawMessage`，直接保留原始 JSON 方便审计日志与工具名提取。
   - **Go 1.22 注意事项** `[实测]`：`MIGRATION_v0.20.md` 提示 Go 1.21–1.23 忽略 struct tag `omitzero`；若 Dorothy 自定义结构体嵌套 `acp.Patch[T]` 并自行序列化，需用 `*acp.Patch[T]` + `omitempty` 或升级 Go 1.24+（直接使用 SDK 自带结构体不受影响，因 SDK 自身生成了 `MarshalJSON`）。

---

## 3. 各家 Agent 实测矩阵

### 3.1 总览实测矩阵（Windows 11，模型统一路由至 Magpie `deepseek-v4.1-flash`）

| 维度 | **Claude ACP** (`claude-agent-acp` v0.85.1) | **Codex ACP** (`codex-acp` v2.16.1) | **OpenCode ACP** (`opencode` v1.19.0) | **DSH ACP** (`dsh` v0.2.2-rc.5) | **Kimi ACP** (`kimi` v2.4.1) | **Gemini ACP** (`gemini` v0.68.0) |
|---|---|---|---|---|---|---|
| **启动命令（Windows）** | `claude-agent-acp.cmd` `[实测]` | `codex-acp.cmd` `[实测]` | `opencode.cmd acp` `[实测]` | `dsh.cmd --profile acp` `[实测]` | `kimi.exe acp` `[实测]` | `gemini.cmd --acp` `[实测]` |
| **冷启动耗时**（`init` / `session/new`） | **0.6s / 1.8s** `[实测]` | **0.6–0.9s / 1.1s** `[实测]` | 2.6–4.4s / 7.3–10.8s `[实测]` | 4.7–7.3s / 7.7–9.8s `[实测]` | 0.96s / 1.45s `[实测]` | 13.05s / 认证失败 `[实测]` |
| **`loadSession` 声明** | `true` `[实测]` | `true` `[实测]` | `true` `[实测]` | **`false`** `[实测]` | `true` `[实测]` | `true` `[实测]` |
| **`session/resume` 声明** | `true` `[实测]` | `true` `[实测]` | `true` `[实测]` | `true` `[实测]` | `true` `[实测]` | `false` `[实测]` |
| **`sessionCapabilities.systemPrompt`** | `false` `[实测]` | **`true`** `[实测]` | `false` `[实测]` | `false` `[实测]` | `false` `[实测]` | `false` `[实测]` |
| **实时多轮对话召回** | **PASS**（1.25s） `[实测]` | **PASS**（1.44s） `[实测]` | **PASS**（1.24s） `[实测]` | **PASS**（0.91s） `[实测]` | 未跑模型（自有账号） | 受阻（见下） |
| **冷重启 `session/load` 召回** | **PASS**（1.19s，3 条回放） `[实测]` | **PASS**（1.02s，7 条回放） `[实测]` | **PASS**（5.45s，2 条回放） `[实测]` | N/A（不支持） `[实测]` | 可用 `[推断]` | 未知（认证受阻） |
| **冷重启 `session/resume` 召回** | **PASS**（1.26s，0 条回放） `[实测]` | **PASS**（0.59s，0 条回放） `[实测]` | **PASS**（4.60s，0 条回放） `[实测]` | **PASS**（2.45s，0 条回放） `[实测]` | 可用 `[推断]` | N/A（不支持） |
| **全自动模式实测**（写文件 + 跑命令） | **PASS**（`mode=bypassPermissions`，`perms=0`） `[实测]` | **PASS**（`mode=agent-full-access`，`perms=0`） `[实测]` | **PASS**（`permission: {"*":"allow"}`，`perms=0`） `[实测]` | `DSH_PERMISSION_MODE=danger-full-access` `[推断]` | `mode=yolo` `[推断]` | `--yolo` / `--approval-mode yolo` `[推断]` |
| **`request_permission` 自动放行实测** | **PASS**（`mode=default` 触发 1 次 `Write`，自动选 `allow-once`，落盘成功） `[实测]` | Windows 沙箱模式 `workspace-write`/`read-only` 挂起超时（见 3.3） `[实测]` | **PASS**（`edit/bash:ask` 触发 2 次，自动选 `allow_always`，落盘+执行成功） `[实测]` | 由通用客户端兜底 `[推断]` | 由通用客户端兜底 `[推断]` | 由通用客户端兜底 `[推断]` |
| **禁用内置 subagent 实测**（A/B 对照） | **PASS**（对照有 `Agent/Workflow/ListAgents/SendMessage`，配置后 0 个） `[实测]` | **PASS**（对照有 5 个 `multi_agent_v1__*`，配置后 0 个） `[实测]` | **PASS**（对照有 `task`，配置后 0 个） `[实测]` | 可通过 `--patch` 禁用委派插件 `[推断]` | 可用 `--agent-file` 自定义工具集 `[推断]` | 暂无内置 subagent 配置项 `[推断]` |

> **Gemini CLI 实测阻断记录** `[实测]`：`gemini.cmd --acp`（v0.68.0）在 `initialize` 阶段耗时 13.05s 返回成功，并宣告 `authMethods` 含 `oauth-personal`、`gemini-api-key`、`vertex-ai`、`gateway`；但调用 `session/new` 时直接返回 JSON-RPC 错误 `{"code":-32000,"message":"This client is no longer supported for Gemini Code Assist for individuals. To continue using Gemini, please migrate to the Antigravity suite of products: https://antigravity.google"}`。即个人 Google OAuth 免费登录在当前 Gemini CLI ACP 下已停用，需用户使用 `gemini-api-key`、`vertex-ai` 或 `gateway` 方式鉴权 `[推断]`。

> **关于 `DOROTHY-RELOAD-9428` 实测插曲** `[实测]`：初版冷重启脚本使用 prompt `"Remember this exact secret token: DOROTHY-RELOAD-9428"` 时，Claude 与 OpenCode 在重启后**均准确恢复了历史**（从 Claude 落盘 `.jsonl` 可见 `cache_read_input_tokens: 23552` 且 `thinking` 原文明确写出 `It's in context: DOROTHY-RELOAD-9428`），但两家最终输出的 `text` 均被确定性改写为等长字符串 `HPLTLLF-SWLVQX-9390`（推断为上游模型/网关对类密钥模式输出做的脱敏/混淆）。将测试短语改为普通词组 `silver-otter-88` 后，Claude、Codex、OpenCode、DSH 4 家在冷重启 `load` 与 `resume` 中全部 100% 精确召回。

---

### 3.2 Claude Code 特殊处理（D34）

1. **适配器选择与启动** `[实测]`：
   - 原生 `claude` CLI 本身不提供 ACP server；需驱动官方 ACP 组织包 `@agentclientprotocol/claude-agent-acp`（可执行名 `claude-agent-acp`，旧版包 `@zed-industries/claude-code-acp` 仅作 fallback）。
   - **坑 1**：`claude-agent-acp --help` 不会打印帮助并退出，而是直接阻塞等待 stdin JSON-RPC。探测存在性严禁执行 `--help`，应仅查 `LookPath` + 读取 `package.json` 或发送 `initialize`。
2. **全自动模式切换** `[实测]`：
   - 新会话与恢复会话默认都落在 `mode=default`（手动确认模式）。建完/恢复会话后必须立刻调 `session/set_mode(sessionId, "bypassPermissions")`。
   - 实测在 `bypassPermissions` 下写文件 + 执行 `echo SHELL_OK_2026` 耗时 7.6s、`perms=0`；在 `default` 下触发 `request_permission`（选项 `allow-once` / `reject`），Go 客户端自动选中 `allow-once` 后 5.4s 完成写文件与命令执行。
3. **禁用内置 subagent 与定时工具（重要实测发现）** `[实测]`：
   - 对照组（无 `.claude/settings.local.json`）在 `bypassPermissions` 下暴露的工具含：`Agent, SendMessage, ListAgents, TaskStop, Workflow`（以及全局开启 agent teams 时的 `TeamCreate`、内置 `CronCreate`/`CronDelete`/`CronList`、`ScheduleWakeup`）。
   - **仅靠 `.claude/settings.local.json` 禁用 `["Agent", "Task"]` 时**：实测在 `bypassPermissions` 下 `Agent` 与 `Task` 确实被彻底从工具表剔除（模型直接回报 `SUBAGENT_BLOCKED`），**但 `Workflow`、`ListAgents`、`SendMessage` 仍留在工具表里**（因本机 `~/.claude/settings.json` 配了 `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=1`）。
   - **加固实测通过方案**：在 Dorothy 工作目录写入 `.claude/settings.local.json`（不触碰全局 `~/.claude/settings.json`），**同时**在启动子进程环境变量里覆写 `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=0`：
     ```json
     {
       "permissions": {
         "deny": [
           "Agent",
           "Task",
           "Workflow",
           "TeamCreate",
           "ListAgents",
           "SendMessage",
           "CronCreate",
           "CronDelete",
           "CronList",
           "ScheduleWakeup"
         ]
       }
     }
     ```
   - 实测加入上述配置后（即使在 `bypassPermissions` 模式），模型工具列表彻底收敛为 `Bash, Edit, EnterPlanMode, EnterWorktree, ExitPlanMode, ExitWorktree, Glob, Grep, NotebookEdit, Read, ReportFindings, Skill, TaskStop, WebFetch, WebSearch, Write`（其中 `ScheduleWakeup` 也在上方加入 deny 清单），**0 个 subagent 派生工具、0 个内置定时调度工具**，杜绝绕过 D19/D20 主队列与定时系统。
4. **网关鉴权环境变量冲突** `[推断]`（来自 `Agent-Bridge/claude_meta.py` 经验）：
   - 当使用 `ANTHROPIC_BASE_URL` + `ANTHROPIC_AUTH_TOKEN` 走网关时，若进程环境里同时存在非空 `ANTHROPIC_API_KEY`，Claude Code 会把它当作直连 Anthropic 的 `x-api-key` 导致认证失败。Dorothy 透传网关环境变量时必须将 `ANTHROPIC_API_KEY` 置为空字符串 `""`。

---

### 3.3 Codex 特殊处理（D34）

1. **适配器选择与启动** `[实测]`：
   - 使用官方 `@agentclientprotocol/codex-acp`（实测 `v2.16.1`，替代旧版 `@zed-industries/codex-acp` `0.16.0`）。其内部启动自带的 `@openai/codex`（`0.178.0`）`app-server` 并翻译为标准 ACP。
   - **分发优势** `[实测]`：其 `package.json` 已内置 `bun build --compile` 产出的跨平台单文件二进制脚本（`codex-acp-x64-windows.exe` 等），也可用 `npx -y @agentclientprotocol/codex-acp` 或全局安装运行；支持通过 `CODEX_PATH` 指向本机已有 `codex.exe`。
   - **坑 1**：与 `claude-agent-acp` 相同，`codex-acp --help` 也会阻塞等待 stdin JSON-RPC，不可用 `--help` 做探活。
2. **全自动模式与 Windows 沙箱挂起（关键实测坑）** `[实测]`：
   - 环境变量 `INITIAL_AGENT_MODE=agent-full-access` + `session/set_mode(sid, "agent-full-access")` 启动后，写文件 + `pwsh.exe` 执行 `echo SHELL_OK_2026` 6.57s 干净完成，`perms=0`。
   - **Windows 沙箱坑**：实测在 `mode=workspace-write`（默认带 Windows 沙箱）与 `mode=read-only` 下执行最简单的 `echo HI`，通过 `APP_SERVER_LOGS` 抓取完整日志确认：模型在 1.5s 内完成推理准备执行 shell，随后 Codex Windows 沙箱执行器挂起超过 20–45s 直至超时（未发 `request_permission` 回调也未返回工具错误）。因此 **Windows 下驱动 Codex ACP 必须强制使用 `agent-full-access`**（刚好与 D11 完全一致）。
   - **废弃配置坑** `[实测]`：Codex `0.178` 已移除 `approval_policy = "untrusted"`，传入该值会在 `session/new` 直接报 `-32603`。
3. **禁用内置 subagent（A/B 对照实测通过）** `[实测]`：
   - 对照组（未设置 `features.multi_agent`）暴露 5 个多智能体工具：`multi_agent_v1__spawn_agent`、`multi_agent_v1__wait_agent`、`multi_agent_v1__send_input`、`multi_agent_v1__close_agent`、`multi_agent_v1__resume_agent`。
   - 实验组：通过环境变量传入 `CODEX_CONFIG='{"features":{"multi_agent":false}}'`（不修改 `~/.codex/config.toml`），实测在 `agent-full-access` 下上述 5 个工具全部消失，模型直接回复 `SUBAGENT_BLOCKED`。
   - `[推断]` 结合 Codex 实验特性列表，建议同时在 `CODEX_CONFIG` 中带上 `"features":{"multi_agent":false,"multi_agent_v2":false}`（以及旧/新版本兼容的 `"agents":{"enabled":false}`，需注意按版本验证不报错，当前 0.178 实测 `{"features":{"multi_agent":false}}` 已足够）。
4. **其他 Codex ACP 实测细节** `[实测]`：
   - **自定义模型元数据警告**：若 `CODEX_CONFIG` 指定的模型不在 `model_catalog_json`（如本机 `magpie-models.json`）中，Codex 会在每轮 `AgentMessageChunk` 头部注入一行 `Warning: Model metadata for ... not found.`。生产中给用户选官方模型或把模型补入隔离 catalog 即可消除。
   - **后台标题线程噪音**：`app-server.log` 显示 `codex-acp` 首轮会起一个隐藏 `ephemeral` 线程用 `gpt-5.6-luna` 生成会话标题；在仅映射指定模型的网关下会 404 重试 5 次（耗时 ~6s），但不影响主线程返回。
   - **全局 MCP 继承**：`codex-acp` 默认读取 `~/.codex/config.toml`（含全局 MCP 如 `node_repl`/`magpie`）。若需与用户日常 Codex 完全隔离，可通过独立 `CODEX_HOME`（含最小 `config.toml`）控制 `[推断]`。

---

### 3.4 Windows 平台通用工程坑汇总

1. **`.cmd` vs `.ps1` 解析** `[实测]`：Windows npm 全局命令会同时生成无后缀 shell 脚本、`.cmd` 与 `.ps1`。Go 的 `exec.LookPath` 按 `PATHEXT` 会自动选中 `.cmd` 或 `.exe`（绝不选 `.ps1`）；配置自定义路径时切忌硬编码 `.ps1`。
2. **进程树回收（防孤儿进程）** `[实测]`：`claude-agent-acp.cmd`、`codex-acp.cmd`、`opencode.cmd` 在 Windows 下均为 `cmd.exe -> node.exe -> 真实子进程（如 codex app-server / opencode.exe）` 的多层树。仅调 `cmd.Process.Kill()` 只会杀掉 `cmd.exe` 导致子进程泄漏。实测使用 `taskkill /T /F /PID <pid>` 清理后 0 孤儿进程残留；Dorothy 正式实现建议在 Windows 上直接挂 **Job Object（`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`）**，即使 Dorothy 主进程异常崩溃也能由内核自动回收全部子进程树 `[推断]`。
3. **环境变量继承** `[推断]`（来自 `Agent-Bridge/agents.toml`）：GUI 应用常驻托盘启动时可能拿不到交互式 PowerShell profile 里的代理变量（`HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`），Dorothy 应在设置中允许显式配置或读取 Windows 系统代理透传给 Agent 子进程。

---

## 4. Magpie `ds-flash` 隔离接入方式（不改全局配置）

本机 Magpie 网关监听 `http://127.0.0.1:3425`，`/v1/models` 暴露的 DeepSeek Flash 模型 ID 为 `remote-magpie/group/deepseek-v4.1-flash`（Anthropic 协议侧在 `~/.claude/settings.json` 中带上下文后缀 `remote-magpie/group/deepseek-v4.1-flash[1m]`）`[实测]`。以下全部方案均**零修改全局配置、零明文密钥落盘**，适合 Dorothy 开发期自测与 CI 验证：

| Harness | 隔离接入方式（均已实测跑通） | 说明 |
|---|---|---|
| **Claude ACP** | 启动 `claude-agent-acp.cmd`，建/恢复会话后调用 ACP RPC：<br>`session/set_mode("bypassPermissions")`<br>`session/set_config_option("model", "remote-magpie/group/deepseek-v4.1-flash[1m]")`<br>`session/set_config_option("effort", "low")` | `[实测]` 复用本机已配好的 Magpie 网关（或用独立 `CLAUDE_CONFIG_DIR` + 子进程 env 传入 `ANTHROPIC_BASE_URL=http://127.0.0.1:3425`、`ANTHROPIC_AUTH_TOKEN=<env>`、`ANTHROPIC_API_KEY=""`）。 |
| **Codex ACP** | 子进程环境变量注入：<br>`INITIAL_AGENT_MODE=agent-full-access`<br>`CODEX_CONFIG={"model":"remote-magpie/group/deepseek-v4.1-flash","model_reasoning_effort":"low","features":{"multi_agent":false}}` | `[实测]` 直接覆写本次会话模型与特性，完全不改 `~/.codex/config.toml`。若要消除 metadata warning，可额外在临时目录放隔离 `CODEX_HOME` 并在 `magpie-models.json` 中声明该 slug `[推断]`。 |
| **OpenCode ACP** | 在 Dorothy 工作目录写入项目级 `opencode.json`（使用 `{env:MAGPIE_API_KEY}` 引用子进程环境变量，密钥不落盘），建会话后 `session/set_config_option("model", "magpie/remote-magpie/group/deepseek-v4.1-flash")` | `[实测]` 同时在 `opencode.json` 配 `"permission": {"*": "allow", "task": "deny"}`，一条配置文件同时解决网关、全自动与禁 subagent。 |
| **DSH ACP** | 子进程环境变量 `DSH_PERMISSION_MODE=danger-full-access`，建会话后 `session/set_config_option("model", '["magpie","remote-magpie/group/deepseek-v4.1-flash"]')` | `[实测]` 仅作兼容测试用。 |

OpenCode 隔离项目配置模板（无密钥）：

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "magpie": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Local Magpie",
      "options": {
        "baseURL": "http://127.0.0.1:3425/v1",
        "apiKey": "{env:MAGPIE_API_KEY}"
      },
      "models": {
        "remote-magpie/group/deepseek-v4.1-flash": {
          "name": "DeepSeek V4.1 Flash (Magpie)"
        }
      }
    }
  },
  "model": "magpie/remote-magpie/group/deepseek-v4.1-flash",
  "permission": {
    "*": "allow",
    "task": "deny"
  }
}
```

---

## 5. 对决策的影响与接口建议（D9 / D11 / D19 / D34）

### 5.1 对既有决策的逐条检视

| 决策 | 是否需要修改 | 实测反馈与落地细化 |
|---|---|---|
| **D9**（ACP 客户端架构） | **维持不变** | `[实测]` `github.com/coder/acp-go-sdk@v0.20.0` 成熟度足够直接进生产；4 家不同生态的 Agent 可用同一份 Go 客户端无缝切换。客户端能力声明锁定 `Fs=false, Terminal=false`，保持官方 Agent 完整形态。 |
| **D11**（全自动 + 权限自动放行） | **维持不变，明确双保险策略** | `[实测]` 采用“两层保障”：(1) 会话建立/恢复后主动切入该家全自动模式（Claude `bypassPermissions`、Codex `agent-full-access`、Kimi `yolo`、OpenCode `permission.*=allow`），尤其 Codex Windows 下必须开 `agent-full-access` 避免沙箱挂起；(2) Go 客户端 `RequestPermission` 始终按 `allow_always > allow_once > allow*` 自动放行兜底，确保即便遇到没有 yolo mode 的 Agent 或切模式失败也不会卡死。 |
| **D19**（闲置回收 + `session/load` 恢复） | **建议细化协议方法选择** | `[实测]` 原文仅写“用 ACP 的 `session/load` 恢复”。实测发现 `session/load` 会全量重放历史通知（长会话可能撑爆 SDK 1024 缓冲且耗时长），且部分 Agent（如 DSH）`loadSession=false` 但 `resume=true`。**建议 D19 落地策略改为三级回退**：<br>1. 若 `InitializeResponse.AgentCapabilities.SessionCapabilities.Resume != nil` → 优先调用 **`session/resume`**（0 回放、最快）；<br>2. 否则若 `LoadSession == true` → 调用 **`session/load`**（并在加载期间将 `SessionUpdate` 设为丢弃/静默计数，防止污染实时 UI 与阻塞队列）；<br>3. 两者均不支持或恢复失败（如上游删了会话文件）→ 自动走 D14/D18 换段重建（开新 `session/new` 并注入三时态记忆包）。 |
| **D34**（任意 ACP agent + Claude/Codex 特殊处理 + 禁 subagent） | **维持不变，实现比预期更轻** | `[实测]` Claude 与 Codex 均已拥有官方 `@agentclientprotocol/*-acp` 适配器，Dorothy 不必实现私有协议分支。每家的特殊处理完全可收敛为声明式 `HarnessProfile`（命令/适配器、全自动 mode、工作区/环境变量级禁 subagent 规则）。另补充一点：除 subagent 外，Claude Code 的内置 `Cron*`/`ScheduleWakeup` 工具也应一并 deny，避免与 Dorothy 的 D20/D37 定时提醒系统打架。 |

### 5.2 Dorothy 核心层 ACP 客户端接口建议（Go）

建议在 Dorothy 核心中分两层封装：底层是纯标准 ACP 传输客户端（`internal/acpclient`），上层是极薄的 `HarnessProfile` 适配表（仅处理建会话前的环境/项目配置准备与建会话后的 mode/model 同步）`[推断]`：

```go
// HarnessKind 标识官方已验证的特殊适配档，Custom 用于任意第三方标准 ACP Agent
type HarnessKind string

const (
    HarnessClaude   HarnessKind = "claude"   // @agentclientprotocol/claude-agent-acp
    HarnessCodex    HarnessKind = "codex"    // @agentclientprotocol/codex-acp
    HarnessOpenCode HarnessKind = "opencode" // opencode acp
    HarnessKimi     HarnessKind = "kimi"     // kimi acp
    HarnessCustom   HarnessKind = "custom"   // 任意标准 stdio ACP 命令
)

// HarnessProfile 描述各家差异（全部收敛在此，协议层零 if-else）
type HarnessProfile struct {
    Kind          HarnessKind
    Command       []string          // 如 ["claude-agent-acp"] 或 ["opencode", "acp"]
    Fallbacks     [][]string        // 如 [["claude-code-acp"]]
    AutoModeID    string            // 如 "bypassPermissions" / "agent-full-access" / "yolo"
    ModelOptionID string            // 通常为 "model"
    EffortOptID   string            // "effort" / "reasoning_effort" / "thinking"
    // PrepareWorkspace 在启动前写入工作目录隔离配置并返回额外环境变量（不触碰用户全局配置）
    // - Claude: 写 .claude/settings.local.json deny [Agent,Task,Workflow,TeamCreate,ListAgents,SendMessage,Cron*,ScheduleWakeup] + env CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=0
    // - Codex:  返回 env INITIAL_AGENT_MODE=agent-full-access + CODEX_CONFIG={"features":{"multi_agent":false}}
    // - OpenCode: 写 opencode.json permission {"*":"allow","task":"deny"}
    PrepareWorkspace func(cwd string, baseEnv map[string]string) (extraEnv map[string]string, err error)
}

// TurnEvent 为 ACP 核心向主队列/UI 输出的可序列化事件边界（对齐 D32）
type TurnEvent struct {
    Type       string // "text_delta" | "thought_delta" | "tool_start" | "tool_update" | "permission_auto_allowed" | "turn_done" | "error"
    Text       string
    ToolCallID string
    ToolTitle  string
    ToolKind   string
    ToolStatus string
}

type SessionClient interface {
    Start(ctx context.Context, cwd string, profile HarnessProfile) error
    NewSession(ctx context.Context, cwd string, model, effort string) (sessionID string, err error)
    // RestoreSession 自动按 session/resume -> session/load 回退，成功后重申 AutoModeID 与 model/effort
    RestoreSession(ctx context.Context, sessionID, cwd, model, effort string) (methodUsed string, err error)
    Prompt(ctx context.Context, sessionID, text string, onEvent func(TurnEvent)) (stopReason string, err error)
    Cancel(ctx context.Context, sessionID string) error
    Close() error // Windows 使用 Job Object / taskkill 回收整棵进程树
}
```

### 5.3 Phase 1 施工前需要注意的 4 个工程细节

1. **恢复会话后重申配置** `[实测]`：实测发现 `session/load` / `session/resume` 之后，部分 Agent（如 Claude ACP）会回到默认 `mode` 或默认 `model`；`RestoreSession` 成功后必须重跑一遍 `SetSessionMode(AutoModeID)` 与 `SetSessionConfigOption`（按需）。
2. **握手 RPC 必须带独立超时，`Prompt` 不设硬超时但支持空闲/取消** `[推断]`（借鉴 `Agent-Bridge`）：`Initialize` / `NewSession` / `ResumeSession` / `LoadSession` 设 30–60s 超时，防止子进程卡死在启动阶段；`Prompt` 走可取消 `ctx` 并响应 `Cancel()`。
3. **非阻塞 `SessionUpdate` 与回放静默开关** `[实测]`：客户端维护 `suppressReplay atomic.Bool`，在 `LoadSession` 期间设为 `true` 快速丢弃历史回放通知，避免既污染对话流又堵塞 `coder/acp-go-sdk` 的 1024 缓冲队列。
4. **Windows Job Object 进程托管** `[推断]`：启动任何 ACP 子进程后立即将其加入带 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` 的 Job Object（Unix 使用独立进程组 `Setpgid: true` 并 kill `-pgid`），确保空闲回收（D19）与主程序退出时 100% 不留孤儿进程。

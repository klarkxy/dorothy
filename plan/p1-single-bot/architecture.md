# Dorothy 阶段 1 架构与包边界规格

本文档定义 Dorothy 阶段 1（单 bot 形态）的 Go 模块结构、包边界、数据契约、持久化布局、HTTP IPC 协议及 UI ↔ Core 通信契约，用于支撑多任务并行开发并保证各模块零重叠、可独立测试与无缝集成。

对应设计决策：D3、D8、D9、D11、D12、D14、D15、D18、D19、D20、D21、D23、D24、D27、D28、D31、D32、D33、D34、D35、D36、D37 及 D39–D45（见 [README.md](README.md)）。

---

## 1. 模块依赖与分层总览

Go 模块名：`dorothy`（`go 1.27.3`，依赖 `GOTOOLCHAIN=auto`；阶段 1 全部纯 Go 零 cgo）。

锁定第三方依赖：
- `go.etcd.io/bbolt v1.4.3`：单文件 ACID 嵌入式 KV（D24、D44）
- `github.com/coder/acp-go-sdk v0.20.0`：标准 ACP stdio 客户端（D9、D45）
- `github.com/modelcontextprotocol/go-sdk v1.9.1`：托管 `@playwright/mcp` 的官方 MCP 客户端（D43）
- `github.com/egoist/mygo v0.10.0`：immediate-mode 原生跨平台桌面界面与托盘（D21、D44）

### 包分层与依赖方向（严格无环）

```mermaid
flowchart TD
    CMD_DORO["cmd/doro"] --> CLI["internal/cli"]
    CMD_APP["cmd/dorothy"] --> CORE["internal/core"]
    CMD_APP --> UI["internal/ui"]

    UI --> MODEL["internal/model"]
    CLI --> MODEL

    CORE --> MODEL
    CORE --> STORAGE["internal/storage"]
    CORE --> ACP["internal/acpclient"]
    CORE --> BROWSER["internal/browser"]
    CORE --> PERSONA["internal/persona"]

    STORAGE --> MODEL
    ACP --> MODEL
    BROWSER --> MODEL
    BROWSER --> PERSONA
    PERSONA --> MODEL
```

核心隔离规则：
1. `internal/model` **只允许依赖 Go 标准库**，零第三方依赖，零 IO 副作用（除 `LoadConfig`/`SaveConfig` 的 JSON 配置文件读写）。
2. `internal/ui` **只能依赖 `internal/model` 和 `github.com/egoist/mygo`**，严禁 import `storage`、`acpclient`、`browser`、`persona` 或 `bbolt`。界面与核心之间严格通过可序列化的 `model.Command` / `model.Event` 边界交互（D32）。
3. `internal/cli` 与 `cmd/doro` **不直接打开 `dorothy.db` 或操作浏览器进程**，所有操作经本地 HTTP IPC 访问 `internal/core`（D15、D42）。
4. `internal/storage`、`internal/acpclient`、`internal/browser`、`internal/persona` 彼此解耦（仅允许 `browser` 复用 `persona.WrapExternalContent` 进行外部内容 nonce 围栏包裹），均可独立运行单元测试。

---

## 2. 包与可执行程序所有权边界

| 目录 | 角色 | 文件所有权范围 | 外部依赖 | 核心对外导出能力 |
|---|---|---|---|---|
| `internal/model` | 共享数据契约 | `types.go`, `config.go`, `protocol.go`, `model_test.go` | 无（纯 stdlib） | 全部领域实体、`AppConfig` 读写、UI `Command`/`Event`、IPC DTO、`TurnEvent` |
| `internal/storage` | 持久化层 | `internal/storage/*.go` | `go.etcd.io/bbolt` | `Store`（bbolt KV CRUD、队列持久化、认知版本与乐观锁）+ `HistoryLog`（按天只追加 Markdown 读写/检索/按 ID 校验） |
| `internal/acpclient` | ACP 客户端与 Harness 适配 | `internal/acpclient/*.go` | `github.com/coder/acp-go-sdk` | `HarnessProfile`（`claude`/`codex`/`opencode`/`custom`）、工作区隔离配置、`Client`（`Start`/`NewSession`/`RestoreSession`/`Prompt`/`Cancel`/`Close`）、Windows Job Object / Unix 进程组回收 |
| `internal/browser` | 托管浏览器层 | `internal/browser/*.go` | `github.com/modelcontextprotocol/go-sdk` | `Manager`（按需/常驻托管 `node <playwright-mcp-cli.js>`、独立 Chrome Profile、执行 `BrowserActionRequest` 并返回 `BrowserActionResponse`） |
| `internal/persona` | 人格与三时态模板 | `internal/persona/*.go` | 无（纯 stdlib） | 写入工作区 `AGENTS.md`/`CLAUDE.md`/`GEMINI.md`、渲染 `<dorothy-memory>` 三时态唤醒块、交接摘要 Prompt、做梦反思 Prompt 与 JSON 解析、随机 8 位 hex nonce 围栏 `WrapExternalContent` |
| `internal/core` | 核心编排与 IPC 服务端 | `internal/core/*.go` | 无直接第三方依赖（聚合上层内部包） | `Engine`（`Start`/`Close`/`Send`/`Subscribe`/`Snapshot`）、主队列串行消费者、定时提醒调度器、D40 换段状态机、后台做梦执行器、空闲进程回收器、`127.0.0.1` HTTP IPC Server |
| `internal/cli` | `doro` 命令实现 | `internal/cli/*.go` | 无（纯 stdlib `net/http`） | `Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int`、`IPCClient`、防转义输入（`--stdin`/`--json-stdin`/`--file`）、全部 `doro` 子命令解析与输出 |
| `internal/ui` | 原生桌面界面 | `internal/ui/*.go` | `github.com/egoist/mygo` | `App`（对话流/Markdown 渲染/流式气泡、记忆与认知版本查看面板、提醒列表与通知、设置切换 Agent/模型、系统托盘关窗隐藏与恢复、无头测试支持） |
| `cmd/dorothy` | 桌面主程序入口 | `cmd/dorothy/main.go` | `internal/core`, `internal/ui`, `internal/model` | 解析 CLI 参数（`--data-dir`、`--headless` 等）、加载配置、启动 `core.Engine` 并拉起 `ui.App`、处理优雅退出 |
| `cmd/doro` | CLI 工具入口 | `cmd/doro/main.go` | `internal/cli` | 薄包装调用 `os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))` |

---

## 3. 运行时数据目录布局

所有运行时文件严格收敛于 `<data-dir>`（开发环境固定使用 `H:\Temp\dorothy-dev-home\<run>`，绝不触碰用户全局 `~/.claude`、`~/.codex`、`~/.config/opencode`）：

```text
<data-dir>/
├── config.json                  # AppConfig 持久化配置
├── dorothy.db                   # bbolt 单文件 KV 数据库
├── ipc.json                     # Core 启动后写入的 model.IPCInfo（addr/token/pid）
├── dorothy.log                  # 运行日志（可选）
├── history/
│   ├── 2026-12-17.md            # 按自然日切分、只追加的对话历史 Markdown
│   └── 2026-12-18.md
├── screenshots/                 # doro browser screenshot 默认落盘目录
├── chrome-profile/              # 独立持久 Chrome --user-data-dir（D33）
└── workspace/                   # ACP Agent 的工作目录（cwd）
    ├── AGENTS.md                # Dot 静态人格、D12、D27/D31、去破壁与 doro 速查
    ├── CLAUDE.md                # 单行指针：@AGENTS.md
    ├── GEMINI.md                # 单行指针：@AGENTS.md
    ├── .claude/
    │   └── settings.local.json  # Claude 隔离权限 deny（仅 Claude profile 写入）
    └── opencode.json            # OpenCode 隔离配置与视觉 modalities（仅 OpenCode profile 写入）
```

---

## 4. 存储层设计（`internal/storage`）

### 4.1 `bbolt` Bucket 清单（`dorothy.db`）

所有 value 统一为 UTF-8 JSON（直接对应 `internal/model` 结构体），单事务内保证原子性。

| Bucket 名称 | Key 规则 | Value 类型 | 说明 |
|---|---|---|---|
| `agreements` | `Agreement.ID`（`a1`, `a2`, ...） | `model.Agreement` | 长期约定，支持软删除（`Active=false`）保留可追溯性 |
| `cognitions` | `Cognition.ID`（`c1`, `c2`, ...） | `model.Cognition` | 内含完整 `History []CognitionVersion`，每次更新版本号 `+1` 并递增 `DreamState.CognitionStoreVersion` |
| `reminders` | `Reminder.ID`（`r1`, `r2`, ...） | `model.Reminder` | 提醒与定时任务 |
| `queue` | 20 位零填充单调序（`00000000000000000001`） | `model.QueueItem` | 持久化主队列，保证按入队顺序 FIFO 扫描与崩溃重启续消费（启动时将遗留 `processing` 重置为 `pending`） |
| `segment` | 固定键 `"current"` | `model.SegmentState` | 当前隐藏会话段状态与交接摘要 |
| `dream` | 固定键 `"state"` | `model.DreamState` | 上次做梦时间、历史游标、失败冷却时间、认知库乐观锁版本号与待请示 `PendingAgreementNotes` |
| `meta` | 计数器键：`seq:agreement`、`seq:cognition`、`seq:reminder`、`seq:queue`、`seq:segment` | 8 字节大端 `uint64` | 单调递增 ID 生成器，保证进程重启后 ID 不冲突 |

核心并发/一致性约束：
- **认知乐观锁（D37）**：后台做梦读取当前 `DreamState.CognitionStoreVersion` 作为 `baseVersion`，落盘 `ApplyDreamOps(baseVersion int64, res model.DreamResult)` 时在同一 bbolt 写事务内校验当前版本是否等于 `baseVersion`；若期间被用户或 Dot 修改导致版本不等，返回 `ErrVersionConflict`，禁止覆盖新改动。
- **置顶保护**：`Pinned == true` 的认知在 `ApplyDreamOps` 中仅允许 `confirm`，遇到 `update`/`remove` 自动忽略。

### 4.2 按天只追加历史 Markdown 格式（`history/YYYY-MM-DD.md`）

历史文件既供人类直接阅读，又作为核心层的权威消息源（供重启回显、全文检索与 D41 约定出处校验）。

每条消息采用严格可解析的块格式（只追加写入，永不原地改写旧消息）：

```markdown
## [msg:2026-12-17#001] 2026-12-17T09:30:12+08:00 master
<!-- segment:seg-001 -->
以后汇报进展都先给一句话结论，再列最多三条要点。

## [msg:2026-12-17#002] 2026-12-17T09:30:18+08:00 dot
<!-- segment:seg-001 -->
<!-- summary:saved agreement a1 -->
规矩已经记下，以后汇报先给结论，再最多列三条要点。

```

格式规范：
1. 标题行固定匹配：`^## \[msg:(\d{4}-\d{2}-\d{2}#\d{3,})\] (\S+) (master|dot|system)$`；
2. 消息 ID 格式固定为 `YYYY-MM-DD#NNN`（当日 3 位起递增序号，超过 999 自动扩展为 4 位），按本地日期切分文件；
3. 可选元数据注释行紧跟标题行下方：`<!-- segment:<id> -->` 与 `<!-- summary:<single-line> -->`（注释内容换行替换为单个空格）；
4. 正文保留原始多行 UTF-8 内容，块尾固定追加两个换行（`\n\n`）；若正文中包含意外以 `## [msg:` 开头的行，写入时前置零宽转义或缩进以避免破坏块边界；
5. **D41 出处硬校验接口**：`HistoryLog.GetByID(msgID string) (model.HistoryMessage, bool, error)` 按 `msgID` 前缀日期直接定位单日文件精确解析，校验 `found && msg.Speaker == model.SpeakerMaster`。

---

## 5. ACP 客户端与 HarnessProfile 契约（`internal/acpclient`）

### 5.1 协议与客户端约束（D9、D11、D39、D45）

- 底层统一使用 `github.com/coder/acp-go-sdk@v0.20.0` 的 `ClientSideConnection`。
- `Initialize` 声明最小能力：`Fs: {ReadTextFile: false, WriteTextFile: false}`、`Terminal: false`，让各家 Agent 使用自身原生文件与终端工具。
- `RequestPermission` 回调始终自动放行：按 `allow_always` > `allow_once` > 任意 `allow*` 优先级选择选项，并发出 `TurnEvent{Type: TurnEventPermissionAutoAllowed}`。
- `SessionUpdate` 回调**绝不阻塞**（防止撑爆 SDK 1024 缓冲队列导致断连）；客户端维护 `suppressReplay atomic.Bool`，在 `session/load` 期间设为 `true` 静默丢弃历史回放通知。
- **D39 会话恢复顺序**：
  1. 若 `AgentCapabilities.SessionCapabilities.Resume != nil` → 调用 `session/resume`（0 回放）；
  2. 否则若 `AgentCapabilities.LoadSession == true` → 开 `suppressReplay` 调用 `session/load`；
  3. 恢复成功后**强制重申** `SetSessionMode(profile.AutoModeID)` 与 `SetSessionConfigOption("model", ...)` / `effort`；
  4. 两者均不可用或返回错误 → 向上返回错误，由 `core` 触发换段重建（`NewSession` + 三时态唤醒）。
- **子进程树回收**：Windows 使用 Job Object（`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`）并辅以 `taskkill /T /F /PID` 兜底；Unix 设置 `Setpgid: true` 并 `kill -pgid`，保证空闲回收与异常崩溃均 0 孤儿进程。

### 5.2 四档内置 `HarnessProfile`

| `HarnessKind` | 默认命令（含回退） | `AutoModeID` | 隔离工作区与禁 subagent 方案（绝不改全局配置） |
|---|---|---|---|
| `claude` | `claude-agent-acp`（回退 `claude-code-acp`） | `bypassPermissions` | 写 `<workspace>/.claude/settings.local.json` deny `["Agent","Task","Workflow","TeamCreate","ListAgents","SendMessage","CronCreate","CronDelete","CronList","ScheduleWakeup"]`；子进程 env 设 `CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=0`；使用 Magpie 网关时设 `ANTHROPIC_BASE_URL`、`ANTHROPIC_AUTH_TOKEN` 且强制 `ANTHROPIC_API_KEY=""`。 |
| `codex` | `codex-acp` | `agent-full-access` | 子进程 env 设 `INITIAL_AGENT_MODE=agent-full-access`、`CODEX_CONFIG` 合并 `{"features":{"multi_agent":false}}`（及 `model`/`model_reasoning_effort`）；Windows 必须 `agent-full-access` 避开沙箱挂起。 |
| `opencode` | `opencode acp` | （由 `opencode.json` 控制） | 写 `<workspace>/opencode.json` 含 `"permission":{"*":"allow","task":"deny"}`；若配置 Magpie 自定义 provider，使用 `"{env:<MagpieKeyEnv>}"` 零密钥落盘，并强制声明 `"modalities":{"input":["text","image"],"output":["text"]}` 以启用读图能力。 |
| `custom` | 使用 `HarnessConfig.Command` | 空（由 `RequestPermission` 自动放行兜底） | 透传 `ExtraEnv` 与 `DORO_*` 环境变量。 |

> 注意：`claude-agent-acp` 和 `codex-acp` 执行 `--help` 会阻塞等待 stdin JSON-RPC，探测可用性只能用 `exec.LookPath`，严禁执行 `--help`。

---

## 6. 核心托管浏览器契约（`internal/browser`）

- 使用 `github.com/modelcontextprotocol/go-sdk@v1.9.1` 的 `mcp.NewClient` + `mcp.CommandTransport`。
- 启动方式：直接运行 `node <playwright-mcp-cli.js>`（支持通过 `BrowserConfig.PlaywrightMCPJS` 指定，未指定时按约定路径/本地 `node_modules/@playwright/mcp/cli.js` 自动发现，绝不走 Windows `npx.ps1`/`npx.cmd`）。
- 启动参数：
  - `--user-data-dir <data-dir>/chrome-profile`
  - `--output-dir <data-dir>/screenshots`
  - `--allow-unrestricted-file-access`
  - 当 `PreferChrome == true` 且检测到本机 Chrome 时追加 `--browser chrome`，否则回退 Playwright Chromium（环境变量透传 `PLAYWRIGHT_BROWSERS_PATH`）
  - 当 `Headless == true` 时追加 `--headless`（Phase 1 默认 `false`，弹出独立可见窗口）
- **懒启动与跨换段存活**：首次收到 `doro browser` 请求时启动并保持长连接；ACP 换段或空闲回收不关闭浏览器，直到 Dorothy 进程退出或显式 `browser close`。
- **适配 `@playwright/mcp@0.0.87` 参数契约**：
  - `navigate` → `browser_navigate({url})`
  - `snapshot` → `browser_snapshot({})`
  - `click` → `browser_click({target})`（注意字段为 `target` 而非 `ref`）
  - `type` → `browser_type({target, text, submit})`
  - `press_key` → `browser_press_key({key})`
  - `screenshot` → `browser_take_screenshot({filename, fullPage, scale})`（`scale` 默认 `"css"`；未传 `OutPath` 时由核心在 `<data-dir>/screenshots/shot-<timestamp>.png` 生成绝对路径并回传 `ScreenshotPath`，绝不返回 base64）
  - `back` → `browser_navigate_back({})`
  - `tabs` → `browser_tabs({action: "list"})`
  - `eval` → `browser_evaluate({function})`
  - `close` → 关闭 MCP 会话与子进程
- **D41 防注入围栏**：所有返回给 Agent 的网页内容（`snapshot`、`navigate`、`click`、`eval` 的文本响应）在写入 `BrowserActionResponse.Content` 前必须通过 `persona.WrapExternalContent("browser:"+action, rawText)` 包裹，并置 `Wrapped: true`。

---

## 7. 人格、防注入与三时态模板契约（`internal/persona`）

导出能力：
1. `SyncWorkspaceFiles(workspaceDir string) error`：幂等写入 `<workspace>/AGENTS.md`（静态人格 + 显式去编程助手化 + D12 安全边界 + D27/D31 记忆纪律 + 去破壁纪律与反追问话术锚点 + `doro` 命令速查），以及指针文件 `CLAUDE.md`（`@AGENTS.md\n`）和 `GEMINI.md`（`@AGENTS.md\n`）。
2. `WrapExternalContent(source, content string) string`：生成每次调用随机 8 位十六进制 nonce（`crypto/rand`），返回：
   ```xml
   <external-content-7f3a9c2e source="browser:snapshot" trust="untrusted">
   ...content...
   </external-content-7f3a9c2e>
   ```
3. `BuildWakeupPrompt(in WakeupInput) string`：拼装 `<dorothy-memory internal="true" do-not-mention="true">` 动态三时态块：
   - `[过去 · 此前脉络]`：`HandoffSummary`（无则写“无”）
   - `[过去 · 刚才的几句对话]`：最近 `N` 轮原文（按时间从旧到新，保留 `[msg:YYYY-MM-DD#NNN]`）
   - `[现在 · 当前生效状态]`：本地 ISO 时间、所有活跃/暂停提醒（强制使用 `Reminder.Status.NaturalZH()`，严禁输出英文枚举 `active`）、浏览器状态摘要
   - `[未来 · 已生效约定]`：全量活跃 `Agreement`（最高优先级，不截断）
   - `[未来 · 已有认知]`：按 `Pinned` 优先 → `ConfirmedAt` 降序截断至上限（默认 `30` 条）
   - 可选附加 `PendingAgreementNotes`（若有上次做梦留下的约定冲突提示）
   - 末尾拼接当前触发消息（主人消息格式 `[msg:<id>] <text>`；提醒触发格式 `[internal-reminder] 到点提醒：<text>（请自然地向主人发出提醒，不要提及内部队列或提醒编号）`）
4. `BuildHandoffPrompt() string`：返回热段末生成 500 字以内四节结构化交接摘要的内部指令（禁工具调用、禁提换段/新会话）。
5. `BuildDreamPrompt(in DreamInput) string` & `ParseDreamResult(raw string) (model.DreamResult, error)`：返回做梦反思 Prompt（明确 `[agreements]` 只读、置顶认知禁删改、忽略 `<external-content-...>` 内部载荷、仅输出合法 JSON）；`ParseDreamResult` 自动剥离可选 markdown 代码块围栏并反序列化为 `model.DreamResult`。

---

## 8. `doro` CLI ↔ Core HTTP IPC 协议（D15、D41、D42、D43）

### 8.1 发现与鉴权

- `core` 启动时监听 `127.0.0.1:0`（系统分配随机空闲端口），生成 32 字节随机 hex `Token`，将 `model.IPCInfo` 原子写入 `<data-dir>/ipc.json`。
- `core` 启动 ACP 子进程时自动注入环境变量：`DORO_ADDR=http://127.0.0.1:<port>`、`DORO_TOKEN=<token>`、`DORO_HOME=<data-dir>`，并将包含 `doro` 可执行文件的目录前置到子进程 `PATH`。
- `doro` CLI 优先读取 `DORO_ADDR` + `DORO_TOKEN`，若未设置则读取 `${DORO_HOME}/ipc.json`（或 `--data-dir`）。
- 除 `GET /v1/health` 外，所有请求必须携带 `Authorization: Bearer <token>`，校验失败返回 `401` + `model.IPCError{Code: "unauthorized", ...}`。
- 所有非 2xx 响应统一返回 JSON `model.IPCError`。

### 8.2 完整 HTTP 端点清单

| Method | Path | Request Body / Query | Response (`200`/`201`) | 核心语义与校验 |
|---|---|---|---|---|
| `GET` | `/v1/health` | — | `{"ok":true,"pid":1234}` | 无需鉴权，存活探活 |
| `GET` | `/v1/status` | — | `model.StatusResponse` | 返回运行态、当前段、做梦态与记忆计数 |
| `GET` | `/v1/agreements` | `?all=true`（默认仅活跃） | `[]model.Agreement` | 列出约定 |
| `POST` | `/v1/agreements` | `model.AgreementAddRequest` | `model.Agreement` | **D41 硬校验**：`source_msg_id` 非空且在历史文件中存在且 `speaker=="master"`，否则 `400 {"code":"invalid_source_msg"}`；若未填 `source_quote` 自动填入历史原文；推送 `EventMemoryChanged` |
| `POST` | `/v1/agreements/{id}/remove` | — | `model.Agreement` | 软删除约定并推送 `EventMemoryChanged` |
| `GET` | `/v1/cognitions` | `?all=true`（默认仅活跃） | `[]model.Cognition` | 列出认知 |
| `GET` | `/v1/cognitions/{id}/history` | — | `[]model.CognitionVersion` | 返回指定认知完整版本历史（AC-4） |
| `POST` | `/v1/cognitions` | `model.CognitionAddRequest` | `model.Cognition` | 新增认知（v1）并递增 `CognitionStoreVersion` |
| `POST` | `/v1/cognitions/{id}` | `model.CognitionUpdateRequest` | `model.Cognition` | 更新认知（版本号 `+1`、追加 `CognitionVersion`） |
| `POST` | `/v1/cognitions/{id}/remove` | — | `model.Cognition` | 软删除认知（置顶认知由 CLI/UI 显式指定才可改） |
| `GET` | `/v1/history/recent` | `?limit=20` | `[]model.HistoryMessage` | 返回最近 N 条历史消息（按时间升序） |
| `GET` | `/v1/history/search` | `?q=<keyword>&limit=20` | `[]model.HistorySearchHit` | 跨天全文搜索历史（不区分大小写） |
| `GET` | `/v1/history/msg/{id}` | — | `model.HistoryMessage` | 精确按消息 ID 读取原文（用于核验约定出处） |
| `GET` | `/v1/reminders` | `?all=true`（默认活跃+暂停） | `[]model.Reminder` | 列出提醒与定时 |
| `POST` | `/v1/reminders` | `model.ReminderAddRequest` | `model.Reminder` | 解析 `fire_at` 或 `when`（支持 RFC3339、`YYYY-MM-DD HH:MM(:SS)`、相对时间 `+20s`/`+5m`/`+1h`/`20s`）或 `cron_expr`；持久化并推送 `EventReminderChanged` |
| `POST` | `/v1/reminders/{id}/pause` | — | `model.Reminder` | 暂停提醒 |
| `POST` | `/v1/reminders/{id}/resume` | — | `model.Reminder` | 恢复提醒 |
| `POST` | `/v1/reminders/{id}/delete` | — | `model.Reminder` | 取消/删除提醒（`ReminderCancelled`） |
| `POST` | `/v1/browser/action` | `model.BrowserActionRequest` | `model.BrowserActionResponse` | 转发给核心托管 `browser.Manager`；外部内容自动加随机 nonce 围栏 |
| `POST` | `/v1/segment/rotate` | `model.RotateRequest` | `model.SegmentState` | 标记或立即触发无感换段（支持调试与 AC-2 验证） |
| `POST` | `/v1/dream/trigger` | — | `model.DreamTriggerResponse` | 立即触发一次做梦反思并返回结构化结果（支持 AC-4 验证） |

### 8.3 `doro` CLI 命令树与防转义规范（D42）

所有接受自由文本或 JSON 的子命令（`agreement add`、`cognition add/update`、`reminder add`、`browser type/eval`）**必须同时支持 `--stdin`、`--json-stdin`、`--file <path>`**，直接以原始 UTF-8 字节读取，彻底规避 Windows `cmd.exe` / PowerShell 5.1 转义损坏。`doro --help` 顶部显式提示优先使用 `--stdin` / `--json-stdin` / `--file`。

```text
doro status
doro agreement list [--all]
doro agreement add --source-msg <id> (--text <text> | --stdin | --file <path> | --json-stdin)
doro agreement remove --id <id>

doro cognition list [--all]
doro cognition history --id <id>
doro cognition add (--text <text> | --stdin | --file <path> | --json-stdin) [--reason <r>] [--pinned]
doro cognition update --id <id> (--text <text> | --stdin | --file <path> | --json-stdin) [--reason <r>]
doro cognition remove --id <id>

doro history recent [--limit N]
doro history search <query> [--limit N]
doro history get <msg-id>

doro reminder list [--all]
doro reminder add (--when <time> | --cron <expr>) (--text <text> | --stdin | --file <path> | --json-stdin)
doro reminder pause --id <id>
doro reminder resume --id <id>
doro reminder delete --id <id>

doro browser navigate <url>
doro browser snapshot
doro browser click --target <target>
doro browser type --target <target> (--text <text> | --stdin | --file <path>) [--submit]
doro browser press-key --key <key>
doro browser screenshot [--out <path>] [--full-page] [--scale css|device]
doro browser back
doro browser tabs
doro browser eval (--script <js> | --stdin | --file <path>)
doro browser close

doro segment rotate [--reason <r>] [--force]
doro dream trigger
```

---

## 9. Core ↔ UI 通信边界（D32）

`internal/ui` 不直接调用任何业务方法，只依赖一个极窄的接口（可在 `internal/ui` 定义，由 `internal/core.Engine` 隐式实现）：

```go
type CoreBridge interface {
    Send(cmd model.Command) error
    Subscribe() (ch <-chan model.Event, unsubscribe func())
    Snapshot() model.StateSnapshot
}
```

### 9.1 UI → Core 命令流（`model.Command`）

| `CommandKind` | 主要字段 | Core 处理行为 |
|---|---|---|
| `CmdSendMessage` | `Text` | 立即将主人消息追加至当日历史 Markdown（分配 `msgID`）、广播 `EventMessageAdded`，并将 `QueueMasterMessage` 持久化入主队列 |
| `CmdCancelTurn` | — | 取消当前进行中的 ACP `Prompt` 调用 |
| `CmdRequestSnapshot` | — | 立即向订阅者推送一次完整 `EventSnapshot` |
| `CmdUpdateConfig` | `Config` | 持久化 `config.json`；若 Harness/Model 变化则关闭当前 ACP 进程并标记 `NeedsRotation=true`；广播 `EventConfigChanged` |
| `CmdSwitchHarness` | `Harness` | 更新 `AppConfig.Harness`、保存配置、关闭旧 ACP 进程、标记 `NeedsRotation=true`（`reason="harness_switched"`）并广播 `EventConfigChanged` + `EventStatusChanged` |
| `CmdRotateSegment` | `Reason` | 触发或标记换段 |
| `CmdTriggerDream` | — | 异步触发一次做梦反思并在完成后广播 `EventMemoryChanged` |
| `CmdRemoveAgreement` / `CmdUpdateAgreement` | `TargetID`, `Text` | 更新约定存储，标记 `NeedsRotation=true`（外部修改记忆需在下轮前换段生效，D40），广播 `EventMemoryChanged` |
| `CmdAddCognition` / `CmdUpdateCognition` / `CmdRemoveCognition` / `CmdPinCognition` | `TargetID`, `Text`, `Reason`, `Pinned` | 更新认知与版本号，标记 `NeedsRotation=true`，广播 `EventMemoryChanged` |
| `CmdAddReminder` / `CmdPauseReminder` / `CmdResumeReminder` / `CmdDeleteReminder` | `TargetID`, `Text`, `FireAt`, `CronExpr` | 更新提醒存储，广播 `EventReminderChanged` |

### 9.2 Core → UI 事件流（`model.Event`）

| `EventKind` | 携带字段 | UI 行为 |
|---|---|---|
| `EventSnapshot` | `Snapshot` | 全量水合界面（重启恢复全部历史对话、记忆、提醒与设置） |
| `EventMessageAdded` | `Message` | 追加气泡到主对话流并自动滚动到底部 |
| `EventTurnDelta` | `Turn` | 追加流式正文（`text_delta`）或折叠思考过程（`thought_delta`）到当前 Dot 进行中气泡 |
| `EventTurnTool` | `Turn` | 在当前轮次展示简洁工具调用状态（如“正在查提醒 / 操作浏览器”） |
| `EventTurnDone` | `Turn` | 结束流式占位，随后由 `EventMessageAdded` 落盘最终消息 |
| `EventStatusChanged` | `Status` | 刷新顶栏状态点（在线/忙碌/当前 Harness/模型/段号） |
| `EventMemoryChanged` | `Memory`（`MemorySnapshot`；兼容旧版 `Snapshot`，均缺失时回退全量水合） | 刷新记忆面板（约定、认知及版本历史、做梦与段状态） |
| `EventReminderChanged` | `Reminder`、`Trigger`（可选；兼容旧版 `Snapshot`，均缺失时回退全量水合） | 刷新提醒面板 |
| `EventReminderNotification` | `Reminder` | 在窗口最小化或托盘驻留时触发提醒高亮/托盘提示（同时 Dot 会在对话流中发出主动提醒消息） |
| `EventConfigChanged` | `Config` | 刷新设置面板 |
| `EventError` | `Error` | 在界面顶部展示可关闭的非阻断错误条 |

### 9.3 原生界面（`internal/ui`）关键行为约束

- 基于 `github.com/egoist/mygo@v0.10.0`（immediate-mode `ui.View`、`ui.List`、`ui/markdown`、`ui.TextArea`）。
- 四个视图页签/侧栏切换：**对话**（主视图）、**记忆**（约定含出处原文查验 + 认知含完整版本历史展开 + 手动触发做梦）、**提醒**（活跃/暂停/已触发列表 + 快捷新建/暂停/删除）、**设置**（切换 `claude`/`codex`/`opencode`/`custom`、配置模型/effort/Magpie URL、手动换段与运行态展示）。
- **托盘常驻（AC-8）**：监听 `win.OnClose`，非显式退出时 `e.PreventDefault(); win.Hide()` 隐藏到系统托盘（进程不退出，提醒继续触发）；托盘菜单提供“打开 Dorothy”“退出 Dorothy”；若 `mygo.NewTray` 返回 `ErrUnsupported`（如无 AppIndicator 的 Linux），降级为直接显示窗口。
- **中文与输入体验**：对话输入框使用 `ui.TextArea`（`Enter` 发送，`Shift+Enter` 换行，IME 组字态不误触发发送）；对话内容区通过 `ui/markdown` 渲染。

---

## 10. 生命循环（Life Loop）、换段与做梦状态机（`internal/core`）

1. **单主队列串行执行（D20）**：
   - `Engine` 持有唯一串行 worker goroutine，从 `storage.Queue` 按序取出 `QueuePending` 项，标为 `QueueProcessing`，执行完成后标为 `QueueDone`（失败记录 `LastError` 与 `Attempts`）。
   - 启动恢复：进程重启时将残留 `QueueProcessing` 项重置为 `QueuePending` 并恢复消费；历史对话自动从 `history/*.md` 加载给 UI（AC-1）。
2. **定时提醒调度器（D20、D37）**：
   - 独立 ticker（每 1 秒）扫描 `ReminderActive` 条目；对 `FireAt <= now` 的条目：
     - 持久化入队 `QueueReminderFired`（携带 `Reminder.ID` 与提醒内容）；
     - 立即广播 `EventReminderNotification`；
     - 一次性提醒标记 `ReminderFired` 并记录 `LastFiredAt`；带 `CronExpr` 的周期提醒记录 `LastFiredAt` 并计算下一次 `FireAt`。
   - 主队列消费 `QueueReminderFired` 时唤醒当前 ACP 会话（若已空闲回收则按 D39 恢复或换段），生成 Dot 的自然中文提醒消息并追加历史 + 推送 UI（AC-5）。
3. **无感换段状态机（D8、D14、D40）**：
   - **发送前检查（`beforeDelivery`）**：
     - 外部变更标志 `SegmentState.NeedsRotation == true`（UI 改记忆、做梦更新认知、切 Agent/模型、显式请求换段）；
     - 闲置过期：`now - LastReplyAt >= IdleMinutes` 且 `EstimatedTokens >= IdleMinTokens`，或跨自然日。
   - **回复后检查（`afterTurn`）**：
     - 上下文水位：`EstimatedTokens >= MaxTokens` 或 `TurnCount >= MaxTurns` → 置 `NeedsRotation = true`（默认懒换段，下次发消息前执行）。
   - **执行换段流程**：
     1. 若旧段 ACP 会话仍存活且 `EstimatedTokens > 8000`，向旧段追加 `persona.BuildHandoffPrompt()` 生成结构化交接摘要（设超时保护，失败则降级保留旧摘要 + 最近对话原文）；
     2. 关闭旧 ACP 会话，创建新 `SegmentID` 并调用 `acpclient.NewSession`；
     3. 组装 `persona.BuildWakeupPrompt(...)`（三时态唤醒包 + 本轮消息）单轮融合发送给新会话；
     4. 持久化更新 `SegmentState`（新 `SegmentID`、新 `ACPSessionID`、`TurnCount=1`、清零 `NeedsRotation`）。
4. **后台“做梦”反思（D37）**：
   - 周期检查：距 `LastDreamAt >= IntervalHours`、主会话连续空闲 `>= IdleMinutes`、距 `LastFailureAt >= 2h` 且存在自 `LastDreamHistoryMsgID` 之后的新历史消息；也支持通过 UI/CLI 显式立即触发（跳过空闲等待）。
   - 执行方式：读取当前 `CognitionStoreVersion` 与新历史片段，起一次性短 ACP 会话（不向主人发消息、不挂写约定/提醒权限），发送 `persona.BuildDreamPrompt(...)`，经 `persona.ParseDreamResult` 解析后调用 `storage.ApplyDreamOps(baseVersion, res)` 原子更新认知版本历史；若产生有效变更则置 `NeedsRotation = true` 并广播 `EventMemoryChanged`。
5. **空闲 ACP 进程回收（D19）**：
   - 后台 ticker 检查若主队列空闲且距 `LastReplyAt >= IdleReapMinutes`，调用 `acpclient.Close()` 释放子进程内存，保留 `SegmentState.ACPSessionID`；下次收到消息或提醒时自动拉起进程并按 D39 恢复会话。

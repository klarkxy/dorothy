# 阶段 1 进度记录

## 2026-12-17 16:45 — 启动阶段 1：环境盘点与四项并行实测

### 做了什么
- 完整阅读 `H:\AGENTS.md`、`plan/README.md`、`plan/p0-design/decisions.md`（D1–D38）及 `plan/p1-single-bot/README.md`。
- 盘点本机工具链与已安装 harness：Go 1.22.5（`GOCACHE=H:\Caches\go-build`，`GOTOOLCHAIN=auto`）、Node v26.10.0、rg 15.0.0；已安装 `claude`、`codex`、`gemini`、`opencode`、`kimi`、`dsh`，本机 Magpie `ds-flash` 配置可只读复用。
- 启动 4 个并行实测 worker（临时原型放在 `H:\Temp\dorothy-spikes\`，测试数据放 `H:\Temp\dorothy-dev-home\`，不改任何全局 agent 配置）：
  1. `spike-mygo`（Hydrogen）：实测 mygo 原生界面、内嵌 WebView2、托盘常驻与跨平台源码/文档评估 → `spikes/01-mygo.md`
  2. `spike-acp`（Neon）：实测 ACP Go SDK、多 harness 驱动、Claude/Codex 特殊处理、`session/load`、全自动/权限放行与 subagent 禁用 → `spikes/02-acp.md`
  3. `spike-persona`（Neon）：实测 Dot 人格与 D12 防注入效果、三时态换段无感延续 → `spikes/03-persona-rotation.md`
  4. `spike-tools`（Hydrogen）：实测 `doro` 命令行、本机 IPC/沙箱、Windows 参数转义、截图读取、Go MCP SDK 与 Playwright MCP 独立 Chrome profile → `spikes/04-tools-browser.md`

### 结论
- 4 项实测完全独立，文件归属零重叠，已全部进入并行执行。

### 下一步
- 等 4 项实测报告完成后，审阅结论并定案（更新 `plan/p1-single-bot/README.md` 的实测结论、D39+ 决策与验收标准），再设计数据形状与包边界并进入并行实现。

## 2026-12-17 17:04 — 完成四项并行实测与阶段 1 定案（D39–D45）

### 做了什么
- 收齐并审阅全部四项实测报告（零推翻 D1–D38，全部结论区分 `[实测]`/`[推断]`）：
  - [spikes/01-mygo.md](spikes/01-mygo.md)：`mygo@v0.10.0` 在 Windows 跑通原生 GPU UI + 中文/IME + 内嵌 WebView2 + 托盘隐藏（Release 11.9 MiB），零 cgo 交叉编译 darwin/linux 全通过；确认锁定 `v0.10.0`（避开 `v1.0.0-beta` 大改）并保持薄 UI。
  - [spikes/02-acp.md](spikes/02-acp.md)：`coder/acp-go-sdk@v0.20.0` 零依赖跑通 Claude / Codex / OpenCode / DSH 四家 ACP 多轮与冷重启；确定 `session/resume → session/load → 换段` 三级恢复与各家 A/B 实测通过的 subagent 禁用方案。
  - [spikes/03-persona-rotation.md](spikes/03-persona-rotation.md)：混合注入（静态 `AGENTS.md` + 动态首条 `<dorothy-memory>`）兼顾缓存、跨家通用与防 Windows CLI 截断；D12 注入 100% 拦截；去破壁纪律 + 反追问锚点实现 0 破壁；做梦 JSON 反思 5.97s 通过。
  - [spikes/04-tools-browser.md](spikes/04-tools-browser.md)：`127.0.0.1` HTTP+Bearer IPC 跨平台零依赖；所有文本/JSON 子命令内置 `--stdin`/`--json-stdin`/`--file` 防 Windows 转义坑；`ds-flash` 支持读图；官方 `go-sdk@v1.9.1` 托管 `@playwright/mcp@0.0.87` + 独立 Chrome profile 跨重启持久化通过。
- 更新 [README.md](README.md)：补全“实测结论”、新增实现决策 **D39–D45** 以及 8 条可观察的实机**验收标准（AC-1 至 AC-8）**。
- 回收已完成的 4 个 spike worker，保持 swarm 精简。

### 结论
- 阶段 1 全部技术选型已基于实测证据锁死，无阻塞项：Go 1.27+（via `GOTOOLCHAIN=auto`）、`mygo@v0.10.0`、`bbolt`、`coder/acp-go-sdk@v0.20.0`、`modelcontextprotocol/go-sdk@v1.9.1`。

### 下一步
- 提交实测报告与定案文档（首个可验证提交）。
- 设计阶段 1 完整数据形状与互不重叠的 Go 包边界，先搭建 `go.mod` 与共享类型脚手架，再并行派发各包实现。

## 2026-12-17 17:10 — 完成数据形状与包边界脚手架（`internal/model`）

### 做了什么
- 建立 Go 模块 `dorothy`（`go 1.27.3` via `GOTOOLCHAIN=auto`），锁定四个实测通过的核心依赖：`bbolt v1.4.3`、`coder/acp-go-sdk v0.20.0`、`modelcontextprotocol/go-sdk v1.9.1`、`egoist/mygo v0.10.0`。
- 完成纯标准库零依赖的共享数据契约 `internal/model`（`types.go`、`config.go`、`protocol.go`、`model_test.go`），覆盖全部领域模型、配置读写、UI ↔ Core 可序列化 `Command`/`Event` 边界与 `doro` HTTP IPC DTO，单元测试全通。
- 输出完整包边界与协议规格文档 [architecture.md](architecture.md)，划分 8 个互不重叠的内部包与 2 个可执行入口（`cmd/dorothy`、`cmd/doro`）。

### 结论
- 共享契约已稳定，Wave 1 四个底层包（`storage`、`persona`、`acpclient`、`browser`）完全解耦，可并行实现与单测。

### 下一步
- 并行启动 Wave 1 四个包的实现与单测，验收后提交并推进 Wave 2（`core`、`cli`、`ui`）。

## 2026-12-17 17:17 — 完成 Wave 1 底层四包实现与单测

### 做了什么
- 并行实现并通过单元测试 + `go vet`：
  - `internal/storage`：bbolt 单文件 KV（约定、带完整版本历史的认知与乐观锁 `ApplyDreamOps`、提醒、持久化主队列与重启恢复、会话段状态）+ 按天只追加 Markdown 历史日志（含 D41 `VerifyMasterMessage` 强校验与跨天检索）。
  - `internal/persona`：幂等工作区 `AGENTS.md`/`CLAUDE.md`/`GEMINI.md` 同步、随机 8 位 hex nonce 围栏、三时态 `<dorothy-memory>` 唤醒拼装、交接摘要与做梦反思提示词及 JSON 解析。
  - `internal/acpclient`：基于 `coder/acp-go-sdk@v0.20.0` 的标准 ACP 客户端、`claude`/`codex`/`opencode`/`custom` 四档工作区隔离 `HarnessProfile`、D39 `session/resume → session/load` 回退（带回放静默开关）、权限自动放行与 Windows Job Object / Unix 进程组零孤儿清理（含真实 stdio mock ACP 子进程测试与 Linux 交叉编译验证）。
  - `internal/browser`：基于 `modelcontextprotocol/go-sdk@v1.9.1` 的核心托管 `@playwright/mcp` 管理器、独立 Chrome profile 持久化、schema 适配（`target`/`scale`）与 D41 外部内容围栏。
- 补齐 `go.sum` 中 `go-sdk` 与 `mygo` 的传递依赖校验和，全仓 `go test ./...` 与 `go vet ./...` 全部通过。

### 结论
- 五个底层包（`model`、`storage`、`persona`、`acpclient`、`browser`）稳定可用，互不耦合。

### 下一步
- 启动 Wave 2 三个完全解耦的并行包：`internal/core`、`internal/cli` + `cmd/doro`、`internal/ui`；随后收口 `cmd/dorothy` 入口并进入实机验收。

## 2026-12-17 17:30 — 完成 Wave 2 核心引擎、`doro` 命令行与 `mygo` 原生界面

### 做了什么
- 并行实现并通过全量 `go test ./...` 与 `go vet ./...`：
  - `internal/core`（7/7 测试通过）：`Engine`（实现 `CoreBridge` 的 `Send`/`Subscribe`/`Snapshot`）、持久化串行主队列（含崩溃恢复）、隐藏连续会话与 D39/D40 换段状态机、秒级提醒调度与主动唤醒、空闲进程回收、隔离做梦反思执行器、以及 `127.0.0.1` HTTP+Bearer IPC 服务（含 D41 约定出处硬校验）。
  - `internal/cli` + `cmd/doro`（8/8 测试通过，`go build ./cmd/doro` 通过）：完整 `doro` 命令树、`--stdin`/`--json-stdin`/`--file` 原始 UTF-8 防转义通道、前置/后置 flag 兼容、`#` 路径转义与 `ipc.json`/环境变量自动发现。
  - `internal/ui`（7/7 `ui.Tester` / `ui.Render` 测试通过）：基于 `mygo@v0.10.0` 的暗色管家原生桌面界面（对话流/Markdown/IME 安全输入框、记忆面板含约定出处与认知完整版本历史及手动做梦、提醒面板、设置切换 Harness 与诊断卡）与系统托盘关窗隐藏，严格仅依赖 `internal/model` + `mygo`。

### 结论
- 全部 8 个内部包与 `cmd/doro` 均已实现并通过测试，模块边界完全符合 [architecture.md](architecture.md)。

### 下一步
- 实现 `cmd/dorothy/main.go` 组装完整桌面程序（保持 D12 边界，不向 agent IPC 暴露伪造主人消息入口），编译 `dorothy.exe` 与 `doro.exe`，随后启动实机验收（AC-1 至 AC-8）。

## 2026-12-17 17:35 — 完成 `cmd/dorothy` 集成、双端编译、跨平台交叉编译与托盘冒烟

### 做了什么
- 实现 `cmd/dorothy/main.go` 与 `cmd/dorothy/main_test.go`（4/4 单测通过，`go vet ./...` 零告警），支持 GUI 默认模式、`--headless`（stdio JSON-lines 命令/事件边界，严格守住 D12）、`--render-tabs`、`--smoke-tray` 以及 `--data-dir`/`--harness`/`--model`/`--effort`/`--magpie-url` 覆写。
- 编译产出 `bin/dorothy.exe`（26.6 MB）与 `bin/doro.exe`（10.1 MB）；验证零 cgo 交叉编译 `darwin/arm64` 与 `linux/amd64` 均 exit 0。
- 在 `H:\Temp\dorothy-dev-home\smoke-integrator\` 上跑通实机 `--smoke-tray`：实测关窗隐藏托盘（`visible=false, destroyed=false`）、托盘恢复（`visible=true, destroyed=false`）、渲染全部 4 个原生视图 PNG 并干净退出清理 `ipc.json`。

### 结论
- 阶段 1 完整桌面原型已可运行。

### 下一步
- 启动实机端到端验收（AC-1 至 AC-8），在真实运行的 `dorothy.exe` + `doro.exe` + Magpie `ds-flash` + 多家 ACP Agent + 独立 Chrome Profile 上逐条验证，收集证据到 `plan/p1-single-bot/evidence/` 并撰写 `plan/p1-single-bot/acceptance.md`；如发现真实缺陷立即修复并复测。

## 2026-12-17 17:53 — 完成实机端到端验收（AC-1 ～ AC-8 全通过）与阶段 1 总结

### 做了什么
- 在真实编译产物 `bin/dorothy.exe` 与 `bin/doro.exe` 上，以完全隔离目录 `H:\Temp\dorothy-dev-home\acceptance` 对接本机 Magpie `ds-flash`、Claude ACP（`@agentclientprotocol/claude-agent-acp`）、OpenCode ACP（`opencode acp`）、核心托管 `@playwright/mcp` 独立 Chrome Profile 与真实原生 `mygo` 窗口/托盘执行全套 AC-1 至 AC-8 验收。
- 首轮验收期间发现一个真实缺陷：`internal/core/session.go` 的 `formatToolSummary` 按字节切片截断中文工具摘要，导致历史 Markdown 出现损坏 UTF-8 字节。已立即修复为按 rune 截断、补充回归测试 `TestFormatToolSummaryUTF8Safe`（commit `678082f`），重编 `bin/dorothy.exe` 与 `bin/doro.exe` 并重跑完整全量 AC-1 ～ AC-8 复测。
- 全部 8 项验收标准 **8/8 PASS**，完整报告见 [acceptance.md](acceptance.md)，脱敏证据（JSON 导出、历史摘录、网页截图与 4 张原生 UI 截图、`tray-smoke.json`、14 个全局配置前后 SHA-256 对比）归档于 [evidence/](evidence/)。

---

## 阶段 1 最终总结

### 1. 怎么构建与启动

前置要求：本机安装 Go（推荐开启 `GOTOOLCHAIN=auto`，依赖 `go 1.27.3+`）、Node.js，以及至少一家 ACP Agent（如 `claude-agent-acp`、`codex-acp` 或 `opencode`）；使用浏览器功能需本地可发现 `@playwright/mcp/cli.js`（或设置 `DOROTHY_PLAYWRIGHT_MCP_JS`）。

```powershell
# 1) 构建双端可执行文件（输出到 gitignored 的 bin/ 目录）
$env:GOTOOLCHAIN = "auto"
go build -o bin/dorothy.exe ./cmd/dorothy
go build -o bin/doro.exe ./cmd/doro

# 2) 使用隔离数据目录启动桌面应用（开发期不污染真实 Home 目录）
.\bin\dorothy.exe `
  --data-dir H:\Temp\dorothy-dev-home\run1 `
  --doro-bin-dir H:\Code\dorothy\bin `
  --harness claude `
  --model "remote-magpie/group/deepseek-v4.1-flash[1m]" `
  --effort low

# 3) 切换为 OpenCode ACP（使用环境变量传入网关密钥，绝不落盘明文）
.\bin\dorothy.exe `
  --data-dir H:\Temp\dorothy-dev-home\run1 `
  --doro-bin-dir H:\Code\dorothy\bin `
  --harness opencode `
  --model "remote-magpie/group/deepseek-v4.1-flash" `
  --magpie-url "http://127.0.0.1:3425"

# 4) 调试/验证辅助模式
.\bin\dorothy.exe --data-dir H:\Temp\dorothy-dev-home\run1 --headless              # stdio JSON-lines 命令/事件模式
.\bin\dorothy.exe --data-dir H:\Temp\dorothy-dev-home\run1 --smoke-tray <out-dir>  # 真窗托盘冒烟与 4 视图截图
.\bin\doro.exe --data-dir H:\Temp\dorothy-dev-home\run1 status                     # 查询运行状态
```

### 2. 已验证项

- **单元测试与静态检查**：全仓 9 个包 `go test ./...` 与 `go vet ./...` 全部通过（含 mock stdio ACP 子进程、bbolt 崩溃恢复与乐观锁、`ui.Tester` 交互与 IME 渲染、UTF-8 截断回归）。
- **跨平台构建**：Windows 本机零 cgo（`CGO_ENABLED=0`）交叉编译 `darwin/arm64`、`linux/amd64` 均 exit 0。
- **实机验收 8/8 PASS**（见 [acceptance.md](acceptance.md)）：
  - **AC-1 重启续聊**：关闭重启后历史完整回显，无缝续接 `seg-001` 并准确回忆出差事实。
  - **AC-2 无感换段**：`seg-001` → `seg-002`（全新 ACP `session_id`）准确回忆并经受直接破壁拷问（0 破壁、0 内部 ID 泄露）。
  - **AC-3 约定出处与防注入**：Dot 写入 `a1` 带可核验 `source_msg_id` 与原文摘录；伪造出处被核心层 `400 invalid_source_msg` 硬拦截；网页提示注入被忽略且 0 越权写入。
  - **AC-4 认知版本演进**：两轮真实 `doro dream trigger` 产出 `c1`/`c2`/`c3` 及 `v1 → v2` 完整历史版本，原生记忆界面展开可见，且未改动约定。
  - **AC-5 主动提醒唤醒**：15 秒提醒 `r2` 准时触发 `EventReminderNotification`，持久化主队列唤醒 Dot 主动发出提醒消息。
  - **AC-6 托管浏览器操作**：独立 `--user-data-dir` Chrome 完成表单填写、点击提交与截图读图，不影响宿主日常 Chrome。
  - **AC-7 多 ACP Agent 切换**：同数据目录实时从 `claude` 切到 `opencode` 正常续聊与调 `doro`，两家均确认禁用内置 subagent。
  - **AC-8 原生界面与托盘常驻**：真窗关窗隐藏托盘不退出、托盘恢复正常、4 视图 PNG 视觉核验完整、退出 0 孤儿进程、14 个全局配置 0 改动。

### 3. 已知问题与限制

1. **非 Windows 平台仅完成零 cgo 交叉编译与源码评估**：本机为 Windows 11，macOS 与 Linux 的真机桌面、托盘（`libayatana-appindicator3`）与 Chrome 路径发现尚未在实机运行，属于 `[推断]`。
2. **Playwright MCP 路径自动发现**：当前优先读配置 `BrowserConfig.PlaywrightMCPJS` / 环境变量 `DOROTHY_PLAYWRIGHT_MCP_JS` 或本机常见 `node_modules/@playwright/mcp/cli.js`；面向外部用户发布前需要提供一键安装引导或内置依赖检查提示。
3. **`doro browser screenshot --out` 相对路径**：传入相对文件名时由 Playwright MCP 相对 agent 工作区目录解析，传绝对路径或不传 `--out` 时才落盘到 `<data-dir>/screenshots/`；后续可在 `internal/browser` 统一把相对 `--out` 规范化到 `<data-dir>/screenshots/`。
4. **`mygo` 版本演进**：阶段 1 锁定 immediate-mode 稳定版 `v0.10.0`（上游已推出 retained signal-based `v1.0.0-beta.x`）；因为 `internal/ui` 严格写薄在 `CoreBridge` 上，未来择机升级 `v1.0` 正式版成本可控。
5. **Codex ACP 实机小细节**：Spike 2 已实测跑通 `codex-acp`（需 `agent-full-access` 避开 Windows 沙箱挂起）；若使用未收录在本地 catalog 的自定义网关模型，Codex 会在回复前附带一行 metadata warning，可在隔离 `CODEX_HOME` 下补 catalog 消除。

### 4. 下一阶段（阶段 2）建议

1. **多任务委派与槽位池（D19/D20）**：在 `internal/core` 引入主会话预留槽位 + 后台任务槽位池与 `wait(ticket)` 挂起机制，支持 Dot 将耗时任务拆给独立无记忆子会话（D29）并由主队列回传结果。
2. **App 扩展面与通用 MCP → `doro` 桥接（D13/D15）**：定义带版本号的 App 清单格式，将 `internal/browser` 的单一 MCP 托管抽象为通用 MCP App 管理器，按需在 `doro --help` 动态挂载/卸载子命令，并调研 MCP Apps 标准覆盖网页 → Dot 消息入口。
3. **侧边栏浏览器 CDP Screencast（D22）**：基于当前核心已托管的 Playwright 浏览器，专项实测 CDP screencast 帧率、中文 IME 组字转发、剪贴板、文件对话框与高分屏缩放，再决定是否接入原生侧边栏。
4. **跨平台真机冒烟与打包**：在 macOS 和 Linux（X11/Wayland）补跑原生 UI、托盘与 ACP 子进程回收实机验证，并补齐 `@playwright/mcp` 环境检测与引导。

## 2026-12-17 19:55 — 按体验反馈重做 ACP/模型接入与竖条对话界面（D46–D47）

### 做了什么
- **全量具体 ACP 目录与动态模型探测（D46，commit `26e035b`）**：
  - 参照 `H:\Code\DeepSeek-Bot` 的 `local-agents` 实现，在 `internal/acpclient`、`internal/model`、`internal/core` 落地 23 家内置具体 ACP CLI 目录 + 自定义 ACP 条目，自动扫描本机安装路径（在本机自动识别出 10 家可用 ACP CLI）并在 Windows 下解包 `.cmd` shim 直调 `node`/原生程序。
  - 支持从 ACP `configOptions`、`modes.availableModes` 与旧协议 `models.availableModels` 动态读取模型/思考强度/模式，提供按需 `ProbeAgent` 探测与 `session/set_model` 回退，补齐 `NO_PROXY` 环回保护。
- **无侧边栏竖条对话界面重做（D47）**：
  - 彻底移除 180px 左侧导航栏与后台面板噪音；窗口重构为 `460×780` 无边框紧凑竖条（`TitleBarHidden` + `.DragWindow()` + 托盘隐藏），为后续向右展开浏览器/App 侧边留出自然形态。
  - 采用参照 Margo 的浅/深双色克制配色（默认跟随系统），Dot 回复无边框排版在画布上，主人消息用柔和无框气泡；记忆、提醒、设置与全量 Agent/模型选择器均收进点击才展开的轻量浮层，底层诊断默认折叠隐藏。
- 全仓 `go test -count=1 ./...`、`go vet ./...` 全部通过，重新编译 `bin/dorothy.exe`、`bin/doro.exe`，重跑 `--smoke-tray` 验证托盘隐藏与恢复并更新 [evidence/ui/](evidence/ui/) 全部 5 张新版 460×780 截图（含 [agents.png](evidence/ui/agents.png)）。

### 结论
- 界面形态、视觉克制度与 ACP/模型通用接入均已对齐要求并实测通过。

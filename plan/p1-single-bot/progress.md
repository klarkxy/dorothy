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

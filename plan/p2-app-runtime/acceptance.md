# 阶段 2 整体验收报告与平台证据归档（P2-20 · V2-01 ～ V2-78）

> **D158 验证边界声明**：本报告记录阶段 2 全部 18 项开发交付（P2-02 ～ P2-19）合入后的**同一集成版本**开发期验收结果。所有自动化测试均在空数据目录（`t.TempDir()`）中执行，使用真实本地 Core / `bbolt` 存储 / 按段 Markdown 文档 / 本地 IPC / 协议兼容模拟 ACP / 模拟外部 MCP & CLI / 故障注入与离线渲染。**真实 ACP 底座登录与模型推理、真实原生 WebView2/WebKit/WebKitGTK 桌面交互、真实高分屏/缩放行为及真实 Chrome/Playwright 浏览器操作统一标记为「待实测」**，绝不将模拟结果冒充实机通过。在主人完成实机补验前，不宣称单机日用或对应平台已完成最终验收。阶段 1 历史验收记录（[p1-single-bot/acceptance.md](../p1-single-bot/acceptance.md)）仅作行为回归对照，不替代本版证据。

- **验收任务**：[P2-20 / Issue #22](https://github.com/klarkxy/dorothy/issues/22)
- **验收日期**：2026-12-20
- **验证平台**：`windows/amd64`（Go `go1.27.3 windows/amd64`）
- **被测集成基线**：
  - `origin/main`（已合入全部 P2-02 ～ P2-19）：`880573305007f2b04132db70cc52d65e8a4903b1`
  - 合并 PR #92 编译修复（`fix/p304-classify-delegation-error`）：`5a18413682c537a8a5858eca4e9cffd74992b263`
  - P2-20 验收与 Windows 跨平台修复提交：见本次 PR Head（验证命令与结果均基于同一集成构建）
- **验收结论（开发期）**：
  - **构建与静态检查**：`go build ./...` **PASS**，`go vet ./...` **PASS**
  - **全量测试回归**：`go test -count=1 ./...` **11/11 含测包 100% PASS（12/12 Go 包全部构建通过，0 FAIL，0 SKIPPED 绕过；`cmd/doro` 无测试文件）**
  - **P1 回归（AC-1 ～ AC-8）**：**8/8 开发期自动化/模拟回归通过**（AC-2、AC-5、AC-8 有意演进已单列标注；真实 ACP / 托盘 / 浏览器实机项标「待实测」）
  - **V2-01 ～ V2-78 全量清单**：**78/78 具备开发期自动化/模拟验证证据（0 失败）**；其中涉及真实底座/原生桌面/真实浏览器的实机项均按 D158 明确标为「待实测」

---

## 1. 集成版本发现并修复的平台缺陷（Windows）

在 `windows/amd64` 上对合并后的主干执行全量 `go test -count=1 ./...` 时，捕获并修复了 4 处真实 Windows 跨平台问题（未削弱任何 Unix/Linux/macOS 安全断言）：

1. **`internal/core/engine.go`（`removeDiscoveryFile`）**：Windows 上关闭 Core 时，并发轮询 `ipc.json` 的本地客户端（如 `RemoteBridge`）可能短暂持有读句柄导致 `os.Remove(ipcPath)` 触发共享冲突（`ERROR_SHARING_VIOLATION`），造成 `TestRemoteBridgeCoreStopOfflineAndRestartReconnect` 偶发失败。增加仅在 Windows 触发的有界短重试（15 × 15ms），解决关停竞态。
2. **`internal/core/actions_auth_test.go`（V2-70 同账号边界测试）**：Windows 通过 ACL 而非 POSIX 模式位控制文件权限，Go 的 `os.Stat` 对可写文件合成 `0666`。修复为在 Unix/macOS 严格保留 `"0600"` 断言，在 Windows 上如实核验 `FileMode` 与 `os.Stat` 一致且 `OSLevelSandbox=false`、`SameUIDReadable=true`、`BoundaryNote` 非空（符合 D158 诚实披露）。
3. **`internal/ui/p214_webview_sidebar_test.go`（V2-08 窄屏附件保留测试）**：`State.AddAttachments` 调用 `filepath.Clean`，Windows 上 `/tmp/narrow-note.md` 归一化为 `\tmp\narrow-note.md`。修复为使用 `filepath.Clean` 进行跨平台路径比对。
4. **`internal/ui/p217_external_mcp_apps_test.go`（V2-19 CLI 写后回读测试）**：原测试写出 POSIX `mock-cli.sh`，在 Windows 上无法作为 Win32 可执行文件运行。改用 Go 跨平台测试子进程模式（`os.Executable()` + `TestP217MockCLIHelperProcess`），与 `internal/capability` 保持一致。

---

## 2. 全量构建与测试命令结果（同一集成版本）

在 `windows/amd64`（`go1.27.3`）上对同一集成构建连续执行以下全部命令，均返回退出码 `0`：

```powershell
go build ./...
go vet ./...
go test -count=1 ./...
```

| 包路径 | 结果 | 耗时 | 说明 |
|---|---|---|---|
| `dorothy/cmd/doro` | `[no test files]` | — | `go build` & `go vet` PASS；CLI 行为覆盖于 `internal/cli` |
| `dorothy/cmd/dorothy` | **PASS** | `5.459s` | 启动入口、attach-first 单 Core 守护、headless 协议与渲染 |
| `dorothy/internal/acpclient` | **PASS** | `3.451s` | ACP 协议替身、`session/fork`、Registry、登录指纹隔离与回落核对 |
| `dorothy/internal/browser` | **PASS** | `0.529s` | 浏览器边界、D41 nonce 围栏、主控接管与断线不重放 |
| `dorothy/internal/capability` | **PASS** | `3.244s` | CLI/Stdio MCP 接入、四态结果、写后回读、受限轮询与插件导入校验 |
| `dorothy/internal/cli` | **PASS** | `2.771s` | `doro` 全命令面、受限 Shell 拒回退、工作空间/段/任务/反射/能力 CLI |
| `dorothy/internal/core` | **PASS** | `122.308s` | 单 Core、授权、提醒、多端、段拓扑、热交接、摘要主干、任务接手、Batch/PTC、持久反射及 **P2-20 Core 集成验收（4/4 PASS）** |
| `dorothy/internal/deepui` | **PASS** | `0.169s` | DeepUI 流式解析、公式求值与降级 |
| `dorothy/internal/model` | **PASS** | `0.324s` | 协议、配置、段/任务/反射/能力模型序列化 |
| `dorothy/internal/persona` | **PASS** | `0.294s` | 三时态唤醒、热交接与做梦模板、D41 外部内容包裹 |
| `dorothy/internal/storage` | **PASS** | `0.995s` | `bbolt` 事务、提醒账本、四态写意图、按段 Markdown 封存与索引重建 |
| `dorothy/internal/ui` | **PASS** | `47.406s` | 侧边 WebView 容器、内置 4 大系统 App、看板、MCP Apps、通用观察、App Context 协作、断线重连及 **P2-20 桌面集成验收（2/2 PASS）** |

专项 P2-20 新增端到端验收用例实测：
- `go test -count=1 -v -run TestP220 ./internal/core`：**4/4 PASS**（`8.055s`）
  - `TestP220_V201_P1RegressionAC1ThroughAC7OnIntegratedP2Build`（`0.37s`）
  - `TestP220_V233_V245_V202_FreshBootModelFreeMultiClientAndCoreRestart`（`5.99s`）
  - `TestP220_V265_V266_V267_V268_SegmentDAGPassivePreemptionTakeoverAndCrashRestart`（`0.19s`）
  - `TestP220_V272_V275_V277_UnifiedReflexBatchPTCAndPersistentRuleAcrossRestart`（`0.13s`）
- `go test -count=1 -v -run TestP220 ./internal/ui`：**2/2 PASS**（`8.729s`）
  - `TestP220_DesktopIntegratedAcceptanceAndAC8Regression`（`2.46s`）
  - `TestP220_WritingCollabUniversalObserveAndAppContextIntegration`（`0.00s`）

---

## 3. 阶段 1 回归对照（V2-01 · AC-1 ～ AC-8）

在空数据目录从零初始化，于同一 P2 集成版本运行 `TestP220_V201_P1RegressionAC1ThroughAC7OnIntegratedP2Build`、`TestP220_DesktopIntegratedAcceptanceAndAC8Regression` 及全套包内回归测试：

| P1 编号 | 原始场景 | 开发期状态 | 实机状态 | 阶段 2 有意变化与集成证据 |
|---|---|---|---|---|
| **AC-1** | 重启续聊（D8/D19） | 仅模拟／离线（自动化通过） | 待实测（真实 ACP） | 空目录启动写主消息 → 干净关停 → 同目录重启后 `EventSnapshot` 与 `seg-0001` 完整续接。见 `TestP220_V201_P1RegressionAC1ThroughAC7OnIntegratedP2Build` |
| **AC-2** | 无感换段（D8/D14/D40） | 仅模拟／离线（自动化通过） | 待实测（真实模型无破壁语气） | **有意演进（D160/D162/D165）**：历史由按日单文件升级为 `history/segments/YYYY-MM/<seg-id>.md`，段末趁热写入 `[handoff:seg-0001]` 封存只读，新段由 Core 零推理注入近期 K 段摘要主干滑动窗。见 `TestP220_V201_*`、`TestP209_V210_V266_*` |
| **AC-3** | 约定出处校验 + D12/D41 防护 | 自动化通过 | 待实测（真实网页注入） | `master` 原话写入成功并核验 `source_quote`；伪造 ID（`400 invalid_source_msg`）与未合入分叉的 `fork-brief` 均被硬拒绝。见 `TestP220_V201_*`、`TestP207_V260_*` |
| **AC-4** | 认知可查看、带版本（D18/D37） | 自动化通过 | 待实测（真实做梦模型） | 认知 `c1` 完整演进 `v1 → v2` 且不改动约定 `a1`；做梦仅扫描主线可达已封存段，隔离未合入实验分叉（D162/V2-09）。见 `TestP220_V201_*`、`TestP207_V260_*` |
| **AC-5** | 提醒到点触发并唤醒 Dot（D20/D37） | 自动化通过 | 待实测（系统级通知/实机唤醒） | **有意演进（D98）**：拆分纯确定性通知（`needs_inference=false`，**0 次推理调用**，直接登记账本并通知）与需推理跟进（`needs_inference=true`，入队唤醒 Dot）。见 `TestP220_V201_*`、`TestP205_V234_*` |
| **AC-6** | 操作网页完成简单任务（D33/D36/D43） | 仅模拟／离线（自动化通过） | 待实测（真实 Playwright/Chrome） | 经 `doro browser` 受管 IPC 路径调用模拟浏览器动作并保留 D41 随机 nonce 外部内容围栏。见 `TestP220_V201_*`、`internal/browser` |
| **AC-7** | 切换另一家 ACP Agent 仍可运行（D9/D34） | 仅模拟／离线（自动化通过） | 待实测（真实双家 ACP CLI） | `CmdSwitchHarness` 实时从 `claude` 切至 `opencode`，自动封存旧段并开启新段，身份、约定、认知、提醒完整延续。见 `TestP220_V201_*` |
| **AC-8** | 托盘常驻与原生界面可用（D21/D23/D32） | 仅模拟／离线（自动化通过） | 待实测（原生桌面窗口/托盘/WebView2） | **有意演进（D80/D105）**：主对话、输入、窗口与托盘保留原生外壳，设置/记忆/日程/看板统一由侧边 WebView App 承载；缺少 WebView 时退回最小恢复入口且 Core 持续运行。见 `TestP220_DesktopIntegratedAcceptanceAndAC8Regression`、`TestP215_V244_*` |

---

## 4. 首次启动与同版本重启恢复核验（delivery.md §4）

| 断点 / 核验点 | 验证内容 | 实测结果 | 自动化证据 |
|---|---|---|---|
| **空目录首次启动** | 独立空目录初始化配置、`bbolt`、唯一 `main` 分支引用及首个段文档 `history/segments/YYYY-MM/seg-0001.md` | **PASS**（0 依赖阶段 1 迁移） | `TestP220_V201_*`、`TestP220_V233_V245_V202_*` |
| **单写入者与调度锁** | 同一目录并发启动第二个 `StartLocal` 被拒绝且不破坏 `ipc.json` | **PASS** | `TestP220_V233_V245_V202_*`、`TestLocalCoreDoesNotWriteWithoutStoreOwnership` |
| **无模型提醒跨重启不重投** | 全客户端断开、时钟越过工作日 08:00 触发一次确认记录并标待查看；同版本重启后再次扫描不重复触发，下次时间推进至次日 08:00，推理次数为 0 | **PASS**（`starts=0, prompts=0, triggers=1`） | `TestP220_V233_V245_V202_*`、`TestP205_V235_*` |
| **段拓扑索引从 Markdown 重建** | 对全新空 `bbolt` 执行 `RebuildSegmentIndexFromDocs` 从 `history/segments/` 段头完整恢复 `main` 头段与封存交接元数据 | **PASS** | `TestP220_V233_V245_V202_*`、`TestSegmentDocStoreSandwichSealedReadOnlyAndRebuild` |
| **外部写入发出后崩溃 + 迟到旧实例** | `create_pr` 未决写入与累计重试次数持久化至检查点；重启后先查远端，未知状态锁定不重放；远端确认 `PR#920` 后复用并跨底座接手 `b-cli/Neon`；已封存旧尝试迟到写入被拒绝 | **PASS** | `TestP220_V265_V266_V267_V268_*`、`TestP210_V267_*` |
| **已取消任务/提醒与撤权规则不复活** | 重启前取消的任务、删除的提醒、撤销的反射授权在重启后均保持终止/拒绝态，不重放旧结果 | **PASS** | `TestP220_V265_V266_V267_V268_*`、`TestP220_V272_V275_V277_*`、`TestP220_DesktopIntegratedAcceptanceAndAC8Regression` |
| **桌面断线重连与游标重置** | Core 关停期间桌面进入 `core_offline` 并保留本地未发草稿；Core 同版本重启后桌面自动重连新 `InstanceID`、清除过期横幅且不丢事件/不重复提醒 | **PASS** | `TestP220_DesktopIntegratedAcceptanceAndAC8Regression`、`TestRemoteBridgeCoreStopOfflineAndRestartReconnect` |

---

## 5. Issue #22 重点抽查对照（6 项核心路径）

| 编号 | 重点场景 | 开发期状态 | 实机状态 | 核心实测事实 |
|---|---|---|---|---|
| **V2-01** | 有 Agent 时对照 AC-1 ～ AC-8 | 仅模拟／离线（自动化通过） | 待实测 | `TestP220_V201_*` + `TestP220_DesktopIntegratedAcceptanceAndAC8Regression` 全通过；AC-2/5/8 有意演进完整验证 |
| **V2-02** | 移除可选工具、页面与检索服务保留 ACP | 自动化通过 | 待实测（真实 ACP） | 缺失可选能力在对应 `/v1/capabilities/invoke` 入口单独报错提示，主对话/提醒/约定/认知/按段历史正常运行（`TestP220_V233_V245_V202_*`、`TestP213_V202_*`） |
| **V2-33** | 新环境无 Agent 留言、设提醒、重启 | 自动化通过 | 待实测（真实 OS 通知） | 主人原话仅记录 1 次并标待处理，离线设置修复与提醒管理正常，重启后零重复、**0 次推理调用**（`TestP220_V233_V245_V202_*`、`TestP205_V233_*`） |
| **V2-45** | 无 GUI/WebView/模型启动 Core + 双 CLI + 桌面 | 自动化通过（桌面为模拟桥接） | 待实测（真实桌面） | 单一写入者/调度器/主线 `main`，竞争启动拒绝，双 CLI 并发与桌面重连均不重复触发提醒（`TestP220_V233_V245_V202_*`、`TestP220_DesktopIntegratedAcceptanceAndAC8Regression`） |
| **V2-67** | 外部写入崩溃 + 重启 + 旧实例迟到 + 接手断线 | 仅模拟／离线（自动化通过） | 待实测（真实远端 PR） | 检查点保留未决写入与累计重试次数，未知不重放，确认后复用 `PR#920`，旧封存尝试迟到回执被拒绝（`TestP220_V265_V266_V267_V268_*`、`TestP210_V267_*`） |
| **V2-75** | PTC 1,000 条授权记录分组 + 故障/注入/超预算 | 自动化通过 | 不涉及实机依赖 | 仅回传摘要与覆盖范围（0 原始正文泄露、0 越权项目泄露），清晰区分空集合/未知/超预算不完整，伪造指令保持为纯数据，预算不可重置（`TestP220_V272_V275_V277_*`、`TestP211V275*`） |

---

## 6. V2-01 ～ V2-78 全量验收证据矩阵（D158 分层）

> **图例**：
> - `自动化通过`：纯 Core / 存储 / IPC / CLI / 调度 / 授权 / 段拓扑 / 反射逻辑，无外部实机硬件依赖，由真实代码路径自动化验证通过。
> - `仅模拟／离线`：核心业务与状态机在集成版本自动化通过，但外部底座（ACP）、外部服务（MCP/CLI/GitHub）、桌面 WebView 或浏览器为协议兼容替身/离线渲染，对应实机能力标「待实测」。

| 编号 | 验收场景 | 开发期结论 | 实机结论 | 集成验证测试证据 |
|---|---|---|---|---|
| V2-01 | 有 Agent 时对照阶段 1 AC-1 ～ AC-8 | 仅模拟／离线 | 待实测（真实 ACP/桌面/浏览器） | `core.TestP220_V201_P1RegressionAC1ThroughAC7OnIntegratedP2Build`, `ui.TestP220_DesktopIntegratedAcceptanceAndAC8Regression` |
| V2-02 | 移除可选工具/页面/检索，保留 ACP | 自动化通过 | 待实测（真实 ACP） | `core.TestP220_V233_V245_V202_*`, `core.TestP213_V202_CoreWorksWithoutOptionalCapabilitiesAndHintsMissing` |
| V2-03 | 直接使用 CLI/Skill + 只读 MCP | 仅模拟／离线 | 待实测（真实外部工具） | `capability.TestV203_CLIAndStdioMCPReadOnly`, `cli.TestAppCLICommandsEndToEnd` |
| V2-04 | 同名命令冲突、空格引号、空/错/不确定四态 | 自动化通过 | 不涉及实机依赖 | `capability.TestV204_NameConflictsArgsQuotingFourStateAndEnvHygiene` |
| V2-05 | 工具更新、撤单操作、用户服务不被误杀 | 仅模拟／离线 | 待实测（真实用户守护进程） | `capability.TestV205_ToolUpdateSingleOpRevokeAndExternalProcessUntouched` |
| V2-06 | 表单 / MCP Apps / 无页面三路一致与历史不重放 | 仅模拟／离线 | 待实测（真实 MCP App WebView） | `ui.TestP217_V2_06_ThreePathConsistencyFallbackAndHistoryNoReplay`, `ui.TestMCPAppExt_ManagedToolsCallAuthChainAndHistoryNonReplay` |
| V2-07 | 页面换源、关闭后旧请求、越权访问拒绝 | 自动化通过 | 待实测（原生 WebView 导航） | `ui.TestP214_V207_ViewChannelSecurityOriginEpochAndRevocation`, `ui.TestP217_V2_07_OriginChangeCloseRevocationAndPrivilegeIsolation` |
| V2-08 | 窄屏打开详情、返回对话、关窗等提醒 | 仅模拟／离线 | 待实测（原生窄屏窗口/托盘） | `ui.TestP220_DesktopIntegratedAcceptanceAndAC8Regression`, `ui.TestP214_V208_*`, `ui.TestP215_V208_*` |
| V2-09 | 伪造约定、索引损坏重建、做梦冲突、未合入分叉隔离 | 自动化通过 | 待实测（真实做梦模型） | `core.TestP220_V201_*`, `core.TestP220_V233_V245_V202_*`, `storage.TestSegmentDocStoreSandwichSealedReadOnlyAndRebuild`, `ui.TestP215_V209_*` |
| V2-10 | 工具停用、约定撤回、封存换段与中断恢复 | 仅模拟／离线 | 待实测（真实 ACP） | `core.TestP209_V210_V266_SummarySpineWarmOfflineSealDualMergeAndRevokedAgreement`, `ui.TestP215_V210_*` |
| V2-11 | 过期审查、无关事件、重复完成去重 | 自动化通过 | 待实测（真实 GitHub 回调） | `capability.TestV211_StaleReviewIrrelevantAndDuplicateCompletion`, `core.TestP212_V2_11_V2_38_*` |
| V2-12 | 写操作发出后断线重启，先核对不重放 | 仅模拟／离线 | 待实测（真实远端写入） | `core.TestP204_V212_FourStateIntentRecoveryAndDuplicateWriteGuard`, `core.TestP210_V212_WriteDisconnectRestartVerifyNoReplay` |
| V2-13 | 内部任务 + 外部 A/42、B/42 关页重开取消与完成竞态 | 仅模拟／离线 | 待实测（真实外部工作流） | `core.TestP210_V213_*`, `ui.TestP216_V213_InternalAndExternalA42B42CloseReopenCancelAndCompletionRace` |
| V2-14 | 设置/看板共用侧边固定、切换、窄屏返回、关后重开 | 仅模拟／离线 | 待实测（原生 WebView 宿主） | `ui.TestP220_DesktopIntegratedAcceptanceAndAC8Regression`, `ui.TestP214_V214_*`, `ui.TestP216_V214_*` |
| V2-15 | 设置 App 与对话修改同一对象、同版本回显去重 | 自动化通过 | 待实测（真实 WebView 双向同步） | `ui.TestP215_V215_SettingsAppAndConversationSyncEchoDedupNoDoubleWriteOrFakeMaster` |
| V2-16 | 四类事件分流：连续输入/保存/约定/即时取消 | 自动化通过 | 待实测（原生键盘高频输入） | `ui.TestP215_V216_*`, `ui.TestP216_V216_EventClassificationAndImmediateCancelBypassingBlockedModel` |
| V2-17 | 写作选区发消息后切文档不漂移、区分草稿与保存 | 仅模拟／离线 | 待实测（真实写作 WebView） | `ui.TestP220_WritingCollabUniversalObserveAndAppContextIntegration`, `ui.TestP219_V217_*` |
| V2-18 | 主人继续编辑版本冲突保护现稿、D41 围栏 | 仅模拟／离线 | 待实测（真实编辑器冲突） | `ui.TestP220_WritingCollabUniversalObserveAndAppContextIntegration`, `ui.TestP219_V218_*` |
| V2-19 | MCP 重复/断线、CLI 写后回读、文件变动、不可观察页 | 仅模拟／离线 | 待实测（真实外部网页/MCP） | `capability.TestV219_*`, `ui.TestP217_V2_19_ReadbackConvergenceAndUnobservableExternalPages` |
| V2-20 | 看板与对话双向取消共享校验、切选中与迟到回执 | 自动化通过 | 待实测（原生看板交互） | `ui.TestP220_DesktopIntegratedAcceptanceAndAC8Regression`, `ui.TestP216_V220_*` |
| V2-21 | 设置 App 无 App Context 直接换模型零额外轮次 | 自动化通过 | 待实测（真实 WebView 设置页） | `ui.TestP215_V221_SettingsAppNoAppContextDirectModelSwitchZeroBridgeMCPOrExtraTurn` |
| V2-22 | 写作连续编辑/滚动/切焦与闲聊零上报零截图 | 仅模拟／离线 | 待实测（原生 WebView 失焦） | `ui.TestP220_WritingCollabUniversalObserveAndAppContextIntegration`, `ui.TestP218_V222_*`, `ui.TestP219_V222_*` |
| V2-23 | 引用优先、通用观察优先、无关不入模、用后释放 | 仅模拟／离线 | 待实测（真实多页协作） | `ui.TestP216_V223_*`, `ui.TestP218_V223_*`, `ui.TestP219_V223_*` |
| V2-24 | 外部页最小 TS Bridge 权限拒绝与无 Bridge 可展示 | 自动化通过 | 待实测（真实外部页面注入） | `ui.TestP217_V2_24_MinimalTSBridgeScopeNoBridgeDisplayAndDedup` |
| V2-25 | 外部 App 附加材料→移除→重附→单次发送保留来源 | 自动化通过 | 待实测（真实外部页拖拽/按钮） | `ui.TestP217_V2_25_*`, `ui.TestP219_V225_*` |
| V2-26 | 查询选区超时、视图关闭、后台事件隔离活动草稿 | 自动化通过 | 待实测（真实并发页面操作） | `ui.TestP218_V226_*`, `ui.TestP219_V226_*` |
| V2-27 | 无 TS Bridge 选区定位普通文本/input/textarea 失焦零截屏 | 仅模拟／离线 | 待实测（各平台 WebView 焦点顺序） | `ui.TestP218_V227_NoBridgePlainTextInputTextareaCaretVsRange` |
| V2-28 | 取消选择/切视图/刷新/替换节点后引用失效不飘移 | 仅模拟／离线 | 待实测（真实 DOM 重绘） | `ui.TestP218_V228_InvalidationCancelDismissSwitchReloadReplaceAndFallback` |
| V2-29 | 卡片同名操作、虚拟列表精简结构与裁剪范围标注 | 仅模拟／离线 | 待实测（真实虚拟列表 DOM） | `ui.TestP218_V229_SnapshotDuplicateActionsVirtualListAndBounds` |
| V2-30 | 渐进观察：文字零截图、局部对齐、整屏限定、高分屏缩放 | 仅模拟／离线 | 待实测（真实 Windows/macOS/Linux HiDPI） | `ui.TestP218_V230_ProgressiveScreenshotCropZoomHiDPIAndTelemetry` |
| V2-31 | 密码框、受限子页、无视觉 Agent、无法遮挡时拒绝截图 | 仅模拟／离线 | 待实测（真实 OS 敏感区域遮挡） | `ui.TestP218_V231_SensitiveRedactionRestrictedSubpageNoVisionUnmaskableAndD41Fence` |
| V2-32 | 自绘时间线有无时间码工具核实，不凭静图猜音画 | 仅模拟／离线 | 待实测（真实 Canvas 时间线） | `ui.TestP219_V232_CanvasTimelineWithAndWithoutTimecodeTool`, `ui.TestP403_V403_TimelineAppContextClipLocateAndNoTimecodeGuessing` |
| V2-33 | 新环境无 Agent 留言、设提醒、管理、重启零推理 | 自动化通过 | 待实测（真实系统通知） | `core.TestP220_V233_V245_V202_*`, `core.TestP205_V233_*` |
| V2-34 | 工作日 08:00 提醒：无模型/已连接/忙碌三态对比 | 自动化通过 | 待实测（真实系统时钟/睡眠唤醒） | `core.TestP220_V201_*`, `core.TestP220_V233_V245_V202_*`, `core.TestP205_V234_*` |
| V2-35 | 提醒触发前后中断、跨多时点补发/合并/跳过恢复 | 自动化通过 | 不涉及实机依赖 | `core.TestP205_V235_MissedPoliciesAndCrashRecovery`, `storage.TestReminderTriggerLedgerAtomicAndIdempotent` |
| V2-36 | 无模型撤回留言、暂停任务、修改目标并多次重连 | 自动化通过 | 待实测（真实 ACP 重连） | `core.TestP204_V236_OfflineParkingWithdrawAndReconnectOrder`, `core.TestP204_PR47Review_DreamExcludesWithdrawnAndRestartResumesParkedFIFO` |
| V2-37 | 轮次中换驱动、旧实例迟到、做梦掉线不推游标 | 仅模拟／离线 | 待实测（真实 ACP 掉线） | `core.TestP204_V237_MidTurnHarnessSwitchStaleCallbackAndDreamCursor` |
| V2-38 | PR 旧提交批准/缺检查/新提交通过/重复回调零推理 | 自动化通过 | 待实测（真实 GitHub PR） | `core.TestP212_V2_11_V2_38_PRStructuredWaitStaleApprovalMissingChecksAndNotifyNoMerge`, `core.TestP212_Round2_PRReadyConditionFailClosed` |
| V2-39 | 经验/做梦候选出处与历史样本+反例试跑零副作用 | 自动化通过 | 不涉及实机依赖 | `core.TestP212_V2_39_CandidateIsolationProvenanceTrialRunWithCounterExamples` |
| V2-40 | 规则启用/修改/暂停/回退/撤销与动作前撤权 | 自动化通过 | 不涉及实机依赖 | `core.TestP212_V2_40_LifecycleEnableUpdatePauseRollbackRevokeAndPermissionRevocation` |
| V2-41 | 矛盾写入、规则循环熔断、评论含糊、远端断线隔离 | 自动化通过 | 待实测（真实远端断线） | `core.TestP212_V2_41_ConflictingWritesLoopBreakerAmbiguousCommentRemoteDisconnectAndIsolation` |
| V2-42 | 设置 App / 对话工具 / 授权规则提交等价配置 | 自动化通过 | 待实测（真实 WebView 设置页） | `ui.TestP215_V242_SharedBusinessServiceSettingsAppConversationAndReflexRule` |
| V2-43 | 设置自描述、字号、换模失败回退、密钥零泄露 | 自动化通过 | 待实测（真实密钥输入控件） | `core.TestP208_V2_43_*`, `ui.TestP215_V243_*` |
| V2-44 | 无模型打开全部内置侧边 App + WebView 不可用恢复 | 仅模拟／离线 | 待实测（缺失 WebView2 实机环境） | `ui.TestP220_DesktopIntegratedAcceptanceAndAC8Regression`, `ui.TestP215_V244_*` |
| V2-45 | 无 GUI/WebView/模型启动 Core + 双 CLI + 桌面 | 自动化通过（桌面桥接） | 待实测（真实桌面进程） | `core.TestP220_V233_V245_V202_*`, `core.TestV245HeadlessCoreTwoCLIsAndDetachVsStop`, `ui.TestP220_DesktopIntegratedAcceptanceAndAC8Regression` |
| V2-46 | 全部客户端退出、提醒到期标记待查看、另一终端补查 | 自动化通过 | 待实测（多终端实机） | `core.TestP220_V233_V245_V202_*`, `core.TestP205_V246_*`, `core.TestV246ZeroClientsDueReminderPendingViewAndLaterReconnect` |
| V2-47 | 断线重传幂等、双终端改同任务版本冲突、事件补读无重 | 自动化通过 | 不涉及实机依赖 | `core.TestP220_V233_V245_V202_*`, `core.TestV247IdempotentRetryConcurrentRaceVersionConflictAndCursorCatchUp` |
| V2-48 | 主线分叉任务、另一终端切入、同名项目切换隔离 | 自动化通过 | 不涉及实机依赖 | `core.TestV248WorkspacesSameNameProjectsAndScopeIsolation`, `core.TestP207_V248_SegmentDAGBootstrapRestartAndSameNameWorkspaceSwitch` |
| V2-49 | 断开客户端 / 停执行进程 / 停 Core 故障隔离 | 自动化通过 | 待实测（真实进程强杀） | `core.TestV249FaultIsolationClientDisconnectExecutorExitAndCoreRestart`, `core.TestP210_V249_*`, `ui.TestP220_DesktopIntegratedAcceptanceAndAC8Regression` |
| V2-50 | 双 CLI 同名 Neon + 共享登录别名诚实隔离披露 | 仅模拟／离线 | 待实测（真实双 CLI 登录环境） | `core.TestP208_V2_50_TwoCLIsNeonAndSharedLoginAliasIsolation`, `acpclient.TestComputeLoginEnvFingerprintIsolationAndSecretExclusion` |
| V2-51 | 主线段额度耗尽无自动切换，显式指定后才封存换段 | 仅模拟／离线 | 待实测（真实额度耗尽） | `core.TestP208_V2_51_MainQuotaExhaustedNoAutoSwitchAndVerifyOldIntent`, `core.TestP220_V265_V266_V267_V268_*` |
| V2-52 | 临时错误原组合有限重试、重启不重置、取消/拒权即停 | 自动化通过 | 待实测（真实网络 503/429） | `core.TestP210_V252_BoundedRetryRestartCancelAndPermissionDenied` |
| V2-53 | A CLI/Neon 耗尽后 Dot 选 B CLI/Neon 分叉接手主线不变 | 仅模拟／离线 | 待实测（真实双底座接手） | `core.TestP210_V253_CrossHarnessForkTakeoverSameNamedNeon`, `core.TestP220_V265_V266_V267_V268_*` |
| V2-54 | 偏好 M4 / 约定 DS4.1，硬性限制不被覆盖，缺判断者停等 | 自动化通过 | 待实测（真实 Dot 判断） | `core.TestP210_V254_DotJudgmentHardLimitsAndMissingJudge` |
| V2-55 | 创建 PR 断线复用引用、未知不重提、未停旧写不并发接手 | 仅模拟／离线 | 待实测（真实 GitHub PR API） | `core.TestP210_V255_PRCreationDisconnectReuseAndLocalWriteFence` |
| V2-56 | 换底座/工作副本先核对分支/变更/工具/登录，不默认共享 | 仅模拟／离线 | 待实测（真实多底座环境） | `core.TestP210_V256_WorktreeBranchToolsLoginAndNoImplicitSharing` |
| V2-57 | 逐底座黑名单/空白名单/全允许与目录增删保留策略 | 自动化通过 | 待实测（真实动态模型目录） | `core.TestP208_V2_57_PerHarnessAllowAllDenylistAllowlistAndCatalogChurn` |
| V2-58 | 仅手动允许模型：主线/一次性显式分叉/自主接手/做梦边界 | 自动化通过 | 不涉及实机依赖 | `core.TestP208_V2_58_ManualOnlyModelBoundaryAcrossAllCallers`, `core.TestP208_Round2_OneShotGrantConsumptionAndReleaseGate` |
| V2-59 | 驱动暗自回落核对实际值、撤权零新请求并改走检查点封存 | 仅模拟／离线 | 待实测（真实驱动回落行为） | `core.TestP208_V2_59_SilentFallbackUnresolvedDefaultAndZeroRequestRevocation`, `acpclient.TestRecordAppliedModelFallback_CatalogAware` |
| V2-60 | 四类段并行独立 Markdown 文件、隔离权限/记忆/做梦游标 | 自动化通过 | 不涉及实机依赖 | `core.TestP207_V260_FourSegmentTypesConcurrentIsolationAndDreamSealedCursor` |
| V2-61 | 双端只读查看、软插话、`--interrupt` 硬打断、版本互斥接管交还 | 自动化通过 | 待实测（真实运行中 ACP 取消） | `core.TestP207_V261_*`, `core.TestP220_V265_V266_V267_V268_*`, `ui.TestP216_V261_*` |
| V2-62 | 短段跨零点热/冷/未知缓存不换段、无保温请求 | 自动化通过 | 待实测（真实供应商前缀缓存） | `core.TestP209_V262_V263_RotationWatermarksMidnightCacheAndHardBudget` |
| V2-63 | 119 vs 120 分钟、15,999 vs 16,000 token、24 轮、小窗硬预算 | 自动化通过 | 待实测（真实 token 计量） | `core.TestP209_V262_V263_RotationWatermarksMidnightCacheAndHardBudget` |
| V2-64 | 回收进程后 resume / 仅 load / 均不支持 / 恢复失败检查点新段 | 仅模拟／离线 | 待实测（真实各底座 resume/load） | `core.TestP209_V264_ProcessReclaimResumeLoadAndCheckpointFallback` |
| V2-65 | 主动分叉 vs 施工中人类插话被动抢占、防抖、非人类不抢占、同/异模分叉 | 仅模拟／离线 | 待实测（真实原生 `session/fork`） | `core.TestP209_V265_*`, `core.TestP207_V261_*`, `core.TestP220_V265_V266_V267_V268_*`, `acpclient.TestClientForkSessionCapabilityGuardAndRPC` |
| V2-66 | 多段近期 K 段摘要主干滑动窗、热/离线封存、动态合入最新 `HEAD(main)`、撤回约定 | 仅模拟／离线 | 待实测（真实多段推理连贯度） | `core.TestP209_V210_V266_*`, `core.TestP220_V265_V266_V267_V268_*` |
| V2-67 | 外部写入崩溃、重启后旧实例迟到、接手方再断线 | 仅模拟／离线 | 待实测（真实外部服务中断） | `core.TestP210_V267_*`, `core.TestP220_V265_V266_V267_V268_*` |
| V2-68 | 并发换段/合入竞争 + 封存前/提交前/提交后崩溃恢复唯一头段 | 自动化通过 | 不涉及实机依赖 | `core.TestP209_V268_ConcurrentMergeContentionAndCrashRecovery`, `core.TestP220_V265_V266_V267_V268_*` |
| V2-69 | 四类段作用域与单调收窄、跨项目隔离 | 自动化通过 | 不涉及实机依赖 | `core.TestV269FourSegmentScopesAndAttenuation`, `core.TestP207_V269_MonotonicScopeNarrowingAndCrossProjectIsolation` |
| V2-70 | 受限 Shell 伪造身份/缺失凭据/封存复用拒绝 + 同用户边界披露 | 自动化通过 | 待实测（Unix `0600` vs Windows ACL 实机巡检） | `core.TestV270AntiSpoofRotationSealAndBoundaryReport`, `core.TestP207_V270_*`, `cli.TestSegmentCLI_EndToEndAndV270RestrictedShell` |
| V2-71 | 撤销 `doro app` 动作不改底座配置，外部不冒充受管分叉段 | 自动化通过 | 待实测（真实底座自带工具） | `core.TestP213_V271_RevokeActionLeavesHarnessUntouchedAndBlocksExternalImpersonation` |
| V2-72 | 命令/页面/Batch/PTC/规则等价动作同源校验、无权限零写入 | 自动化通过 | 不涉及实机依赖 | `core.TestV272EquivalentExecutionAcrossCLIViewBatchPTCReflex`, `core.TestP211V272*`, `ui.TestP215_V272_*` |
| V2-73 | Batch 并行慢查、写屏障、乱序保序、重复 ID/循环引用静态拒绝 | 自动化通过 | 不涉及实机依赖 | `core.TestP211V273ParallelReadsWriteBarrierOutOfOrderAndStaticValidation` |
| V2-74 | Batch 中途失败/撤权/取消（停止 vs 继续）、写回执丢失重连查证 | 自动化通过 | 不涉及实机依赖 | `core.TestP211V274PartialFailureRevocationCancelAndLostWriteReceiptReconnect` |
| V2-75 | PTC 1,000 条记录分组 + 空集/缺页/超时/伪造指令/超预算不可重置 | 自动化通过 | 不涉及实机依赖 | `core.TestP220_V272_V275_V277_*`, `core.TestP211V275PTCOneThousandRecordsGroupingFaultsAndInjectionIsolation` |
| V2-76 | 临时汇总无残留与明日一次性提醒跨重启仅触发一次 | 自动化通过 | 不涉及实机依赖 | `core.TestP211V276*`, `core.TestP212_V2_76_TemporarySummaryVsOneShotReminderPersistence` |
| V2-77 | 试跑 → 每日定时 → 失败事件 → 停用全部模型零推理去重通知 | 自动化通过 | 不涉及实机依赖 | `core.TestP220_V272_V275_V277_*`, `core.TestP212_V2_77_*`, `ui.TestP216_V277_*` |
| V2-78 | 拒绝受限临时凭据/任意脚本/做梦直建规则，撤权抗重启与回退 | 自动化通过 | 不涉及实机依赖 | `core.TestP220_V272_V275_V277_*`, `core.TestP212_V2_78_*` |

---

## 7. 平台归档、已知限制与实机待测清单（D157 / D158）

### 7.1 按平台构建与测试归档

| 平台 | 构建与全量单测状态 | 已知平台特性与说明 | 原生 WebView / 桌面实机状态 |
|---|---|---|---|
| **Windows (`windows/amd64`)** | **全量通过**（本报告实测，11/11 含测包 0 FAIL，12/12 包编译通过） | 已修复 `ipc.json` 关停并发读共享冲突、Windows ACL 模式诚实披露（`SameAccountBoundary`）、路径分隔符与跨平台 CLI 子进程测试 | **待实测**（WebView2 运行时挂载、系统托盘、高分屏 DPI 缩放、输入法与焦点转移） |
| **macOS (`darwin/arm64`, `darwin/amd64`)** | **待实测**（本机为 Windows，未在 macOS 宿主实跑） | Unix `0600` 权限模式断言完整保留；WKWebView 桥接与剪贴板/输入法需在 macOS 宿主实测 | **待实测**（WKWebView、菜单栏/托盘、Retina 裁剪） |
| **Linux (`linux/amd64`)** | **待实测**（本机为 Windows，未在 Linux 宿主实跑） | Unix `0600` 权限模式断言完整保留；缺少 WebKitGTK 时退回最小恢复入口且 CLI/Core 独立运行（V2-44） | **待实测**（WebKitGTK、Wayland/X11 焦点与托盘） |

### 7.2 明确范围边界与诚实限制

1. **仅限同机多客户端（D157）**：本验收仅覆盖同机单 Core + 多本地 CLI + 桌面客户端，不涉及跨设备配对、远端 Worker 或跨机同步。
2. **同操作系统账号文件边界（D134 / V2-70）**：受限 `doro` 子进程拒绝回退读取 `ipc.json` 并剥离 `DORO_HOME` / `DORO_OWNER_TOKEN`，但 Dorothy **不宣称操作系统级进程沙箱**——同一 OS 用户账号下的非受管进程在技术上仍可直接读取同账号本地文件（`InspectSameAccountBoundary` 显式披露 `OSLevelSandbox: false`、`SameUIDReadable: true`）。
3. **模拟不冒充实机（D158）**：上述全部标记「待实测」的实机项（真实多底座 ACP CLI 登录隔离与 `session/fork` 支持度、真实 WebView2/WKWebView/WebKitGTK 挂载与失焦选区/敏感遮挡/DPI 裁剪、真实 Chrome/Playwright 浏览器操作、真实 GitHub/外部服务回调与 OS 休眠跨时点提醒）需由主人回到实机环境后按本清单逐项补测归档。

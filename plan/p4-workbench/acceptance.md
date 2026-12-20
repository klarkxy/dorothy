# 阶段 4 桌面首启、打包与单机日常使用验收报告（P4-05 · V4-01 ～ V4-05）

> **D158 验证边界声明**：本报告记录阶段 4 全部开发项（P4-01 ～ P4-05，设计决策 D149–D152）及桌面工作台外壳重制（[#90](https://github.com/klarkxy/dorothy/issues/90) / PR #105）合入 `origin/main` 后的**同一集成版本**开发期验收证据。所有自动化测试与二进制打包烟测均在隔离空目录（`t.TempDir()` / 系统临时目录）与临时 Git 仓库中完成，使用真实 `dorothy` / `doro` 可执行文件、真实本地 Core / `bbolt` / 按段 Markdown / HTTP IPC、模拟 ACP 驱动、模拟外部 MCP/CLI、故障注入与离线 PNG 渲染。**各平台原生桌面安装与打包分发、macOS 与 Linux 宿主编译及运行、真实 ACP 底座登录、原生 WebView2/WKWebView/WebKitGTK 与托盘交互、真实 Playwright/Chrome 浏览器操作及跨夜次日实机日常使用统一标记为「待实测」**，绝不将模拟或离线结果冒充实机通过；在主人完成对应平台实机补验前，不宣称单机日用或对应平台已完成最终桌面验收。

- **验收任务**：[P4-05 / Issue #36](https://github.com/klarkxy/dorothy/issues/36)（前置依赖：P3-06 #31、P4-01 #32、P4-02 #33、P4-03 #34、P4-04 #35、#17）
- **验收日期**：2026-12-20
- **开发期验证平台**：`windows/amd64`（`go version go1.27.3 windows/amd64`）
- **被测集成基线**：
  - `origin/main`：`084e1d28f9d9462b0e267ab277243dd59214b708`（已合入全部 P2-02～P2-20、P3-01～P3-06、P4-01～P4-04、#64/#65/#66、#90 桌面工作台及 GV-01～GV-06）
  - P4-05 验收套件、构建说明与脚本提交：见本次 PR Head（以下所有实测命令与耗时均基于同一集成构建实跑）
- **开发期验收结论**：
  - **构建与静态检查**：`go build ./...` **PASS**，`go vet ./...` **PASS**
  - **本地真实二进制打包烟测（`scripts/verify-p405.ps1`）**：**PASS**（`dorothy.exe` `42.74 MB` + `doro.exe` `22.37 MB`，空目录独立 Core、CLI 联调、`dorothy --headless` 附着同一 Core 且退出不关停 Core、`--render-tabs` 输出 5 张有效 PNG、干净停止删除 `ipc.json`）
  - **P4-05 专项自动化验收**：`go test -v -count=1 -run "TestP405" ./internal/core/... ./internal/ui/...` **4/4 PASS（0 FAIL，0 SKIP）**
  - **全仓回归验证**：`go test -count=1 ./...` **11/11 含测包 100% PASS（12/12 Go 包构建通过，0 FAIL，0 SKIP）**
  - **V4-01 ～ V4-05 覆盖情况**：**5/5 具备开发期自动化／模拟验证证据（0 失败）**；实机与跨平台项全部按 D158 单列标为「待实测」

---

## 1. V4-01 ～ V4-05 阶段 4 验收证据矩阵（D158 分层）

> **图例**：
> - `自动化通过`：纯 Core / 存储 / IPC / 权限 / 调度 / 工作副本隔离 / 状态机逻辑，由真实代码路径自动化验证通过。
> - `仅模拟／离线`：完整业务与 UI 状态机在集成版本自动化通过，但 ACP 底座、外部工具/GitHub、原生 WebView 宿主或浏览器传输为协议兼容替身／离线渲染，实机能力另标「待实测」。

| 编号 | 验收场景与范围 | 开发期结论 | 实机结论 | 集成验证测试与证据 |
|---|---|---|---|---|
| **V4-01**（P4-01 / #32） | 看板打开真实差异/检查/交付物、同名文件切任务引用不漂移、重开不重跑、大文件/二进制/缺文件/缺外部工具降级、过期写回保护 | 仅模拟／离线（自动化通过） | **待实测**（真实外部编辑器拉起与原生 WebView2/WKWebView 滚动焦点） | `ui.TestP401_OpenDeliverablesReusesKanbanWebViewAndShowsRealArtifacts`, `ui.TestP401_V401_SameNamedFilesAcrossTwoTasksSwitchAndAskFirstDiff`, `ui.TestP401_V401_ReopenKanbanReadsCachedAndArchivedDeliverablesWithoutReexecution`, `ui.TestP401_Degradation_LargeBinaryMissingFilesAndUnavailableExternalTool`, `ui.TestP401_V401_ConcurrentFileMutationAndStaleWriteBackProtection`, `ui.TestP401_V401_NarrowScreenKeyboardFocusReturnPositionsAndSanitizedEvidence` |
| **V4-02**（P4-02 / #33） | 同一反射覆盖临时查询/试跑/持久 PR 等待、旧提交批准失效、新提交去重、断连退避、严格只读通知不含评论/推送/合并权、断模型仍单次通知、暂停/撤权零后续调用 | 自动化通过（脱敏回放） | **待实测**（真实 GitHub CLI / MCP 只读查询与实网断连） | `core.TestP402_V402_CoreScenarioUnifiedReflexStaleApprovalNewCommitDedupZeroModel`, `core.TestP402_MissingFieldAutomaticReadbackAndUnconfirmedNeedsVerification`, `core.TestP402_DisconnectBoundedBackoffAndRecovery`, `core.TestP402_StrictReadOnlyNotifyOnlyPermissionBoundaryDeniesCommentPushMerge`, `core.TestP402_PauseAndRevokeGuaranteeZeroSubsequentCapabilityCallsAndNotifications`, `core.TestP402_D158RealVsMockBoundaryExplicitlyRecorded` |
| **V4-03**（P4-03 / #34） | 写作与视频时间线协作：闲聊/连续编辑零抓取、通用观察优先零截图、发送后继续编辑版本冲突保现稿、时间线片段定位且缺时间码不猜帧号 | 仅模拟／离线（自动化通过） | **待实测**（真实文档网页与真实 Canvas 时间线往返操作） | `ui.TestP403_V403_ChitchatIdleAndContinuousEditingZeroCapture`, `ui.TestP403_V403_WritingUniversalObservationFirstZeroScreenshot`, `ui.TestP403_V403_WritingOwnerEditsAfterSendConflictAndManagedWriteback`, `ui.TestP403_V403_TimelineAppContextClipLocateAndNoTimecodeGuessing`, `ui.TestP403_V403_InteractionMatrixSelectionCaretFocusZoomUndoClose`, `ui.TestP403_V403_CapabilityBoundariesTelemetryAndD158Matrix` |
| **V4-04**（P4-04 / #35） | 浏览器 App 与独立浏览器协作边界：主人接管与切页拒旧动作、断线不重放表单提交、关侧边页不关用户浏览器、独立资料目录隔离、失焦/敏感遮挡熔断、本地预览帧绝不送模型 | 仅模拟／离线（自动化通过） | **待实测**（真实 Chrome/Playwright 键鼠、中文输入法、剪贴板、帧率与延迟） | `browser.TestP404_V404_MasterTakeoverAndTabSwitchRejectOldDotActions`, `browser.TestP404_V404_DisconnectNeverReplaysFormSubmitAndRequiresReadback`, `browser.TestP404_V404_UnbindSideViewLeavesManagedBrowserAliveAndProfileIsolated`, `core.TestP404_CoreBrowserActionAntiSpoofAndBoundaryCodes`, `ui.TestP404_V404_SideViewCloseLeavesManagedAndUserBrowserAlive`, `ui.TestP404_V404_LocalInteractiveFramesAndCaptureCircuitBreaker`, `ui.TestP404_V404_DegradedWebViewFallbackMasterTakeoverAndD158Matrix` |
| **V4-05**（P4-05 / #36） | 空目录首启、单 Core（CLI + 桌面共享）、离线设置修复与历史回读、模拟底座任务/交付物/重启与次日续接、前台返回保草稿、三栏/窄屏/紧凑离线 PNG 渲染、浏览器降级与退出边界 | 仅模拟／离线（构建与自动化通过） | **待实测**（见 §6 实机清单） | `core.TestP405_V405_EmptyDirFirstBootSingleCoreModelFreeRemindersAndSettingsRepair`, `core.TestP405_V405_DailyUseSimulatedHarnessTasksDeliverablesRestartAndExitBoundary`, `ui.TestP405_V405_DesktopOfflineSettingsHistoryArtifactsForegroundReturnAndExitBoundary`, `ui.TestP405_V405_BrowserFallbackDegradationAndOffscreenPNGLayoutMatrix`, `scripts/verify-p405.ps1` |

### 1.1 桌面工作台外壳（#90）与生成式界面（#80）联调关联

- **桌面工作台外壳与内置系统 App（[#90](https://github.com/klarkxy/dorothy/issues/90) / PR #105，已合入 `main`）**：三栏外壳、窗口控制隔离、折叠焦点模式、双主题 Token、离线恢复页与离线 PNG 无重叠/无裁剪门禁已全部通过（`ui.TestP90StageB_*`, `ui.TestP90StageC_*`, `ui.TestP90StageD_*`, `ui.TestP90StageBC_*`）。
- **生成式界面补充计划（[#80](https://github.com/klarkxy/dorothy/issues/80) · D166–D171）**：
  - **GV-01 ～ GV-06（已合入 `main`）**：历史快照来源与版本（`model`）、流式输入本地状态保持（`ui.TestGV02_*`）、侧边展开无重查（`ui.TestGV03_*`）、跨段冻结引用隔离（`core.TestGV04_*`）、固定视图零执行重开（`core.TestGV05_*`, `ui.TestGV05_*`）、只读受管任务汇总手动刷新（`core.TestGV06_*`, `ui.TestGV06_*`, `cli.TestGV06CLIViewBindAndRefreshOverHTTP`）均在本次全仓回归中 **100% PASS**。
  - **GV-07（[#87](https://github.com/klarkxy/dorothy/issues/87) / PR #106）与 GV-08（[#88](https://github.com/klarkxy/dorothy/issues/88)）**：由独立施工流推进并单独核验（不归属本 PR 修改范围，合入后其证据将补充至 `plan/p2-app-runtime/generated-views*`）。

---

## 2. V4-05 主路径与本地二进制打包烟测实录

通过一键脚本 [`scripts/verify-p405.ps1`](../../scripts/verify-p405.ps1) 与 P4-05 专项测试在 `windows/amd64` 上实跑通过以下完整路径：

1. **真实二进制构建（隔离临时目录，仓库零残留）**：
   - `go build -trimpath -o <temp>/bin/dorothy.exe ./cmd/dorothy` → **`42.74 MB`**
   - `go build -trimpath -o <temp>/bin/doro.exe ./cmd/doro` → **`22.37 MB`**
   - 双二进制冷/热编译实测总耗时：**`4,892 ms`**（全仓 `go build ./...` + `go vet ./...` 通过，0 告警）。
2. **空目录首启与 CLI / 桌面共享同一 Core**：
   - 在全新空目录 `<temp>/empty-data` 启动 `doro.exe --data-dir <dir> serve`，生成 `dorothy.db`、`config.json`、`ipc.json` 与 `InstanceID`（实跑样本：`inst-833255291b5bee7c`），竞争启动第二个 `StartLocal` 被 `bbolt.ErrTimeout` 拒绝且不改写 `ipc.json`。
   - `DORO_OWNER_TOKEN` 仅通过 `serve` 标准输出交付，**未写入 `ipc.json`**；无 `DORO_OWNER_TOKEN` 调用 `/v1/local/stop` 返回 `401 Unauthorized`；受限分叉段调用 `config.set` 返回 `403 Forbidden`。
   - 免模型状态下经 CLI 添加提醒（`+2h`）、发送主人留言（同 `RequestID` 重复提交仅落盘 1 条）、离线修复设置并回滚（无效 `font_size=999` 拒绝且不破坏配置）、读取历史记录。
   - 运行 `dorothy.exe --data-dir <dir> --headless` 探测并附着到**同一 `InstanceID`**，请求快照回读到上述提醒与留言；随后退出 `dorothy.exe --headless`，再次执行 `doro.exe status` 确认 Core **仍在运行且 `InstanceID` 不变**。
   - Core 运行期间执行 `dorothy.exe --data-dir <dir> --render-tabs <temp>/render-tabs`，成功产出全部 5 张非空 PNG（`chat.png`、`memory.png`、`reminders.png`、`settings.png`、`agents.png`）。
   - 执行 `doro.exe stop` 干净停机（退出码 `0`），确认 `ipc.json` 已清除。
3. **模拟底座日常演练、重启与次日续接（`TestP405_V405_DailyUse*` + `TestP405_V405_Desktop*`）**：
   - 无模型提醒到点触发 1 次（**0 次 ACP 启动、0 次模型推理**）；重启并拨快时钟 `+18h` 至模拟次日后不再重复触发（`reminder_triggers=1`）。
   - 配置模拟底座执行主对话，创建独立 Git worktree 交付任务、独立任务分叉段后台等待任务（带 `armed` 等待票据）与已取消任务；验证主人仓库中未提交的 `README.md` WIP 文件 SHA-256 前后字节级零改动。
   - 断开桌面 `RemoteBridge` 后 Core 保持运行、活跃任务与等待票据零丢失；重连看到同一 `InstanceID`。
   - 停止 Core 时桌面进入 `core_offline` 并保留本地未发草稿；重启 Core 后自动重连新 `InstanceID`，清除过期错误横幅，已完成交付物可定位不重跑、活跃任务与 `armed` 票据保留、已取消任务不复活、按段 Markdown 索引可从空库重建（`rebuilt_segments=2`）。
   - 前台从 640×780 窄屏点击「返回对话」完整保留草稿、产物附件与滚动行号；3-Pane（1440×900 亮/暗）、窄屏（640×780）、紧凑单栏（460×780）与离线恢复页（1440×900）离线渲染 5 张 PNG 全部通过非空与零重叠校验。

---

## 3. 功能 × 平台矩阵（D152 / D158）

| 能力域 / 验证项 | Windows (`windows/amd64`) | macOS (`darwin/arm64` / `amd64`) | Linux (`linux/amd64`) | 备注与依据 |
|---|---|---|---|---|
| **源码编译 (`go build ./...`, `go vet ./...`)** | **自动化通过** | **待实测** | **待实测** | `docs/build-packaging.md` 已列三平台构建命令与依赖 |
| **真实二进制打包烟测 (`dorothy` + `doro`)** | **自动化通过** | **待实测** | **待实测** | Windows 已实测 `42.74 MB` + `22.37 MB` 及空目录联调；安装包/签名待实测 |
| **空目录首启 / 单 Core 锁 / 多 CLI 共享** | **自动化通过** | **待实测** | **待实测** | `TestP405_*` + `verify-p405.ps1`；Unix `0600` 权限需在 macOS/Linux 宿主实跑 |
| **无模型提醒、离线设置修复与历史回读** | **自动化通过** | **待实测** | **待实测** | 零推理触发、无效配置拒绝、版本回滚、重启零重复 |
| **模拟底座多任务、Worktree 隔离与交付物定位** | **仅模拟／离线** | **待实测** | **待实测** | 真实 ACP CLI 登录、额度切换与真实并发吞吐标「待实测」 |
| **桌面工作台布局与离线 PNG 渲染（3栏/窄屏/紧凑）** | **仅模拟／离线** | **待实测** | **待实测** | `RenderViewPNG` / `RenderSideAppPNG` 5 图 250ms 零重叠通过 |
| **原生 WebView 挂载（WebView2 / WKWebView / WebKitGTK）** | **待实测** | **待实测** | **待实测** | 缺失 WebView 时的降级恢复页已在模拟后端通过（V2-44 / V4-05） |
| **系统托盘常驻、窗口最小化/收起/唤回与高分屏缩放** | **待实测** | **待实测** | **待实测** | 需真机桌面会话与真实 DPI 缩放（100%/125%/150%/200%）实测 |
| **浏览器协作 App（P4-04）与独立浏览器边界** | **仅模拟／离线（实机待实测）** | **待实测** | **待实测** | 不可用时可明确降级为只读状态与独立浏览器窗口（D152） |
| **跨夜／次日真机日常使用与睡眠唤醒提醒** | **待实测** | **待实测** | **待实测** | 模拟 `+18h` 重启续接已通过；真机系统休眠唤醒需回家后补测 |
| **跨设备 / 远端 Worker / 分布式同步** | **不在范围（D157）** | **不在范围（D157）** | **不在范围（D157）** | 仅支持单机单 Core + 多本地 CLI + 桌面客户端 |

---

## 4. 资源开销、实测耗时与全仓回归数据

### 4.1 全仓 `go test -count=1 ./...` 实测结果（同一集成版本 · `windows/amd64`）

| 包路径 | 状态 | 实测耗时 | 覆盖说明 |
|---|---|---|---|
| `dorothy/cmd/doro` | `[no test files]` | — | `go build` & `go vet` PASS；真实二进制烟测于 `scripts/verify-p405.ps1`，CLI 行为测于 `internal/cli` |
| `dorothy/cmd/dorothy` | **PASS** | `5.731s` | 入口参数校验、attach-first 单 Core 守护、`--headless` 与 `--render-tabs` |
| `dorothy/internal/acpclient` | **PASS** | `3.999s` | ACP 协议替身、`session/fork`、登录指纹隔离与静默回落核对 |
| `dorothy/internal/browser` | **PASS** | `2.790s` | P4-04 浏览器控制权交接、断线不重放表单与独立资料隔离 |
| `dorothy/internal/capability` | **PASS** | `5.402s` | CLI/Stdio MCP 接入、四态结果、写后回读与插件导入校验 |
| `dorothy/internal/cli` | **PASS** | `1.556s` | `doro` 全命令面、受限 Shell 边界与 GV-06 `doro view` |
| `dorothy/internal/core` | **PASS** | `163.964s` | 全量 P2/P3/P4-02/P4-04/GV-04～06 与 **P4-05 单机日用验收（2/2 PASS）** |
| `dorothy/internal/deepui` | **PASS** | `5.826s` | DeepUI 流式解析、公式求值与降级 |
| `dorothy/internal/model` | **PASS** | `0.127s` | 协议、配置、段/任务/反射/生成式视图模型校验 |
| `dorothy/internal/persona` | **PASS** | `0.798s` | 三时态唤醒、热交接模板与 D41 外部内容围栏 |
| `dorothy/internal/storage` | **PASS** | `2.379s` | `bbolt` 事务、提醒账本、等待票据与按段 Markdown 封存重建 |
| `dorothy/internal/ui` | **PASS** | `68.547s` | 桌面工作台（#90）、系统 App、P4-01/03/04、GV-02/03/05/06 与 **P4-05 桌面验收（2/2 PASS）** |

### 4.2 开发期测量资源与性能指标

| 指标项 | 开发期实测值（`windows/amd64`） | 采集来源与说明 |
|---|---|---|
| **二进制体积（`-trimpath`）** | `dorothy.exe`: **`42.74 MB`**；`doro.exe`: **`22.37 MB`** | `scripts/verify-p405.ps1`（未加 `-ldflags "-s -w"` 符号裁剪，发行裁剪可进一步减小） |
| **双二进制编译耗时** | **`4,892 ms`**（缓存温热）/ **`12,962 ms`**（首次冷编译） | `scripts/verify-p405.ps1` 实测 |
| **Core 单机日用全路径耗时与 Go 堆占用** | **`1.121 s`**；`HeapAlloc`: **`1,966 KB`**（约 `1.92 MB`）；`acp_starts=2`、`acp_prompts=1`、`reminder_triggers=1`、`rebuilt_segments=2` | `TestP405_V405_DailyUseSimulatedHarnessTasksDeliverablesRestartAndExitBoundary` |
| **桌面离线 PNG 渲染（5 种布局）** | 5 张图合计 **`401,063 bytes`**，总耗时 **`250 ms`**（均约 `50 ms/帧`） | `TestP405_V405_BrowserFallbackDegradationAndOffscreenPNGLayoutMatrix`（1440×900 亮/暗/离线恢复 + 640×780 + 460×780） |
| **真机常驻 RSS（含 WebView2 + 真实 ACP + Chrome）** | **待实测** | 开发期未启动真实原生 WebView2/ACP/浏览器进程，需真机采样补充 |

---

## 5. 阻塞条件、可降级边界与诊断采集

### 5.1 阻塞平台通过红线（0 容忍 · 开发期已设自动化门禁）

以下任一情况出现即**直接阻塞**对应平台发布，当前开发期自动化套件已全部验证通过（0 触发）：

1. **主流程失败**：空目录首启失败、单 Core 锁失效或被重复实例破坏 `ipc.json`、重启后主线或提醒丢失。
2. **重复外部写入或重复提醒**：相同 `RequestID` 重传产生重复消息/提醒，或重启后历史一次性提醒重复触发。
3. **越权访问**：未携带 `DORO_OWNER_TOKEN` 调用本地停止接口、受限分叉段调用 `config.set`、或 WebView 页面调用特权宿主动作未被拒绝。
4. **静默覆盖主人未确认修改**：任务执行或协作写回覆盖主人仓库中未提交的本地 WIP 草稿或编辑中的段落。
5. **已完成交付物不可定位**：重启或重开看板后找不到已完成任务的差异、产物路径或证据，或被迫重新执行任务。
6. **退出语义破坏 Core 生命循环**：关闭桌面客户端或普通 CLI 导致独立 Core 退出或丢失正在运行/等待中的任务。

### 5.2 明确可降级能力（不阻塞通过 · 已验证退路）

1. **浏览器交互能力不可用（D152 / P4-04）**：Playwright 通道失败或禁用本地预览帧时，退回只读状态与独立浏览器窗口，明确报错且不伪造成功、不触碰主人个人浏览器。
2. **原生 WebView 运行时缺失（V2-44）**：退回最小恢复入口，Core、CLI、提醒与离线设置保持可用。
3. **外部打开工具不可用 / 大文件 / 二进制 / 缺失文件（V4-01）**：按需切片读取并保留归档差异与可复制路径，不阻塞看板。
4. **缺少精确时间码（V4-03）**：仅讨论已有画面或已知片段引用，不猜测精确帧号或音画位置。

### 5.3 复现与脱敏诊断入口

- 构建、分平台依赖、退出边界与完整只读诊断命令见 [`docs/build-packaging.md`](../../docs/build-packaging.md)。
- 一键复现开发期 P4-05 验收（含真实二进制打包烟测）：
  ```powershell
  ./scripts/verify-p405.ps1          # 构建 + 二进制烟测 + P4-05 + P4-01..04 & P90
  ./scripts/verify-p405.ps1 -Full    # 追加全仓 12 包完整测试回归
  ```

---

## 6. 实机「待实测」验收清单（主人回家后按平台逐项补验）

> 在完成对应平台的下列实机项并登记提交哈希、系统版本、缩放比例与脱敏证据前，不得宣称该平台完成单机日用最终验收（D158）。

| 序号 | 实机验收项 | 适用平台 | 状态 | 实机补验要求 |
|---|---|---|---|---|
| 1 | **真机桌面打包与安装首启** | Windows / macOS / Linux | **待实测** | 在各目标平台实际编译并打包（Windows ZIP/无黑窗发行版、macOS `.app`、Linux 可执行目录），从全新空数据目录双击启动，验证 `dorothy` 与 `doro` 同目录发现与单 Core 锁 |
| 2 | **真实 ACP 底座登录与多底座切换** | Windows / macOS / Linux | **待实测** | 先免模型创建提醒并重启确认有效，再接入至少 1 家真实已登录 ACP CLI（及 1 次跨底座切换），核验请求模型与实际生效模型一致、日志零凭据泄露 |
| 3 | **原生 WebView2 / WKWebView / WebKitGTK 交互** | Windows / macOS / Linux | **待实测** | 实测三栏展开/折叠、窄屏返回、中文输入法（IME）、剪贴板、键盘焦点与 100%/125%/150%/200% HiDPI 缩放表现 |
| 4 | **系统托盘常驻与真机关闭/唤回** | Windows / macOS / Linux | **待实测** | 运行 `dorothy --smoke-tray <dir>` 及手工点击窗口关闭按钮，验证隐藏至托盘不毁窗、任务与定时提醒持续运行、托盘菜单唤回与显式退出语义清晰 |
| 5 | **真实外部工具与浏览器协作边界（P4-01～04）** | Windows / macOS / Linux | **待实测** | 实测真实 GitHub 只读 PR 跟踪、真实文档/时间线网页往返、真实 Chrome/Playwright 键鼠与主人接管；确认关侧边页绝不关闭主人个人浏览器，并记录真实帧率/延迟/RSS |
| 6 | **跨夜次日连续使用与离线复测** | Windows / macOS / Linux | **待实测** | 同一构建完成当天任务与后台等待，系统休眠/重启至次日继续工作，并关闭全部模型复测本地提醒触发、历史查询与设置修复 |

# 生成式界面交付验收报告与 D158 证据归档（GV-08 · #80 / #88 · D166–D171）

> **D158 验证边界声明**：本报告记录生成式界面（Generated Views，[#80](https://github.com/klarkxy/dorothy/issues/80)）全链路 **GV-01 ～ GV-08** 与现有工作台基础（#18 P2-16 看板、#32 P4-01 产物差异、#33 P4-02 只读 PR 跟踪、#90 桌面工作台外壳）在**同一集成构建**上的开发期验收结果。所有自动化与模拟测试均在隔离临时目录（`t.TempDir()`）中执行，走真实 `core.Engine`、`bbolt`、按段 Markdown 文档（D162）、`ExecuteTemporaryReflex`、`ActionViewBind`、真实桌面 `ui.State` / `ui.NewTester` / `RenderViewPNG` 离线渲染、假时钟与协议兼容模拟 ACP / 只读 MCP 夹具。**真实原生 WebView2 / WKWebView / WebKitGTK 渲染、真实 ACP / GitHub 登录与远端回调、真实高分屏 DPI / 输入法 / 窗口焦点转移与系统托盘交互统一标记为「待实测」**，绝不将模拟或离线结果冒充实机通过。

- **验收任务**：[GV-08 / Issue #88](https://github.com/klarkxy/dorothy/issues/88)（总表 [#80](https://github.com/klarkxy/dorothy/issues/80)，设计文档 [generated-views.md](generated-views.md)）
- **验收日期**：2026-12-20
- **验证平台**：`windows/amd64`（`go1.27.3 windows/amd64`）
- **被测集成基线**：
  - `origin/main`（已合入全部 GV-01 ～ GV-07、P2-16 #18、P4-01 #32、P4-02 #33、#90 桌面工作台）：`fe6c327bea5c477dfca99dec9ada435f955ea3cb`（合入 PR #106 `gv-07-view-to-persistent-reflex` @ `b8bba9f7`）
  - 验收结论（开发期）：
    - **构建与静态检查**：`go build ./...` **PASS**，`go vet ./...` **PASS**
    - **GV-08 专项端到端验收**：`7/7 PASS`（`internal/core` 4/4，`internal/ui` 3/3，0 FAIL，0 SKIP）
    - **GV-01 ～ GV-08 全量回归**：`6/6` 含测包（`deepui`、`model`、`storage`、`core`、`ui`、`cli`）**100% PASS**（0 FAIL，0 SKIP）
    - **跨模块实际接线**：**#18（P2-16 看板）**、**#32（P4-01 产物版本）**、**#33（P4-02 只读 PR 样本）** 均已接入真实代码路径并完成联调验证；实机桌面/远端项按 D158 汇入 **#36（P4-05）** 平台待测清单。

---

## 1. 同一集成构建回归命令与实测结果

在 `windows/amd64`（`go1.27.3`）上连续执行以下命令，全部返回退出码 `0`：

```powershell
go build ./...
go vet ./...
go test -v -count=1 -run "TestGV08" ./internal/core/... ./internal/ui/...
go test -count=1 -run "TestGV" ./internal/deepui/... ./internal/model/... ./internal/storage/... ./internal/core/... ./internal/ui/... ./internal/cli/...
```

### 1.1 GV-08 新增端到端与故障矩阵测试

| 测试文件 | 测试名称 | 结论（D158 分层） | 实测耗时 | 核心验证内容 |
|---|---|---|---|---|
| `internal/core/gv08_lifecycle_acceptance_test.go` | `TestGV08_1_EndToEndJourneyACPToModelFreeTwoDayReflexAndRevocation` | 仅模拟／离线（自动化通过） | `0.28s` | 模拟 ACP 流式回答「最近七天哪些任务失败了」→ `ExecuteTemporaryReflex` + `view.bind` → 原始 3 条（测试失败 2 + 未知 1，过滤 >7 天与他区）/ 筛选 2 条 → 本地交互 0 主人消息 → 展示修订不改历史快照与段 Markdown SHA-256 → 冻结引用 Task A 尝试 3 → **同进程断开 ACP（`AgentConnected=false` 且禁止新启 ACP）后按需刷新成功（0 模型启动/轮次、0 持久规则）** → 固定入口 → **完整重启 Core（无模型）** → 离线重开 0 执行（重启后内存型 GV-06 配方失败关闭为 `403`，见 §4.2）→ 升级独立授权持久反射（每天 08:00 `Asia/Shanghai`）→ 试跑 0 副作用 → 取消固定并封存原段 → Day 1 通知 1 次（3 条）+ 重启去重 → Day 2 滚动窗口 1 次（2 条，过期项退出）→ 撤销后 Day 3 零调用且历史快照仍可读 |
| `internal/core/gv08_cross_integration_test.go` | `TestGV08_2_CrossIntegrationKanbanP216DeliverablesP401AndPRTrackingP402` | 仅模拟／离线（自动化通过） | `2.04s` | **#18 + #32 真实接线**：真实 `ManagedTask` + `WorkCopyLease` + `WorkCopyArtifactBundle`（v1）与已绑定 Generated View 对象身份（`task`/`ObjectID`/`ObjectVersion`/`AttemptID`）一致；**#33 只读 PR 样本**：旧提交批准在新提交推送后失效（不标通过）、陈旧批准被拒（`stale_ignored`/`stale_commit_sha`）、检查通过但缺新提交批准仍等待、新提交批准后仅通知 1 次并去重、**0 次写工具调用**（`comment_pr`/`push_branch`/`merge_pr` 均被 `ValidatePRNotifyOnlyBoundary` 拒绝且调用数 = 0）、0 次模型调用、撤权后 `rule_inactive`/`revoked` 零调用 |
| `internal/core/gv08_matrix_resilience_test.go` | `TestGV08_Matrix_CrossSegmentAnchorForkSealMergeDiscardWorkspaceSwitch` | 自动化通过 | `0.13s` | 施工中跨段普通交互不触发 D163 抢占与主人消息写入；分叉锚点前可见 / 锚点后拒绝（`ErrViewRefPostForkAnchor`）；未合入与已废弃分支绝不经主线/固定入口/做梦扫描泄露；封存后热合入仅放行已合入引用且不改写封存 Markdown；跨工作区隔离（`ErrViewRefWorkspaceOutOfScope`）；历史重放 0 查询 0 模型 |
| `internal/core/gv08_matrix_resilience_test.go` | `TestGV08_Matrix_DualClientConflictOutOfOrderDisconnectCorruptStorageAndRestart` | 自动化通过 | `0.16s` | 双客户端并发接受展示修订与重命名固定入口 CAS 冲突（1 胜 1 冲突，0 静默覆盖）；重复 `RequestID` 并发合并为 1 次底层读取；乱序低代次 `RefreshGeneration` 丢弃；断线缺页保留上次确认快照且不填零；撤权后 `HideCachedData=true`；损坏 `dorothy.db` 固定记录优雅报告 `corrupted` + 可移除 + 重开失败关闭；`RebuildSegmentIndexFromDocs` 零执行重建段索引 |
| `internal/ui/gv08_desktop_e2e_acceptance_test.go` | `TestGV08_UI_EndToEndACPStreamingExpandEditPinRefreshPromoteAndModelFreeOffline` | 仅模拟／离线（自动化通过） | `0.22s` | 真实 Core + 模拟 ACP 流式事件接入真实桌面 `ui.State`（保护未发草稿；按 §4.2 通过 `SendSegmentMessage` 归档段消息 ID 并经正常 `ApplyEvent` 渲染注册卡片，无测试内直改私有字段）→ 原生卡 3 条原始 / 2 条筛选、点击 0 主人消息 → 展开侧边 WebView App 共享身份/筛选/选中且拒绝伪造刷新消息 → 经真实 Core 手动刷新保留筛选/排序/展示版本 → 固定并**完全断开模型重启 Core + UI** → 休眠恢复（0 WebView 挂载、0 唤醒）与重开 0 执行 → 经可信宿主提出/试跑/启用持久反射 → 关页并取消固定 → `system-schedule` 发现无入口规则并撤销，保留卡片与快照 |
| `internal/ui/gv08_desktop_e2e_acceptance_test.go` | `TestGV08_UI_CrossIntegrationKanbanP216AndDeliverablesP401` | 仅模拟／离线（自动化通过） | `1.89s` | 同一 `core.Engine` 上联调真实 `KanbanApp`（#18）+ `KanbanDeliverablesController`（#32）+ 经真实 Core `ExecuteTemporaryReflex`/`RequestViewBinding`/`BindFinalizedGeneratedView` 绑定的 Generated View 侧边卡，核对同一任务与 v1 产物差异打开、`Tab`/`Escape` 键盘导航与切换视图后主对话草稿保留 |
| `internal/ui/gv08_desktop_e2e_acceptance_test.go` | `TestGV08_UI_NarrowKeyboardThemeNoWebViewAndOfflinePNGEvidence` | 仅模拟／离线（自动化通过） | `0.18s` | 窄屏（`420x740`）、浅色（`1080x780`）、深色（`1080x780`）三组离线 `RenderViewPNG` 合法 PNG 输出 + 侧边 WebView HTML `data-theme="light"/"dark"` 主题传播校验 + 窄屏 `ui.KeyEscape` 实际退出覆盖页并恢复输入焦点、草稿、附件与聊天滚动位置；`UnavailableWebViewBackend` 无 WebView 安全降级（`ViewStatusDegraded`、空吊销 Token、可读只读摘要、「返回对话继续」恢复输入、0 Core 调用） |

### 1.2 GV-01 ～ GV-08 全量分包回归结果

| 包路径 | 结果 | 实测耗时 | 覆盖范围 |
|---|---|---|---|
| `dorothy/internal/deepui` | **PASS** | `0.132s` | GV-01 受限投影、安全拒绝、边界/超限降级、局部流式投影、本地筛选排序 |
| `dorothy/internal/model` | **PASS** | `0.126s` | GV-01/05/06/07 身份/来源键、非授权固定模型、刷新配方、候选摘要校验 |
| `dorothy/internal/storage` | **PASS** | `0.336s` | GV-01/05 原子持久化、中断无半条记录、损坏隔离、孤儿清理保护历史/固定/证据 |
| `dorothy/internal/core` | **PASS** | `4.874s` | GV-04/05/06/07/08 段隔离、冻结引用、固定重开、按需刷新、独立持久反射、#18/#32/#33 跨模块联调与故障矩阵 |
| `dorothy/internal/ui` | **PASS** | `3.948s` | GV-02/03/05/06/07/08 流式原生卡、侧边展开、双向同步、无 WebView 降级、窄屏/主题/键盘/PNG、桌面全链路与 #18/#32 联调 |
| `dorothy/internal/cli` | **PASS** | `0.228s` | GV-06 `doro` HTTP 绑定与刷新受管命令路径 |

---

## 2. Issue #88 验收项逐条核对（GV-08-1 / GV-08-2）

| 验收编号 | 要求摘要 | 开发期结论 | 实机结论 | 入口接线与测试证据 |
|---|---|---|---|---|
| **GV-08-1** | 主流程断开模型后仍可查看和刷新（同进程断开 ACP 后按需刷新成功，完整重启后离线重开 0 执行且持久反射继续运行，重启后内存型 GV-06 刷新配方边界见 §4.2），点击不产生主人消息；原始 3 条与筛选 2 条一致，第二日窗口正确，重复事件只通知一次，撤权后无新调用 | 仅模拟／离线（自动化通过） | 待实测（真实 ACP / OS 休眠唤醒） | `core.TestGV08_1_EndToEndJourneyACPToModelFreeTwoDayReflexAndRevocation`、`ui.TestGV08_UI_EndToEndACPStreamingExpandEditPinRefreshPromoteAndModelFreeOffline`、`core.TestGV07_1_UnpinnedDryRunRejectAndTwoDayRollingWindowDedup` |
| **GV-08-2** | 旧批准不标为当前通过，不出现评论、推送或合并动作；窄屏、键盘、主题与无 WebView 均有离线证据；真实平台交互另列待实测 | 仅模拟／离线（自动化通过） | 待实测（真实 GitHub / 原生 WebView2 / WKWebView / WebKitGTK） | `core.TestGV08_2_CrossIntegrationKanbanP216DeliverablesP401AndPRTrackingP402`、`ui.TestGV08_UI_CrossIntegrationKanbanP216AndDeliverablesP401`、`ui.TestGV08_UI_NarrowKeyboardThemeNoWebViewAndOfflinePNGEvidence` |

---

## 3. 生成式界面总表（#80 · D166–D171）全链路交付矩阵

| 子项 | 决策 | 核心入口接线 | 开发期结论 | 实机结论 | 代表验证证据 |
|---|---|---|---|---|---|
| **GV-01 (#81)** | D166 / D167 | `internal/deepui/project.go`, `internal/model/generated_view*.go`, `internal/storage/generated_view.go` | 自动化通过 | 不涉及实机依赖 | `deepui.TestGV01_*`, `model.TestGV01_*`, `storage.TestGV01_*` |
| **GV-02 (#82)** | D166 / D167 | `internal/ui/deepui_card_state.go`, `internal/ui/deepview.go`, `internal/ui/views.go` | 仅模拟／离线 | 待实测（原生输入法与流式帧率） | `ui.TestGV02_1_*`, `ui.TestGV02_2_*` |
| **GV-03 (#83)** | D166 / D167 | `internal/ui/deepui_side_app*_gv03.go`, `internal/ui/sidebar.go` | 仅模拟／离线 | 待实测（真实 WebView2/WKWebView/WebKitGTK） | `ui.TestGV03_1_*`, `ui.TestGV03_2_*`, `ui.TestGV08_UI_NarrowKeyboardThemeNoWebViewAndOfflinePNGEvidence` |
| **GV-04 (#84)** | D167 / D168 | `internal/core/generated_view_refs_gv04.go`, `internal/model/generated_view_refs.go` | 自动化通过 | 不涉及实机依赖 | `core.TestGV04_1_*`, `core.TestGV04_2_*`, `core.TestGV08_Matrix_*` |
| **GV-05 (#85)** | D169 | `internal/core/generated_view_pin*_gv05.go`, `internal/ui/deepui_pin*_gv05.go` | 仅模拟／离线 | 待实测（桌面重启与原生侧栏渲染） | `core.TestGV05_*`, `storage.TestGV05_*`, `ui.TestGV05_*`, `core.TestGV08_1_*` |
| **GV-06 (#86)** | D170 | `internal/core/generated_view_bind_gv06.go`, `generated_view_refresh_gv06.go`, `internal/ui/deepui_refresh_gv06.go`, `internal/cli/view_cmd_gv06.go` | 自动化通过（Core/CLI）；仅模拟／离线（UI） | 待实测（真实桌面点击刷新） | `core.TestGV06_*`, `ui.TestGV06*`, `cli.TestGV06CLIViewBindAndRefreshOverHTTP`, `core.TestGV08_1_*` |
| **GV-07 (#87)** | D171 | `internal/core/generated_view_reflex*_gv07.go`, `internal/ui/deepui_reflex_gv07.go` | 自动化通过（Core）；仅模拟／离线（UI） | 待实测（系统级通知/休眠跨日） | `core.TestGV07_1_*`, `core.TestGV07_2_*`, `ui.TestGV07_UI_*`, `core.TestGV08_1_*` |
| **GV-08 (#88)** | D158 / D166–D171 | 全链路集成（Core + UI + #18 + #32 + #33） | 仅模拟／离线（自动化通过，0 失败） | 待实测（见 §5 平台清单） | `core.TestGV08_*` (4/4), `ui.TestGV08_*` (3/3) |

---

## 4. 跨模块真实接线核验、已知边界与失败回退证据

### 4.1 跨模块真实接线状态（#18 / #32 / #33）

1. **#18（P2-16 受管任务看板）**：**已实际接通**。通过 `ActionTaskCreate` / `ActionTaskList` / `KanbanApp` 在同一 `core.Engine` 上联调；已核验 Generated View 快照中的 `GeneratedViewObjectRef` 精确对齐 `ObjectKind="task"`、`ObjectID`、`ObjectVersion` 与 `AttemptID`。
2. **#32（P4-01 产物差异与版本）**：**已实际接通**。通过真实临时 Git 仓库、`PrepareWorkCopy`、`WriteManagedFile`、`SubmitWorkCopyResult` 与 `KanbanDeliverablesController` 联调；Generated View 展开/筛选/刷新不破坏 `WorkCopyArtifactBundle` 版本与只读差异会话，也不覆盖对话草稿。
3. **#33（P4-02 只读 PR 跟踪样本）**：**已实际接通（模拟只读 MCP 夹具）**。通过 `NewGitHubReadOnlyMCPConfig`、`QueryPRStatusViaReflex`、`CreatePRTrackingRule`、`DryRunPRTrackingRule`、`EnablePRTrackingRule`、`ProcessPRTrackingEvent`、`RevokePRTrackingRule`、`ValidatePRNotifyOnlyBoundary` 完成全链路验证；真实 GitHub 登录与线上回调按 D158 标为「待实测」。

### 4.2 诚实披露的运行边界与故障回退证据

1. **同进程断模刷新 vs Core 完整重启后的 GV-06 内存刷新配方（失败关闭）**：联调中实测区分两类场景：(a) **同进程断开模型**（`TestGV08_1` Step 6，主动关闭活跃 ACP 客户端使 `AgentConnected=false` 并替换 `newACPClient` 为禁启工厂）：GV-06 按需刷新成功产出新快照且 **0 模型启动/轮次、0 持久规则**（在桌面 UI 联调 `TestGV08_UI_EndToEnd*` 中，按需刷新同样以 **0 新模型轮次、0 持久规则**完成）；(b) **Core 完整重启后**：当前 `gv06Manager.views` 刷新配方驻留进程内存，对历史已固定卡片调用 `RefreshGeneratedView` 会**安全失败关闭**返回 `403 static_card_not_refreshable`（不崩溃、不捏造数据、保留历史只读快照），而 **GV-05 离线重开（0 执行）** 与 **GV-07 从持久化快照元数据重建并升级持久反射** 均完整跨重启存活。后续如需跨重启按需刷新，可由 GV-06 复用 GV-07 的持久化快照配方重建逻辑。
2. **`CmdSendMessage` 历史消息 ID 与 D162 段消息 ID 接线说明**：当前 `CmdSendMessage` 的主对话事件与 `history.Append` 发出按日编号（`YYYY-MM-DD#NNN`），而 GV-04 ～ GV-07 Core 绑定严格校验 D162 段级消息 ID（`seg-xxxx#NNN`，`validateMessageSegmentMatch`）。因此在 GV-08 端到端联调测试中，完成模拟 ACP 流式回复后显式调用真实 `SendSegmentMessage` 归档段级消息，并将其事件经正常 `ui.State.ApplyEvent` + `Render` 路径注入桌面端再完成 `BindFinalizedGeneratedView`（不修改测试内部私有字段）。后续在主对话发送链路统一输出段级消息 ID 后可直接省去该显式归档桥接。
3. **失败与安全回退路径（全部经自动化验证）**：
   - **流中断 / 语法超限 / 未知 Schema**：按块降级为静态只读文本或安全占位，保留同消息后续正文与兄弟卡片（`deepui.TestGV01_2_*`、`ui.TestGV02_1_*`）。
   - **WebView 不可用**：自动降级为 `ViewStatusDegraded` + 空吊销 `ChannelToken` + 只读离线摘要 + 「返回对话继续」入口，主对话输入与发送零阻塞（`ui.TestGV08_UI_NarrowKeyboardThemeNoWebViewAndOfflinePNGEvidence`）。
   - **缺页 / 远端断线 / 乱序刷新**：保留上次已确认快照与 `ObservedAt`，未知字段保持 `未知` 绝不填零，低代次响应静默丢弃（`core.TestGV08_Matrix_DualClientConflict*`）。
   - **越权 / 撤权 / 伪造消息 / 损坏存储**：立即吊销通道或返回 `HideCachedData=true`，禁止 WebView 伪造刷新/反射/系统动作，损坏固定记录在启动自检标为 `corrupted` 且支持一键移除不阻塞启动（`core.TestGV08_Matrix_*`、`ui.TestGV08_UI_*`）。
   - **发现异常时的停用策略（generated-views.md §7）**：关闭 `EnableDeepUI` 或停用侧边展开入口后，自动回退至原有原生 DeepUI 静态卡 / `OpenReadOnlyDetail` / 纯文本 Markdown，同时保留全部既有受管任务、反射规则、日程 App 与历史段档访问路径。

---

## 5. 汇入 #36（P4-05）的平台实测清单与降级对照（D158）

> 以下所有标记「**待实测**」的项目均需在对应真实操作系统与真实外部服务环境下由主人完成补验，**当前开发期不宣称实机通过**。

| 分类 | 检查项 | 当前状态（D158） | 降级方式 |
|---|---|---|---|
| **Windows 实机** | WebView2 运行时挂载、侧边生成式 App 交互、高分屏 DPI 缩放、中文输入法组合态、系统托盘与锁屏/休眠后 08:00 定时补触发 | **待实测**（离线渲染与模拟桥接已通过） | 缺失 WebView2 时退回 `ViewStatusDegraded` 只读摘要与主对话；Core 与 CLI 独立运行 |
| **macOS 实机** | `darwin/arm64` / `darwin/amd64` 编译、WKWebView 桥接、Retina 缩放、剪贴板/输入法与焦点回返 | **待实测**（本机为 Windows，未在 macOS 宿主实跑） | 缺失 WebView 时退回只读摘要与纯文本；Unix `0600` 权限断言已保留 |
| **Linux 实机** | `linux/amd64` 编译、WebKitGTK 挂载、Wayland/X11 窗口焦点与托盘行为 | **待实测**（本机为 Windows，未在 Linux 宿主实跑） | 缺失 WebKitGTK 时退回只读摘要；`doro` CLI 独立可用 |
| **真实 ACP 底座** | 真实 Claude Code / Codex / OpenCode 登录态下发出「最近七天哪些任务失败了」的真实流式延迟、工具调用 `view.bind` 与跨段无缝感 | **待实测**（协议兼容模拟 ACP 已通过） | 绑定缺失或超时时退回静态可读卡片并说明原因，不伪装已核验 |
| **真实 GitHub 只读集成** | 真实 `gh` CLI / 只读 GitHub MCP 登录、真实 PR 新提交推送与 Webhook/轮询延迟核验 | **待实测**（脱敏只读 MCP 夹具回放已通过） | 读取失败标 `needs_verification`（绝不标通过），可随时停用规则保留原 PR 链接 |

# 阶段 3 本地多任务 ADE 验收报告与并发／恢复边界（P3-06 · V3-01 ～ V3-06）

> **D158 验证边界声明**：本报告记录阶段 3 全部 6 项交付（P3-01 ～ P3-06，设计决策 D145–D148）在**同一集成版本**上的开发期验收证据。所有自动化测试均在空数据目录（`t.TempDir()`）与隔离临时 Git 仓库中执行，使用真实本地 Core / `bbolt` 存储 / 按段封存 Markdown 文档 / 本地 HTTP IPC / 协议兼容模拟 ACP 驱动（`1.0.0-p306-mock`，经内存 `io.Pipe` 走真实 `github.com/coder/acp-go-sdk` JSON-RPC 协议帧）/ 可控屏障与可重放故障注入 / 模拟桌面 `RemoteBridge` + `KanbanApp`。**真实双底座 ACP 并发重叠、真实原生桌面窗口关闭／重开呈现、真实多账号登录环境隔离与真实硬件并发容量及性能统一标记为「待实测」**，绝不把模拟驱动、单底座串行或共享登录别名当作实机并发通过。

- **验收任务**：[P3-06 / Issue #31](https://github.com/klarkxy/dorothy/issues/31)（前置依赖：P3-01 ～ P3-05、P2-20）
- **验收日期**：2026-12-20
- **验证平台**：`windows/amd64`（Go `go1.27.3 windows/amd64`）
- **被测集成基线**：
  - `origin/main`（已合入全部 P2-02 ～ P2-20 与 P3-01 ～ P3-05）：`d777d069029fb882b9edf59fcf701b20d9dbafcd`
  - P3-06 集成验收套件与本报告提交：见本次 PR Head（下列命令与指标均基于同一集成构建实跑）
- **验收结论（开发期）**：
  - **构建与静态检查**：`go build ./...` **PASS**，`go vet ./...` **PASS**
  - **P3-06 专项集成验收**：`go test -v -count=1 -run "TestP306" ./internal/core/... ./internal/ui/...` **3/3 PASS（0 FAIL，0 SKIP）**
  - **全量仓库回归**：`go test -count=1 ./...` **11/11 含测包 100% PASS（12/12 Go 包构建通过，0 FAIL）**
  - **V3-01 ～ V3-06 全量清单**：**6/6 具备开发期自动化／模拟验证证据（0 失败）**；实机项全部按 D158 单列标为「待实测」

---

## 1. 一条主人指令到并发、等待、返工、接手与重启恢复（V3-06 主路径实测）

`TestP306_V306_EndToEndMultiTaskOverlapWaitReworkTakeoverRestart`（Core 全链路）与 `TestP306_V306_ChatAndKanbanAuthoritativeReadbackAcrossCoreRestart`（模拟桌面 `RemoteBridge` + `KanbanApp` + 第二同机 CLI 跨重启一致性）在同一集成版本上完整跑通以下场景：

1. **隔离临时 Git 仓库与主人未提交保护（D147）**：
   - 在临时 Git 仓库中预置主人对已跟踪文件 `ui/selector.go` 的未提交改动以及未跟踪草稿 `master_wip.txt`，全程记录并比对 SHA-256。
   - 单条主人指令（`main` 锚点原稿）生成带 `PublishAuthorized=false`、`do_not_commit`、`show_diff_before_publish` 约束的多分支计划，将 `branch-a-ui`、`branch-b-config`、`branch-c-audit` 分别派发至 3 个独立的 Dorothy 受管 Git worktree。
2. **受控双任务可证明重叠执行 + 前台零阻塞响应（D146 / V3-06）**：
   - `branch-a-ui` 与 `branch-b-config` 通过可控屏障同时进入协议兼容模拟 ACP `session/prompt`，产生**可证的时间戳重叠窗口（57.666 ms）**，同时 `ConcurrencySnapshot().BackgroundActive == 2`（2/2 满载）。
   - 在后台 2/2 满载期间：第 3 项 `branch-c-audit` 显式排队并标明 `background_slots_full`；`main` 前台对话经预留前台槽位即时完成（首响应 **10 ms**）；确定性到期提醒不经推理立即触发 1 次（**0 次额外 ACP 唤醒**）。
3. **等待票据让出／恢复、双次投递去重与已取消票据防复活（P3-03 / D146）**：
   - `branch-b-config` 在轮次中登记等待票据并经 `ErrTurnYielded` 让出活跃槽位（`released_by_yield = 1`）；同一外部结果重复投递两次时仅唤醒 1 次（`effective_wakeups = 1`、`duplicate_receipts_ignored = 1`）。
   - 未完成项 `branch-c-audit` 保留 1 张 `armed` 等待票据（记录明确负责人与下一步）并取消 1 张过期票据；重启后 `armed` 票据保持等待，已取消票据不复活且迟到回执被忽略（`late_receipts_ignored = 1`）。
4. **独立审查退回、返工、断连核对与跨底座接手（P3-05 / D148）**：
   - `branch-a-ui` 在 v1 经独立只读审查段（`codex/gpt-5.3-codex`）批准并受限合入 `main`（仅合入封存交接块、剩余风险与源段引用，原始中间调试输出不渗入主线，`PublishAuthorized=false`，已完成分支禁止重跑）。
   - `branch-b-config` 经历 v1 审查退回 → 同卡返工（Attempt #2）→ 中途 `claude` 额度断连与 `core-checkpoint` 封存 → 写入现场核对 → Dot 拒绝仅手动的 `gemini-manual-only` 并选择获准的 `codex/gpt-5.3-codex` 分叉新 worktree 接手（Attempt #3，主线 `main` 仍保持 `claude/claude-sonnet-4` 不变）。
5. **后台忙碌期第二 CLI 修改验收条件 + 断开客户端 + 重启 Core 权威回读（V3-06）**：
   - 同机第二 CLI（`cli-secondary-p306`）通过本地 HTTP IPC `POST /v1/workflows/{id}/acceptance` 新增验收条件，自动递增 `AcceptanceVersion=2` 并使旧 v2 批准失效（尝试用旧批准结案被 `stale_review_approval` 硬拒绝）。
   - 断开模拟客户端并停启 Core（同一 `dataDir`，产生新 `InstanceID`）：
     - 对话主线（`main` 按段文档与 `GET /v1/segments/main`）与看板模型（`KanbanApp.SyncFromCore` + `InspectTask`）回读**完全一致的权威结果**；
     - 未完成事项保留负责人／控制者（`controller: dot`）、活跃底座与模型（`codex/gpt-5.3-codex` 或 `codex/codex-backup`）、全部 3 次尝试记录、更新后的验收条件与待执行下一步；
     - 授权策略（含 `gemini-manual-only` `allow_autonomous=false`）、等待票据、提醒账本均完整保留（**0 重复提醒、0 复活取消项、0 槽位泄漏**）；
     - 返工产出 v3 复查通过并合入后，主人原始未提交文件 `ui/selector.go` 与 `master_wip.txt` 保持字节级零改动。

---

## 2. 实测指标记录（同一集成版本 · 开发期模拟样本）

以下数据直接采集自 `go test -v -count=1 -run "TestP306" ./internal/core/... ./internal/ui/...` 实跑日志（敏感本机绝对路径已脱敏为 `<temp>`）：

| 指标项 | 实测值（开发期模拟） | 备注与核验来源 |
|---|---|---|
| **模拟驱动版本** | `1.0.0-p306-mock` | 协议兼容 ACP JSON-RPC over `io.Pipe`（`github.com/coder/acp-go-sdk`），支持 `initialize` / `session/new` / `session/fork` / `session/resume` / `session/prompt` / `session/update` / `session/cancel` |
| **任务／模型样本** | `claude/claude-sonnet-4`（6 次 prompt）、`codex/gpt-5.3-codex`（1 次接手 prompt + 独立审查段）；UI 看板测试额外覆盖 `codex/codex-backup` | `gemini/gemini-manual-only` 保持 `allow_autonomous=false` 且跨重启保留 |
| **受控重叠证明（V3-06）** | **重叠确认 `overlapped=true`，重叠时长 `57.666 ms`** | `branch-a-ui`（`02:53:30.4400387` ～ `02:53:30.4987053`）与 `branch-b-config`（`02:53:30.4410385` ～ `02:53:30.4987053`）在各自独立 Git worktree 中同时运行 |
| **并发峰值** | 后台活跃峰值 **`2`** / 总活跃峰值 **`3`**（2 后台 + 1 前台）/ 驻留进程峰值 **`4`** | `ConcurrencySnapshot().Metrics` 实测（`ReservedForegroundSlots=1`, `MaxBackgroundActiveTurns=2`, `MaxIdleResidentProcesses=4`） |
| **资源与槽位释放** | 重启前 `acquired=7, released=7`（含 `released_by_yield=1`）；**重启前泄漏 `0`、重启后泄漏 `0`** | `assertP303NoSlotLeaks` 校验全释放路径守恒且 `TotalActiveTurns == 0` |
| **满载下前台首响应** | **`10 ms`**（后台 2/2 槽位满载期间） | 主线 `HEAD(main)` 走预留交互槽位，不等待后台任务释放 |
| **ACP 唤醒与等待票据计数** | 总 ACP 唤醒 **`7`** 次；等待票据：`armed=3, yielded=3, fulfilled=1, cancelled=1, effective_wakeups=1, duplicate_receipts_ignored=1, late_receipts_ignored=1` | 确定性到期提醒触发 **`1`** 次（**0 次推理唤醒**，重启后再扫仍为 `1` 次，无重复） |
| **受管写入与产物定位** | 受管写入 4 次：`branch-a-ui:selector.go`、`branch-b-config:v1/v2/v3:loader.go`；产物引用：`branch-a-ui:v1`（独立 worktree）、`branch-b-config:v3`（`wcl-0004`）、主线段文档 `<temp>/history/segments/2026-12/seg-0001.md` | `publish_authorized=false`（未获主人授权不提交不发布）；主人未提交草稿 SHA-256 前后完全一致 |
| **跨重启对话与看板一致性** | Core 实例切换 `inst-1a5f695530a4af6f -> inst-7b90b2e419029db6`；`GET /v1/segments/main`、`GET /v1/workflows/{id}/inspect` 与 `KanbanApp` 回读一致 | `cardA`=`completed`（1 尝试、`handoff:seg-0003`）；`cardB`=`in_progress`（单卡追溯全部 3 次尝试、`controller=dot`、`codex/codex-backup`、含第二 CLI 新增验收条件、关联 `armed` 票据）；已取消任务与已取消票据均未复活；桌面未发送草稿保留 |

---

## 3. V3-01 ～ V3-06 全量验收证据矩阵（D158 分层）

> **图例**：
> - `自动化通过`：纯 Core / 存储 / 并发调度 / 票据仲裁 / Git worktree 隔离 / 权限与工作流状态机逻辑，无外部实机硬件依赖，由真实代码路径自动化验证通过。
> - `仅模拟／离线`：完整业务链路与协议形态在集成版本自动化通过，但外部 ACP 底座、真实多账号登录、原生桌面窗口或硬件容量为协议替身／离线渲染，对应实机能力单列标为「待实测」。

| 编号 | 验收目标 | 开发期结论 | 实机结论 | 集成验证测试证据 |
|---|---|---|---|---|
| **V3-01** | 本地 ACP 分叉委派、同名项目隔离、封存交接与单卡不变量 | 仅模拟／离线（自动化通过） | **待实测**（真实 ACP CLI 与登录） | `core.TestP301_EndToEndLocalACPForkDelegationSameModelAndCrossModel`, `core.TestP301_ClientDetachAndReconnectContinuity`, `core.TestP301_V301_SameNameProjectsIsolationAndSingleCardInvariant`, `core.TestP301_FixedFailureAndWaitFixturesWithD158Boundary` |
| **V3-02** | 双后台并发、第三项排队、前台预留即时响应、提醒零等待、取消不误启与单底座收紧排队 | 仅模拟／离线（自动化通过） | **待实测**（真实并发容量与性能） | `core.TestP302_V3_02_TwoBackgroundOneQueuedForegroundImmediateReminderAndCancel`, `core.TestP302_D163_ForegroundConstructingPreemptDemotesToBackgroundAndS2RespondsImmediately`, `core.TestP302_SingleSlotHarnessQueuingAndOrthogonalLocalCapacity`, `core.TestP302_DeterministicCapacityReleaseAllFourPathsZeroLeaks` |
| **V3-03** | 单后台名额让出与恢复、双次投递单次唤醒、结果先到竞态、四断点重启防复活 | 自动化通过（模拟 ACP 恢复） | **待实测**（真实底座 `resume`/`load`） | `core.TestP303_V303_SingleBackgroundSlotYieldAndDoubleDelivery`, `core.TestP303_ProcessReclaimAndCheckpointFallbackResume`, `core.TestP303_ResultBeforeRegistrationRace`, `core.TestP303_CrashAndRestartDurability_AllFourBreakpoints` |
| **V3-04** | Git worktree 并发写隔离、保留主人未提交改动、三路冲突可见、非 Git 串行／隔离与安全回收 | 自动化通过 | **待实测**（非受管外部 Shell 仍不承诺 OS 沙箱） | `core.TestP304_V304_ConcurrentGitWorktreeIsolationAndConflictVisibility`, `core.TestP304_PassiveBackgroundWriteLeaseRule_D163`, `core.TestP304_NonGitSerializedAndIsolatedDir`, `core.TestP304_EdgeCases_MissingDir_LostProcess_BranchHeadMoved_RestartPersistence`, `core.TestP304_SafeCleanupGuards` |
| **V3-05** | 并行委派、独立审查绑定版本、退回返工使旧批准失效、中途断连跨底座接手、主人中途接管与单卡追溯 | 仅模拟／离线（自动化通过） | **待实测**（真实双底座接手与外部服务核对） | `core.TestP305_V305_ParallelBranchesReviewRejectionAndCrossHarnessTakeoverE2E`, `core.TestP305_IndependentReviewBindingReworkInvalidationAndBoundedMainlineMerge`, `core.TestP305_MidTaskMasterTakeoverPromptInjectionAndReleaseBack`, `core.TestP305_ScopedParentCancellationPreservesCompletedAndBlocksSubsequentDispatch`, `ui.TestP305_KanbanSingleCardTracesReviewReworkDisconnectTakeoverAndMasterControl` |
| **V3-06** | 单指令端到端多任务重叠执行、等待／返工／接手、第二 CLI 改条件、断连重启 Core 后对话与看板一致回读及诚实边界验证 | 仅模拟／离线（自动化通过） | **待实测**（见 §5 实机待测清单） | `core.TestP306_V306_EndToEndMultiTaskOverlapWaitReworkTakeoverRestart`, `core.TestP306_V306_ConcurrencyHonestySingleHarnessCapSharedLoginAndCancelRace`, `ui.TestP306_V306_ChatAndKanbanAuthoritativeReadbackAcrossCoreRestart` |

---

## 4. 可复现步骤与全量回归结果

可在仓库根目录直接运行一键复现脚本 [`scripts/verify-p306.ps1`](../../scripts/verify-p306.ps1)，或按顺序执行以下命令：

```powershell
# 一键复现 P3-06 与 P3-01..P3-05（加 -Full 追加全仓 12 包回归）
./scripts/verify-p306.ps1 -Full

# 或分步执行
go build ./...
go vet ./...
go test -v -count=1 -run "TestP306" ./internal/core/... ./internal/ui/...
go test -count=1 ./...
```

全量回归实跑结果（`windows/amd64`，`go1.27.3`，同一集成版本）：

| 命令 / 包 | 结果 | 耗时 | 说明 |
|---|---|---|---|
| `go build ./...` | **PASS** | — | 全部 12 个 Go 包编译通过 |
| `go vet ./...` | **PASS** | — | 静态检查 0 告警 |
| `go test -v -count=1 -run "TestP306" ./internal/core/... ./internal/ui/...` | **PASS（3/3）** | `7.503s` + `10.366s` | P3-06 Core 双测试 + UI 看板重启一致性测试全绿 |
| `go test -count=1 ./...` | **PASS（11/11 含测包）** | `dorothy/internal/core` `154.697s`、`dorothy/internal/ui` `42.778s`、其余 9 包合计 `11.637s` | 全仓回归 0 FAIL、0 SKIP 绕过（`dorothy/cmd/doro` 无测试文件） |

> **集成回归中捕获并修复的测试稳定性问题**：在全仓回归中定位了 `internal/core/p302_concurrency_test.go` 模拟驱动 `p302BlockingRunner.Prompt` 迭代 Go `map` 匹配行为令牌时的随机顺序竞态（当主线唤醒 prompt 同时包含近期历史里的 `REM_NEEDS_INF_HOL` 与当前输入 `HOL_MASTER_CHAT` 时有 ~50% 概率错配旧令牌）。已改为按 `strings.LastIndex` 确定性选取最末出现的令牌（同位置按最长令牌与字典序决胜），连跑 10 次（`-count=10`）10/10 通过且全仓一次全绿。

---

## 5. 并发与恢复边界及实机待测清单（D145–D148 / D158）

### 5.1 明确不可冒充实机并发的边界（已由自动化用例强制校验）

1. **单底座串行 ≠ 并发**：`TestP306_V306_ConcurrencyHonestySingleHarnessCapSharedLoginAndCancelRace` 验证将单一底座收紧至 `MaxActiveTurns = 1` 时，第二任务显式以 `harness_concurrency_cap` 排队且执行窗口零重叠（`w2.StartedAt >= w1.FinishedAt`），绝不将单底座串行记为并发通过。
2. **两个别名共享同一登录 ≠ 双账号隔离并发**：同一测试验证两个指向同一 CLI 且无独立登录目录环境变量的别名会被 `ComputeLoginEnvFingerprint` 标记为互相 `SharedLoginWith`（诚实披露共享登录态），绝不宣称账号隔离或实机并发。
3. **模拟 Worker／模拟 ACP ≠ 实机并发与真实吞吐**：`1.0.0-p306-mock` 仅验证 Core 调度器、槽位守恒、worktree 隔离、票据仲裁与重启恢复语义，不能替代真实多进程 ACP 底座的 CPU／内存／供应商限流与真实首字延迟表现。
4. **受管路径边界（D147 / V3-04）**：Git worktree 隔离与写租约仅约束 Dorothy 受管写入路径，**不是操作系统级进程沙箱**；对任意外部 Shell 或未受管进程的写入不做拦截承诺，发现未知外部变更时改为显式现场核对。

### 5.2 实机待测清单（待主人回实机环境补测后另行归档）

| 实机待测项 | 当前状态 | 需在实机环境验证的内容 |
|---|---|---|
| **两项真实 ACP 任务并发重叠** | **待实测** | 使用两家真实已登录 ACP CLI（或独立隔离登录目录）并行执行两个实际编码任务，采集真实重叠时间窗、首字响应与实际模型核验值 |
| **真实原生桌面关闭／重开呈现** | **待实测** | 后台任务忙碌期间关闭真实桌面窗口（含 WebView2 / WKWebView / WebKitGTK 与系统托盘），从另一 CLI 修改验收条件并重启 Core，再重开原生桌面核对对话与看板呈现 |
| **真实多底座登录隔离与限流** | **待实测** | 在 Windows / macOS / Linux 实机核验各家真实 CLI 配置文件隔离、额度耗尽错误分类与跨底座接手 |
| **真实硬件并发容量与性能边界** | **待实测** | 实测不同并发上限下的真实进程驻留内存、子进程回收、热缓存命中率与高负载前台交互延迟 |

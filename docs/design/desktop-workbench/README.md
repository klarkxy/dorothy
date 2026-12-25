# Dorothy 桌面端工作台 UI/UX 设计定稿与工程对接指南

本文档沉淀 **Dorothy（桃乐丝）桌面端工作台** 的定稿 UI/UX 设计系统、8 张核心界面参考稿及面向 `internal/ui/` 的工程落点，供后续施工会话直接对照实现。

- **设计基线**：[DESIGN.md](DESIGN.md)（亮色「玫瑰与信笺」与暗色「夜樱与梅紫」双主题 Token、三层信任域、字体、间距、键盘可访问性与组件约定）
- **本地样式与配置**：[tailwind.config.js](tailwind.config.js)（版本固定主题配置）、[workbench.css](workbench.css)（已预编译自包含样式表）与 [workbench-a11y.js](workbench-a11y.js)（最小离线键盘交互脚本，支持 `tablist` 方向键 roving `tabindex`、`aria-expanded`、`role="switch"` 与 `⌘K`/`Ctrl+K` 走查），8 页 `screens/*.html` 直接加载，支持仓库内离线预览
- **Stitch 源画布**：https://stitch.google.com/projects/14998421116052558266 （画布仅保留 `DESIGN.md` 与定稿 8 页，已清理早期探索废稿）
- **品牌头像素材**：直接复用仓库内 [dot-avatar.svg](../../../internal/ui/icons/dot-avatar.svg)（所有 `screens/*.html` 均已指向该相对路径，可直接用本地浏览器离线打开预览）；吉祥物配图见 [dot-arrival.jpg](../../mascot/dot-arrival.jpg)

---

## 1. 定稿 8 页核心界面清单

| 编号 | 界面名称 | 尺寸 / 主题 | 信任域 | 本地参考稿 | Stitch Node ID | 主要对应代码 |
|---|---|---|---|---|---|---|
| 01 | 主工作台 · 浅色基准（PR 审阅） | `1440×900` 浅色 | `MCP App` | [01-workbench-light-pr-review.html](screens/01-workbench-light-pr-review.html) | `node_16384869221855672613` | `views.go`, `sidebar.go`, `mcp_apps_ext.go`, `stream_cards.go` |
| 02 | 主工作台 · 暗色「夜樱与梅紫」（任务看板） | `1440×900` 暗色 | `系统 App` | [02-workbench-dark-task-board.html](screens/02-workbench-dark-task-board.html) | `node_9510030902878039977` | `theme.go`, `sidebar.go`, `system_apps_html.go` |
| 03 | 专注模式 · 目录收起态（外部写作沙箱） | `1440×900` 浅色 | `外部沙箱` | [03-focus-mode-external-sandbox.html](screens/03-focus-mode-external-sandbox.html) | `node_2291890826640452500` | `sidebar.go`, `collab_conflict.go`, `observe.go` |
| 04 | 单列迷你管家态（收起工作台） | `460×780` 浅色 | 主外壳 | [04-mini-butler-460x780.html](screens/04-mini-butler-460x780.html) | `node_8913730263079444791` | `app.go`, `views.go`, `stream_cards.go` |
| 05 | 系统 App · 记忆、约定与段历史 | `1440×900` 浅色 | `系统 App` | [05-system-memory-agreements.html](screens/05-system-memory-agreements.html) | `node_13767210064162469052` | `system_apps.go`, `system_apps_html.go` |
| 06 | 系统 App · 反射规则与主动提醒 | `1440×900` 浅色 | `系统 App` | [06-system-reflex-reminders.html](screens/06-system-reflex-reminders.html) | `node_16130867560212903218` | `system_apps.go`, `system_apps_html.go` |
| 07 | 系统 App · 底座、模型与设置 | `1440×900` 浅色 | `系统 App` | [07-system-settings-models.html](screens/07-system-settings-models.html) | `node_5406639513781990037` | `system_apps.go`, `system_apps_html.go`, `theme.go` |
| 08 | 离线韧性态 · 无模型生命循环运行与恢复 | `1440×900` 浅色 | `系统 App` | [08-offline-lifeloop-recovery.html](screens/08-offline-lifeloop-recovery.html) | `node_15959893390260081621` | `views.go`, `system_apps.go`, `system_apps_html.go` |

---

## 2. 不可妥协的 UI/UX 核心规范

1. **一桃乐丝、一主线、无会话列表（含双模式 `<main>` 地标归属约定）**：左侧始终是 `420px`–`460px` 单一连续主线对话（`main` 会话线程），不设多会话侧边栏；后台分叉任务以无边框贴条呈现（支持 `插话引导` / `进度`），不破坏主线心智。在 HTML/ARIA 地标语义上：展开三栏与双栏专注态（`01`–`03`、`05`–`08`）由右侧活动应用面板担任页面唯一顶层 `<main aria-label="活动应用工作区">`（三栏态中 `<nav aria-label="分类应用目录树">` 与 `<main>` 为并列顶层地标，不嵌套在 `<main>` 内，与 `03` 专注态范围一致），左侧主对话列使用顶层 `<aside aria-label="主对话流">` 包裹 `<div role="log" aria-label="对话消息">`（避免 `<main>` 嵌套在 `<aside>` 内）；`460×780` 单列迷你态（`04`）无右侧工作区，主对话流本身即为顶层 `<main>`。
2. **三栏可折叠目录（面向 30–50+ 混合 App 规模化）**：
   - 展开态为「左侧对话 `420px` + 中间分类应用目录 `236px` + 右侧当前活动 App `1fr`」，三栏共享连续 `48px` 顶栏水平基线。
   - 目录顶部提供 `34px` 搜索框（`筛选应用... ⌘K`）与 `30px` 分段切换（`本工作区` / `全部`）；所有分组行严格对齐 `16px` 左侧状态槽位。
   - **活跃 vs 休眠与防误触**：`已打开` 仅在当前激活/悬停行显示快捷关闭 `×`（保留 `草稿` 标签清晰可见，关闭带草稿视图前必须确认），右侧提供弱化文字按钮「`回收非活跃`」（仅关闭无未保存草稿的非活跃视图，自动保留当前视图与所有含 `LocalDraft` 视图）；`已固定 · 休眠` 仅保留快捷入口与排序，零后台资源占用；目录底部固定「`+ 接入网页 / MCP`」与「`设置`」。
   - 点击 `< 收起` 进入双栏专注态（顶栏左侧保留 `应用目录 (N) ▸ ⌘K` 与 `已打开` 计数）；关闭最后一个侧边 App 视图或收起工作台后无缝回归 `460×780` 单列迷你管家窗；窄屏（`<760px`）采用覆盖显示并保留草稿与选区。
3. **原生窗口控件与 App 控件物理隔离（双模式统一关闭视图与草稿保护）**：
   - 展开工作台时（无论是**三栏展开态**还是**目录收起的双栏专注态**），原生窗口控制（`—` `□` `×` 收起到托盘）固定在整窗最右上角，与右侧 App 工具栏的「`刷新` / `固定` / `关闭当前视图`（使用独立 `tab_close` 图标，避免与窗口 `×` 混淆）」通过 `1px` 竖线明确隔离，杜绝误关窗口。
   - **关闭入口与作用范围**：右侧 App 工具栏的「`关闭当前视图`」在三栏态与专注态均常驻可用；目录展开时，`已打开` 行的 `×` 作为补充快捷入口。两者均**仅关闭对应单个 App 视图**，不影响其他已打开视图或整窗状态。
   - **未保存草稿保护（`LocalDraft`）**：当目标视图存在未保存本地草稿（`LocalDraft != ""`，如专注态 `03` 中的 `草稿未存`）时，无论从 App 工具栏「`关闭当前视图`」还是目录行 `×` 触发关闭，都**禁止静默丢弃草稿**，必须弹出面向该视图的非破坏性确认（提供默认安全项「`继续编辑`」、「`保留草稿缓存并关闭视图`」（支持本地缓存时）以及显式危险样式的「`放弃未保存草稿并关闭`」）；`回收非活跃` 则自动跳过所有含 `LocalDraft` 的视图。
   - 仅在 `460×780` 单列迷你态下，窗口控制才回落至主对话顶栏最右侧。
4. **三色信任边界体系（全站统一，亮暗双主题）**：
   - **`系统 App · 本地可信`**：翠绿色（浅 `#2F7D4F` / `#E9F5EE`；暗 `#5CB883` / `#182A20`）
   - **`MCP App · <Server>`**：玫瑰紫（浅 `#851B47` / `#F7EAEF`；暗 `#FFB1C6` / `#2D1F28`）
   - **`外部沙箱 · 只读观察`**：暖琥珀色（浅 `#9A5B13` / `#FEF6E7`，提示条 `#FEF9EE`；暗 `#F0B96B` / `#2D2314`，提示条 `#261E12`）
5. **双向协作与状态自洽**：
   - 右侧锁定选区（`3px` 玫瑰/樱梅色左侧竖条 + `已引用` 标签）与左侧输入框顶部引用芯片视觉语言统一。
   - 左侧摘要卡片实时反映右侧状态（如 `已在右侧展开`、`定位到 L42-L58`），但必须核对当前活动面板、目标对象及选区快照（`ActivePanel`、`ViewID`、`NavEpoch`、`ActiveObjectID` 与 `Selection`/`RangeLabel`），一旦对象切换、面板关闭或引用过期即隐藏「`定位到 ...`」；PR 审阅主按钮为「`在对话中讨论选区`」与「`在 GitHub 打开`」，不提供越权自动合并入口；外部写作页采用版本核对非覆盖建议卡（`接受替换` / `仅复制文本` / `丢弃建议`）。
   - **开关与键盘可访问性**：全站开关组件统一为「`40×24px` 胶囊轨 + `20px` 白圆点（`2px` 内边距）+ 玫瑰激活轨 / `>=3:1` 对比度暖灰关闭轨（浅色 `#8F7D87` / 暗色 `#827385`）」（与 `theme.go` 的 `uiSwitchPill` 及 `workbench_tokens.go` 一致，满足 WCAG 2.2 AA 最小目标尺寸与非文本对比度），并必须使用可键盘聚焦的原生控件（`<button type="button" role="switch" aria-checked="...">` 或 `<input type="checkbox" role="switch">`），通过 `<label for>` + `aria-labelledby`（或显式 `aria-label`）程序化关联可见名称，支持 `Tab`/`Shift+Tab` 聚焦（显示 `2px` 主题色 `focus-visible` 焦点环）与 `Space`/`Enter` 切换。目录搜索框与专注态展开目录按钮声明 `aria-keyshortcuts="Meta+K Control+K"`。静态参考稿中，`05`/`06`/`07` 的次级 `tabpanel-*` 与折叠的 `dir-group-system` 填入代表性业务示例节选，`tabpanel-scope-workspace` 保留最小结构示意，并由 `workbench-a11y.js` 提供离线互斥 `hidden` 面板切换走查；生产运行时由 `internal/ui/system_apps_html.go` 通过 `data-doro-*` 与 `panel-*` 契约负责事件分发与动态渲染，且采用常驻堆叠布局配合 `scrollIntoView` 跳转（其中记忆页的 `panel-memory-spine` 仅含 Summary Spine 滑窗，完整段历史 `data-section="segments"` 位于其外）。
6. **无模型离线生命循环韧性（D97）**：
   - 无可用推理模型时采用温和琥珀色状态（`Core 运行中 · 暂无可用模型`），禁止恐慌式全屏报错。
   - 免模型定时提醒与确定性反射照常运行；主人留言安全落盘并标明「`已安全落盘 · 待模型恢复后处理（保留原话）`」；输入区可继续排队留言；右侧设置支持离线重新探测登录态或一键切换可用底座并恢复待办。

---

## 3. 工程落点与建议施工拆分

建议按以下 4 步（可拆成独立 PR 或按模块顺序提交）将设计落入 `internal/ui/`，复用现有 `SidebarManager`、`SystemAppHost`、`MCPAppHost` 与 `CollabEditCoordinator`，不新增并行状态机：

1. **阶段 A · 主题 Token 与共享原语**
   - `internal/ui/theme.go`：补充三层信任域（`SuccessSoft` / `Warning` / `WarningSoft` / `WarningBanner` / `WarningLine`）亮暗色 Token，统一 `48px` 顶栏高度常量与 `uiSwitchPill` 样式。
   - `internal/ui/mcp_apps_ext.go`：将更新后的亮暗主题与信任域样式变量同步至 `BuildMCPExtAppHostStyles`。
2. **阶段 B · 三栏外壳、窗口控件隔离与可折叠应用目录**
   - `internal/ui/app.go`、`internal/ui/views.go`、`internal/ui/state.go`：在展开态将 `uiWindowButtons` 提升至整窗最右上角（与 App 工具栏竖线分隔），左栏顶栏精简为头像、状态、通知角标与「收起工作台」切换；单列态（`460×780`）保持原顶栏右上角控件与「展开应用目录」入口。
   - `internal/ui/sidebar.go`：扩展 `SidebarManager` 与渲染逻辑，落地 `236px` 可折叠分类目录（搜索过滤 + `⌘K`、`本工作区 / 全部` 切换、`已打开` 仅激活/悬停显 `×`、一键 `回收非活跃` 保留当前视图与含 `LocalDraft` 面板、`已固定 · 休眠`、分组折叠、底部固定 `+ 接入网页 / MCP` 与 `设置`），以及 `< 收起` 后的专注模式顶栏重开胶囊和 `<760px` 窄屏覆盖切换。
3. **阶段 C · 主对话流、后台分叉条与双向选区联动**
   - `internal/ui/views.go`、`internal/ui/stream_cards.go`：将后台分叉任务条改为无边框贴条（`插话引导` / `进度`）；摘要卡的「`已在右侧展开`」与「`定位到 ...`」**不得仅依赖 `SidebarSnapshot.ActiveAppID` 判定**——必须核对 `SidebarSnapshot.ActivePanel`（`AppID`、`ViewID`、`NavEpoch`、`Status`、`ActiveObjectID`）及当前可见性，确认该卡片引用的目标面板与对象当前正处于右侧展开可见状态才显示「`已在右侧展开`」；进一步核对 `ActivePanel.Selection` / `SidebarSnapshot.ActiveSelection`（`ViewID`、`NavEpoch`、`ObjectID`、`RangeLabel`）与卡片目标范围一致时才显示「`定位到 ...`」，凡目标面板已关闭、对象已切换、导航代际（`NavEpoch`）已变化或引用范围不匹配/已过期时，一律隐藏「`定位到 ...`」（并回退为可重新打开的入口）；统一输入框引用芯片、单行模型选择器与附件图标节奏。
4. **阶段 D · 四大系统 App HTML 与离线恢复视图对齐**
   - `internal/ui/system_apps_html.go`、`internal/ui/system_apps.go`、`internal/ui/collab_conflict.go`：按 `02` / `05` / `06` / `07` / `08` 模板统一更新 `RenderSystemAppHTML`（任务看板含暗色与工作副本条、记忆与约定含原话出处与近期摘要主干滑窗、反射规则含做梦待审批零权限候选卡、设置含双向「允许使用 / 允许自主调用」开关与实时生效提示、无模型离线恢复与 4 项守护能力总览），并在外部沙箱页接入 `CollabEditCoordinator` 的版本核对非覆盖建议交互。

---

## 4. 验收与证据约定（遵循 D158）

- **自动化与离线渲染验证**：
  - `go test ./internal/ui/...` 全通过；
  - 使用 `RenderViewPNG` 输出 `1440×900`（浅色三栏、暗色任务看板、目录收起专注态、系统 App 与离线恢复态）、`460×780`（单列迷你态）及 `<760px`（窄屏覆盖态）离线截图，核对无裁切、无错位；
  - 单元测试覆盖：`回收非活跃` 不关闭当前活跃视图与含未保存草稿的视图；外部沙箱不可冒充系统信任域；关闭模型后提醒/反射/设置修复与排队留言落盘均保持可用。
- **真机实测（单列待实测）**：
  - Windows / macOS 真机 WebView2 / WKWebView 渲染、DPI 缩放、`⌘K` 键盘焦点、托盘收起与真实底座切换恢复，待主人真机环境单独补验。

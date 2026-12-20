# 阶段 4 · 协作工作台与桌面日常使用

[交付路线](../README.md) · [第二阶段设计](../p2-app-runtime/README.md) · [阶段 4 开发清单](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4%22)

**P4 是同机 ADE 最后一个交付阶段。** 让主人从一句要求走到可核实的交付物。回到电脑时能看懂进度、继续修改或接管，关掉侧边页面后日常提醒仍然有效。

## 从看板回到对话

主人早上在本机 CLI 交代修改任务，下午在同一台设备打开桌面。对话先说明哪些已完成、哪些正在等、哪些需要主人判断。选中卡片可查看差异、测试和本次执行的依据。主人选中某段改动说「这里保留原来的逻辑」，消息绑定发送时的文件与版本。若目标已变化，展示差异并让主人重新定位。

| 场景 | 首选操作 | 证据不足时 |
|---|---|---|
| 审阅代码 | 先展示结果摘要，按需展开目标文件、差异与检查结果 | 无法定位基准时只给现状和缺口，不猜测改动归属 |
| 等待 PR | 先取得当前提交，再按明确的审查者和检查条件等待 | 评论语义不清时交给 Dot，断连时保留等待。通过通知不包含合并权 |
| 修改段落 | 只取已固定的选区，先展示建议，核对版本后执行获准替换 | 只能读时给出可复制文本，冲突不覆盖草稿 |
| 对照时间线 | 查询片段 ID、时间码和有限的相邻信息 | 有截图但无精确时间时只讨论画面，不猜帧号 |
| 协作浏览 | 主人和 Dot 共用明确关联的浏览器页签，控制者可见 | 独立浏览器窗口继续可用。页面交互不可用时不伪造成功 |

## 单机完成的判断

开发期先用隔离目录、模拟底座、合成任务、假时钟、故障注入和离线渲染跑通从空目录、执行、检查、返工到重启续接的路径。构建与打包可先验证；真机安装、真实登录、托盘、WebView/浏览器控制和日用流程都按 [D158](../README.md#当前范围与验收决定)标待实测。实机部分不阻塞可做的开发与检查，但不给平台发日用结论。

回家后在同一个构建上补一次完整路径；关闭模型后复测本地通知与设置修复。记录提交、系统、架构、缩放、真实工具、产物与失败证据，每个可测平台单独报告。

- **阻止该平台通过**的情况包括重复外部写入、越权、覆盖未确认的修改、无法找到已完成结果、关闭客户端导致 Core 丢失任务。
- **可明确降级**的情况包括缺少浏览器交互画面、无法取得精准时间码或应用只支持只读结果。应展示限制与可行入口。
- **尚未验证**的组合单列。只跑了 CLI 的平台不宣称已完成桌面验收。

## 设计决定

| 编号 | 决定 | 实施边界 |
|---|---|---|
| D149 | 把可交付结果放到既有看板与 App | 对话保留摘要和下一步。差异、日志、原始证据和交付物通过同一任务引用按需展开。 |
| D150 | 以已有工具检验共用操作与反射 | 普通 CLI、MCP、网页仍独立可用。只把已经明确开放给 doro 的动作写入可持续执行的步骤。 |
| D151 | 协作修改要能指出目标与版本 | 通用观察优先，业务上下文按需补充。写入失败时保留建议和主人现稿。浏览器交互画面与模型取图分别判断。 |
| D152 | 单机日常使用单独验收 | 桌面端按平台记录实际构建与降级范围。交付不依赖远程监听、完整浏览器投屏或开发一整套垂直编辑器。 |

## 开发依赖

每项沿用第二阶段的单 Core、段作用域权限、按段历史和反射机制。表中的前置任务约束实际集成，样例和故障测试可提前准备。

| 任务 | 范围 | 前置工作 |
|---|---|---|
| [P4-01](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-01%22) | 从看板打开真实差异、验证结果和交付物 | [P3-04](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P3-04%22)、[#18](https://github.com/klarkxy/dorothy/issues/18)、[#20](https://github.com/klarkxy/dorothy/issues/20) |
| [P4-02](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-02%22) | 验证 PR 跟踪、复审与无模型通知 | [P3-03](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P3-03%22)、[#14](https://github.com/klarkxy/dorothy/issues/14)、[#15](https://github.com/klarkxy/dorothy/issues/15) |
| [P4-03](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-03%22) | 以写作和视频时间线验证同一套协作交互 | [#19](https://github.com/klarkxy/dorothy/issues/19)、[#20](https://github.com/klarkxy/dorothy/issues/20)、[#21](https://github.com/klarkxy/dorothy/issues/21) |
| [P4-04](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-04%22) | 验证浏览器 App 与独立浏览器的协作边界 | [#16](https://github.com/klarkxy/dorothy/issues/16)、[#19](https://github.com/klarkxy/dorothy/issues/19)、[#20](https://github.com/klarkxy/dorothy/issues/20) |
| [P4-05](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-05%22) | 完成桌面首启、打包与单机日常使用验收 | [P3-06](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P3-06%22)、[P4-01](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-01%22)、[P4-02](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-02%22)、[P4-03](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-03%22)、[P4-04](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-04%22)、[#17](https://github.com/klarkxy/dorothy/issues/17) |

## 生成式 App 的联调

[补充设计 D166–D171](../p2-app-runtime/generated-views.md) · [总表 #80](https://github.com/klarkxy/dorothy/issues/80)

1. 接入 P2 的展开与段引用后，[GV-05](https://github.com/klarkxy/dorothy/issues/85) 验证固定和重开，[GV-06](https://github.com/klarkxy/dorothy/issues/86) 验证一次只读刷新。两项可以并行。
2. [GV-07](https://github.com/klarkxy/dorothy/issues/87) 验证从一次失败汇总到定时通知的试跑与独立授权。固定入口不设定执行时间，未固定也可单独建立规则。
3. [GV-08](https://github.com/klarkxy/dorothy/issues/88) 联调看板、P4-01 的产物版本和 P4-02 的旧批准失效场景。补齐回看不重放、切段不串对象、模型断开后规则照常执行和撤权即停的证据。缺少真实入口时标记模拟，不能用样本宣称已接通。

## 开发步骤与验收

### P4-01 · 从看板打开真实差异、验证结果和交付物

主人点开任务就能知道做了什么、改在哪里、还缺什么证据。

1. 复用侧边 WebView 展示目标、实际基准、文件差异、失败检查与结果位置。保留对话和卡片的返回位置。
2. 用任务 ID、源段引用和产物版本绑定差异。主人可对指定差异补充要求，或明确切入对应任务分叉段直接接管输入。
3. 处理大文件、二进制、缺失文件和外部工具不可用。按需读取片段，保留原工具打开入口。

**V4-01**　打开两个同名文件后切换任务，再对第一份差异提问。引用仍指向原版本，重开看板无需再次执行工作。

模拟文件继续变化和过期写回，保留现稿和新旧版本差异。记录窄屏、键盘、焦点与脱敏截图。

沿用[tasks.md](../p2-app-runtime/tasks.md)、[apps.md](../p2-app-runtime/apps.md)、[webview.md](../p2-app-runtime/webview.md)。

### P4-02 · 验证 PR 跟踪、复审与无模型通知

把一次 PR 查询保存为可持续的等待，提交更新后只通知当前有效结果。

1. 现有只读 GitHub CLI 或 MCP 是最终工具入口；开发期替换为固定的脱敏回放。保存仓库、PR、提交、审查者与检查条件，外部工具自行管理登录。
2. 用同一反射完成临时查询、规则试跑和持久等待。事件缺少关键字段时回读，断线时退避，明确失败或待核对。
3. 让新提交使旧批准失效，按提交和规则去重。保留直达证据、暂停和撤销操作。

**V4-02**　开发期用脱敏样本重现旧批准、新提交、重复事件与通过；断开模拟模型后仍只发一次当前结论。真实只读查询留作待实测。

通知不授予评论、推送或合并权限。验证规则停用后没有新调用，记录真实请求与模拟事件的边界。

沿用[reflex.md](../p2-app-runtime/reflex.md)、[capabilities.md](../p2-app-runtime/capabilities.md)、[operations.md](../p2-app-runtime/operations.md)。

### P4-03 · 以写作和视频时间线验证同一套协作交互

开发期用本地静态页面和固定时间线样本，模拟选择、建议、版本冲突和撤销；真实目标页面待实测。

1. 选择普通文本页面和一个能提供片段引用的时间线样例。文本优先通用观察，自绘区域仅在必要时取 App Context。
2. 主人发送后继续编辑，显示针对原文的建议和差异。仅在目标、版本和授权均匹配时允许受管写回。
3. 分别验证选区、光标、焦点切换、放大缩小、撤销以及关闭页面。记录内容读取量、截图次数和模型轮次。

**V4-03**　闲聊和连续编辑不抓页面。能靠选区回答时截图为零。时间线引用能定位片段，缺少可靠时间码时不会猜测精确位置。

真实页面的往返操作放在待实测。写作和时间线分开记录可写、只读或仅样例能力，不新建完整编辑器。

沿用[webview.md](../p2-app-runtime/webview.md)、[app-context.md](../p2-app-runtime/app-context.md)、[ts-bridge.md](../p2-app-runtime/ts-bridge.md)。

### P4-04 · 验证浏览器 App 与独立浏览器的协作边界

让 Dot 和主人看到同一个获准页面。开发期用固定页面、模拟输入/快照与离线渲染验证状态机；浏览器真机操作和平台适用性留待实测。

1. 沿用独立浏览器资料目录和现有 Playwright 通道。关联浏览器页签、视图和控制者，明确接管与释放。
2. 先用快照和模拟定位固定预期；真机阶段再检查键鼠、中文输入、剪贴板、文件选择、缩放和资源释放。
3. 输入失焦、视图换源或敏感区域无法可靠遮挡时停止相关采集。能力不足时保留独立窗口与只读状态。

**V4-04**　主人接管输入时旧动作不落到新页签。关闭侧边页不会关闭用户自己的浏览器，断线后不会重放表单提交。

开发期记录离线可复现结果；实测阶段逐平台记录帧率、延迟、资源占用与无法支持的交互。交互画面只用于本地展示，不向模型持续送帧。

沿用[apps.md](../p2-app-runtime/apps.md)、[webview.md](../p2-app-runtime/webview.md)、[capabilities.md](../p2-app-runtime/capabilities.md)。

### P4-05 · 完成桌面首启、打包与单机日常使用验收

开发期验证构建、打包和模拟日用脚本。实际安装、底座登录、原生桌面与次日使用留到主人回家后。

1. 分别准备 Windows、macOS、Linux 的构建与依赖说明，验证 CLI 独立启动及桌面连接同一 Core。
2. 从空目录用模拟底座演练提醒、任务、看板交互和重启。真实底座、托盘、桌面启动与次日使用另列待实测。
3. 附功能与平台矩阵、资源开销、诊断采集和已知限制。主流程失败、越权和重复写入必须单列阻塞。

**V4-05**　开发期用自动化检查离线设置、历史、产物引用、前台返回和退出边界。实际构建的完整日用路径按平台逐项补验，未验不得宣称通过。

平台和可选能力分别判定。未实测平台不宣称支持。浏览器投屏失败可降级，不包含原生远程 Worker。

沿用[delivery.md](../p2-app-runtime/delivery.md)、[validation.md](../p2-app-runtime/validation.md)、[apps.md](../p2-app-runtime/apps.md)。

## 交付记录

在对应 Issue 中记录构建版本、环境、复现条件、已授权范围、预期和实际结果。实机通过、仅模拟、失败和未验证分别登记。关键证据使用脱敏引用，不提交原始主人记忆、登录材料或第三方私人文件。

- **阶段 4 开发期整体验收报告（P4-05 / V4-01 ～ V4-05）**：见 [acceptance.md](acceptance.md)（构建与打包说明见 [docs/build-packaging.md](../../docs/build-packaging.md)，一键复现脚本见 [scripts/verify-p405.ps1](../../scripts/verify-p405.ps1)；实机项全部按 D158 单列标为「待实测」）。

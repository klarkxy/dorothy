# 计划

所有计划按阶段存放，每个阶段一个目录，用来回看当时的想法。

| 阶段 | 目录 | 内容 | 状态 |
|---|---|---|---|
| 0 | [p0-design/](p0-design/) | 方案讨论：为什么做、做成什么样、不做什么（D1–D38） | 已完成 |
| 1 | [p1-single-bot/](p1-single-bot/) | 第一个里程碑：单个 bot 的形态，包括主动性 | 已完成（原型验收通过） |
| 2 | [p2-app-runtime/](p2-app-runtime/) | Dorothy Runtime（桃乐丝运行时）。单 Core、统一会话、`doro` 权限、反射与 App。[开发顺序](p2-app-runtime/delivery.md)（D70–D144，旧稿 D48–D69 已废止） | 设计草案（未施工） |
| 3 | [p3-local-tasks/](p3-local-tasks/) | 真实 ACP 委派、并发、挂起、工作副本与验收（D145–D148） | 已排期，未施工 |
| 4 | [p4-workbench/](p4-workbench/) | 产物审阅、外部等待、协作编辑、浏览器与桌面实测（D149–D152） | 已排期，未施工 |
| 5 | [p5-devices/](p5-devices/) | 跨设备续接、可撤销授权与远端执行（D153–D156） | 已排期，未施工 |

## 从原型到日常使用

**当前从 [#4 单 Core 启动](https://github.com/klarkxy/dorothy/issues/4) 开始。** [第二阶段总表](https://github.com/klarkxy/dorothy/issues/2) 包含 19 项工作与 78 个验收场景。阶段 3 至 5 再分为 15 项，沿用已有接口和生命循环。任务编号不随排期变化。测试直接用新环境，延续 D144。

| 交付节点 | 主人能完成的事 | 可以提前准备的工作 |
|---|---|---|
| [P2-05](https://github.com/klarkxy/dorothy/issues/7) | 关闭模型与客户端，提醒照常记录，稍后从另一入口查看 | 在队列职责确定后同步准备客户端 |
| [P2-20](https://github.com/klarkxy/dorothy/issues/22) | 从 CLI 与桌面管理同一项工作，确定性规则可独立执行 | 会话、换段、尝试记录接通后即可准备真实委派 |
| [P3-06](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P3-06%22) | 真实并行执行、等待、接管、返工与继续工作，交付物能定位 | 工作副本完成后可做差异视图。外部页面可先验证通用观察 |
| [P4-05](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P4-05%22) | 单机 ADE 可以日常使用，按实测平台说明安装与限制 | 本地多任务验收后即可独立准备设备配对 |
| [P5-04](https://github.com/klarkxy/dorothy/issues?q=is%3Aissue+in%3Atitle+%22P5-04%22) | 从另一台设备续接，必要时在授权节点执行，失联后有据可查 | 远端客户端和执行节点可分别接入，最终双机联调 |

各项按依赖排期，不预设日历工期。开发者可在前置任务完成后并行推进不同模块。**单机交付不等待跨设备执行。** 新增范围只补足实际交付需要的能力。继续复用底座工具、标准 MCP 和 CLI，不新增插件体系、第二个调度器、全量编辑器或模型自动路由。

## 约定

- 目录名用 `p<序号>-<短名>`，按顺序递增。
- 决策编号（D1、D2……）全局连续，新阶段接着往下编。
- 已结束阶段的文档保持原样。后来推翻了早先的决策，就在新阶段里写明"推翻 Dxx，原因是……"，不回头改旧文档。

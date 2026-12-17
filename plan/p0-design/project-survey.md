# 项目盘点与 Personal Agent 收拢建议

> [!WARNING]
> 这是最初的盘点。第 3、4 节的建议（以 ALLMIND 为种子、从 ZCode 摘组件）已被后续讨论推翻，最新结论见 [decisions.md](decisions.md)。

依据：`H:\Code` 下 24 个目录、`H:\Archive` 下 9 个目录、`H:\Reference\ZCode` 的 README、git 历史和作者统计（截至 2026-12-17）。

## 1. 同一组想法，被你写了很多遍

把项目按"它到底在解决什么"归类，重复非常明显：

| 能力 | 已经实现过的地方 | 次数 |
|---|---|---|
| **委派/调度**：主 Agent 拆任务，交给别的 Agent 在隔离环境里执行并验收 | ALLMIND（工单→Run→冻结交付→验收→mark_applied→评分）、Agent-Bridge（驱动 10 种 CLI）、Dorothy（并行派发、diff 审阅、三次卡住即停）、dsh-delegation / dsh-model-hub、gemini-loop（云端大脑+本地手脚） | 5 |
| **信任与审核**：什么能放行、什么要停下来问人、结果怎么证明 | dsh-safe-auto（审核模型审批）、Margo（证据门控的 review）、Dorothy 确认卡片、astra-gemini（沙箱+补丁校验）、dsh-secret-manager、no-stop-gpt | 6 |
| **模型接入**：多账号、多订阅、BYOK、选模型 | OCG / ocg3、magpie-plugins（40+ 订阅）、dsh-newapi、devin-model-picker、dsh-model-picker、devin-byok | 6 |
| **记忆与连续性**：长期记忆、一个 Agent 一条连续对话、回顾、自我改进 | DS Bot 愿景、dsh-recap、dsh-session-manager、dsh-mood、dsh-current-title、AutoEvo、dsh-autoplay（跑通的经验沉淀成本地知识） | 7 |
| **例行任务**：定时、配方、盯 CI | Dorothy recipes/schedules/watch、gemini-loop 每小时唤醒、autoplay routines | 3 |
| **信息输入** | zhihu-search、dsh-web-search-manager、dsh-zhihu | 3 |
| **专业工作台**：中间是作品，AI 在侧栏 | dsh-editor（写作）、dsh-copilot-ui、Deep View、MiniMax MiniApps、year-of-agents | 5 |
| **宿主适配**：给别人的产品打补丁 | devin-zh-hans、devin-model-picker、dsh-spaces、dsh-font、dsh-context-cleaner、dsh-prompt-override、dsh-update、dsh-dev-index | 8 |

> [!IMPORTANT]
> 最后一行是真正的出血点。最近的提交大多在追宿主版本：`ds-dot` "drop the host version ceiling so Harness 0.3.0-rc.2 loads Dot"，`dsh-spaces` "support DSH 0.3 RC without breaking 0.2"，`devin-zh-hans` "适配 Devin 3.17.21 的 shadow DOM"。分散的根源不全是想法太多，还有一个原因：每个想法都长在别人的宿主上（DSH、Devin、MiniMax Code、OpenCode），宿主一升级，你就得逐个回去修。

## 2. 你的 Personal Agent 其实已经有设计了

把上表合起来，内核大致是这样（每块都有现成实现可以参考）：

```mermaid
flowchart TD
    U["你"] --> Shell["GUI 外壳（可替换）"]
    Shell --> Core["Personal Agent 内核（本机常驻服务）"]
    Core --> Mem["记忆与连续性"]
    Core --> Task["任务/委派/冻结交付/评分"]
    Core --> Trust["信任层：审批档位、审核模型、证据门控"]
    Core --> Routine["例行任务与盯梢"]
    Core --> Prov["模型接入层"]
    Task --> Exec["执行器：Claude Code / Codex / DSH / ZCode ... CLI"]
    Core --> Tools["信息与工具：知乎、联网搜索、ADB、浏览器"]
    Shell --> Bench["工作台视图：写作、代码 review、diff、生成式 UI"]
```

最贴近"内核骨架"的是 **ALLMIND**：本机服务，HTTP、MCP、CLI、Web 四个入口，TS/pnpm，已有任务→执行器→交付→验收模型，只有 36 个提交，包袱小。**Dorothy** 提供协调者人格和例行任务，**Agent-Bridge** 提供执行器适配，**OCG** 提供模型接入，**Margo / safe-auto** 提供信任层。

## 3. 从 0 开始，还是基于 ZCode 二开？

ZCode 的情况：Apache-2.0，约 8,600 个 TS/TSX 文件、20+ 个包；上游由 "ZCode Source Sync Bot" 整版灌入，2 个月内从 v3.14 发到 v4.0，共 12 个版本，没有逐个提交的历史。

| 方案 | 好处 | 代价 |
|---|---|---|
| **A. Fork ZCode 二开** | 第一天就有成熟的桌面端、Web 和 CLI | 每次上游整版灌入都是一次大合并，你会重演追 DSH / Devin 版本的局面，而且这次规模大一个数量级。ZCode 的中心是"编码会话"，你的中心是"长期存在的 Agent + 任务 + 记忆 + 多执行器"，主干对不上，改到后来就是硬 fork 一个 8,600 文件、而且你并不熟的代码库 |
| **B. 完全从 0 重写** | 架构完全按你的想法来 | 很容易变成第 25 个项目；GUI 打磨很耗时间（dsh-editor 545 个提交里很大一部分在界面上） |
| **C. 自建内核 + 薄外壳，从 ZCode 摘组件（推荐）** | 你独有的东西（委派、信任、记忆、例行、模型接入）放在自己掌控的内核里；GUI 只是一个客户端，以后可以换 | 前期 GUI 会比较简陋；从 ZCode 摘组件要自己维护那部分代码 |

推荐 **C**，理由：

1. **你的差异化不在 GUI。** 上表 8 行里，没有一行是"做一个更好的聊天界面"。GUI 是最容易借、最容易换的一层。
2. **内核不要依附任何宿主。** 这是你这几个月付出最多的教训。ZCode、DSH、Claude Code 都应该是内核可以调度的**执行器**（Agent-Bridge / ALLMIND 的思路），而不是内核寄居的地方。
3. **Apache-2.0 允许摘取。** `packages/ui`、`stream-animate`、`rpc`、`share-ui` 这类组件可以按需复制进来（保留 NOTICE），不用跟着上游走。
4. **不是真的从 0 开始。** 以 ALLMIND 为种子，把 Dorothy、Agent-Bridge、OCG、safe-auto、Margo 的核心逻辑按模块迁进来，更像"合并"，不是"重写"。

> [!WARNING]
> 方案 C 最大的风险是范围失控。建议给第一个里程碑一条硬标准：**它能替代你日常在用的 2~3 个工具**（比如 Dorothy 的派发 + Margo 的 review + OCG 的模型接入）。替代之前不加新功能。

## 4. 收拢动作（建议）

| 处置 | 项目 |
|---|---|
| **并入内核**（逻辑迁移后封存原仓） | ALLMIND（种子）、ds-dot/Dorothy、Agent-Bridge、gemini-loop、dsh-safe-auto、dsh-delegation、dsh-recap / session-manager / mood、OCG |
| **作为内核的独立组件保留** | Margo（Go CLI，可作为执行器或信任层服务调用）、zhihu-search（工具源）、dsh-autoplay（以后做成一种"技能"） |
| **作为工作台视图，后置** | dsh-editor、dsh-copilot-ui、Deep View、year-of-agents |
| **维持现状、只修不加** | DS Bot（你只有 239/≈9.3k 个提交，方向不由你一个人定）、MiniMax-Code-MiniApps、magpie-plugins、sata-license |
| **停止投入，移入 `H:\Archive`** | devin-zh-hans、devin-model-picker、devin-byok、dsh-spaces、dsh-font、dsh-context-cleaner、astra-gemini、idol-sdk、dsh-newapi-qa、gloop-sandbox.git |

> [!NOTE]
> 表里不少 DSH 插件和 Devin 扩展有外部用户（插件站、Release、赞助）。封存前建议在 README 写明"停止维护"，再发一个最终版本，像 AutoEvo 那样处理。

## 5. 动手前需要你拍板的问题

1. **Personal Agent 的边界**：主要服务编码（派发、review、盯 CI），还是要覆盖写作、知乎、游戏、待办这种"生活层"？这决定内核里第一个要做好的是"任务委派"还是"长期记忆"。
2. **自己的 Agent loop 还是借用 runtime**：主 Agent 用自己写的 loop 加模型接入层，还是继续用 DSH 当运行时？推荐自己写主 loop，DSH 和其他 CLI 都降级为执行器；但如果你很依赖 DSH 的插件生态，答案会变。
3. **外壳形态**：沿用 ALLMIND 的"本机服务 + 浏览器 Web UI"（最快），还是一开始就做 Electron/Tauri 桌面端？
4. **公开插件的去留**：DSH 插件生态（dsh-plugins、Dorothy、Spaces）是否继续对外承诺兼容？

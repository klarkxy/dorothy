# 阶段 1 开工提示词

2026-12-17 用于在 Antigravity 里配合 `/swarm` 和 `/poteto-mode` 无人值守开工。

```text
目标：无人值守地完成 Dorothy 阶段 1 的可运行原型（单个 bot 的形态，包括主动性），中途不要等我。我要出门，回来时希望看到能跑的原型、验收证据和进度记录。

仓库：H:\Code\dorothy。先完整读这三份，所有设计以它们为准：
- plan/README.md（阶段与编号约定）
- plan/p0-design/decisions.md（D1–D38）
- plan/p1-single-bot/README.md（阶段 1 的范围、不做的事、待实测项）

一、硬性约束
- 遵守 H:\AGENTS.md。H:\Code\ 下只放主仓库；临时原型放 H:\Temp\dorothy-spikes\<名字>\；worktree 一律建在 H:\Worktrees\dorothy-<名字>；缓存一律放 H:\Caches\。T:\ 已停用，不许写入或引用。
- 开发和测试用的数据目录放在 H:\Temp\dorothy-dev-home\，包括浏览器 profile。不许写我的真实 home 下的 Dorothy 数据。
- 不许修改我的全局 agent 配置，例如 ~/.claude、~/.codex、~/.gemini 下的设置。禁用 subagent、全自动模式这类配置，只能通过启动参数、环境变量，或 Dorothy 自己工作目录里的项目级配置来做。
- 旧项目只作参考，包括 H:\Code\ds-dot 和 H:\Code\margo（D7）：可以读，不许改，不许把代码搬进来当基础。
- p0-design 里的文档保持原样，不许修改。
- 测试会消耗我已登录 agent 的额度。日常迭代固定用一家，其他几家只做必要的兼容验证。
- 需要停下来的情况只有这些：推送远程、发布、删除 H:\Temp 和 H:\Worktrees 以外的数据、需要花钱。除此之外，遇到分歧自己判断，把理由记下来继续做。

二、哪些决策可以改
- 方向性决策不许改：D5–D16、D18、D27–D31、D34–D37。包括：用 ACP 客户端驱动官方 agent、不做插件、不做审批层、隐藏会话、doro 命令行、过去/现在/未来的记忆结构。
- 实现层决策可以按实测证据推翻：D21（mygo）、D22（浏览器方案）、D24（KV 选型）、D19、D20 的具体实现等。推翻时，在 plan/p1-single-bot/README.md 写"推翻 Dxx，原因……，改为……"，新决策从 D39 起编。这台机器只有 Windows，macOS 和 Linux 的结论只能靠读源码、文档和 issue，报告里要标明哪些是实测、哪些是推断。

三、步骤
1. 实测。四项彼此独立，可以并行：
   ① mygo：原生界面加内嵌 webview 能否在 Windows 跑通；跨平台支持程度；托盘常驻怎么做。
   ② ACP：Go SDK 是否可用，用它驱动 agent 完成多轮对话；Claude Code 和 Codex 怎么特殊处理；session/load 的支持情况；全自动模式；权限请求自动放行；各家 subagent 怎么禁用。
   ③ 人格与换段：人格和 D12 防注入规则的注入方式及效果；换段后对话能否无感延续。
   ④ 工具通道：最小 doro 命令行能否被 agent 通过 shell 调用；agent 能否读取 doro 输出的截图文件；Windows 下的参数转义；沙箱是否拦截本机通信；Playwright MCP 直接调 Chrome、使用独立 profile。
   每项写报告 plan/p1-single-bot/spikes/<编号>-<短名>.md，包括结论、证据、实测或推断的标注、对决策的影响。原型代码放 H:\Temp\dorothy-spikes\，不进仓库。
2. 定案。根据实测结果，在 plan/p1-single-bot/README.md 补上"实测结论"（含 D39 起的新决策）和"验收标准"。验收标准必须是可观察的行为，至少包括：
   - 关掉应用再打开，对话能接上；
   - 换段后还记得刚才说的话，用户看不出换过段；
   - 约定由 Dot 写，并带出处；
   - 认知可查看、带版本；
   - 设一个提醒，到点会触发并唤醒 Dot；
   - 能让 Dot 打开网页并完成一个简单操作；
   - 换一家 ACP agent 也能跑。
3. 先定数据形状和包边界，再动手实现：会话与换段、主队列、记忆（历史文件 + KV）、doro 命令行、ACP 客户端、界面。并行实现时，按包划分文件归属，互不重叠。
4. 实现阶段 1 的原型，范围以 p1 README 为准，不做范围外的东西。
5. 逐条对照验收标准，在真实运行的应用上验证，不能拿"能编译"或单元测试代替。截图和日志放 plan/p1-single-bot/evidence/，结果写进 plan/p1-single-bot/acceptance.md。没通过的项要么修好，要么写明原因和剩余工作。

四、过程要求
- 维护 plan/p1-single-bot/progress.md：每完成一步，追加一段，写做了什么、结论、下一步。我回来先看这个。
- 各 worker 只写自己负责的文件，不提交；所有提交由协调者统一做。按可验证的小单元提交，提交信息用英文 conventional commits。不推送远程。
- 文档用中文，代码注释和标识符用英文。

完成标准：验收清单全部通过（或已写明未通过的原因），代码和文档都已提交，progress.md 里有最终总结，包括怎么启动、哪些已验证、已知问题、下一阶段的建议。
```

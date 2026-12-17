# Dorothy

Dorothy（命令行 `doro`）是一个运行在桌面端的 personal agent：一个有主见的管家，只服务一位主人。

- 你面对的只有 Dorothy 和一条连续的对话，没有会话列表。
- 她用你本机已登录的 ACP agent（Claude Code、Codex、Gemini CLI 等）作为大脑，能力不做阉割。
- 她记得过去（历史）、掌握现在（正在运行的定时与任务）、维护未来（约定与认知），会主动提醒和自己醒来。

## 状态

阶段 1（单个 bot 形态）可运行原型已完成并通过实机验收（AC-1 ～ AC-8 全通过）。设计与验收记录见 [plan/](plan/README.md) 与 [plan/p1-single-bot/progress.md](plan/p1-single-bot/progress.md)。

## 名字

Dorothy 延续自作者早先的 DSH 插件 Dorothy（`ds-dot`），这是脱离任何宿主、从零重写的独立版本。命令行叫 `doro`，是为了避开 Graphviz 的 `dot` 命令。

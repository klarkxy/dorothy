<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/mascot/Dorothy-Lockup-Dark.svg">
    <img src="docs/mascot/Dorothy-Lockup.svg" width="342" alt="Dorothy 双色粉鲸鱼标志">
  </picture>
</h1>

![Dorothy 的吉祥物粉肥鱼，拎着行李箱来到门口](docs/mascot/dot-arrival.jpg)

<p align="center"><a href="docs/mascot/README.md">粉肥鱼 · 吉祥物、标志与应用图标</a></p>

Dorothy（命令行 `doro`）是一个运行在桌面端的 personal agent：一个有主见的管家，只服务一位主人。

- 你面对的只有 Dorothy 和一条连续的对话，没有会话列表。
- 她用你本机已登录的 ACP agent（Claude Code、Codex、Gemini CLI 等）作为大脑，能力不做阉割。
- 她记得过去（历史）、掌握现在（正在运行的定时与任务）、维护未来（约定与认知），会主动提醒和自己醒来。

[Personal Agent 的哲学](philosophy/README.md) · [第一篇　生命与 Loop](philosophy/01-life-and-loop.md) · [第二篇　会话与 Segments](philosophy/02-sessions-and-segments.md) · [第三篇　事件与 Reflex](philosophy/03-events-and-reflex.md)

[Life Loop 如何选择 Agent Loop](docs/life-loop.md) · [讨论原文](history/README.md)

## 本地 Core

先构建 CLI：`go build -o doro ./cmd/doro`（Windows 上使用 `doro.exe`）。
在一个终端运行 `doro --data-dir <dir> serve`，其余终端用同一数据目录和以下命令连接：

- `status`、`history recent`：查看运行状态和历史。
- `reminder add`、`reminder list`：用现有提醒命令管理同一份数据。
- `settings`、`message --text "稍后处理"`、`stop`：需要在调用终端设置 `DORO_OWNER_TOKEN`，值取自本次 `serve` 启动时的终端输出。它仅对当前进程有效，不保存在发现文件中。不要把它贴进聊天、脚本或日志。

当前独立 Core 不运行推理，即使已有模型配置；收到的消息保留为待处理。桌面模式沿用原访问方式，不提供这些新增的主人命令。关闭普通 CLI 不会停止服务。

同一目录只有一个 Core 能持有数据。第二次启动会报目录被占用，不会替换运行实例。固定提醒可以在没有模型时执行。桌面自动接入独立 Core 仍是后续工作。

独立入口可通过 `python scripts/check-headless.py <doro路径>` 在临时目录中验证。

## 查找工具与执行临时反射

用 `doro app list --search "github pr"` 查找当前身份可见的操作。结果只包含匹配的操作及其调用方式。收到 `next_offset` 时，将它传给同一查询的 `--offset`。不带搜索词的 `doro app list` 仍显示完整的受管目录。

`doro reflex run --file steps.json --max-output-bytes 32768` 可限制返回的数据量。执行前可加 `--dry-run` 检查计划与权限。详见[临时反射的执行和回执](docs/life-loop.md#临时反射的执行和回执)。

## 名字

Dorothy 延续自作者早先的 DSH 插件 Dorothy（`ds-dot`），这是脱离任何宿主、从零重写的独立版本。命令行叫 `doro`，是为了避开 Graphviz 的 `dot` 命令。

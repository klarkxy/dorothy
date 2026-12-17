# Spike 4：`doro` 命令行通道、Windows 转义、截图读取与 Playwright MCP 实测报告

- **日期**：2026-12-17
- **相关决策**：D15（`doro` 命令行工具通道）、D22（Playwright 管理浏览器）、D33（独立持久 browser profile）、D35（产品名 Dorothy / CLI `doro`）、D36（Phase 1 单个 bot 范围与独立窗口浏览器）
- **实测环境**：Windows 11（`go1.22.5` 本机 / `go1.26.12` via `GOTOOLCHAIN=auto`、`Node v26.10.0`、`npm 11.10.0`），CLI 含 `claude 2.1.337`、`codex-cli 0.177.4`、`opencode 1.19.0`；系统已安装 Chrome（`C:\Program Files\Google\Chrome\Application\chrome.exe`），缓存目录 `H:\Caches\playwright\chromium-1243`；`@playwright/mcp@0.0.87`（底层 `Playwright 1.66.0-alpha-2026-12-10`）；官方 Go MCP SDK `github.com/modelcontextprotocol/go-sdk@v1.9.1`。
- **原型代码与测试目录**：`H:\Temp\dorothy-spikes\04-tools\`（`cmd/dorod`、`cmd/doro`、`cmd/mcpprobe`、`internal/ipc`、`bin/*.exe`、`pw-mcp/`），测试运行目录 `H:\Temp\dorothy-dev-home\spike-04\`。全程未修改任何全局配置（`~/.claude`、`~/.codex`、`~/.config/opencode` 只读），未泄露任何密钥。
- **标注约定**：全文每条发现均明确标注 `[实测]` 或 `[推断]`。

---

## 1. 结论摘要

1. **`doro` CLI + 本机 HTTP IPC（`127.0.0.1:<port>` + Bearer token）是最稳妥的跨平台方案** `[实测]`
   - 在 Windows 上同步实测了 `http`（`127.0.0.1:<port>`）、`unix`（`doro.sock`）、`pipe`（`\\.\pipe\doro-spike-04`）三种 IPC 通道，三者均可连通同一个 `dorod.exe` 守护进程。
   - **首选 `127.0.0.1` HTTP + Bearer token**：纯 Go 标准库实现、无第三方依赖（Windows Named Pipe 需额外引入 `github.com/Microsoft/go-winio`）、无 Unix socket 路径长度上限（~108 字节）与 Windows 旧环境兼容顾虑，在 Claude Code、OpenCode、Codex（`danger-full-access`）中全部一次跑通。
2. **Windows 沙箱关键发现：Codex `workspace-write` 在本机 Windows 环境下会阻塞工具执行，非本机网络问题** `[实测]`
   - Claude Code（`bypassPermissions`）和 OpenCode（`--pure --auto`）在 Windows 上默认不拦截 `127.0.0.1`、`unix` 或 `pipe`。
   - Codex 0.177.4 在 `-s workspace-write` 模式下会启动 `codex-windows-sandbox-setup.exe`（实测参数含 `mode: "full"`、`allow_local_binding: false` 并遍历用户目录下数十个 `read_roots`），导致 `exec_command` 长时间卡死（>35–45s 未返回）；切换 `-s danger-full-access`（或 `--dangerously-bypass-approvals-and-sandbox`）后 3–5s 完成且三种 IPC 全部通过。这与 D11（全自动模式、不做审批层）一致：Phase 1 驱动 Codex 应使用无阻断的全自动执行策略（见 Spike 2 `agent-full-access`）。
3. **Windows 参数转义陷阱真实存在，必须将 `--stdin` / `--file` 作为标准兜底约定** `[实测]`
   - `cmd.exe` 会吞掉闭合引号前的反斜杠（`C:\Users\guest\test\"` → `C:\Users\guest\test"`）；Windows PowerShell 5.1（`powershell.exe`）会把转义双引号拆成多段参数并静默剥离单引号内的 `"`；唯有 PowerShell 7（`pwsh.exe`）与 Git Bash（`C:\Program Files\Git\bin\bash.exe`）在正确引号下能保真。
   - 仅在 `doro --help` 中提示“复杂文本优先使用 `--stdin` 或 `--file`”，Claude Code 实测立即主动采用 `doro echo --stdin` 无损传入 `你好"Dorothy"\test\`（`byte_len=21, valid_utf8=true`）；而 OpenCode 走 bash 行内传参时模型自己多加了引号与反斜杠。
4. **截图读取能力需严格区分“Harness 能力”与“模型视觉能力”** `[实测]`
   - Magpie `remote-magpie/group/deepseek-v4.1-flash` 本身**具备完整视觉能力**，能准确识别 360×120 测试 PNG 的蓝底、左上角红块、右上角绿块及白色像素字 `DORO SHOT 04`（甚至指出 `0` 中间带斜点）。
   - **三家 Harness 均能读取本地 PNG 路径，但 OpenCode 存在配置陷阱**：Claude Code（`Read`）与 Codex（`view_image`）开箱即用；OpenCode（`read`）虽然已将 PNG 读为 `data:image/png;base64,...` 附件，但若自定义 `opencode.json` 模型未声明 `"modalities": {"input": ["text", "image"], "output": ["text"]}`，OpenCode 会在发送给模型前直接报错 `Cannot read image (this model does not support image input)`，补齐 `modalities` 后立即恢复正常。
5. **`go-sdk@v1.9.1` + `@playwright/mcp@0.0.87` + 独立 Chrome Profile 全部跑通，建议 Phase 1 即由核心进程托管 Playwright MCP 并通过 `doro browser` 暴露** `[实测]` `[推断]`
   - 官方 `github.com/modelcontextprotocol/go-sdk@v1.9.1` API 成熟（但要求 `go >= 1.25.0`），通过 `mcp.CommandTransport` 直接拉起 `node cli.js` 驱动系统 Chrome（`--browser chrome`）与 Playwright Chromium 均一次成功；在宿主已有 24 个用户 `chrome.exe` 进程运行时，带 `--user-data-dir` 的独立 Chrome（8 个进程）零锁冲突启动，且重启后 `localStorage`（`Restored: kept-2026`）完整保留。
   - **架构建议**：即使在 Phase 1（D36），也建议由 Dorothy 核心通过 `go-sdk` 持有 Playwright MCP 长连接并经 `doro browser ...` 暴露给 agent（匹配 D15），而不是直接把 Playwright MCP 挂进 ACP 会话——核心托管能让浏览器在 D8/D14 无感换段（ACP 进程重启）时保持页面与登录态不断，并为 Phase 2（D22）接管 CDP screencast 铺平道路。

---

## 2. `doro` 命令行与本机 IPC / 沙箱实测

### 2.1 原型设计与三种 IPC 对比

在 `H:\Temp\dorothy-spikes\04-tools\` 实现 `dorod.exe`（模拟核心守护进程）与 `doro.exe`（CLI 客户端）：
- `dorod.exe` 启动时同时监听：
  1. `http`：`127.0.0.1:<port>`，校验 `Authorization: Bearer <token>`；
  2. `unix`：Unix Domain Socket 文件 `H:\Temp\dorothy-dev-home\spike-04\doro.sock`（HTTP over UDS）；
  3. `pipe`：Windows 命名管道 `\\.\pipe\doro-spike-04`（通过 `github.com/Microsoft/go-winio@v0.6.4`）。
- 连接信息写入 `$DORO_HOME/ipc.json`（或经 `DORO_ADDR` + `DORO_TOKEN` 环境变量注入）。

| 传输方式 | Go 实现依赖 | 跨平台一致性 | Windows 实测表现 | 主要缺点 / 注意事项 | 结论 |
|---|---|---|---|---|---|
| `http` (`127.0.0.1:<port>`) | 纯标准库 `net/http` | Win/macOS/Linux 完全一致 `[实测]` | 3 家 CLI 均正常连通，延迟 <50ms `[实测]` | 需随机端口 + Bearer token 防本机其他进程误连；严格断网沙箱可能拦截 loopback `[推断]` | **首选** |
| `unix` (`.sock`) | 纯标准库 `net.Listen("unix")` | Win10+/macOS/Linux 均支持 `[实测]` | 3 家 CLI 均正常连通，`remote_addr` 显示 `@` `[实测]` | Windows 存在 ~108 字节 `sun_path` 长度上限，且依赖工作目录文件权限与残留清理 `[推断]` | 备选（无端口冲突） |
| `pipe` (`\\.\pipe\...`) | 需 `go-winio`（非标准库） | 仅 Windows（需按平台拆文件） `[实测]` | 3 家 CLI 均正常连通 `[实测]` | 需在非 Windows 平台写另一套实现，违背一套代码优先原则 `[推断]` | 不推荐 |

### 2.2 Agent 发现与调用实测（不改全局配置）

将 `H:\Temp\dorothy-spikes\04-tools\bin` 注入临时 `PATH`，设置 `DORO_HOME=H:\Temp\dorothy-dev-home\spike-04`，模型路由至 Magpie `remote-magpie/group/deepseek-v4.1-flash`：

| Harness | 调用方式与隔离方式 | 发现 `doro --help` | `http` | `unix` | `pipe` | 观测细节 |
|---|---|---|---|---|---|---|
| **Claude Code 2.1.337** | `"" \| claude -p --model ... --permission-mode bypassPermissions` | 成功 `[实测]` | 成功 (`pid=44668`) `[实测]` | 成功 (`pid=44668`) `[实测]` | 成功 (`pid=44668`) `[实测]` | 通过 Git Bash 发现并调用 `doro memory list`、`doro browser ...` 均 exit 0 `[实测]` |
| **OpenCode 1.19.0** | `"" \| opencode run --pure --auto` + `OPENCODE_CONFIG` | 成功 `[实测]` | 成功 (`pid=44668`) `[实测]` | 成功 (`pid=44668`) `[实测]` | 成功 (`pid=44668`) `[实测]` | `--pure` 跳过外部插件，单次 bash 串联三条 ping exit 0 `[实测]` |
| **Codex 0.177.4** | `"" \| codex -a never exec --ephemeral -s danger-full-access -c model_provider="magpie"` | 成功 `[实测]` | 成功 (`pid=44668`) `[实测]` | 成功 (`pid=44668`) `[实测]` | 成功 (`pid=44668`) `[实测]` | 调用 `pwsh.exe -Command` 并行执行三条 ping 均 exit 0 `[实测]` |

### 2.3 沙箱拦截与 Windows CLI 启动陷阱实测

1. **Codex Windows 沙箱（`-s workspace-write`）实测卡死** `[实测]`
   - 测试了两组 `-s workspace-write`（`sandbox_workspace_write.network_access=false` 与默认的 `true`），均出现相同现象：模型思考完毕并发起工具调用后，进程挂起超过 35–45s 无返回。
   - 检查进程树捕获到 `codex.exe` 启动了子进程 `codex-windows-sandbox-setup.exe`，其传入的 base64 JSON 参数实测包含：
     - `"offline_username": "CodexSandboxOffline"` / `"online_username": "CodexSandboxOnline"`
     - `"allow_local_binding": false`
     - `"mode": "full", "refresh_only": true`
     - 枚举并刷新 `C:\Users\guest` 下数十个目录的 `read_roots` ACL。
   - 相比之下，使用 `-s danger-full-access` 或 `--dangerously-bypass-approvals-and-sandbox` 时，3–5s 内即完成工具执行并返回，且 `http`/`unix`/`pipe` 均无拦截 `[实测]`。
   - `[推断]` 结合捕获到的 `allow_local_binding: false` 配置可知，即便 Codex Windows restricted-token 沙箱初始化成功，在严格隔离模式下也可能对本地端口/环回绑定施加限制；Dorothy 在 D11 已明确不做审批层、全自动运行（Spike 2 亦验证 `codex-acp` 使用 `agent-full-access` 模式），因此 Phase 1 应直接配置无阻塞执行权限。
2. **Claude Code / OpenCode 在 Windows 上未拦截本机 IPC** `[实测]`
   - Claude Code 在 `--permission-mode bypassPermissions` 下直接通过 Git Bash 执行 `doro.exe`，OpenCode 在 `--auto` 下直接通过 shell 执行 `doro.exe`，两者均未触发网络或命名管道沙箱拦截。
3. **非交互调用时的 Stdin 阻塞陷阱（工程注意点）** `[实测]`
   - 在 Windows 上从父进程管道启动 `claude -p`、`codex exec`、`opencode run` 时，若父进程未关闭子进程 `stdin`（例如直接运行而非 `"" | ...`），`claude` 会等待 3s 后打 warning，`codex exec` 会卡在 `Reading additional input from stdin...` 不继续执行。Dorothy 核心后续通过 ACP stdio 通信，若需偶发子进程调用 CLI 必须显式关闭 `stdin`。

---

## 3. Windows 参数转义实测与防坑规范

### 3.1 跨 Shell 实测矩阵

通过 `doro echo` 记录服务端实际收到的原始 UTF-8 字符串、`byte_len`、`rune_count`、`hex` 与 `os.Args`（共记录 22 条实测样本于 `echo-log.jsonl`）：

| 测试用例 | 目标原样文本 | `pwsh.exe` (PS 7) | `powershell.exe` (PS 5.1) | `cmd.exe` | Git Bash (`bash.exe`) | `--stdin` / `--file` |
|---|---|---|---|---|---|---|
| 中文 UTF-8 | `你好 Dorothy，记得明天9点提醒我！` | 保真 (`45B`, 21 runes) `[实测]` | — | 保真 (`45B`) `[实测]` | 保真 (`45B`) `[实测]` | 保真 `[实测]` |
| 内嵌双引号 | `他说："没问题"` | 单引号包裹保真 (`20B`) `[实测]` | **严重损坏**：`\"` 拆成 `["他说：\\", "没问题\\"]`；`''` 内 `"` 被静默删成 `他说：没问题` `[实测]` | `\"` 写法保真 (`20B`) `[实测]` | 单引号包裹保真 (`20B`) `[实测]` | 保真 `[实测]` |
| 内嵌单引号 | `It's Dorothy's 'test'` | 双引号包裹保真 (`21B`) `[实测]` | — | — | `$'...'` 或双引号保真 `[推断]` | 保真 `[实测]` |
| 多行换行 | `line1\nline2` | `` `n `` 保真 (`11B`) `[实测]` | — | 不易单行表达 `[推断]` | `$'line1\nline2'` 保真 `[实测]` | 原样保留 `\n` / `\r\n` `[实测]` |
| JSON 载荷 | `{"key":"值","arr":[1,2],"quote":"a\"b"}` | 单引号包裹保真 (`40B`) `[实测]` | 易被 Legacy 规则剥离内部 `"` `[推断]` | 需全量 `\"` 转义，极易出错 `[实测]` | 单引号包裹保真 (`40B`) `[实测]` | `--json-stdin` 保真 `[实测]` |
| 末尾反斜杠 | `C:\Users\guest\test\` | 单引号包裹保真 (`20B`) `[实测]` | 单引号包裹保真 (`20B`) `[实测]` | **损坏**：`"C:\Users\guest\test\"` 被 `CommandLineToArgvW` 吞为 `C:\Users\guest\test"` `[实测]` | 单引号包裹保真 (`20B`) `[实测]` | 保真 `[实测]` |

### 3.2 Agent 实测与 Shell 路径差异

1. **Agent 实测对比** `[实测]`：
   - 向 Claude Code 下发 `你好"Dorothy"\test\`，因 `doro --help` 中包含 `Prefer --stdin (piped) or --file PATH when text contains quotes, newlines, or JSON`，模型自动选择 `printf ... | doro echo --stdin`，服务端收到字节完全一致（`21B`、`valid_utf8: true`）。
   - 向 OpenCode 下发同一提示，模型直接用行内单引号执行 `doro echo '你好" "Dorothy\\test\'`，出现多余空格与双反斜杠（`23B`、`你好" "Dorothy\\test\`），证明模型在行内手写 Windows 转义极易失误。
2. **Windows `bash.exe` 混淆风险** `[实测]`：
   - 系统 `PATH` 中的 `C:\WINDOWS\system32\bash.exe` 指向 WSL bash，直接执行未装入 WSL 的 Windows `doro` 会报 `command not found`；而 Claude Code 默认调用的是 Git Bash（`C:\Program Files\Git\bin\bash.exe`），Codex 默认调用 `pwsh.exe`（PowerShell 7）。因此 `doro` 绝不能假设 agent 只使用某一种 shell 语法。

### 3.3 推荐的 `doro` CLI 防坑输入规范

1. **双通道文本输入（强制规范）**：凡接收自由文本（对话交接、约定内容、提醒文案、浏览器输入）或 JSON 的子命令，**必须同时支持 `--stdin`（或 `--json-stdin`）和 `--file <path>`**，并在 `doro --help` 顶部显式提示优先使用 `--stdin` / `--file`。
2. **UTF-8 原始字节读取**：CLI 侧直接 `io.ReadAll(os.Stdin)` / `os.ReadFile(path)` 按 UTF-8 传输至核心（避免任何控制台代码页或 ANSI 转码），对非正文的短字段使用 `strings.TrimRight(s, "\r\n")` 去掉 PowerShell/here-string 管道末尾附带的换行。
3. **参数形态规范**：
   - 使用 `--flag value` 具名 flag，避免依赖多词位置参数拼接；
   - 复杂结构优先 `doro <cmd> --json-stdin <<'EOF' ... EOF`（Git Bash / pwsh 均可无转义通过）；
   - 路径类参数允许正斜杠 `H:/Temp/...` 或双引号包裹，Go 侧统一用 `filepath.Clean` 规范化，避免末尾 `\` 碰上闭合 `"`。
4. **输出规范**：默认输出紧凑 JSON（含明确 `path` 字段或单一绝对路径行），避免输出需要二次转义的富文本表格。

---

## 4. 截图文件读取实测（区分 Harness 能力与模型视觉能力）

使用 `doro screenshot --out <path>` 生成一张真实 360×120 PNG（`695 bytes`）：深蓝底（`#1E40AF`）、左上角红块（`#EF4444`）、右上角绿块（`#10B981`）、底部白色 5×7 像素字 `DORO SHOT 04`（其中 `0` 带斜点）。让各家 agent 执行命令拿到返回路径后，调用自身内置文件读取工具检查图片。

### 4.1 实测结果对比

| 维度 | Claude Code (`2.1.337`) | Codex (`0.177.4`) | OpenCode (`1.19.0`) |
|---|---|---|---|
| **Harness 读图工具** | `Read` `[实测]` | `view_image` `[实测]` | `read` `[实测]` |
| **工具返回值格式** | `tool_result` 直接内嵌 `type: "image"`、`image/png` base64 `[实测]` | 内置图片查看器将图片注入模型上下文 `[实测]` | 工具本身成功返回 `attachments: [{type: "file", mime: "image/png", url: "data:image/png;base64,..."}]` `[实测]` |
| **是否默认放行给 `ds-flash`** | **放行** `[实测]` | **放行** `[实测]` | **默认拦截！** 若自定义模型未配 `modalities.input` 含 `"image"`，Harness 注入报错：`ERROR: Cannot read image (this model does not support image input)` `[实测]` |
| **模型视觉识别准确度** | 准确识别深蓝底、左上红块、右上绿块、白色像素字 `DORO SHOT 04`（并指出 `0` 带点/斜线） `[实测]` | 准确识别 `360×120 px`、蓝底、约 `40×40 px` 左上红块、右上绿块及 `DORO SHOT 04` `[实测]` | 补齐 `"modalities": {"input": ["text", "image"], "output": ["text"]}` 后，准确识别深蓝底、红/绿方块及 `DORO SHOT 04` `[实测]` |

### 4.2 核心结论（Harness 能力 vs 模型视觉能力）

1. **模型侧**：`remote-magpie/group/deepseek-v4.1-flash` **确实支持多模态视觉输入**，不仅能识别色块与布局，还能精准 OCR 小尺寸像素文字（并在后文实测中准确读取了浏览器网页截图中的中文表单状态）。
2. **Harness 侧**：主流 ACP agent 均已原生支持通过文件路径读图，但 **OpenCode 的能力开关挂在模型注册表的 `modalities.input` 上**。当 Dorothy 生成项目级 `opencode.json` 接入自定义中转（如 Magpie 或用户自建网关）时，**必须显式写入 `"modalities": {"input": ["text", "image"], "output": ["text"]}`**，否则即使模型支持视觉，OpenCode 也会在本地直接拒传。
3. **对 `doro` 设计的启示**：`doro` **不需要**把图片 base64 直接打印到 stdout（既污染上下文又容易触发行长/缓冲问题）；只需把截图落盘为标准 PNG 并打印清晰文件路径，由 agent 调用各自 `Read` / `view_image` 按需读取即可。对于未来纯文本模型（无视觉能力），可考虑由 `doro browser snapshot` 的无障碍树 YAML 作为主视图，截图作为补充。

---

## 5. Playwright MCP + 独立 Chrome Profile + Go MCP SDK 实测

### 5.1 官方 Go MCP SDK (`github.com/modelcontextprotocol/go-sdk`) 成熟度评估

- **版本与特性** `[实测]`：当前最新版本 `v1.9.1`，已非常成熟（含 `mcp.NewClient`、`mcp.CommandTransport`、`StreamableClientTransport`、`SSEClientTransport`、roots/sampling/elicitation 以及协议 `2025-11-25` / `2026-07-28` 完整支持）。
- **Go 版本门槛** `[实测]`：`go-sdk@v1.9.1` 的 `go.mod` 要求 `go >= 1.25.0`（本机 `go 1.22.5` 触发 `GOTOOLCHAIN=auto` 自动拉取 `go1.26.12` 后编译通过）。Dorothy 主仓库需将 `go.mod` 基线定在 Go 1.25+（与 Spike 2 的 `coder/acp-go-sdk` ≥1.21 兼容）。
- **Windows 子进程启动注意事项** `[实测]`：
  - 不要通过 `exec.Command("npx", ...)` 启动 MCP 服务：Windows 下 `npx` 默认是 `npx.ps1`（无法被 `exec.Command` 直接启动），而 `npx.cmd` 会留下中间 cmd 包装进程导致关闭不干净。推荐通过 `node <path-to-cli.js>` 直接启动（配合 `PLAYWRIGHT_BROWSERS_PATH=H:\Caches\playwright`）。
  - `go-sdk` 的 `CommandTransport.Close()` 会先关 `stdin`，等待 `TerminateDuration`（默认 5s），在 Windows 上尝试 `SIGTERM` 失败后自动回退到 `Process.Kill()`，实测退出干净 `[实测]`（需注意 `@playwright/mcp` 应响应 stdin EOF 自行先退出，避免等满 5s）。

### 5.2 `@playwright/mcp@0.0.87` 实测细节

通过自研 `mcpprobe.exe`（基于 `go-sdk@v1.9.1`）连接 `@playwright/mcp@0.0.87`（返回 `server=Playwright version=1.66.0-alpha-2026-12-10`, `protocol=2025-11-25`），列出全部 **25 个工具**并完成端到端交互：

1. **Schema 变化坑点（与早期文档不同）** `[实测]`：
   - `browser_type` 与 `browser_click` 的元素引用参数名是 **`target`**（必填），不再是 `ref`（误传 `ref` 会报 `Invalid input: expected string, received undefined → at target`）。
   - `browser_take_screenshot` 的 `scale` 为必填枚举（`"css"` | `"device"`）。
2. **截图与 Snapshot 路径行为** `[实测]`：
   - 启动时传入 `--output-dir <dir>`：若 `browser_take_screenshot` **不传 `filename`**，文件保存到 `--output-dir/page-{timestamp}.png`；若传**相对路径 `filename`**，则相对于进程 `cwd` 解析（而不是 `--output-dir`！），若需写入工作区外目录必须加 `--allow-unrestricted-file-access` 并传绝对路径或基于 cwd 的路径。
   - `browser_navigate` / `browser_click` 响应中的 `Snapshot` 默认写为 `--output-dir/page-{timestamp}.yml` 链接；显式调用 `browser_snapshot` 会直接内联返回完整 YAML 无障碍树。
3. **浏览器引擎覆盖** `[实测]`：
   - `--browser chrome`（调用系统 `C:\Program Files\Google\Chrome\Application\chrome.exe`）与不传 `--browser`（调用 `H:\Caches\playwright\chromium-1243`）均全部跑通 `navigate → snapshot → type(中文) → click → screenshot` `[实测]`。

### 5.3 独立持久 Chrome Profile 隔离与持久性实测

- **与宿主日常 Chrome 共存隔离** `[实测]`：
  - 在宿主电脑**已运行 24 个日常 `chrome.exe` 进程**的情况下，使用 `--browser chrome --user-data-dir H:\Temp\dorothy-dev-home\spike-04\chrome-profile` 启动 `@playwright/mcp`，成功额外拉起 8 个带独立 `--user-data-dir` 的 `chrome.exe` 进程，完全未触发个人资料锁定冲突，并在 `chrome-profile` 下生成独立 `Default`、`Local State`、`lockfile` 等数据。
- **跨进程重启持久化实测** `[实测]`：
  - 第 1 轮：通过 `doro browser navigate` 打开 `http://127.0.0.1:18490/testpage`，向输入框写入 `"kept-2026"` 并点击 Save（写入 `localStorage`），随后 `doro shutdown` 彻底关闭 `dorod`、MCP 与 Chrome 进程。
  - 第 2 轮：重新启动全新的 `dorod` 与 `@playwright/mcp` + Chrome（挂载同一 `chrome-profile`），再次访问 `/testpage` 执行 `doro browser snapshot`，页面状态显示 **`Restored: kept-2026`**，证明存储状态跨重启持久化生效 `[实测]`。

### 5.4 `doro browser ...` 桥接实测与直挂 ACP 对比

我们在 `dorod.exe` 中通过 `go-sdk` 持有持久化 `mcp.ClientSession`，向外暴露 `doro browser <navigate|snapshot|type|click|screenshot>`，并用 **Claude Code（`ds-flash`）** 实测端到端操作：
- Claude Code 成功自主执行 `doro --help` → `doro browser navigate` → `snapshot` → `type "agent-ok"` → `click` → `screenshot --out ...\agent-shot.png` → 用 `Read` 读图并准确报告页面标题 `"Dorothy Profile Persistence"`、输入框内容 `agent-ok` 及状态 `"Stored: agent-ok"` `[实测]`。

**两种接法对比（`doro browser` 桥接 vs 直接把 Playwright MCP 挂给 ACP 会话）**：

| 对比维度 | 方案 A：核心托管 Playwright MCP + `doro browser` 暴露（D15） | 方案 B：Playwright MCP 直接挂进 ACP 会话（D36 草案字面理解） |
|---|---|---|
| **上下文 Token 占用** | 极低：只占几行速查或 `doro --help` 按需自查 `[实测]` | 较高：每次对话常驻注入 25 个 Playwright 工具完整 JSON Schema `[推断]` |
| **跨换段（D8/D14）浏览器存活** | **不断连**：换段/回收空闲 ACP 进程时，`dorod` 与 Chrome 保持运行，登录态与打开的标签页无损衔接 `[推断]` | **会断连或锁冲突**：ACP 子进程退出会关掉其 MCP server 与 Chrome，换段后需冷重启浏览器 `[推断]` |
| **多会话扩展与 Phase 2 D22 演进** | 无缝衔接：核心本就持有浏览器进程，Phase 2 可直接对该 Chrome 开 CDP screencast 与用户键鼠转发 `[推断]` | 无法直接接管：核心拿不到 agent 内部 MCP 拉起的浏览器实例与控制权，Phase 2 仍需搬回核心 `[推断]` |
| **截图返回体验** | `doro browser screenshot` 直接返回磁盘路径，配合各家 `Read`/`view_image` 统一读图 `[实测]` | 依赖各家 ACP 适配器对 MCP `ImageContent` 的透传兼容性 `[推断]` |
| **Phase 1 开发成本** | 仅增加约 100 行 Go 胶水代码（基于已验证的 `go-sdk`） `[实测]` | 需为不同 ACP agent 配置各自的 MCP server 传入格式 `[推断]` |

---

## 6. 对决策的影响与 Phase 1 推荐方案（D15 / D22 / D33 / D36）

| 决策 | 结论（维持 / 细化 / 建议调整） | 具体落地方案 |
|---|---|---|
| **D15**（`doro` 命令行通道） | **维持并锁定细节** | 采用 `127.0.0.1:<ephemeral-port>` HTTP + Bearer token（写入 `$DORO_HOME/ipc.json` 并可由环境变量注入）；全量文本/JSON 子命令必须内置 `--stdin` / `--json-stdin` / `--file` 兜底，并在 `doro --help` 注明；输出路径优先、避免图片 base64 进 stdout。 |
| **D33**（独立持久 Chrome Profile） | **维持并验证可行** | 默认 `--user-data-dir <dorothy-home>/chrome-profile`，优先使用本机 Chrome（`--browser chrome`），若本机未装 Chrome 则回退 Playwright 管理的 Chromium；与用户日常 Chrome 并行零冲突。 |
| **D36**（Phase 1 浏览器形态） | **细化（推荐核心托管 + `doro browser`）** | 保持 Phase 1“独立可见 Chrome 窗口、不做内嵌 screencast 侧边栏”的产品范围不变；但在工程接法上**推荐直接由 Dorothy Go 核心通过 `go-sdk@v1.9.1` 托管 `@playwright/mcp`（关闭 `--headless` 弹出可见窗口），经 `doro browser ...` 暴露给 agent**，避免 ACP 换段杀死浏览器，并避免将来向 D22 迁移时返工。 |
| **D22**（全平台 Playwright Chromium + screencast） | **维持** | 本次已确认 `@playwright/mcp` 可同时驱动系统 Chrome 与 Playwright Chromium，核心持有模式也保证后续可直接接入 CDP screencast；此外 Go 工具链建议统一升级至 Go 1.25+ 以匹配官方 `go-sdk`。 |
| **多模态与沙箱适配（D9 / D11 / D34 联动）** | **补充工程规则** | 生成临时 `opencode.json` 时为支持视觉的模型显式写上 `modalities.input: ["text", "image"]`；驱动 Codex 时关闭会卡死的 Windows `workspace-write` 沙箱，遵循 D11 全自动执行策略；启动非交互 CLI 子进程时显式关闭 `stdin`。 |

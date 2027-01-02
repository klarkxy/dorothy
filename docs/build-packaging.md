# Dorothy 构建、打包与单机诊断指南（P4-05 · D152 / D158）

> **D158 验证边界声明**：本文档给出 Windows、macOS、Linux 三平台的源码构建、依赖清单、目录打包结构与单机诊断采集步骤。开发期仅在 **`windows/amd64`** 上完成真实本地二进制编译、空目录 CLI/Headless 联调烟测与自动化离线渲染验收；**macOS 与 Linux 宿主编译/运行、各平台真机桌面安装、真实 ACP 登录、原生 WebView/托盘、浏览器控制与次日实机日用统一标记为「待实测」**，未实测平台不宣称已完成桌面验收。

---

## 1. 二进制组成与运行时依赖

Dorothy 单机交付由同目录部署的两个 Go 可执行文件组成（模块要求 `go 1.27.3`，见 [`go.mod`](../go.mod)）：

| 二进制 | 源码入口 | 职责 | 关键依赖 |
|---|---|---|---|
| `dorothy-desktop`（Windows: `dorothy-desktop.exe`） | [`cmd/dorothy-desktop/main.go`](../cmd/dorothy-desktop/main.go) | 桌面外壳（原生主对话、窗口、托盘、侧边 WebView 宿主）、`--headless` 协议模式与 `--render-tabs` 离线渲染；启动时优先探测并附着已运行的本地 Core（attach-first） | `github.com/egoist/mygo`、`github.com/ebitengine/purego`、`go.etcd.io/bbolt` |
| `dorothy`（Windows: `dorothy.exe`） | [`cmd/dorothy/main.go`](../cmd/dorothy/main.go) | 同机 CLI 与独立 Core 守护（`dorothy serve`），通过 localhost HTTP IPC 与 Core 通信 | 标准库、`go.etcd.io/bbolt` |

### 1.1 运行时外部依赖分级

| 依赖项 | 必要性 | 缺失时的行为 |
|---|---|---|
| **Go 工具链 `>= 1.27.3`** | 仅源码构建需要 | 发布包运行期不需要 |
| **原生 WebView 运行时**（Windows WebView2 / macOS WKWebView / Linux WebKitGTK） | 桌面侧边 App（设置、记忆、日程、看板、外部页）需要 | 缺失时降级至最小恢复入口，Core、原生主对话与 CLI 均保持可用（V2-44） |
| **`git` CLI** | 多任务并发写隔离（Git worktree，D147） | 非 Git 目录或无 `git` 时退回串行目标租约或隔离目录副本 |
| **ACP 底座 CLI**（如 `claude`、`codex`、`opencode`、`gemini` 等） | 仅 AI 推理时需要 | 无任何模型/底座时，Core、离线提醒、设置修复、历史查询与看板只读仍全部可用（V2-33、V4-05） |
| **Playwright MCP / 独立浏览器** | 仅浏览器协作 App（P4-04）需要 | 不可用时显式报错或退回只读状态与独立浏览器窗口，不伪造成功、不阻塞主流程（D152） |

---

## 2. 分平台构建、依赖与打包说明

> **重要**：所有构建产物均应输出至仓库外的独立目录（例如临时目录或 `dist/`，严禁提交 `.exe` / 二进制文件到 Git 仓库）。将 `dorothy-desktop` 与 `dorothy` 放置于同一目录后，`dorothy-desktop` 会通过 `defaultDorothyBinDir()` 自动将同目录加入受管 ACP 子进程 `PATH`。

### 2.1 Windows（`windows/amd64`）

- **开发期验证状态**：
  - 源码编译、全量 `go test`、空目录 `dorothy.exe serve` + `dorothy-desktop.exe --headless` 同 Core 联调与离线 PNG 渲染：**自动化通过（本机实跑）**
  - 原生桌面窗口、WebView2 挂载、系统托盘收起/唤回、高分屏 DPI 缩放、真实 ACP 登录与安装包：**待实测**
- **系统运行依赖**：
  - Windows 10/11（64 位）
  - Microsoft Edge WebView2 Runtime（Windows 11 默认预装；Windows 10 若缺失可从 Microsoft 官方 Evergreen 安装包安装，缺失时触发 V2-44 降级恢复页）
  - 无需 MinGW/CGo：`mygo` 通过 `purego` 动态调用 Win32 与 WebView2 COM/DLL 接口
- **构建命令（PowerShell）**：

```powershell
$outDir = Join-Path ([System.IO.Path]::GetTempPath()) "dorothy-dist-windows-amd64"
New-Item -ItemType Directory -Force -Path $outDir | Out-Null

# 开发/诊断构建（保留控制台标准输出，便于排查启动日志）
go build -trimpath -o (Join-Path $outDir "dorothy-desktop.exe") ./cmd/dorothy-desktop
go build -trimpath -o (Join-Path $outDir "dorothy.exe") ./cmd/dorothy

# 桌面发行构建（隐藏 Windows 控制台黑窗）
# go build -trimpath -ldflags "-s -w -H=windowsgui" -o (Join-Path $outDir "dorothy-desktop.exe") ./cmd/dorothy-desktop
# go build -trimpath -ldflags "-s -w" -o (Join-Path $outDir "dorothy.exe") ./cmd/dorothy
```

- **绿色打包目录布局（便携 ZIP / 安装目录）**：

```text
Dorothy-windows-amd64/
├── dorothy-desktop.exe  # 桌面主程序（启动时优先连接已运行 Core）
└── dorothy.exe          # 同机 CLI 与独立 Core 入口（同目录自动被 dorothy-desktop 发现）
```

### 2.2 macOS（`darwin/arm64` / `darwin/amd64`）

- **开发期验证状态**：**待实测**（当前开发机为 `windows/amd64`，尚未在 macOS 宿主执行本机编译、签名与 WKWebView/菜单栏实测；请勿宣称已完成 macOS 桌面验收）。
- **系统运行依赖**：
  - macOS 13+（Apple Silicon `arm64` 或 Intel `amd64`）
  - 系统内置 Cocoa / AppKit / WKWebView 框架（无需额外安装 WebView 运行时）
  - 建议安装 Xcode Command Line Tools（用于 `codesign`、`git` 及可选本地调试）
- **构建与 `.app` 目录布局（需在 macOS 宿主实跑验证）**：

```bash
OUT_DIR="$(mktemp -d)/Dorothy.app"
mkdir -p "$OUT_DIR/Contents/MacOS" "$OUT_DIR/Contents/Resources"

go build -trimpath -ldflags "-s -w" -o "$OUT_DIR/Contents/MacOS/dorothy-desktop" ./cmd/dorothy-desktop
go build -trimpath -ldflags "-s -w" -o "$OUT_DIR/Contents/MacOS/dorothy" ./cmd/dorothy
```

- 发行打包需补充 `Contents/Info.plist`（声明 `CFBundleExecutable=dorothy-desktop`、`CFBundleIdentifier`、`NSHighResolutionCapable=true`）、可执行权限 `chmod +x`、以及面向分发的 `codesign` / 公证（Notarization）；可将 `Contents/MacOS/dorothy` 软链至 `/usr/local/bin/dorothy` 或 `/opt/homebrew/bin/dorothy` 供终端调用。

### 2.3 Linux（`linux/amd64`）

- **开发期验证状态**：**待实测**（当前开发机为 `windows/amd64`，尚未在 Linux 宿主执行本机编译与 GTK3/WebKitGTK/托盘实测；请勿宣称已完成 Linux 桌面验收）。
- **系统运行依赖**：
  - **纯 CLI / 无头 Core（`dorothy serve` + `dorothy-desktop --headless`）**：无桌面图形库依赖，可在无 X11/Wayland 的终端或容器中运行。
  - **桌面图形界面（`dorothy-desktop`）**：需桌面会话（X11 或 Wayland）及系统 GTK3 / WebKitGTK 运行时库，例如：
    - Debian / Ubuntu：`libgtk-3-0`、`libwebkit2gtk-4.1-0`（或发行版对应的 `libwebkit2gtk-4.0-37`）、系统托盘指示器（如 AppIndicator / StatusNotifierItem 支持）
    - Fedora：`gtk3`、`webkit2gtk4.1`
    - Arch Linux：`gtk3`、`webkit2gtk-4.1`
  - 缺少 WebKitGTK 时侧边 App 应退回最小恢复入口，Core 与 CLI 继续可用（实机需补验）。
- **构建命令（需在 Linux 宿主实跑验证）**：

```bash
OUT_DIR="$(mktemp -d)/dorothy-linux-amd64"
mkdir -p "$OUT_DIR"

go build -trimpath -ldflags "-s -w" -o "$OUT_DIR/dorothy-desktop" ./cmd/dorothy-desktop
go build -trimpath -ldflags "-s -w" -o "$OUT_DIR/dorothy" ./cmd/dorothy
```

---

## 3. 首启路径与单 Core / 多客户端退出边界

### 3.1 空目录首启与 CLI / 桌面共享同一 Core

1. **CLI 独立启动单 Core（免模型、免 GUI）**：
   ```powershell
   dorothy --data-dir "<empty-dir>" serve
   ```
   终端会输出本次进程独享的 `DOROTHY_OWNER_TOKEN=<port>.<64-hex>`（绝不写入 `ipc.json`）。同目录下同时只能有一个 Core 持有 `dorothy.db` 写锁；重复启动会直接报错并保持原 `ipc.json` 不变。
2. **多终端 CLI 与桌面附着到同一 Core**：
   - 另一终端执行 `dorothy --data-dir "<empty-dir>" status`、`dorothy --data-dir "<empty-dir>" reminder add ...`、`dorothy --data-dir "<empty-dir>" history recent`。
   - 同一台机器启动 `dorothy-desktop --data-dir "<empty-dir>"`（或 `--headless`）：`connectOrStartCore` 会先探测 `<empty-dir>/ipc.json`，通过 `RemoteBridge` 附着到**同一个 `InstanceID` 的 Core**，不另起第二个 Core。
3. **无已运行 Core 时直接启动桌面**：
   - `dorothy-desktop --data-dir "<empty-dir>"` 探测不到健康 Core 时，自动通过 `core.StartLocal` 在本进程初始化空目录并拉起单 Core。

### 3.2 退出语义矩阵（D152 / V4-05）

| 用户动作 | 对 Core 的影响 | 对后台任务、提醒与草稿的影响 |
|---|---|---|
| **关闭桌面窗口（托盘激活时）** | Core 继续运行（窗口仅隐藏至托盘） | 任务、定时提醒、侧边状态与未发送草稿全部保留 |
| **关闭 / 退出已附着的桌面客户端或 CLI** | **不停止独立运行的 Core**（`detach` 仅注销该客户端，返回 `core_running: true`） | 活跃任务、等待票据与未确认提醒零丢失；稍后重开桌面或 CLI 自动续接同一 `InstanceID` |
| **关闭侧边浏览器 App（P4-04）** | 不停止 Core，不关闭受管 Playwright 浏览器，**绝不触碰主人个人浏览器** | 仅解绑侧边视图并停止本地预览采集 |
| **显式执行 `dorothy stop`（需 `DOROTHY_OWNER_TOKEN`）** | 干净关闭 Core 并删除 `ipc.json` | 已附着桌面立即进入 `core_offline` 并保留本地未发草稿；Core 同目录重启后自动重连新 `InstanceID` 且零重复提醒/零任务复活 |

---

## 4. 诊断采集与脱敏规范

出现单机异常时，请按以下顺序采集**只读脱敏诊断信息**（全过程无需连接模型）：

```powershell
# 1. 基础环境与版本
go version
dorothy-desktop --help
dorothy --data-dir "<data-dir>" status
dorothy --data-dir "<data-dir>" clients

# 2. 状态与拓扑（只读）
dorothy --data-dir "<data-dir>" config list
dorothy --data-dir "<data-dir>" segment tree
dorothy --data-dir "<data-dir>" task list
dorothy --data-dir "<data-dir>" reminder list --all
dorothy --data-dir "<data-dir>" reminder triggers --pending-view
dorothy --data-dir "<data-dir>" events --limit 50
```

### 4.1 离线视图渲染排查（非严格只读，需针对已运行 Core 或独立副本）

如需在不拉起原生窗口的情况下验证桌面排版、字体与主题渲染，可执行：

```powershell
dorothy-desktop --data-dir "<running-core-or-isolated-copy>" --render-tabs "<temp-render-dir>"
```

> **注意**：`--render-tabs` 遵循与桌面相同的 attach-first 启动路径（`connectOrStartCore`）。当目标目录上已有健康 Core 运行时，它仅附着并读取快照；**若目标目录上没有正在运行的 Core，它会尝试通过 `StartLocal` 启动本地 Core 并自动初始化缺失的 `config.json` / `dorothy.db`**。因此排查已停止目录时，请先复制到独立临时目录再执行 `--render-tabs`，勿将其视为严格只读命令。

### 4.2 数据目录关键文件说明（`<data-dir>`）

| 路径 | 用途 | 能否直接分享给外部排查 |
|---|---|---|
| `config.json` | 持久化配置与底座策略 | **需脱敏**：核对并移除 `extra_env`、自定义命令密钥与本机用户名路径 |
| `dorothy.db` | `bbolt` 状态库（任务、提醒账本、段拓扑、等待票据、反射规则） | **禁止直接提交**：含历史与任务摘要 |
| `ipc.json` | 本地 HTTP IPC 发现文件（仅 Core 运行期间存在） | **禁止分享**：含本机 IPC Bearer Token |
| `history/segments/YYYY-MM/<seg>.md` | 按段封存只读 Markdown 历史（D162，可用于重建索引） | **禁止直接提交**：含主人原始对话 |
| `mygo-userdata/` | WebView 运行时缓存与用户目录（与浏览器隔离） | 仅排查 WebView 故障时查看日志 |
| `chrome-profile/` | Dorothy 受管 Playwright 独立浏览器资料目录 | **禁止分享**：含受管会话 Cookie |
| `worktrees/` | Dorothy 受管 Git worktree 并发工作副本 | 排查冲突时仅附脱敏 `git status` / `git diff --stat` |

### 4.3 强制脱敏红线

- **严禁**在 Issue、日志、截图或聊天中粘贴 `DOROTHY_OWNER_TOKEN`、`ipc.json` 中的 `token`、任何第三方 API Key / 登录 Cookie 或主人真实隐私记忆原文。
- 提交路径证据时，将本机绝对路径统一替换为 `<data-dir>`、`<repo>` 或 `<temp>`。

---

## 5. 已知限制与不承诺边界（D134 / D152 / D157 / D158）

1. **仅限单机交付（D157）**：支持单机单 Core + 多本地 CLI + 桌面客户端，不提供设备注册/配对、远端 Worker、跨机同步或分布式恢复。
2. **同操作系统账号边界（D134 / V2-70）**：受限 `dorothy` 子进程拒绝回退读取 `ipc.json` 且剥离 `DOROTHY_OWNER_TOKEN`，但 Dorothy **不是操作系统级进程沙箱**——同一 OS 用户账号下非受管进程技术上仍可访问该用户目录文件。
3. **浏览器与原生编辑器边界（D152）**：浏览器协作交互画质/控制失败时可明确降级为只读状态与独立浏览器窗口；不内置完整垂直 IDE/文档/视频编辑器。
4. **平台实机验证状态（D158）**：当前仅完成 `windows/amd64` 开发期构建、模拟联调与自动化验证；Windows 原生真机日用、macOS 全量、Linux 全量均处于 **待实测** 状态。

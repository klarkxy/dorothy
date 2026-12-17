# Spike 1：mygo 原生界面、内嵌 WebView、托盘常驻与跨平台评估

**测试日期**：2026-12-17  
**测试环境**：Windows 11 (`windows/amd64`)，系统预装 Go `1.22.5`（`GOTOOLCHAIN=auto`），测试模块 `github.com/egoist/mygo@v0.10.0`（同步对照了 `v0.11.1` 与 `v1.0.0-beta.13` 源码与文档）。  
**原型目录**：`H:\Temp\dorothy-spikes\01-mygo\`（临时数据目录 `H:\Temp\dorothy-dev-home\spike-01\`，未进入仓库）。

> [!NOTE]
> 本报告中所有通过本机 Windows 编译、运行、测试、交叉编译直接验证的事实标注为 `[实测]`；基于 `mygo` 源码、构建约束、官方架构文档与跨平台依赖分析得出的未在本机 macOS/Linux 实体机跑通的结论标注为 `[推断]`。

---

## 1. 结论摘要

- **核心结论**：`[实测]` `github.com/egoist/mygo@v0.10.0` 在 Windows 上能够稳定编译并运行**纯 Go、无 cgo** 的桌面应用：原生 GPU 自绘界面（Direct3D 11 + DirectWrite）、同窗口内嵌 WebView2（`ui.WebView` + DirectComposition 合成，原生浮层可覆盖于网页之上）、系统托盘常驻（`OnClose` 拦截关闭并隐藏到托盘，进程不退出）、中文渲染与 IME 组合输入均跑通，Release 单文件体积约 **11.9 MiB**。
- **跨平台构建**：`[实测]` 在 Windows 本机直接以 `CGO_ENABLED=0` 零依赖交叉编译 `darwin/arm64`（10.6 MiB）、`darwin/amd64`（11.5 MiB）、`linux/amd64`（11.0 MiB）、`linux/arm64`（10.1 MiB）全部一次成功。
- **跨平台运行面评估**：
  - `[推断]` **macOS**：完整度高，全部通过 `purego` 调 AppKit + Metal（`CAMetalLayer`）+ CoreText + `WKWebView` + `NSStatusBar` + `NSTextInputClient`，无外部运行时依赖（macOS 12+ 自带）。唯一注意点是 `internal/darwin/window.go` 使用了少量 WKWebView 私有 selector（`_webProcessIdentifier`、`_isPlayingAudio` 等），适合开源 DMG 直发，若上架 Mac App Store 需留意审核风险。
  - `[推断]` **Linux**：基于 `purego` 动态 `dlopen` GTK 3 + WebKitGTK 4.1（兼容 4.0）+ Pango + OpenGL / Cairo 软件回退 + `libayatana-appindicator3` 托盘，支持 X11 与 Wayland。但存在显著系统依赖差异：最小桌面环境若未装 `libayatana-appindicator3` 则 `mygo.NewTray` 会返回 `ErrUnsupported`；若未装 WebKitGTK 则 `NewWebView` 不可用（但纯原生界面仍可仅依赖 GTK 3 启动）。
- **版本演进重大发现**：`[实测]` 截至 2026-12-13，`mygo` 上游已发布 `v0.11.1`（2026-12-02，仍为 immediate-mode `ui`）和 `v1.0.0-beta.13`（2026-12-13）。**`v1.0.0-beta.x` 彻底将 `ui` 包从 immediate-mode（`func(c *ui.Context)`）重写为 retained signal-based 架构（`ui.NewSignal` + `style` 包）**。此外，`mygo@v0.10.0` 在 `go.mod` 中声明 `go 1.27.3`，依赖 `GOTOOLCHAIN=auto` 或本机升级至 Go 1.27.3+。
- **决策建议**：**维持 D21、D23、D32**（继续采用 `Go + mygo` 构建桌面端；Phase 1 界面层写薄、保持可序列化消息边界）。建议在 Phase 1 选定 **`v0.10.0` 或 `v0.11.1`（immediate-mode 稳定支线）** 而非 `v1.0.0-beta.x`，待 `1.0` 正式稳定后再按需用 `mygo migrate-ui` 迁移。

---

## 2. Windows 实测结果（原生 UI / 内嵌 WebView / 托盘常驻 / 中文与输入能力）

我们在 `H:\Temp\dorothy-spikes\01-mygo\` 编写了包含左侧原生对话流（`ui.List` + `ui/markdown.View` + `ui.TextInput` + `ui.Popover`）与右侧同窗口内嵌 WebView2（`win.NewWebView` + `ui.WebView`）及系统托盘（`mygo.NewTray`）的完整原型（`main.go`、`main_test.go`），执行了自动化冒烟运行（`spike01.exe --smoke`）和单元测试（`go test -v .`）。

### 2.1 Go 工具链与编译产物

| 测试项 | 结果与数据 | 标注 |
|---|---|---|
| `go get github.com/egoist/mygo@v0.10.0` | 本地 Go `1.22.5` 检测到 `mygo` 要求 `go >= 1.27.3`，通过 `GOTOOLCHAIN=auto` 自动拉取并切换到 `go1.27.5`（首次耗时 5m29s，缓存后秒级编译） | `[实测]` |
| 默认构建 `go build -o spike01.exe .` | 零 cgo 编译通过，产物体积 `18,589,696` bytes（约 17.7 MiB） | `[实测]` |
| Release 构建 `-trimpath -tags mygo_noinspector -ldflags "-s -w -H=windowsgui"` | 编译通过，单文件体积 `12,497,920` bytes（约 **11.9 MiB**） | `[实测]` |
| `App.SetPath(mygo.PathUserData, ...)` | 成功将应用用户数据与 WebView2 数据目录重定向至 `H:\Temp\dorothy-dev-home\spike-01\`，未污染用户真实 Home 目录 | `[实测]` |

### 2.2 原生 UI 窗口与内嵌 WebView2

在 `spike01.exe --smoke` 实际启动窗口（HWND `0x40fba`，`1120×720`）下的实测日志如下：

```text
Go=go1.27.3 OS=windows/amd64 WebViewAvailable=true
tray created: bounds={X:2065 Y:0 Width:32 Height:48} dark=true
window ready: id=1 handle=0x40fba visible=true
smoke: saved ui.Render PNG (1120x720) to H:\Temp\dorothy-dev-home\spike-01\native-ui-render.png
event: WebView OnDidFinishLoad
smoke: WebView2 loaded
smoke: WebView2 Eval(document.title) => Dorothy Embedded WebView2 (err=<nil>)
smoke: WebView2 status DOM after Update => 来自原生界面的消息: 自动化测试中文输入：Hello 世界 (err=<nil>)
smoke: saved WebView2 CapturePage (20020 bytes) to H:\Temp\dorothy-dev-home\spike-01\webview2-capture.png
```

- `[实测]` **同窗口混合渲染**：`WindowOptions{Content: ui.View(...)}` 创建 Direct3D 11 原生界面后，在同一窗口通过 `win.NewWebView(...)` 创建 WebView2 实例，并在布局中用 `ui.WebView(c, st.web).Grow(1)` 将其嵌入右侧 420px 侧边栏。从 `internal/windows/webview_embed.go` 可见其底层使用 `IDCompositionDevice`（DirectComposition）将 WebView2 视觉树置于原生渲染层之下、在原生帧挖洞合成，使得原生 `ui.Popover`、菜单、对话框等覆盖层可以直接画在 WebView2 之上。
- `[实测]` **双向通信与截图验证**：`OnDidFinishLoad` 正常触发，`Page().Eval(...)` 可读写 DOM 并正确处理中文字符串；`WebView.CapturePage()` 导出 `20,020` bytes PNG（已检查 `H:\Temp\dorothy-dev-home\spike-01\webview2-capture.png`，深色卡片、中文标题、更新后的状态文本与按钮均渲染完整）。
- `[实测]` **原生快照渲染**：`ui.Render(st.view, 1120, 720, 1)` 无头渲染导出 `native-ui-render.png`（1120×720），对话气泡、Markdown 编号列表、`inline code`、中文文本与输入框聚焦框清晰锐利。
- `[实测]` **运行时缺失保护**：当机器无 WebView2 Runtime 时，可用 `mygo.WebViewAvailable()` 提前检测降级为纯原生窗口；编译标签 `-tags mygo_nowebview` 也可完全剔除 WebView2 路径。

### 2.3 系统托盘常驻与关闭隐藏

- `[实测]` **托盘创建与主题感知**：`mygo.NewTray` 成功在通知区域创建图标，返回真实坐标 `bounds={X:2065 Y:0 Width:32 Height:48}` 与任务栏深色状态 `dark=true`。
- `[实测]` **关闭拦截与隐藏常驻**：在配置 `app.OnWindowAllClosed(func() {})` 与 `win.OnClose`（非退出时 `e.PreventDefault(); win.Hide()`）后，调用 `win.Close()` 实测输出：
  - `event: OnClose prevented -> win.Hide() (IsVisible=false)`
  - `smoke: after win.Close() -> win.IsVisible()=false win.IsDestroyed()=false`
  - `smoke: after win.Show() -> win.IsVisible()=true win.IsDestroyed()=false bounds={X:720 Y:204 Width:1120 Height:720}`
  - 随后通过 `app.Quit()` 触发 `OnBeforeQuit` 并正常退出（`clean exit`）。

### 2.4 中文渲染、列表滚动与 IME 输入能力

- `[实测]` **中英文混排字体一致性**：检查 `internal/text/han_windows_test.go`（`TestDWriteUserHanLanguage`）及实测截图 `native-ui-render.png`，`mygo` 对 Windows DirectWrite 做了专门的汉字语言首选项统一（解决英文系统环境下中英混排汉字被回退到日文字体导致字重不一致的问题），实测中文段落、行内代码与英文混排字形一致。
- `[实测]` **IME 组合输入与虚拟化列表测试**：在 `main_test.go` 中使用 `ui.NewTester` 运行 `TestChineseIMEAndChatList`（0.06s PASS）：
  - `TextInputActive()` 返回 `active=true, noInputMethod=false`，`TextCaret()` 返回有效光标矩形（用于 Windows `ImmSetCompositionWindow` / `ImmSetCandidateWindow` 候选框定位）。
  - `tt.Compose("nihao", 5)` 验证了未提交的 IME preedit 会绘制到输入框像素中且不污染绑定的 `*string` 状态（同时需要注意：`ui.Tester.Texts()` 只返回已提交或静态文本节点，不包含未提交 preedit）。
  - 提交 `"你好 Dorothy，帮我查一下明天的日程。"` 并 `Key(0, ui.KeyEnter)` 触发提交清空输入、追加消息。
  - 插入 40 条中英文混排消息验证 `ui.List`（`FollowEnd = true`）与 `tt.Wheel(...)` 滚动、以及 `ui.Popover` 点击弹出，全部通过。
- `[推断]` **对话输入框推荐组件**：查阅 `docs/ui/text-input.md` 与 `ui/textarea.go`，`ui.TextArea` 支持 `.Lines(1, 8)` 自动增高与 `.OnTextKey(...)` 拦截 `Enter` 发送 / `Shift+Enter` 换行，且文档明确说明输入法组字期间的 `Enter`/`Escape` 由 IME 优先消费，不会误触发发送，适合作为 Dorothy 主对话输入框。

---

## 3. 跨平台支持评估（macOS / Linux，附源码/文档证据）

本节基于 Windows 本机交叉编译实测，以及对 `mygo@v0.10.0`（并对照 `v1.0.0-beta.13`）各后端源码与文档的核查。

### 3.1 跨平台零 cgo 编译实测

`[实测]` 在 Windows 本机使用 `CGO_ENABLED=0 go build -trimpath -tags mygo_noinspector -ldflags "-s -w"` 对 `spike01` 执行全桌面目标交叉编译：

| 目标平台 | 编译结果 | 产物体积 | 标注 |
|---|---|---|---|
| `darwin/arm64` | `exit=0` | `11,143,570` bytes (10.6 MiB) | `[实测]` |
| `darwin/amd64` | `exit=0` | `12,077,328` bytes (11.5 MiB) | `[实测]` |
| `linux/amd64` | `exit=0` | `11,526,407` bytes (11.0 MiB) | `[实测]` |
| `linux/arm64` | `exit=0` | `10,617,095` bytes (10.1 MiB) | `[实测]` |

`[实测]` 通过 `rg 'import "C"'` 检查 `mygo@v0.10.0` 全仓库，桌面端完全无 `import "C"`（仅 `internal/mobile/` 为 iOS/Android 使用 cgo）；`backend_darwin.go`、`backend_linux.go`、`backend_windows.go` 全部使用 `purego` 或 Windows `syscall`。

### 3.2 macOS (`darwin && !ios`) 源码评估

| 能力维度 | 源码/文档实现 | 评估与注意事项 | 标注 |
|---|---|---|---|
| 原生渲染 | `internal/darwin/surface.go` + `internal/gpu/metal`：通过 `purego` 调用 AppKit、`CAMetalLayer`（Metal 硬件加速） | macOS 12+ 系统自带框架，零额外运行时依赖 | `[推断]` |
| 内嵌 WebView | `internal/darwin/webview.go`：`MyGoWebView`（继承 `WKWebView`）置于 `MyGoClipView` 下，放在 `MyGoSurfaceView` 下方并通过 surface 透明洞合成 | 支持与原生层叠（Popover/菜单覆盖页内）、缩放与圆角裁剪；`window.go` 使用了少数 `WKWebView` 私有 selector（`_webProcessIdentifier`、`_isPlayingAudio` 等），不影响直发 DMG，但可能影响 Mac App Store 上架 | `[推断]` |
| 系统托盘 | `internal/darwin/menu.go:1474`：`NSStatusBar.systemStatusBar`，支持 `OnClick`、`OnRightClick`、`PopUpMenu`、`Bounds`、模板图标及暗色自适应 | 与 Windows 行为基本一致；后台驻留可配合 `App.SetActivationPolicy(ActivationPolicyAccessory)` 隐藏 Dock 图标 | `[推断]` |
| 中文与 IME | `internal/text/coretext_darwin.go`（CoreText 排版）+ `internal/darwin/surface_input.go`（完整实现 `NSTextInputClient` 协议与 UTF-16/rune 转换、`setMarkedText`） | 完整支持系统中文输入法组字与候选窗定位 | `[推断]` |

### 3.3 Linux (`linux && !android && (amd64 || arm64)`) 源码评估

| 能力维度 | 源码/文档实现 | 评估与注意事项 | 标注 |
|---|---|---|---|
| 原生渲染 | `internal/linux/surface.go` + `glprobe.go`：基于 GTK 3（`libgtk-3.so.0`），探测真 GPU 时用 `GtkGLArea` + OpenGL（`libepoxy.so.0`）；在无 GPU 或软件 GL（`llvmpipe`/`softpipe` 等，如 VM/WSL）时自动回退至 `GtkDrawingArea` + Cairo 内存增量绘制 | 需要桌面环境装有 GTK 3；内存回退机制避免了虚拟机/WSL 下软件 GL 全帧重绘卡顿 | `[推断]` |
| 内嵌 WebView | `internal/linux/ffi.go:902` + `internal/linux/webview.go`：动态加载 `libwebkit2gtk-4.1.so.0`（回退 `4.0`）、`libjavascriptcoregtk`、`libsoup`，利用 `GtkOverlay` + `GtkLayout` + Cairo region 裁剪与输入穿透 | **运行时依赖较强**：用户机器需安装 `libwebkit2gtk-4.1-0`（Debian/Ubuntu）或对应发行版包；且 GTK 3 无法任意仿射缩放 widget，缩放通过 WebKit zoom 近似模拟、圆角裁剪按整像素无抗锯齿（`docs/ui/web-view.md:132-137`）。此外 `mygo` 默认关闭 WebKitGTK DMA-BUF 渲染以规避驱动兼容问题（`docs/README.md:217`） | `[推断]` |
| 系统托盘 | `internal/linux/menu.go:571-847` + `trayhost.go`：通过 `libayatana-appindicator3.so.1`（或 `libappindicator3.so.1`）走 `StatusNotifierWatcher` D-Bus 协议，内置 Watcher 重启容错（`trayhost.go`） | **重要行为差异**：1）未安装 `libayatana-appindicator3` 时 `NewTray` 返回 `ErrUnsupported`，必须优雅降级（如直接显示窗口，参考 Margo 写法）；2）AppIndicator 必须绑定 `SetMenu` 才显示，`PopUpMenu()` 和 `Bounds()` 为空实现；3）GNOME AppIndicator 扩展单击开菜单、双击才触发 `OnClick`（`docs/menus.md:521-526`） | `[推断]` |
| 中文与 IME | `internal/text/pango_linux.go`（Pango 排版）+ `internal/linux/surface_input.go`（`GtkIMContext`、`gtk_im_context_set_cursor_location`、`preedit-changed`/`commit`） | 依赖系统 Pango/字体配置与 GTK IM 模块（Fcitx5/IBus） | `[推断]` |

---

## 4. 风险与备选方案对比

### 4.1 `mygo` 方案的主要风险

1. **单人维护与 0.x → 1.0 大改风险** `[实测]`：仓库主要由一位作者维护，且 2026-12 发布的 `v1.0.0-beta.13` 对 `ui` 层做了全量 API 重写（immediate-mode → retained signal-based），虽然官方提供 `go tool mygo migrate-ui`，但升级成本不可忽视。
2. **Go 工具链版本要求高** `[实测]`：`mygo@v0.10.0` 及以上均要求 `go >= 1.27.3`（需开发机开启 `GOTOOLCHAIN=auto` 或安装对应 Go 版本）。
3. **Linux 运行时环境碎片化** `[推断]`：`libayatana-appindicator3`（托盘）和 `libwebkit2gtk-4.1`（内嵌网页）在不同发行版/桌面环境（尤其 GNOME 默认无托盘扩展、部分精简环境缺 WebKitGTK）需要打包声明依赖并做好运行时 `WebViewAvailable()` / `NewTray` 降级。
4. **原生 UI 与系统 WebView 的职责边界**：`ui` 自绘聊天界面（`ui.List` + `ui/markdown` + `ui.TextArea`）在 Phase 1 可以完全脱离 WebView2/WebKitGTK 独立运行；`ui.WebView` 仅在 Phase 2+ 引入 App 面板时需要，而 D22 的浏览器画面已决定走 Playwright Chromium screencast（原生组件或 Canvas/Image 直接画即可，甚至不需要嵌入 WebView）。

### 4.2 备选方案客观对比

| 方案 | 界面形态 | 跨平台与 cgo | 中文/IME/桌面托盘成熟度 | 单文件体积与内存 | 相对于 `mygo` 的优劣评估 |
|---|---|---|---|---|---|
| **mygo (v0.10.0 / v0.11.1)** | GPU 原生自绘 + 可选同窗内嵌系统 WebView | Win / macOS / Linux，**纯 Go 零 cgo**，支持任意平台交叉编译 | 中文/IME/DirectWrite 汉字优化均已内置；Win/macOS 托盘完整，Linux 托盘需 `libayatana-appindicator3` | Release **~11.9 MiB**，原生窗口毫秒级启动 | **最契合 D21**：Margo 已有生产验证；缺点是作者单人维护、API 在 1.0 发生重构、需要 Go 1.27.3+ |
| **Wails v2 / v3** | 纯 Web UI（HTML/JS/CSS 跑在系统 WebView 中） | Win / macOS / Linux（Linux/macOS 常见需 cgo 或系统头文件） | 文本/IME 由 WebView 自带；托盘（v3 支持）成熟度不错 | ~10-20 MiB + WebView 进程常驻内存（通常 80-200 MB） | 生态最大、前端开发快，但**违反 D21“不做 Web UI”**，且主对话页面全走 WebView 内存占用高、交叉编译不如纯 Go 丝滑 |
| **Gio (`gioui.org`)** | 纯 Go GPU 原生自绘 | Win / macOS / Linux（Linux 常依赖 X11/Wayland/Vulkan 头文件或 cgo） | 基础中文渲染和 IME 支持有，但生态中**无内置托盘、无内嵌 WebView 合成、无现成 Markdown/TextArea 聊天级组件** | ~10-15 MiB | 社区久但原生控件极简（需自己造几乎所有控件与托盘方案），且无同窗 WebView 能力 |
| **Fyne** | 纯 Go / OpenGL 自绘控件 | Win / macOS / Linux（桌面构建**强制 cgo**） | 基础中文需自配字体或回退，IME 在跨平台复杂文本场景常踩坑 | ~25-40 MiB | 强制 cgo 导致交叉编译困难，控件视觉偏统一化、长对话 Markdown 流式渲染不如 `mygo/ui/markdown` |
| **Tauri v2** | Rust 后端 + 系统 WebView（纯 Web UI） | Win / macOS / Linux | WebView 原生中文/IME，托盘插件完整 | ~5-15 MiB | 跨语言栈（Rust + TS + Go 核心 IPC），引入双语言工程复杂度，且同样是 Web UI |

---

## 5. 对决策的影响（D21 / D23 / D32）

基于以上实测与源码评估，对既有决策逐条给出结论：

1. **D21（技术栈：Go + mygo 原生 GUI）—— 维持，但建议细化版本锁定与薄 UI 策略**：
   - `[实测]` `mygo` 在 Windows 上的原生自绘（含 `ui.List`、`ui/markdown`、`ui.TextArea`）、中文混排与 IME 组字、同窗口内嵌 WebView2 合成、以及零 cgo 全平台交叉编译均**真实可用且体积小（11.9 MiB）**，完全满足 Dorothy 阶段 1 与后续演进的需求，**无需推翻 D21**。
   - **补充建议（拟在定案时写入说明）**：
     - Phase 1 锁定 `v0.10.0`（或经简单回归确认的 `v0.11.1`，同属 immediate-mode 稳定 API），**不要直接追 `v1.0.0-beta.x`**，避免在阶段 1 承受 retained signal-based `ui` 的 beta 变更成本；
     - 严格执行 D21 的“**界面层写薄**”原则：所有业务状态、主队列、会话、记忆与调度放在核心 Go 包，UI 包只做视图投影与事件转发（保持可序列化边界）。这样既能服务未来的远程接入（D32），也能在将来需要迁移至 `mygo v1.0` 或替换前端壳时将改造成本控制在最小范围内。
     - Phase 1 暂不使用 `ui.WebView`（与 D36 范围一致），仅在纯原生窗口中实现单 bot 对话、记忆/定时查看等面板，使 Phase 1 对 Windows WebView2 和 Linux WebKitGTK **零运行时强依赖**。

2. **D23（先只做 PC 应用，常驻托盘）—— 维持**：
   - `[实测]` Windows 下 `win.OnClose` + `e.PreventDefault()` + `win.Hide()` + `app.OnWindowAllClosed(func(){})` 可稳定实现“关窗不退出、常驻托盘、点击托盘恢复窗口”，与 Margo 实践一致。
   - `[推断]` Linux 下需显式处理 `NewTray` 返回 `ErrUnsupported`（缺少 `libayatana-appindicator3` 时自动退化为普通主窗口显示，不隐藏主窗口以免“进程活着但无入口”），并按 `runtime.GOOS == "linux"` 分支使用 `SetMenu`（参考 Margo `cmd/margo-tray/main.go:459-464`）。

3. **D32（跨平台，以 PC 为主：Windows / macOS / Linux）—— 维持**：
   - `[实测]` 零 cgo 从 Windows 直接编译出 `darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64` 全部成功。
   - `[推断]` `mygo` 的 macOS 与 Linux 后端均已完整实现（并非 stub/半成品），但应在后续阶段纳入 macOS 与 Linux 的实际桌面冒烟验证（尤其 Linux 的 GTK 3 / `libayatana-appindicator3` / Wayland vs X11 托盘与 WebKitGTK 打包依赖声明）。

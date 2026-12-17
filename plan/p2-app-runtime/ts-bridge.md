# 外部 App 的 TS Bridge

[阶段 2 总览](README.md) · [两类 App](apps.md) · [通用观察](webview.md) · [可选 App Context](app-context.md) · [验收](validation.md)

**TS Bridge 只处理外部页面与 Dorothy 之间必要的桌面交互。** 作者可以先交付一个能独立使用的页面，再按需接入少量能力。页面展示和容器侧获准的通用观察都无需 Bridge。观察工具仅供 Dorothy 使用，不向页面开放截图或查询其他视图的接口。现有 MCP Apps 已经能够完成的交互，优先使用原有通道，同一次操作只走一条路径。

本页示例是供评审的 TypeScript 接口草案。方法名、参数与错误形式尚未定稿。外部页面交付 Web 资源即可，不要求 MCP 服务或 CLI 使用 TS，也不需要为页面启动 Node 后端。

## 1. 对作者开放的最小范围

| 可选接口 | 用途 | 宿主约束 |
|---|---|---|
| `ui.getTheme()` | 读取当前主题，匹配外壳外观 | 只返回界面所需信息，不能读取完整设置 |
| `ui.openApp(target, params)` | 请求打开允许的 App 并定位对象 | 校验目标、参数和来源。打开设置页不等于允许改设置 |
| `tools.call(connection, operation, input)` | 调用已授予当前视图的具体工具操作 | 校验连接、操作、对象、输入和调用范围。读取许可不包含写入，不开放任意命令行 |
| `context.provide(handler)` | 按需提供通用观察无法取得的草稿版本、专有选区或业务标识 | 回调在页面内运行，仅响应查询，随视图销毁。外部页面无权读取主对话或其他页面上下文 |
| `chat.attach(content)` | 主人主动选择「交给桃乐丝」时，把材料附到输入框 | 展示来源、预览与移除入口。只有主人发送后才产生消息，附件内容保留外部来源 |

这些能力分别授权。表中未提供直接修改系统提示、访问记忆库、操纵 Agent 生命周期、写主队列、订阅全局事件或任意唤醒桃乐丝的入口。需要跟踪外部结果时，先由系统建立明确的等待条件。

## 2. 可选增强示例 · 自绘编辑器的草稿版本与选区

普通文本选区优先由容器读取。假设自绘编辑器只在内部保存草稿版本和选区锚点，现有工具也无法查询。作者可以只实现一个查询回调。下例中的 `editor` 代表页面自有逻辑，`dorothy` 代表当前视图获准使用的桥接对象。

```ts
const dispose = dorothy.context.provide(async request => {
  if (request.kind === "summary") {
    const ref = editor.captureReference()
    if (!ref) return { status: "unavailable" }
    return {
      status: "ok",
      object: ref.documentId,
      revision: ref.draftVersion,
      selection: ref.selectionAnchor,
      dirty: ref.unsaved
    }
  }

  if (request.kind !== "selection") return { status: "unsupported" }
  const fragment = editor.readAt(request.object, request.revision, request.selection)
  if (!fragment) return { status: "stale" }
  return { status: "ok", text: fragment.text }
})
```

页面卸载时调用 `dispose()`。输入、滚动和光标移动不会调用宿主。摘要中的锚点只标识范围，不能包含整份选区正文。详情读取必须匹配原先固定的文档、版本和锚点。只支持摘要的页面也可以返回「不支持详情」。查询回调不得借读取隐式保存、调用写工具或提交消息。

## 3. 宿主如何处理请求

1. **绑定视图。** 宿主根据已加载来源和视图实例提供允许的能力。页面可以检查接口是否可用。没有 Bridge 或操作未授权时，保留原有页面功能，禁用相应桌面动作。
2. **分别校验。** TS 只提供调用方式。宿主按连接和视图身份重新校验每次动作，限制请求与返回大小、时间和目标。页面自报的身份、版本与权限均需核对。不得把全局 IPC 令牌交给页面。
3. **处理结果。** 区分成功、能力不可用、拒绝、目标过期、超时和结果未知。过期引用不能自动改取当前内容。写操作超时按[结果核对规则](runtime.md)处理，禁止盲目重放。
4. **撤销。** 导航换源、视图重载、关闭或权限收回时撤销旧通道。旧响应不得写入新视图。已受理的业务操作由系统继续核对，关闭页面不会抹去业务事实。

即使没有 Bridge，只要 WebView 允许，桃乐丝仍可按需观察页面。无法观察时保留纯展示，主人也可以手动附加材料。外部 App 不能通过桥接枚举其他视图的草稿、主人选区、账号令牌或后台任务。系统 App 沿用自己的内部调用路径。

---
name: "Dorothy (桃乐丝) — Personal Agent Workbench"
description: "Warm editorial stationery and focused night-plum desktop workbench system for Dorothy, a single-owner Personal Agent butler."
---

## Overview

Dorothy（桃乐丝）is a single-owner desktop Personal Agent butler workbench built around **One Dorothy, One Continuous Conversation** and a **Two-Zone Expandable Desktop Workbench**. The visual language pairs calm, tactile stationery warmth in light mode (**玫瑰与信笺**) with focused, low-glare sakura-plum contrast in dark mode (**夜樱与梅紫**). Rather than a generic developer chat wrapper, every surface, hairline divider, and summary card feels composed, trustworthy, and native to macOS/Windows desktop craft.

## Colors

Dorothy's palette preserves her signature rose-berry (`#A83862`) and sakura-plum (`#E58AAA`) brand accents across two dedicated themes:

- **玫瑰与信笺 (Light)**: Warm ivory paper canvas (`#FAF7F4`), crisp white cards (`#FFFFFF`), warm parchment secondary surfaces (`#F3ECE7`), and rose-tinted user bubbles (`#F5E5EB`).
- **夜樱与梅紫 (Dark)**: Deep plum-charcoal canvas (`#161317`), elevated dark plum surfaces (`#1F1A20`, `#282129`), and sakura-plum accents (`#E58AAA`).
- **Semantic Status & 3-Tier Trust Badges**:
  - **系统 App (Emerald Green)**: Local trusted built-in apps (`light-success-soft` `#E9F5EE` / `light-success` `#2F7D4F`; dark `dark-success-soft` `#182A20` / `dark-success` `#5CB883`).
  - **MCP App (Rose-Berry)**: Verified MCP server integrations (`light-soft-accent` `#F7EAEF` / `light-on-soft-accent` `#851B47`; dark `dark-soft-accent` `#2D1F28` / `dark-on-soft-accent` `#FFB1C6`).
  - **外部沙箱 (Warm Amber)**: Read-only sandboxed web apps and co-editing documents (`light-warning-soft` `#FEF6E7` / `light-warning-line` `#F2D9A6` / `light-warning` `#9A5B13`, banner `light-warning-banner` `#FEF9EE`; dark `dark-warning-soft` `#2D2314` / `dark-warning-line` `#594221` / `dark-warning` `#F0B96B`, banner `dark-warning-banner` `#261E12`).
  - Success and danger (`#B42318` light / `#E5776B` dark) also serve test verification, diff additions/deletions, and alert states.

```yaml
colors:
  rose-berry: "#A83862"
  sakura-plum: "#E58AAA"
  light:
    canvas: "#FAF7F4"
    surface: "#FFFFFF"
    surface-alt: "#F3ECE7"
    user-bubble: "#F5E5EB"
    on-user-bubble: "#2B2127"
    line: "#E6DCE0"
    control-border: "#8F7D87"
    switch-off: "#8F7D87"
    on-surface: "#2B2127"
    on-surface-muted: "#5D4E57"
    on-surface-subtle: "#74636E"
    primary: "#A83862"
    on-primary: "#FFFFFF"
    soft-accent: "#F7EAEF"
    on-soft-accent: "#851B47"
    success: "#2F7D4F"
    on-success: "#FFFFFF"
    success-soft: "#E9F5EE"
    warning: "#9A5B13"
    warning-soft: "#FEF6E7"
    warning-banner: "#FEF9EE"
    warning-line: "#F2D9A6"
    danger: "#B42318"
    on-danger: "#FFFFFF"
    danger-soft: "#FDECEC"
  dark:
    canvas: "#161317"
    surface: "#1F1A20"
    surface-alt: "#282129"
    user-bubble: "#372433"
    on-user-bubble: "#F1E9ED"
    line: "#312832"
    control-border: "#827385"
    switch-off: "#827385"
    on-surface: "#F1E9ED"
    on-surface-muted: "#C2B3BC"
    on-surface-subtle: "#AB99A5"
    primary: "#E58AAA"
    on-primary: "#3F001C"
    soft-accent: "#2D1F28"
    on-soft-accent: "#FFB1C6"
    success: "#5CB883"
    on-success: "#002105"
    success-soft: "#182A20"
    warning: "#F0B96B"
    warning-soft: "#2D2314"
    warning-banner: "#261E12"
    warning-line: "#594221"
    danger: "#E5776B"
    on-danger: "#410002"
    danger-soft: "#311B1D"
```

## Typography

Clean modern Chinese UI sans (**Noto Sans SC**) handles all conversational streams, controls, and navigation, paired with **Crimson Pro** for subtle editorial serif display accents and **Source Code Pro** for code diffs, file paths, and segment identifiers. Timestamps, line numbers, and task counts use `tabular-nums`.

```yaml
typography:
  display-lg:
    fontFamily: "Crimson Pro"
    fontSize: 36px
    fontWeight: 600
    lineHeight: 42px
    letterSpacing: -0.4px
  display-lg-mobile:
    fontFamily: "Crimson Pro"
    fontSize: 28px
    fontWeight: 600
    lineHeight: 34px
    letterSpacing: -0.2px
  headline-md:
    fontFamily: "Noto Sans SC"
    fontSize: 18px
    fontWeight: 600
    lineHeight: 24px
    letterSpacing: -0.2px
  title-sm:
    fontFamily: "Noto Sans SC"
    fontSize: 14px
    fontWeight: 600
    lineHeight: 20px
    letterSpacing: 0px
  body-md:
    fontFamily: "Noto Sans SC"
    fontSize: 14px
    fontWeight: 400
    lineHeight: 22px
    letterSpacing: 0px
  body-sm:
    fontFamily: "Noto Sans SC"
    fontSize: 13px
    fontWeight: 400
    lineHeight: 19px
    letterSpacing: 0px
  label-md:
    fontFamily: "Noto Sans SC"
    fontSize: 12px
    fontWeight: 500
    lineHeight: 16px
    letterSpacing: 0px
  label-sm:
    fontFamily: "Noto Sans SC"
    fontSize: 12px
    fontWeight: 500
    lineHeight: 14px
    letterSpacing: 0.2px
  mono-sm:
    fontFamily: "Source Code Pro"
    fontSize: 12px
    fontWeight: 400
    lineHeight: 18px
    letterSpacing: 0px
```

## Layout & Spacing

Desktop-first `1440x900` native client frame organized as a **3-Zone Collapsible App Directory Architecture** sharing a continuous **48px (`h-12`) horizontal header baseline**:
- **Main Conversation Shell (`420px`–`460px` left column)**: Single continuous `main` conversation with Dorothy ([dot-avatar.svg](../../../internal/ui/icons/dot-avatar.svg), `桃乐丝`, inline Life Loop status dot—keeping the 48px header airy without repeating the bottom composer's CLI/model selector or a redundant `main` badge), urgent notification bell (`notifications`), workbench collapse toggle (`收起工作台`), date-divided conversation turns, live-synced summary cards (`定位到 L42-L58` / `已在右侧展开`—shown only when verified against the active panel, object identity, `NavEpoch`, and selection snapshot, never from `ActiveAppID` alone), an **inset rounded background-forked-task card** (`surface-alt` with `line` border, aligned with the composer below, with single `插话引导` action), and a clean composer with docked selection-reference chips (`chip-input`), single-line model chip, and merged `attach_file` + `folder_open` actions.
- **Collapsible Categorized App Directory (`236px` middle shelf)**: Collapsible (`< 收起`) directory scaling cleanly to 30+ Apps with a 32px search field (`筛选应用... ⌘K`), sleek segmented workspace scope (`本工作区 (9)` | `全部 (32)`), razor-aligned 16px leading indicator slots across every group, quiet text-link `回收非活跃` (closes only inactive views without unsaved local drafts; automatically preserves the active view and any view holding `LocalDraft`), hover/active-only row quick-close `×` on `已打开` rows (keeping `草稿` badges clean and triggering unsaved-draft confirmation when `LocalDraft` is non-empty), zero-overhead dormant shortcuts (`已固定 · 休眠`), System/MCP/Sandbox categories, and an anchored bottom utility footer (`+ 接入网页 / MCP` and `设置`).
- **Active App Container (`1fr` right zone) & Native Window Chrome**: Displays the active App (`系统 App · 可信`, `MCP App · <Server>`, or `外部沙箱`) with App-level controls (**`刷新`**, **`固定`**, and **`关闭当前视图`** using the distinct `tab_close` icon so it never looks like a duplicate OS `×`) cleanly separated by a `1px` vertical hairline from the far top-right OS window controls (`—`, `□`, `×` close-to-tray).
  - **Unified View-Close Contract (Expanded 3-Pane & Collapsed Focus Mode)**: The App toolbar **`关闭当前视图`** (`tab_close`) button is **always present in both expanded 3-pane mode and collapsed focus mode** (where the 236px directory is hidden); the directory `已打开` row `×` acts solely as a secondary quick-close shortcut when the directory is expanded. Both entry points close **only the targeted App view** (never the OS window); closing the last open App view returns the workbench cleanly to the `460×780` single-column mini butler frame.
  - **Unsaved-Draft Protection (`LocalDraft`)**: Closing a view that holds an unsaved local draft (`LocalDraft != ""`, e.g., `草稿未存` in [03-focus-mode-external-sandbox.html](screens/03-focus-mode-external-sandbox.html)) via either the App toolbar `关闭当前视图` or the directory row `×` **must never silently discard the draft**. It prompts with an explicit, view-scoped confirmation offering: **「继续编辑」** (default safe focus), **「保留草稿缓存并关闭视图」** (when local draft caching is supported), or **「放弃未保存草稿并关闭」** (explicit `danger`-styled destructive choice). Bulk `回收非活跃` skips draft-bearing views automatically without prompting or discarding.
  - **Bidirectional Anchors**: Pair a continuous rose left accent bar spanning selected diff lines (`L42–L58`) and `已引用 L42-L58` badge with the composer reference chip and primary CTA (`在对话中讨论选区`).

Spacing follows a strict `4px` base grid (`4px`, `8px`, `12px`, `16px`, `20px`, `24px`, `32px`).

```yaml
spacing:
  xs: 4px
  sm: 8px
  md: 12px
  lg: 16px
  xl: 20px
  2xl: 24px
  3xl: 32px
```

## Elevation & Depth

Hierarchy is established through **tonal surface layering** and **1px hairline borders** (`line`), avoiding heavy drop shadows. Cards inside the conversation stream and right-side App container step cleanly between `canvas` -> `surface` -> `surface-alt`, with `soft-accent` reserved for active tabs, selection chips, and butler highlights.

## Shapes

Gentle, tactile desktop corner radii: `12px` for cards and conversation bubbles, `8px` for buttons, tabs, and code diff blocks, and `9999px` for status pills and avatar rings.

```yaml
rounded:
  sm: 6px
  DEFAULT: 8px
  md: 12px
  lg: 16px
  full: 9999px
```

## Motion & Micro-interaction

State transitions on tabs, pills, and action buttons land within `120ms` (`ease-out`) so desktop interactions feel immediate and quiet. Nothing loops decoratively; live Life Loop indicators use calm static or subtle opacity cues.

```yaml
motion:
  state-change:
    duration: 120ms
    delay: 0ms
    timingFunction: ease-out
  surface-enter:
    duration: 200ms
    delay: 0ms
    timingFunction: cubic-bezier(0.2, 0, 0, 1)
```

## Voice & Content Strategy

- **Tone**: Warm, composed, conclusion-first personal butler ("主人，PR #61 的检查全部通过..."). Never robotic, never overly verbose.
- **Copy**: Simplified Chinese throughout UI labels, status indicators, and conversation stream; technical identifiers (`task-102`, `internal/core/segments.go:L42-L58`, `go test ./internal/core/...`) remain in monospace.
- **Action Grammar**: Concise verb phrases (`知道了`, `10 分钟后再提醒`, `查看差异`, `在右侧打开`, `插话引导`, `切入任务分叉段接管`).

## Accessibility & Keyboard Interaction

- **Dual-Mode `<main>` Landmark Ownership**:
  - Dorothy always maintains a single continuous conversation thread (`main` session), while HTML/ARIA landmark roles adapt to the active window mode:
  - **Expanded 3-Zone & Focus 2-Zone Desktop Modes (`01`–`03`, `05`–`08`)**: The right Active App Panel is the page's sole top-level `<main aria-label="活动应用工作区">`. In expanded 3-zone screens (`01`, `02`, `05`–`08`), `<nav aria-label="分类应用目录树">` is a sibling top-level landmark outside `<main>` (matching `03` focus mode where `<main>` strictly wraps the right Active App viewport). The left conversation shell is a top-level `<aside aria-label="主对话流">` containing `<div role="log" aria-label="对话消息">` for the message stream (never nesting `<main>` inside `<aside>` or `<nav>` inside `<main>`).
  - **Single-Column Mini Butler Mode (`04-mini-butler-460x780.html`)**: With no right App workspace mounted, the conversation stream itself is the page's sole top-level `<main>`.
- **Non-Text Contrast & Minimum Target Size (WCAG 2.2 AA)**:
  - Interactive control borders (`light.control-border` `#8F7D87`, `dark.control-border` `#827385`) and inactive switch tracks (`light.switch-off` `#8F7D87`, `dark.switch-off` `#827385`) achieve `>= 3:1` contrast against adjacent surfaces and knobs while preserving `light.line` / `dark.line` for decorative dividers.
  - All interactive controls meet the `24×24px` minimum target size (`.wb-target-min`). Toggle switches (`uiSwitchPill`) use a `40×24px` pill track (`w-10 h-6`) with a `20px` circular knob (`w-5 h-5`) and `2px` inset — white (`#FFFFFF`) on inactive tracks and light active tracks, and `dark.on-primary` (`#3F001C`, `6.96:1`) on dark active `#E58AAA` tracks — synced across `DESIGN.md`, `tailwind.config.js`, and `internal/ui/`.
- **Native Focusable Switches (`uiSwitchPill`)**: Every toggle switch MUST be implemented with a native keyboard-focusable control (`<button type="button" role="switch" aria-checked="true|false">` or `<input type="checkbox" role="switch">`), never a non-focusable `<span>` or `<div>`.
- **Programmatic Labels**: Every switch MUST bind a programmatic accessible name to its visible context—either via `<label for="...">` plus `aria-labelledby` combining the row subject (e.g., model ID) and action text (`允许使用` / `允许自主调用`), or via an explicit `aria-label` when rendered without adjacent text (as in [06-system-reflex-reminders.html](screens/06-system-reflex-reminders.html)). Decorative thumb elements inside the switch MUST carry `aria-hidden="true"`.
- **Keyboard Operation & Visible Focus**:
  - `Tab` / `Shift+Tab` traverses interactive controls in DOM order with a visible `2px` primary focus ring (`focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-light-primary` / `dark-primary` with `1px` offset).
  - `role="tablist"` segmented switchers use roving `tabindex` (`0` on active tab, `-1` on inactive tabs) with `ArrowLeft` / `ArrowRight` / `Home` / `End` keyboard navigation. Static reference screens include [workbench-a11y.js](workbench-a11y.js) for offline keyboard walkthroughs; in production, the host runtime (`internal/ui/system_apps_html.go`) owns tab, switch, and IPC event handling via `data-doro-*` attributes (`data-doro-tab-target`, `data-doro-switch-action`, `panel-*` IDs).
  - `Space` and `Enter` toggle focused `role="switch"` controls immediately, updating `aria-checked` and persisting the change with the same live-effect feedback as pointer clicks.
  - `⌘K` / `Ctrl+K` focuses the App Directory search field (auto-expanding the directory when in focus mode); the search `<input>` and focus-mode directory expand `<button>` declare `aria-keyshortcuts="Meta+K Control+K"` while visual `<kbd>` hints carry `aria-hidden="true"`. `Esc` closes transient confirmation dialogs or clears search focus without discarding `LocalDraft`.
- **Offline Interactive Reference Preview vs. Production WebView Contract**:
  - In `screens/*.html`, secondary system-app `tabpanel-*` containers (`05`, `06`, `07`) and the collapsed `dir-group-system` list include **representative business preview excerpts**, while `tabpanel-scope-workspace` provides a **minimal structural preview** so offline keyboard walkthroughs have non-empty targets.
  - Offline previews use [workbench-a11y.js](workbench-a11y.js) for standard mutually-exclusive `hidden` `tabpanel` switching (e.g., `05`'s `tabpanel-memory-dag` groups Summary Spine + segment history excerpt; `06`'s `tabpanel-reflex-dream` holds the dream candidate approval card). By contrast, the production WebView renderer (`internal/ui/system_apps_html.go`) renders all sections in an always-visible stacked layout and navigates via `scrollIntoView` (binding IPC via `data-doro-*` attributes and `panel-*` IDs; in Memory, `panel-memory-spine` holds only the Summary Spine sliding window while full segment history renders in a separate `data-section="segments"` block outside `panel-memory-spine`).

## Components & Committed Assets

Canonical styles, assets, and HTML component patterns are committed directly in this repository (there is no separate `components/` directory):

- **Shared Styles & Theme Config**
  - [tailwind.config.js](tailwind.config.js) — Version-pinned Tailwind CSS v3 theme tokens mirrored from this spec
  - [workbench.css](workbench.css) — Precompiled self-contained stylesheet loaded by all 8 `screens/*.html` for offline/direct preview
  - [workbench-a11y.js](workbench-a11y.js) — Minimal zero-dependency offline keyboard walkthrough script (`tablist` roving `tabindex`, `aria-expanded`, `role="switch"`, `⌘K`/`Ctrl+K`) loaded by `screens/*.html`
- **Shared Brand Assets**
  - [dot-avatar.svg](../../../internal/ui/icons/dot-avatar.svg) — Shared Dorothy avatar SVG reused by `internal/ui/` and all 8 `screens/*.html`
  - [dot-arrival.jpg](../../mascot/dot-arrival.jpg) — Dorothy mascot illustration
- **Canonical HTML Component Patterns** (tagged with `data-component-id` in committed `screens/*.html`)
  - **Badge** (`badge-numeric`, `badge-dot`, `badge-success`, `badge-dot-warning`) → [01-workbench-light-pr-review.html](screens/01-workbench-light-pr-review.html), [08-offline-lifeloop-recovery.html](screens/08-offline-lifeloop-recovery.html)
  - **Button** (`button-primary`, `button-secondary`, `button-icon`, `button-with-icon`) → [01-workbench-light-pr-review.html](screens/01-workbench-light-pr-review.html), [03-focus-mode-external-sandbox.html](screens/03-focus-mode-external-sandbox.html)
  - **Card** (`card-action`, summary & non-destructive suggestion cards) → [01-workbench-light-pr-review.html](screens/01-workbench-light-pr-review.html), [03-focus-mode-external-sandbox.html](screens/03-focus-mode-external-sandbox.html), [06-system-reflex-reminders.html](screens/06-system-reflex-reminders.html)
  - **Chip** (`chip-action`, `chip-input`, `chip-with-icon`, `chip-warning`) → [01-workbench-light-pr-review.html](screens/01-workbench-light-pr-review.html), [02-workbench-dark-task-board.html](screens/02-workbench-dark-task-board.html), [08-offline-lifeloop-recovery.html](screens/08-offline-lifeloop-recovery.html)
  - **Segmented Tabs** (3-tab / 4-tab switchers) → [05-system-memory-agreements.html](screens/05-system-memory-agreements.html), [06-system-reflex-reminders.html](screens/06-system-reflex-reminders.html), [07-system-settings-models.html](screens/07-system-settings-models.html)
  - **Switch (`uiSwitchPill`)** (native focusable `<button type="button" role="switch">`) → [06-system-reflex-reminders.html](screens/06-system-reflex-reminders.html), [07-system-settings-models.html](screens/07-system-settings-models.html)

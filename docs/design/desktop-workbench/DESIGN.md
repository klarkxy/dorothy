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
- **Main Conversation Shell (`420px`–`460px` left column)**: Single continuous `main` conversation with Dorothy (`assets/dot-avatar.svg`, `桃乐丝`, inline Life Loop status dot—keeping the 48px header airy without repeating the bottom composer's CLI/model selector or a redundant `main` badge), urgent notification bell (`notifications`), workbench collapse toggle (`收起工作台`), date-divided conversation turns, live-synced summary cards (`定位到 L42-L58` / `已在右侧展开`), an **inset rounded background-forked-task card** (`surface-alt` with `line` border, aligned with the composer below, with single `插话引导` action), and a clean composer with docked selection-reference chips (`chip-input`), single-line model chip, and merged `attach_file` + `folder_open` actions.
- **Collapsible Categorized App Directory (`236px` middle shelf)**: Collapsible (`< 收起`) directory scaling cleanly to 30+ Apps with a 32px search field (`筛选应用... ⌘K`), sleek segmented workspace scope (`本工作区 (9)` | `全部 (32)`), razor-aligned 16px leading indicator slots across every group, quiet text-link `回收非活跃`, hover-only `×` on non-active open rows (keeping `草稿` badges clean), zero-overhead dormant shortcuts (`已固定 · 休眠`), System/MCP/Sandbox categories, and an anchored bottom utility footer (`+ 接入网页 / MCP` and `设置`).
- **Active App Container (`1fr` right zone) & Native Window Chrome**: Displays the active App (`系统 App · 可信`, `MCP App · <Server>`, or `外部沙箱`) with App-level controls (`刷新`, `固定`—keeping view closing inside the directory row `×` to avoid duplicate `×` buttons) cleanly separated by a vertical hairline from the far top-right OS window controls (`—`, `□`, `×` close-to-tray). Bidirectional anchors pair a continuous rose left accent bar spanning selected diff lines (`L42–L58`) and `已引用 L42-L58` badge with the composer reference chip and primary CTA (`在对话中讨论选区`).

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

## Components

Component implementations live as individual HTML sticker sheet files in
`components/`. Each file contains the canonical, styled HTML components with
`<!-- COMPONENT: name -->` comment markers. Read each file before use.

- **Badge** → `@components/badge.html` — `badge-numeric`, `badge-dot`
- **Button** → `@components/button.html` — `button-primary`, `button-icon`, `button-with-icon`
- **Card** → `@components/card.html` — `card-elevated`, `card-action`, `card-interactive`, `card-interactive-2`
- **Chip** → `@components/chip.html` — `chip-action`, `chip-input`, `chip-with-icon`
- **Tabs** → `@components/tabs.html` — `tabs-horizontal`, `tabs-with-icon`

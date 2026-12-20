package ui

import (
	"embed"

	"github.com/egoist/mygo/ui"
)

// Lucide icons (ISC), copied with stroke-width 1.75 so 14–18px glyphs stay light.
//
//go:embed icons/*.svg
var iconFS embed.FS

func mustIcon(name string) *ui.SVG {
	data, err := iconFS.ReadFile("icons/" + name + ".svg")
	if err != nil {
		panic(err)
	}
	return ui.MustParseSVG(data)
}

var (
	iconBookOpen     = mustIcon("book-open")
	iconBell         = mustIcon("bell")
	iconBellRing     = mustIcon("bell-ring")
	iconSettings     = mustIcon("settings")
	iconMinus        = mustIcon("minus")
	iconX            = mustIcon("x")
	iconArrowLeft    = mustIcon("arrow-left")
	iconArrowUp      = mustIcon("arrow-up")
	iconChevronDown  = mustIcon("chevron-down")
	iconChevronLeft  = mustIcon("chevron-left")
	iconChevronUp    = mustIcon("chevron-up")
	iconChevronRight = mustIcon("chevron-right")
	iconPanelRight   = mustIcon("panel-right")
	iconTabClose     = mustIcon("tab-close")
	iconCPU          = mustIcon("cpu")
	iconCheck        = mustIcon("check")
	iconSquare       = mustIcon("square")
	iconPin          = mustIcon("pin")
	iconHistory      = mustIcon("history")
	iconTrash        = mustIcon("trash-2")
	iconPause        = mustIcon("pause")
	iconPlay         = mustIcon("play")
	iconPlus         = mustIcon("plus")
	iconRefresh      = mustIcon("refresh-cw")
	iconCalendar     = mustIcon("calendar")
	iconGlobe        = mustIcon("globe")
	iconArrowUpRight = mustIcon("arrow-up-right")
	iconCopy         = mustIcon("copy")
	iconLightbulb    = mustIcon("lightbulb")
	iconCircleAlert  = mustIcon("circle-alert")
	iconCircleCheck  = mustIcon("circle-check")
	iconGitCommit    = mustIcon("git-commit-horizontal")
	iconInfo          = mustIcon("info")
	iconTriangleAlert = mustIcon("triangle-alert")
	iconSearch        = mustIcon("search")
	iconImage         = mustIcon("image")
	iconFolder        = mustIcon("folder")
	iconFile          = mustIcon("file")
	iconPaperclip     = mustIcon("paperclip")
	iconDotAvatar     = mustIcon("dot-avatar")
)

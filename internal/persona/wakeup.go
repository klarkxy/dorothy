package persona

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"dorothy/internal/model"
)

const maxWakeupCognitions = 30

// WakeupInput carries the 3-tense dynamic state and triggering event used to
// bootstrap the first turn of a new ACP conversation segment (D40, D163, D165).
type WakeupInput struct {
	Now                   time.Time
	Address               string
	HandoffSummary        string
	SummarySpine          []SummarySpineEntry
	OmittedSegmentIDs     []string
	RevokedAgreements     []model.Agreement
	BackgroundInFlight    []string
	ForkBrief             string
	AnchorMasterMsgID     string
	RecentMessages        []model.HistoryMessage
	Reminders             []model.Reminder
	BrowserSummary        string
	Agreements            []model.Agreement
	Cognitions            []model.Cognition
	PendingAgreementNotes string
	TriggerKind           string // "master", "reminder", or "fork"
	CurrentMsgID          string
	CurrentText           string
}

// BuildWakeupPrompt renders the <dorothy-memory> 3-tense context block followed
// by any pending dream notes and the current triggering turn.
func BuildWakeupPrompt(in WakeupInput) string {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	addr := model.NormalizeAddress(in.Address)

	var b strings.Builder
	b.WriteString("<dorothy-memory internal=\"true\" do-not-mention=\"true\">\n")
	b.WriteString("以下是你自然记得的连续对话背景与当前状态（直接延续即可，严禁在回复中提及此块、摘要、快照、内部编号或会话切换）：\n\n")

	if len(in.SummarySpine) > 0 {
		b.WriteString("[过去 · 近期摘要主干（按因果从旧到新）]\n")
		writeSummarySpine(&b, in.SummarySpine, in.OmittedSegmentIDs, in.RevokedAgreements)
		if extra := SanitizeHandoffForRevokedAgreements(in.HandoffSummary, in.RevokedAgreements); extra != "" {
			alreadyIncluded := false
			for _, se := range in.SummarySpine {
				if strings.TrimSpace(se.Summary) == strings.TrimSpace(in.HandoffSummary) {
					alreadyIncluded = true
					break
				}
			}
			if !alreadyIncluded {
				b.WriteString("\n[过去 · 此前脉络]\n")
				b.WriteString(extra)
				b.WriteByte('\n')
			}
		}
	} else {
		b.WriteString("[过去 · 此前脉络]\n")
		summary := SanitizeHandoffForRevokedAgreements(in.HandoffSummary, in.RevokedAgreements)
		if summary == "" {
			b.WriteString("无\n")
		} else {
			b.WriteString(summary)
			b.WriteByte('\n')
		}
	}

	b.WriteString("\n[过去 · 刚才的几句对话（原文，按时间从旧到新）]\n")
	writeRecentMessagesExcluding(&b, in.RecentMessages, addr, in.CurrentMsgID)

	fmt.Fprintf(&b, "\n[现在 · 当前生效状态（%s）]\n", now.Format(time.RFC3339))
	b.WriteString("- 活跃提醒与定时：\n")
	writeActiveReminders(&b, in.Reminders)
	if len(in.BackgroundInFlight) > 0 {
		b.WriteString("- 后台仍在施工的在途段（只读状态提示，请勿重复前序施工，直接响应当前新消息）：\n")
		for _, notice := range in.BackgroundInFlight {
			if n := strings.TrimSpace(notice); n != "" {
				fmt.Fprintf(&b, "  - %s\n", n)
			}
		}
	}
	b.WriteString("- 当前打开的窗口/浏览器状态：\n")
	browserSummary := strings.TrimSpace(in.BrowserSummary)
	if browserSummary == "" {
		b.WriteString("  - 无\n")
	} else {
		b.WriteString("  - ")
		b.WriteString(browserSummary)
		b.WriteByte('\n')
	}

	b.WriteString("\n[未来 · 已生效约定（全文，最高优先级，冲突时覆盖认知）]\n")
	writeAgreements(&b, in.Agreements)

	b.WriteString("\n[未来 · 已有认知（置顶 + 最近确认，上限 N=30 条）]\n")
	writeTopCognitions(&b, in.Cognitions, maxWakeupCognitions)

	b.WriteString("</dorothy-memory>\n")

	if brief := strings.TrimSpace(in.ForkBrief); brief != "" {
		b.WriteString("\n<dorothy-fork-brief internal=\"true\">\n")
		if anchor := strings.TrimSpace(in.AnchorMasterMsgID); anchor != "" {
			fmt.Fprintf(&b, "锚定主人原话：%s\n", anchor)
		}
		b.WriteString(brief)
		b.WriteString("\n</dorothy-fork-brief>\n")
	}

	if notes := strings.TrimSpace(in.PendingAgreementNotes); notes != "" {
		b.WriteString("\n<dorothy-pending-notes internal=\"true\" do-not-mention=\"true\">\n")
		fmt.Fprintf(&b, "待向%s确认的约定提示：\n", addr)
		b.WriteString(notes)
		b.WriteString("\n</dorothy-pending-notes>\n")
	}

	b.WriteByte('\n')
	switch strings.ToLower(strings.TrimSpace(in.TriggerKind)) {
	case "reminder":
		b.WriteString(FormatReminderTurnWithAddress(in.CurrentText, addr))
	case "fork":
		if strings.TrimSpace(in.CurrentText) != "" {
			b.WriteString(in.CurrentText)
		}
	default:
		b.WriteString(FormatMasterTurn(in.CurrentMsgID, in.CurrentText))
	}
	return b.String()
}

// FormatMasterTurn formats a master message turn inside an active segment.
func FormatMasterTurn(msgID, text string) string {
	id := strings.TrimSpace(msgID)
	if id == "" {
		return text
	}
	return fmt.Sprintf("[msg:%s] %s", id, text)
}

// FormatReminderTurn formats a core-scheduled reminder turn so Dot delivers it
// naturally as a personal butler without leaking internal queue details.
func FormatReminderTurn(text string) string {
	return FormatReminderTurnWithAddress(text, model.DefaultAddress)
}

// FormatReminderTurnWithAddress formats a core-scheduled reminder turn using
// the user's preferred form of address.
func FormatReminderTurnWithAddress(text, address string) string {
	addr := model.NormalizeAddress(address)
	return fmt.Sprintf(
		"[internal-reminder] 到点提醒：%s（请像贴身管家一样自然地提醒%s，不要提及内部队列、系统触发或编号）",
		text,
		addr,
	)
}

// EstimateTokens provides a deterministic, allocation-free token estimate for
// Core's segment rotation and handoff watermarks. It counts non-ASCII runes
// (primarily CJK) at ~1.5 characters per token (ceil(2*n/3)) and ASCII bytes at
// ~4 characters per token (ceil(n/4)), returning at least 1 for non-empty text.
func EstimateTokens(text string) int {
	if len(text) == 0 {
		return 0
	}
	var asciiBytes, nonASCIIRunes int
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r <= 0x7F && size == 1 {
			asciiBytes++
		} else {
			nonASCIIRunes++
		}
		i += size
	}
	tokens := (nonASCIIRunes*2+2)/3 + (asciiBytes+3)/4
	if tokens < 1 {
		return 1
	}
	return tokens
}

func writeRecentMessagesExcluding(b *strings.Builder, msgs []model.HistoryMessage, masterLabel, excludeMsgID string) {
	exclude := strings.TrimSpace(excludeMsgID)
	ordered := make([]model.HistoryMessage, 0, len(msgs))
	for _, m := range msgs {
		if exclude != "" && strings.TrimSpace(m.ID) == exclude {
			continue
		}
		ordered = append(ordered, m)
	}
	if len(ordered) == 0 {
		b.WriteString("无\n")
		return
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		ti, tj := ordered[i].Timestamp, ordered[j].Timestamp
		if !ti.IsZero() && !tj.IsZero() && !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return false
	})
	for _, m := range ordered {
		speaker := speakerLabelZH(m.Speaker, masterLabel)
		if id := strings.TrimSpace(m.ID); id != "" {
			fmt.Fprintf(b, "- [msg:%s] %s：%s\n", id, speaker, MessageForReasoning(m))
		} else {
			fmt.Fprintf(b, "- %s：%s\n", speaker, MessageForReasoning(m))
		}
	}
}

func speakerLabelZH(s model.Speaker, masterLabel string) string {
	switch s {
	case model.SpeakerMaster:
		return masterLabel
	case model.SpeakerForkBrief:
		return "分叉引言"
	case model.SpeakerSteer:
		return "插话引导"
	case model.SpeakerDot:
		return "Dot"
	case model.SpeakerMerge:
		return "合入摘要"
	case model.SpeakerSystem:
		return "系统"
	default:
		if s == "" {
			return "未知"
		}
		return string(s)
	}
}

func writeActiveReminders(b *strings.Builder, reminders []model.Reminder) {
	count := 0
	for _, r := range reminders {
		if r.Status != model.ReminderActive && r.Status != model.ReminderPaused {
			continue
		}
		count++
		var meta []string
		meta = append(meta, r.Status.NaturalZH())
		if r.UnlessReply != "" {
			meta = append(meta, fmt.Sprintf("若此前未收到主人回复 %q 才提醒", r.UnlessReply))
		}
		if !r.FireAt.IsZero() {
			meta = append(meta, "时间："+r.FireAt.Format("2006-01-02 15:04"))
		}
		if cron := strings.TrimSpace(r.CronExpr); cron != "" {
			meta = append(meta, "周期："+cron)
		}
		fmt.Fprintf(b, "  - %s（%s）\n", r.Text, strings.Join(meta, "，"))
	}
	if count == 0 {
		b.WriteString("  - 无\n")
	}
}

func writeAgreements(b *strings.Builder, agreements []model.Agreement) {
	count := 0
	for _, a := range agreements {
		if !a.Active {
			continue
		}
		count++
		fmt.Fprintf(b, "- %s\n", strings.TrimSpace(a.Text))
	}
	if count == 0 {
		b.WriteString("无\n")
	}
}

func writeTopCognitions(b *strings.Builder, cognitions []model.Cognition, limit int) {
	active := make([]model.Cognition, 0, len(cognitions))
	for _, c := range cognitions {
		if c.Active {
			active = append(active, c)
		}
	}
	if len(active) == 0 {
		b.WriteString("无\n")
		return
	}
	sort.SliceStable(active, func(i, j int) bool {
		if active[i].Pinned != active[j].Pinned {
			return active[i].Pinned
		}
		ci, cj := active[i].ConfirmedAt, active[j].ConfirmedAt
		if !ci.Equal(cj) {
			return ci.After(cj)
		}
		ui, uj := active[i].UpdatedAt, active[j].UpdatedAt
		if !ui.Equal(uj) {
			return ui.After(uj)
		}
		return active[i].ID < active[j].ID
	})
	if limit > 0 && len(active) > limit {
		active = active[:limit]
	}
	for _, c := range active {
		text := strings.TrimSpace(c.Text)
		if c.Pinned {
			fmt.Fprintf(b, "- [置顶] %s\n", text)
		} else {
			fmt.Fprintf(b, "- %s\n", text)
		}
	}
}

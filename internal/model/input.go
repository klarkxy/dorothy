package model

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// OwnerSpan marks the bytes typed by the owner in a mixed message, after
// normalizing line endings. Nil retains the plain-message format. An empty
// span denotes a reference-only submission, never the entire attachment.
type OwnerSpan struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

func (s *OwnerSpan) ValidFor(text string) bool {
	if s == nil {
		return true
	}
	return s.Start >= 0 && s.Start <= s.End && s.End <= len(text) && utf8.ValidString(text[:s.Start]) &&
		utf8.ValidString(text[s.Start:s.End]) && utf8.ValidString(text[s.End:])
}

func (m HistoryMessage) OwnerWords() string {
	if m.Speaker != SpeakerMaster {
		return ""
	}
	if m.OwnerSpan == nil {
		return m.Text
	}
	if !m.OwnerSpan.ValidFor(m.Text) {
		return ""
	}
	return m.Text[m.OwnerSpan.Start:m.OwnerSpan.End]
}

func NormalizeMessageLines(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

const MaxReplyBytes = 1024

// Only a complete agreed phrase can settle a one-time expectation. Matching
// continues across segment changes and is independent of model availability.
func NormalizeReplyCondition(raw, cron string) (string, error) {
	if raw == "" {
		return "", nil
	}
	phrase := strings.TrimSpace(NormalizeMessageLines(raw))
	if phrase == "" || len(phrase) > MaxReplyBytes || strings.ContainsAny(phrase, "\x00\n") {
		return "", errors.New("等待的回复须为非空单行文字，最多 1024 字节")
	}
	if strings.TrimSpace(cron) != "" {
		return "", errors.New("等待回复只适用于一次性提醒")
	}
	return phrase, nil
}

package acpclient

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"dorothy/internal/model"
	"dorothy/internal/storage"
	acp "github.com/coder/acp-go-sdk"
)

func TestToolPreviewPreservesTailAndBoundsMergedCopy(t *testing.T) {
	body := "head" + strings.Repeat("鱼🐟", 12000) + "exit 9"
	raw, _ := json.Marshal(body)
	got := extractToolOutput(raw, nil, maxToolOutputBytes)
	if !utf8.ValidString(got) || len(got) > 32768 || !strings.HasPrefix(got, "head") || !strings.HasSuffix(got, "exit 9") || strings.Count(got, "[truncated]") != 1 {
		t.Fatal(len(got))
	}
	for i := 1; i <= 100; i++ {
		p := previewToolOutput(body, i)
		if len(p) > i || !utf8.ValidString(p) {
			t.Fatal(i, p)
		}
	}
	if previewToolOutput(body, len(body)) != body {
		t.Fatal("exact fit changed")
	}
}

func TestToolPreviewImageCopies(t *testing.T) {
	const raw = `{"content":[{"type":"image","mimeType":"image/png","data":"SECRET"},{"type":"text","text":"result"}],"id":9007199254740993,"url":"data:image/png;base64,SECRET"}`
	wire := json.RawMessage(raw)
	got := extractToolOutput(wire, nil, maxToolOutputBytes)
	if strings.Contains(got, "SECRET") || !strings.Contains(got, "result") || !strings.Contains(got, "9007199254740993") || string(wire) != raw {
		t.Fatal(got)
	}
	var content []acp.ToolCallContent
	if err := json.Unmarshal([]byte(`[{"type":"content","content":{"type":"image","data":"YQ==","mimeType":"image/png"}},{"type":"content","content":{"type":"image","data":"Yg==","mimeType":"image/png"}}]`), &content); err != nil {
		t.Fatal(err)
	}
	if got := extractToolOutput(nil, content, maxToolOutputBytes); got != "[image]" {
		t.Fatal(got)
	}
}

func TestToolPreviewStreamAndHistory(t *testing.T) {
	adapter := new(acpClientAdapter)
	var events []model.TurnEvent
	adapter.setEventHandler(func(ev model.TurnEvent) { events = append(events, ev) })
	text := "开头 ![shot](data:image/png;base64,QUJDRA==) " + strings.Repeat("日志🐟", 6000)
	raw := strings.Repeat("尾部", 9000) + " exit 17"
	for _, kind := range []string{"tool_call", "tool_call_update"} {
		var n acp.SessionNotification
		wire := fmt.Sprintf(`{"sessionId":"s","update":{"sessionUpdate":%q,"toolCallId":"t","title":"check","kind":"execute","status":"completed","content":[{"type":"content","content":{"type":"text","text":%q}}],"rawOutput":%q}}`, kind, text, raw)
		if err := json.Unmarshal([]byte(wire), &n); err != nil {
			t.Fatal(err)
		}
		if err := adapter.SessionUpdate(t.Context(), n); err != nil {
			t.Fatal(err)
		}
	}
	if len(events) != 2 || events[0].ToolOutput != events[1].ToolOutput {
		t.Fatal("inconsistent previews")
	}
	got := events[1].ToolOutput
	if !strings.HasPrefix(got, "开头") || !strings.HasSuffix(got, "exit 17") || strings.Contains(got, "QUJDRA==") || !utf8.ValidString(got) || len(got) > 32768 || len(got) < 32750 {
		t.Fatal("wrong preview", len(got))
	}
	dir := t.TempDir()
	log, err := storage.NewHistoryLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.AppendMessage(model.HistoryMessage{Speaker: model.SpeakerDot, Text: "检查完毕", Tools: []model.ToolStep{{ID: "t", Output: got}}}); err != nil {
		t.Fatal(err)
	}
	log, err = storage.NewHistoryLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := log.Recent(1)
	if err != nil || len(msgs) != 1 || len(msgs[0].Tools) != 1 || msgs[0].Tools[0].Output != got {
		t.Fatal("history preview did not round trip", err)
	}
}

func TestToolPreviewUnevenSources(t *testing.T) {
	long := strings.Repeat("日志🐟", 10000)
	for _, pair := range [][2]string{{"start", long}, {long, "exit 1"}, {long, "more" + long + "tail"}} {
		var items []acp.ToolCallContent
		if err := json.Unmarshal([]byte(fmt.Sprintf(`[{"type":"content","content":{"type":"text","text":%q}}]`, pair[0])), &items); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(pair[1])
		want := previewToolOutput(pair[0]+"\n"+pair[1], maxToolOutputBytes)
		if strings.Contains(pair[1], pair[0]) {
			want = previewToolOutput(pair[1], maxToolOutputBytes)
		}
		got := extractToolOutput(raw, items, maxToolOutputBytes)
		if got != want || !utf8.ValidString(got) {
			t.Fatal("lost text near join")
		}
	}
}

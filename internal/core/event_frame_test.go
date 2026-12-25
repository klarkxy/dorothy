package core

import (
	"bufio"
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"dorothy/internal/model"
)

func TestLargeEventFrameIsOneLosslessEvent(t *testing.T) {
	var steps []model.ToolStep
	text := strings.Repeat("鱼,\"},{\\\n", 3000)
	for range 360 {
		steps = append(steps, model.ToolStep{ID: "tool", Output: text})
	}
	ev := model.Event{Kind: model.EventSnapshot, Seq: 42, Snapshot: &model.StateSnapshot{Messages: []model.HistoryMessage{{Tools: steps}}}}
	raw, err := json.Marshal(ev)
	if err != nil || len(raw) <= 8<<20 {
		t.Fatalf("need a large snapshot: %d %v", len(raw), err)
	}
	var wire bytes.Buffer
	if err := writeEventFrame(&wire, ev.Seq, string(ev.Kind), raw); err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(&wire)
	scan.Buffer(nil, 8<<20)
	var data bytes.Buffer
	frames := 0
	for scan.Scan() {
		line := scan.Bytes()
		if len(line) == 0 {
			frames++
		}
		if part, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
			data.Write(part)
			data.WriteByte('\n')
		}
	}
	if scan.Err() != nil || frames != 1 {
		t.Fatalf("frames=%d err=%v", frames, scan.Err())
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, data.Bytes()); err != nil || !bytes.Equal(compact.Bytes(), raw) {
		t.Fatalf("snapshot changed: %v", err)
	}
}

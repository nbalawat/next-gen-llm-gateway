package gemini

import (
	"context"
	"strings"
	"testing"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/ir"
)

func runStream(t *testing.T, sse string) []ir.Event {
	t.Helper()
	out := make(chan ir.Event, 64)
	done := make(chan struct{})
	go func() {
		projectStream(context.Background(), strings.NewReader(sse), out)
		close(out)
		close(done)
	}()
	var ev []ir.Event
	for e := range out {
		ev = append(ev, e)
	}
	<-done
	return ev
}

func TestProjectStream_TextChunks(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hel"}]}}],"modelVersion":"gemini-2.5-pro"}`, "",
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]}}]}`, "",
		`data: {"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}`, "", "",
	}, "\n")

	events := runStream(t, sse)
	// Reassemble text
	var text strings.Builder
	var sawStop, sawUsage, sawMessageStop bool
	for _, e := range events {
		switch v := e.(type) {
		case *ir.BlockDeltaEvt:
			if d, ok := v.Delta.(*ir.TextDelta); ok {
				text.WriteString(d.Text)
			}
		case *ir.MessageDeltaEvt:
			if v.StopReason == "end_turn" {
				sawStop = true
			}
			if v.Usage != nil {
				sawUsage = true
			}
		case *ir.MessageStopEvt:
			sawMessageStop = true
		}
	}
	if text.String() != "Hello" {
		t.Errorf("text: %q", text.String())
	}
	if !sawStop {
		t.Error("expected end_turn stop reason event")
	}
	if !sawUsage {
		t.Error("expected usage event")
	}
	if !sawMessageStop {
		t.Error("expected message_stop")
	}
}

func TestProjectStream_FunctionCallEmittedAsBlock(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"loc":"SF"}}}]},"finishReason":"STOP"}]}`, "", "",
	}, "\n")
	events := runStream(t, sse)
	var sawStart, sawArgs bool
	for _, e := range events {
		if bs, ok := e.(*ir.BlockStartEvt); ok {
			if tu, ok := bs.ContentBlock.(*ir.ToolUseBlock); ok && tu.Name == "get_weather" {
				sawStart = true
			}
		}
		if bd, ok := e.(*ir.BlockDeltaEvt); ok {
			if jd, ok := bd.Delta.(*ir.InputJSONDelta); ok && strings.Contains(jd.PartialJSON, "SF") {
				sawArgs = true
			}
		}
	}
	if !sawStart || !sawArgs {
		t.Errorf("missing start=%v args=%v", sawStart, sawArgs)
	}
}

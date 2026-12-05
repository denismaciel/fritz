package aisdk

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"fritz/internal/agent"
	"fritz/internal/model"
	"fritz/internal/protocol/sse"
	"fritz/internal/redact"
	"fritz/internal/tool"
)

func TestEncoderTextSequence(t *testing.T) {
	encoder := NewEncoder()
	events := []agent.Event{
		{Kind: agent.EventRunStarted, MessageID: "msg-1"},
		{Kind: agent.EventStepStarted, MessageID: "msg-1"},
		{Kind: agent.EventTextDelta, MessageID: "msg-1", TextDelta: "hi"},
		{Kind: agent.EventMessageCompleted, MessageID: "msg-1", Message: messagePtr(model.TextMessage(model.ModelRole, "hi"))},
		{Kind: agent.EventStepFinished, MessageID: "msg-1"},
		{Kind: agent.EventRunFinished, MessageID: "msg-1"},
	}
	var got []string
	for _, event := range events {
		for _, payload := range encoder.Encode(event) {
			got = append(got, payload["type"].(string))
		}
	}
	want := []string{"start", "start-step", "text-start", "text-delta", "text-end", "finish-step", "finish"}
	if len(got) != len(want) {
		t.Fatalf("got = %#v want = %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q want %q", i, got[i], want[i])
		}
	}
}

func TestEncoderReasoningSequence(t *testing.T) {
	encoder := NewEncoder()
	events := []agent.Event{
		{Kind: agent.EventReasoningStarted, MessageID: "reason-1"},
		{Kind: agent.EventReasoningDelta, MessageID: "reason-1", TextDelta: "think"},
		{Kind: agent.EventReasoningCompleted, MessageID: "reason-1"},
	}
	var got []string
	for _, event := range events {
		for _, payload := range encoder.Encode(event) {
			got = append(got, payload["type"].(string))
		}
	}
	want := []string{"reasoning-start", "reasoning-delta", "reasoning-end"}
	if len(got) != len(want) {
		t.Fatalf("got = %#v want = %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q want %q", i, got[i], want[i])
		}
	}
}

func TestEncoderClosesTextBeforeToolAndAllocatesUniqueIDs_BUG_37(t *testing.T) {
	encoder := NewEncoder()
	events := []agent.Event{
		{Kind: agent.EventRunStarted, MessageID: "msg-1"},
		{Kind: agent.EventStepStarted, Step: 1},
		{Kind: agent.EventTextDelta, MessageID: "msg-1", TextDelta: "checking..."},
		{Kind: agent.EventToolCallStarted, MessageID: "msg-1", ToolCall: &tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}}},
		{Kind: agent.EventToolCallCompleted, MessageID: "msg-1", ToolCall: &tool.Call{ID: "call-1", Name: "read"}, ToolResult: &tool.Result{CallID: "call-1", Name: "read", Parts: []tool.ContentPart{tool.TextPart("ok")}}},
		{Kind: agent.EventStepFinished, Step: 1},
		{Kind: agent.EventStepStarted, Step: 2},
		{Kind: agent.EventTextDelta, MessageID: "msg-1", TextDelta: "done"},
		{Kind: agent.EventMessageCompleted, MessageID: "msg-1", Message: messagePtr(model.TextMessage(model.ModelRole, "done"))},
		{Kind: agent.EventStepFinished, Step: 2},
		{Kind: agent.EventRunFinished},
	}

	var payloads []map[string]any
	for _, ev := range events {
		payloads = append(payloads, encoder.Encode(ev)...)
	}

	var openID string
	var starts []string
	var ends []string
	for _, p := range payloads {
		typ := p["type"].(string)
		switch typ {
		case "text-start":
			if openID != "" {
				t.Fatalf("nested text-start while %q still open", openID)
			}
			openID = p["id"].(string)
			starts = append(starts, openID)
		case "text-delta":
			if p["id"].(string) != openID {
				t.Fatalf("text-delta id = %q, open = %q", p["id"], openID)
			}
		case "text-end":
			if p["id"].(string) != openID {
				t.Fatalf("text-end id = %q, open = %q", p["id"], openID)
			}
			ends = append(ends, openID)
			openID = ""
		case "tool-input-available", "tool-output-available", "finish-step", "finish", "error", "abort":
			if openID != "" {
				t.Fatalf("%s emitted while text span %q was still open", typ, openID)
			}
		}
	}
	if openID != "" {
		t.Fatalf("text span %q left open at end of stream", openID)
	}
	if len(starts) != 2 || len(ends) != 2 {
		t.Fatalf("starts=%#v ends=%#v, want 2 spans", starts, ends)
	}
	if starts[0] == starts[1] {
		t.Fatalf("colliding text IDs across steps: %#v", starts)
	}
}

func TestEncoderClosesOpenTextOnFailureAndCancel_BUG_37(t *testing.T) {
	for _, terminal := range []agent.EventKind{agent.EventRunFailed, agent.EventRunCanceled, agent.EventRunFinished} {
		t.Run(string(terminal), func(t *testing.T) {
			enc := NewEncoder()
			_ = enc.Encode(agent.Event{Kind: agent.EventTextDelta, MessageID: "m1", TextDelta: "partial"})
			out := enc.Encode(agent.Event{Kind: terminal, Error: "stopped"})
			if len(out) != 2 {
				t.Fatalf("len(out) = %d (%#v), want 2 (text-end + terminal)", len(out), out)
			}
			if out[0]["type"] != "text-end" {
				t.Fatalf("out[0] = %#v, want text-end", out[0])
			}
		})
	}
}

func TestEncoderRedactsSecrets_BUG_30(t *testing.T) {
	redact.Default().Reset()
	t.Cleanup(func() { redact.Default().Reset() })

	const secretVal = "SUPER_SECRET_AISDK_ENC_888"
	enc := NewEncoder()
	events := []agent.Event{
		{
			Kind:      agent.EventToolCallStarted,
			MessageID: "msg-1",
			ToolCall:  &tool.Call{ID: "c1", Name: "secret_set", Args: map[string]any{"name": "k", "value": secretVal}},
		},
		{
			Kind:      agent.EventToolCallCompleted,
			MessageID: "msg-1",
			ToolCall:  &tool.Call{ID: "c1", Name: "secret_set"},
			ToolResult: &tool.Result{
				CallID:  "c1",
				Name:    "secret_set",
				Parts:   []tool.ContentPart{tool.TextPart("saved " + secretVal)},
				Details: tool.EditResultDetails{Diff: "+ " + secretVal},
			},
		},
		{Kind: agent.EventReasoningDelta, MessageID: "r1", TextDelta: "thinking " + secretVal},
		{Kind: agent.EventTextDelta, MessageID: "msg-1", TextDelta: "text " + secretVal},
		{Kind: agent.EventMessageCompleted, MessageID: "msg-1", Message: messagePtr(model.TextMessage(model.ModelRole, "text "+secretVal))},
		{Kind: agent.EventRunCanceled, Error: "canceled " + secretVal},
	}

	var buf bytes.Buffer
	for _, ev := range events {
		if err := enc.WriteEvent(&buf, ev); err != nil {
			t.Fatalf("WriteEvent() error = %v", err)
		}
	}

	var sawPlaceholder bool
	if err := sse.Read(&buf, func(ev sse.Event) error {
		if strings.Contains(ev.Data, secretVal) {
			t.Fatalf("encoded AI SDK SSE payload leaked secret: %s", ev.Data)
		}
		if strings.Contains(ev.Data, redact.Placeholder) {
			sawPlaceholder = true
		}
		var m map[string]any
		return json.Unmarshal([]byte(ev.Data), &m)
	}); err != nil {
		t.Fatalf("sse.Read() error = %v", err)
	}
	if !sawPlaceholder {
		t.Fatal("expected redacted placeholder in encoded output")
	}
}

func messagePtr(message model.Message) *model.Message {
	return &message
}

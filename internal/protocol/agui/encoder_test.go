package agui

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
		{Kind: agent.EventRunStarted, RunID: "run-1", MessageID: "msg-1", Session: agent.SessionRef{ID: "s1", Path: "/tmp/s.jsonl"}},
		{Kind: agent.EventStepStarted, RunID: "run-1", Step: 1},
		{Kind: agent.EventTextDelta, RunID: "run-1", MessageID: "msg-1", TextDelta: "he"},
		{Kind: agent.EventTextDelta, RunID: "run-1", MessageID: "msg-1", TextDelta: "llo"},
		{Kind: agent.EventMessageCompleted, RunID: "run-1", MessageID: "msg-1", Message: messagePtr(model.TextMessage(model.ModelRole, "hello"))},
		{Kind: agent.EventStepFinished, RunID: "run-1", Step: 1},
		{Kind: agent.EventRunFinished, RunID: "run-1"},
	}

	var got []string
	for _, event := range events {
		for _, payload := range encoder.Encode(event) {
			got = append(got, payload["type"].(string))
		}
	}

	want := []string{
		"RUN_STARTED",
		"STEP_STARTED",
		"TEXT_MESSAGE_START",
		"TEXT_MESSAGE_CONTENT",
		"TEXT_MESSAGE_CONTENT",
		"TEXT_MESSAGE_END",
		"STEP_FINISHED",
		"RUN_FINISHED",
	}
	if len(got) != len(want) {
		t.Fatalf("got = %#v want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q want %q", i, got[i], want[i])
		}
	}
}

func TestEncoderWritesSSEJSON(t *testing.T) {
	encoder := NewEncoder()
	var buf bytes.Buffer
	err := encoder.WriteEvent(&buf, agent.Event{
		Kind:      agent.EventToolCallCompleted,
		RunID:     "run-1",
		MessageID: "msg-1",
		ToolCall:  &tool.Call{ID: "call-1", Name: "read"},
		ToolResult: &tool.Result{
			CallID: "call-1",
			Name:   "read",
			Parts:  []tool.ContentPart{tool.TextPart("ok")},
		},
	})
	if err != nil {
		t.Fatalf("WriteEvent() error = %v", err)
	}

	var payloads []map[string]any
	if err := sse.Read(&buf, func(event sse.Event) error {
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		payloads = append(payloads, payload)
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if len(payloads) != 1 || payloads[0]["type"] != "TOOL_CALL_RESULT" {
		t.Fatalf("payloads = %#v", payloads)
	}
}

func TestEncoderReasoningSequence(t *testing.T) {
	encoder := NewEncoder()
	events := []agent.Event{
		{Kind: agent.EventReasoningStarted, RunID: "run-1", MessageID: "reason-1"},
		{Kind: agent.EventReasoningDelta, RunID: "run-1", MessageID: "reason-1", TextDelta: "think"},
		{Kind: agent.EventReasoningCompleted, RunID: "run-1", MessageID: "reason-1"},
	}
	var got []string
	for _, event := range events {
		for _, payload := range encoder.Encode(event) {
			got = append(got, payload["type"].(string))
		}
	}
	want := []string{"REASONING_START", "REASONING_MESSAGE_START", "REASONING_MESSAGE_CONTENT", "REASONING_MESSAGE_END", "REASONING_END"}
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
	// Reuses the same MessageID across steps and omits EventMessageCompleted before tool call.
	events := []agent.Event{
		{Kind: agent.EventRunStarted, RunID: "run-1", MessageID: "msg-1"},
		{Kind: agent.EventStepStarted, RunID: "run-1", Step: 1},
		{Kind: agent.EventTextDelta, RunID: "run-1", MessageID: "msg-1", TextDelta: "checking..."},
		{Kind: agent.EventToolCallStarted, RunID: "run-1", MessageID: "msg-1", ToolCall: &tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}}},
		{Kind: agent.EventToolCallCompleted, RunID: "run-1", MessageID: "msg-1", ToolCall: &tool.Call{ID: "call-1", Name: "read"}, ToolResult: &tool.Result{CallID: "call-1", Name: "read", Parts: []tool.ContentPart{tool.TextPart("ok")}}},
		{Kind: agent.EventStepFinished, RunID: "run-1", Step: 1},
		{Kind: agent.EventStepStarted, RunID: "run-1", Step: 2},
		{Kind: agent.EventTextDelta, RunID: "run-1", MessageID: "msg-1", TextDelta: "done"},
		{Kind: agent.EventMessageCompleted, RunID: "run-1", MessageID: "msg-1", Message: messagePtr(model.TextMessage(model.ModelRole, "done"))},
		{Kind: agent.EventStepFinished, RunID: "run-1", Step: 2},
		{Kind: agent.EventRunFinished, RunID: "run-1"},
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
		case "TEXT_MESSAGE_START":
			if openID != "" {
				t.Fatalf("opened nested TEXT_MESSAGE_START while %q still open", openID)
			}
			openID = p["messageId"].(string)
			starts = append(starts, openID)
		case "TEXT_MESSAGE_CONTENT":
			if p["messageId"].(string) != openID {
				t.Fatalf("TEXT_MESSAGE_CONTENT messageId = %q, open = %q", p["messageId"], openID)
			}
		case "TEXT_MESSAGE_END":
			if p["messageId"].(string) != openID {
				t.Fatalf("TEXT_MESSAGE_END messageId = %q, open = %q", p["messageId"], openID)
			}
			ends = append(ends, openID)
			openID = ""
		case "TOOL_CALL_START", "STEP_FINISHED", "RUN_FINISHED", "RUN_ERROR":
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
		t.Fatalf("colliding text messageIds across steps: %#v", starts)
	}
}

func TestEncoderClosesOpenTextOnFailureAndCancel_BUG_37(t *testing.T) {
	for _, terminal := range []agent.EventKind{agent.EventRunFailed, agent.EventRunCanceled, agent.EventRunFinished} {
		t.Run(string(terminal), func(t *testing.T) {
			enc := NewEncoder()
			_ = enc.Encode(agent.Event{Kind: agent.EventTextDelta, RunID: "run-1", MessageID: "m1", TextDelta: "partial"})
			out := enc.Encode(agent.Event{Kind: terminal, RunID: "run-1", Error: "stopped"})
			if len(out) != 2 {
				t.Fatalf("len(out) = %d (%#v), want 2 (TEXT_MESSAGE_END + terminal)", len(out), out)
			}
			if out[0]["type"] != "TEXT_MESSAGE_END" || out[0]["text"] != "partial" {
				t.Fatalf("out[0] = %#v, want TEXT_MESSAGE_END with partial text", out[0])
			}
		})
	}
}

func TestEncoderRedactsSecrets_BUG_30(t *testing.T) {
	redact.Default().Reset()
	t.Cleanup(func() { redact.Default().Reset() })

	const secretVal = "SUPER_SECRET_AGUI_ENC_777"
	enc := NewEncoder()
	events := []agent.Event{
		{
			Kind:      agent.EventToolCallStarted,
			RunID:     "run-1",
			MessageID: "msg-1",
			ToolCall:  &tool.Call{ID: "c1", Name: "secret_set", Args: map[string]any{"name": "k", "value": secretVal}},
		},
		{
			Kind:      agent.EventToolCallCompleted,
			RunID:     "run-1",
			MessageID: "msg-1",
			ToolCall:  &tool.Call{ID: "c1", Name: "secret_set"},
			ToolResult: &tool.Result{
				CallID:  "c1",
				Name:    "secret_set",
				Parts:   []tool.ContentPart{tool.TextPart("saved " + secretVal)},
				Details: &tool.WriteResultDetails{Diff: "+ " + secretVal},
			},
		},
		{Kind: agent.EventReasoningDelta, RunID: "run-1", MessageID: "r1", TextDelta: "thinking " + secretVal},
		{Kind: agent.EventTextDelta, RunID: "run-1", MessageID: "msg-1", TextDelta: "text " + secretVal},
		{Kind: agent.EventMessageCompleted, RunID: "run-1", MessageID: "msg-1", Message: messagePtr(model.TextMessage(model.ModelRole, "text "+secretVal))},
		{Kind: agent.EventRunFailed, RunID: "run-1", Error: "err " + secretVal},
	}

	var sawPlaceholder bool
	for _, ev := range events {
		for _, payload := range enc.Encode(ev) {
			raw, _ := json.Marshal(payload)
			if strings.Contains(string(raw), secretVal) {
				t.Fatalf("encoded AG-UI payload leaked secret: %s", string(raw))
			}
			if strings.Contains(string(raw), redact.Placeholder) {
				sawPlaceholder = true
			}
		}
	}
	if !sawPlaceholder {
		t.Fatal("expected redacted placeholder in encoded output")
	}
}

func messagePtr(message model.Message) *model.Message {
	return &message
}

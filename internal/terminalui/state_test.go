package terminalui

import (
	"strings"
	"testing"
	"unicode/utf8"

	"fritz/internal/agent"
	"fritz/internal/model"
	"fritz/internal/tool"
)

func TestStateApplyReasoningAndAssistantText(t *testing.T) {
	state := NewState()
	state = state.AddUserPrompt("hi")
	state = state.Apply(agent.Event{Kind: agent.EventReasoningStarted, MessageID: "r1"})
	state = state.Apply(agent.Event{Kind: agent.EventReasoningDelta, MessageID: "r1", TextDelta: "plan "})
	state = state.Apply(agent.Event{Kind: agent.EventReasoningDelta, MessageID: "r1", TextDelta: "more"})
	state = state.Apply(agent.Event{Kind: agent.EventReasoningCompleted, MessageID: "r1"})
	state = state.Apply(agent.Event{Kind: agent.EventTextDelta, MessageID: "a1", TextDelta: "hello"})
	state = state.Apply(agent.Event{Kind: agent.EventMessageCompleted, MessageID: "a1"})

	if len(state.Items) != 3 {
		t.Fatalf("Items = %#v", state.Items)
	}
	if state.Items[1].Kind != ItemReasoning || state.Items[1].Text != "plan more" {
		t.Fatalf("reasoning item = %#v", state.Items[1])
	}
	if state.Items[2].Kind != ItemAssistant || state.Items[2].Text != "hello" {
		t.Fatalf("assistant item = %#v", state.Items[2])
	}
}

func TestAddUserPromptWithImages(t *testing.T) {
	state := NewState()
	state = state.AddUserPromptWithImages("look", []tool.ContentPart{
		tool.ImagePart("image/png", "Zm9v"),
	})
	if len(state.Items) != 1 {
		t.Fatalf("Items = %#v", state.Items)
	}
	if !strings.Contains(state.Items[0].Text, "[Image #1] image/png") {
		t.Fatalf("item = %#v", state.Items[0])
	}
}

func TestStateApplyToolPreview(t *testing.T) {
	state := NewState()
	state = state.Apply(agent.Event{
		Kind:      agent.EventToolCallStarted,
		MessageID: "t1",
		ToolCall:  &tool.Call{Name: "read", Args: map[string]any{"path": "README.md"}},
	})
	state = state.Apply(agent.Event{
		Kind:      agent.EventToolCallCompleted,
		MessageID: "t1",
		ToolCall:  &tool.Call{Name: "read", Args: map[string]any{"path": "README.md"}},
		ToolResult: &tool.Result{
			Name:  "read",
			Parts: []tool.ContentPart{tool.TextPart(strings.Repeat("x", 400))},
		},
	})

	if len(state.Items) != 1 {
		t.Fatalf("Items = %#v", state.Items)
	}
	if state.Items[0].Kind != ItemTool {
		t.Fatalf("tool item = %#v", state.Items[0])
	}
	if len(state.Items[0].Preview) == 0 || len(state.Items[0].Preview) >= 400 {
		t.Fatalf("preview = %q", state.Items[0].Preview)
	}
	if state.Items[0].PreviewIsDiff {
		t.Fatalf("PreviewIsDiff = true")
	}
}

func TestStateApplyEditToolUsesDiffPreview(t *testing.T) {
	state := NewState()
	state = state.Apply(agent.Event{
		Kind:      agent.EventToolCallCompleted,
		MessageID: "t1",
		ToolCall:  &tool.Call{Name: "edit", Args: map[string]any{"path": "README.md"}},
		ToolResult: &tool.Result{
			Name:    "edit",
			Parts:   []tool.ContentPart{tool.TextPart("Successfully replaced 1 block(s) in README.md.")},
			Details: tool.EditResultDetails{Diff: " old\n-before\n+after"},
		},
	})

	if got := state.Items[0].Preview; got != "old\n-before\n+after" {
		t.Fatalf("preview = %q", got)
	}
	if !state.Items[0].PreviewIsDiff {
		t.Fatal("PreviewIsDiff = false")
	}
}

func TestStateApplyWriteToolUsesDiffPreview(t *testing.T) {
	state := NewState()
	state = state.Apply(agent.Event{
		Kind:      agent.EventToolCallCompleted,
		MessageID: "t1",
		ToolCall:  &tool.Call{Name: "write", Args: map[string]any{"path": "README.md"}},
		ToolResult: &tool.Result{
			Name:    "write",
			Parts:   []tool.ContentPart{tool.TextPart("Successfully wrote 5 bytes to README.md.")},
			Details: tool.WriteResultDetails{Diff: " new\n+after"},
		},
	})

	if got := state.Items[0].Preview; got != "new\n+after" {
		t.Fatalf("preview = %q", got)
	}
	if !state.Items[0].PreviewIsDiff {
		t.Fatal("PreviewIsDiff = false")
	}
}

func TestRenderToolTitleHidesEditEdits(t *testing.T) {
	title := renderToolTitle(&tool.Call{
		Name: "edit",
		Args: map[string]any{
			"path":  "README.md",
			"edits": []any{map[string]any{"oldText": "a", "newText": "b"}},
		},
	})
	if strings.Contains(title, "edits=") {
		t.Fatalf("title = %q", title)
	}
	if !strings.Contains(title, "path=") {
		t.Fatalf("title = %q", title)
	}
}

func TestRenderToolTitleHidesWriteContent(t *testing.T) {
	title := renderToolTitle(&tool.Call{
		Name: "write",
		Args: map[string]any{
			"path":    "README.md",
			"content": "hello",
		},
	})
	if strings.Contains(title, "content=") {
		t.Fatalf("title = %q", title)
	}
	if !strings.Contains(title, "path=") {
		t.Fatalf("title = %q", title)
	}
}

func TestRenderItemWrapsLongAssistantText(t *testing.T) {
	rendered := renderItem(Item{
		Kind: ItemAssistant,
		Text: "this is a fairly long line that should wrap in the viewport instead of staying on one endless line",
	}, 24)

	if !strings.Contains(rendered, "\n") {
		t.Fatalf("rendered = %q", rendered)
	}
}

func TestRenderItemWrapsToolPreview(t *testing.T) {
	rendered := renderItem(Item{
		Kind:    ItemTool,
		Title:   "read path=\"README.md\"",
		Preview: "this is a very long preview that should wrap to fit the viewport width cleanly",
	}, 28)

	if !strings.Contains(rendered, "\n") {
		t.Fatalf("rendered = %q", rendered)
	}
}

func TestStateApplyMultiStepToolOrderingSameMessageID(t *testing.T) {
	state := NewState()
	const msgID = "run-1-assistant"

	state = state.Apply(agent.Event{
		Kind:      agent.EventTextDelta,
		MessageID: msgID,
		TextDelta: "checking...",
	})
	state = state.Apply(agent.Event{
		Kind:      agent.EventToolCallStarted,
		MessageID: msgID,
		ToolCall:  &tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}},
	})
	state = state.Apply(agent.Event{
		Kind:       agent.EventToolCallCompleted,
		MessageID:  msgID,
		ToolCall:   &tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}},
		ToolResult: &tool.Result{Name: "read", Parts: []tool.ContentPart{tool.TextPart("ok")}},
	})
	state = state.Apply(agent.Event{
		Kind:      agent.EventStepFinished,
		MessageID: msgID,
	})
	state = state.Apply(agent.Event{
		Kind:      agent.EventTextDelta,
		MessageID: msgID,
		TextDelta: "done",
	})
	state = state.Apply(agent.Event{
		Kind:      agent.EventMessageCompleted,
		MessageID: msgID,
	})

	if len(state.Items) != 3 {
		t.Fatalf("len(Items) = %d, want 3: %#v", len(state.Items), state.Items)
	}
	if state.Items[0].Kind != ItemAssistant || state.Items[0].Text != "checking..." {
		t.Fatalf("Items[0] = %#v, want assistant 'checking...'", state.Items[0])
	}
	if state.Items[1].Kind != ItemTool {
		t.Fatalf("Items[1] = %#v, want tool", state.Items[1])
	}
	if state.Items[2].Kind != ItemAssistant || state.Items[2].Text != "done" || !state.Items[2].Done {
		t.Fatalf("Items[2] = %#v, want done assistant 'done'", state.Items[2])
	}
}

func TestStateApplyNonStreamedMessageCompletedAfterTool(t *testing.T) {
	state := NewState()
	const msgID = "run-1-assistant"
	step1 := model.TextMessage(model.ModelRole, "step one")
	step2 := model.TextMessage(model.ModelRole, "step two")

	state = state.Apply(agent.Event{
		Kind:      agent.EventMessageCompleted,
		MessageID: msgID,
		Message:   &step1,
	})
	state = state.Apply(agent.Event{
		Kind:     agent.EventToolCallCompleted,
		ToolCall: &tool.Call{ID: "call-1", Name: "ls"},
	})
	state = state.Apply(agent.Event{
		Kind:      agent.EventMessageCompleted,
		MessageID: msgID,
		Message:   &step2,
	})

	if len(state.Items) != 3 {
		t.Fatalf("len(Items) = %d, want 3: %#v", len(state.Items), state.Items)
	}
	if state.Items[0].Text != "step one" || state.Items[1].Kind != ItemTool || state.Items[2].Text != "step two" {
		t.Fatalf("Items = %#v", state.Items)
	}
}

func TestStateApplyNilToolCallDoesNotPanic(t *testing.T) {
	state := NewState()
	state = state.Apply(agent.Event{
		ID:   "evt-1",
		Kind: agent.EventToolCallStarted,
	})
	state = state.Apply(agent.Event{
		ID:         "evt-1",
		Kind:       agent.EventToolCallCompleted,
		ToolResult: &tool.Result{Name: "read", Parts: []tool.ContentPart{tool.TextPart("ok")}},
	})
	if len(state.Items) != 1 || state.Items[0].Kind != ItemTool {
		t.Fatalf("Items = %#v", state.Items)
	}
}

func TestPreviewToolResultTruncatesUTF8ByRune(t *testing.T) {
	// 200 multi-byte runes (3 bytes each = 600 bytes)
	raw := strings.Repeat("語", 200)
	preview, isDiff := previewToolResult(tool.Result{
		Name:  "read",
		Parts: []tool.ContentPart{tool.TextPart(raw)},
	})
	if isDiff {
		t.Fatal("expected isDiff=false")
	}
	if !utf8.ValidString(preview) {
		t.Fatalf("preview is invalid UTF-8: %q", preview)
	}
	if got := len([]rune(preview)); got != 163 {
		t.Fatalf("rune len = %d, want 163 (160 + '...')", got)
	}
}

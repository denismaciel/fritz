package model

import (
	"context"
	"strings"
	"testing"

	"fritz/internal/tool"
)

func TestGenerateFuncImplementsGateway(t *testing.T) {
	gateway := GenerateFunc(func(_ context.Context, req Request) (Response, error) {
		return Response{Text: req.Messages[0].Text()}, nil
	})

	resp, err := gateway.Generate(context.Background(), Request{
		Messages: []Message{TextMessage(UserRole, "hi")},
		ModelID:  "m",
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if resp.Text != "hi" {
		t.Fatalf("Response.Text = %q", resp.Text)
	}
}

func TestStreamGenerateFuncImplementsGateway(t *testing.T) {
	var chunks []string
	var reasoning []string

	gateway := StreamGenerateFunc(func(_ context.Context, req Request, emit func(StreamEvent) error) (Response, error) {
		_ = emit(StreamEvent{ReasoningDelta: "thinking"})
		_ = emit(StreamEvent{TextDelta: "he"})
		_ = emit(StreamEvent{TextDelta: "llo"})
		return Response{Text: req.Messages[0].Text()}, nil
	})

	resp, err := gateway.StreamGenerate(context.Background(), Request{
		Messages: []Message{TextMessage(UserRole, "hello")},
	}, func(event StreamEvent) error {
		if event.TextDelta != "" {
			chunks = append(chunks, event.TextDelta)
		}
		if event.ReasoningDelta != "" {
			reasoning = append(reasoning, event.ReasoningDelta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamGenerate() error = %v", err)
	}
	if resp.Text != "hello" {
		t.Fatalf("Response.Text = %q", resp.Text)
	}
	if len(chunks) != 2 || chunks[0] != "he" || chunks[1] != "llo" {
		t.Fatalf("chunks = %#v", chunks)
	}
	if len(reasoning) != 1 || reasoning[0] != "thinking" {
		t.Fatalf("reasoning = %#v", reasoning)
	}
}

func TestEstimateRequestTokensIncludesPromptMessagesAndTools(t *testing.T) {
	req := Request{
		SystemPrompt: "system",
		Messages: []Message{
			TextMessage(UserRole, "hello"),
			{
				Role:  ModelRole,
				Parts: []Part{{ToolCall: &tool.Call{ID: "1", Name: "read", Args: map[string]any{"path": "README.md"}}}},
			},
		},
		Tools: []tool.Definition{{Name: "read", Description: "Read file"}},
	}
	if got := EstimateRequestTokens(req); got <= 0 {
		t.Fatalf("EstimateRequestTokens() = %d", got)
	}
}

func TestEstimateMessageTokensUsesBoundedImageEstimate(t *testing.T) {
	hugeBase64 := strings.Repeat("A", 1_000_000)

	msg := MessageWithImages(UserRole, "describe this", []tool.ContentPart{
		tool.ImagePart("image/png", hugeBase64),
	})
	got := EstimateMessageTokens(msg)
	want := ApproxTokenCount("describe this") + ApproxImageTokens
	if got != want {
		t.Fatalf("EstimateMessageTokens(image msg) = %d, want %d (must not count base64 bytes)", got, want)
	}

	toolMsg := Message{
		Role: UserRole,
		Parts: []Part{{
			ToolResult: &tool.Result{
				CallID: "call-img",
				Name:   "read",
				Parts: []tool.ContentPart{
					tool.TextPart("loaded image"),
					tool.ImagePart("image/png", hugeBase64),
				},
			},
		}},
	}
	toolTokens := EstimateMessageTokens(toolMsg)
	if toolTokens < ApproxImageTokens || toolTokens > ApproxImageTokens+100 {
		t.Fatalf("EstimateMessageTokens(tool image msg) = %d, want bounded near %d", toolTokens, ApproxImageTokens)
	}
}

func TestResponseUsageIsOptional(t *testing.T) {
	var zero Response
	if zero.Usage != nil {
		t.Fatalf("zero Response.Usage = %#v, want nil", zero.Usage)
	}
	resp := Response{
		Text: "ok",
		Usage: &Usage{
			InputTokens:       100,
			OutputTokens:      25,
			ReasoningTokens:   10,
			CachedInputTokens: 40,
		},
	}
	if resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 25 || resp.Usage.ReasoningTokens != 10 || resp.Usage.CachedInputTokens != 40 {
		t.Fatalf("Response.Usage = %#v", resp.Usage)
	}
}

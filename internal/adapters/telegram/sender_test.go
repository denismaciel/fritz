package telegram

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"fritz/internal/heartbeat"
)

func TestSenderSendsMessage(t *testing.T) {
	client := &fakeClient{}
	sender := NewSender(client)
	err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "42"}, "hi")
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if len(client.sent) != 1 || client.sent[0].ChatID != 42 || client.sent[0].Text != "hi" || client.sent[0].ParseMode != "HTML" {
		t.Fatalf("sent = %#v", client.sent)
	}
}

func TestSenderChunksLongProactiveUTF8Messages(t *testing.T) {
	client := &fakeClient{}
	sender := NewSender(client)
	text := strings.Repeat("🔥 café 日本語 ", 500) // > 5000 runes, multi-byte UTF-8

	if err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "42", TargetKey: "telegram:dm:7"}, text); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if len(client.sent) < 2 {
		t.Fatalf("expected chunked proactive send, got %d messages", len(client.sent))
	}
	for i, req := range client.sent {
		if req.ChatID != 42 {
			t.Fatalf("sent[%d].ChatID = %d", i, req.ChatID)
		}
		if !utf8.ValidString(req.Text) {
			t.Fatalf("sent[%d].Text has invalid UTF-8", i)
		}
		if len([]rune(req.Text)) > telegramMaxMessageRunes {
			t.Fatalf("sent[%d] exceeds %d runes: %d", i, telegramMaxMessageRunes, len([]rune(req.Text)))
		}
	}
}

func TestSenderFallsBackToPlainTextOnHTMLRejection(t *testing.T) {
	client := &fakeClient{
		sendErrFn: func(req SendMessageRequest) error {
			if req.ParseMode == "HTML" {
				return &APIError{
					Method:      "sendMessage",
					StatusCode:  400,
					ErrorCode:   400,
					Description: "Bad Request: can't parse entities: unsupported start tag",
				}
			}
			return nil
		},
	}
	sender := NewSender(client)

	if err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "42"}, "**hello** world"); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if len(client.sent) != 2 {
		t.Fatalf("expected HTML attempt + plain fallback, got %#v", client.sent)
	}
	if client.sent[0].ParseMode != "HTML" || client.sent[1].ParseMode != "" || client.sent[1].Text != "**hello** world" {
		t.Fatalf("sent = %#v", client.sent)
	}
}

func TestSenderDoesNotFallbackOnNonHTMLErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "network error", err: errors.New("connection reset")},
		{name: "chat not found", err: &APIError{Method: "sendMessage", StatusCode: 400, ErrorCode: 400, Description: "Bad Request: chat not found"}},
		{name: "rate limited", err: &APIError{Method: "sendMessage", StatusCode: 429, ErrorCode: 429, Description: "Too Many Requests"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeClient{
				sendErrFn: func(SendMessageRequest) error { return tc.err },
			}
			sender := NewSender(client)
			if err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "42"}, "hello"); err == nil {
				t.Fatal("expected error")
			}
			if len(client.sent) != 1 {
				t.Fatalf("expected single attempt without fallback, got %d", len(client.sent))
			}
		})
	}
}

func TestSplitTelegramMarkdownPreservesFencedCodeBlocksAcrossChunks(t *testing.T) {
	var code strings.Builder
	code.WriteString("Intro paragraph.\n\n```go\n")
	for i := 0; i < 40; i++ {
		code.WriteString("fmt.Println(\"line_with_underscores_and_<angles>\")\n")
	}
	code.WriteString("```\n\nOutro paragraph.")

	chunks := splitTelegramMarkdown(code.String(), 400)
	if len(chunks) < 3 {
		t.Fatalf("expected at least 3 chunks, got %d", len(chunks))
	}
	for i, chunk := range chunks {
		if updateFenceState(chunk, nil) != nil {
			t.Fatalf("chunk %d left an unclosed fence:\n%s", i, chunk)
		}
		rendered := markdownToTelegramHTML(chunk)
		if !strings.Contains(rendered, "<pre>go\n") {
			t.Fatalf("chunk %d missing <pre>go code block:\n%s", i, rendered)
		}
		if strings.Contains(rendered, "&amp;lt;") {
			t.Fatalf("chunk %d double-escaped HTML:\n%s", i, rendered)
		}
	}
}

func TestSenderConcurrentSendRace(t *testing.T) {
	client := &fakeClient{}
	sender := NewSender(client)

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "42"}, strings.Repeat("hello ", 800)); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Send() error = %v", err)
	}
}

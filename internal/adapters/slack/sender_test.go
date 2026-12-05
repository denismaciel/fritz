package slack

import (
	"context"
	"errors"
	"strings"
	"testing"

	"fritz/internal/heartbeat"
)

func TestSenderSendPassesThreadTSAndRendersMarkdown(t *testing.T) {
	client := &fakeClient{}
	sender := NewSender(client)

	wake := heartbeat.Wake{
		TargetKey: "slack:thread:T1:C123:1700000000.123456",
		Channel:   "slack",
		ChatID:    "C123",
		ThreadTS:  "1700000000.123456",
	}
	if err := sender.Send(context.Background(), wake, "**Reminder**: check CI"); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if len(client.posts) != 1 {
		t.Fatalf("posts = %#v, want 1", client.posts)
	}
	post := client.posts[0]
	if post.Channel != "C123" {
		t.Errorf("Channel = %q, want C123", post.Channel)
	}
	if post.ThreadTS != "1700000000.123456" {
		t.Errorf("ThreadTS = %q, want 1700000000.123456", post.ThreadTS)
	}
	if post.Text != "*Reminder*: check CI" {
		t.Errorf("Text = %q, want *Reminder*: check CI", post.Text)
	}
	if len(post.Blocks) == 0 {
		t.Errorf("expected non-empty Blocks on proactive Slack message")
	}
}

func TestSenderSendWithoutThreadTSAndLongChunks(t *testing.T) {
	client := &fakeClient{}
	sender := NewSender(client)

	// Top-level channel/DM wake without ThreadTS.
	if err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "D999"}, "Ping"); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if len(client.posts) != 1 || client.posts[0].Channel != "D999" || client.posts[0].ThreadTS != "" {
		t.Fatalf("posts = %#v", client.posts)
	}

	// Blank text is a no-op.
	if err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "D999"}, "   "); err != nil {
		t.Fatalf("Send(blank) error = %v", err)
	}
	if len(client.posts) != 1 {
		t.Fatalf("blank text should not post: %#v", client.posts)
	}

	// Missing ChatID returns error.
	if err := sender.Send(context.Background(), heartbeat.Wake{}, "hello"); err == nil {
		t.Fatalf("expected error for empty ChatID")
	}

	// Propagates PostMessage error.
	client.postErr = errors.New("slack down")
	if err := sender.Send(context.Background(), heartbeat.Wake{ChatID: "C1", ThreadTS: "1.1"}, "hello"); err == nil || !strings.Contains(err.Error(), "slack down") {
		t.Fatalf("err = %v, want slack down", err)
	}
}

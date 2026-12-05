package slack

import (
	"context"
	"fmt"
	"strings"

	"fritz/internal/heartbeat"
)

type Sender struct {
	client Client
}

func NewSender(client Client) *Sender {
	return &Sender{client: client}
}

func (s *Sender) Send(ctx context.Context, wake heartbeat.Wake, text string) error {
	channel := strings.TrimSpace(wake.ChatID)
	if channel == "" {
		return fmt.Errorf("slack wake chat id missing")
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	threadTS := strings.TrimSpace(wake.ThreadTS)
	for _, rendered := range markdownToSlackMessages(trimmed) {
		if err := s.client.PostMessage(ctx, PostMessageRequest{
			Channel:  channel,
			ThreadTS: threadTS,
			Text:     rendered.Text,
			Blocks:   rendered.Blocks,
		}); err != nil {
			return err
		}
	}
	return nil
}

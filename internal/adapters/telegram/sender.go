package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"fritz/internal/heartbeat"
	"fritz/internal/logx"
)

type Sender struct {
	client Client
}

func NewSender(client Client) *Sender {
	return &Sender{client: client}
}

func (s *Sender) Send(ctx context.Context, wake heartbeat.Wake, text string) error {
	chatID, err := strconv.ParseInt(strings.TrimSpace(wake.ChatID), 10, 64)
	if err != nil {
		logger := logx.Component("heartbeat")
		logger.Error().Err(err).Str("event", "heartbeat.send.invalid_chat").Str("chat_id", wake.ChatID).Msg("")
		return fmt.Errorf("invalid telegram chat id %q", wake.ChatID)
	}
	logger := logx.Component("heartbeat")
	logger.Info().
		Str("event", "heartbeat.send.start").
		Str("target_key", wake.TargetKey).
		Str("chat_id", wake.ChatID).
		Int("text_len", len(strings.TrimSpace(text))).
		Msg("")
	err = sendTelegramMarkdown(ctx, s.client, chatID, text)
	if err != nil {
		logger.Error().Err(err).Str("event", "heartbeat.send.error").Str("target_key", wake.TargetKey).Msg("")
		return err
	}
	logger.Info().Str("event", "heartbeat.send.ok").Str("target_key", wake.TargetKey).Msg("")
	return nil
}

func sendTelegramMarkdown(ctx context.Context, client Client, chatID int64, text string) error {
	for _, chunk := range splitTelegramMarkdown(text, telegramReplyChunkRunes) {
		rendered := markdownToTelegramHTML(chunk)
		if len([]rune(rendered)) <= telegramMaxMessageRunes {
			err := client.SendMessage(ctx, SendMessageRequest{
				ChatID:    chatID,
				Text:      rendered,
				ParseMode: "HTML",
			})
			if err == nil {
				continue
			}
			if ctx.Err() != nil || !isTelegramHTMLFallbackError(err) {
				return err
			}
		}
		for _, plain := range splitTelegramText(chunk, telegramPlainChunkRunes) {
			if err := client.SendMessage(ctx, SendMessageRequest{
				ChatID: chatID,
				Text:   plain,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func isTelegramHTMLFallbackError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.effectiveCode() != http.StatusBadRequest {
			return false
		}
		lower := strings.ToLower(apiErr.Description)
		if strings.Contains(lower, "chat not found") ||
			strings.Contains(lower, "chat_id") ||
			strings.Contains(lower, "blocked") {
			return false
		}
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "parse entities") ||
		strings.Contains(lower, "can't find end") ||
		strings.Contains(lower, "unsupported start tag") ||
		strings.Contains(lower, "message is too long")
}

type markdownFence struct {
	marker byte
	count  int
	header string
}

func parseFenceLine(line string) (marker byte, count int, rest string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	return ch, n, strings.TrimSpace(trimmed[n:]), true
}

func updateFenceState(chunk string, current *markdownFence) *markdownFence {
	state := current
	for _, line := range strings.Split(chunk, "\n") {
		marker, count, rest, ok := parseFenceLine(line)
		if !ok {
			continue
		}
		if state == nil {
			if marker == '`' && strings.ContainsRune(rest, '`') {
				continue
			}
			header := strings.Repeat(string(marker), count)
			if rest != "" {
				header += rest
			}
			state = &markdownFence{
				marker: marker,
				count:  count,
				header: header,
			}
			continue
		}
		if marker == state.marker && count >= state.count && rest == "" {
			state = nil
		}
	}
	return state
}

func isOnlyClosingFence(text string, open *markdownFence) bool {
	if open == nil {
		return false
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.Contains(trimmed, "\n") {
		return false
	}
	marker, count, rest, ok := parseFenceLine(trimmed)
	return ok && marker == open.marker && count >= open.count && rest == ""
}

func splitTelegramMarkdown(text string, limit int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return []string{""}
	}
	if limit <= 0 {
		limit = telegramReplyChunkRunes
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return []string{text}
	}

	var chunks []string
	for len(runes) > 0 {
		if len(runes) <= limit {
			if trimmed := strings.TrimSpace(string(runes)); trimmed != "" {
				chunks = append(chunks, trimmed)
			}
			break
		}
		cut := telegramChunkCut(runes, limit)
		part := strings.TrimRight(string(runes[:cut]), " \t\n")
		rest := strings.TrimLeft(string(runes[cut:]), "\n")
		openFence := updateFenceState(part, nil)
		if openFence != nil {
			closing := strings.Repeat(string(openFence.marker), openFence.count)
			if trimmedPart := strings.TrimSpace(part); trimmedPart != "" {
				chunks = append(chunks, trimmedPart+"\n"+closing)
			}
			if strings.TrimSpace(rest) == "" || isOnlyClosingFence(rest, openFence) {
				break
			}
			reopenPrefix := openFence.header + "\n"
			if len([]rune(reopenPrefix)) < cut {
				runes = []rune(reopenPrefix + rest)
			} else {
				runes = []rune(strings.TrimSpace(rest))
			}
			continue
		}
		if trimmedPart := strings.TrimSpace(part); trimmedPart != "" {
			chunks = append(chunks, trimmedPart)
		}
		runes = []rune(strings.TrimSpace(rest))
	}
	if len(chunks) == 0 {
		return []string{""}
	}
	return chunks
}

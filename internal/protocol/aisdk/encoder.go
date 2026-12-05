package aisdk

import (
	"fmt"
	"io"
	"strings"

	"fritz/internal/agent"
	"fritz/internal/protocol/sse"
	"fritz/internal/redact"
	"fritz/internal/tool"
)

type Encoder struct {
	textStarted bool
	textID      string
	textSeq     int
	usedTextIDs map[string]struct{}
}

func NewEncoder() *Encoder {
	return &Encoder{}
}

func (e *Encoder) Encode(event agent.Event) []map[string]any {
	switch event.Kind {
	case agent.EventRunStarted:
		return []map[string]any{{
			"type":      "start",
			"messageId": event.MessageID,
		}}
	case agent.EventStepStarted:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type": "start-step",
		})
	case agent.EventReasoningStarted:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type": "reasoning-start",
			"id":   event.MessageID,
		})
	case agent.EventReasoningDelta:
		return []map[string]any{{
			"type":  "reasoning-delta",
			"id":    event.MessageID,
			"delta": redact.String(event.TextDelta),
		}}
	case agent.EventReasoningCompleted:
		return []map[string]any{{
			"type": "reasoning-end",
			"id":   event.MessageID,
		}}
	case agent.EventTextDelta:
		delta := redact.String(event.TextDelta)
		out := make([]map[string]any, 0, 2)
		if !e.textStarted {
			e.textID = e.nextTextID(event.MessageID)
			out = append(out, map[string]any{
				"type": "text-start",
				"id":   e.textID,
			})
			e.textStarted = true
		}
		out = append(out, map[string]any{
			"type":  "text-delta",
			"id":    e.textID,
			"delta": delta,
		})
		return out
	case agent.EventMessageCompleted:
		text := ""
		if event.Message != nil {
			text = redact.String(event.Message.Text())
		}
		out := make([]map[string]any, 0, 3)
		textID := e.textID
		if !e.textStarted {
			textID = e.nextTextID(event.MessageID)
			out = append(out, map[string]any{
				"type": "text-start",
				"id":   textID,
			})
			if text != "" {
				out = append(out, map[string]any{
					"type":  "text-delta",
					"id":    textID,
					"delta": text,
				})
			}
		}
		out = append(out, map[string]any{
			"type": "text-end",
			"id":   textID,
		})
		e.textStarted = false
		e.textID = ""
		return out
	case agent.EventToolCallStarted:
		out := e.closeOpenText()
		if event.ToolCall == nil {
			return out
		}
		return append(out, map[string]any{
			"type":       "tool-input-available",
			"toolCallId": event.ToolCall.ID,
			"toolName":   event.ToolCall.Name,
			"input":      redact.ToolArgs(event.ToolCall.Name, event.ToolCall.Args),
		})
	case agent.EventToolCallCompleted:
		out := e.closeOpenText()
		if event.ToolCall == nil {
			return out
		}
		return append(out, map[string]any{
			"type":       "tool-output-available",
			"toolCallId": event.ToolCall.ID,
			"output":     toolResultOutput(event.ToolResult),
		})
	case agent.EventStepFinished:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type": "finish-step",
		})
	case agent.EventRunFinished:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type": "finish",
		})
	case agent.EventRunFailed:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type":      "error",
			"errorText": redact.String(event.Error),
		})
	case agent.EventRunCanceled:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type":   "abort",
			"reason": redact.String(event.Error),
		})
	default:
		return nil
	}
}

func (e *Encoder) WriteEvent(w io.Writer, event agent.Event) error {
	for _, payload := range e.Encode(event) {
		if err := sse.WriteJSON(w, payload); err != nil {
			return err
		}
	}
	return nil
}

func (e *Encoder) closeOpenText() []map[string]any {
	if !e.textStarted {
		return nil
	}
	payload := map[string]any{
		"type": "text-end",
		"id":   e.textID,
	}
	e.textStarted = false
	e.textID = ""
	return []map[string]any{payload}
}

func (e *Encoder) nextTextID(raw string) string {
	if e.usedTextIDs == nil {
		e.usedTextIDs = make(map[string]struct{})
	}
	base := strings.TrimSpace(raw)
	if base == "" {
		base = "msg"
	}
	first := base + "-text"
	if _, used := e.usedTextIDs[first]; !used {
		e.usedTextIDs[first] = struct{}{}
		return first
	}
	if e.textSeq < 2 {
		e.textSeq = 2
	}
	for {
		candidate := fmt.Sprintf("%s-text-%d", base, e.textSeq)
		e.textSeq++
		if _, used := e.usedTextIDs[candidate]; !used {
			e.usedTextIDs[candidate] = struct{}{}
			return candidate
		}
	}
}

func toolResultOutput(result *tool.Result) any {
	if result == nil {
		return nil
	}
	output := map[string]any{
		"name":    result.Name,
		"isError": result.IsError,
	}
	if text := redact.String(result.Text()); text != "" {
		output["text"] = text
	}
	if result.Details != nil {
		output["details"] = scrubToolDetails(result.Details)
	}
	return output
}

func scrubToolDetails(details any) any {
	switch d := details.(type) {
	case tool.EditResultDetails:
		d.Diff = redact.String(d.Diff)
		return d
	case *tool.EditResultDetails:
		if d == nil {
			return nil
		}
		cp := *d
		cp.Diff = redact.String(cp.Diff)
		return &cp
	case tool.WriteResultDetails:
		d.Diff = redact.String(d.Diff)
		return d
	case *tool.WriteResultDetails:
		if d == nil {
			return nil
		}
		cp := *d
		cp.Diff = redact.String(cp.Diff)
		return &cp
	default:
		return redact.Default().ScrubValue(details)
	}
}

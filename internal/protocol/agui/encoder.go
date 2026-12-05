package agui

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
	textMsgID   string
	textBuf     strings.Builder
	textSeq     int
	usedMsgIDs  map[string]struct{}
}

func NewEncoder() *Encoder {
	return &Encoder{}
}

func (e *Encoder) Encode(event agent.Event) []map[string]any {
	switch event.Kind {
	case agent.EventRunStarted:
		return []map[string]any{{
			"type":        "RUN_STARTED",
			"runId":       event.RunID,
			"threadId":    event.Session.ID,
			"sessionPath": event.Session.Path,
			"messageId":   event.MessageID,
		}}
	case agent.EventStepStarted:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type":  "STEP_STARTED",
			"runId": event.RunID,
			"step":  event.Step,
		})
	case agent.EventReasoningStarted:
		out := e.closeOpenText()
		return append(out,
			map[string]any{
				"type":  "REASONING_START",
				"runId": event.RunID,
			},
			map[string]any{
				"type":      "REASONING_MESSAGE_START",
				"messageId": event.MessageID,
			},
		)
	case agent.EventReasoningDelta:
		return []map[string]any{{
			"type":      "REASONING_MESSAGE_CONTENT",
			"messageId": event.MessageID,
			"delta":     redact.String(event.TextDelta),
		}}
	case agent.EventReasoningCompleted:
		return []map[string]any{
			{
				"type":      "REASONING_MESSAGE_END",
				"messageId": event.MessageID,
			},
			{
				"type":  "REASONING_END",
				"runId": event.RunID,
			},
		}
	case agent.EventTextDelta:
		delta := redact.String(event.TextDelta)
		out := make([]map[string]any, 0, 2)
		if !e.textStarted {
			e.textMsgID = e.nextTextMessageID(event.MessageID)
			e.textBuf.Reset()
			out = append(out, map[string]any{
				"type":      "TEXT_MESSAGE_START",
				"messageId": e.textMsgID,
			})
			e.textStarted = true
		}
		e.textBuf.WriteString(delta)
		out = append(out, map[string]any{
			"type":      "TEXT_MESSAGE_CONTENT",
			"messageId": e.textMsgID,
			"delta":     delta,
		})
		return out
	case agent.EventMessageCompleted:
		text := ""
		if event.Message != nil {
			text = redact.String(event.Message.Text())
		} else if e.textStarted {
			text = redact.String(e.textBuf.String())
		}
		out := make([]map[string]any, 0, 3)
		msgID := e.textMsgID
		if !e.textStarted {
			msgID = e.nextTextMessageID(event.MessageID)
			out = append(out, map[string]any{
				"type":      "TEXT_MESSAGE_START",
				"messageId": msgID,
			})
			if text != "" {
				out = append(out, map[string]any{
					"type":      "TEXT_MESSAGE_CONTENT",
					"messageId": msgID,
					"delta":     text,
				})
			}
		}
		out = append(out, map[string]any{
			"type":      "TEXT_MESSAGE_END",
			"messageId": msgID,
			"text":      text,
		})
		e.textStarted = false
		e.textMsgID = ""
		e.textBuf.Reset()
		return out
	case agent.EventToolCallStarted:
		out := e.closeOpenText()
		if event.ToolCall == nil {
			return out
		}
		scrubbedArgs := redact.ToolArgs(event.ToolCall.Name, event.ToolCall.Args)
		return append(out,
			map[string]any{
				"type":       "TOOL_CALL_START",
				"toolCallId": event.ToolCall.ID,
				"toolName":   event.ToolCall.Name,
			},
			map[string]any{
				"type":       "TOOL_CALL_ARGS",
				"toolCallId": event.ToolCall.ID,
				"args":       scrubbedArgs,
			},
			map[string]any{
				"type":       "TOOL_CALL_END",
				"toolCallId": event.ToolCall.ID,
			},
		)
	case agent.EventToolCallCompleted:
		out := e.closeOpenText()
		if event.ToolCall == nil {
			return out
		}
		return append(out, map[string]any{
			"type":       "TOOL_CALL_RESULT",
			"toolCallId": event.ToolCall.ID,
			"toolName":   event.ToolCall.Name,
			"result":     scrubToolResult(event.ToolResult),
		})
	case agent.EventStepFinished:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type":  "STEP_FINISHED",
			"runId": event.RunID,
			"step":  event.Step,
		})
	case agent.EventRunFinished:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type":  "RUN_FINISHED",
			"runId": event.RunID,
		})
	case agent.EventRunFailed:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type":    "RUN_ERROR",
			"runId":   event.RunID,
			"message": redact.String(event.Error),
		})
	case agent.EventRunCanceled:
		out := e.closeOpenText()
		return append(out, map[string]any{
			"type":    "RUN_ERROR",
			"runId":   event.RunID,
			"code":    "canceled",
			"message": redact.String(event.Error),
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
		"type":      "TEXT_MESSAGE_END",
		"messageId": e.textMsgID,
		"text":      redact.String(e.textBuf.String()),
	}
	e.textStarted = false
	e.textMsgID = ""
	e.textBuf.Reset()
	return []map[string]any{payload}
}

func (e *Encoder) nextTextMessageID(raw string) string {
	if e.usedMsgIDs == nil {
		e.usedMsgIDs = make(map[string]struct{})
	}
	base := strings.TrimSpace(raw)
	if base == "" {
		base = "msg"
	}
	if _, used := e.usedMsgIDs[base]; !used {
		e.usedMsgIDs[base] = struct{}{}
		return base
	}
	if e.textSeq < 2 {
		e.textSeq = 2
	}
	for {
		candidate := fmt.Sprintf("%s-%d", base, e.textSeq)
		e.textSeq++
		if _, used := e.usedMsgIDs[candidate]; !used {
			e.usedMsgIDs[candidate] = struct{}{}
			return candidate
		}
	}
}

func scrubToolResult(result *tool.Result) *tool.Result {
	if result == nil {
		return nil
	}
	out := *result
	if len(result.Parts) > 0 {
		out.Parts = make([]tool.ContentPart, len(result.Parts))
		for i, part := range result.Parts {
			if part.Text != "" {
				part.Text = redact.String(part.Text)
			}
			out.Parts[i] = part
		}
	}
	if result.Details != nil {
		out.Details = scrubToolDetails(result.Details)
	}
	return &out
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

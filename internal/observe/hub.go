package observe

import (
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fritz/internal/engine"
	"fritz/internal/model"
	"fritz/internal/redact"
	"fritz/internal/tool"
)

type Status string

const (
	StatusRunning  Status = "running"
	StatusFinished Status = "finished"
	StatusFailed   Status = "failed"
	StatusCanceled Status = "canceled"
)

type RunInfo struct {
	ID          string            `json:"id"`
	Status      Status            `json:"status"`
	Session     engine.SessionRef `json:"session,omitempty"`
	Prompt      string            `json:"prompt,omitempty"`
	StartedAt   time.Time         `json:"startedAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	CompletedAt time.Time         `json:"completedAt,omitempty"`
}

type Hub struct {
	mu          sync.Mutex
	bufferLimit int
	keepRuns    int
	runs        map[string]*runRecord
	order       []string
}

type runRecord struct {
	info        RunInfo
	events      []engine.Event
	subscribers map[chan engine.Event]struct{}
}

func NewHub(bufferLimit int, keepRuns int) *Hub {
	if bufferLimit <= 0 {
		bufferLimit = 512
	}
	if keepRuns <= 0 {
		keepRuns = 20
	}
	return &Hub{
		bufferLimit: bufferLimit,
		keepRuns:    keepRuns,
		runs:        map[string]*runRecord{},
	}
}

func (h *Hub) StartRun(id string, prompt string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	now := time.Now().UTC()
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.runs[id]; ok {
		return
	}
	h.runs[id] = &runRecord{
		info: RunInfo{
			ID:        id,
			Status:    StatusRunning,
			Prompt:    promptSnippet(prompt),
			StartedAt: now,
			UpdatedAt: now,
		},
		subscribers: map[chan engine.Event]struct{}{},
	}
	h.order = append(h.order, id)
	h.pruneLocked()
}

func (h *Hub) Publish(event engine.Event) {
	runID := strings.TrimSpace(event.RunID)
	if runID == "" {
		return
	}
	scrubbed := scrubEvent(event)
	h.mu.Lock()
	defer h.mu.Unlock()

	record, ok := h.runs[runID]
	if !ok {
		now := time.Now().UTC()
		record = &runRecord{
			info: RunInfo{
				ID:        runID,
				Status:    StatusRunning,
				StartedAt: now,
				UpdatedAt: now,
			},
			subscribers: map[chan engine.Event]struct{}{},
		}
		h.runs[runID] = record
		h.order = append(h.order, runID)
	}
	record.info.UpdatedAt = time.Now().UTC()
	if scrubbed.Session.ID != "" || scrubbed.Session.Path != "" {
		record.info.Session = scrubbed.Session
	}
	switch scrubbed.Kind {
	case engine.EventRunFinished:
		record.info.Status = StatusFinished
		record.info.CompletedAt = record.info.UpdatedAt
	case engine.EventRunFailed:
		record.info.Status = StatusFailed
		record.info.CompletedAt = record.info.UpdatedAt
	case engine.EventRunCanceled:
		record.info.Status = StatusCanceled
		record.info.CompletedAt = record.info.UpdatedAt
	}
	record.events = append(record.events, scrubbed)
	if len(record.events) > h.bufferLimit {
		record.events = append([]engine.Event(nil), record.events[len(record.events)-h.bufferLimit:]...)
	}

	terminal := isTerminalEvent(scrubbed.Kind)
	for ch := range record.subscribers {
		if terminal {
			select {
			case ch <- scrubbed:
			default:
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- scrubbed:
				default:
				}
			}
			continue
		}
		if len(ch) < cap(ch)-1 {
			select {
			case ch <- scrubbed:
			default:
			}
		}
	}
	h.pruneLocked()
}

func (h *Hub) ListRuns() []RunInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]RunInfo, 0, len(h.runs))
	for _, record := range h.runs {
		out = append(out, record.info)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

func (h *Hub) Subscribe(runID string) (<-chan engine.Event, func(), bool) {
	runID = strings.TrimSpace(runID)
	h.mu.Lock()
	record, ok := h.runs[runID]
	if !ok {
		ch := make(chan engine.Event)
		h.mu.Unlock()
		close(ch)
		return ch, func() {}, false
	}
	replay := append([]engine.Event(nil), record.events...)
	live := record.info.Status == StatusRunning
	ch := make(chan engine.Event, len(replay)+128)
	for _, event := range replay {
		ch <- event
	}
	if live {
		record.subscribers[ch] = struct{}{}
	}
	h.mu.Unlock()

	if !live {
		close(ch)
	}

	unsubscribe := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if record, ok := h.runs[runID]; ok {
			if _, exists := record.subscribers[ch]; exists {
				delete(record.subscribers, ch)
				if len(record.subscribers) == 0 && record.info.Status != StatusRunning {
					h.pruneLocked()
				}
			}
		}
	}
	return ch, unsubscribe, true
}

func (h *Hub) FinishSubscribers(runID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	record, ok := h.runs[strings.TrimSpace(runID)]
	if !ok {
		return
	}
	if record.info.Status == StatusRunning {
		now := time.Now().UTC()
		record.info.Status = StatusFinished
		record.info.UpdatedAt = now
		record.info.CompletedAt = now
	}
	for ch := range record.subscribers {
		delete(record.subscribers, ch)
		close(ch)
	}
	h.pruneLocked()
}

func (h *Hub) pruneLocked() {
	if len(h.order) <= h.keepRuns {
		return
	}
	excess := len(h.order) - h.keepRuns
	kept := h.order[:0]
	for _, id := range h.order {
		record := h.runs[id]
		if record == nil {
			excess--
			continue
		}
		if excess <= 0 || record.info.Status == StatusRunning || len(record.subscribers) > 0 {
			kept = append(kept, id)
			continue
		}
		delete(h.runs, id)
		excess--
	}
	for i := len(kept); i < len(h.order); i++ {
		h.order[i] = ""
	}
	h.order = kept
}

func isTerminalEvent(kind engine.EventKind) bool {
	switch kind {
	case engine.EventRunFinished, engine.EventRunFailed, engine.EventRunCanceled:
		return true
	default:
		return false
	}
}

func promptSnippet(prompt string) string {
	prompt = redact.String(prompt)
	prompt = strings.Join(strings.Fields(prompt), " ")
	if len(prompt) <= 120 {
		return prompt
	}
	cut := 117
	for cut > 0 && !utf8.RuneStart(prompt[cut]) {
		cut--
	}
	return prompt[:cut] + "..."
}

func scrubEvent(event engine.Event) engine.Event {
	if event.ToolCall != nil {
		_ = redact.ToolArgs(event.ToolCall.Name, event.ToolCall.Args)
	}
	if event.Message != nil {
		for _, part := range event.Message.Parts {
			if part.ToolCall != nil {
				_ = redact.ToolArgs(part.ToolCall.Name, part.ToolCall.Args)
			}
		}
	}

	out := event
	out.TextDelta = redact.String(event.TextDelta)
	out.Error = redact.String(event.Error)
	if event.Message != nil {
		msg := scrubModelMessage(*event.Message)
		out.Message = &msg
	}
	if event.ToolCall != nil {
		tc := scrubToolCall(*event.ToolCall)
		out.ToolCall = &tc
	}
	if event.ToolResult != nil {
		tr := scrubToolResult(*event.ToolResult)
		out.ToolResult = &tr
	}
	return out
}

func scrubModelMessage(msg model.Message) model.Message {
	if len(msg.Parts) == 0 {
		return msg
	}
	parts := make([]model.Part, len(msg.Parts))
	for i, part := range msg.Parts {
		part.Text = redact.String(part.Text)
		if part.ToolCall != nil {
			tc := scrubToolCall(*part.ToolCall)
			part.ToolCall = &tc
		}
		if part.ToolResult != nil {
			tr := scrubToolResult(*part.ToolResult)
			part.ToolResult = &tr
		}
		parts[i] = part
	}
	return model.Message{Role: msg.Role, Parts: parts}
}

func scrubToolCall(call tool.Call) tool.Call {
	out := call
	out.Args = redact.ToolArgs(call.Name, call.Args)
	return out
}

func scrubToolResult(result tool.Result) tool.Result {
	out := result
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
	return out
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

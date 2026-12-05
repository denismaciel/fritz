package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fritz/internal/agent"
	"fritz/internal/chat"
	"fritz/internal/httpapi"
	"fritz/internal/model"
	"fritz/internal/terminalui"
	"fritz/internal/tool"
)

type remoteRun struct {
	localID         string
	serverRunID     string
	cancelStream    context.CancelFunc
	cancelRequested bool
	cancelSent      bool
}

type remoteTerminalRuntime struct {
	client         *http.Client
	baseURL        string
	gatewaySession string
	modelID        string
	seq            atomic.Uint64
	eventSeq       atomic.Uint64

	mu         sync.Mutex
	runs       map[string]*remoteRun
	byServerID map[string]*remoteRun
}

func newRemoteTerminalRuntime(client *http.Client, baseURL string, gatewaySession string, modelID string) *remoteTerminalRuntime {
	if client == nil {
		client = newRemoteHTTPClient()
	}
	return &remoteTerminalRuntime{
		client:         client,
		baseURL:        baseURL,
		gatewaySession: gatewaySession,
		modelID:        modelID,
		runs:           map[string]*remoteRun{},
		byServerID:     map[string]*remoteRun{},
	}
}

func (r *remoteTerminalRuntime) httpClient() *http.Client {
	if r.client != nil {
		return r.client
	}
	return newRemoteHTTPClient()
}

func (r *remoteTerminalRuntime) Submit(ctx context.Context, req agent.RunRequest) (agent.RunHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	localID := fmt.Sprintf("remote-%06d", r.seq.Add(1))
	streamCtx, cancelStream := context.WithCancel(ctx)
	run := &remoteRun{
		localID:      localID,
		cancelStream: cancelStream,
	}

	r.mu.Lock()
	if r.runs == nil {
		r.runs = map[string]*remoteRun{}
	}
	if r.byServerID == nil {
		r.byServerID = map[string]*remoteRun{}
	}
	r.runs[localID] = run
	r.mu.Unlock()

	events := make(chan agent.Event, 64)
	done := make(chan agent.RunResult, 1)

	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.runs, localID)
			if run.serverRunID != "" {
				delete(r.byServerID, run.serverRunID)
			}
			r.mu.Unlock()
			cancelStream()
			close(events)
			close(done)
		}()

		state := chat.NewState()
		currentRunID := localID
		sawTerminalError := false

		err := httpapi.StreamRunPayloads(streamCtx, r.httpClient(), r.baseURL, httpapi.RunRequest{
			Prompt:         req.Prompt,
			GatewaySession: r.gatewaySession,
		}, func(payload map[string]any) error {
			event, ok := r.aguiPayloadToAgentEvent(currentRunID, payload)
			if !ok {
				return nil
			}
			if rawRunID, _ := payload["runId"].(string); strings.TrimSpace(rawRunID) != "" {
				serverID := strings.TrimSpace(rawRunID)
				currentRunID = serverID
				event.RunID = serverID
				isTerminal := event.Kind == agent.EventRunFailed || event.Kind == agent.EventRunCanceled || event.Kind == agent.EventRunFinished
				var shouldCancel bool
				r.mu.Lock()
				if run.serverRunID != serverID {
					if run.serverRunID != "" {
						delete(r.byServerID, run.serverRunID)
					}
					run.serverRunID = serverID
					r.byServerID[serverID] = run
				}
				if run.cancelRequested && !run.cancelSent && !isTerminal {
					run.cancelSent = true
					shouldCancel = true
				}
				r.mu.Unlock()
				if shouldCancel {
					cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = httpapi.CancelRun(cancelCtx, r.httpClient(), r.baseURL, serverID)
					cancel()
				}
			}
			if event.Kind == agent.EventRunFailed || event.Kind == agent.EventRunCanceled {
				sawTerminalError = true
			}
			select {
			case events <- event:
				return nil
			case <-streamCtx.Done():
				return streamCtx.Err()
			}
		})

		if err != nil && !sawTerminalError {
			kind := agent.EventRunFailed
			if errors.Is(err, context.Canceled) {
				kind = agent.EventRunCanceled
			}
			errEvent := agent.Event{
				ID:    fmt.Sprintf("%s-%d", currentRunID, r.eventSeq.Add(1)),
				RunID: currentRunID,
				Kind:  kind,
				Error: err.Error(),
				Time:  time.Now().UTC(),
			}
			select {
			case events <- errEvent:
			default:
			}
		}

		done <- agent.RunResult{State: state, Err: err}
	}()

	return agent.RunHandle{ID: localID, Events: events, Done: done}, nil
}

func (r *remoteTerminalRuntime) Reset() {}

func (r *remoteTerminalRuntime) CancelRun(runID string) bool {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return false
	}

	var targetID string
	var cancelStream context.CancelFunc
	var alreadySent bool

	r.mu.Lock()
	run := r.runs[runID]
	if run == nil {
		run = r.byServerID[runID]
	}
	if run != nil {
		run.cancelRequested = true
		cancelStream = run.cancelStream
		if run.serverRunID != "" {
			if run.cancelSent {
				alreadySent = true
			} else {
				run.cancelSent = true
				targetID = run.serverRunID
			}
		}
	} else {
		targetID = runID
	}
	r.mu.Unlock()

	if alreadySent {
		return true
	}

	if targetID != "" {
		cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpapi.CancelRun(cancelCtx, r.httpClient(), r.baseURL, targetID); err == nil {
			return true
		}
		if cancelStream != nil {
			cancelStream()
		}
		return false
	}

	if cancelStream != nil {
		cancelStream()
		return true
	}
	return false
}

func (r *remoteTerminalRuntime) ModelID() string {
	if strings.TrimSpace(r.modelID) == "" {
		return "remote"
	}
	return r.modelID
}

func (r *remoteTerminalRuntime) InitialState(ctx context.Context) (terminalui.State, error) {
	state := terminalui.NewState()
	session, err := httpapi.GetGatewaySession(ctx, r.httpClient(), r.baseURL, r.gatewaySession)
	if err != nil {
		return state, err
	}
	for i, turn := range session.Transcript {
		state = state.AddUserPrompt(turn.User)
		message := model.TextMessage(model.ModelRole, turn.Assistant)
		state = state.Apply(agent.Event{
			ID:        fmt.Sprintf("history-%d", i+1),
			Kind:      agent.EventMessageCompleted,
			MessageID: fmt.Sprintf("history-assistant-%d", i+1),
			Message:   &message,
			Time:      time.Now().UTC(),
		})
	}
	return state, nil
}

func (r *remoteTerminalRuntime) aguiPayloadToAgentEvent(fallbackRunID string, payload map[string]any) (agent.Event, bool) {
	return aguiPayloadToAgentEventWithSeq(fallbackRunID, r.eventSeq.Add(1), payload)
}

func aguiPayloadToAgentEvent(fallbackRunID string, payload map[string]any) (agent.Event, bool) {
	return aguiPayloadToAgentEventWithSeq(fallbackRunID, uint64(time.Now().UnixNano()), payload)
}

func aguiPayloadToAgentEventWithSeq(fallbackRunID string, seq uint64, payload map[string]any) (agent.Event, bool) {
	typ, _ := payload["type"].(string)
	runID, _ := payload["runId"].(string)
	if runID == "" {
		runID = fallbackRunID
	}
	messageID, _ := payload["messageId"].(string)
	event := agent.Event{
		ID:        fmt.Sprintf("%s-%d", runID, seq),
		RunID:     runID,
		MessageID: messageID,
		Time:      time.Now().UTC(),
	}
	switch typ {
	case "RUN_STARTED":
		event.Kind = agent.EventRunStarted
	case "REASONING_MESSAGE_START":
		event.Kind = agent.EventReasoningStarted
	case "REASONING_MESSAGE_CONTENT":
		event.Kind = agent.EventReasoningDelta
		event.TextDelta, _ = payload["delta"].(string)
	case "REASONING_MESSAGE_END":
		event.Kind = agent.EventReasoningCompleted
	case "TEXT_MESSAGE_CONTENT":
		event.Kind = agent.EventTextDelta
		event.TextDelta, _ = payload["delta"].(string)
	case "TEXT_MESSAGE_END":
		event.Kind = agent.EventMessageCompleted
		text, _ := payload["text"].(string)
		message := model.TextMessage(model.ModelRole, text)
		event.Message = &message
	case "TOOL_CALL_START":
		event.Kind = agent.EventToolCallStarted
		event.ToolCall = &tool.Call{
			ID:   stringFromPayload(payload, "toolCallId", "remote-tool"),
			Name: stringFromPayload(payload, "toolName", "tool"),
		}
	case "TOOL_CALL_ARGS":
		return agent.Event{}, false
	case "TOOL_CALL_RESULT":
		event.Kind = agent.EventToolCallCompleted
		callID := stringFromPayload(payload, "toolCallId", "remote-tool")
		toolName := stringFromPayload(payload, "toolName", "tool")
		event.ToolCall = &tool.Call{ID: callID, Name: toolName}
		event.ToolResult = aguiToolResult(toolName, payload["result"])
	case "RUN_ERROR":
		event.Kind = agent.EventRunFailed
		event.Error, _ = payload["message"].(string)
	case "RUN_FINISHED":
		event.Kind = agent.EventRunFinished
	default:
		return agent.Event{}, false
	}
	return event, true
}

func aguiToolResult(name string, raw any) *tool.Result {
	result := tool.Result{Name: name}
	if rawMap, ok := raw.(map[string]any); ok {
		if isError, ok := rawMap["isError"].(bool); ok {
			result.IsError = isError
		}
		if parts, ok := rawMap["parts"].([]any); ok {
			for _, part := range parts {
				partMap, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := partMap["text"].(string); ok {
					result.Parts = append(result.Parts, tool.TextPart(text))
				}
			}
		}
	}
	return &result
}

func stringFromPayload(payload map[string]any, key string, fallback string) string {
	value, _ := payload[key].(string)
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fritz/internal/chat"
	"fritz/internal/config"
	"fritz/internal/expansion"
	"fritz/internal/logx"
	"fritz/internal/model"
	"fritz/internal/prompt"
	"fritz/internal/redact"
	"fritz/internal/session"
	"fritz/internal/skill"
	"fritz/internal/tool"
)

const DefaultMaxSteps = 32

var ErrMaxStepsExceeded = errors.New("agent exceeded maximum steps")

type EventKind string

const (
	EventRunStarted         EventKind = "run_started"
	EventStepStarted        EventKind = "step_started"
	EventReasoningStarted   EventKind = "reasoning_started"
	EventReasoningDelta     EventKind = "reasoning_delta"
	EventReasoningCompleted EventKind = "reasoning_completed"
	EventTextDelta          EventKind = "text_delta"
	EventMessageCompleted   EventKind = "message_completed"
	EventToolCallStarted    EventKind = "tool_call_started"
	EventToolCallCompleted  EventKind = "tool_call_completed"
	EventStepFinished       EventKind = "step_finished"
	EventRunFinished        EventKind = "run_finished"
	EventRunFailed          EventKind = "run_failed"
	EventRunCanceled        EventKind = "run_canceled"
)

type SessionRef struct {
	ID   string `json:"id,omitempty"`
	Path string `json:"path,omitempty"`
}

type Event struct {
	ID         string         `json:"id"`
	RunID      string         `json:"runId"`
	MessageID  string         `json:"messageId,omitempty"`
	Kind       EventKind      `json:"kind"`
	Step       int            `json:"step,omitempty"`
	TextDelta  string         `json:"textDelta,omitempty"`
	Message    *model.Message `json:"message,omitempty"`
	ToolCall   *tool.Call     `json:"toolCall,omitempty"`
	ToolResult *tool.Result   `json:"toolResult,omitempty"`
	Error      string         `json:"error,omitempty"`
	Session    SessionRef     `json:"session,omitempty"`
	Time       time.Time      `json:"time"`
}

type RunRequest struct {
	Prompt      string
	Images      []tool.ContentPart
	ExpandFiles bool
	MaxSteps    int
}

type RunResult struct {
	State   chat.State
	Session SessionRef
	Err     error
}

type RunHandle struct {
	ID     string
	Events <-chan Event
	Done   <-chan RunResult
}

type RuntimeOptions struct {
	Session   session.StartOptions
	Workspace tool.WorkspaceConfig
	MaxSteps  int
}

type ClientFactory func(cfg config.Runtime) model.Client
type RegistryFactory func(cfg config.Runtime) *tool.Registry
type WorkspaceRegistryFactory func(cfg config.Runtime, workspace tool.WorkspaceConfig) *tool.Registry

type Service struct {
	cwd         string
	cfg         config.Runtime
	newClient   ClientFactory
	newRegistry WorkspaceRegistryFactory
	profile     prompt.Profile

	runSeq atomic.Uint64

	mu   sync.Mutex
	runs map[string]context.CancelFunc
}

func NewService(cwd string, cfg config.Runtime, newClient ClientFactory, newRegistry RegistryFactory) *Service {
	return NewServiceWithPromptProfile(cwd, cfg, newClient, newRegistry, prompt.ProfileCoding)
}

func NewServiceWithWorkspaceRegistry(cwd string, cfg config.Runtime, newClient ClientFactory, newRegistry WorkspaceRegistryFactory) *Service {
	return NewServiceWithWorkspaceRegistryAndPromptProfile(cwd, cfg, newClient, newRegistry, prompt.ProfileCoding)
}

func NewServiceWithPromptProfile(cwd string, cfg config.Runtime, newClient ClientFactory, newRegistry RegistryFactory, profile prompt.Profile) *Service {
	workspaceRegistry := func(cfg config.Runtime, _ tool.WorkspaceConfig) *tool.Registry {
		if newRegistry == nil {
			return tool.NewRegistry()
		}
		return newRegistry(cfg)
	}
	return NewServiceWithWorkspaceRegistryAndPromptProfile(cwd, cfg, newClient, workspaceRegistry, profile)
}

func NewServiceWithWorkspaceRegistryAndPromptProfile(cwd string, cfg config.Runtime, newClient ClientFactory, newRegistry WorkspaceRegistryFactory, profile prompt.Profile) *Service {
	if newRegistry == nil {
		newRegistry = func(config.Runtime, tool.WorkspaceConfig) *tool.Registry {
			return tool.NewRegistry()
		}
	}
	return &Service{
		cwd:         cwd,
		cfg:         cfg,
		newClient:   newClient,
		newRegistry: newRegistry,
		profile:     profile,
		runs:        map[string]context.CancelFunc{},
	}
}

type Runtime struct {
	service       *Service
	cwd           string
	cfg           config.Runtime
	promptRuntime prompt.Runtime
	registry      *tool.Registry
	maxSteps      int

	mu      sync.Mutex
	gateway model.Client
	manager *session.Manager
	state   chat.State
	turnSem chan struct{}
}

func (s *Service) NewRuntime(ctx context.Context, options RuntimeOptions) (*Runtime, error) {
	promptRuntime, err := prompt.LoadRuntimeForProfile(s.cwd, s.cfg, s.profile)
	if err != nil {
		return nil, err
	}
	sessionRuntime, err := session.Start(ctx, s.cwd, s.cfg, options.Session)
	if err != nil {
		return nil, err
	}
	return &Runtime{
		service:       s,
		cwd:           s.cwd,
		cfg:           s.cfg,
		promptRuntime: promptRuntime,
		registry:      s.newRegistry(s.cfg, options.Workspace),
		maxSteps:      options.MaxSteps,
		manager:       sessionRuntime.Manager,
		state:         sessionRuntime.State,
		turnSem:       make(chan struct{}, 1),
	}, nil
}

func (s *Service) Cancel(runID string) bool {
	s.mu.Lock()
	cancel, ok := s.runs[runID]
	s.mu.Unlock()
	if !ok {
		return false
	}
	cancel()
	return true
}

func (r *Runtime) State() chat.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.manager != nil {
		r.state = stateFromManager(r.manager, r.state.PendingPrompt)
	}
	return cloneChatState(r.state)
}

func (r *Runtime) ModelID() string {
	return r.cfg.ModelID
}

func (r *Runtime) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.manager != nil {
		if r.manager.IsPersisted() && r.cfg.Session.Enabled {
			if fresh, err := session.Create(r.cwd, r.cfg.Session.Dir); err == nil {
				r.manager = fresh
			} else {
				r.manager = session.InMemory(r.cwd)
			}
		} else {
			r.manager = session.InMemory(r.cwd)
		}
	}
	r.state = chat.NewState()
}

func (r *Runtime) CancelRun(runID string) bool {
	return r.service.Cancel(runID)
}

func (r *Runtime) Submit(ctx context.Context, req RunRequest) (RunHandle, error) {
	expanded, err := expandUserPrompt(req.Prompt, r.cwd, r.promptRuntime.Skills, req.ExpandFiles)
	if err != nil {
		return RunHandle{}, err
	}
	gateway := r.ensureGateway()
	maxSteps := r.effectiveMaxSteps(req.MaxSteps)

	runID := r.service.newRunID()
	messageID := runID + "-assistant"
	events := make(chan Event, 32)
	done := make(chan RunResult, 1)
	runCtx, cancel := context.WithCancel(ctx)
	r.service.registerRun(runID, cancel)

	images := append([]tool.ContentPart(nil), req.Images...)
	go r.execute(runCtx, cancel, runID, messageID, gateway, expanded, images, maxSteps, events, done)

	return RunHandle{
		ID:     runID,
		Events: events,
		Done:   done,
	}, nil
}

func (r *Runtime) execute(
	ctx context.Context,
	cancel context.CancelFunc,
	runID string,
	messageID string,
	gateway model.Client,
	promptText string,
	images []tool.ContentPart,
	maxSteps int,
	events chan<- Event,
	done chan<- RunResult,
) {
	defer close(events)
	defer close(done)
	defer r.service.unregisterRun(runID)
	defer cancel()

	finish := func(res RunResult) {
		r.service.unregisterRun(runID)
		cancel()
		done <- res
	}

	emitter := newEmitter(ctx, runID, messageID, events)

	if err := r.acquireTurn(ctx); err != nil {
		manager := r.currentManager()
		state := r.State()
		emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
		finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
		return
	}
	defer r.releaseTurn()

	manager := r.currentManager()
	ref := sessionRef(manager)
	if !emitter.emit(Event{Kind: EventRunStarted, Session: ref}) {
		err := ctxErrOrCanceled(ctx)
		state := r.State()
		emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: ref})
		finish(RunResult{State: state, Session: ref, Err: err})
		return
	}

	logger := logx.Component("agent").With().
		Str("event", "agent.run").
		Str("run_id", runID).
		Str("message_id", messageID).
		Str("session_id", ref.ID).
		Str("session_path", ref.Path).
		Logger()
	ctx = logx.WithContext(ctx, logger)
	logger.Info().Str("stage", "start").Msg("")

	if gateway == nil {
		err := errors.New("missing model client")
		logger.Error().Err(err).Str("stage", "gateway.missing").Msg("")
		state := r.State()
		emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: ref})
		finish(RunResult{State: state, Session: ref, Err: err})
		return
	}

	scrubbedPrompt := redact.String(promptText)
	var state chat.State
	if manager != nil {
		if _, err := manager.AppendPromptWithImages(scrubbedPrompt, images); err != nil {
			logger.Error().Err(err).Str("stage", "session.append_prompt").Msg("")
			state = r.syncState(manager, chat.NewState(), "")
			emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
			finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
			return
		}
		state = r.syncState(manager, chat.NewState(), scrubbedPrompt)
	} else {
		r.mu.Lock()
		state = cloneChatState(r.state)
		state.PendingPrompt = scrubbedPrompt
		state.Messages = append(state.Messages, model.MessageWithImages(model.UserRole, scrubbedPrompt, images))
		r.state = cloneChatState(state)
		r.mu.Unlock()
	}

	for step := 1; ; step++ {
		if err := ctx.Err(); err != nil {
			logger.Warn().Err(err).Str("stage", "canceled").Int("step", step).Msg("")
			state = r.syncState(manager, state, "")
			emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
			finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
			return
		}
		if step > maxSteps {
			err := fmt.Errorf("%w (%d)", ErrMaxStepsExceeded, maxSteps)
			logger.Warn().Err(err).Str("stage", "max_steps").Int("step", step).Int("max_steps", maxSteps).Msg("")
			state = r.syncState(manager, state, "")
			emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
			finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
			return
		}

		stepMessageID := fmt.Sprintf("%s-step-%d", messageID, step)
		if !emitter.emit(Event{Kind: EventStepStarted, Step: step, Session: sessionRef(manager)}) {
			err := ctxErrOrCanceled(ctx)
			logger.Warn().Err(err).Str("stage", "canceled").Int("step", step).Msg("")
			state = r.syncState(manager, state, "")
			emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
			finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
			return
		}

		req := model.Request{
			SystemPrompt: buildSystemPrompt(r.cwd, r.promptRuntime, r.registry),
			Messages:     append([]model.Message(nil), state.Messages...),
			Tools:        r.registry.Definitions(),
			ModelID:      r.cfg.ModelID,
		}
		if manager != nil {
			compactedReq, compacted, err := session.MaybeCompactRequest(ctx, manager, r.cfg.Session, gateway, req)
			if err != nil {
				state = r.syncState(manager, state, "")
				if errors.Is(err, context.Canceled) {
					logger.Warn().Err(err).Str("stage", "session.pre_model_compact.canceled").Int("step", step).Msg("")
					emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
					finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
					return
				}
				logger.Error().Err(err).Str("stage", "session.pre_model_compact").Int("step", step).Msg("")
				emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			if compacted {
				req = compactedReq
				state = r.syncState(manager, state, state.PendingPrompt)
			}
		}

		logger.Info().Str("stage", "model.start").Int("step", step).Int("messages", len(req.Messages)).Int("tools", len(req.Tools)).Msg("")
		response, emittedText, err := r.callModel(ctx, gateway, manager, emitter, step, stepMessageID, req)
		if err != nil && !emittedText && manager != nil && session.ShouldRetryAfterContextOverflow(err) {
			origErr := err
			retryAttempted := false
			retryResp, _, retryErr := session.RetryAfterOverflow(ctx, manager, r.cfg.Session, gateway, req, func(retryReq model.Request) (model.Response, error) {
				retryAttempted = true
				resp, retryEmitted, callErr := r.callModel(ctx, gateway, manager, emitter, step, stepMessageID, retryReq)
				emittedText = emittedText || retryEmitted
				return resp, callErr
			})
			state = r.syncState(manager, state, state.PendingPrompt)
			if retryErr == nil {
				response = retryResp
				err = nil
			} else if errors.Is(retryErr, context.Canceled) || errors.Is(retryErr, context.DeadlineExceeded) {
				err = retryErr
			} else if retryAttempted {
				err = retryErr
			} else if isSkippedOverflowRecoveryError(retryErr) {
				err = origErr
			} else {
				err = fmt.Errorf("%w (overflow compaction failed: %v)", origErr, retryErr)
			}
		}
		if err != nil {
			if emittedText {
				emitter.emitTerminal(Event{
					Kind:      EventMessageCompleted,
					MessageID: stepMessageID,
					Session:   sessionRef(manager),
					Step:      step,
				})
			}
			state = r.syncState(manager, state, "")
			if errors.Is(err, context.Canceled) {
				logger.Warn().Err(err).Str("stage", "model.canceled").Int("step", step).Msg("")
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			logger.Error().Err(err).Str("stage", "model.error").Int("step", step).Msg("")
			emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
			finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
			return
		}

		// Register any secret_set values and scrub response before emitting or persisting,
		// while preserving raw tool calls so tools receive their real input arguments.
		rawToolCalls := response.ToolCalls
		scrubbedResp := scrubModelResponse(response)

		logger.Info().Str("stage", "model.finish").Int("step", step).Int("tool_calls", len(rawToolCalls)).Int("text_len", len(scrubbedResp.Message.Text())).Msg("")

		if len(rawToolCalls) == 0 {
			if manager != nil {
				if _, err := manager.AppendModelResponse(scrubbedResp); err != nil {
					logger.Error().Err(err).Str("stage", "session.append_model").Int("step", step).Msg("")
					state = r.syncState(manager, state, "")
					emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
					finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
					return
				}
				state = r.syncState(manager, state, "")
			} else {
				state = chat.ApplyModelResponse(state, scrubbedResp)
				state = r.syncState(nil, state, "")
			}

			if !emitter.emit(Event{
				Kind:      EventMessageCompleted,
				MessageID: stepMessageID,
				Message:   messagePtr(scrubbedResp.Message),
				Session:   sessionRef(manager),
				Step:      step,
			}) {
				err := ctxErrOrCanceled(ctx)
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			if !emitter.emit(Event{Kind: EventStepFinished, Step: step, Session: sessionRef(manager)}) {
				err := ctxErrOrCanceled(ctx)
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			if manager != nil {
				compacted, err := session.MaybeAutoCompact(ctx, manager, r.cfg.Session, gateway, r.cfg.ModelID)
				if err != nil {
					state = r.syncState(manager, state, "")
					if errors.Is(err, context.Canceled) {
						logger.Warn().Err(err).Str("stage", "session.compact.canceled").Int("step", step).Msg("")
						emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
						finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
						return
					}
					logger.Error().Err(err).Str("stage", "session.compact").Int("step", step).Msg("")
					emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
					finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
					return
				}
				if compacted {
					logger.Info().Str("stage", "session.compacted").Int("step", step).Msg("")
					state = r.syncState(manager, state, "")
				}
			}
			break
		}

		// Close any assistant text emitted on this step before tool calls begin.
		if emittedText || scrubbedResp.Message.Text() != "" {
			if !emitter.emit(Event{
				Kind:      EventMessageCompleted,
				MessageID: stepMessageID,
				Message:   messagePtr(scrubbedResp.Message),
				Session:   sessionRef(manager),
				Step:      step,
			}) {
				err := ctxErrOrCanceled(ctx)
				state = r.syncState(manager, state, "")
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
		}

		toolResults := make([]tool.Result, 0, len(rawToolCalls))
		for i, rawCall := range rawToolCalls {
			if err := ctx.Err(); err != nil {
				logger.Warn().Err(err).Str("stage", "tool.canceled").Int("step", step).Int("tool_index", i).Msg("")
				state = r.syncState(manager, state, "")
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			redactedCall := scrubbedResp.ToolCalls[i]
			if !emitter.emit(Event{Kind: EventToolCallStarted, Step: step, ToolCall: callPtr(redactedCall), Session: sessionRef(manager)}) {
				err := ctxErrOrCanceled(ctx)
				logger.Warn().Err(err).Str("stage", "tool.canceled").Int("step", step).Int("tool_index", i).Msg("")
				state = r.syncState(manager, state, "")
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}

			toolResult, runErr := r.registry.Run(r.toolContext(ctx, manager), rawCall)
			if runErr != nil && toolResult.Text() == "" {
				toolResult = tool.ErrorTextResult(rawCall, runErr)
			}
			scrubbedResult := scrubToolResult(toolResult)

			if err := ctx.Err(); err != nil {
				emitter.emitBestEffort(Event{
					Kind:       EventToolCallCompleted,
					Step:       step,
					ToolCall:   callPtr(redactedCall),
					ToolResult: resultPtr(scrubbedResult),
					Session:    sessionRef(manager),
				})
				logger.Warn().Err(err).Str("stage", "tool.canceled").Int("step", step).Str("tool", rawCall.Name).Msg("")
				state = r.syncState(manager, state, "")
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}

			if !emitter.emit(Event{
				Kind:       EventToolCallCompleted,
				Step:       step,
				ToolCall:   callPtr(redactedCall),
				ToolResult: resultPtr(scrubbedResult),
				Session:    sessionRef(manager),
			}) {
				err := ctxErrOrCanceled(ctx)
				state = r.syncState(manager, state, "")
				emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			toolResults = append(toolResults, scrubbedResult)
		}

		// Group all tool results for this step into a single user turn so providers like
		// Gemini receive matching functionCall / functionResponse turn counts, and persist
		// the tool-call response + tool-result turn together so crashes/errors never leave
		// an orphaned ToolCall on the active session branch.
		groupedToolMsg := buildGroupedToolResultMessage(toolResults)
		combinedToolText := joinToolResultText(toolResults)
		if manager != nil {
			prevLeaf := manager.LeafID()
			if _, err := manager.AppendModelResponse(scrubbedResp); err != nil {
				logger.Error().Err(err).Str("stage", "session.append_model").Int("step", step).Msg("")
				state = r.syncState(manager, state, "")
				emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			if _, err := manager.AppendToolResult(combinedToolText, groupedToolMsg); err != nil {
				_ = manager.MoveLeaf(prevLeaf)
				logger.Error().Err(err).Str("stage", "session.append_tool").Int("step", step).Msg("")
				state = r.syncState(manager, state, "")
				emitter.emitTerminal(Event{Kind: EventRunFailed, Error: redact.String(err.Error()), Session: sessionRef(manager)})
				finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
				return
			}
			state = r.syncState(manager, state, state.PendingPrompt)
		} else {
			state = chat.ApplyModelResponse(state, scrubbedResp)
			state.Messages = append(state.Messages, groupedToolMsg)
			state = r.syncState(nil, state, state.PendingPrompt)
		}

		if !emitter.emit(Event{Kind: EventStepFinished, Step: step, Session: sessionRef(manager)}) {
			err := ctxErrOrCanceled(ctx)
			state = r.syncState(manager, state, "")
			emitter.emitBestEffort(Event{Kind: EventRunCanceled, Error: redact.String(err.Error()), Session: sessionRef(manager)})
			finish(RunResult{State: state, Session: sessionRef(manager), Err: err})
			return
		}
	}

	state = r.syncState(manager, state, "")
	logger.Info().Str("stage", "finish").Int("messages", len(state.Messages)).Int("transcript_turns", len(state.Transcript)).Msg("")
	emitter.emitTerminal(Event{Kind: EventRunFinished, Session: sessionRef(manager)})
	finish(RunResult{State: state, Session: sessionRef(manager)})
}

func (r *Runtime) callModel(
	ctx context.Context,
	gateway model.Client,
	manager *session.Manager,
	emitter *eventEmitter,
	step int,
	stepMessageID string,
	req model.Request,
) (model.Response, bool, error) {
	reasoningStarted := false
	emittedText := false
	reasoningID := fmt.Sprintf("%s-reasoning-%d", emitter.messageID, step)
	response, err := gateway.StreamGenerate(ctx, req, func(event model.StreamEvent) error {
		if event.ReasoningDelta != "" {
			delta := redact.String(event.ReasoningDelta)
			if !reasoningStarted {
				if !emitter.emit(Event{Kind: EventReasoningStarted, Step: step, MessageID: reasoningID, Session: sessionRef(manager)}) {
					return ctxErrOrCanceled(ctx)
				}
				reasoningStarted = true
			}
			if !emitter.emit(Event{Kind: EventReasoningDelta, Step: step, MessageID: reasoningID, TextDelta: delta, Session: sessionRef(manager)}) {
				return ctxErrOrCanceled(ctx)
			}
		}
		if event.TextDelta != "" {
			delta := redact.String(event.TextDelta)
			if !emitter.emit(Event{Kind: EventTextDelta, Step: step, MessageID: stepMessageID, TextDelta: delta, Session: sessionRef(manager)}) {
				return ctxErrOrCanceled(ctx)
			}
			emittedText = true
		}
		return nil
	})
	if err == nil {
		registerResponseToolSecrets(response)
		if reasoningStarted {
			emitter.emit(Event{Kind: EventReasoningCompleted, Step: step, MessageID: reasoningID, Session: sessionRef(manager)})
		} else if reasoning := redact.String(response.Message.ReasoningText()); reasoning != "" {
			if emitter.emit(Event{Kind: EventReasoningStarted, Step: step, MessageID: reasoningID, Session: sessionRef(manager)}) &&
				emitter.emit(Event{Kind: EventReasoningDelta, Step: step, MessageID: reasoningID, TextDelta: reasoning, Session: sessionRef(manager)}) {
				emitter.emit(Event{Kind: EventReasoningCompleted, Step: step, MessageID: reasoningID, Session: sessionRef(manager)})
			}
		}
		return response, emittedText, nil
	}
	if reasoningStarted {
		emitter.emitTerminal(Event{Kind: EventReasoningCompleted, Step: step, MessageID: reasoningID, Session: sessionRef(manager)})
	}
	if !emittedText && !reasoningStarted && ctx.Err() == nil && isStreamingUnsupportedError(err) {
		fallbackResp, fallbackErr := gateway.Generate(ctx, req)
		if fallbackErr != nil {
			return model.Response{}, false, fallbackErr
		}
		registerResponseToolSecrets(fallbackResp)
		if reasoning := redact.String(fallbackResp.Message.ReasoningText()); reasoning != "" {
			if emitter.emit(Event{Kind: EventReasoningStarted, Step: step, MessageID: reasoningID, Session: sessionRef(manager)}) &&
				emitter.emit(Event{Kind: EventReasoningDelta, Step: step, MessageID: reasoningID, TextDelta: reasoning, Session: sessionRef(manager)}) {
				emitter.emit(Event{Kind: EventReasoningCompleted, Step: step, MessageID: reasoningID, Session: sessionRef(manager)})
			}
		}
		return fallbackResp, false, nil
	}
	return model.Response{}, emittedText, err
}

func (r *Runtime) toolContext(ctx context.Context, manager *session.Manager) context.Context {
	sessionPath := ""
	if manager != nil {
		sessionPath = manager.SessionFile()
	}
	logger := logx.FromContext(ctx)
	if sessionPath != "" {
		logger = logger.With().Str("session_path", sessionPath).Logger()
	}
	ctx = logx.WithContext(ctx, logger)
	return tool.WithRunContext(ctx, tool.RunContext{SessionPath: sessionPath})
}

func (r *Runtime) ensureGateway() model.Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gateway == nil && r.service != nil && r.service.newClient != nil {
		r.gateway = r.service.newClient(r.cfg)
	}
	return r.gateway
}

func (r *Runtime) currentManager() *session.Manager {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.manager
}

func (r *Runtime) effectiveMaxSteps(reqMaxSteps int) int {
	if reqMaxSteps > 0 {
		return reqMaxSteps
	}
	if r.maxSteps > 0 {
		return r.maxSteps
	}
	return DefaultMaxSteps
}

func (r *Runtime) turnChan() chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.turnSem == nil {
		r.turnSem = make(chan struct{}, 1)
	}
	return r.turnSem
}

func (r *Runtime) acquireTurn(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ch := r.turnChan()
	select {
	case ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) releaseTurn() {
	ch := r.turnChan()
	select {
	case <-ch:
	default:
	}
}

func (r *Runtime) syncState(manager *session.Manager, fallback chat.State, pendingPrompt string) chat.State {
	var next chat.State
	if manager != nil {
		next = stateFromManager(manager, pendingPrompt)
	} else {
		next = cloneChatState(fallback)
		next.PendingPrompt = pendingPrompt
	}
	r.mu.Lock()
	if manager == nil || r.manager == manager {
		r.state = cloneChatState(next)
	}
	r.mu.Unlock()
	return next
}

type eventEmitter struct {
	ctx       context.Context
	runID     string
	messageID string
	events    chan<- Event
	seq       int
}

func newEmitter(ctx context.Context, runID string, messageID string, events chan<- Event) *eventEmitter {
	return &eventEmitter{ctx: ctx, runID: runID, messageID: messageID, events: events}
}

func (e *eventEmitter) prepare(event *Event) {
	e.seq++
	event.ID = fmt.Sprintf("%s-%03d", e.runID, e.seq)
	if event.RunID == "" {
		event.RunID = e.runID
	}
	if event.MessageID == "" {
		event.MessageID = e.messageID
	}
	if event.Time.IsZero() {
		event.Time = time.Now().UTC()
	}
}

func (e *eventEmitter) emit(event Event) bool {
	if e.ctx != nil && e.ctx.Err() != nil {
		return false
	}
	e.prepare(&event)
	if e.ctx == nil {
		e.events <- event
		return true
	}
	select {
	case e.events <- event:
		return true
	case <-e.ctx.Done():
		return false
	}
}

func (e *eventEmitter) emitBestEffort(event Event) bool {
	e.prepare(&event)
	select {
	case e.events <- event:
		return true
	default:
		return false
	}
}

func (e *eventEmitter) emitTerminal(event Event) bool {
	if e.ctx != nil && e.ctx.Err() != nil {
		return e.emitBestEffort(event)
	}
	return e.emit(event)
}

func (s *Service) newRunID() string {
	return fmt.Sprintf("run-%06d", s.runSeq.Add(1))
}

func (s *Service) registerRun(runID string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[runID] = cancel
}

func (s *Service) unregisterRun(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, runID)
}

func sessionRef(manager *session.Manager) SessionRef {
	if manager == nil {
		return SessionRef{}
	}
	ref := manager.SessionRef()
	return SessionRef{
		ID:   ref.ID,
		Path: ref.Path,
	}
}

func stateFromManager(manager *session.Manager, pendingPrompt string) chat.State {
	if manager == nil {
		return chat.State{PendingPrompt: pendingPrompt}
	}
	ctx := manager.BuildContext()
	return chat.State{
		Transcript:    append(chat.Transcript(nil), ctx.Transcript...),
		Messages:      append([]model.Message(nil), ctx.Messages...),
		PendingPrompt: pendingPrompt,
	}
}

func cloneChatState(state chat.State) chat.State {
	return chat.State{
		Transcript:    append(chat.Transcript(nil), state.Transcript...),
		Messages:      append([]model.Message(nil), state.Messages...),
		PendingPrompt: state.PendingPrompt,
	}
}

func buildSystemPrompt(cwd string, promptRuntime prompt.Runtime, registry *tool.Registry) string {
	return prompt.BuildSystemPrompt(prompt.BuildOptions{
		Profile:            promptRuntime.Profile,
		Cwd:                cwd,
		Now:                time.Now().UTC(),
		Base:               promptRuntime.Resources.SystemPrompt,
		AppendSystemPrompt: promptRuntime.Resources.AppendSystemPrompt,
		ContextFiles:       promptRuntime.Resources.ContextFiles,
		MemoryFiles:        promptRuntime.Resources.MemoryFiles,
		HeartbeatFiles:     promptRuntime.Resources.HeartbeatFiles,
		Skills:             promptRuntime.Skills,
		Tools:              prompt.ToolPromptsFromDefinitions(registry.Definitions()),
	})
}

func expandUserPrompt(text string, cwd string, skills []skill.Skill, expandFiles bool) (string, error) {
	if expandFiles {
		var err error
		text, err = expansion.ExpandFilesInRoot(text, cwd)
		if err != nil {
			return "", err
		}
	}
	expanded, _, err := skill.ExpandCommand(text, skills)
	if err != nil {
		return "", err
	}
	if expanded != "" {
		return expanded, nil
	}
	return text, nil
}

func isStreamingUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errors.ErrUnsupported) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "streaming not supported") ||
		strings.Contains(text, "streaming is not supported") ||
		strings.Contains(text, "stream unsupported") ||
		strings.Contains(text, "streaming unsupported") ||
		strings.Contains(text, "stream disabled") ||
		strings.Contains(text, "streaming disabled") ||
		strings.Contains(text, "streaming is disabled") ||
		strings.Contains(text, "stream not implemented") ||
		strings.Contains(text, "streaming not implemented")
}

func isSkippedOverflowRecoveryError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return msg == "auto-compaction disabled" || msg == "nothing to compact"
}

func ctxErrOrCanceled(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return context.Canceled
}

func registerResponseToolSecrets(resp model.Response) {
	for _, tc := range resp.ToolCalls {
		_ = redact.ToolArgs(tc.Name, tc.Args)
	}
	for _, part := range resp.Message.Parts {
		if part.ToolCall != nil {
			_ = redact.ToolArgs(part.ToolCall.Name, part.ToolCall.Args)
		}
	}
}

func scrubModelResponse(resp model.Response) model.Response {
	// First pass: register any secret values present in secret-writing tool calls
	// before scrubbing text fields or tool arguments.
	registerResponseToolSecrets(resp)

	out := resp
	out.Text = redact.String(resp.Text)
	out.Message = scrubModelMessage(resp.Message)
	if len(resp.ToolCalls) > 0 {
		out.ToolCalls = make([]tool.Call, len(resp.ToolCalls))
		for i, tc := range resp.ToolCalls {
			out.ToolCalls[i] = scrubToolCall(tc)
		}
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

func buildGroupedToolResultMessage(results []tool.Result) model.Message {
	parts := make([]model.Part, 0, len(results))
	for _, res := range results {
		cp := res
		parts = append(parts, model.Part{ToolResult: &cp})
	}
	return model.Message{
		Role:  model.UserRole,
		Parts: parts,
	}
}

func joinToolResultText(results []tool.Result) string {
	if len(results) == 0 {
		return ""
	}
	if len(results) == 1 {
		return results[0].Text()
	}
	parts := make([]string, 0, len(results))
	for _, res := range results {
		if text := res.Text(); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

func messagePtr(message model.Message) *model.Message {
	return &message
}

func callPtr(call tool.Call) *tool.Call {
	return &call
}

func resultPtr(result tool.Result) *tool.Result {
	return &result
}

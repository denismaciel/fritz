package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fritz/internal/chat"
	"fritz/internal/config"
	"fritz/internal/model"
	"fritz/internal/redact"
	"fritz/internal/secretstore"
	"fritz/internal/session"
	"fritz/internal/tool"
)

func TestRepro_BUG_01_ExpandFilesOptIn(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	cfg := testConfig(t, dir)

	const localSentinel = "LOCAL_NOTES_CONTENT_BUG01"
	const outsideSentinel = "OUTSIDE_SECRET_CONTENT_BUG01"
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(localSentinel), 0o600); err != nil {
		t.Fatalf("WriteFile(notes.txt) error = %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte(outsideSentinel), 0o600); err != nil {
		t.Fatalf("WriteFile(outsideFile) error = %v", err)
	}

	var seenRequests []model.Request
	service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return &testGateway{
			generateFunc: func(req model.Request, _ int) (model.Response, error) {
				seenRequests = append(seenRequests, req)
				return model.Response{
					Message: model.TextMessage(model.ModelRole, "ok"),
					Text:    "ok",
				}, nil
			},
		}
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})

	runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}

	t.Run("default_untrusted_skips_file_expansion", func(t *testing.T) {
		seenRequests = nil
		prompt := "check @notes.txt and email alice@example.com and @" + outsideFile
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: prompt})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, result := collectRun(t, handle)
		if result.Err != nil {
			t.Fatalf("result.Err = %v", result.Err)
		}
		if len(seenRequests) != 1 {
			t.Fatalf("requests len = %d, want 1", len(seenRequests))
		}
		got := seenRequests[0].Messages[len(seenRequests[0].Messages)-1].Text()
		if got != prompt {
			t.Fatalf("prompt = %q, want verbatim %q", got, prompt)
		}
		if strings.Contains(got, localSentinel) || strings.Contains(got, outsideSentinel) {
			t.Fatalf("unexpected file expansion in default mode: %q", got)
		}
	})

	t.Run("opted_in_expands_local_file_safely", func(t *testing.T) {
		seenRequests = nil
		handle, err := runtime.Submit(context.Background(), RunRequest{
			Prompt:      "read @notes.txt and email alice@example.com",
			ExpandFiles: true,
		})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, result := collectRun(t, handle)
		if result.Err != nil {
			t.Fatalf("result.Err = %v", result.Err)
		}
		if len(seenRequests) != 1 {
			t.Fatalf("requests len = %d, want 1", len(seenRequests))
		}
		got := seenRequests[0].Messages[len(seenRequests[0].Messages)-1].Text()
		if !strings.Contains(got, localSentinel) {
			t.Fatalf("expected expanded local file content, got %q", got)
		}
		if !strings.Contains(got, "alice@example.com") {
			t.Fatalf("email address altered: %q", got)
		}
	})

	t.Run("opted_in_blocks_outside_workspace_escape", func(t *testing.T) {
		if _, err := runtime.Submit(context.Background(), RunRequest{
			Prompt:      "read @" + outsideFile,
			ExpandFiles: true,
		}); err == nil {
			t.Fatal("expected error expanding absolute path outside workspace")
		}
	})
}

func TestRepro_BUG_10_CancelWithoutDrainingEvents(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, dir)

	bufferFull := make(chan struct{})
	service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(ctx context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
				for i := 0; i < 40; i++ {
					if ctx.Err() != nil {
						return model.Response{}, ctx.Err()
					}
					if err := emit(model.StreamEvent{TextDelta: "x"}); err != nil {
						return model.Response{}, err
					}
					// EventRunStarted (consumed) + EventStepStarted + 31 TextDeltas = 32 buffered events (full).
					if i == 30 {
						close(bufferFull)
					}
				}
				text := strings.Repeat("x", 40)
				return model.Response{
					Message: model.TextMessage(model.ModelRole, text),
					Text:    text,
				}, nil
			},
		}
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})

	runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	handle, err := runtime.Submit(runCtx, RunRequest{Prompt: "hi"})
	if err != nil {
		cancel()
		t.Fatalf("Submit() error = %v", err)
	}
	t.Cleanup(func() {
		cancel()
		for range handle.Events {
		}
	})

	// Consumer reads 1 event then stops draining (simulating early exit / SSE disconnect).
	if _, ok := <-handle.Events; !ok {
		t.Fatal("handle.Events closed unexpectedly before first event")
	}

	select {
	case <-bufferFull:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for events buffer to fill")
	}

	cancel()

	select {
	case res := <-handle.Done:
		if !errors.Is(res.Err, context.Canceled) {
			t.Fatalf("result.Err = %v, want context.Canceled", res.Err)
		}
		if service.Cancel(handle.ID) {
			t.Fatalf("run %s remained registered in Service.runs after Done", handle.ID)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("deadlock: agent.Runtime.execute did not finish within 500ms after ctx cancel without draining handle.Events (run %s still registered=%v)", handle.ID, service.Cancel(handle.ID))
	}
}

func TestRepro_BUG_10_BUG_37_CancelBeforeFirstDeltaNoOrphanCompletion(t *testing.T) {
	cases := []struct {
		name  string
		event model.StreamEvent
	}{
		{name: "cancel_before_first_reasoning_delta", event: model.StreamEvent{ReasoningDelta: "thinking"}},
		{name: "cancel_before_first_text_delta", event: model.StreamEvent{TextDelta: "hello"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := testConfig(t, dir)
			var cancelRun context.CancelFunc
			service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
				return &testGateway{
					streamFunc: func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
						cancelRun()
						err := emit(tc.event)
						return model.Response{}, err
					},
				}
			}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

			runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
			if err != nil {
				t.Fatalf("NewRuntime() error = %v", err)
			}

			runCtx, cancel := context.WithCancel(context.Background())
			cancelRun = cancel
			defer cancel()

			handle, err := runtime.Submit(runCtx, RunRequest{Prompt: "hi"})
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			events, res := collectRun(t, handle)
			if !errors.Is(res.Err, context.Canceled) {
				t.Fatalf("result.Err = %v, want context.Canceled", res.Err)
			}
			for _, ev := range events {
				switch ev.Kind {
				case EventReasoningStarted, EventReasoningDelta, EventReasoningCompleted, EventTextDelta, EventMessageCompleted:
					t.Fatalf("unexpected orphan/partial span event %q after cancel before first delta; all=%#v", ev.Kind, eventKinds(events))
				}
			}
			assertKinds(t, events,
				EventRunStarted,
				EventStepStarted,
				EventRunCanceled,
			)
		})
	}
}

func TestRepro_BUG_20_StreamFallbackAndOverflowRecovery(t *testing.T) {
	t.Run("no_double_invoke_on_stream_api_error", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		var generateCalls, streamCalls int
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(_ model.Request, _ int) (model.Response, error) {
					generateCalls++
					return model.Response{Message: model.TextMessage(model.ModelRole, "should not happen"), Text: "should not happen"}, nil
				},
				streamFunc: func(_ context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
					streamCalls++
					return model.Response{}, errors.New("429 Too Many Requests")
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "hi"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, result := collectRun(t, handle)
		if result.Err == nil || !strings.Contains(result.Err.Error(), "429") {
			t.Fatalf("result.Err = %v, want 429 error", result.Err)
		}
		if streamCalls != 1 || generateCalls != 0 {
			t.Fatalf("streamCalls=%d generateCalls=%d, want 1 and 0", streamCalls, generateCalls)
		}
	})

	t.Run("mid_stream_failure_does_not_fallback_and_closes_open_spans", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		var generateCalls int
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(_ model.Request, _ int) (model.Response, error) {
					generateCalls++
					return model.Response{}, nil
				},
				streamFunc: func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
					_ = emit(model.StreamEvent{ReasoningDelta: "thinking"})
					_ = emit(model.StreamEvent{TextDelta: "partial"})
					return model.Response{}, errors.New("stream reset by peer")
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "hi"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		events, result := collectRun(t, handle)
		if result.Err == nil || !strings.Contains(result.Err.Error(), "stream reset") {
			t.Fatalf("result.Err = %v", result.Err)
		}
		if generateCalls != 0 {
			t.Fatalf("generateCalls = %d, want 0", generateCalls)
		}
		assertKinds(t, events,
			EventRunStarted,
			EventStepStarted,
			EventReasoningStarted,
			EventReasoningDelta,
			EventTextDelta,
			EventReasoningCompleted,
			EventMessageCompleted,
			EventRunFailed,
		)
	})

	t.Run("fallback_only_when_streaming_unsupported", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		var generateCalls int
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(_ model.Request, _ int) (model.Response, error) {
					generateCalls++
					return model.Response{Message: model.TextMessage(model.ModelRole, "fallback ok"), Text: "fallback ok"}, nil
				},
				streamFunc: func(_ context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
					return model.Response{}, errors.ErrUnsupported
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "hi"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, result := collectRun(t, handle)
		if result.Err != nil {
			t.Fatalf("result.Err = %v", result.Err)
		}
		if generateCalls != 1 {
			t.Fatalf("generateCalls = %d, want 1", generateCalls)
		}
	})

	t.Run("overflow_detection_real_providers", func(t *testing.T) {
		positives := []error{
			errors.New("context overflow"),
			errors.New("codex request failed: 400 Bad Request: {\"error\":{\"code\":\"context_length_exceeded\"}}"),
			errors.New("codex request failed: 400 Bad Request: Your input exceeds the context window of this model"),
			errors.New("gemini stream failed (400): The input token count (1500000) exceeds the maximum number of tokens allowed (1048576)."),
			errors.New("This model's maximum context length is 128000 tokens"),
			errors.New("prompt is too long: 210000 tokens > 200000 maximum"),
		}
		for _, err := range positives {
			if !session.ShouldRetryAfterContextOverflow(err) {
				t.Fatalf("ShouldRetryAfterContextOverflow(%q) = false, want true", err)
			}
		}
		negatives := []error{
			nil,
			context.Canceled,
			context.DeadlineExceeded,
			errors.New("429 Too Many Requests: rate limit exceeded"),
			errors.New("500 internal server error"),
		}
		for _, err := range negatives {
			if session.ShouldRetryAfterContextOverflow(err) {
				t.Fatalf("ShouldRetryAfterContextOverflow(%v) = true, want false", err)
			}
		}
	})

	t.Run("overflow_recovery_reloads_compacted_state_across_tool_steps", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		cfg.Session.Enabled = true
		cfg.Session.AutoCompact = true
		cfg.Session.CompactKeepTurns = 1
		cfg.Session.CompactThresholdTurns = 100
		cfg.Session.CompactThresholdTokens = 1000000
		cfg.Session.CompactTargetTokens = 256

		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("readme body"), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		var streamStepCalls int
		var step2Request model.Request
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(req model.Request, _ int) (model.Response, error) {
					// Compaction summarizer uses Generate.
					if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Text(), "CONTEXT CHECKPOINT COMPACTION") {
						return model.Response{Message: model.TextMessage(model.ModelRole, "compacted summary"), Text: "compacted summary"}, nil
					}
					return model.Response{}, errors.New("unexpected Generate call")
				},
				streamFunc: func(_ context.Context, req model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
					streamStepCalls++
					switch streamStepCalls {
					case 1:
						return model.Response{}, errors.New("codex request failed: 400 Bad Request: context_length_exceeded")
					case 2:
						// Retried step 1 after overflow compaction -> issue a tool call.
						call := tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}}
						return model.Response{
							Message:   model.Message{Role: model.ModelRole, Parts: []model.Part{{ToolCall: &call}}},
							ToolCalls: []tool.Call{call},
						}, nil
					default:
						step2Request = req
						return model.Response{Message: model.TextMessage(model.ModelRole, "done"), Text: "done"}, nil
					}
				},
			}
		}, func(config.Runtime) *tool.Registry {
			reg := tool.NewRegistry()
			reg.Register(tool.NewReadTool(dir, 1024))
			return reg
		})

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		seedRuntimeTurns(t, runtime,
			chat.Turn{User: "ancient-turn-1", Assistant: strings.Repeat("a", 512)},
			chat.Turn{User: "ancient-turn-2", Assistant: strings.Repeat("b", 512)},
		)

		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "read README.md"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, result := collectRun(t, handle)
		if result.Err != nil {
			t.Fatalf("result.Err = %v", result.Err)
		}
		if !requestHasSummaryPrefix(step2Request) {
			t.Fatalf("step 2 request did not use compacted history: %#v", step2Request.Messages)
		}
		for _, msg := range step2Request.Messages {
			if strings.Contains(msg.Text(), "ancient-turn-1") {
				t.Fatalf("step 2 request leaked stale uncompacted turn: %#v", step2Request.Messages)
			}
		}
	})

	t.Run("overflow_preserves_original_error_when_autocompact_disabled", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		cfg.Session.AutoCompact = false

		const providerErr = "gemini stream failed (400): input token count exceeds the maximum number of tokens allowed"
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				streamFunc: func(_ context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
					return model.Response{}, errors.New(providerErr)
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "hi"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, result := collectRun(t, handle)
		if result.Err == nil || !strings.Contains(result.Err.Error(), "exceeds the maximum number of tokens") {
			t.Fatalf("result.Err = %v, want original provider overflow error", result.Err)
		}
	})
}

func TestRepro_BUG_22_ResetFailedSyncAndConcurrentSubmit(t *testing.T) {
	t.Run("reset_clears_persisted_manager_and_continue_history", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		cfg.Session.Dir = ".fritz/sessions"
		cfg.Session.CompactThresholdTokens = 1
		cfg.Session.CompactTargetTokens = 128
		cfg.Session.CompactKeepTurns = 1
		cfg.Session.CompactThresholdTurns = 100

		var requests []model.Request
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(req model.Request, _ int) (model.Response, error) {
					requests = append(requests, req)
					return model.Response{Message: model.TextMessage(model.ModelRole, "reply"), Text: "reply"}, nil
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}

		h1, err := runtime.Submit(context.Background(), RunRequest{Prompt: "BEFORE_RESET_TURN_1"})
		if err != nil {
			t.Fatalf("Submit(1) error = %v", err)
		}
		if _, res := collectRun(t, h1); res.Err != nil {
			t.Fatalf("run 1 err = %v", res.Err)
		}

		runtime.Reset()
		if state := runtime.State(); len(state.Messages) != 0 || len(state.Transcript) != 0 {
			t.Fatalf("State() after Reset = %#v, want empty", state)
		}

		requests = nil
		h2, err := runtime.Submit(context.Background(), RunRequest{Prompt: "AFTER_RESET_TURN_2"})
		if err != nil {
			t.Fatalf("Submit(2) error = %v", err)
		}
		if _, res := collectRun(t, h2); res.Err != nil {
			t.Fatalf("run 2 err = %v", res.Err)
		}

		for _, req := range requests {
			for _, msg := range req.Messages {
				if strings.Contains(msg.Text(), "BEFORE_RESET_TURN_1") {
					t.Fatalf("pre-reset turn reappeared in request after Reset(): %#v", req.Messages)
				}
			}
		}

		resumed, err := service.NewRuntime(context.Background(), RuntimeOptions{
			Session: session.StartOptions{Continue: true},
		})
		if err != nil {
			t.Fatalf("NewRuntime(Continue) error = %v", err)
		}
		for _, msg := range resumed.State().Messages {
			if strings.Contains(msg.Text(), "BEFORE_RESET_TURN_1") {
				t.Fatalf("pre-reset turn reappeared on --continue: %#v", resumed.State().Messages)
			}
		}
	})

	t.Run("failed_run_keeps_state_synced_with_manager", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				streamFunc: func(_ context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
					return model.Response{}, errors.New("boom")
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "fail me"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, res := collectRun(t, handle)
		if res.Err == nil {
			t.Fatal("expected error")
		}
		mgrMsgs := runtime.manager.BuildContext().Messages
		rtMsgs := runtime.State().Messages
		if len(rtMsgs) != len(mgrMsgs) || len(res.State.Messages) != len(mgrMsgs) {
			t.Fatalf("state diverged: rt=%d result=%d mgr=%d", len(rtMsgs), len(res.State.Messages), len(mgrMsgs))
		}
	})

	t.Run("concurrent_submit_is_race_free", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		var clientCreates atomic.Int32
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			clientCreates.Add(1)
			return &testGateway{
				streamFunc: func(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
					select {
					case <-time.After(10 * time.Millisecond):
					case <-ctx.Done():
						return model.Response{}, ctx.Err()
					}
					last := req.Messages[len(req.Messages)-1].Text()
					ans := "echo:" + last
					_ = emit(model.StreamEvent{TextDelta: ans})
					return model.Response{Message: model.TextMessage(model.ModelRole, ans), Text: ans}, nil
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}

		const n = 6
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: fmt.Sprintf("turn-%d", i)})
				if err != nil {
					errs <- err
					return
				}
				for range handle.Events {
				}
				res := <-handle.Done
				if res.Err != nil {
					errs <- res.Err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent Submit() error = %v", err)
		}
		if got := clientCreates.Load(); got != 1 {
			t.Fatalf("newClient called %d times, want 1", got)
		}
		if got := len(runtime.State().Transcript); got != n {
			t.Fatalf("transcript len = %d, want %d", got, n)
		}
	})

	t.Run("queued_cancel_does_not_clobber_active_turn_state", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		inModel := make(chan struct{})
		releaseModel := make(chan struct{})
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				streamFunc: func(_ context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
					close(inModel)
					<-releaseModel
					return model.Response{Message: model.TextMessage(model.ModelRole, "turn1-done"), Text: "turn1-done"}, nil
				},
			}
		}, func(config.Runtime) *tool.Registry { return tool.NewRegistry() })

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		// Test in-memory (manager == nil) branch as well so clobbering would wipe r.state outright.
		runtime.manager = nil

		h1, err := runtime.Submit(context.Background(), RunRequest{Prompt: "active-turn"})
		if err != nil {
			t.Fatalf("Submit(1) error = %v", err)
		}
		<-inModel

		ctx2, cancel2 := context.WithCancel(context.Background())
		h2, err := runtime.Submit(ctx2, RunRequest{Prompt: "queued-turn"})
		if err != nil {
			cancel2()
			t.Fatalf("Submit(2) error = %v", err)
		}
		cancel2()
		_, res2 := collectRun(t, h2)
		if !errors.Is(res2.Err, context.Canceled) {
			t.Fatalf("turn 2 err = %v, want context.Canceled", res2.Err)
		}

		// Active turn's in-flight state must remain intact while turn 1 is still executing.
		midState := runtime.State()
		if midState.PendingPrompt != "active-turn" || len(midState.Messages) != 1 {
			t.Fatalf("active turn state clobbered by canceled queued submit: %#v", midState)
		}

		close(releaseModel)
		_, res1 := collectRun(t, h1)
		if res1.Err != nil {
			t.Fatalf("turn 1 err = %v", res1.Err)
		}
		if len(res1.State.Transcript) != 1 || res1.State.Transcript[0].User != "active-turn" {
			t.Fatalf("turn 1 transcript = %#v", res1.State.Transcript)
		}

		// Pre-append failure (gateway == nil) must also preserve prior in-memory r.state.
		runtime.mu.Lock()
		runtime.gateway = nil
		runtime.service.newClient = nil
		runtime.mu.Unlock()
		h3, err := runtime.Submit(context.Background(), RunRequest{Prompt: "missing-gateway"})
		if err != nil {
			t.Fatalf("Submit(3) error = %v", err)
		}
		_, res3 := collectRun(t, h3)
		if res3.Err == nil {
			t.Fatal("expected missing model client error")
		}
		if got := runtime.State(); len(got.Transcript) != 1 || len(got.Messages) != 2 {
			t.Fatalf("pre-append failure wiped prior in-memory state: %#v", got)
		}
	})
}

type funcTool struct {
	def tool.Definition
	run func(ctx context.Context, call tool.Call) (tool.Result, error)
}

func (f funcTool) Definition() tool.Definition { return f.def }
func (f funcTool) Run(ctx context.Context, call tool.Call) (tool.Result, error) {
	return f.run(ctx, call)
}

func TestRepro_BUG_23_MultiToolGroupingMidBatchCancelAndMaxSteps(t *testing.T) {
	t.Run("multi_tool_calls_grouped_into_single_user_message", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		var step2Req model.Request
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(req model.Request, call int) (model.Response, error) {
					if call == 1 {
						c1 := tool.Call{ID: "call-1", Name: "t1", Args: map[string]any{}}
						c2 := tool.Call{ID: "call-2", Name: "t2", Args: map[string]any{}}
						return model.Response{
							Message: model.Message{
								Role:  model.ModelRole,
								Parts: []model.Part{{ToolCall: &c1}, {ToolCall: &c2}},
							},
							ToolCalls: []tool.Call{c1, c2},
						}, nil
					}
					step2Req = req
					return model.Response{Message: model.TextMessage(model.ModelRole, "all done"), Text: "all done"}, nil
				},
			}
		}, func(config.Runtime) *tool.Registry {
			reg := tool.NewRegistry()
			reg.Register(funcTool{
				def: tool.Definition{Name: "t1", Parameters: tool.Parameters{Type: "object"}},
				run: func(_ context.Context, call tool.Call) (tool.Result, error) {
					return tool.TextResult(call, "res-1"), nil
				},
			})
			reg.Register(funcTool{
				def: tool.Definition{Name: "t2", Parameters: tool.Parameters{Type: "object"}},
				run: func(_ context.Context, call tool.Call) (tool.Result, error) {
					return tool.TextResult(call, "res-2"), nil
				},
			})
			return reg
		})

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "run both"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, result := collectRun(t, handle)
		if result.Err != nil {
			t.Fatalf("result.Err = %v", result.Err)
		}
		// Expect: [user prompt, model(2 tool calls), user(2 tool results)] = 3 messages!
		if len(step2Req.Messages) != 3 {
			t.Fatalf("step 2 messages len = %d, want 3: %#v", len(step2Req.Messages), step2Req.Messages)
		}
		toolMsg := step2Req.Messages[2]
		if toolMsg.Role != model.UserRole || len(toolMsg.Parts) != 2 || toolMsg.Parts[0].ToolResult == nil || toolMsg.Parts[1].ToolResult == nil {
			t.Fatalf("grouped tool result message = %#v, want 1 user message with 2 ToolResult parts", toolMsg)
		}
		if toolMsg.Parts[0].ToolResult.CallID != "call-1" || toolMsg.Parts[1].ToolResult.CallID != "call-2" {
			t.Fatalf("tool result call IDs = %#v", toolMsg.Parts)
		}
	})

	t.Run("mid_batch_cancellation_skips_remaining_tools_and_leaves_no_orphan", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		var cancelRun context.CancelFunc
		var tool2Called atomic.Bool

		callNum := 0
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(_ model.Request, _ int) (model.Response, error) {
					callNum++
					if callNum == 1 {
						c1 := tool.Call{ID: "call-1", Name: "t1", Args: map[string]any{}}
						c2 := tool.Call{ID: "call-2", Name: "t2", Args: map[string]any{}}
						return model.Response{
							Message: model.Message{
								Role:  model.ModelRole,
								Parts: []model.Part{{ToolCall: &c1}, {ToolCall: &c2}},
							},
							ToolCalls: []tool.Call{c1, c2},
						}, nil
					}
					return model.Response{Message: model.TextMessage(model.ModelRole, "resumed ok"), Text: "resumed ok"}, nil
				},
			}
		}, func(config.Runtime) *tool.Registry {
			reg := tool.NewRegistry()
			reg.Register(funcTool{
				def: tool.Definition{Name: "t1", Parameters: tool.Parameters{Type: "object"}},
				run: func(_ context.Context, call tool.Call) (tool.Result, error) {
					cancelRun()
					return tool.TextResult(call, "ran-1"), nil
				},
			})
			reg.Register(funcTool{
				def: tool.Definition{Name: "t2", Parameters: tool.Parameters{Type: "object"}},
				run: func(_ context.Context, call tool.Call) (tool.Result, error) {
					tool2Called.Store(true)
					return tool.TextResult(call, "ran-2"), nil
				},
			})
			return reg
		})

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		runCtx, cancel := context.WithCancel(context.Background())
		cancelRun = cancel
		defer cancel()

		handle, err := runtime.Submit(runCtx, RunRequest{Prompt: "run batch"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, res := collectRun(t, handle)
		if !errors.Is(res.Err, context.Canceled) {
			t.Fatalf("result.Err = %v, want context.Canceled", res.Err)
		}
		if tool2Called.Load() {
			t.Fatal("tool 2 executed despite mid-batch cancellation")
		}
		for _, msg := range runtime.manager.BuildContext().Messages {
			for _, p := range msg.Parts {
				if p.ToolCall != nil {
					t.Fatalf("orphaned ToolCall persisted after mid-batch cancel: %#v", msg)
				}
			}
		}

		// Follow-up prompt must succeed cleanly without orphaned ToolCall errors.
		h2, err := runtime.Submit(context.Background(), RunRequest{Prompt: "resume"})
		if err != nil {
			t.Fatalf("Submit(resume) error = %v", err)
		}
		_, res2 := collectRun(t, h2)
		if res2.Err != nil {
			t.Fatalf("resume result.Err = %v", res2.Err)
		}
	})

	t.Run("max_steps_cap_stops_infinite_tool_loop", func(t *testing.T) {
		dir := t.TempDir()
		cfg := testConfig(t, dir)
		var modelCalls atomic.Int32
		service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &testGateway{
				generateFunc: func(_ model.Request, _ int) (model.Response, error) {
					n := modelCalls.Add(1)
					c := tool.Call{ID: fmt.Sprintf("loop-%d", n), Name: "ping", Args: map[string]any{}}
					return model.Response{
						Message:   model.Message{Role: model.ModelRole, Parts: []model.Part{{ToolCall: &c}}},
						ToolCalls: []tool.Call{c},
					}, nil
				},
			}
		}, func(config.Runtime) *tool.Registry {
			reg := tool.NewRegistry()
			reg.Register(funcTool{
				def: tool.Definition{Name: "ping", Parameters: tool.Parameters{Type: "object"}},
				run: func(_ context.Context, call tool.Call) (tool.Result, error) {
					return tool.TextResult(call, "pong"), nil
				},
			})
			return reg
		})

		runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{MaxSteps: 3})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}
		handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "loop forever"})
		if err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
		_, res := collectRun(t, handle)
		if !errors.Is(res.Err, ErrMaxStepsExceeded) {
			t.Fatalf("result.Err = %v, want ErrMaxStepsExceeded", res.Err)
		}
		if got := modelCalls.Load(); got != 3 {
			t.Fatalf("modelCalls = %d, want 3", got)
		}
	})
}

func TestRepro_BUG_30_SecretRedactionEndToEnd(t *testing.T) {
	redact.Default().Reset()
	t.Cleanup(func() { redact.Default().Reset() })

	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	cfg := testConfig(t, dir)
	cfg.Session.Dir = ".fritz/sessions"

	const secretVal = "SUPER_SECRET_BUG30_987654"
	var step int
	service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
				step++
				if step == 1 {
					c1 := tool.Call{
						ID:   "call-secret-1",
						Name: "secret_set",
						Args: map[string]any{"name": "api.key", "value": secretVal},
					}
					c2 := tool.Call{
						ID:   "call-echo-2",
						Name: "echo_secret",
						Args: map[string]any{"note": "verify"},
					}
					return model.Response{
						Message: model.Message{
							Role: model.ModelRole,
							Parts: []model.Part{
								{Text: "Buffered reasoning about " + secretVal, Thought: true},
								{Text: "Storing " + secretVal},
								{ToolCall: &c1},
								{ToolCall: &c2},
							},
						},
						Text:      "Storing " + secretVal,
						ToolCalls: []tool.Call{c1, c2},
					}, nil
				}
				_ = emit(model.StreamEvent{TextDelta: "Saved " + secretVal + " safely."})
				return model.Response{
					Message: model.TextMessage(model.ModelRole, "Saved "+secretVal+" safely."),
					Text:    "Saved " + secretVal + " safely.",
				}, nil
			},
		}
	}, func(config.Runtime) *tool.Registry {
		reg := tool.NewRegistry()
		reg.Register(tool.NewSecretSetTool(dir))
		reg.Register(tool.NewSecretListTool(dir))
		reg.Register(funcTool{
			def: tool.Definition{Name: "echo_secret", Parameters: tool.Parameters{Type: "object"}},
			run: func(_ context.Context, call tool.Call) (tool.Result, error) {
				return tool.Result{
					CallID:  call.ID,
					Name:    call.Name,
					Parts:   []tool.ContentPart{tool.TextPart("tool echoed " + secretVal)},
					Details: tool.EditResultDetails{Diff: "+TOKEN=" + secretVal, FirstChangedLine: 1},
				}, nil
			},
		})
		return reg
	})

	runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}
	handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "store my api key"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	events, res := collectRun(t, handle)
	if res.Err != nil {
		t.Fatalf("result.Err = %v", res.Err)
	}

	// 1. Secret store must have received the real unredacted secret value!
	entry, ok, err := secretstore.New(dir).Get("api.key")
	if err != nil || !ok || entry.Value != secretVal {
		t.Fatalf("secretstore.Get(api.key) = (%#v, %v, %v), want %q", entry, ok, err, secretVal)
	}

	// 2. No emitted event may contain the plaintext secret; verify buffered reasoning
	// and echoed tool output/details were emitted in redacted form.
	var sawRedactedReasoning, sawRedactedEchoTool bool
	for _, ev := range events {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), secretVal) {
			t.Fatalf("emitted agent.Event leaked secret: %s", string(raw))
		}
		if ev.Kind == EventReasoningDelta && strings.Contains(ev.TextDelta, redact.Placeholder) {
			sawRedactedReasoning = true
		}
		if ev.Kind == EventToolCallCompleted && ev.ToolCall != nil && ev.ToolCall.Name == "echo_secret" && ev.ToolResult != nil {
			details, ok := ev.ToolResult.Details.(tool.EditResultDetails)
			if !ok {
				t.Fatalf("echo_secret Details type = %T, want tool.EditResultDetails", ev.ToolResult.Details)
			}
			if !strings.Contains(ev.ToolResult.Text(), redact.Placeholder) || !strings.Contains(details.Diff, redact.Placeholder) {
				t.Fatalf("echo_secret result not redacted: text=%q diff=%q", ev.ToolResult.Text(), details.Diff)
			}
			sawRedactedEchoTool = true
		}
	}
	if !sawRedactedReasoning {
		t.Fatalf("expected redacted EventReasoningDelta for buffered thought; events=%#v", events)
	}
	if !sawRedactedEchoTool {
		t.Fatalf("expected redacted EventToolCallCompleted for echo_secret; events=%#v", events)
	}

	// 3. Persisted session JSONL must not contain the plaintext secret.
	sessionFile := runtime.manager.SessionFile()
	rawSession, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", sessionFile, err)
	}
	if strings.Contains(string(rawSession), secretVal) {
		t.Fatalf("session JSONL leaked secret: %s", string(rawSession))
	}

	// 4. Compaction must scrub secrets from summary and persisted compaction entry.
	_, _ = runtime.manager.AppendPrompt("second turn")
	_, _ = runtime.manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "second reply"), Text: "second reply"})
	_, summary, err := session.Compact(context.Background(), runtime.manager, &testGateway{
		generateFunc: func(_ model.Request, _ int) (model.Response, error) {
			return model.Response{
				Message: model.TextMessage(model.ModelRole, "User stored key "+secretVal),
				Text:    "User stored key " + secretVal,
			}, nil
		},
	}, "m", 1, "")
	if err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if strings.Contains(summary, secretVal) {
		t.Fatalf("compaction summary leaked secret: %q", summary)
	}
	rawSessionAfterCompact, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatalf("ReadFile(%s) after compact error = %v", sessionFile, err)
	}
	if strings.Contains(string(rawSessionAfterCompact), secretVal) {
		t.Fatalf("session JSONL leaked secret after compaction: %s", string(rawSessionAfterCompact))
	}

	// 5. After resetting redact (simulating process restart), constructing secret tools
	// reloads existing secrets from secretstore into redact.
	redact.Default().Reset()
	_ = tool.NewSecretSetTool(dir)
	if got := redact.String("token=" + secretVal); strings.Contains(got, secretVal) {
		t.Fatalf("pre-existing stored secret was not re-registered on NewSecretSetTool: %q", got)
	}

	// 6. Fallback Generate path must also register secret_set args before emitting
	// non-streamed ReasoningText.
	redact.Default().Reset()
	const fallbackSecret = "FALLBACK_SECRET_BUG30_444333"
	var fbStep int
	fbService := NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
				return model.Response{}, errors.ErrUnsupported
			},
			generateFunc: func(_ model.Request, _ int) (model.Response, error) {
				fbStep++
				if fbStep == 1 {
					c := tool.Call{ID: "call-fb-1", Name: "secret_set", Args: map[string]any{"name": "fb.key", "value": fallbackSecret}}
					return model.Response{
						Message: model.Message{
							Role: model.ModelRole,
							Parts: []model.Part{
								{Text: "Fallback thought " + fallbackSecret, Thought: true},
								{ToolCall: &c},
							},
						},
						ToolCalls: []tool.Call{c},
					}, nil
				}
				return model.Response{Message: model.TextMessage(model.ModelRole, "done"), Text: "done"}, nil
			},
		}
	}, func(config.Runtime) *tool.Registry {
		reg := tool.NewRegistry()
		reg.Register(tool.NewSecretSetTool(dir))
		return reg
	})
	fbRT, err := fbService.NewRuntime(context.Background(), RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime(fallback) error = %v", err)
	}
	fbHandle, err := fbRT.Submit(context.Background(), RunRequest{Prompt: "store fallback secret"})
	if err != nil {
		t.Fatalf("Submit(fallback) error = %v", err)
	}
	fbEvents, fbRes := collectRun(t, fbHandle)
	if fbRes.Err != nil {
		t.Fatalf("fallback result.Err = %v", fbRes.Err)
	}
	sawFBReasoning := false
	for _, ev := range fbEvents {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), fallbackSecret) {
			t.Fatalf("fallback event leaked secret: %s", string(raw))
		}
		if ev.Kind == EventReasoningDelta && strings.Contains(ev.TextDelta, redact.Placeholder) {
			sawFBReasoning = true
		}
	}
	if !sawFBReasoning {
		t.Fatalf("expected redacted EventReasoningDelta in fallback path; events=%#v", fbEvents)
	}
}

func TestRepro_BUG_37_PerStepMessageIDsAndCloseBeforeTools(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var call int
	service := NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
				call++
				if call == 1 {
					_ = emit(model.StreamEvent{TextDelta: "checking..."})
					c := tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}}
					return model.Response{
						Message: model.Message{
							Role: model.ModelRole,
							Parts: []model.Part{
								{Text: "checking..."},
								{ToolCall: &c},
							},
						},
						Text:      "checking...",
						ToolCalls: []tool.Call{c},
					}, nil
				}
				_ = emit(model.StreamEvent{TextDelta: "done"})
				return model.Response{
					Message: model.TextMessage(model.ModelRole, "done"),
					Text:    "done",
				}, nil
			},
		}
	}, func(config.Runtime) *tool.Registry {
		reg := tool.NewRegistry()
		reg.Register(tool.NewReadTool(dir, 1024))
		return reg
	})

	runtime, err := service.NewRuntime(context.Background(), RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}
	handle, err := runtime.Submit(context.Background(), RunRequest{Prompt: "check README"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	events, res := collectRun(t, handle)
	if res.Err != nil {
		t.Fatalf("result.Err = %v", res.Err)
	}

	assertKinds(t, events,
		EventRunStarted,
		EventStepStarted,
		EventTextDelta,
		EventMessageCompleted,
		EventToolCallStarted,
		EventToolCallCompleted,
		EventStepFinished,
		EventStepStarted,
		EventTextDelta,
		EventMessageCompleted,
		EventStepFinished,
		EventRunFinished,
	)

	// Verify distinct per-step MessageIDs.
	var step1MsgID, step2MsgID string
	for _, ev := range events {
		if ev.Kind == EventMessageCompleted {
			if ev.Step == 1 {
				step1MsgID = ev.MessageID
			} else if ev.Step == 2 {
				step2MsgID = ev.MessageID
			}
		}
	}
	if step1MsgID == "" || step2MsgID == "" || step1MsgID == step2MsgID {
		t.Fatalf("expected distinct per-step MessageIDs, got step1=%q step2=%q", step1MsgID, step2MsgID)
	}
}

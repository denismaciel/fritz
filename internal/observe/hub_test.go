package observe

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"fritz/internal/agent"
	"fritz/internal/chat"
	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/model"
	"fritz/internal/redact"
	"fritz/internal/tool"
)

func TestHubSubscribeReplaysBufferedEvents(t *testing.T) {
	hub := NewHub(10, 5)
	hub.StartRun("run-1", "hello")
	hub.Publish(engine.Event{RunID: "run-1", Kind: engine.EventRunStarted})
	hub.Publish(engine.Event{RunID: "run-1", Kind: engine.EventRunFinished})
	hub.FinishSubscribers("run-1")

	events, unsubscribe, ok := hub.Subscribe("run-1")
	defer unsubscribe()
	if !ok {
		t.Fatal("Subscribe() ok = false")
	}

	var kinds []engine.EventKind
	for event := range events {
		kinds = append(kinds, event.Kind)
	}
	if len(kinds) != 2 {
		t.Fatalf("got %d events, want 2", len(kinds))
	}
	if kinds[0] != engine.EventRunStarted || kinds[1] != engine.EventRunFinished {
		t.Fatalf("kinds = %#v", kinds)
	}
}

func TestHubPublishDoesNotBlockOnFullSubscriber(t *testing.T) {
	hub := NewHub(10, 5)
	hub.StartRun("run-1", "hello")
	events, unsubscribe, ok := hub.Subscribe("run-1")
	defer unsubscribe()
	if !ok {
		t.Fatal("Subscribe() ok = false")
	}
	for i := 0; i < cap(events)+10; i++ {
		hub.Publish(engine.Event{RunID: "run-1", Kind: engine.EventTextDelta})
	}
}

func TestRepro_BUG_09(t *testing.T) {
	t.Run("sequential_prune_wipes_all_finished_runs", func(t *testing.T) {
		hub := NewHub(16, 2)

		for _, id := range []string{"run-1", "run-2"} {
			hub.StartRun(id, "prompt "+id)
			hub.Publish(engine.Event{RunID: id, Kind: engine.EventRunFinished})
			hub.FinishSubscribers(id)
		}

		// Starting a 3rd run pushes len(h.order)=3 > keepRuns=2.
		// Only the oldest finished run (run-1) should be pruned; run-2 and run-3 must remain.
		hub.StartRun("run-3", "prompt run-3")

		runs := hub.ListRuns()
		if len(runs) != 2 {
			t.Fatalf("ListRuns() returned %d runs (%+v), want 2 (run-2 and run-3)", len(runs), runs)
		}
		seen := map[string]bool{}
		for _, r := range runs {
			seen[r.ID] = true
		}
		if !seen["run-2"] || !seen["run-3"] {
			t.Fatalf("unexpected remaining runs: %+v", runs)
		}
	})

	t.Run("prune_on_terminal_event_wipes_history_and_hangs_live_subscriber", func(t *testing.T) {
		hub := NewHub(16, 2)

		// Start 3 concurrent runs (> keepRuns=2); all stay in h.order while running.
		hub.StartRun("run-1", "first")
		hub.StartRun("run-2", "second")
		hub.StartRun("run-3", "third")

		events, unsubscribe, ok := hub.Subscribe("run-1")
		if !ok {
			t.Fatal("Subscribe(run-1) ok = false")
		}
		defer unsubscribe()

		// Finish run-3 and run-2 first (h.order starts as [run-1, run-2, run-3]).
		hub.Publish(engine.Event{RunID: "run-3", Kind: engine.EventRunFinished})
		hub.FinishSubscribers("run-3")
		hub.Publish(engine.Event{RunID: "run-2", Kind: engine.EventRunFinished})
		hub.FinishSubscribers("run-2")

		// Now finish run-1 in the exact order observe.Session.Submit uses:
		// Publish(terminal) followed by defer FinishSubscribers(run.ID).
		hub.Publish(engine.Event{RunID: "run-1", Kind: engine.EventRunFinished})
		hub.FinishSubscribers("run-1")

		runs := hub.ListRuns()
		if len(runs) != 2 {
			t.Errorf("ListRuns() returned %d runs (%+v), want 2", len(runs), runs)
		}

		// Drain the terminal event.
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("subscriber channel closed before delivering EventRunFinished")
			}
			if ev.Kind != engine.EventRunFinished {
				t.Fatalf("got event kind %q, want %q", ev.Kind, engine.EventRunFinished)
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatal("timed out waiting for EventRunFinished")
		}

		// Subscriber channel must close after FinishSubscribers("run-1").
		select {
		case ev, ok := <-events:
			if ok {
				t.Fatalf("unexpected extra event %+v after EventRunFinished", ev)
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatal(`live subscriber channel never closed after FinishSubscribers("run-1")`)
		}
	})

	t.Run("oldest_run_with_active_subscriber_not_evicted_before_finish_subscribers", func(t *testing.T) {
		hub := NewHub(16, 2)
		hub.StartRun("run-1", "oldest")
		hub.StartRun("run-2", "middle")
		hub.StartRun("run-3", "newest")

		events, unsubscribe, ok := hub.Subscribe("run-1")
		if !ok {
			t.Fatal("Subscribe(run-1) ok = false")
		}
		defer unsubscribe()

		// run-1 finishes while run-2 and run-3 are still running.
		// Publish must NOT evict run-1 while it has active subscribers.
		hub.Publish(engine.Event{RunID: "run-1", Kind: engine.EventRunFinished})
		hub.FinishSubscribers("run-1")

		// Subscriber must receive EventRunFinished and then observe channel close.
		var got []engine.EventKind
		done := make(chan struct{})
		go func() {
			defer close(done)
			for ev := range events {
				got = append(got, ev.Kind)
			}
		}()
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			t.Fatal("subscriber hung because run-1 was evicted before FinishSubscribers")
		}
		if len(got) != 1 || got[0] != engine.EventRunFinished {
			t.Fatalf("subscriber got %#v, want [EventRunFinished]", got)
		}

		// After FinishSubscribers closed subscribers, run-1 should now be pruned leaving run-2 & run-3.
		runs := hub.ListRuns()
		if len(runs) != 2 {
			t.Fatalf("ListRuns() returned %d runs (%+v), want 2", len(runs), runs)
		}
	})
}

func TestHubSlowSubscriberReceivesTerminalEvent(t *testing.T) {
	hub := NewHub(16, 5)
	hub.StartRun("run-slow", "slow")
	events, unsubscribe, ok := hub.Subscribe("run-slow")
	if !ok {
		t.Fatal("Subscribe() ok = false")
	}
	defer unsubscribe()

	// Flood far past the subscriber buffer before publishing EventRunFinished.
	for i := 0; i < cap(events)+50; i++ {
		hub.Publish(engine.Event{RunID: "run-slow", Kind: engine.EventTextDelta, TextDelta: "x"})
	}
	hub.Publish(engine.Event{RunID: "run-slow", Kind: engine.EventRunFinished})
	hub.FinishSubscribers("run-slow")

	var lastKind engine.EventKind
	for ev := range events {
		lastKind = ev.Kind
	}
	if lastKind != engine.EventRunFinished {
		t.Fatalf("lastKind = %q, want %q", lastKind, engine.EventRunFinished)
	}
}

func TestHubConcurrentPublishSubscribeFinish_Race(t *testing.T) {
	hub := NewHub(32, 4)
	var wg sync.WaitGroup
	for r := 0; r < 8; r++ {
		runID := fmt.Sprintf("run-%d", r)
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			hub.StartRun(id, "prompt "+id)
			var subWG sync.WaitGroup
			for s := 0; s < 3; s++ {
				subWG.Add(1)
				go func() {
					defer subWG.Done()
					ch, unsub, ok := hub.Subscribe(id)
					defer unsub()
					if !ok {
						return
					}
					for range ch {
					}
				}()
			}
			for i := 0; i < 40; i++ {
				hub.Publish(engine.Event{
					RunID:     id,
					Kind:      engine.EventTextDelta,
					TextDelta: "delta",
				})
				_ = hub.ListRuns()
			}
			hub.Publish(engine.Event{RunID: id, Kind: engine.EventRunFinished})
			hub.FinishSubscribers(id)
			subWG.Wait()
		}(runID)
	}
	wg.Wait()
}

func TestHubScrubsSecrets_BUG_30(t *testing.T) {
	redact.Default().Reset()
	t.Cleanup(func() { redact.Default().Reset() })

	const secretVal = "SUPER_SECRET_HUB_987654"
	redact.Register("REGISTERED_PROMPT_SECRET_42")

	hub := NewHub(32, 10)
	hub.StartRun("run-sec", "save REGISTERED_PROMPT_SECRET_42 please")

	sub, unsub, ok := hub.Subscribe("run-sec")
	if !ok {
		t.Fatal("Subscribe() ok = false")
	}
	defer unsub()

	hub.Publish(engine.Event{
		RunID: "run-sec",
		Kind:  engine.EventToolCallStarted,
		ToolCall: &tool.Call{
			ID:   "call-1",
			Name: "secret_set",
			Args: map[string]any{"name": "api.key", "value": secretVal},
		},
	})
	hub.Publish(engine.Event{
		RunID: "run-sec",
		Kind:  engine.EventToolCallCompleted,
		ToolCall: &tool.Call{
			ID:   "call-1",
			Name: "secret_set",
		},
		ToolResult: &tool.Result{
			CallID:  "call-1",
			Name:    "secret_set",
			Parts:   []tool.ContentPart{tool.TextPart("stored " + secretVal)},
			Details: tool.EditResultDetails{Diff: "+ " + secretVal},
		},
	})
	hub.Publish(engine.Event{
		RunID:     "run-sec",
		Kind:      engine.EventTextDelta,
		TextDelta: "done with " + secretVal,
	})
	hub.Publish(engine.Event{
		RunID:   "run-sec",
		Kind:    engine.EventMessageCompleted,
		Message: &model.Message{Role: model.ModelRole, Parts: []model.Part{{Text: "final " + secretVal}}},
	})
	hub.Publish(engine.Event{
		RunID: "run-sec",
		Kind:  engine.EventRunFailed,
		Error: "failed exposing " + secretVal,
	})
	hub.FinishSubscribers("run-sec")

	// Check prompt snippet redaction.
	runs := hub.ListRuns()
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	if strings.Contains(runs[0].Prompt, "REGISTERED_PROMPT_SECRET_42") {
		t.Fatalf("RunInfo.Prompt leaked secret: %q", runs[0].Prompt)
	}
	if !strings.Contains(runs[0].Prompt, redact.Placeholder) {
		t.Fatalf("RunInfo.Prompt missing placeholder: %q", runs[0].Prompt)
	}

	// Check live subscriber events.
	for ev := range sub {
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), secretVal) {
			t.Fatalf("live subscriber event leaked secret: %s", string(raw))
		}
	}

	// Check replay buffer events.
	replay, unsub2, ok := hub.Subscribe("run-sec")
	if !ok {
		t.Fatal("replay Subscribe() ok = false")
	}
	defer unsub2()
	var count int
	for ev := range replay {
		count++
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), secretVal) {
			t.Fatalf("replay buffer event leaked secret: %s", string(raw))
		}
	}
	if count != 5 {
		t.Fatalf("replay count = %d, want 5", count)
	}
}

type bug10TestGateway struct {
	streamFunc func(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error)
}

func (g *bug10TestGateway) Generate(_ context.Context, _ model.Request) (model.Response, error) {
	return model.Response{}, nil
}

func (g *bug10TestGateway) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	return g.streamFunc(ctx, req, emit)
}

type bug10FakeBaseService struct {
	session  *bug10FakeBaseSession
	canceled []string
}

func (s *bug10FakeBaseService) Start(_ context.Context, _ engine.SessionOptions) (engine.Session, error) {
	return s.session, nil
}

func (s *bug10FakeBaseService) Cancel(runID string) bool {
	s.canceled = append(s.canceled, runID)
	return true
}

type bug10FakeBaseSession struct {
	count    int
	resetCnt int
	canceled []string
}

func (s *bug10FakeBaseSession) Submit(ctx context.Context, _ engine.RunRequest) (engine.Run, error) {
	events := make(chan engine.Event, s.count+2)
	done := make(chan engine.RunResult, 1)
	runID := "run-bug10-observe"
	go func() {
		defer close(events)
		defer close(done)
		events <- engine.Event{RunID: runID, Kind: engine.EventRunStarted}
		for i := 0; i < s.count; i++ {
			select {
			case <-ctx.Done():
				done <- engine.RunResult{Err: ctx.Err()}
				return
			case events <- engine.Event{RunID: runID, Kind: engine.EventTextDelta, TextDelta: "x"}:
			}
		}
		done <- engine.RunResult{}
	}()
	return engine.Run{ID: runID, Events: events, Done: done}, nil
}

func (s *bug10FakeBaseSession) Reset()            { s.resetCnt++ }
func (s *bug10FakeBaseSession) State() chat.State { return chat.NewState() }
func (s *bug10FakeBaseSession) CancelRun(runID string) bool {
	s.canceled = append(s.canceled, runID)
	return true
}

func TestRepro_BUG_10(t *testing.T) {
	t.Run("agent_runtime_cancel_without_drain", func(t *testing.T) {
		dir := t.TempDir()
		cfg := config.Resolve(config.Sources{
			Defaults: config.DefaultSource(),
			Env: config.Source{
				GeminiAPIKey: "test-key",
				Session:      config.SessionConfigSource{Dir: dir},
			},
		})

		bufferFull := make(chan struct{})
		service := agent.NewService(dir, cfg, func(_ config.Runtime) model.Client {
			return &bug10TestGateway{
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

		runtime, err := service.NewRuntime(context.Background(), agent.RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime() error = %v", err)
		}

		runCtx, cancel := context.WithCancel(context.Background())
		handle, err := runtime.Submit(runCtx, agent.RunRequest{Prompt: "hi"})
		if err != nil {
			cancel()
			t.Fatalf("Submit() error = %v", err)
		}
		t.Cleanup(func() {
			cancel()
			for range handle.Events {
			}
		})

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
		case <-handle.Done:
			if service.Cancel(handle.ID) {
				t.Fatalf("run %s remained registered in Service.runs after Done", handle.ID)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("deadlock: agent.Runtime.execute did not finish within 500ms after ctx cancel without draining handle.Events")
		}
	})

	t.Run("observe_session_cancel_without_drain", func(t *testing.T) {
		hub := NewHub(512, 20)
		svc := WrapService(&bug10FakeBaseService{session: &bug10FakeBaseSession{count: 40}}, hub)
		sess, err := svc.Start(context.Background(), engine.SessionOptions{})
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}

		runCtx, cancel := context.WithCancel(context.Background())
		run, err := sess.Submit(runCtx, engine.RunRequest{Prompt: "hi"})
		if err != nil {
			cancel()
			t.Fatalf("Submit() error = %v", err)
		}
		subEvents, unsubscribe, ok := hub.Subscribe(run.ID)
		if !ok {
			t.Fatalf("Subscribe(%q) ok = false", run.ID)
		}
		t.Cleanup(unsubscribe)
		t.Cleanup(func() {
			cancel()
			for range run.Events {
			}
		})

		if _, ok := <-run.Events; !ok {
			t.Fatal("run.Events closed unexpectedly before first event")
		}

		// Wait until 34 events are published to the hub: 1 consumed + 32 buffered in observe's events chan
		// means the 34th event has reached the send in observe.Session.Submit.
		deadline := time.After(2 * time.Second)
		for seen := 0; seen < 34; seen++ {
			select {
			case _, ok := <-subEvents:
				if !ok {
					t.Fatalf("subscriber closed early after %d events", seen)
				}
			case <-deadline:
				t.Fatalf("timed out waiting for observe hub to publish 34 events (got %d)", seen)
			}
		}

		cancel()

		done := make(chan struct{})
		go func() {
			for range subEvents {
			}
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("deadlock: observe.Session.Submit did not call FinishSubscribers within 500ms after ctx cancel without draining run.Events")
		}
	})
}

func TestObserveServicePassthroughMethods(t *testing.T) {
	baseSess := &bug10FakeBaseSession{count: 2}
	baseSvc := &bug10FakeBaseService{session: baseSess}

	// Nil hub passes run through directly.
	svcNoHub := WrapService(baseSvc, nil)
	sessNoHub, err := svcNoHub.Start(context.Background(), engine.SessionOptions{})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	run, err := sessNoHub.Submit(context.Background(), engine.RunRequest{Prompt: "hello"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	for range run.Events {
	}
	<-run.Done

	if !svcNoHub.Cancel("run-1") {
		t.Fatal("Cancel() = false")
	}
	if !sessNoHub.CancelRun("run-1") {
		t.Fatal("CancelRun() = false")
	}
	sessNoHub.Reset()
	_ = sessNoHub.State()
	if baseSess.resetCnt != 1 {
		t.Fatalf("resetCnt = %d, want 1", baseSess.resetCnt)
	}
}

package heartbeat

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fritz/internal/chat"
	"fritz/internal/engine"
	"fritz/internal/ingress"
	"fritz/internal/model"
)

func TestQueueCoalescesByTarget(t *testing.T) {
	q := NewQueue()
	if !q.Enqueue(Wake{TargetKey: "a", Reason: "one"}) {
		t.Fatal("first enqueue = false")
	}
	if q.Enqueue(Wake{TargetKey: "a", Reason: "two"}) {
		t.Fatal("second enqueue = true")
	}
	if !q.Enqueue(Wake{TargetKey: "b"}) {
		t.Fatal("third enqueue = false")
	}
	first, ok := q.Dequeue()
	if !ok || first.TargetKey != "a" {
		t.Fatalf("first = %#v %t", first, ok)
	}
	if !strings.Contains(first.Reason, "one") || !strings.Contains(first.Reason, "two") {
		t.Fatalf("merged reason lost co-timed wake: %q", first.Reason)
	}
	second, ok := q.Dequeue()
	if !ok || second.TargetKey != "b" {
		t.Fatalf("second = %#v %t", second, ok)
	}
}

func TestJSONStoreRoundTrip(t *testing.T) {
	store := NewJSONStoreAt(filepath.Join(t.TempDir(), "heartbeat.json"))
	want := State{
		Version:   1,
		LastTick:  "2026-04-03T00:00:00Z",
		LastRunAt: "2026-04-03T00:00:00Z",
		Pending:   []Wake{{TargetKey: "slack:im:T1:D1:123.45", Channel: "slack", ChatID: "D1", ThreadTS: "123.45", PendingText: "hello"}},
	}
	if err := store.Save(want); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got.LastTick != want.LastTick || len(got.Pending) != 1 || got.Pending[0].TargetKey != "slack:im:T1:D1:123.45" || got.Pending[0].ThreadTS != "123.45" || got.Pending[0].PendingText != "hello" {
		t.Fatalf("got = %#v", got)
	}
}

func TestInterpretNoOp(t *testing.T) {
	if got := Interpret(" HEARTBEAT_OK "); got.Actionable {
		t.Fatalf("got = %#v", got)
	}
	if got := Interpret("work"); !got.Actionable || got.Text != "work" {
		t.Fatalf("got = %#v", got)
	}
}

func TestManagerTickSendsOnlyActionable(t *testing.T) {
	source := fakeSource{wakes: []Wake{{TargetKey: "a"}, {TargetKey: "b"}}}
	runner := &fakeRunner{
		results: map[string]Result{
			"a": Interpret(NoOpSentinel),
			"b": Interpret("send this"),
		},
	}
	sender := &fakeSender{}
	store := NewJSONStoreAt(filepath.Join(t.TempDir(), "heartbeat.json"))
	manager, err := NewManager(time.Minute, source, runner, sender, store)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	manager.now = func() time.Time { return time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC) }
	if err := manager.Tick(context.Background()); err != nil {
		t.Fatalf("Tick() error = %v", err)
	}
	if len(sender.sent) != 1 || sender.sent[0].Text != "send this" || sender.sent[0].Wake.TargetKey != "b" {
		t.Fatalf("sent = %#v", sender.sent)
	}
}

func TestManagerRequeuesOnSendFailure(t *testing.T) {
	source := fakeSource{wakes: []Wake{{TargetKey: "a"}}}
	runner := &fakeRunner{results: map[string]Result{"a": Interpret("send this")}}
	sender := &fakeSender{err: errors.New("boom")}
	store := NewJSONStoreAt(filepath.Join(t.TempDir(), "heartbeat.json"))
	manager, err := NewManager(time.Minute, source, runner, sender, store)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	err = manager.Tick(context.Background())
	if err == nil || err.Error() != "boom" {
		t.Fatalf("Tick() err = %v", err)
	}
	state, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(state.Pending) != 1 || state.Pending[0].TargetKey != "a" || state.Pending[0].PendingText != "send this" {
		t.Fatalf("state = %#v", state)
	}
}

func TestManagerSendFailureDoesNotReplayRunnerAndPersistsBeforeSend(t *testing.T) {
	store := NewJSONStoreAt(filepath.Join(t.TempDir(), "heartbeat.json"))
	var runCount atomic.Int32
	runner := runnerFunc(func(_ context.Context, wake Wake) (Result, error) {
		runCount.Add(1)
		return Interpret("deliver: " + wake.Reason), nil
	})

	var pendingDuringSend int
	var sendCalls atomic.Int32
	sender := senderFunc(func(_ context.Context, wake Wake, text string) error {
		call := sendCalls.Add(1)
		st, err := store.Load()
		if err != nil {
			return err
		}
		if call == 1 {
			pendingDuringSend = len(st.Pending)
			return errors.New("transient send error")
		}
		return nil
	})

	manager, err := NewManager(time.Minute, NullSource{}, runner, sender, store)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	manager.Enqueue(Wake{TargetKey: "telegram:dm:1", Channel: "telegram", ChatID: "1", Reason: "first reminder"})

	if err := manager.Tick(context.Background()); err == nil {
		t.Fatal("tick 1 expected send error")
	}
	if pendingDuringSend != 0 {
		t.Fatalf("expected wake persisted as removed before Send, saw %d pending on disk", pendingDuringSend)
	}
	if runCount.Load() != 1 {
		t.Fatalf("runCount after tick 1 = %d, want 1", runCount.Load())
	}

	// Retry tick: must NOT re-run runner, only retry Send.
	if err := manager.Tick(context.Background()); err != nil {
		t.Fatalf("tick 2 error = %v", err)
	}
	if runCount.Load() != 1 {
		t.Fatalf("runner replayed on send retry: runCount = %d, want 1", runCount.Load())
	}
	if sendCalls.Load() != 2 {
		t.Fatalf("sendCalls = %d, want 2", sendCalls.Load())
	}
}

func TestManagerSendRetryAlsoProcessesNewlyMergedReason(t *testing.T) {
	store := NewJSONStoreAt(filepath.Join(t.TempDir(), "heartbeat.json"))
	var reasonsSeen []string
	runner := runnerFunc(func(_ context.Context, wake Wake) (Result, error) {
		reasonsSeen = append(reasonsSeen, wake.Reason)
		return Interpret("msg:" + wake.Reason), nil
	})

	var sent []string
	failFirst := true
	sender := senderFunc(func(_ context.Context, wake Wake, text string) error {
		if failFirst {
			failFirst = false
			return errors.New("temporary failure")
		}
		sent = append(sent, text)
		return nil
	})

	manager, err := NewManager(time.Minute, NullSource{}, runner, sender, store)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	manager.Enqueue(Wake{TargetKey: "telegram:dm:1", Reason: "r1"})
	if err := manager.Tick(context.Background()); err == nil {
		t.Fatal("tick 1 expected error")
	}
	// New reminder arrives for same target while r1's PendingText is queued for send retry.
	manager.Enqueue(Wake{TargetKey: "telegram:dm:1", Reason: "r2"})
	if err := manager.Tick(context.Background()); err != nil {
		t.Fatalf("tick 2 error = %v", err)
	}
	if len(reasonsSeen) != 2 || reasonsSeen[0] != "r1" || reasonsSeen[1] != "r2" {
		t.Fatalf("reasonsSeen = %#v, want [r1 r2]", reasonsSeen)
	}
	if len(sent) != 2 || sent[0] != "msg:r1" || sent[1] != "msg:r2" {
		t.Fatalf("sent = %#v, want [msg:r1 msg:r2]", sent)
	}
}

func TestManagerCotimedSameTargetRemindersMerged(t *testing.T) {
	source := fakeSource{wakes: []Wake{
		{TargetKey: "telegram:dm:7", Channel: "telegram", ChatID: "7", Reason: "Reminder 1"},
		{TargetKey: "telegram:dm:7", Channel: "telegram", ChatID: "7", Reason: "Reminder 2"},
	}}
	var seenReason string
	runner := runnerFunc(func(_ context.Context, wake Wake) (Result, error) {
		seenReason = wake.Reason
		return Interpret("both: " + wake.Reason), nil
	})
	sender := &fakeSender{}
	manager, err := NewManager(time.Minute, source, runner, sender, nil)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	if err := manager.Tick(context.Background()); err != nil {
		t.Fatalf("Tick() error = %v", err)
	}
	if !strings.Contains(seenReason, "Reminder 1") || !strings.Contains(seenReason, "Reminder 2") {
		t.Fatalf("co-timed reminders not merged: %q", seenReason)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sent = %#v", sender.sent)
	}
}

func TestManagerTickDoesNotStarveOtherWakesOnFailure(t *testing.T) {
	runner := runnerFunc(func(_ context.Context, wake Wake) (Result, error) {
		if wake.TargetKey == "a" {
			return Result{}, errors.New("runner failed for a")
		}
		return Interpret("ok-" + wake.TargetKey), nil
	})
	sender := &fakeSender{}
	manager, err := NewManager(time.Minute, NullSource{}, runner, sender, nil)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	manager.Enqueue(Wake{TargetKey: "a"})
	manager.Enqueue(Wake{TargetKey: "b"})
	manager.Enqueue(Wake{TargetKey: "c"})

	err = manager.Tick(context.Background())
	if err == nil {
		t.Fatal("expected error from wake a")
	}
	if len(sender.sent) != 2 || sender.sent[0].Wake.TargetKey != "b" || sender.sent[1].Wake.TargetKey != "c" {
		t.Fatalf("wakes b and c were starved: sent = %#v", sender.sent)
	}
	// Wake a remains queued for future retry.
	if manager.queue.Len() != 1 {
		t.Fatalf("queue len = %d, want 1", manager.queue.Len())
	}
}

func TestMultiSourcePartialErrorPreservesHealthyWakes(t *testing.T) {
	src := CombineSources(
		fakeSource{err: errors.New("source 1 down")},
		fakeSource{wakes: []Wake{{TargetKey: "healthy", Reason: "ping"}}},
	)
	runner := &fakeRunner{results: map[string]Result{"healthy": Interpret("pong")}}
	sender := &fakeSender{}
	manager, err := NewManager(time.Minute, src, runner, sender, nil)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	err = manager.Tick(context.Background())
	if err == nil {
		t.Fatal("expected source 1 error")
	}
	if len(sender.sent) != 1 || sender.sent[0].Wake.TargetKey != "healthy" {
		t.Fatalf("healthy source wake dropped: sent = %#v", sender.sent)
	}
}

func TestManagerRunRecoversFromTransientErrorsAndStopsOnCancel(t *testing.T) {
	var attempts atomic.Int32
	delivered := make(chan string, 2)
	var errCount atomic.Int32

	source := sourceFunc(func(_ context.Context, _ time.Time) ([]Wake, error) {
		if attempts.Load() == 0 {
			return []Wake{{TargetKey: "a", Reason: "check"}}, nil
		}
		return nil, nil
	})
	runner := runnerFunc(func(_ context.Context, wake Wake) (Result, error) {
		if attempts.Add(1) == 1 {
			return Result{}, errors.New("transient llm 503")
		}
		return Interpret("recovered!"), nil
	})
	sender := senderFunc(func(_ context.Context, _ Wake, text string) error {
		delivered <- text
		return nil
	})

	manager, err := NewManager(15*time.Millisecond, source, runner, sender, nil)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	manager.WithErrorHandler(func(err error) {
		if err != nil {
			errCount.Add(1)
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- manager.Run(ctx)
	}()

	select {
	case msg := <-delivered:
		if msg != "recovered!" {
			t.Fatalf("delivered = %q, want recovered!", msg)
		}
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("Manager.Run died on first error instead of recovering on tick 2")
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not exit after cancel")
	}
	if errCount.Load() < 1 {
		t.Fatalf("expected error handler to be invoked on transient error, got %d", errCount.Load())
	}
}

func TestManagerRunConcurrentEnqueueFairnessRace(t *testing.T) {
	store := NewJSONStoreAt(filepath.Join(t.TempDir(), "heartbeat.json"))
	var mu sync.Mutex
	delivered := map[string]int{}
	runner := runnerFunc(func(_ context.Context, wake Wake) (Result, error) {
		return Interpret("ok:" + wake.TargetKey), nil
	})
	sender := senderFunc(func(_ context.Context, wake Wake, _ string) error {
		mu.Lock()
		delivered[wake.TargetKey]++
		mu.Unlock()
		return nil
	})

	// Very long interval proves wakeCh processes enqueued wakes without waiting for interval.
	manager, err := NewManager(time.Hour, NullSource{}, runner, sender, store)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- manager.Run(ctx)
	}()

	const total = 8
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			manager.Enqueue(Wake{TargetKey: fmt.Sprintf("target-%d", i), Reason: "due"})
		}(i)
	}
	wg.Wait()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := len(delivered)
		mu.Unlock()
		if got == total {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-runDone

	mu.Lock()
	got := len(delivered)
	mu.Unlock()
	if got != total {
		t.Fatalf("delivered %d/%d wakes promptly", got, total)
	}
}

func TestManagerChannelFilteringSkipsForeignWakes(t *testing.T) {
	var seenCtxChannel string
	source := sourceFunc(func(ctx context.Context, _ time.Time) ([]Wake, error) {
		seenCtxChannel = ChannelFromContext(ctx)
		return []Wake{
			{TargetKey: "telegram:dm:1", Channel: "telegram", ChatID: "1"},
			{TargetKey: "slack:im:T1:D1:123.45", Channel: "slack", ChatID: "D1", ThreadTS: "123.45"},
		}, nil
	})
	runner := &fakeRunner{results: map[string]Result{
		"telegram:dm:1":         Interpret("tg ok"),
		"slack:im:T1:D1:123.45": Interpret("slack should not run"),
	}}
	sender := &fakeSender{}
	manager, err := NewManager(time.Minute, source, runner, sender, nil)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	manager.WithChannel("telegram")

	if err := manager.Tick(context.Background()); err != nil {
		t.Fatalf("Tick() error = %v", err)
	}
	if seenCtxChannel != "telegram" {
		t.Fatalf("ChannelFromContext = %q, want telegram", seenCtxChannel)
	}
	if len(sender.sent) != 1 || sender.sent[0].Wake.Channel != "telegram" {
		t.Fatalf("sent = %#v, want only telegram wake", sender.sent)
	}
}

func TestSessionRunnerRoleFilteringDoesNotLeakUserToolOrPriorTurn(t *testing.T) {
	userMsg := model.TextMessage(model.UserRole, "Heartbeat check prompt")
	toolMsg := model.TextMessage(model.Role("tool"), "secret tool output")
	oldModelMsg := model.TextMessage(model.ModelRole, "previous turn reply")

	// Case 1: Only user/tool messages after prior turn -> MUST return Actionable=false.
	svcNoModel := fakeEngineService{
		events: []engine.Event{
			{Kind: engine.EventMessageCompleted, Message: &userMsg},
			{Kind: engine.EventMessageCompleted, Message: &toolMsg},
		},
		result: engine.RunResult{
			State: chat.State{
				Messages: []model.Message{
					model.TextMessage(model.UserRole, "old question"),
					oldModelMsg,
					userMsg,
					toolMsg,
				},
			},
		},
	}
	runner := SessionRunner{Service: svcNoModel, Prompt: "Heartbeat check"}
	res, err := runner.Run(context.Background(), Wake{TargetKey: "telegram:dm:1"})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if res.Actionable || res.Text != "" {
		t.Fatalf("leaked non-model or prior-turn text: %#v", res)
	}

	// Case 2: Model message in current turn -> returned cleanly.
	modelReply := model.TextMessage(model.ModelRole, "Actionable alert!")
	svcWithModel := fakeEngineService{
		events: []engine.Event{
			{Kind: engine.EventMessageCompleted, Message: &userMsg},
			{Kind: engine.EventMessageCompleted, Message: &modelReply},
			{Kind: engine.EventMessageCompleted, Message: &toolMsg},
		},
		result: engine.RunResult{
			State: chat.State{Messages: []model.Message{userMsg, modelReply, toolMsg}},
		},
	}
	res, err = (SessionRunner{Service: svcWithModel, Prompt: "Heartbeat check"}).Run(context.Background(), Wake{TargetKey: "telegram:dm:1"})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !res.Actionable || res.Text != "Actionable alert!" {
		t.Fatalf("got = %#v, want actionable alert", res)
	}
}

func TestSessionRunnerSerializesWithIngressSessionPathLock(t *testing.T) {
	sessionPath := filepath.Join(t.TempDir(), "shared.jsonl")
	unlock, err := ingress.LockSessionPath(context.Background(), sessionPath)
	if err != nil {
		t.Fatalf("LockSessionPath() error = %v", err)
	}

	started := make(chan struct{})
	svc := fakeEngineService{
		onStart: func() { close(started) },
		result:  engine.RunResult{},
	}
	runner := SessionRunner{
		Service: svc,
		SessionPaths: func(context.Context, string) (string, error) {
			return sessionPath, nil
		},
		Prompt: "check",
	}

	done := make(chan error, 1)
	go func() {
		_, err := runner.Run(context.Background(), Wake{TargetKey: "telegram:dm:1"})
		done <- err
	}()

	select {
	case <-started:
		t.Fatal("SessionRunner started engine while sessionPath lock was held by gateway")
	case <-time.After(60 * time.Millisecond):
	}

	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SessionRunner did not proceed after lock released")
	}
}

type fakeSource struct {
	wakes []Wake
	err   error
}

func (f fakeSource) Due(context.Context, time.Time) ([]Wake, error) {
	return append([]Wake(nil), f.wakes...), f.err
}

type sourceFunc func(context.Context, time.Time) ([]Wake, error)

func (f sourceFunc) Due(ctx context.Context, now time.Time) ([]Wake, error) {
	return f(ctx, now)
}

type fakeRunner struct {
	results map[string]Result
	err     error
}

func (f *fakeRunner) Run(_ context.Context, wake Wake) (Result, error) {
	if f.err != nil {
		return Result{}, f.err
	}
	return f.results[wake.TargetKey], nil
}

type runnerFunc func(context.Context, Wake) (Result, error)

func (f runnerFunc) Run(ctx context.Context, wake Wake) (Result, error) {
	return f(ctx, wake)
}

type sentMessage struct {
	Wake Wake
	Text string
}

type fakeSender struct {
	sent []sentMessage
	err  error
}

func (f *fakeSender) Send(_ context.Context, wake Wake, text string) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, sentMessage{Wake: wake, Text: text})
	return nil
}

type senderFunc func(context.Context, Wake, string) error

func (f senderFunc) Send(ctx context.Context, wake Wake, text string) error {
	return f(ctx, wake, text)
}

type fakeEngineService struct {
	onStart func()
	events  []engine.Event
	result  engine.RunResult
}

func (s fakeEngineService) Start(_ context.Context, _ engine.SessionOptions) (engine.Session, error) {
	if s.onStart != nil {
		s.onStart()
	}
	return fakeEngineSession{events: s.events, result: s.result}, nil
}

func (s fakeEngineService) Cancel(string) bool { return false }

type fakeEngineSession struct {
	events []engine.Event
	result engine.RunResult
}

func (s fakeEngineSession) Submit(_ context.Context, _ engine.RunRequest) (engine.Run, error) {
	events := make(chan engine.Event, len(s.events))
	for _, ev := range s.events {
		events <- ev
	}
	close(events)
	done := make(chan engine.RunResult, 1)
	done <- s.result
	close(done)
	return engine.Run{ID: "hb-1", Events: events, Done: done}, nil
}

func (s fakeEngineSession) Reset()                {}
func (s fakeEngineSession) State() chat.State     { return s.result.State }
func (s fakeEngineSession) CancelRun(string) bool { return false }

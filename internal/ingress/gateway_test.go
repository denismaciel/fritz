package ingress

import (
	"context"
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
	"fritz/internal/engine"
	"fritz/internal/model"
)

func TestGatewayHandleInboundReturnsReply(t *testing.T) {
	dir := t.TempDir()
	gw := New(dir, testConfig(dir), testService(dir))

	result, err := gw.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u1",
		Text:     "hi",
	})
	if err != nil {
		t.Fatalf("HandleInbound() error = %v", err)
	}
	if result.SessionKey != "telegram:dm:u1" {
		t.Fatalf("SessionKey = %q", result.SessionKey)
	}
	if len(result.Messages) != 1 {
		t.Fatalf("Messages len = %d", len(result.Messages))
	}
	if result.Messages[0].Text != "reply: hi" {
		t.Fatalf("Text = %q", result.Messages[0].Text)
	}
	if result.Messages[0].Channel != "telegram" {
		t.Fatalf("Channel = %q", result.Messages[0].Channel)
	}
}

func TestGatewayHandleInboundReusesSessionForSameUser(t *testing.T) {
	dir := t.TempDir()
	gw := New(dir, testConfig(dir), testService(dir))

	first, err := gw.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u1",
		Text:     "first",
	})
	if err != nil {
		t.Fatalf("first HandleInbound() error = %v", err)
	}
	second, err := gw.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u1",
		Text:     "second",
	})
	if err != nil {
		t.Fatalf("second HandleInbound() error = %v", err)
	}
	if first.Session.Path == "" || second.Session.Path == "" {
		t.Fatalf("missing session path: %+v %+v", first.Session, second.Session)
	}
	if first.Session.Path != second.Session.Path {
		t.Fatalf("session path mismatch: %q != %q", first.Session.Path, second.Session.Path)
	}
	if second.Messages[0].Text != "reply: second | seen: first" {
		t.Fatalf("Text = %q", second.Messages[0].Text)
	}
}

func TestGatewayHandleInboundIsolatesDifferentUsers(t *testing.T) {
	dir := t.TempDir()
	gw := New(dir, testConfig(dir), testService(dir))

	if _, err := gw.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u1",
		Text:     "first",
	}); err != nil {
		t.Fatalf("first HandleInbound() error = %v", err)
	}
	second, err := gw.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u2",
		Text:     "second",
	})
	if err != nil {
		t.Fatalf("second HandleInbound() error = %v", err)
	}
	if second.Messages[0].Text != "reply: second" {
		t.Fatalf("Text = %q", second.Messages[0].Text)
	}
}

func TestGatewayPersistsSessionMapAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)

	firstGateway := New(dir, cfg, testService(dir))
	first, err := firstGateway.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u1",
		Text:     "first",
	})
	if err != nil {
		t.Fatalf("first HandleInbound() error = %v", err)
	}

	secondGateway := New(dir, cfg, testService(dir))
	second, err := secondGateway.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u1",
		Text:     "second",
	})
	if err != nil {
		t.Fatalf("second HandleInbound() error = %v", err)
	}
	if first.Session.Path != second.Session.Path {
		t.Fatalf("session path mismatch: %q != %q", first.Session.Path, second.Session.Path)
	}
}

func TestGatewayStateRootUsesCodingAgentDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	gw := New(dir, config.Resolve(config.Sources{Defaults: config.DefaultSource()}), testService(dir))

	want := config.DefaultWorkspaceGatewayRoot(dir)
	if got := gw.StateRoot(); got != want {
		t.Fatalf("StateRoot() = %q, want %q", got, want)
	}
}

func TestGatewayMigratesLegacyStateFile(t *testing.T) {
	dir := t.TempDir()
	gw := New(dir, testConfig(dir), testService(dir))
	if err := os.MkdirAll(gw.StateRoot(), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(gw.StateRoot(), "state.json"), []byte(`{"sessions":{"telegram:dm:u1":"/tmp/legacy.jsonl"}}`), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	state, err := gw.loadState()
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}
	if state.Sessions["telegram:dm:u1"] != "/tmp/legacy.jsonl" {
		t.Fatalf("state = %#v", state)
	}
	if _, err := os.Stat(gw.Paths().RoutingSessionMapPath); err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
}

func testService(dir string) engine.Service {
	return engine.NewLocalService(
		dir,
		testConfig(dir),
		engine.NewClientFactory(func(config.Runtime) model.Client {
			return testGateway{}
		}),
		nil,
	)
}

func testConfig(dir string) config.Runtime {
	source := config.DefaultSource()
	source.Session.Dir = filepath.Join(dir, ".fritz", "sessions")
	return config.Resolve(config.Sources{Defaults: source})
}

type testGateway struct{}

func (testGateway) Generate(ctx context.Context, req model.Request) (model.Response, error) {
	last := req.Messages[len(req.Messages)-1].Text()
	response := "reply: " + last
	if len(req.Messages) >= 3 {
		response += " | seen: " + req.Messages[len(req.Messages)-3].Text()
	}
	return model.Response{
		Message: model.TextMessage(model.ModelRole, response),
		Text:    response,
	}, nil
}

func (g testGateway) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	resp, err := g.Generate(ctx, req)
	if err != nil {
		return model.Response{}, err
	}
	if err := emit(model.StreamEvent{TextDelta: resp.Text}); err != nil {
		return model.Response{}, err
	}
	return resp, nil
}

func TestGatewayConcurrentSameSessionKeySerialized(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)

	var active atomic.Int32
	var maxActive atomic.Int32
	service := engine.NewLocalService(
		dir,
		cfg,
		engine.NewClientFactory(func(config.Runtime) model.Client {
			return trackingClient{
				onGenerate: func(req model.Request) (string, error) {
					cur := active.Add(1)
					for {
						prev := maxActive.Load()
						if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer active.Add(-1)
					time.Sleep(15 * time.Millisecond)
					return fmt.Sprintf("reply:%s:msgs=%d", req.Messages[len(req.Messages)-1].Text(), len(req.Messages)), nil
				},
			}
		}),
		nil,
	)

	gw := New(dir, cfg, service)
	const workers = 6
	var wg sync.WaitGroup
	results := make([]HandleResult, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = gw.HandleInbound(context.Background(), InboundMessage{
				Channel:  "telegram",
				ChatType: ChatTypeDM,
				UserID:   "same-user",
				Text:     fmt.Sprintf("msg-%d", i),
			})
		}(i)
	}
	wg.Wait()

	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent runs on same sessionKey = %d, want 1", got)
	}
	sessionPath := ""
	seenMsgCounts := map[int]bool{}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d error = %v", i, errs[i])
		}
		if results[i].Session.Path == "" {
			t.Fatalf("worker %d missing session path", i)
		}
		if sessionPath == "" {
			sessionPath = results[i].Session.Path
		} else if results[i].Session.Path != sessionPath {
			t.Fatalf("worker %d session path = %q, want %q", i, results[i].Session.Path, sessionPath)
		}
		var count int
		if _, err := fmt.Sscanf(results[i].Messages[0].Text[strings.LastIndex(results[i].Messages[0].Text, "msgs="):], "msgs=%d", &count); err != nil {
			t.Fatalf("parse msgs count from %q: %v", results[i].Messages[0].Text, err)
		}
		seenMsgCounts[count] = true
	}
	// Each sequential turn adds 2 messages (user + model), so message counts must be 1, 3, 5, 7, 9, 11 (zero orphaned turns).
	for i := 0; i < workers; i++ {
		wantCount := 1 + 2*i
		if !seenMsgCounts[wantCount] {
			t.Fatalf("missing sequential turn with %d messages (orphaned turn?); got counts %v", wantCount, seenMsgCounts)
		}
	}
}

func TestGatewayConcurrentDifferentKeysParallelAndNoLostUpdates(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)

	// Barrier proves two different keys run in parallel and don't clobber session-map.json.
	entered := make(chan string, 2)
	release := make(chan struct{})
	service := engine.NewLocalService(
		dir,
		cfg,
		engine.NewClientFactory(func(config.Runtime) model.Client {
			return trackingClient{
				onGenerate: func(req model.Request) (string, error) {
					text := req.Messages[len(req.Messages)-1].Text()
					entered <- text
					<-release
					return "ok:" + text, nil
				},
			}
		}),
		nil,
	)

	gw := New(dir, cfg, service)
	var wg sync.WaitGroup
	var res1, res2 HandleResult
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		res1, err1 = gw.HandleInbound(context.Background(), InboundMessage{
			Channel:  "telegram",
			ChatType: ChatTypeDM,
			UserID:   "u1",
			Text:     "from-u1",
		})
	}()
	go func() {
		defer wg.Done()
		res2, err2 = gw.HandleInbound(context.Background(), InboundMessage{
			Channel:  "telegram",
			ChatType: ChatTypeDM,
			UserID:   "u2",
			Text:     "from-u2",
		})
	}()

	// Both must reach Generate concurrently (proving different keys don't block each other).
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("different session keys did not execute in parallel (arrived=%d)", i)
		}
	}
	close(release)
	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("errors: err1=%v err2=%v", err1, err2)
	}
	state, err := gw.loadState()
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}
	if state.Sessions["telegram:dm:u1"] != res1.Session.Path {
		t.Fatalf("u1 session lost: got %q want %q", state.Sessions["telegram:dm:u1"], res1.Session.Path)
	}
	if state.Sessions["telegram:dm:u2"] != res2.Session.Path {
		t.Fatalf("u2 session lost: got %q want %q", state.Sessions["telegram:dm:u2"], res2.Session.Path)
	}
}

func TestGatewayConcurrentClearSessionKeyDoesNotResurrectOrClobber(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)

	u1Entered := make(chan struct{})
	u1Release := make(chan struct{})
	service := engine.NewLocalService(
		dir,
		cfg,
		engine.NewClientFactory(func(config.Runtime) model.Client {
			return trackingClient{
				onGenerate: func(req model.Request) (string, error) {
					text := req.Messages[len(req.Messages)-1].Text()
					if text == "u1-slow" {
						close(u1Entered)
						<-u1Release
					}
					return "ok:" + text, nil
				},
			}
		}),
		nil,
	)

	gw := New(dir, cfg, service)
	// Seed u2 first.
	if _, err := gw.HandleInbound(context.Background(), InboundMessage{
		Channel:  "telegram",
		ChatType: ChatTypeDM,
		UserID:   "u2",
		Text:     "seed-u2",
	}); err != nil {
		t.Fatalf("seed u2 error = %v", err)
	}

	var wg sync.WaitGroup
	var u1Err, clearU1Err, clearU2Err error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, u1Err = gw.HandleInbound(context.Background(), InboundMessage{
			Channel:  "telegram",
			ChatType: ChatTypeDM,
			UserID:   "u1",
			Text:     "u1-slow",
		})
	}()
	<-u1Entered

	// While u1 is mid-turn:
	// 1. Clear u1 (must wait for u1 to finish and then delete u1 so u1 is NOT resurrected).
	// 2. Clear u2 (different key: must succeed immediately without blocking on u1).
	u2Cleared := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		clearU1Err = gw.ClearSessionKey(context.Background(), "telegram:dm:u1")
	}()
	go func() {
		defer wg.Done()
		clearU2Err = gw.ClearSessionKey(context.Background(), "telegram:dm:u2")
		close(u2Cleared)
	}()

	select {
	case <-u2Cleared:
	case <-time.After(3 * time.Second):
		t.Fatal("ClearSessionKey(u2) blocked on u1's in-flight turn")
	}
	close(u1Release)
	wg.Wait()

	if u1Err != nil || clearU1Err != nil || clearU2Err != nil {
		t.Fatalf("errors: u1=%v clearU1=%v clearU2=%v", u1Err, clearU1Err, clearU2Err)
	}
	state, err := gw.loadState()
	if err != nil {
		t.Fatalf("loadState() error = %v", err)
	}
	if _, ok := state.Sessions["telegram:dm:u1"]; ok {
		t.Fatalf("u1 was resurrected after ClearSessionKey: %#v", state.Sessions)
	}
	if _, ok := state.Sessions["telegram:dm:u2"]; ok {
		t.Fatalf("u2 was not cleared: %#v", state.Sessions)
	}
}

func TestGatewayPersistsSessionPathOnRunStartedBeforeTurnFinishes(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)

	var gw *Gateway
	var mappedDuringTurn string
	var mapErr error
	service := engine.NewLocalService(
		dir,
		cfg,
		engine.NewClientFactory(func(config.Runtime) model.Client {
			return trackingClient{
				onGenerate: func(req model.Request) (string, error) {
					deadline := time.Now().Add(2 * time.Second)
					for {
						mappedDuringTurn, mapErr = gw.SessionPathForKey(context.Background(), "slack:im:T1:D1:123.45")
						if mapErr != nil || mappedDuringTurn != "" || !time.Now().Before(deadline) {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
					return "turn-1-done", nil
				},
			}
		}),
		nil,
	)
	gw = New(dir, cfg, service)

	res, err := gw.HandleInbound(context.Background(), InboundMessage{
		Channel:    "slack",
		ChatType:   ChatTypeDM,
		ChatID:     "D1",
		SessionKey: "slack:im:T1:D1:123.45",
		Text:       "set a reminder",
	})
	if err != nil {
		t.Fatalf("HandleInbound() error = %v", err)
	}
	if mapErr != nil {
		t.Fatalf("SessionPathForKey() during turn error = %v", mapErr)
	}
	if mappedDuringTurn == "" || mappedDuringTurn != res.Session.Path {
		t.Fatalf("session-map.json not persisted on EventRunStarted: during=%q final=%q", mappedDuringTurn, res.Session.Path)
	}
}

func TestGatewayHandleInboundStreamCancelsAndDrainsOnEmitError(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)

	producerDone := make(chan struct{})
	var canceled atomic.Bool
	fakeSvc := &streamingFakeService{
		producerDone: producerDone,
		canceled:     &canceled,
	}
	gw := New(dir, cfg, fakeSvc)

	wantErr := errors.New("stream sink failed")
	emitCalls := 0
	_, err := gw.HandleInboundStream(context.Background(), InboundMessage{
		Channel:  "slack",
		ChatType: ChatTypeDM,
		UserID:   "u1",
		Text:     "hello",
	}, func(ev engine.Event) error {
		emitCalls++
		if emitCalls == 2 {
			return wantErr
		}
		return nil
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("HandleInboundStream() err = %v, want %v", err, wantErr)
	}
	if !canceled.Load() {
		t.Fatal("expected run to be canceled on emit error")
	}
	select {
	case <-producerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("producer goroutine leaked or blocked waiting for event drain")
	}
}

func TestStatePathsHeartbeatChannelAndReminderPath(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	paths := ResolveStatePaths(dir, cfg)
	if got := ResolveReminderPath(dir, cfg); got != paths.ReminderPath {
		t.Fatalf("ResolveReminderPath = %q, want %q", got, paths.ReminderPath)
	}
	tg := paths.HeartbeatStatePathForChannel("telegram")
	sl := paths.HeartbeatStatePathForChannel("slack")
	if tg == sl || tg == paths.HeartbeatStatePath || sl == paths.HeartbeatStatePath {
		t.Fatalf("channel heartbeat paths should be distinct: default=%q tg=%q sl=%q", paths.HeartbeatStatePath, tg, sl)
	}
	if paths.HeartbeatStatePathForChannel("") != paths.HeartbeatStatePath {
		t.Fatalf("empty channel should return default path")
	}
}

type trackingClient struct {
	onGenerate func(model.Request) (string, error)
}

func (c trackingClient) Generate(_ context.Context, req model.Request) (model.Response, error) {
	text, err := c.onGenerate(req)
	if err != nil {
		return model.Response{}, err
	}
	return model.Response{
		Message: model.TextMessage(model.ModelRole, text),
		Text:    text,
	}, nil
}

func (c trackingClient) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	resp, err := c.Generate(ctx, req)
	if err != nil {
		return model.Response{}, err
	}
	if err := emit(model.StreamEvent{TextDelta: resp.Text}); err != nil {
		return model.Response{}, err
	}
	return resp, nil
}

type streamingFakeService struct {
	producerDone chan struct{}
	canceled     *atomic.Bool
}

func (s *streamingFakeService) Start(_ context.Context, _ engine.SessionOptions) (engine.Session, error) {
	return &streamingFakeSession{producerDone: s.producerDone, canceled: s.canceled}, nil
}

func (s *streamingFakeService) Cancel(_ string) bool {
	s.canceled.Store(true)
	return true
}

type streamingFakeSession struct {
	producerDone chan struct{}
	canceled     *atomic.Bool
}

func (s *streamingFakeSession) Submit(ctx context.Context, _ engine.RunRequest) (engine.Run, error) {
	events := make(chan engine.Event, 4)
	done := make(chan engine.RunResult, 1)
	go func() {
		defer close(s.producerDone)
		defer close(events)
		defer close(done)
		// Emit far more events than channel buffer (4) so un-drained consumer deadlocks.
		for i := 0; i < 64; i++ {
			select {
			case <-ctx.Done():
				s.canceled.Store(true)
				events <- engine.Event{Kind: engine.EventRunCanceled}
				done <- engine.RunResult{Err: ctx.Err()}
				return
			case events <- engine.Event{Kind: engine.EventTextDelta, TextDelta: fmt.Sprintf("chunk-%d", i)}:
			}
		}
		done <- engine.RunResult{}
	}()
	return engine.Run{ID: "run-1", Events: events, Done: done}, nil
}

func (s *streamingFakeSession) Reset()                  {}
func (s *streamingFakeSession) State() chat.State       { return chat.NewState() }
func (s *streamingFakeSession) CancelRun(_ string) bool { s.canceled.Store(true); return true }

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fritz/internal/config"
	"fritz/internal/model"
)

func TestLocalServiceStartAndSubmit(t *testing.T) {
	dir := t.TempDir()
	service := NewLocalService(dir, testConfig(dir), func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
				_ = emit(model.StreamEvent{TextDelta: "he"})
				_ = emit(model.StreamEvent{TextDelta: "llo"})
				return model.Response{
					Message: model.TextMessage(model.ModelRole, "hello"),
					Text:    "hello",
				}, nil
			},
		}
	}, NewRegistryFactory(nil))

	session, err := service.Start(context.Background(), SessionOptions{})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	run, err := session.Submit(context.Background(), RunRequest{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}

	events, result := collectRun(t, run)
	if result.Err != nil {
		t.Fatalf("result.Err = %v", result.Err)
	}
	if len(events) == 0 || events[0].Kind != EventRunStarted {
		t.Fatalf("events = %#v", events)
	}
	if got := result.State.Transcript[len(result.State.Transcript)-1].Assistant; got != "hello" {
		t.Fatalf("assistant = %q", got)
	}
}

func TestLocalServiceCancelStopsRun(t *testing.T) {
	dir := t.TempDir()
	service := NewLocalService(dir, testConfig(dir), func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(ctx context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
				<-ctx.Done()
				return model.Response{}, ctx.Err()
			},
		}
	}, NewRegistryFactory(nil))

	session, err := service.Start(context.Background(), SessionOptions{})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	run, err := session.Submit(context.Background(), RunRequest{Prompt: "wait"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if !service.Cancel(run.ID) {
		t.Fatal("Cancel() = false")
	}

	_, result := collectRun(t, run)
	if !errors.Is(result.Err, context.Canceled) {
		t.Fatalf("result.Err = %v", result.Err)
	}
}

func TestLocalServiceExpandFilesOptIn(t *testing.T) {
	dir := t.TempDir()
	const sentinel = "ENGINE_EXPAND_SENTINEL"
	if err := os.WriteFile(filepath.Join(dir, "doc.txt"), []byte(sentinel), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var lastPrompt string
	service := NewLocalService(dir, testConfig(dir), func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, req model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
				lastPrompt = req.Messages[len(req.Messages)-1].Text()
				return model.Response{Message: model.TextMessage(model.ModelRole, "ok"), Text: "ok"}, nil
			},
		}
	}, NewRegistryFactory(nil))

	session, err := service.Start(context.Background(), SessionOptions{})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	run1, err := session.Submit(context.Background(), RunRequest{Prompt: "read @doc.txt"})
	if err != nil {
		t.Fatalf("Submit(default) error = %v", err)
	}
	if _, res := collectRun(t, run1); res.Err != nil {
		t.Fatalf("run1 err = %v", res.Err)
	}
	if strings.Contains(lastPrompt, sentinel) {
		t.Fatalf("default Submit unexpectedly expanded @doc.txt: %q", lastPrompt)
	}

	run2, err := session.Submit(context.Background(), RunRequest{Prompt: "read @doc.txt", ExpandFiles: true})
	if err != nil {
		t.Fatalf("Submit(ExpandFiles) error = %v", err)
	}
	if _, res := collectRun(t, run2); res.Err != nil {
		t.Fatalf("run2 err = %v", res.Err)
	}
	if !strings.Contains(lastPrompt, sentinel) {
		t.Fatalf("opted-in Submit did not expand @doc.txt: %q", lastPrompt)
	}
}

type testGateway struct {
	streamFunc func(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error)
}

func (g *testGateway) Generate(ctx context.Context, req model.Request) (model.Response, error) {
	if g.streamFunc != nil {
		return g.streamFunc(ctx, req, func(model.StreamEvent) error { return nil })
	}
	return model.Response{}, nil
}

func (g *testGateway) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	if g.streamFunc != nil {
		return g.streamFunc(ctx, req, emit)
	}
	return model.Response{}, nil
}

func testConfig(dir string) config.Runtime {
	return config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Env: config.Source{
			GeminiAPIKey: "test-key",
			Session: config.SessionConfigSource{
				Dir: dir,
			},
		},
	})
}

func collectRun(t *testing.T, run Run) ([]Event, RunResult) {
	t.Helper()
	events := make([]Event, 0, 8)
	for event := range run.Events {
		events = append(events, event)
	}
	result := <-run.Done
	return events, result
}

var _ Service = (*LocalService)(nil)
var _ Session = localSession{}

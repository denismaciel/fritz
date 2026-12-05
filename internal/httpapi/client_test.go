package httpapi

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"fritz/internal/agent"
	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/model"
	"fritz/internal/observe"
	"fritz/internal/protocol/sse"
	"fritz/internal/redact"
	"fritz/internal/session"
	"fritz/internal/tool"
)

func TestRenderAGUIRun(t *testing.T) {
	dir := t.TempDir()
	service := agent.NewService(dir, testConfig(), func(_ config.Runtime) model.Client {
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
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})

	server := httptest.NewServer(NewHandler(engine.WrapService(service)))
	defer server.Close()

	var out bytes.Buffer
	summary, err := RenderAGUIRun(context.Background(), server.Client(), server.URL, RunRequest{Prompt: "hi"}, &out)
	if err != nil {
		t.Fatalf("RenderAGUIRun() error = %v", err)
	}
	if !strings.Contains(out.String(), "hello") {
		t.Fatalf("out = %q", out.String())
	}
	if summary.RunID == "" {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestClientEscapesRunIDOnAttachAndCancel_BUG_51(t *testing.T) {
	hub := observe.NewHub(16, 5)
	specialID := "run/with space:1#frag"
	hub.StartRun(specialID, "special")
	hub.Publish(engine.Event{RunID: specialID, Kind: engine.EventRunStarted, MessageID: "m1"})
	hub.Publish(engine.Event{RunID: specialID, Kind: engine.EventTextDelta, MessageID: "m1", TextDelta: "attached"})
	hub.Publish(engine.Event{RunID: specialID, Kind: engine.EventRunFinished})
	hub.FinishSubscribers(specialID)

	recSvc := &recordingEngineService{}
	server := httptest.NewServer(NewHandlerWithHub(recSvc, hub))
	defer server.Close()

	// Exercise nil client fallback (httpx clients instead of http.DefaultClient).
	runs, err := ListRuns(context.Background(), nil, server.URL)
	if err != nil {
		t.Fatalf("ListRuns() error = %v", err)
	}
	if len(runs) != 1 || runs[0].ID != specialID {
		t.Fatalf("ListRuns() = %+v, want [%q]", runs, specialID)
	}

	var out bytes.Buffer
	if err := AttachRun(context.Background(), nil, server.URL, specialID, &out); err != nil {
		t.Fatalf("AttachRun() error = %v", err)
	}
	if !strings.Contains(out.String(), "attached") {
		t.Fatalf("AttachRun output = %q", out.String())
	}

	if err := CancelRun(context.Background(), nil, server.URL, specialID); err != nil {
		t.Fatalf("CancelRun() error = %v", err)
	}
	if recSvc.lastCancel != specialID {
		t.Fatalf("server received Cancel(%q), want %q", recSvc.lastCancel, specialID)
	}

	if err := AttachRun(context.Background(), nil, server.URL, "   ", &out); err == nil {
		t.Fatal("AttachRun with blank runID should fail")
	}
	if err := CancelRun(context.Background(), nil, server.URL, "   "); err == nil {
		t.Fatal("CancelRun with blank runID should fail")
	}
}

func TestClientGetGatewaySessionAndStreamRunWithNilClient(t *testing.T) {
	dir := t.TempDir()
	mgr, err := session.Create(dir, filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, err := mgr.AppendPrompt("q"); err != nil {
		t.Fatalf("AppendPrompt() error = %v", err)
	}
	if _, err := mgr.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "a"), Text: "a"}); err != nil {
		t.Fatalf("AppendModelResponse() error = %v", err)
	}

	recSvc := &recordingEngineService{}
	server := httptest.NewServer(NewHandlerWithOptions(recSvc, nil, testSessionResolver{
		"slack:ch:1": mgr.SessionFile(),
	}))
	defer server.Close()

	gs, err := GetGatewaySession(context.Background(), nil, server.URL, "slack:ch:1")
	if err != nil {
		t.Fatalf("GetGatewaySession() error = %v", err)
	}
	if len(gs.Transcript) != 1 || gs.Transcript[0].User != "q" || gs.Transcript[0].Assistant != "a" {
		t.Fatalf("Transcript = %+v", gs.Transcript)
	}

	var count int
	if err := StreamRun(context.Background(), nil, server.URL, RunRequest{Prompt: "hello"}, func(ev map[string]any) error {
		count++
		return nil
	}); err != nil {
		t.Fatalf("StreamRun() error = %v", err)
	}
	if count == 0 {
		t.Fatal("expected streamed events")
	}

	count = 0
	if err := StreamRunPayloads(context.Background(), nil, server.URL, RunRequest{Prompt: "hello"}, func(ev map[string]any) error {
		count++
		return nil
	}); err != nil {
		t.Fatalf("StreamRunPayloads() error = %v", err)
	}
	if count == 0 {
		t.Fatal("expected streamed payloads")
	}
}

func TestClientErrorResponsesAreBounded(t *testing.T) {
	// Return a huge non-200 error body; client must return a bounded error snippet.
	bigErr := strings.Repeat("E", 256*1024)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, bigErr, http.StatusInternalServerError)
	}))
	defer server.Close()

	if _, err := ListRuns(context.Background(), nil, server.URL); err == nil || len(err.Error()) > 70*1024 {
		t.Fatalf("ListRuns error len = %d (err=%v)", len(err.Error()), err)
	}
	if _, err := GetGatewaySession(context.Background(), nil, server.URL, "k"); err == nil || len(err.Error()) > 70*1024 {
		t.Fatalf("GetGatewaySession error len = %d", len(err.Error()))
	}
	if err := CancelRun(context.Background(), nil, server.URL, "r1"); err == nil || len(err.Error()) > 70*1024 {
		t.Fatalf("CancelRun error len = %d", len(err.Error()))
	}
	var buf bytes.Buffer
	if err := AttachRun(context.Background(), nil, server.URL, "r1", &buf); err == nil || len(err.Error()) > 70*1024 {
		t.Fatalf("AttachRun error len = %d", len(err.Error()))
	}
	if _, err := RenderAGUIRun(context.Background(), nil, server.URL, RunRequest{Prompt: "hi"}, &buf); err == nil || len(err.Error()) > 70*1024 {
		t.Fatalf("RenderAGUIRun error len = %d", len(err.Error()))
	}
}

func TestRenderAGUIStreamRedactsSecrets_BUG_30(t *testing.T) {
	redact.Default().Reset()
	t.Cleanup(func() { redact.Default().Reset() })

	const secretVal = "SUPER_SECRET_ATTACH_4242"
	var wire bytes.Buffer
	_ = sse.WriteJSON(&wire, map[string]any{"type": "TOOL_CALL_START", "toolCallId": "c1", "toolName": "secret_set"})
	_ = sse.WriteJSON(&wire, map[string]any{"type": "TOOL_CALL_ARGS", "toolCallId": "c1", "args": map[string]any{"name": "k", "value": secretVal}})
	_ = sse.WriteJSON(&wire, map[string]any{"type": "REASONING_MESSAGE_CONTENT", "delta": "thinking " + secretVal})
	_ = sse.WriteJSON(&wire, map[string]any{"type": "TEXT_MESSAGE_CONTENT", "delta": "done " + secretVal})
	_ = sse.WriteJSON(&wire, map[string]any{"type": "TEXT_MESSAGE_END"})

	var out bytes.Buffer
	if err := renderAGUIStream(&wire, &out); err != nil {
		t.Fatalf("renderAGUIStream() error = %v", err)
	}
	if strings.Contains(out.String(), secretVal) {
		t.Fatalf("attach output leaked secret: %q", out.String())
	}
	if !strings.Contains(out.String(), redact.Placeholder) {
		t.Fatalf("attach output missing placeholder: %q", out.String())
	}
}

func TestNewUnixSocketClientEndToEnd(t *testing.T) {
	// Use short path in os.TempDir-backed t.TempDir to stay well under Unix socket sun_path limit.
	sockPath := filepath.Join(t.TempDir(), "observe.sock")
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen(unix) error = %v", err)
	}
	defer listener.Close()

	hub := observe.NewHub(16, 5)
	hub.StartRun("run-uds", "uds prompt")
	hub.Publish(engine.Event{RunID: "run-uds", Kind: engine.EventTextDelta, MessageID: "m1", TextDelta: "via-uds"})
	hub.Publish(engine.Event{RunID: "run-uds", Kind: engine.EventRunFinished})
	hub.FinishSubscribers("run-uds")

	srv := &http.Server{Handler: NewHandlerWithHub(&recordingEngineService{}, hub)}
	go func() { _ = srv.Serve(listener) }()
	defer srv.Close()

	client := NewUnixSocketClient(sockPath)
	runs, err := ListRuns(context.Background(), client, "http://fritz")
	if err != nil {
		t.Fatalf("ListRuns(unix) error = %v", err)
	}
	if len(runs) != 1 || runs[0].ID != "run-uds" {
		t.Fatalf("runs = %+v", runs)
	}

	var out bytes.Buffer
	if err := AttachRun(context.Background(), client, "http://fritz", "run-uds", &out); err != nil {
		t.Fatalf("AttachRun(unix) error = %v", err)
	}
	if !strings.Contains(out.String(), "via-uds") {
		t.Fatalf("out = %q", out.String())
	}
}

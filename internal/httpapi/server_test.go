package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fritz/internal/agent"
	"fritz/internal/chat"
	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/model"
	"fritz/internal/observe"
	"fritz/internal/protocol/sse"
	"fritz/internal/session"
	"fritz/internal/tool"
)

func TestRunsEndpointStreamsAGUI(t *testing.T) {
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

	resp, err := http.Post(server.URL+"/runs", "application/json", strings.NewReader(`{"prompt":"hi"}`))
	if err != nil {
		t.Fatalf("Post() error = %v", err)
	}
	defer resp.Body.Close()

	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Content-Type = %q", resp.Header.Get("Content-Type"))
	}

	var kinds []string
	if err := sse.Read(resp.Body, func(event sse.Event) error {
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		kinds = append(kinds, payload["type"].(string))
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}

	if len(kinds) == 0 || kinds[0] != "RUN_STARTED" {
		t.Fatalf("kinds = %#v", kinds)
	}
	if kinds[len(kinds)-1] != "RUN_FINISHED" {
		t.Fatalf("kinds = %#v", kinds)
	}
}

func TestRunsEndpointResolvesGatewaySession(t *testing.T) {
	dir := t.TempDir()
	manager, err := session.Create(dir, filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, err := manager.AppendPrompt("previous"); err != nil {
		t.Fatalf("AppendPrompt() error = %v", err)
	}
	if _, err := manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "previous"), Text: "previous"}); err != nil {
		t.Fatalf("AppendModelResponse() error = %v", err)
	}
	sessionPath := manager.SessionFile()
	cfg := testConfig()
	cfg.Session.Enabled = true
	cfg.Session.Dir = filepath.Join(dir, "sessions")
	service := agent.NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
				_ = emit(model.StreamEvent{TextDelta: "ok"})
				return model.Response{
					Message: model.TextMessage(model.ModelRole, "ok"),
					Text:    "ok",
				}, nil
			},
		}
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})

	server := httptest.NewServer(NewHandlerWithOptions(engine.WrapService(service), nil, testSessionResolver{
		"telegram:dm:7": sessionPath,
	}))
	defer server.Close()

	resp, err := http.Post(server.URL+"/runs", "application/json", strings.NewReader(`{"prompt":"hi","gatewaySession":"telegram:dm:7"}`))
	if err != nil {
		t.Fatalf("Post() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d body=%q", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var sessionPaths []string
	if err := sse.Read(resp.Body, func(event sse.Event) error {
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		if payload["type"] == "RUN_STARTED" {
			sessionPaths = append(sessionPaths, payload["sessionPath"].(string))
		}
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if len(sessionPaths) != 1 || sessionPaths[0] != sessionPath {
		t.Fatalf("sessionPaths = %#v, want %q", sessionPaths, sessionPath)
	}
}

func TestGatewaySessionEndpointReturnsTranscript(t *testing.T) {
	dir := t.TempDir()
	manager, err := session.Create(dir, filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, err := manager.AppendPrompt("hello"); err != nil {
		t.Fatalf("AppendPrompt() error = %v", err)
	}
	if _, err := manager.AppendModelResponse(model.Response{Message: model.TextMessage(model.ModelRole, "hi"), Text: "hi"}); err != nil {
		t.Fatalf("AppendModelResponse() error = %v", err)
	}

	service := agent.NewService(dir, testConfig(), func(_ config.Runtime) model.Client {
		return &testGateway{}
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})
	server := httptest.NewServer(NewHandlerWithOptions(engine.WrapService(service), nil, testSessionResolver{
		"telegram:dm:7": manager.SessionFile(),
	}))
	defer server.Close()

	resp, err := http.Get(server.URL + "/gateway/session?key=telegram%3Adm%3A7")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("StatusCode = %d body=%q", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out GatewaySessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	if len(out.Transcript) != 1 || out.Transcript[0].User != "hello" || out.Transcript[0].Assistant != "hi" {
		t.Fatalf("Transcript = %#v", out.Transcript)
	}
}

func TestCancelEndpointStopsRun(t *testing.T) {
	dir := t.TempDir()
	service := agent.NewService(dir, testConfig(), func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(ctx context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
				<-ctx.Done()
				return model.Response{}, ctx.Err()
			},
		}
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})

	runtime, err := service.NewRuntime(context.Background(), agent.RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}
	handle, err := runtime.Submit(context.Background(), agent.RunRequest{Prompt: "wait"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	time.Sleep(10 * time.Millisecond)

	req := httptest.NewRequest(http.MethodPost, "/runs/"+handle.ID+"/cancel", nil)
	rec := httptest.NewRecorder()
	NewHandler(engine.WrapService(service)).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("Code = %d body=%q", rec.Code, rec.Body.String())
	}
	select {
	case result := <-handle.Done:
		if result.Err == nil {
			t.Fatal("expected cancel error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled run")
	}
}

func TestRunsEndpointStreamsToolFlow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello from file"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	service := agent.NewService(dir, testConfig(), func(_ config.Runtime) model.Client {
		return &toolGateway{}
	}, func(config.Runtime) *tool.Registry {
		registry := tool.NewRegistry()
		registry.Register(tool.NewReadTool(dir, 1024))
		return registry
	})

	server := httptest.NewServer(NewHandler(engine.WrapService(service)))
	defer server.Close()

	resp, err := http.Post(server.URL+"/runs", "application/json", strings.NewReader(`{"prompt":"read README"}`))
	if err != nil {
		t.Fatalf("Post() error = %v", err)
	}
	defer resp.Body.Close()

	var kinds []string
	if err := sse.Read(resp.Body, func(event sse.Event) error {
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		kinds = append(kinds, payload["type"].(string))
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	assertHasType(t, kinds, "TOOL_CALL_START")
	assertHasType(t, kinds, "TOOL_CALL_RESULT")
	assertHasType(t, kinds, "RUN_FINISHED")
}

func TestRunsEndpointStreamsError(t *testing.T) {
	dir := t.TempDir()
	service := agent.NewService(dir, testConfig(), func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
				return model.Response{}, errors.New("boom")
			},
			generateFunc: func(_ context.Context, _ model.Request) (model.Response, error) {
				return model.Response{}, errors.New("boom")
			},
		}
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})

	server := httptest.NewServer(NewHandler(engine.WrapService(service)))
	defer server.Close()

	resp, err := http.Post(server.URL+"/runs", "application/json", strings.NewReader(`{"prompt":"hi"}`))
	if err != nil {
		t.Fatalf("Post() error = %v", err)
	}
	defer resp.Body.Close()

	var kinds []string
	if err := sse.Read(resp.Body, func(event sse.Event) error {
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		kinds = append(kinds, payload["type"].(string))
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	assertHasType(t, kinds, "RUN_ERROR")
}

func TestAISDKEndpointStreamsDataProtocol(t *testing.T) {
	dir := t.TempDir()
	service := agent.NewService(dir, testConfig(), func(_ config.Runtime) model.Client {
		return &testGateway{
			streamFunc: func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
				_ = emit(model.StreamEvent{TextDelta: "ok"})
				return model.Response{
					Message: model.TextMessage(model.ModelRole, "ok"),
					Text:    "ok",
				}, nil
			},
		}
	}, func(config.Runtime) *tool.Registry {
		return tool.NewRegistry()
	})

	server := httptest.NewServer(NewHandler(engine.WrapService(service)))
	defer server.Close()

	resp, err := http.Post(server.URL+"/ai-sdk/chat", "application/json", strings.NewReader(`{"messages":[{"role":"user","parts":[{"type":"text","text":"hi"}]}]}`))
	if err != nil {
		t.Fatalf("Post() error = %v", err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("x-vercel-ai-ui-message-stream"); got != "v1" {
		t.Fatalf("header = %q", got)
	}
	var types []string
	if err := sse.Read(resp.Body, func(event sse.Event) error {
		if event.Data == "[DONE]" {
			types = append(types, "[DONE]")
			return nil
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		types = append(types, payload["type"].(string))
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if len(types) == 0 || types[0] != "start" || types[len(types)-1] != "[DONE]" {
		t.Fatalf("types = %#v", types)
	}
}

type testGateway struct {
	streamFunc   func(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error)
	generateFunc func(ctx context.Context, req model.Request) (model.Response, error)
}

type toolGateway struct {
	calls int
}

func (g *testGateway) Generate(ctx context.Context, req model.Request) (model.Response, error) {
	if g.generateFunc != nil {
		return g.generateFunc(ctx, req)
	}
	return model.Response{}, nil
}

func (g *testGateway) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	return g.streamFunc(ctx, req, emit)
}

func (g *toolGateway) Generate(_ context.Context, _ model.Request) (model.Response, error) {
	g.calls++
	if g.calls == 1 {
		call := tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}}
		return model.Response{
			Message: model.Message{
				Role:  model.ModelRole,
				Parts: []model.Part{{ToolCall: &call}},
			},
			ToolCalls: []tool.Call{call},
		}, nil
	}
	return model.Response{
		Message: model.TextMessage(model.ModelRole, "done"),
		Text:    "done",
	}, nil
}

func (g *toolGateway) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	return g.Generate(ctx, req)
}

func testConfig() config.Runtime {
	return config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Env: config.Source{
			GeminiAPIKey: "test-key",
			Session: config.SessionConfigSource{
				Enabled: boolPtr(false),
			},
		},
	})
}

func boolPtr(v bool) *bool { return &v }

func assertHasType(t *testing.T, kinds []string, want string) {
	t.Helper()
	for _, kind := range kinds {
		if kind == want {
			return
		}
	}
	t.Fatalf("types %#v missing %q", kinds, want)
}

type testSessionResolver map[string]string

func (r testSessionResolver) SessionPathForKey(_ context.Context, key string) (string, error) {
	return r[key], nil
}

func TestServerMaxBodyBytesLimit_BUG_08(t *testing.T) {
	recSvc := &recordingEngineService{}
	handler := NewServer(recSvc, WithMaxBodyBytes(128))

	oversizedRun := `{"prompt":"` + strings.Repeat("a", 256) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/runs", strings.NewReader(oversizedRun))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST /runs oversized code = %d, want %d (body=%q)", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
	}

	oversizedChat := `{"messages":[{"role":"user","content":"` + strings.Repeat("a", 256) + `"}]}`
	req2 := httptest.NewRequest(http.MethodPost, "/ai-sdk/chat", strings.NewReader(oversizedChat))
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST /ai-sdk/chat oversized code = %d, want %d (body=%q)", rec2.Code, http.StatusRequestEntityTooLarge, rec2.Body.String())
	}
}

func TestServerBearerAuthMiddleware_BUG_08(t *testing.T) {
	hub := observe.NewHub(16, 5)
	recSvc := &recordingEngineService{}
	handler := NewHandlerWithConfig(recSvc, ServerOptions{
		Hub:       hub,
		AuthToken: "super-secret-token",
	})

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{name: "missing_header", header: "", want: http.StatusUnauthorized},
		{name: "wrong_scheme", header: "Basic super-secret-token", want: http.StatusUnauthorized},
		{name: "wrong_token", header: "Bearer wrong-token", want: http.StatusUnauthorized},
		{name: "trailing_space", header: "Bearer super-secret-token ", want: http.StatusUnauthorized},
		{name: "valid_token", header: "Bearer super-secret-token", want: http.StatusOK},
		{name: "case_insensitive_scheme", header: "bearer super-secret-token", want: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/runs", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("missing WWW-Authenticate header on 401")
			}
		})
	}
}

func TestServerSessionPathConfinement_BUG_08(t *testing.T) {
	root := t.TempDir()
	sessionRoot := filepath.Join(root, "sessions")
	if err := os.MkdirAll(sessionRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	outsideFile := filepath.Join(root, "outside.jsonl")
	if err := os.WriteFile(outsideFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	siblingDir := filepath.Join(root, "sessions-evil")
	if err := os.MkdirAll(siblingDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	symlinkEscape := filepath.Join(sessionRoot, "link-escape.jsonl")
	if err := os.Symlink(outsideFile, symlinkEscape); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	dirSymlink := filepath.Join(sessionRoot, "dir-escape")
	if err := os.Symlink(root, dirSymlink); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	// Dangling symlinks targeting non-existent paths outside sessionRoot.
	danglingFileAbs := filepath.Join(sessionRoot, "dangling-abs.jsonl")
	if err := os.Symlink(filepath.Join(root, "new-outside.jsonl"), danglingFileAbs); err != nil {
		t.Fatalf("Symlink(danglingFileAbs) error = %v", err)
	}
	danglingFileRel := filepath.Join(sessionRoot, "dangling-rel.jsonl")
	if err := os.Symlink("../new-rel-outside.jsonl", danglingFileRel); err != nil {
		t.Fatalf("Symlink(danglingFileRel) error = %v", err)
	}
	danglingDir := filepath.Join(sessionRoot, "dangling-dir")
	if err := os.Symlink(filepath.Join(root, "missing-outside-dir"), danglingDir); err != nil {
		t.Fatalf("Symlink(danglingDir) error = %v", err)
	}
	// Symlink loop inside sessionRoot must fail rather than bypass confinement.
	loopA := filepath.Join(sessionRoot, "loop-a")
	loopB := filepath.Join(sessionRoot, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatalf("Symlink(loopA) error = %v", err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatalf("Symlink(loopB) error = %v", err)
	}
	// Regular file inside sessionRoot used as parent directory triggers ENOTDIR.
	regularFile := filepath.Join(sessionRoot, "regular.jsonl")
	if err := os.WriteFile(regularFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(regularFile) error = %v", err)
	}
	// Safe dangling symlink whose target stays inside sessionRoot.
	danglingSafe := filepath.Join(sessionRoot, "dangling-safe.jsonl")
	if err := os.Symlink(filepath.Join(sessionRoot, "sub", "safe-target.jsonl"), danglingSafe); err != nil {
		t.Fatalf("Symlink(danglingSafe) error = %v", err)
	}

	recSvc := &recordingEngineService{}
	handler := NewServer(recSvc, WithSessionRoot(sessionRoot))

	rejected := []struct {
		name string
		body string
	}{
		{name: "absolute_outside_sessionPath", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(outsideFile) + `}}`},
		{name: "absolute_outside_forkPath", body: `{"prompt":"hi","session":{"forkPath":` + mustJSON(outsideFile) + `}}`},
		{name: "sibling_prefix_trap", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(filepath.Join(siblingDir, "s.jsonl")) + `}}`},
		{name: "relative_traversal", body: `{"prompt":"hi","session":{"sessionPath":"../outside.jsonl"}}`},
		{name: "nested_traversal", body: `{"prompt":"hi","session":{"forkPath":"sub/../../outside.jsonl"}}`},
		{name: "symlink_file_escape", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(symlinkEscape) + `}}`},
		{name: "symlink_parent_escape_new_file", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(filepath.Join(dirSymlink, "new.jsonl")) + `}}`},
		{name: "dangling_file_symlink_abs_escape", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(danglingFileAbs) + `}}`},
		{name: "dangling_file_symlink_rel_escape", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(danglingFileRel) + `}}`},
		{name: "dangling_file_symlink_fork_escape", body: `{"prompt":"hi","session":{"forkPath":` + mustJSON(danglingFileAbs) + `}}`},
		{name: "dangling_dir_symlink_escape", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(filepath.Join(danglingDir, "new.jsonl")) + `}}`},
		{name: "symlink_loop_rejected", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(loopA) + `}}`},
		{name: "not_a_directory_error_rejected", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(filepath.Join(regularFile, "child.jsonl")) + `}}`},
		{name: "root_dir_itself", body: `{"prompt":"hi","session":{"sessionPath":` + mustJSON(sessionRoot) + `}}`},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/runs", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%q)", rec.Code, rec.Body.String())
			}
		})
	}

	// Safe dangling symlink resolving inside sessionRoot succeeds and resolves to target inside sessionRoot.
	reqSafe := httptest.NewRequest(http.MethodPost, "/runs", strings.NewReader(`{"prompt":"hi","session":{"sessionPath":`+mustJSON(danglingSafe)+`}}`))
	recSafe := httptest.NewRecorder()
	handler.ServeHTTP(recSafe, reqSafe)
	if recSafe.Code != http.StatusOK {
		t.Fatalf("safe dangling symlink status = %d, want 200 (body=%q)", recSafe.Code, recSafe.Body.String())
	}
	if !strings.HasSuffix(recSvc.lastOptions.SessionPath, filepath.Join("sub", "safe-target.jsonl")) {
		t.Fatalf("resolved safe dangling symlink SessionPath = %q", recSvc.lastOptions.SessionPath)
	}

	// Valid path inside sessionRoot succeeds and is passed through.
	insidePath := filepath.Join(sessionRoot, "ok.jsonl")
	req := httptest.NewRequest(http.MethodPost, "/runs", strings.NewReader(`{"prompt":"hi","session":{"sessionPath":`+mustJSON(insidePath)+`}}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid sessionPath status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if recSvc.lastOptions.SessionPath == "" {
		t.Fatal("expected SessionPath to be forwarded")
	}

	// Relative path inside sessionRoot resolves under sessionRoot.
	req2 := httptest.NewRequest(http.MethodPost, "/ai-sdk/chat", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}],"session":{"forkPath":"sub/fork.jsonl"}}`))
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("valid relative forkPath status = %d, want 200 (body=%q)", rec2.Code, rec2.Body.String())
	}
	if !strings.HasSuffix(recSvc.lastOptions.ForkPath, filepath.Join("sub", "fork.jsonl")) {
		t.Fatalf("ForkPath = %q", recSvc.lastOptions.ForkPath)
	}
}

func TestGatewaySessionClearsForkPath_BUG_51(t *testing.T) {
	recSvc := &recordingEngineService{}
	handler := NewHandlerWithOptions(recSvc, nil, testSessionResolver{
		"telegram:dm:1": "/tmp/bound-session.jsonl",
	})

	req := httptest.NewRequest(http.MethodPost, "/runs", strings.NewReader(`{"prompt":"hi","gatewaySession":"telegram:dm:1","session":{"forkPath":"/etc/passwd","continue":true,"newSession":true,"noSession":true}}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if recSvc.lastOptions.SessionPath != "/tmp/bound-session.jsonl" {
		t.Fatalf("SessionPath = %q", recSvc.lastOptions.SessionPath)
	}
	if recSvc.lastOptions.ForkPath != "" {
		t.Fatalf("ForkPath = %q, want empty when gatewaySession is set", recSvc.lastOptions.ForkPath)
	}
	if recSvc.lastOptions.Continue || recSvc.lastOptions.NewSession || recSvc.lastOptions.NoSession {
		t.Fatalf("unexpected flags left set: %+v", recSvc.lastOptions)
	}
}

func TestSSEWriteErrorCancelsAndDrainsProducer_BUG_10(t *testing.T) {
	for _, endpoint := range []struct {
		name string
		path string
		body string
	}{
		{name: "runs_agui", path: "/runs", body: `{"prompt":"stream"}`},
		{name: "ai_sdk_chat", path: "/ai-sdk/chat", body: `{"messages":[{"role":"user","content":"stream"}]}`},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			producerDone := make(chan struct{})
			cancelCalled := make(chan struct{}, 1)
			svc := &blockingStreamService{
				producerDone: producerDone,
				cancelCalled: cancelCalled,
			}
			handler := NewHandler(svc)
			req := httptest.NewRequest(http.MethodPost, endpoint.path, strings.NewReader(endpoint.body))
			fw := &failingResponseWriter{header: http.Header{}, failAfter: 1}

			handlerDone := make(chan struct{})
			go func() {
				defer close(handlerDone)
				handler.ServeHTTP(fw, req)
			}()

			select {
			case <-handlerDone:
			case <-time.After(1 * time.Second):
				t.Fatal("handler deadlocked after SSE write error")
			}
			select {
			case <-producerDone:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("producer goroutine leaked after SSE write error")
			}
			select {
			case <-cancelCalled:
			default:
				t.Fatal("expected CancelRun to be called on early SSE disconnect")
			}
		})
	}
}

func TestRunEventsEndpointReplaysAndStreamsFromHub(t *testing.T) {
	hub := observe.NewHub(16, 5)
	hub.StartRun("run/special:1", "hello")
	hub.Publish(engine.Event{RunID: "run/special:1", Kind: engine.EventRunStarted, MessageID: "m1"})
	hub.Publish(engine.Event{RunID: "run/special:1", Kind: engine.EventTextDelta, MessageID: "m1", TextDelta: "hi"})
	hub.Publish(engine.Event{RunID: "run/special:1", Kind: engine.EventRunFinished})
	hub.FinishSubscribers("run/special:1")

	server := httptest.NewServer(NewHandlerWithHub(&recordingEngineService{}, hub))
	defer server.Close()

	resp, err := http.Get(server.URL + "/runs/run%2Fspecial%3A1/events")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var types []string
	if err := sse.Read(resp.Body, func(ev sse.Event) error {
		var p map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &p); err != nil {
			return err
		}
		types = append(types, p["type"].(string))
		return nil
	}); err != nil {
		t.Fatalf("sse.Read() error = %v", err)
	}
	assertHasType(t, types, "RUN_STARTED")
	assertHasType(t, types, "TEXT_MESSAGE_CONTENT")
	assertHasType(t, types, "TEXT_MESSAGE_END")
	assertHasType(t, types, "RUN_FINISHED")
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type recordingEngineService struct {
	lastOptions engine.SessionOptions
	lastCancel  string
}

func (s *recordingEngineService) Start(_ context.Context, opts engine.SessionOptions) (engine.Session, error) {
	s.lastOptions = opts
	return &recordingEngineSession{}, nil
}

func (s *recordingEngineService) Cancel(runID string) bool {
	s.lastCancel = runID
	return true
}

type recordingEngineSession struct{}

func (s *recordingEngineSession) Submit(_ context.Context, _ engine.RunRequest) (engine.Run, error) {
	events := make(chan engine.Event, 2)
	done := make(chan engine.RunResult, 1)
	events <- engine.Event{RunID: "run-rec", Kind: engine.EventRunStarted}
	events <- engine.Event{RunID: "run-rec", Kind: engine.EventRunFinished}
	close(events)
	done <- engine.RunResult{}
	close(done)
	return engine.Run{ID: "run-rec", Events: events, Done: done}, nil
}

func (s *recordingEngineSession) Reset()                {}
func (s *recordingEngineSession) State() chat.State     { return chat.NewState() }
func (s *recordingEngineSession) CancelRun(string) bool { return true }

type blockingStreamService struct {
	producerDone chan struct{}
	cancelCalled chan struct{}
}

func (s *blockingStreamService) Start(_ context.Context, _ engine.SessionOptions) (engine.Session, error) {
	return &blockingStreamSession{
		producerDone: s.producerDone,
		cancelCalled: s.cancelCalled,
	}, nil
}

func (s *blockingStreamService) Cancel(string) bool { return true }

type blockingStreamSession struct {
	producerDone chan struct{}
	cancelCalled chan struct{}
}

func (s *blockingStreamSession) Submit(ctx context.Context, _ engine.RunRequest) (engine.Run, error) {
	// Small unbuffered/tiny channel so producer would deadlock if handler didn't cancel & drain.
	events := make(chan engine.Event, 1)
	done := make(chan engine.RunResult, 1)
	go func() {
		defer close(s.producerDone)
		defer close(events)
		defer close(done)
		for i := 0; i < 100; i++ {
			select {
			case <-ctx.Done():
				done <- engine.RunResult{Err: ctx.Err()}
				return
			case events <- engine.Event{RunID: "run-block", MessageID: "m1", Kind: engine.EventTextDelta, TextDelta: "chunk"}:
			}
		}
		done <- engine.RunResult{}
	}()
	return engine.Run{ID: "run-block", Events: events, Done: done}, nil
}

func (s *blockingStreamSession) Reset()            {}
func (s *blockingStreamSession) State() chat.State { return chat.NewState() }
func (s *blockingStreamSession) CancelRun(string) bool {
	select {
	case s.cancelCalled <- struct{}{}:
	default:
	}
	return true
}

type failingResponseWriter struct {
	header    http.Header
	writes    int
	failAfter int
}

func (w *failingResponseWriter) Header() http.Header { return w.header }
func (w *failingResponseWriter) WriteHeader(int)     {}
func (w *failingResponseWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > w.failAfter {
		return 0, errors.New("broken pipe")
	}
	return len(p), nil
}

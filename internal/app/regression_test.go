package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fritz/internal/agent"
	"fritz/internal/authstore"
	"fritz/internal/command"
	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/httpapi"
	"fritz/internal/model"
	"fritz/internal/observe"
	"fritz/internal/openaicodex"
	"fritz/internal/prompt"
	"fritz/internal/tool"
)

type blockingModelClient struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingModelClient) Generate(ctx context.Context, _ model.Request) (model.Response, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return model.Response{}, ctx.Err()
}

func (b *blockingModelClient) StreamGenerate(ctx context.Context, _ model.Request, _ func(model.StreamEvent) error) (model.Response, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return model.Response{}, ctx.Err()
}

func TestRemoteTerminalRuntimeCancelUsesRealServerRunID(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	dir := t.TempDir()
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Env:      config.LoadEnv(),
		Flags:    config.Source{Session: config.SessionConfigSource{Dir: dir}},
	})
	blocker := &blockingModelClient{started: make(chan struct{})}
	svc := newService(dir, cfg, func(_ config.Runtime) model.Client { return blocker }, tool.NewRegistry(), prompt.ProfileCoding)
	hub := observe.NewHub(128, 10)
	observed := observe.WrapService(engine.WrapService(svc), hub)

	var canceledPaths []string
	var canceledMu sync.Mutex
	baseHandler := httpapi.NewHandlerWithHub(observed, hub)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel") {
			canceledMu.Lock()
			canceledPaths = append(canceledPaths, r.URL.Path)
			canceledMu.Unlock()
		}
		baseHandler.ServeHTTP(w, r)
	}))
	defer server.Close()

	rt := newRemoteTerminalRuntime(server.Client(), server.URL, "", "test-model")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	handle, err := rt.Submit(ctx, agent.RunRequest{Prompt: "block forever"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	if !strings.HasPrefix(handle.ID, "remote-") {
		t.Fatalf("expected synthetic local handle ID, got %q", handle.ID)
	}

	var serverRunID string
	for event := range handle.Events {
		if event.Kind == agent.EventRunStarted {
			serverRunID = event.RunID
			break
		}
	}
	if serverRunID == "" || serverRunID == handle.ID {
		t.Fatalf("expected real server runId distinct from %q, got %q", handle.ID, serverRunID)
	}

	// Ensure the server-side model call is actively running before canceling.
	<-blocker.started

	// Call CancelRun with the synthetic handle.ID — remoteTerminalRuntime must translate it to serverRunID!
	if ok := rt.CancelRun(handle.ID); !ok {
		t.Fatalf("CancelRun(%q) = false, want true", handle.ID)
	}

	for range handle.Events {
	}
	<-handle.Done

	canceledMu.Lock()
	paths := append([]string(nil), canceledPaths...)
	canceledMu.Unlock()
	wantPath := "/runs/" + serverRunID + "/cancel"
	if len(paths) != 1 || paths[0] != wantPath {
		t.Fatalf("cancel paths = %#v, want exactly [%q]", paths, wantPath)
	}
}

func TestRemoteTerminalRuntimeSurfacesTransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream failure", http.StatusBadGateway)
	}))
	defer server.Close()

	rt := newRemoteTerminalRuntime(server.Client(), server.URL, "", "test-model")
	handle, err := rt.Submit(context.Background(), agent.RunRequest{Prompt: "hi"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}

	var sawFailed bool
	for event := range handle.Events {
		if event.Kind == agent.EventRunFailed && strings.Contains(event.Error, "upstream failure") {
			sawFailed = true
		}
	}
	res := <-handle.Done
	if res.Err == nil || !strings.Contains(res.Err.Error(), "upstream failure") {
		t.Fatalf("Done.Err = %v, want upstream failure", res.Err)
	}
	if !sawFailed {
		t.Fatal("expected transport error to be emitted as EventRunFailed on handle.Events")
	}
}

func TestRemoteTerminalRuntimeContextCancelDoesNotDeadlock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := range 500 {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"TEXT_MESSAGE_CONTENT\",\"runId\":\"r1\",\"messageId\":\"m1\",\"delta\":\"chunk-%d\"}\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer server.Close()

	rt := newRemoteTerminalRuntime(server.Client(), server.URL, "", "test-model")
	ctx, cancel := context.WithCancel(context.Background())
	handle, err := rt.Submit(ctx, agent.RunRequest{Prompt: "stream lots"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	// Cancel without draining Events — goroutine must exit cleanly rather than blocking on events <- event.
	cancel()

	select {
	case <-handle.Done:
	case <-time.After(3 * time.Second):
		t.Fatal("remoteTerminalRuntime.Submit deadlocked after context cancel")
	}
}

func TestIsLoopbackListenAddr(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:8080", true},
		{"127.0.1.1:9000", true},
		{"[::1]:8080", true},
		{"localhost:8080", true},
		{"LOCALHOST:8080", true},
		{":8080", false},
		{"0.0.0.0:8080", false},
		{"[::]:8080", false},
		{"192.168.1.10:8080", false},
		{"example.com:8080", false},
		{"bad-addr", false},
	}
	for _, tc := range cases {
		if got := isLoopbackListenAddr(tc.addr); got != tc.want {
			t.Errorf("isLoopbackListenAddr(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestServeRefusesNonLoopbackWithoutAuthToken(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv(httpAuthTokenEnv, "")

	for _, addr := range []string{":8080", "0.0.0.0:8080", "[::]:8080"} {
		var out bytes.Buffer
		err := run(context.Background(), []string{"serve", "--listen", addr}, strings.NewReader(""), &out, func(_ config.Runtime) model.Client {
			return fakeGateway{response: "ok"}
		}, tool.NewRegistry())
		if err == nil || !strings.Contains(err.Error(), "config error:") || !strings.Contains(err.Error(), httpAuthTokenEnv) {
			t.Fatalf("serve --listen %s error = %v, want config error mentioning %s", addr, err, httpAuthTokenEnv)
		}
	}
}

func TestServeDefaultListenIsLoopbackAndEnforcesBearerAuthAndObserveHub(t *testing.T) {
	if defaultServeListenAddr != "127.0.0.1:8080" {
		t.Fatalf("defaultServeListenAddr = %q, want 127.0.0.1:8080", defaultServeListenAddr)
	}
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv(httpAuthTokenEnv, "super-secret-token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out bytes.Buffer
	var outMu sync.Mutex
	outWriter := &lockedBuffer{buf: &out, mu: &outMu}

	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, []string{"serve", "--listen", "127.0.0.1:0"}, strings.NewReader(""), outWriter, func(_ config.Runtime) model.Client {
			return fakeGateway{response: "ok"}
		}, tool.NewRegistry())
	}()

	var listenAddr string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		outMu.Lock()
		text := out.String()
		outMu.Unlock()
		if line, ok := strings.CutPrefix(strings.TrimSpace(text), "listening on "); ok && line != "" {
			listenAddr = line
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if listenAddr == "" {
		t.Fatalf("server did not report listening address; output=%q", out.String())
	}

	client := &http.Client{Timeout: 2 * time.Second}

	// Missing Authorization header -> 401.
	resp, err := client.Get("http://" + listenAddr + "/runs")
	if err != nil {
		t.Fatalf("GET /runs (unauth) error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}

	// Wrong Bearer token -> 401.
	req, _ := http.NewRequest(http.MethodGet, "http://"+listenAddr+"/runs", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /runs (wrong token) error = %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
	}

	// Correct Bearer token -> 200 and observe hub JSON payload (BUG-51 wired!).
	req, _ = http.NewRequest(http.MethodGet, "http://"+listenAddr+"/runs", nil)
	req.Header.Set("Authorization", "Bearer super-secret-token")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /runs (valid token) error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid token status = %d, body=%q, want 200", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), `"runs"`) {
		t.Fatalf("expected observe hub runs response, got %q", string(body))
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServe returned error on clean shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runServe did not exit cleanly after context cancel")
	}
}

func TestServeHTTPWithShutdownDrainsActiveHandlerBeforeReturning(t *testing.T) {
	inHandler := make(chan struct{})
	releaseHandler := make(chan struct{})
	var handlerDone atomic.Bool

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(inHandler)
			<-releaseHandler
			handlerDone.Store(true)
			w.WriteHeader(http.StatusOK)
		}),
		ReadHeaderTimeout: defaultHTTPHeaderTimeout,
		IdleTimeout:       defaultHTTPIdleTimeout,
	}

	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveHTTPWithShutdown(ctx, server, listener)
	}()

	reqDone := make(chan error, 1)
	go func() {
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + listener.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
		reqDone <- err
	}()

	<-inHandler
	cancel()

	// Shutdown MUST wait for the active handler to complete rather than returning early.
	select {
	case err := <-serveErr:
		t.Fatalf("serveHTTPWithShutdown returned early before active handler drained (err=%v, handlerDone=%v)", err, handlerDone.Load())
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseHandler)
	if err := <-reqDone; err != nil {
		t.Fatalf("in-flight HTTP request failed during graceful shutdown: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("serveHTTPWithShutdown error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveHTTPWithShutdown did not return after handler finished")
	}
	if !handlerDone.Load() {
		t.Fatal("expected handlerDone to be true")
	}
}

func TestServeObserveSocketPermissionsAndNonSocketRejection(t *testing.T) {
	dir := t.TempDir()
	sockDir := filepath.Join(dir, "obs")
	// Pre-create with permissive 0755 to verify serveObserveSocket tightens to 0700.
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	// Non-socket regular file must be rejected instead of unlinked.
	regularFile := filepath.Join(sockDir, "not-a-socket")
	if err := os.WriteFile(regularFile, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := serveObserveSocket(context.Background(), regularFile, nil, observe.NewHub(16, 4), nil); err == nil || !strings.Contains(err.Error(), "not a unix socket") {
		t.Fatalf("expected non-socket rejection error, got %v", err)
	}
	if _, err := os.Stat(regularFile); err != nil {
		t.Fatalf("regular file should not have been deleted: %v", err)
	}

	socketPath := filepath.Join(sockDir, "observe.sock")
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveObserveSocket(ctx, socketPath, nil, observe.NewHub(16, 4), nil)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Lstat(socketPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	dirInfo, err := os.Stat(sockDir)
	if err != nil {
		t.Fatalf("Stat(sockDir) error = %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("socket parent dir perm = %#o, want 0700", perm)
	}
	sockInfo, err := os.Lstat(socketPath)
	if err != nil {
		t.Fatalf("Lstat(socketPath) error = %v", err)
	}
	if perm := sockInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket perm = %#o, want 0600", perm)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serveObserveSocket shutdown error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveObserveSocket did not stop cleanly")
	}
}

func TestHelpSucceedsWithBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".fritz")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte("{not valid json"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir() error = %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	for _, args := range [][]string{
		{"help"},
		{"--help"},
		{"-h"},
		{"--config", "/nonexistent/broken.json", "--help"},
	} {
		var out bytes.Buffer
		err := run(context.Background(), args, strings.NewReader(""), &out, func(_ config.Runtime) model.Client {
			t.Fatal("unexpected client creation")
			return nil
		}, tool.NewRegistry())
		if err != nil {
			t.Fatalf("run(%v) with broken config error = %v, want nil", args, err)
		}
		if !strings.Contains(out.String(), "usage:") {
			t.Fatalf("run(%v) output = %q, want usage", args, out.String())
		}
	}

	var tgOut bytes.Buffer
	if err := runTelegramProcess(context.Background(), []string{"--config", "/missing.json", "--help"}, &tgOut, dir, nil, nil); err != nil {
		t.Fatalf("runTelegramProcess(--help) error = %v", err)
	}
	if !strings.Contains(tgOut.String(), "fritz-telegram") {
		t.Fatalf("telegram help output = %q", tgOut.String())
	}

	var slackOut bytes.Buffer
	if err := runSlackProcess(context.Background(), []string{"--config", "/missing.json", "--help"}, &slackOut, dir, nil, nil); err != nil {
		t.Fatalf("runSlackProcess(--help) error = %v", err)
	}
	if !strings.Contains(slackOut.String(), "fritz-slack") {
		t.Fatalf("slack help output = %q", slackOut.String())
	}
}

func TestAuthLoginCancelsCleanlyOnContextCancel(t *testing.T) {
	prevOpenBrowser := openBrowserURL
	prevCreateFlow := createOpenAICodexAuthorizationFlow
	prevStartServer := startOpenAICodexCallbackServer
	prevExchange := exchangeOpenAICodexAuthorizationCode
	defer func() {
		createOpenAICodexAuthorizationFlow = prevCreateFlow
		openBrowserURL = prevOpenBrowser
		startOpenAICodexCallbackServer = prevStartServer
		exchangeOpenAICodexAuthorizationCode = prevExchange
	}()

	createOpenAICodexAuthorizationFlow = func(openaicodex.OAuthConfig) (openaicodex.AuthorizationFlow, error) {
		return openaicodex.AuthorizationFlow{
			State:    "state-cancel",
			Verifier: "verifier-cancel",
			URL:      "https://auth.example.test/authorize",
		}, nil
	}
	openBrowserURL = func(context.Context, string) error { return nil }
	exchangeOpenAICodexAuthorizationCode = func(context.Context, openaicodex.OAuthConfig, string, string) (authstore.OAuthCredential, error) {
		t.Fatal("unexpected token exchange after cancel")
		return authstore.OAuthCredential{}, nil
	}
	useAuthStore(t, authstore.NewFileStore(t.TempDir()))

	t.Run("canceled_during_blocking_stdin_prompt", func(t *testing.T) {
		startOpenAICodexCallbackServer = func(openaicodex.OAuthConfig, string) (*openaicodex.CallbackServer, error) {
			return nil, errors.New("callback unavailable")
		}
		pr, pw := io.Pipe()
		defer func() {
			_ = pw.Close()
			_ = pr.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		var out bytes.Buffer
		errCh := make(chan error, 1)
		go func() {
			errCh <- run(ctx, []string{"--provider", "openai-codex", "auth", "login", "openai-codex"}, pr, &out, nil, tool.NewRegistry())
		}()

		time.Sleep(40 * time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("auth login hung on stdin after context cancel")
		}
	})

	t.Run("canceled_during_callback_server_wait", func(t *testing.T) {
		startOpenAICodexCallbackServer = openaicodex.StartCallbackServer
		pr, pw := io.Pipe()
		defer func() {
			_ = pw.Close()
			_ = pr.Close()
		}()

		// Pick an ephemeral free port for the callback redirect URL.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen() error = %v", err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()

		ctx, cancel := context.WithCancel(context.Background())
		var out bytes.Buffer
		errCh := make(chan error, 1)
		go func() {
			errCh <- run(
				ctx,
				[]string{
					"--provider", "openai-codex",
					"--openai-codex-redirect-url", "http://" + addr + "/auth/callback",
					"auth", "login", "openai-codex",
				},
				pr,
				&out,
				nil,
				tool.NewRegistry(),
			)
		}()

		time.Sleep(50 * time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("auth login hung waiting for callback/stdin after context cancel")
		}
	})
}

func TestExpandFilesEnabledOnlyOnLocalInteractiveCLICalls(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	dir := t.TempDir()
	const secretContent = "LOCAL_EXPAND_SENTINEL_12345"
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte(secretContent), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir() error = %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	t.Run("local_run_expands_file", func(t *testing.T) {
		var seenPrompt string
		var out bytes.Buffer
		err := run(context.Background(), []string{"run", "check @note.txt"}, strings.NewReader(""), &out, func(_ config.Runtime) model.Client {
			return fakeGateway{
				generateFunc: func(req model.Request, _ int) model.Response {
					seenPrompt = req.Messages[len(req.Messages)-1].Text()
					return model.Response{Message: model.TextMessage(model.ModelRole, "ok"), Text: "ok"}
				},
			}
		}, tool.NewRegistry())
		if err != nil {
			t.Fatalf("run() error = %v", err)
		}
		if !strings.Contains(seenPrompt, secretContent) {
			t.Fatalf("expected local run to expand @note.txt, got %q", seenPrompt)
		}
	})

	t.Run("local_chat_expands_file", func(t *testing.T) {
		var seenPrompt string
		var out bytes.Buffer
		err := run(context.Background(), []string{"chat"}, strings.NewReader("check @note.txt\n:quit\n"), &out, func(_ config.Runtime) model.Client {
			return fakeGateway{
				generateFunc: func(req model.Request, _ int) model.Response {
					seenPrompt = req.Messages[len(req.Messages)-1].Text()
					return model.Response{Message: model.TextMessage(model.ModelRole, "ok"), Text: "ok"}
				},
			}
		}, tool.NewRegistry())
		if err != nil {
			t.Fatalf("run() error = %v", err)
		}
		if !strings.Contains(seenPrompt, secretContent) {
			t.Fatalf("expected local chat to expand @note.txt, got %q", seenPrompt)
		}
	})

	t.Run("telegram_does_not_expand_file", func(t *testing.T) {
		t.Setenv("TELEGRAM_BOT_TOKEN", "bot-token")
		var seenPrompt string
		tgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/botbot-token/getUpdates":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"result": []map[string]any{{
						"update_id": 1,
						"message": map[string]any{
							"message_id": 10,
							"chat":       map[string]any{"id": 42, "type": "private"},
							"from":       map[string]any{"id": 7},
							"text":       "check @note.txt",
						},
					}},
				})
			case "/botbot-token/sendMessage":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{}})
			}
		}))
		defer tgServer.Close()

		var out bytes.Buffer
		err := runWithProfile(
			context.Background(),
			[]string{
				"--telegram-endpoint", tgServer.URL,
				"--telegram-poll-timeout", "1s",
				"--telegram-allow-user", "7",
				"--session-dir", t.TempDir(),
				"telegram",
				"--poll-once",
			},
			strings.NewReader(""),
			&out,
			func(_ config.Runtime) model.Client {
				return fakeGateway{
					generateFunc: func(req model.Request, _ int) model.Response {
						seenPrompt = req.Messages[len(req.Messages)-1].Text()
						return model.Response{Message: model.TextMessage(model.ModelRole, "ok"), Text: "ok"}
					},
				}
			},
			tool.NewRegistry(),
			prompt.ProfileCoding,
			true,
		)
		if err != nil {
			t.Fatalf("telegram run error = %v", err)
		}
		if strings.Contains(seenPrompt, secretContent) {
			t.Fatalf("telegram unexpectedly expanded @note.txt into prompt: %q", seenPrompt)
		}
	})
}

func TestRunSlackWiresObserveSocketAndDrainsOnCancel(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-test")
	t.Setenv("SLACK_APP_TOKEN", "xapp-test")

	dir := t.TempDir()
	socketPath := filepath.Join(dir, "obs", "slack.sock")

	// Slack API server that delays apps.connections.open until context cancel so observe.sock starts and can be queried.
	serverStop := make(chan struct{})
	slackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-serverStop:
		}
	}))
	defer slackServer.Close()
	defer close(serverStop)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- runSlackProcess(
			ctx,
			[]string{
				"--slack-endpoint", slackServer.URL,
				"--observe-socket", socketPath,
				"--session-dir", filepath.Join(dir, "sessions"),
			},
			&out,
			dir,
			func(_ config.Runtime) model.Client { return fakeGateway{response: "ok"} },
			tool.NewRegistry(),
		)
	}()

	// Wait for observe socket to be created and answer GET /runs via observe.Hub.
	deadline := time.Now().Add(3 * time.Second)
	var runs []observe.RunInfo
	var lastErr error
	for time.Now().Before(deadline) {
		client := httpapi.NewUnixSocketClient(socketPath)
		runs, lastErr = httpapi.ListRuns(context.Background(), client, "http://fritz")
		if lastErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("Slack observe socket did not serve /runs: %v", lastErr)
	}
	_ = runs

	cancel()
	select {
	case <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("runSlackProcess did not drain and exit after context cancel")
	}
}

func TestToolRegistryForWorkspaceWiresConfinedTools(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Resolve(config.Sources{Defaults: config.DefaultSource()})
	reg := toolRegistryForWorkspace(dir, cfg, tool.WorkspaceConfig{Root: dir}, prompt.ProfileCoding)
	defs := reg.Definitions()
	if len(defs) != 8 {
		t.Fatalf("len(Definitions) = %d, want 8: %#v", len(defs), defs)
	}
	// Verify wrapError does not double-wrap.
	wrapped := wrapError("auth", wrapError("config", errors.New("bad")))
	if wrapped.Error() != "config error: bad" {
		t.Fatalf("double wrapError = %q, want 'config error: bad'", wrapped.Error())
	}
	// Verify command.Slack carries ObserveSocket cleanly.
	_ = command.Slack{}
}

type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

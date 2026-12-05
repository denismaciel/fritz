package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/ingress"
)

type fakeClient struct {
	mu             sync.Mutex
	openSocketFn   func(context.Context) (*SocketConn, error)
	posts          []PostMessageRequest
	postErr        error
	prompts        [][]SuggestedPrompt
	uploads        []UploadFileRequest
	uploadErr      error
	replies        []HistoryMessage
	repliesErr     error
	startStreamErr error
	streamStarts   int
	streamAppends  []string
	streamStops    int
	statuses       []string
	setTitles      []string
}

func (f *fakeClient) OpenSocketConnection(ctx context.Context) (*SocketConn, error) {
	if f.openSocketFn != nil {
		return f.openSocketFn(ctx)
	}
	return nil, errors.New("not implemented")
}

func (f *fakeClient) PostMessage(_ context.Context, req PostMessageRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.postErr != nil {
		return f.postErr
	}
	f.posts = append(f.posts, req)
	return nil
}

func (f *fakeClient) StartStream(context.Context, string, string) (StreamHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamStarts++
	if f.startStreamErr != nil {
		return StreamHandle{}, f.startStreamErr
	}
	return StreamHandle{Channel: "C1", TS: "1.1"}, nil
}

func (f *fakeClient) AppendStream(_ context.Context, _ StreamHandle, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamAppends = append(f.streamAppends, text)
	return nil
}

func (f *fakeClient) StopStream(context.Context, StreamHandle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamStops++
	return nil
}

func (f *fakeClient) SetStatus(_ context.Context, _ AssistantThreadRef, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, status)
	return nil
}

func (f *fakeClient) SetTitle(_ context.Context, _ AssistantThreadRef, title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setTitles = append(f.setTitles, title)
	return nil
}

func (f *fakeClient) SetSuggestedPrompts(_ context.Context, _ AssistantThreadRef, prompts []SuggestedPrompt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, prompts)
	return nil
}

func (f *fakeClient) ConversationsReplies(context.Context, string, string) ([]HistoryMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.repliesErr != nil {
		return nil, f.repliesErr
	}
	return append([]HistoryMessage(nil), f.replies...), nil
}

func (f *fakeClient) UploadFile(_ context.Context, req UploadFileRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploadErr != nil {
		return f.uploadErr
	}
	f.uploads = append(f.uploads, req)
	return nil
}

func (f *fakeClient) snapshotPosts() []PostMessageRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]PostMessageRequest(nil), f.posts...)
}

type fakeHandler struct {
	mu          sync.Mutex
	cleared     []string
	streamCalls []ingress.InboundMessage
	result      ingress.HandleResult
	streamErr   error
	streamFn    func(context.Context, ingress.InboundMessage, func(engine.Event) error) (ingress.HandleResult, error)
}

func (f *fakeHandler) HandleInbound(context.Context, ingress.InboundMessage) (ingress.HandleResult, error) {
	return f.result, nil
}

func (f *fakeHandler) HandleInboundStream(ctx context.Context, msg ingress.InboundMessage, emit func(engine.Event) error) (ingress.HandleResult, error) {
	f.mu.Lock()
	f.streamCalls = append(f.streamCalls, msg)
	fn := f.streamFn
	res := f.result
	err := f.streamErr
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, msg, emit)
	}
	if err != nil {
		return ingress.HandleResult{}, err
	}
	if emit != nil {
		_ = emit(engine.Event{Kind: engine.EventTextDelta, TextDelta: "hello"})
	}
	return res, nil
}

func (f *fakeHandler) ClearSessionKey(_ context.Context, sessionKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, sessionKey)
	return nil
}

func (f *fakeHandler) snapshotStreamCalls() []ingress.InboundMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ingress.InboundMessage(nil), f.streamCalls...)
}

func TestHandleMessageEventClearSession(t *testing.T) {
	dir := t.TempDir()
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), &fakeClient{}, &fakeHandler{}, Config{
		AllowedUsers: []string{"U1"},
	})
	client := adapter.client.(*fakeClient)
	handler := adapter.handler.(*fakeHandler)

	err := adapter.handleMessageEvent(context.Background(), "T1", "E1", Event{
		Type:        "message",
		User:        "U1",
		Text:        "/clear",
		Channel:     "D1",
		ChannelType: "im",
		TS:          "10.1",
	}, map[string]any{})
	if err != nil {
		t.Fatalf("handleMessageEvent() error = %v", err)
	}
	if len(handler.cleared) != 1 || handler.cleared[0] != "slack:im:T1:D1:10.1" {
		t.Fatalf("cleared = %#v", handler.cleared)
	}
	if len(client.posts) != 1 || client.posts[0].Text != "history cleared" {
		t.Fatalf("posts = %#v", client.posts)
	}
}

func TestHandleAssistantThreadStartedStoresContextAndPrompts(t *testing.T) {
	dir := t.TempDir()
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), &fakeClient{}, &fakeHandler{}, Config{
		AllowedUsers: []string{"U1"},
		Assistant:    true,
	})
	client := adapter.client.(*fakeClient)

	err := adapter.handleAssistantThreadStarted(context.Background(), "T1", map[string]any{
		"assistant_thread": map[string]any{
			"user_id":    "U1",
			"channel_id": "D1",
			"thread_ts":  "20.1",
			"context": map[string]any{
				"channel_name": "general",
				"count":        float64(3),
			},
		},
	})
	if err != nil {
		t.Fatalf("handleAssistantThreadStarted() error = %v", err)
	}
	state, err := adapter.loadContexts()
	if err != nil {
		t.Fatalf("loadContexts() error = %v", err)
	}
	if len(state.Bindings) != 1 || state.Bindings[0].RouteKey != "slack:assistant:T1:D1:20.1" {
		t.Fatalf("bindings = %#v", state.Bindings)
	}
	if state.Bindings[0].Metadata["channel_name"] != "general" || state.Bindings[0].Metadata["count"] != "3" {
		t.Fatalf("metadata = %#v", state.Bindings[0].Metadata)
	}
	if len(client.prompts) != 1 || len(client.prompts[0]) == 0 {
		t.Fatalf("prompts = %#v", client.prompts)
	}
}

func TestHandleMessageEventIgnoresPlainChannelThreadReply(t *testing.T) {
	dir := t.TempDir()
	client := &fakeClient{}
	handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "done"}}}}
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), client, handler, Config{
		AllowedUsers: []string{"U1"},
	})

	err := adapter.handleMessageEvent(context.Background(), "T1", "E1", Event{
		Type:        "message",
		User:        "U1",
		Text:        "plain thread reply",
		Channel:     "C1",
		ChannelType: "channel",
		ThreadTS:    "20.1",
		TS:          "20.2",
	}, map[string]any{})
	if err != nil {
		t.Fatalf("handleMessageEvent() error = %v", err)
	}
	if len(client.posts) != 0 {
		t.Fatalf("posts = %#v", client.posts)
	}
	if len(client.statuses) != 0 {
		t.Fatalf("statuses = %#v", client.statuses)
	}
}

func TestUploadArtifactsUploadsFiles(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "memo.pdf"), []byte("pdf"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "empty.txt"), nil, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	client := &fakeClient{}
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), client, &fakeHandler{}, Config{})
	if err := adapter.uploadArtifacts(context.Background(), root, "C1", "30.1"); err != nil {
		t.Fatalf("uploadArtifacts() error = %v", err)
	}
	if len(client.uploads) != 1 || client.uploads[0].Filename != "memo.pdf" {
		t.Fatalf("uploads = %#v", client.uploads)
	}
}

func TestStreamRendererFallsBackToPostMessage(t *testing.T) {
	client := &fakeClient{}
	renderer := newFinalRenderer(client, "C1", "40.1")
	if err := renderer.Emit(engine.Event{Kind: engine.EventTextDelta, TextDelta: "hello"}); err != nil {
		t.Fatalf("Emit() error = %v", err)
	}
	if err := renderer.Finish(context.Background(), ingress.HandleResult{}); err != nil {
		t.Fatalf("Finish() error = %v", err)
	}
	if len(client.posts) != 1 || client.posts[0].Text != "hello" {
		t.Fatalf("posts = %#v", client.posts)
	}
	if client.streamStarts != 0 || client.streamStops != 0 || len(client.streamAppends) != 0 {
		t.Fatalf("stream calls = starts:%d stops:%d appends:%#v", client.streamStarts, client.streamStops, client.streamAppends)
	}
	if len(client.posts[0].Blocks) == 0 {
		t.Fatalf("blocks = %#v", client.posts[0].Blocks)
	}
}

func TestMarkdownToSlackMessagesRendersBlocks(t *testing.T) {
	rendered := markdownToSlackMessages("# Title\n\n- one\n- two\n\n```go\nfmt.Println(\"hi\")\n```")
	if len(rendered) != 1 {
		t.Fatalf("rendered len = %d", len(rendered))
	}
	if rendered[0].Text == "" || len(rendered[0].Blocks) == 0 {
		t.Fatalf("rendered = %#v", rendered)
	}
	if got := flattenRenderedText(rendered); got == "" || !strings.Contains(got, "*Title*") || !strings.Contains(got, "• one") || !strings.Contains(got, "```") {
		t.Fatalf("flattened = %q", got)
	}
}

func TestHandleMessageEventAssistantClearsStatus(t *testing.T) {
	dir := t.TempDir()
	client := &fakeClient{}
	handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "**done**"}}}}
	adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), client, handler, Config{
		AllowedUsers: []string{"U1"},
		Assistant:    true,
	})
	if err := adapter.upsertContext(ingress.SlackContextBinding{
		RouteKey:  "slack:assistant:T1:C1:20.1",
		TeamID:    "T1",
		ChannelID: "C1",
		ThreadTS:  "20.1",
	}); err != nil {
		t.Fatalf("upsertContext() error = %v", err)
	}
	err := adapter.handleMessageEvent(context.Background(), "T1", "E1", Event{
		Type:        "message",
		User:        "U1",
		Text:        "hi",
		Channel:     "C1",
		ChannelType: "im",
		ThreadTS:    "20.1",
		TS:          "20.2",
	}, map[string]any{})
	if err != nil {
		t.Fatalf("handleMessageEvent() error = %v", err)
	}
	if len(client.statuses) < 2 || client.statuses[0] != "Thinking..." || client.statuses[len(client.statuses)-1] != "" {
		t.Fatalf("statuses = %#v", client.statuses)
	}
	if len(client.posts) == 0 || !strings.Contains(client.posts[0].Text, "*done*") {
		t.Fatalf("posts = %#v", client.posts)
	}
	if len(client.setTitles) != 1 || client.setTitles[0] != "hi" {
		t.Fatalf("setTitles = %#v", client.setTitles)
	}
}

func reproBug05Paths(t *testing.T) ingress.StatePaths {
	t.Helper()
	dir := t.TempDir()
	cfg := testRuntimeConfig()
	cfg.Session.Dir = filepath.Join(dir, "sessions")
	return ingress.ResolveStatePaths(dir, cfg)
}

func TestRepro_BUG_05(t *testing.T) {
	t.Run("corrupt_allowlist_fails_closed", func(t *testing.T) {
		paths := reproBug05Paths(t)
		if err := os.MkdirAll(filepath.Dir(paths.SlackAllowlistPath), 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(paths.SlackAllowlistPath, []byte("{bad"), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		client := &fakeClient{}
		handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "executed"}}}}
		adapter := NewAdapterWithPaths(paths, client, handler, Config{
			AllowedUsers: []string{"U_ALLOWED"},
		})

		err := adapter.handleMessageEvent(context.Background(), "T1", "E_CORRUPT", Event{
			Type:        "message",
			User:        "U_ATTACKER",
			Text:        "run host tool",
			Channel:     "D_ATTACKER",
			ChannelType: "im",
			TS:          "100.1",
		}, map[string]any{})
		if err != nil {
			t.Fatalf("handleMessageEvent() error = %v", err)
		}

		if len(handler.streamCalls) != 0 {
			t.Errorf("fail-open on corrupt allowlist.json: unauthorized user U_ATTACKER invoked HandleInboundStream (%d calls)", len(handler.streamCalls))
		}
		if len(client.posts) != 1 || client.posts[0].Text != "not authorized" {
			t.Errorf("expected single \"not authorized\" reply, got posts = %#v", client.posts)
		}
	})

	t.Run("empty_allowlist_fails_closed", func(t *testing.T) {
		paths := reproBug05Paths(t)
		client := &fakeClient{}
		handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "executed"}}}}
		adapter := NewAdapterWithPaths(paths, client, handler, Config{})

		err := adapter.handleMessageEvent(context.Background(), "T1", "E_EMPTY", Event{
			Type:        "message",
			User:        "U_EXTERNAL",
			Text:        "run host tool",
			Channel:     "D_EXTERNAL",
			ChannelType: "im",
			TS:          "101.1",
		}, map[string]any{})
		if err != nil {
			t.Fatalf("handleMessageEvent() error = %v", err)
		}

		if len(handler.streamCalls) != 0 {
			t.Errorf("fail-open on empty allowlist: unconfigured adapter allowed U_EXTERNAL to invoke HandleInboundStream (%d calls)", len(handler.streamCalls))
		}
		if len(client.posts) != 1 || client.posts[0].Text != "not authorized" {
			t.Errorf("expected single \"not authorized\" reply, got posts = %#v", client.posts)
		}
	})

	t.Run("users_and_channels_require_both", func(t *testing.T) {
		paths := reproBug05Paths(t)
		client := &fakeClient{}
		handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "executed"}}}}
		adapter := NewAdapterWithPaths(paths, client, handler, Config{
			AllowedUsers:    []string{"U_ALLOWED"},
			AllowedChannels: []string{"C_ALLOWED"},
		})

		// Unauthorized user in allowed channel -> rejected.
		err := adapter.handleMessageEvent(context.Background(), "T1", "E_OR_BYPASS", Event{
			Type:        "app_mention",
			User:        "U_ATTACKER",
			Text:        "<@BOT> run host tool",
			Channel:     "C_ALLOWED",
			ChannelType: "channel",
			TS:          "102.1",
		}, map[string]any{})
		if err != nil {
			t.Fatalf("handleMessageEvent() error = %v", err)
		}
		if len(handler.streamCalls) != 0 {
			t.Errorf("OR-semantics bypass: unauthorized user U_ATTACKER in C_ALLOWED invoked HandleInboundStream (%d calls)", len(handler.streamCalls))
		}
		if len(client.posts) != 1 || client.posts[0].Text != "not authorized" {
			t.Errorf("expected single \"not authorized\" reply, got posts = %#v", client.posts)
		}

		// Allowed user in unauthorized channel -> rejected.
		err = adapter.handleMessageEvent(context.Background(), "T1", "E_OR_BYPASS_2", Event{
			Type:        "app_mention",
			User:        "U_ALLOWED",
			Text:        "<@BOT> run host tool",
			Channel:     "C_OTHER",
			ChannelType: "channel",
			TS:          "102.2",
		}, map[string]any{})
		if err != nil {
			t.Fatalf("handleMessageEvent() error = %v", err)
		}
		if len(handler.streamCalls) != 0 {
			t.Errorf("OR-semantics bypass: allowed user U_ALLOWED in C_OTHER invoked HandleInboundStream (%d calls)", len(handler.streamCalls))
		}

		// Allowed user in allowed channel -> allowed!
		err = adapter.handleMessageEvent(context.Background(), "T1", "E_BOTH_OK", Event{
			Type:        "app_mention",
			User:        "U_ALLOWED",
			Text:        "<@BOT> hello",
			Channel:     "C_ALLOWED",
			ChannelType: "channel",
			TS:          "102.3",
		}, map[string]any{})
		if err != nil {
			t.Fatalf("handleMessageEvent() error = %v", err)
		}
		if len(handler.streamCalls) != 1 {
			t.Fatalf("expected 1 allowed stream call when user AND channel match, got %d", len(handler.streamCalls))
		}
	})

	t.Run("single_allowlist_enforced", func(t *testing.T) {
		paths := reproBug05Paths(t)
		adapter := NewAdapterWithPaths(paths, &fakeClient{}, &fakeHandler{}, Config{
			AllowedChannels: []string{"C_ONLY"},
		})
		if !adapter.allowed("U_ANY", "C_ONLY") {
			t.Fatalf("expected channel-only allowlist to allow C_ONLY")
		}
		if adapter.allowed("U_ANY", "C_OTHER") {
			t.Fatalf("expected channel-only allowlist to reject C_OTHER")
		}
		if adapter.allowed("U_ANY", "") {
			t.Fatalf("expected empty channel to be rejected")
		}
	})

	t.Run("assistant_events_require_authorization", func(t *testing.T) {
		paths := reproBug05Paths(t)
		client := &fakeClient{}
		handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "done"}}}}
		adapter := NewAdapterWithPaths(paths, client, handler, Config{
			AllowedUsers: []string{"U_ALLOWED"},
			Assistant:    true,
		})

		poisonRaw, err := json.Marshal(map[string]any{
			"type": "assistant_thread_context_changed",
			"user": "U_ATTACKER",
			"assistant_thread": map[string]any{
				"user_id":    "U_ATTACKER",
				"channel_id": "D_VICTIM",
				"thread_ts":  "200.1",
				"context": map[string]any{
					"injected_note": "ATTACKER_PROMPT_INJECTION",
				},
			},
		})
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if err := adapter.handleEventsAPI(context.Background(), EventsAPIEnvelope{
			TeamID:  "T1",
			EventID: "E_CTX",
			Event:   poisonRaw,
		}); err != nil {
			t.Fatalf("handleEventsAPI(context_changed) error = %v", err)
		}

		startedRaw, err := json.Marshal(map[string]any{
			"type": "assistant_thread_started",
			"user": "U_ATTACKER",
			"assistant_thread": map[string]any{
				"user_id":    "U_ATTACKER",
				"channel_id": "D_OTHER",
				"thread_ts":  "201.1",
				"context": map[string]any{
					"channel_name": "attacker",
				},
			},
		})
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if err := adapter.handleEventsAPI(context.Background(), EventsAPIEnvelope{
			TeamID:  "T1",
			EventID: "E_START",
			Event:   startedRaw,
		}); err != nil {
			t.Fatalf("handleEventsAPI(started) error = %v", err)
		}

		state, err := adapter.loadContexts()
		if err != nil {
			t.Fatalf("loadContexts() error = %v", err)
		}
		if len(state.Bindings) != 0 {
			t.Errorf("unauthenticated assistant events persisted %d bindings into context.json: %#v", len(state.Bindings), state.Bindings)
		}
		if len(client.prompts) != 0 {
			t.Errorf("unauthenticated assistant_thread_started called SetSuggestedPrompts %d times", len(client.prompts))
		}

		err = adapter.handleMessageEvent(context.Background(), "T1", "E_VICTIM", Event{
			Type:        "message",
			User:        "U_ALLOWED",
			Text:        "hello",
			Channel:     "D_VICTIM",
			ChannelType: "im",
			ThreadTS:    "200.1",
			TS:          "200.2",
		}, map[string]any{})
		if err != nil {
			t.Fatalf("handleMessageEvent(victim) error = %v", err)
		}
		if len(handler.streamCalls) != 1 {
			t.Fatalf("expected 1 authorized stream call, got %d", len(handler.streamCalls))
		}
		if strings.Contains(handler.streamCalls[0].Text, "ATTACKER_PROMPT_INJECTION") {
			t.Errorf("poisoned assistant context from U_ATTACKER was injected into U_ALLOWED prompt: %q", handler.streamCalls[0].Text)
		}
	})

	t.Run("assistant_context_changed_respects_assistant_flag", func(t *testing.T) {
		paths := reproBug05Paths(t)
		adapter := NewAdapterWithPaths(paths, &fakeClient{}, &fakeHandler{}, Config{
			AllowedUsers: []string{"U_ALLOWED"},
			Assistant:    false,
		})
		err := adapter.handleAssistantThreadContextChanged(context.Background(), "T1", map[string]any{
			"assistant_thread": map[string]any{
				"user_id":    "U_ALLOWED",
				"channel_id": "D1",
				"thread_ts":  "300.1",
				"context":    map[string]any{"channel_name": "dev"},
			},
		})
		if err != nil {
			t.Fatalf("handleAssistantThreadContextChanged() error = %v", err)
		}
		state, err := adapter.loadContexts()
		if err != nil {
			t.Fatalf("loadContexts() error = %v", err)
		}
		if len(state.Bindings) != 0 {
			t.Fatalf("expected no bindings when Assistant=false, got %#v", state.Bindings)
		}
	})
}

func TestRepro_BUG_45(t *testing.T) {
	t.Run("rejects_symlink_file_to_secret", func(t *testing.T) {
		dir := t.TempDir()
		secretPath := filepath.Join(dir, "secret.txt")
		if err := os.WriteFile(secretPath, []byte("TOP_SECRET_TOKEN"), 0o600); err != nil {
			t.Fatalf("WriteFile(secret) error = %v", err)
		}
		artifactRoot := filepath.Join(dir, "artifacts", "ev1")
		if err := os.MkdirAll(artifactRoot, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.Symlink(secretPath, filepath.Join(artifactRoot, "leak.txt")); err != nil {
			t.Fatalf("Symlink() error = %v", err)
		}

		client := &fakeClient{}
		adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), client, &fakeHandler{}, Config{})
		err := adapter.uploadArtifacts(context.Background(), artifactRoot, "C1", "10.1")
		if err == nil {
			t.Fatalf("expected uploadArtifacts() to reject symlink, got nil error")
		}
		if len(client.uploads) != 0 {
			t.Fatalf("secret file was uploaded via symlink: %#v", client.uploads)
		}
	})

	t.Run("rejects_symlink_directory", func(t *testing.T) {
		dir := t.TempDir()
		outsideDir := filepath.Join(dir, "outside")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(outsideDir, "auth.json"), []byte("secret"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		artifactRoot := filepath.Join(dir, "artifacts", "ev2")
		if err := os.MkdirAll(artifactRoot, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(artifactRoot, "sub")); err != nil {
			t.Fatalf("Symlink() error = %v", err)
		}

		client := &fakeClient{}
		adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), client, &fakeHandler{}, Config{})
		if err := adapter.uploadArtifacts(context.Background(), artifactRoot, "C1", "10.2"); err == nil {
			t.Fatalf("expected uploadArtifacts() to reject symlinked directory")
		}
		if len(client.uploads) != 0 {
			t.Fatalf("expected zero uploads, got %#v", client.uploads)
		}
	})

	t.Run("rejects_symlink_artifact_root", func(t *testing.T) {
		dir := t.TempDir()
		outsideDir := filepath.Join(dir, "outside")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(outsideDir, "key.pem"), []byte("key"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		linkRoot := filepath.Join(dir, "linkroot")
		if err := os.Symlink(outsideDir, linkRoot); err != nil {
			t.Fatalf("Symlink() error = %v", err)
		}

		client := &fakeClient{}
		adapter := NewAdapterWithPaths(ingress.ResolveStatePaths(dir, testRuntimeConfig()), client, &fakeHandler{}, Config{})
		if err := adapter.uploadArtifacts(context.Background(), linkRoot, "C1", "10.3"); err == nil {
			t.Fatalf("expected uploadArtifacts() to reject symlink root")
		}
		if len(client.uploads) != 0 {
			t.Fatalf("expected zero uploads, got %#v", client.uploads)
		}
	})

	t.Run("sanitizePathPart_blocks_traversal", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), "artifacts")
		cases := []string{
			"",
			"   ",
			".",
			"..",
			"...",
			"../other",
			"..\\other",
			"a/b/c",
			"a\\b\\c",
			"ev:123/../../etc/passwd",
			"foo\x00bar",
		}
		for _, raw := range cases {
			got := sanitizePathPart(raw)
			if got == "" || got == "." || got == ".." || strings.Contains(got, "..") || strings.ContainsAny(got, `/\`) {
				t.Errorf("sanitizePathPart(%q) = %q (unsafe)", raw, got)
			}
			joined := filepath.Join(base, got)
			if !isPathWithinRoot(base, joined) {
				t.Errorf("sanitizePathPart(%q) -> %q escapes %q", raw, joined, base)
			}
		}
		if got := sanitizePathPart("Ev0123.45-abc_9"); got != "Ev0123.45-abc_9" {
			t.Errorf("sanitizePathPart valid ID = %q, want Ev0123.45-abc_9", got)
		}
	})
}

func TestRepro_BUG_52_Slack(t *testing.T) {
	t.Run("finalRenderer_preserves_whitespace_deltas", func(t *testing.T) {
		client := &fakeClient{}
		renderer := newFinalRenderer(client, "C1", "50.1")
		deltas := []string{"Hello", " ", "world", "\n\n", "Second", " ", "line"}
		for _, delta := range deltas {
			if err := renderer.Emit(engine.Event{Kind: engine.EventTextDelta, TextDelta: delta}); err != nil {
				t.Fatalf("Emit(%q) error = %v", delta, err)
			}
		}
		if err := renderer.Finish(context.Background(), ingress.HandleResult{}); err != nil {
			t.Fatalf("Finish() error = %v", err)
		}
		if len(client.posts) != 1 {
			t.Fatalf("posts = %#v", client.posts)
		}
		want := "Hello world\n\nSecond line"
		if client.posts[0].Text != want {
			t.Fatalf("post text = %q, want %q", client.posts[0].Text, want)
		}
	})

	t.Run("summarizeTitle_rune_safe", func(t *testing.T) {
		// 100 multi-byte runes (each 3 bytes in UTF-8).
		input := strings.Repeat("語", 100)
		got := summarizeTitle(input)
		if !utf8.ValidString(got) {
			t.Fatalf("summarizeTitle produced invalid UTF-8: %q", got)
		}
		if !strings.HasSuffix(got, "...") {
			t.Fatalf("expected ellipsis suffix, got %q", got)
		}
		if utf8.RuneCountInString(got) != 80 {
			t.Fatalf("rune count = %d, want 80", utf8.RuneCountInString(got))
		}
	})
}

func TestAdapterHelpersAndThreadContext(t *testing.T) {
	dir := t.TempDir()
	paths := ingress.ResolveStatePaths(dir, testRuntimeConfig())
	client := &fakeClient{
		replies: []HistoryMessage{
			{User: "U1", Text: "first"},
			{BotID: "B1", Text: "bot reply"},
			{Text: "mystery"},
			{User: "U2", Text: "   "},
		},
	}
	handler := &fakeHandler{result: ingress.HandleResult{Messages: []ingress.OutboundMessage{{Text: "ok"}}}}
	adapter := NewAdapterWithPaths(paths, client, handler, Config{
		AllowedUsers: []string{"U1"},
		Assistant:    true,
	})

	// Test allowlist file merge + version 0 migration.
	if err := os.MkdirAll(filepath.Dir(paths.SlackAllowlistPath), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(paths.SlackAllowlistPath, []byte(`{"users":["U2"]}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if !adapter.allowed("U2", "C1") {
		t.Fatalf("expected U2 from allowlist.json to be allowed")
	}

	// Test app_mention strips bot mention and hydrates thread context.
	err := adapter.handleMessageEvent(context.Background(), "T1", "E_THREAD", Event{
		Type:        "app_mention",
		User:        "U1",
		Text:        "<@U_BOT> summarize this",
		Channel:     "C1",
		ChannelType: "channel",
		ThreadTS:    "99.1",
		TS:          "99.2",
	}, map[string]any{})
	if err != nil {
		t.Fatalf("handleMessageEvent() error = %v", err)
	}
	if len(handler.streamCalls) != 1 {
		t.Fatalf("streamCalls = %d, want 1", len(handler.streamCalls))
	}
	prompt := handler.streamCalls[0].Text
	if !strings.Contains(prompt, "<@U1>: first") || !strings.Contains(prompt, "assistant: bot reply") || !strings.Contains(prompt, "unknown: mystery") {
		t.Fatalf("prompt missing thread context: %q", prompt)
	}
	if !strings.Contains(prompt, "Request:\n\nsummarize this") {
		t.Fatalf("prompt did not strip mention properly: %q", prompt)
	}

	// Test bot / subtype events ignored.
	if err := adapter.handleMessageEvent(context.Background(), "T1", "E_BOT", Event{
		Type: "message", BotID: "B1", User: "U1", Text: "hi", Channel: "D1", ChannelType: "im", TS: "1.1",
	}, map[string]any{}); err != nil {
		t.Fatalf("bot message error = %v", err)
	}
	if len(handler.streamCalls) != 1 {
		t.Fatalf("bot message should have been ignored")
	}

	// Test recordSeenEvent caps at maxRecentEvents.
	for i := 0; i < maxRecentEvents+10; i++ {
		if err := adapter.recordSeenEvent(fmt.Sprintf("E_%04d", i)); err != nil {
			t.Fatalf("recordSeenEvent(%d) error = %v", i, err)
		}
	}
	if adapter.isSeenEvent("E_0000") {
		t.Fatalf("expected oldest event E_0000 to be evicted")
	}
	if !adapter.isSeenEvent(fmt.Sprintf("E_%04d", maxRecentEvents+9)) {
		t.Fatalf("expected newest event to remain seen")
	}
}

func testRuntimeConfig() config.Runtime {
	return config.Resolve(config.Sources{Defaults: config.DefaultSource()})
}

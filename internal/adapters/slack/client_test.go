package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"fritz/internal/httpx"
)

func TestNewHTTPClientUsesBoundedClientByDefault(t *testing.T) {
	cNil := NewHTTPClient(nil, "", "xoxb-1", "xapp-1")
	if cNil.client == nil || cNil.client == http.DefaultClient {
		t.Fatalf("expected bounded httpx client for nil input, got %v", cNil.client)
	}
	if cNil.client.Timeout <= 0 {
		t.Fatalf("expected non-zero timeout on default client, got %v", cNil.client.Timeout)
	}

	cDefault := NewHTTPClient(http.DefaultClient, "", "xoxb-1", "xapp-1")
	if cDefault.client == http.DefaultClient {
		t.Fatalf("expected http.DefaultClient to be replaced with bounded httpx client")
	}
	if cDefault.client.Timeout <= 0 || cDefault.client.CheckRedirect == nil {
		t.Fatalf("expected bounded timeout and redirect policy on default client")
	}
}

func TestRepro_BUG_33_UploadFileAndFormEndpoints(t *testing.T) {
	var uploadedBytes []byte
	var gotUploadURLForm bool
	var gotCompleteJSON bool

	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("upload method = %s, want POST", r.Method)
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("upload request leaked Authorization header")
		}
		body, _ := io.ReadAll(r.Body)
		uploadedBytes = body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK - 12"))
	}))
	defer uploadServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer xoxb-test" {
			t.Errorf("auth header = %q, want Bearer xoxb-test", got)
		}
		switch r.URL.Path {
		case "/files.getUploadURLExternal":
			ct := r.Header.Get("Content-Type")
			if !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
				t.Errorf("files.getUploadURLExternal content-type = %q, want application/x-www-form-urlencoded", ct)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_arguments"}`))
				return
			}
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm() error = %v", err)
			}
			if r.FormValue("filename") != "report.txt" || r.FormValue("length") != "12" {
				t.Errorf("form values = %v", r.Form)
			}
			gotUploadURLForm = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"upload_url":"` + uploadServer.URL + `","file_id":"F123"}`))
		case "/files.completeUploadExternal":
			ct := r.Header.Get("Content-Type")
			if !strings.HasPrefix(ct, "application/json") {
				t.Errorf("files.completeUploadExternal content-type = %q, want application/json", ct)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("Decode() error = %v", err)
			}
			if body["channel_id"] != "C1" || body["thread_ts"] != "100.1" {
				t.Errorf("complete body = %#v", body)
			}
			gotCompleteJSON = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiServer.Close()

	client := NewHTTPClient(apiServer.Client(), apiServer.URL, "xoxb-test", "xapp-test")
	err := client.UploadFile(context.Background(), UploadFileRequest{
		ChannelID: "C1",
		ThreadTS:  "100.1",
		Title:     "Report",
		Filename:  "report.txt",
		Bytes:     []byte("hello world!"),
	})
	if err != nil {
		t.Fatalf("UploadFile() error = %v", err)
	}
	if !gotUploadURLForm {
		t.Fatalf("files.getUploadURLExternal was not called with form encoding")
	}
	if string(uploadedBytes) != "hello world!" {
		t.Fatalf("uploadedBytes = %q, want %q", string(uploadedBytes), "hello world!")
	}
	if !gotCompleteJSON {
		t.Fatalf("files.completeUploadExternal was not called")
	}
}

func TestRepro_BUG_33_ConversationsRepliesUsesFormEncoding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conversations.replies" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		ct := r.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			t.Errorf("conversations.replies content-type = %q, want application/x-www-form-urlencoded", ct)
			_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_arguments"}`))
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm() error = %v", err)
		}
		if r.FormValue("channel") != "C1" || r.FormValue("ts") != "123.45" {
			t.Errorf("form = %v", r.Form)
		}
		_, _ = w.Write([]byte(`{"ok":true,"messages":[{"user":"U1","text":"hi","ts":"123.45"}]}`))
	}))
	defer server.Close()

	client := NewHTTPClient(server.Client(), server.URL, "xoxb-test", "xapp-test")
	msgs, err := client.ConversationsReplies(context.Background(), "C1", "123.45")
	if err != nil {
		t.Fatalf("ConversationsReplies() error = %v", err)
	}
	if len(msgs) != 1 || msgs[0].User != "U1" || msgs[0].Text != "hi" {
		t.Fatalf("msgs = %#v", msgs)
	}
}

func TestHTTPClientUploadFileErrorCases(t *testing.T) {
	t.Run("missing_upload_url_field", func(t *testing.T) {
		// Returning legacy "url" instead of "upload_url" must fail with missing upload url.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"url":"http://example.invalid","file_id":"F1"}`))
		}))
		defer server.Close()
		client := NewHTTPClient(server.Client(), server.URL, "xoxb-test", "xapp-test")
		err := client.UploadFile(context.Background(), UploadFileRequest{Filename: "a.txt", Bytes: []byte("x")})
		if err == nil || !strings.Contains(err.Error(), "slack upload url missing") {
			t.Fatalf("err = %v, want slack upload url missing", err)
		}
	})

	t.Run("upload_http_error_includes_status", func(t *testing.T) {
		uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream broken"))
		}))
		defer uploadServer.Close()

		apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"upload_url":"` + uploadServer.URL + `","file_id":"F1"}`))
		}))
		defer apiServer.Close()

		client := NewHTTPClient(apiServer.Client(), apiServer.URL, "xoxb-test", "xapp-test")
		err := client.UploadFile(context.Background(), UploadFileRequest{Filename: "a.txt", Bytes: []byte("x")})
		if err == nil || !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "upstream broken") {
			t.Fatalf("err = %v, want status 502 and body snippet", err)
		}
	})
}

func TestHTTPClientMethodsAndErrorHandling(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	}))
	defer wsServer.Close()
	wsURL := "ws" + strings.TrimPrefix(wsServer.URL, "http")

	var appendBody map[string]any
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apps.connections.open":
			if r.Header.Get("Authorization") != "Bearer xapp-secret" {
				t.Errorf("expected app token, got %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"ok":true,"url":"` + wsURL + `"}`))
		case "/chat.postMessage":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/chat.startStream":
			_, _ = w.Write([]byte(`{"ok":true,"ts":"55.1"}`))
		case "/chat.appendStream":
			_ = json.NewDecoder(r.Body).Decode(&appendBody)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/chat.stopStream", "/assistant.threads.setStatus", "/assistant.threads.setTitle", "/assistant.threads.setSuggestedPrompts":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		}
	}))
	defer apiServer.Close()

	client := NewHTTPClient(apiServer.Client(), apiServer.URL, "xoxb-secret", "xapp-secret")
	ctx := context.Background()

	sock, err := client.OpenSocketConnection(ctx)
	if err != nil {
		t.Fatalf("OpenSocketConnection() error = %v", err)
	}
	_ = sock.Close()

	if err := client.PostMessage(ctx, PostMessageRequest{Channel: "C1", Text: "hi"}); err != nil {
		t.Fatalf("PostMessage() error = %v", err)
	}
	handle, err := client.StartStream(ctx, "C1", "10.1")
	if err != nil || handle.TS != "55.1" {
		t.Fatalf("StartStream() = %#v, err = %v", handle, err)
	}
	// Whitespace delta must NOT be dropped by AppendStream.
	if err := client.AppendStream(ctx, handle, " "); err != nil {
		t.Fatalf("AppendStream() error = %v", err)
	}
	if appendBody["markdown_text"] != " " {
		t.Fatalf("AppendStream dropped whitespace delta: %#v", appendBody)
	}
	if err := client.StopStream(ctx, handle); err != nil {
		t.Fatalf("StopStream() error = %v", err)
	}
	ref := AssistantThreadRef{ChannelID: "D1", ThreadTS: "10.1"}
	if err := client.SetStatus(ctx, ref, "Thinking..."); err != nil {
		t.Fatalf("SetStatus() error = %v", err)
	}
	if err := client.SetTitle(ctx, ref, "Title"); err != nil {
		t.Fatalf("SetTitle() error = %v", err)
	}
	if err := client.SetSuggestedPrompts(ctx, ref, defaultSuggestedPrompts()); err != nil {
		t.Fatalf("SetSuggestedPrompts() error = %v", err)
	}
	// Empty refs/args are safe no-ops.
	if err := client.SetStatus(ctx, AssistantThreadRef{}, "x"); err != nil {
		t.Fatalf("SetStatus(empty) error = %v", err)
	}
	if err := client.SetTitle(ctx, ref, "   "); err != nil {
		t.Fatalf("SetTitle(empty) error = %v", err)
	}
	if err := client.SetSuggestedPrompts(ctx, ref, nil); err != nil {
		t.Fatalf("SetSuggestedPrompts(empty) error = %v", err)
	}
}

func TestHTTPClientRateLimitRetryAndBoundedReads(t *testing.T) {
	t.Run("retries_429_with_retry_after", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("rate_limited"))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer server.Close()

		client := NewHTTPClient(server.Client(), server.URL, "xoxb-1", "xapp-1")
		if err := client.PostMessage(context.Background(), PostMessageRequest{Channel: "C1", Text: "hi"}); err != nil {
			t.Fatalf("PostMessage() error = %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("rejects_oversized_response_body", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			// Write > maxSlackAPIResponseBytes.
			chunk := strings.Repeat("a", 1024*1024)
			for i := 0; i < 5; i++ {
				_, _ = w.Write([]byte(chunk))
			}
		}))
		defer server.Close()

		client := NewHTTPClient(server.Client(), server.URL, "xoxb-1", "xapp-1")
		err := client.PostMessage(context.Background(), PostMessageRequest{Channel: "C1", Text: "hi"})
		if !errors.Is(err, httpx.ErrBodyTooLarge) {
			t.Fatalf("err = %v, want errors.Is(_, httpx.ErrBodyTooLarge)", err)
		}
	})

	t.Run("scrubs_authorization_on_cross_origin_redirect", func(t *testing.T) {
		var leakedAuth string
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leakedAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer target.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/chat.postMessage", http.StatusTemporaryRedirect)
		}))
		defer redirector.Close()

		client := NewHTTPClient(nil, redirector.URL, "xoxb-super-secret", "xapp-secret")
		if err := client.PostMessage(context.Background(), PostMessageRequest{Channel: "C1", Text: "hi"}); err != nil {
			t.Fatalf("PostMessage() error = %v", err)
		}
		if leakedAuth != "" {
			t.Fatalf("Authorization header leaked across origin redirect: %q", leakedAuth)
		}
	})
}

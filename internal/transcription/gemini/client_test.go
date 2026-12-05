package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fritz/internal/httpx"
	"fritz/internal/transcription"
)

func TestClientConfiguresBoundedHTTPClient(t *testing.T) {
	client := NewClient("test-key")
	if client.httpClient == nil {
		t.Fatal("expected non-nil httpClient")
	}
	if client.httpClient == http.DefaultClient {
		t.Fatal("expected dedicated httpx client, not http.DefaultClient")
	}
	if client.httpClient.Timeout <= 0 {
		t.Fatalf("expected positive Timeout, got %v", client.httpClient.Timeout)
	}
	if client.httpClient.CheckRedirect == nil {
		t.Fatal("expected CheckRedirect configured to strip credentials cross-origin")
	}
}

func TestClientTranscribeUploadsAudioAndReturnsText(t *testing.T) {
	var sawUpload atomic.Bool
	var sawGenerate atomic.Bool
	var sawDelete atomic.Bool
	var deleteKey atomic.Value
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			sawUpload.Store(true)
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upload body: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if string(body) != "voice-bytes" {
				t.Errorf("upload body = %q", string(body))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"name":"files/123","uri":"files/123","mimeType":"audio/ogg","state":"ACTIVE"}}`)
		case r.URL.Path == "/v1beta/models/gemini-3-flash-preview:generateContent" && r.Method == http.MethodPost:
			sawGenerate.Store(true)
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode generate payload: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			contents := payload["contents"].([]any)
			parts := contents[0].(map[string]any)["parts"].([]any)
			if parts[0].(map[string]any)["text"] == "" {
				t.Error("missing prompt text")
			}
			fileData := parts[1].(map[string]any)["file_data"].(map[string]any)
			if fileData["file_uri"] != "files/123" || fileData["mime_type"] != "audio/ogg" {
				t.Errorf("file_data = %#v", fileData)
			}
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"transcribed words"}]}}]}`)
		case r.URL.Path == "/v1beta/files/123" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			deleteKey.Store(r.Header.Get("x-goog-api-key"))
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	text, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
		FileName: "note.ogg",
	})
	if err != nil {
		t.Fatalf("Transcribe() error = %v", err)
	}
	if text != "transcribed words" {
		t.Fatalf("text = %q", text)
	}
	if !sawUpload.Load() || !sawGenerate.Load() || !sawDelete.Load() {
		t.Fatalf("sawUpload=%v sawGenerate=%v sawDelete=%v", sawUpload.Load(), sawGenerate.Load(), sawDelete.Load())
	}
	if got, _ := deleteKey.Load().(string); got != "test-key" {
		t.Fatalf("delete x-goog-api-key = %q, want %q", got, "test-key")
	}
}

func TestClientTranscribeRejectsEmptyTranscriptAndDeletesFile(t *testing.T) {
	var sawDelete atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"uri":"files/123","mimeType":"audio/ogg"}}`)
		case strings.HasSuffix(r.URL.Path, ":generateContent") && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"   "}]}}]}`)
		case r.URL.Path == "/v1beta/files/123" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	_, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !sawDelete.Load() {
		t.Fatal("expected uploaded file to be deleted on empty transcript error")
	}
}

func TestClientTranscribeDeletesFileOnGenerateError(t *testing.T) {
	var sawDelete atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"name":"files/err-1","uri":"https://generativelanguage.googleapis.com/v1beta/files/err-1","mimeType":"audio/ogg","state":"ACTIVE"}}`)
		case strings.HasSuffix(r.URL.Path, ":generateContent") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream failure")
		case r.URL.Path == "/v1beta/files/err-1" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	_, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected status code 500 in error, got %q", err.Error())
	}
	if !sawDelete.Load() {
		t.Fatal("expected DELETE /v1beta/files/err-1 on generateContent error")
	}
}

func TestClientTranscribePollsProcessingUntilActiveAndDeletes(t *testing.T) {
	var pollCount atomic.Int32
	var generateCalledBeforeActive atomic.Bool
	var sawGenerate atomic.Bool
	var sawDelete atomic.Bool

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"name":"files/proc-1","uri":"https://generativelanguage.googleapis.com/v1beta/files/proc-1","mimeType":"audio/ogg","state":"PROCESSING"}}`)
		case r.URL.Path == "/v1beta/files/proc-1" && r.Method == http.MethodGet:
			n := pollCount.Add(1)
			w.Header().Set("content-type", "application/json")
			if n < 3 {
				_, _ = io.WriteString(w, `{"name":"files/proc-1","uri":"https://generativelanguage.googleapis.com/v1beta/files/proc-1","mimeType":"audio/ogg","state":"PROCESSING"}`)
				return
			}
			_, _ = io.WriteString(w, `{"name":"files/proc-1","uri":"https://generativelanguage.googleapis.com/v1beta/files/proc-1","mimeType":"audio/ogg","state":"ACTIVE"}`)
		case strings.HasSuffix(r.URL.Path, ":generateContent") && r.Method == http.MethodPost:
			if pollCount.Load() < 3 {
				generateCalledBeforeActive.Store(true)
			}
			sawGenerate.Store(true)
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"polled transcript"}]}}]}`)
		case r.URL.Path == "/v1beta/files/proc-1" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	client.pollInterval = 5 * time.Millisecond
	client.pollMaxInterval = 20 * time.Millisecond
	text, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err != nil {
		t.Fatalf("Transcribe() error = %v", err)
	}
	if text != "polled transcript" {
		t.Fatalf("text = %q, want %q", text, "polled transcript")
	}
	if generateCalledBeforeActive.Load() {
		t.Fatal("generateContent was called before file became ACTIVE")
	}
	if pollCount.Load() != 3 {
		t.Fatalf("pollCount = %d, want 3", pollCount.Load())
	}
	if !sawGenerate.Load() || !sawDelete.Load() {
		t.Fatalf("sawGenerate=%v sawDelete=%v", sawGenerate.Load(), sawDelete.Load())
	}
}

func TestClientTranscribeFailsCleanlyOnFailedFileStateAndDeletes(t *testing.T) {
	t.Run("failed_during_poll", func(t *testing.T) {
		var sawGenerate atomic.Bool
		var sawDelete atomic.Bool
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
				w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
				w.WriteHeader(http.StatusOK)
			case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
				w.Header().Set("content-type", "application/json")
				_, _ = io.WriteString(w, `{"file":{"name":"files/fail-1","uri":"https://generativelanguage.googleapis.com/v1beta/files/fail-1","mimeType":"audio/ogg","state":"PROCESSING"}}`)
			case r.URL.Path == "/v1beta/files/fail-1" && r.Method == http.MethodGet:
				w.Header().Set("content-type", "application/json")
				_, _ = io.WriteString(w, `{"name":"files/fail-1","state":"FAILED","error":{"code":3,"message":"invalid audio codec"}}`)
			case strings.HasSuffix(r.URL.Path, ":generateContent"):
				sawGenerate.Store(true)
				w.WriteHeader(http.StatusBadRequest)
			case r.URL.Path == "/v1beta/files/fail-1" && r.Method == http.MethodDelete:
				sawDelete.Store(true)
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		client := NewClient("test-key", WithEndpoint(server.URL))
		client.pollInterval = 5 * time.Millisecond
		client.pollMaxInterval = 10 * time.Millisecond
		_, err := client.Transcribe(context.Background(), transcription.AudioInput{
			Bytes:    []byte("bad-audio"),
			MIMEType: "audio/ogg",
		})
		if err == nil {
			t.Fatal("expected error for FAILED file state")
		}
		if !strings.Contains(err.Error(), "invalid audio codec") {
			t.Fatalf("expected error detail in %q", err.Error())
		}
		if sawGenerate.Load() {
			t.Fatal("generateContent must not be called when file state is FAILED")
		}
		if !sawDelete.Load() {
			t.Fatal("expected DELETE cleanup even when file processing failed")
		}
	})

	t.Run("failed_immediately_on_upload", func(t *testing.T) {
		var sawGenerate atomic.Bool
		var sawDelete atomic.Bool
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
				w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
				w.WriteHeader(http.StatusOK)
			case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
				w.Header().Set("content-type", "application/json")
				_, _ = io.WriteString(w, `{"file":{"name":"files/fail-2","state":"FAILED","error":{"code":3,"message":"corrupt container"}}}`)
			case strings.HasSuffix(r.URL.Path, ":generateContent"):
				sawGenerate.Store(true)
				w.WriteHeader(http.StatusBadRequest)
			case r.URL.Path == "/v1beta/files/fail-2" && r.Method == http.MethodDelete:
				sawDelete.Store(true)
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		client := NewClient("test-key", WithEndpoint(server.URL))
		_, err := client.Transcribe(context.Background(), transcription.AudioInput{
			Bytes:    []byte("bad-audio"),
			MIMEType: "audio/ogg",
		})
		if err == nil {
			t.Fatal("expected error for FAILED file state")
		}
		if !strings.Contains(err.Error(), "corrupt container") {
			t.Fatalf("expected error detail in %q", err.Error())
		}
		if sawGenerate.Load() {
			t.Fatal("generateContent must not be called when file state is FAILED")
		}
		if !sawDelete.Load() {
			t.Fatal("expected DELETE cleanup when upload returns FAILED state")
		}
	})
}

func TestClientTranscribeExcludesThoughtPartsAndUsesFirstCandidate(t *testing.T) {
	var sawDelete atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"name":"files/thought-1","uri":"files/thought-1","mimeType":"audio/ogg","state":"ACTIVE"}}`)
		case strings.HasSuffix(r.URL.Path, ":generateContent") && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{
				"candidates": [
					{
						"content": {
							"parts": [
								{"thought": true, "text": "internal reasoning"},
								{"text": "hello "},
								{"text": "world"}
							]
						}
					},
					{
						"content": {
							"parts": [
								{"text": "duplicate second candidate"}
							]
						}
					}
				]
			}`)
		case r.URL.Path == "/v1beta/files/thought-1" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	text, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err != nil {
		t.Fatalf("Transcribe() error = %v", err)
	}
	if text != "hello world" {
		t.Fatalf("text = %q, want %q", text, "hello world")
	}
	if !sawDelete.Load() {
		t.Fatal("expected DELETE cleanup after transcription")
	}
}

func TestClientTranscribeRejectsThoughtOnlyTranscriptAndDeletes(t *testing.T) {
	var sawDelete atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"name":"files/thought-only","uri":"files/thought-only","mimeType":"audio/ogg","state":"ACTIVE"}}`)
		case strings.HasSuffix(r.URL.Path, ":generateContent") && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"thought":true,"text":"only internal thought"}]}}]}`)
		case r.URL.Path == "/v1beta/files/thought-only" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	_, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err == nil {
		t.Fatal("expected error when response only contains thought parts")
	}
	if !sawDelete.Load() {
		t.Fatal("expected DELETE cleanup on thought-only empty transcript")
	}
}

func TestClientTranscribeStripsAPIKeyOnCrossOriginRedirect(t *testing.T) {
	var seenKey atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey.Store(r.Header.Get("x-goog-api-key"))
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "stopped at redirect target")
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/landed", http.StatusFound)
	}))
	defer origin.Close()

	client := NewClient("secret-transcription-key", WithEndpoint(origin.URL))
	_, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err == nil {
		t.Fatal("expected error from redirect target 400")
	}
	if got, _ := seenKey.Load().(string); got != "" {
		t.Fatalf("expected x-goog-api-key stripped on cross-origin redirect, got %q", got)
	}
}

func TestClientTranscribeRejectsOversizedBodyAndBoundsErrorSnippet(t *testing.T) {
	t.Run("oversized_generate_response", func(t *testing.T) {
		var sawDelete atomic.Bool
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
				w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
				w.WriteHeader(http.StatusOK)
			case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
				w.Header().Set("content-type", "application/json")
				_, _ = io.WriteString(w, `{"file":{"name":"files/big-1","uri":"files/big-1","mimeType":"audio/ogg","state":"ACTIVE"}}`)
			case strings.HasSuffix(r.URL.Path, ":generateContent") && r.Method == http.MethodPost:
				w.Header().Set("content-type", "application/json")
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"`)
				chunk := strings.Repeat("x", 64*1024)
				for i := 0; i < 65; i++ {
					_, _ = io.WriteString(w, chunk)
				}
				_, _ = io.WriteString(w, `"}]}}]}`)
			case r.URL.Path == "/v1beta/files/big-1" && r.Method == http.MethodDelete:
				sawDelete.Store(true)
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		client := NewClient("test-key", WithEndpoint(server.URL))
		_, err := client.Transcribe(context.Background(), transcription.AudioInput{
			Bytes:    []byte("voice-bytes"),
			MIMEType: "audio/ogg",
		})
		if !errors.Is(err, httpx.ErrBodyTooLarge) {
			t.Fatalf("expected httpx.ErrBodyTooLarge, got %v", err)
		}
		if !sawDelete.Load() {
			t.Fatal("expected DELETE cleanup even when generate response exceeds size limit")
		}
	})

	t.Run("bounded_error_body_with_status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, strings.Repeat("Z", 128*1024))
		}))
		defer server.Close()

		client := NewClient("test-key", WithEndpoint(server.URL))
		_, err := client.Transcribe(context.Background(), transcription.AudioInput{
			Bytes:    []byte("voice-bytes"),
			MIMEType: "audio/ogg",
		})
		if err == nil {
			t.Fatal("expected error on 503")
		}
		msg := err.Error()
		if !strings.Contains(msg, "503") {
			t.Fatalf("expected status 503 in error, got %q", msg[:min(len(msg), 200)])
		}
		if len(msg) > httpx.DefaultErrorBodyLimit+256 {
			t.Fatalf("expected bounded error message, got %d bytes", len(msg))
		}
	})
}

func TestClientTranscribeEnforcesHTTPTimeout(t *testing.T) {
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(unblock)
		server.Close()
	})

	client := NewClient("test-key", WithEndpoint(server.URL), WithHTTPClient(httpx.NewClient(50*time.Millisecond)))
	start := time.Now()
	_, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout took too long: %v", time.Since(start))
	}
	var netErr net.Error
	if !errors.Is(err, context.DeadlineExceeded) && (!errors.As(err, &netErr) || !netErr.Timeout()) {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

func TestClientTranscribePollTimeoutFailsAndStillDeletes(t *testing.T) {
	var sawGenerate atomic.Bool
	var sawDelete atomic.Bool
	var pollCount atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"name":"files/timeout-1","uri":"https://generativelanguage.googleapis.com/v1beta/files/timeout-1","mimeType":"audio/ogg","state":"PROCESSING"}}`)
		case r.URL.Path == "/v1beta/files/timeout-1" && r.Method == http.MethodGet:
			pollCount.Add(1)
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"name":"files/timeout-1","state":"PROCESSING"}`)
		case strings.HasSuffix(r.URL.Path, ":generateContent"):
			sawGenerate.Store(true)
			w.WriteHeader(http.StatusBadRequest)
		case r.URL.Path == "/v1beta/files/timeout-1" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	client.pollInterval = 5 * time.Millisecond
	client.pollMaxInterval = 10 * time.Millisecond
	client.pollTimeout = 40 * time.Millisecond

	_, err := client.Transcribe(context.Background(), transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if err == nil {
		t.Fatal("expected poll timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if pollCount.Load() == 0 {
		t.Fatal("expected at least one poll before timeout")
	}
	if sawGenerate.Load() {
		t.Fatal("generateContent must not be called when polling times out")
	}
	if !sawDelete.Load() {
		t.Fatal("expected DELETE cleanup after poll timeout")
	}
}

func TestClientTranscribeDeletesFileWhenCallerContextCanceled(t *testing.T) {
	var sawDelete atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/upload/v1beta/files" && r.Method == http.MethodPost:
			w.Header().Set("x-goog-upload-url", server.URL+"/upload-session")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session" && r.Method == http.MethodPost:
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"file":{"name":"files/cancel-1","uri":"https://generativelanguage.googleapis.com/v1beta/files/cancel-1","mimeType":"audio/ogg","state":"PROCESSING"}}`)
		case r.URL.Path == "/v1beta/files/cancel-1" && r.Method == http.MethodGet:
			// Cancel caller context during polling and return PROCESSING.
			cancel()
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"name":"files/cancel-1","state":"PROCESSING"}`)
		case r.URL.Path == "/v1beta/files/cancel-1" && r.Method == http.MethodDelete:
			sawDelete.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL))
	client.pollInterval = 5 * time.Millisecond
	client.pollMaxInterval = 10 * time.Millisecond
	client.pollTimeout = 5 * time.Second

	_, err := client.Transcribe(ctx, transcription.AudioInput{
		Bytes:    []byte("voice-bytes"),
		MIMEType: "audio/ogg",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if !sawDelete.Load() {
		t.Fatal("expected DELETE cleanup to run with fresh bounded context even when caller ctx is canceled")
	}
}

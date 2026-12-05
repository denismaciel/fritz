package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"fritz/internal/httpx"
)

func TestRedactTelegramError(t *testing.T) {
	baseErr := context.Canceled
	err := redactTelegramError(errors.Join(errors.New(`Post "https://api.telegram.org/bot123456:secret/getUpdates": failed`), baseErr))
	text := err.Error()
	if strings.Contains(text, "123456:secret") {
		t.Fatalf("token leaked: %s", text)
	}
	if !strings.Contains(text, "/botREDACTED/getUpdates") {
		t.Fatalf("redacted error = %s", text)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected Unwrap to preserve context.Canceled, got %v", err)
	}

	fileErr := redactTelegramError(errors.New(`Get "https://api.telegram.org/file/bot123456:secret/photos/a.jpg": timeout`))
	if strings.Contains(fileErr.Error(), "123456:secret") || !strings.Contains(fileErr.Error(), "/file/botREDACTED/photos/a.jpg") {
		t.Fatalf("redacted file error = %s", fileErr.Error())
	}
}

func TestNewHTTPClientReplacesNilAndDefaultClientWithBoundedClient(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   *http.Client
	}{
		{name: "nil", in: nil},
		{name: "default", in: http.DefaultClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewHTTPClient(tc.in, "https://example.test", "token")
			if client.client == nil || client.client == http.DefaultClient {
				t.Fatal("expected dedicated bounded http.Client")
			}
			if client.client.Timeout <= 0 {
				t.Fatalf("Timeout = %v, want > 0", client.client.Timeout)
			}
			if client.client.CheckRedirect == nil {
				t.Fatal("expected CheckRedirect to be configured")
			}
			transport, ok := client.client.Transport.(*http.Transport)
			if !ok || transport == nil {
				t.Fatalf("expected *http.Transport, got %T", client.client.Transport)
			}
			if transport.ResponseHeaderTimeout <= 0 {
				t.Fatalf("ResponseHeaderTimeout = %v, want > 0", transport.ResponseHeaderTimeout)
			}
		})
	}
}

func TestHTTPClientSetsBotCommands(t *testing.T) {
	var got SetMyCommandsRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bottoken/setMyCommands" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
	}))
	defer server.Close()

	client := NewHTTPClient(server.Client(), server.URL, "token")
	err := client.SetMyCommands(context.Background(), SetMyCommandsRequest{Commands: []BotCommand{{
		Command: "training", Description: "Show today's training",
	}}})
	if err != nil {
		t.Fatalf("SetMyCommands() error = %v", err)
	}
	if len(got.Commands) != 1 || got.Commands[0].Command != "training" {
		t.Fatalf("commands = %#v", got.Commands)
	}
}

func TestHTTPClientDeletesWebhookWithoutDroppingUpdates(t *testing.T) {
	var got DeleteWebhookRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bottoken/deleteWebhook" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
	}))
	defer server.Close()

	client := NewHTTPClient(server.Client(), server.URL, "token")
	if err := client.DeleteWebhook(context.Background(), DeleteWebhookRequest{}); err != nil {
		t.Fatalf("DeleteWebhook() error = %v", err)
	}
	if got.DropPendingUpdates {
		t.Fatal("DeleteWebhook() dropped pending updates")
	}
}

func TestHTTPClientGetFileChecksOKFalse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bottoken/getFile" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          false,
			"error_code":  400,
			"description": "Bad Request: file is too big",
		})
	}))
	defer server.Close()

	client := NewHTTPClient(server.Client(), server.URL, "token")
	file, err := client.GetFile(context.Background(), "file-123")
	if err == nil {
		t.Fatalf("expected error for ok:false getFile, got file=%#v", file)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T (%v)", err, err)
	}
	if apiErr.ErrorCode != 400 || !strings.Contains(apiErr.Description, "file is too big") {
		t.Fatalf("apiErr = %#v", apiErr)
	}
}

func TestHTTPClientReturnsStructuredAPIErrorWithRetryAfterAndNonJSONStatus(t *testing.T) {
	t.Run("rate limit with retry_after", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":          false,
				"error_code":  429,
				"description": "Too Many Requests: retry after 4",
				"parameters":  map[string]any{"retry_after": 4},
			})
		}))
		defer server.Close()

		client := NewHTTPClient(server.Client(), server.URL, "token")
		_, err := client.GetUpdates(context.Background(), GetUpdatesRequest{})
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T (%v)", err, err)
		}
		if apiErr.StatusCode != 429 || apiErr.ErrorCode != 429 || apiErr.RetryAfter != 4*time.Second {
			t.Fatalf("apiErr = %#v", apiErr)
		}
	})

	t.Run("non-json 502 gateway error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>502 Bad Gateway</html>"))
		}))
		defer server.Close()

		client := NewHTTPClient(server.Client(), server.URL, "token")
		_, err := client.GetMe(context.Background())
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T (%v)", err, err)
		}
		if apiErr.StatusCode != 502 || !strings.Contains(apiErr.Error(), "502") || !strings.Contains(apiErr.Description, "502 Bad Gateway") {
			t.Fatalf("apiErr = %#v", apiErr)
		}
	})
}

func TestHTTPClientBoundsDownloadAndAPIResponseSizes(t *testing.T) {
	t.Run("download exceeds limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("x", 128)))
		}))
		defer server.Close()

		client := NewHTTPClient(server.Client(), server.URL, "secret-token")
		client.maxDownloadBytes = 32
		_, err := client.DownloadFile(context.Background(), "photos/big.jpg")
		if !errors.Is(err, httpx.ErrBodyTooLarge) {
			t.Fatalf("expected httpx.ErrBodyTooLarge, got %v", err)
		}
	})

	t.Run("download error body is bounded and includes status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(strings.Repeat("E", httpx.DefaultErrorBodyLimit+1024)))
		}))
		defer server.Close()

		client := NewHTTPClient(server.Client(), server.URL, "secret-token")
		_, err := client.DownloadFile(context.Background(), "photos/err.jpg")
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T (%v)", err, err)
		}
		if apiErr.StatusCode != 500 {
			t.Fatalf("StatusCode = %d", apiErr.StatusCode)
		}
		if len(apiErr.Description) > httpx.DefaultErrorBodyLimit {
			t.Fatalf("Description length = %d, exceeds %d", len(apiErr.Description), httpx.DefaultErrorBodyLimit)
		}
	})

	t.Run("api response exceeds limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"` + strings.Repeat("a", 256) + `"}}`))
		}))
		defer server.Close()

		client := NewHTTPClient(server.Client(), server.URL, "secret-token")
		client.maxAPIResponseBytes = 64
		_, err := client.GetMe(context.Background())
		if !errors.Is(err, httpx.ErrBodyTooLarge) {
			t.Fatalf("expected httpx.ErrBodyTooLarge, got %v", err)
		}
	})
}

func TestHTTPClientConcurrentRequestsRace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []Update{}})
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": File{FileID: "f1", FilePath: "photos/a.jpg"}})
		case strings.HasPrefix(r.URL.Path, "/file/bot"):
			_, _ = w.Write([]byte("img"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewHTTPClient(server.Client(), server.URL, "token")
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 4; i++ {
		wg.Add(4)
		go func() {
			defer wg.Done()
			if _, err := client.GetUpdates(context.Background(), GetUpdatesRequest{}); err != nil {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			if err := client.SendMessage(context.Background(), SendMessageRequest{ChatID: 1, Text: "hi"}); err != nil {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := client.GetFile(context.Background(), "f1"); err != nil {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := client.DownloadFile(context.Background(), "photos/a.jpg"); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent request failed: %v", err)
	}
}

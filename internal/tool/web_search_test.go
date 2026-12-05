package tool

import (
	"context"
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
)

func TestWebSearchToolFormatsTextAndSources(t *testing.T) {
	tool := newWebSearchToolWithSearcher(fakeWebSearcher{
		result: WebSearchResult{
			Text: "Fresh answer",
			Sources: []WebSearchSource{
				{Title: "One", URL: "https://example.com/1"},
				{Title: "Two", URL: "https://example.com/2"},
			},
		},
	})

	result, err := tool.Run(context.Background(), Call{
		ID:   "1",
		Name: "web_search",
		Args: map[string]any{"query": "current thing"},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	text := result.Text()
	if !strings.Contains(text, "Fresh answer") || !strings.Contains(text, "https://example.com/1") {
		t.Fatalf("text = %q", text)
	}
}

func TestGeminiWebSearcherParsesGroundedResponse(t *testing.T) {
	var sawBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll() error = %v", err)
		}
		sawBody = string(data)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{
			"candidates": [{
				"content": {"parts": [{"text": "Current answer"}]},
				"groundingMetadata": {
					"groundingChunks": [
						{"web": {"uri": "https://example.com/a", "title": "A"}},
						{"web": {"uri": "https://example.com/b", "title": "B"}},
						{"web": {"uri": "https://example.com/a", "title": "A"}}
					]
				}
			}]
		}`)
	}))
	defer server.Close()

	searcher := geminiWebSearcher{
		apiKey:     "test-key",
		endpoint:   server.URL,
		httpClient: server.Client(),
	}
	result, err := searcher.Search(context.Background(), "news now")
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Text != "Current answer" {
		t.Fatalf("Text = %q", result.Text)
	}
	if len(result.Sources) != 2 {
		t.Fatalf("Sources = %#v", result.Sources)
	}
	if !strings.Contains(sawBody, `"google_search":{}`) {
		t.Fatalf("body = %s", sawBody)
	}
}

type fakeWebSearcher struct {
	result WebSearchResult
	err    error
}

func (f fakeWebSearcher) Search(context.Context, string) (WebSearchResult, error) {
	return f.result, f.err
}

func TestNewWebSearchToolConfiguresBoundedHTTPClient(t *testing.T) {
	raw := NewWebSearchTool("test-key", "https://example.com")
	wsTool, ok := raw.(webSearchTool)
	if !ok {
		t.Fatalf("expected webSearchTool, got %T", raw)
	}
	searcher, ok := wsTool.searcher.(geminiWebSearcher)
	if !ok {
		t.Fatalf("expected geminiWebSearcher, got %T", wsTool.searcher)
	}
	if searcher.httpClient == nil {
		t.Fatal("expected non-nil httpClient")
	}
	if searcher.httpClient == http.DefaultClient {
		t.Fatal("expected dedicated httpx client, not http.DefaultClient")
	}
	if searcher.httpClient.Timeout <= 0 {
		t.Fatalf("expected positive Timeout, got %v", searcher.httpClient.Timeout)
	}
	if searcher.httpClient.CheckRedirect == nil {
		t.Fatal("expected CheckRedirect configured to strip credentials cross-origin")
	}
}

func TestNewWebSearchToolStripsAPIKeyOnCrossOriginRedirect(t *testing.T) {
	var seenKey atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey.Store(r.Header.Get("x-goog-api-key"))
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"redirected result"}]}}]}`)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/landed", http.StatusFound)
	}))
	defer origin.Close()

	wsTool := NewWebSearchTool("super-secret-key", origin.URL)
	result, err := wsTool.Run(context.Background(), Call{
		ID:   "1",
		Name: "web_search",
		Args: map[string]any{"query": "test redirect"},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !strings.Contains(result.Text(), "redirected result") {
		t.Fatalf("unexpected result text = %q", result.Text())
	}
	if got, _ := seenKey.Load().(string); got != "" {
		t.Fatalf("expected x-goog-api-key stripped on cross-origin redirect, got %q", got)
	}

	// Also verify zero-value httpClient on geminiWebSearcher does not fall back to http.DefaultClient.
	seenKey.Store("sentinel")
	searcher := geminiWebSearcher{
		apiKey:   "super-secret-key",
		endpoint: origin.URL,
	}
	if _, err := searcher.Search(context.Background(), "test redirect nil client"); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if got, _ := seenKey.Load().(string); got != "" {
		t.Fatalf("expected nil-client fallback to strip x-goog-api-key, got %q", got)
	}
}

func TestGeminiWebSearcherEnforcesTimeout(t *testing.T) {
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

	searcher := geminiWebSearcher{
		apiKey:     "test-key",
		endpoint:   server.URL,
		httpClient: httpx.NewClient(50 * time.Millisecond),
	}
	start := time.Now()
	_, err := searcher.Search(context.Background(), "stalled query")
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

func TestGeminiWebSearcherRejectsOversizedResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"`)
		chunk := strings.Repeat("a", 64*1024)
		for i := 0; i < 65; i++ { // > 4 MiB
			_, _ = io.WriteString(w, chunk)
		}
		_, _ = io.WriteString(w, `"}]}}]}`)
	}))
	defer server.Close()

	searcher := geminiWebSearcher{
		apiKey:     "test-key",
		endpoint:   server.URL,
		httpClient: httpx.NewClient(5 * time.Second),
	}
	_, err := searcher.Search(context.Background(), "huge response")
	if !errors.Is(err, httpx.ErrBodyTooLarge) {
		t.Fatalf("expected httpx.ErrBodyTooLarge, got %v", err)
	}
}

func TestGeminiWebSearcherErrorIncludesStatusCodeAndBoundsBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, strings.Repeat("E", 128*1024))
	}))
	defer server.Close()

	searcher := geminiWebSearcher{
		apiKey:     "test-key",
		endpoint:   server.URL,
		httpClient: httpx.NewClient(5 * time.Second),
	}
	_, err := searcher.Search(context.Background(), "bad gateway")
	if err == nil {
		t.Fatal("expected error on 502 status")
	}
	msg := err.Error()
	if !strings.Contains(msg, "502") {
		t.Fatalf("expected status code 502 in error, got %q", msg[:min(len(msg), 200)])
	}
	if len(msg) > httpx.DefaultErrorBodyLimit+256 {
		t.Fatalf("expected bounded error message, got %d bytes", len(msg))
	}
}

func TestGeminiWebSearcherExcludesThoughtParts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{
			"candidates": [{
				"content": {
					"parts": [
						{"thought": true, "text": "internal chain of thought"},
						{"text": "Public grounded answer"}
					]
				}
			}]
		}`)
	}))
	defer server.Close()

	searcher := geminiWebSearcher{
		apiKey:     "test-key",
		endpoint:   server.URL,
		httpClient: httpx.NewClient(5 * time.Second),
	}
	result, err := searcher.Search(context.Background(), "thought test")
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Text != "Public grounded answer" {
		t.Fatalf("Text = %q, want %q", result.Text, "Public grounded answer")
	}
}

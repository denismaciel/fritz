package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fritz/internal/httpx"
	"fritz/internal/model"
	"fritz/internal/tool"
)

func TestClientGenerate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s", r.Method)
		}
		if r.URL.Path != "/v1beta/models/gemini-3-flash-preview:generateContent" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("x-goog-api-key"); got != "test-key" {
			t.Fatalf("x-goog-api-key = %q", got)
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if _, ok := body["system_instruction"].(map[string]any); !ok {
			t.Fatalf("system_instruction = %#v", body["system_instruction"])
		}

		contents, ok := body["contents"].([]any)
		if !ok || len(contents) != 1 {
			t.Fatalf("contents = %#v", body["contents"])
		}
		tools, ok := body["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("tools = %#v", body["tools"])
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [
				{
					"content": {
						"parts": [
							{"text": "hello back"}
						]
					}
				}
			]
		}`))
	}))
	defer server.Close()

	client := NewClient(
		"test-key",
		WithEndpoint(server.URL),
		WithHTTPClient(server.Client()),
	)

	resp, err := client.Generate(context.Background(), model.Request{
		SystemPrompt: "be terse",
		Messages:     []model.Message{model.TextMessage(model.UserRole, "hi there")},
		Tools: []tool.Definition{
			{
				Name:        "read",
				Description: "Read a file",
				Parameters: tool.Parameters{
					Type: "object",
					Properties: map[string]tool.Property{
						"path": {Type: "string"},
					},
					Required: []string{"path"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if resp.Text != "hello back" {
		t.Fatalf("Generate() = %q", resp.Text)
	}
}

func TestClientGenerateWithImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		contents, _ := body["contents"].([]any)
		msg := contents[0].(map[string]any)
		parts := msg["parts"].([]any)

		foundImage := false
		for _, p := range parts {
			part := p.(map[string]any)
			if inlineData, ok := part["inline_data"].(map[string]any); ok {
				if inlineData["mime_type"] == "image/png" && inlineData["data"] == "base64data" {
					foundImage = true
				}
			}
		}
		if !foundImage {
			t.Fatalf("image part not found or incorrect: %#v", parts)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"I see a png"}]}}]}`))
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL), WithHTTPClient(server.Client()))
	resp, err := client.Generate(context.Background(), model.Request{
		Messages: []model.Message{
			{
				Role: model.UserRole,
				Parts: []model.Part{
					{Text: "what is this?"},
					{ImageData: "base64data", ImageMIMEType: "image/png"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if resp.Text != "I see a png" {
		t.Fatalf("resp.Text = %q", resp.Text)
	}
}

func TestClientGenerateNoText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[]}}]}`))
	}))
	defer server.Close()

	client := NewClient(
		"test-key",
		WithEndpoint(server.URL),
		WithHTTPClient(server.Client()),
	)

	_, err := client.Generate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi there")},
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestClientStreamGenerate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-3-flash-preview:streamGenerateContent" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("alt") != "sse" {
			t.Fatalf("alt = %q", r.URL.Query().Get("alt"))
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"thinking \",\"thought\":true}]}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"he\"}]}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"llo\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":5,\"thoughtsTokenCount\":3,\"cachedContentTokenCount\":2}}\n\n"))
	}))
	defer server.Close()

	client := NewClient(
		"test-key",
		WithEndpoint(server.URL),
		WithHTTPClient(server.Client()),
	)

	var chunks []string
	var reasoning []string
	resp, err := client.StreamGenerate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hello")},
	}, func(event model.StreamEvent) error {
		if event.TextDelta != "" {
			chunks = append(chunks, event.TextDelta)
		}
		if event.ReasoningDelta != "" {
			reasoning = append(reasoning, event.ReasoningDelta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamGenerate() error = %v", err)
	}
	if resp.Text != "hello" {
		t.Fatalf("Response.Text = %q", resp.Text)
	}
	if len(chunks) != 2 || chunks[0] != "he" || chunks[1] != "llo" {
		t.Fatalf("chunks = %#v", chunks)
	}
	if len(reasoning) != 1 || reasoning[0] != "thinking " {
		t.Fatalf("reasoning = %#v", reasoning)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 5 || resp.Usage.ReasoningTokens != 3 || resp.Usage.CachedInputTokens != 2 {
		t.Fatalf("Usage = %#v", resp.Usage)
	}
}

func TestDecodeSSEAcceptsLargeDataLine(t *testing.T) {
	text := strings.Repeat("x", 8*1024*1024+1)
	body := "data: " + `{"candidates":[{"content":{"parts":[{"text":` + strconv.Quote(text) + `}]},"finishReason":"STOP"}]}` + "\n\n"

	resp, err := decodeSSE(strings.NewReader(body), func(model.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("decodeSSE() error = %v", err)
	}
	if resp.Text != text {
		t.Fatalf("decoded text len = %d, want %d", len(resp.Text), len(text))
	}
}

func TestClientGenerateFunctionCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [
				{
					"content": {
						"parts": [
							{
								"functionCall": {
									"id": "call-1",
									"name": "read",
									"args": {"path": "README.md"}
								},
								"thoughtSignature": "sig-1"
							}
						]
					}
				}
			]
		}`))
	}))
	defer server.Close()

	client := NewClient("test-key", WithEndpoint(server.URL), WithHTTPClient(server.Client()))
	resp, err := client.Generate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "read it")},
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read" {
		t.Fatalf("ToolCalls = %#v", resp.ToolCalls)
	}
	if resp.Message.Parts[0].ThoughtSignature != "sig-1" {
		t.Fatalf("ThoughtSignature = %q", resp.Message.Parts[0].ThoughtSignature)
	}
}

func TestClientGenerateRetries429(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		current := attempts.Add(1)
		if current == 1 {
			http.Error(w, "rate limit", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}))
	defer server.Close()

	client := NewClient(
		"test-key",
		WithEndpoint(server.URL),
		WithHTTPClient(server.Client()),
		WithRetryPolicy(2, time.Millisecond),
	)

	resp, err := client.Generate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if resp.Text != "ok" {
		t.Fatalf("Response.Text = %q", resp.Text)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
}

func TestClientGenerateDoesNotRetry400(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer server.Close()

	client := NewClient(
		"test-key",
		WithEndpoint(server.URL),
		WithHTTPClient(server.Client()),
		WithRetryPolicy(3, time.Millisecond),
	)

	_, err := client.Generate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d", attempts.Load())
	}
	if !strings.Contains(err.Error(), "400 Bad Request") {
		t.Fatalf("error = %v", err)
	}
}

func TestShouldRetry(t *testing.T) {
	if !shouldRetry(&RequestError{StatusCode: http.StatusTooManyRequests}) {
		t.Fatal("expected retry for 429")
	}
	if shouldRetry(&RequestError{StatusCode: http.StatusBadRequest}) {
		t.Fatal("unexpected retry for 400")
	}
	if shouldRetry(context.Canceled) {
		t.Fatal("unexpected retry for canceled")
	}
	if !shouldRetry(timeoutNetError{}) {
		t.Fatal("expected retry for net error")
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

func TestRequestErrorIncludesBody(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Status:     "429 Too Many Requests",
		Body:       io.NopCloser(strings.NewReader("rate limited")),
	}
	err := newRequestError("generate", resp)
	if !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("error = %v", err)
	}
}

func TestNewClientUsesBoundedHTTPClientsAndScrubsCrossOriginRedirectAPIKey(t *testing.T) {
	client := NewClient("secret-key")
	if client.httpClient == nil || client.httpClient == http.DefaultClient {
		t.Fatal("streaming httpClient must not be http.DefaultClient")
	}
	if client.unaryHTTPClient == nil || client.unaryHTTPClient == http.DefaultClient || client.unaryHTTPClient.Timeout <= 0 {
		t.Fatalf("unaryHTTPClient must be bounded, got %#v", client.unaryHTTPClient)
	}

	var receivedKey atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedKey.Store(r.Header.Get("x-goog-api-key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/redirected", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	c := NewClient("secret-key", WithEndpoint(redirector.URL))
	if _, err := c.Generate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	}); err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if got, _ := receivedKey.Load().(string); got != "" {
		t.Fatalf("x-goog-api-key leaked across cross-origin redirect: %q", got)
	}
}

func TestBuildRequestGroupsConsecutiveToolResultsIntoOneUserContent(t *testing.T) {
	req := model.Request{
		Messages: []model.Message{
			model.TextMessage(model.UserRole, "read two files"),
			{
				Role: model.ModelRole,
				Parts: []model.Part{
					{ToolCall: &tool.Call{ID: "c1", Name: "read", Args: map[string]any{"path": "a.txt"}}},
					{ToolCall: &tool.Call{ID: "c2", Name: "read", Args: map[string]any{"path": "b.txt"}}},
				},
			},
			{
				Role: model.UserRole,
				Parts: []model.Part{
					{ToolResult: &tool.Result{CallID: "c1", Name: "read", Parts: []tool.ContentPart{tool.TextPart("alpha")}}},
				},
			},
			{
				Role: model.UserRole,
				Parts: []model.Part{
					{ToolResult: &tool.Result{CallID: "c2", Name: "read", Parts: []tool.ContentPart{tool.TextPart("beta")}}},
				},
			},
		},
	}

	body := buildRequest(req)
	if len(body.Contents) != 3 {
		t.Fatalf("len(Contents) = %d, want 3 (consecutive tool results must be grouped): %#v", len(body.Contents), body.Contents)
	}
	toolTurn := body.Contents[2]
	if toolTurn.Role != string(model.UserRole) {
		t.Fatalf("toolTurn.Role = %q, want user", toolTurn.Role)
	}
	if len(toolTurn.Parts) != 2 {
		t.Fatalf("len(toolTurn.Parts) = %d, want 2: %#v", len(toolTurn.Parts), toolTurn.Parts)
	}
	if toolTurn.Parts[0].FunctionResponse == nil || toolTurn.Parts[0].FunctionResponse.ID != "c1" {
		t.Fatalf("Parts[0] = %#v", toolTurn.Parts[0])
	}
	if toolTurn.Parts[1].FunctionResponse == nil || toolTurn.Parts[1].FunctionResponse.ID != "c2" {
		t.Fatalf("Parts[1] = %#v", toolTurn.Parts[1])
	}
}

func TestClientGenerateDecodesUsageMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],
			"usageMetadata":{
				"promptTokenCount":100,
				"candidatesTokenCount":40,
				"thoughtsTokenCount":12,
				"cachedContentTokenCount":25
			}
		}`))
	}))
	defer server.Close()

	client := NewClient("key", WithEndpoint(server.URL), WithHTTPClient(server.Client()))
	resp, err := client.Generate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 40 || resp.Usage.ReasoningTokens != 12 || resp.Usage.CachedInputTokens != 25 {
		t.Fatalf("Usage = %#v", resp.Usage)
	}
}

func TestDecodeSSENilEmitMultiLineAndValidation(t *testing.T) {
	// Multi-line SSE data event + nil emit must succeed without panic.
	multiLine := strings.Join([]string{
		`data: {"candidates":[`,
		`data: {"content":{"parts":[{"text":"thinking","thought":true},{"text":"hello"}]},`,
		`data: "finishReason":"STOP"}]}`,
		"",
	}, "\n")
	resp, err := decodeSSE(strings.NewReader(multiLine), nil)
	if err != nil {
		t.Fatalf("decodeSSE(multiLine, nil) error = %v", err)
	}
	if resp.Text != "hello" {
		t.Fatalf("resp.Text = %q, want hello", resp.Text)
	}

	// Truncated stream without finishReason must fail.
	truncated := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}\n\n"
	if _, err := decodeSSE(strings.NewReader(truncated), nil); err == nil {
		t.Fatal("expected error for truncated stream missing finishReason")
	}

	// Malformed JSON must fail.
	badJSON := "data: {\"candidates\":[broken}\n\n"
	if _, err := decodeSSE(strings.NewReader(badJSON), nil); err == nil {
		t.Fatal("expected error for malformed JSON")
	}

	// MALFORMED_FUNCTION_CALL finishReason must fail.
	malformedFn := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"x\"}]},\"finishReason\":\"MALFORMED_FUNCTION_CALL\"}]}\n\n"
	if _, err := decodeSSE(strings.NewReader(malformedFn), nil); err == nil {
		t.Fatal("expected error for MALFORMED_FUNCTION_CALL")
	}
}

func TestClientStreamGenerateRetriesTransientErrorsWithoutDoubleConsumingBody(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll(r.Body) error = %v", err)
		}
		if len(body) == 0 {
			t.Fatal("request body was empty on retry")
		}
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
	}))
	defer server.Close()

	client := NewClient(
		"test-key",
		WithEndpoint(server.URL),
		WithHTTPClient(server.Client()),
		WithRetryPolicy(3, time.Millisecond),
	)
	resp, err := client.StreamGenerate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	}, nil)
	if err != nil {
		t.Fatalf("StreamGenerate() error = %v", err)
	}
	if resp.Text != "ok" || attempts.Load() != 2 {
		t.Fatalf("resp.Text=%q attempts=%d", resp.Text, attempts.Load())
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type chunkThenErrReader struct {
	chunks [][]byte
	err    error
}

func (r *chunkThenErrReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, r.err
	}
	n := copy(p, r.chunks[0])
	r.chunks[0] = r.chunks[0][n:]
	if len(r.chunks[0]) == 0 {
		r.chunks = r.chunks[1:]
	}
	return n, nil
}

func (r *chunkThenErrReader) Close() error { return nil }

func TestClientStreamGenerateDoesNotRetryAfterEmitting(t *testing.T) {
	var attempts atomic.Int32
	httpClient := &http.Client{
		Transport: roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: &chunkThenErrReader{
					chunks: [][]byte{
						[]byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"half\"}]}}]}\n\n"),
					},
					// Retryable transport error after first event is emitted.
					err: io.ErrUnexpectedEOF,
				},
			}, nil
		}),
	}

	client := NewClient(
		"test-key",
		WithEndpoint("https://gemini.example.test"),
		WithHTTPClient(httpClient),
		WithRetryPolicy(3, time.Millisecond),
	)
	var emitted []string
	_, err := client.StreamGenerate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	}, func(ev model.StreamEvent) error {
		emitted = append(emitted, ev.TextDelta)
		return nil
	})
	if err == nil {
		t.Fatal("expected error for mid-stream unexpected EOF")
	}
	if !shouldRetry(err) {
		t.Fatalf("expected error %v to be retryable so the emitted guard is exercised", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (must not retry after emitting events)", attempts.Load())
	}
	if len(emitted) != 1 || emitted[0] != "half" {
		t.Fatalf("emitted = %#v", emitted)
	}
}

func TestClientHonorsRetryAfterAndContextCancel(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "60")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewClient(
		"test-key",
		WithEndpoint(server.URL),
		WithHTTPClient(server.Client()),
		WithRetryPolicy(3, time.Millisecond),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := client.Generate(ctx, model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Generate() error = %v, want context.DeadlineExceeded", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (Retry-After should prevent immediate retry)", attempts.Load())
	}
	if time.Since(start) > time.Second {
		t.Fatalf("took too long to cancel: %v", time.Since(start))
	}
}

func TestShouldRetryRejectsPermanentURLErrors(t *testing.T) {
	permURL := &url.Error{Op: "Post", URL: "ftp://example.com", Err: errors.New(`unsupported protocol scheme "ftp"`)}
	if shouldRetry(permURL) {
		t.Fatal("must not retry permanent *url.Error (unsupported scheme)")
	}
	redirectErr := &url.Error{Op: "Post", URL: "https://example.com", Err: httpx.ErrTooManyRedirects}
	if shouldRetry(redirectErr) {
		t.Fatal("must not retry ErrTooManyRedirects")
	}
	canceledURL := &url.Error{Op: "Post", URL: "https://example.com", Err: context.Canceled}
	if shouldRetry(canceledURL) {
		t.Fatal("must not retry canceled *url.Error")
	}
	timeoutURL := &url.Error{Op: "Post", URL: "https://example.com", Err: timeoutNetError{}}
	if !shouldRetry(timeoutURL) {
		t.Fatal("expected retry for timeout *url.Error")
	}
	if !shouldRetry(io.ErrUnexpectedEOF) {
		t.Fatal("expected retry for io.ErrUnexpectedEOF")
	}
}

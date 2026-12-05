package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientEmbed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-embedding-001:batchEmbedContents" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("x-goog-api-key"); got != "test-key" {
			t.Fatalf("x-goog-api-key = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		requests, ok := body["requests"].([]any)
		if !ok || len(requests) != 2 {
			t.Fatalf("requests = %#v", body["requests"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[1,2,3]},{"values":[4,5,6]}]}`))
	}))
	defer server.Close()

	client, err := New("test-key", WithEndpoint(server.URL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	vectors, err := client.Embed(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatalf("Embed() error = %v", err)
	}
	if len(vectors) != 2 || len(vectors[0]) != 3 || client.Dim() != 3 {
		t.Fatalf("vectors = %#v dim = %d", vectors, client.Dim())
	}
}

func TestClientEmbedWithOutputDimensionality(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		requests := body["requests"].([]any)
		request := requests[0].(map[string]any)
		if request["outputDimensionality"] != float64(8) {
			t.Fatalf("outputDimensionality = %#v", request["outputDimensionality"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[1,2,3,4,5,6,7,8]}]}`))
	}))
	defer server.Close()

	client, err := New("test-key", WithEndpoint(server.URL), WithOutputDimensionality(8))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := client.Embed(context.Background(), []string{"a"}); err != nil {
		t.Fatalf("Embed() error = %v", err)
	}
	if client.Dim() != 8 {
		t.Fatalf("Dim() = %d", client.Dim())
	}
}

func TestClientEmbedStatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer server.Close()

	client, err := New("test-key", WithEndpoint(server.URL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := client.Embed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("Embed() error = nil")
	}
}

func TestClientEmbedConcurrentDimRace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[1,2,3,4]}]}`))
	}))
	defer server.Close()

	client, err := New("test-key", WithEndpoint(server.URL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = client.Dim()
			vecs, err := client.Embed(context.Background(), []string{"hello"})
			if err != nil {
				errs <- err
				return
			}
			if len(vecs) != 1 || len(vecs[0]) != 4 {
				errs <- fmt.Errorf("unexpected vectors: %#v", vecs)
				return
			}
			if dim := client.Dim(); dim != 4 {
				errs <- fmt.Errorf("Dim() = %d, want 4", dim)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if client.Dim() != 4 {
		t.Fatalf("final Dim() = %d, want 4", client.Dim())
	}
}

func TestClientEmbedSplitsBatchesAt100PreservingOrder(t *testing.T) {
	var batchSizes []int
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Requests []struct {
				Model   string `json:"model"`
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body.Requests) > 100 {
			http.Error(w, "batch size exceeds 100", http.StatusBadRequest)
			return
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(body.Requests))
		mu.Unlock()

		type emb struct {
			Values []float32 `json:"values"`
		}
		resp := struct {
			Embeddings []emb `json:"embeddings"`
		}{
			Embeddings: make([]emb, len(body.Requests)),
		}
		for i, req := range body.Requests {
			var idx float32
			_, _ = fmt.Sscanf(req.Content.Parts[0].Text, "text-%f", &idx)
			resp.Embeddings[i] = emb{Values: []float32{idx, idx + 1}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client, err := New("test-key", WithEndpoint(server.URL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	const total = 235
	texts := make([]string, total)
	for i := 0; i < total; i++ {
		texts[i] = fmt.Sprintf("text-%d", i)
	}

	vectors, err := client.Embed(context.Background(), texts)
	if err != nil {
		t.Fatalf("Embed() error = %v", err)
	}
	if len(vectors) != total {
		t.Fatalf("len(vectors) = %d, want %d", len(vectors), total)
	}
	for i, vec := range vectors {
		if len(vec) != 2 || vec[0] != float32(i) || vec[1] != float32(i+1) {
			t.Fatalf("vectors[%d] = %#v, want [%d %d]", i, vec, i, i+1)
		}
	}
	wantSizes := []int{100, 100, 35}
	if len(batchSizes) != len(wantSizes) {
		t.Fatalf("batchSizes = %v, want %v", batchSizes, wantSizes)
	}
	for i, want := range wantSizes {
		if batchSizes[i] != want {
			t.Fatalf("batchSizes[%d] = %d, want %d (all=%v)", i, batchSizes[i], want, batchSizes)
		}
	}
}

func TestClientNormalizesModelsPrefix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-embedding-001:batchEmbedContents" {
			t.Errorf("path = %q, want /v1beta/models/gemini-embedding-001:batchEmbedContents", r.URL.Path)
			http.Error(w, "bad path", http.StatusNotFound)
			return
		}
		var body struct {
			Requests []struct {
				Model string `json:"model"`
			} `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if len(body.Requests) != 1 || body.Requests[0].Model != "models/gemini-embedding-001" {
			t.Errorf("request model = %#v", body.Requests)
			http.Error(w, "bad model", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[0.5,0.5]}]}`))
	}))
	defer server.Close()

	client, err := New("test-key", WithEndpoint(server.URL), WithModel("models/gemini-embedding-001"))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if got := client.Name(); got != "gemini:gemini-embedding-001" {
		t.Fatalf("Name() = %q, want %q", got, "gemini:gemini-embedding-001")
	}
	vecs, err := client.Embed(context.Background(), []string{"hi"})
	if err != nil {
		t.Fatalf("Embed() error = %v", err)
	}
	if len(vecs) != 1 || len(vecs[0]) != 2 {
		t.Fatalf("vecs = %#v", vecs)
	}
}

func TestClientDefaultHTTPClientIsBoundedAndScrubsCrossOriginRedirect(t *testing.T) {
	var targetKey atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetKey.Store(r.Header.Get("x-goog-api-key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[1,2]}]}`))
	}))
	defer target.Close()

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	client, err := New("secret-key", WithEndpoint(redirect.URL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if client.httpClient == http.DefaultClient {
		t.Fatal("default httpClient must not be http.DefaultClient")
	}
	if client.httpClient.Timeout <= 0 {
		t.Fatalf("default httpClient.Timeout = %v, want > 0", client.httpClient.Timeout)
	}
	if client.httpClient.CheckRedirect == nil {
		t.Fatal("default httpClient.CheckRedirect must be set")
	}

	if _, err := client.Embed(context.Background(), []string{"hello"}); err != nil {
		t.Fatalf("Embed() error = %v", err)
	}
	if got, _ := targetKey.Load().(string); got != "" {
		t.Fatalf("cross-origin redirect leaked x-goog-api-key = %q", got)
	}
}

func TestClientRetries429And5xxWithRetryAfterAndNoRetryOn400(t *testing.T) {
	t.Run("retries 429 and 503 then succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n == 1 {
				w.Header().Set("Retry-After", "0")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			if n == 2 {
				w.Header().Set("Retry-After", "0")
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"embeddings":[{"values":[7,8]}]}`))
		}))
		defer server.Close()

		client, err := New("test-key", WithEndpoint(server.URL))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		vecs, err := client.Embed(context.Background(), []string{"hello"})
		if err != nil {
			t.Fatalf("Embed() error = %v", err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
		if len(vecs) != 1 || vecs[0][0] != 7 {
			t.Fatalf("vecs = %#v", vecs)
		}
	})

	t.Run("does not retry 400", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.Error(w, "bad request", http.StatusBadRequest)
		}))
		defer server.Close()

		client, err := New("test-key", WithEndpoint(server.URL))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := client.Embed(context.Background(), []string{"hello"}); err == nil {
			t.Fatal("Embed() error = nil, want error")
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("cancels during Retry-After wait", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		}))
		defer server.Close()

		client, err := New("test-key", WithEndpoint(server.URL))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err = client.Embed(ctx, []string{"hello"})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("Embed() error = nil, want context deadline error")
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("retry wait did not honor ctx.Done(): elapsed = %v", elapsed)
		}
	})
}

func TestClientValidatesResponseCountAndDimensions(t *testing.T) {
	cases := []struct {
		name      string
		texts     []string
		outputDim int
		response  string
	}{
		{
			name:     "fewer embeddings than texts",
			texts:    []string{"a", "b"},
			response: `{"embeddings":[{"values":[1,2]}]}`,
		},
		{
			name:     "empty embedding values",
			texts:    []string{"a"},
			response: `{"embeddings":[{"values":[]}]}`,
		},
		{
			name:     "inconsistent dimensions in batch",
			texts:    []string{"a", "b"},
			response: `{"embeddings":[{"values":[1,2]},{"values":[1,2,3]}]}`,
		},
		{
			name:      "mismatch outputDimensionality",
			texts:     []string{"a"},
			outputDim: 4,
			response:  `{"embeddings":[{"values":[1,2]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.response))
			}))
			defer server.Close()

			opts := []Option{WithEndpoint(server.URL)}
			if tc.outputDim > 0 {
				opts = append(opts, WithOutputDimensionality(tc.outputDim))
			}
			client, err := New("test-key", opts...)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			if _, err := client.Embed(context.Background(), tc.texts); err == nil {
				t.Fatalf("Embed() error = nil, want validation error")
			}
		})
	}
}

func TestClientBoundsErrorBodyReads(t *testing.T) {
	huge := strings.Repeat("x", 256*1024)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(huge))
	}))
	defer server.Close()

	client, err := New("test-key", WithEndpoint(server.URL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	_, err = client.Embed(context.Background(), []string{"a"})
	if err == nil {
		t.Fatal("Embed() error = nil")
	}
	if len(err.Error()) > 70*1024 {
		t.Fatalf("error length = %d, expected bounded error body read", len(err.Error()))
	}
}

func TestClientSameOriginRedirectPreservesKeyAndRedirectCapEnforced(t *testing.T) {
	t.Run("same origin preserves x-goog-api-key", func(t *testing.T) {
		var finalKey atomic.Value
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1beta/models/gemini-embedding-001:batchEmbedContents" {
				http.Redirect(w, r, server.URL+"/final", http.StatusTemporaryRedirect)
				return
			}
			finalKey.Store(r.Header.Get("x-goog-api-key"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"embeddings":[{"values":[1,2]}]}`))
		}))
		defer server.Close()

		client, err := New("same-origin-key", WithEndpoint(server.URL))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := client.Embed(context.Background(), []string{"a"}); err != nil {
			t.Fatalf("Embed() error = %v", err)
		}
		if got, _ := finalKey.Load().(string); got != "same-origin-key" {
			t.Fatalf("same-origin redirect key = %q, want %q", got, "same-origin-key")
		}
	})

	t.Run("rejects excessive redirects", func(t *testing.T) {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, server.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		defer server.Close()

		client, err := New("test-key", WithEndpoint(server.URL))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := client.Embed(context.Background(), []string{"a"}); err == nil {
			t.Fatal("Embed() error = nil, want too many redirects error")
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	if d, ok := parseRetryAfter("5", now); !ok || d != 5*time.Second {
		t.Fatalf("parseRetryAfter(5) = (%v, %v), want (5s, true)", d, ok)
	}
	if d, ok := parseRetryAfter("-1", now); !ok || d != 0 {
		t.Fatalf("parseRetryAfter(-1) = (%v, %v), want (0s, true)", d, ok)
	}
	if d, ok := parseRetryAfter("9999999999999", now); !ok || d <= 0 {
		t.Fatalf("parseRetryAfter(large) = (%v, %v), want positive clamped duration", d, ok)
	}
	if got := retryDelay(0, 100*time.Millisecond, 5*time.Second, "9999999999999"); got != 5*time.Second {
		t.Fatalf("retryDelay(large Retry-After) = %v, want 5s", got)
	}
	future := now.Add(7 * time.Second).Format(http.TimeFormat)
	if d, ok := parseRetryAfter(future, now); !ok || d != 7*time.Second {
		t.Fatalf("parseRetryAfter(http-date) = (%v, %v), want (7s, true)", d, ok)
	}
	if _, ok := parseRetryAfter("not-a-date", now); ok {
		t.Fatal("parseRetryAfter(invalid) = true, want false")
	}
}

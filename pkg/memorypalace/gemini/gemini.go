package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"fritz/pkg/memorypalace"
)

const (
	DefaultEndpoint = "https://generativelanguage.googleapis.com"
	DefaultModel    = "gemini-embedding-001"

	maxBatchSize          = 100
	defaultHTTPTimeout    = 30 * time.Second
	defaultDialTimeout    = 10 * time.Second
	defaultHeaderTimeout  = 30 * time.Second
	defaultMaxRedirects   = 10
	maxErrorBodyBytes     = 64 * 1024
	maxResponseBodyBytes  = 32 * 1024 * 1024
	defaultMaxRetries     = 3
	defaultRetryBaseDelay = 200 * time.Millisecond
	defaultRetryMaxDelay  = 10 * time.Second
)

var (
	errTooManyRedirects = errors.New("memorypalace: stopped after too many redirects")
	errBodyTooLarge     = errors.New("memorypalace: gemini response body exceeds size limit")
	sensitiveHeaders    = []string{
		"Authorization",
		"Proxy-Authorization",
		"X-Goog-Api-Key",
		"X-Api-Key",
		"Api-Key",
		"Cookie",
	}
)

type Client struct {
	apiKey               string
	endpoint             string
	model                string
	httpClient           *http.Client
	outputDimensionality int
	dim                  atomic.Int64
	maxRetries           int
	retryBaseDelay       time.Duration
	retryMaxDelay        time.Duration
}

type Option func(*Client)

func WithEndpoint(endpoint string) Option {
	return func(c *Client) {
		if strings.TrimSpace(endpoint) != "" {
			c.endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
		}
	}
}

func WithHTTPClient(client *http.Client) Option {
	return func(c *Client) {
		if client != nil {
			c.httpClient = client
		}
	}
}

func WithModel(model string) Option {
	return func(c *Client) {
		if normalized := normalizeModel(model); normalized != "" {
			c.model = normalized
		}
	}
}

func WithOutputDimensionality(dim int) Option {
	return func(c *Client) {
		if dim > 0 {
			c.outputDimensionality = dim
			c.dim.Store(int64(dim))
		}
	}
}

func New(apiKey string, opts ...Option) (*Client, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("%w: gemini api key required", memorypalace.ErrInvalidRequest)
	}
	client := &Client{
		apiKey:         apiKey,
		endpoint:       DefaultEndpoint,
		model:          DefaultModel,
		httpClient:     newDefaultHTTPClient(),
		maxRetries:     defaultMaxRetries,
		retryBaseDelay: defaultRetryBaseDelay,
		retryMaxDelay:  defaultRetryMaxDelay,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(client)
		}
	}
	return client, nil
}

func (c *Client) Name() string {
	return "gemini:" + c.model
}

func (c *Client) Dim() int {
	return int(c.dim.Load())
}

func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return [][]float32{}, nil
	}
	out := make([][]float32, 0, len(texts))
	expectedDim := c.outputDimensionality
	if expectedDim == 0 {
		expectedDim = int(c.dim.Load())
	}

	for start := 0; start < len(texts); start += maxBatchSize {
		end := min(start+maxBatchSize, len(texts))
		batch, err := c.embedBatch(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		if len(batch) != end-start {
			return nil, fmt.Errorf("memorypalace: gemini embed returned %d embeddings for %d texts", len(batch), end-start)
		}
		for i, vec := range batch {
			if len(vec) == 0 {
				return nil, fmt.Errorf("memorypalace: gemini embed returned empty vector at index %d", start+i)
			}
			if expectedDim == 0 {
				expectedDim = len(vec)
			} else if len(vec) != expectedDim {
				return nil, fmt.Errorf("memorypalace: gemini embed vector %d has dimension %d, expected %d", start+i, len(vec), expectedDim)
			}
		}
		out = append(out, batch...)
	}

	if expectedDim > 0 {
		if !c.dim.CompareAndSwap(0, int64(expectedDim)) {
			if current := int(c.dim.Load()); current > 0 && current != expectedDim {
				return nil, fmt.Errorf("memorypalace: gemini embed returned dimension %d, expected %d", expectedDim, current)
			}
		}
	}
	return out, nil
}

func (c *Client) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	type part struct {
		Text string `json:"text"`
	}
	type content struct {
		Parts []part `json:"parts"`
	}
	type embedRequest struct {
		Model                string  `json:"model"`
		Content              content `json:"content"`
		OutputDimensionality int     `json:"outputDimensionality,omitempty"`
	}
	modelName := "models/" + normalizeModel(c.model)
	requests := make([]embedRequest, 0, len(texts))
	for _, text := range texts {
		request := embedRequest{
			Model:   modelName,
			Content: content{Parts: []part{{Text: text}}},
		}
		if c.outputDimensionality > 0 {
			request.OutputDimensionality = c.outputDimensionality
		}
		requests = append(requests, request)
	}
	body, err := json.Marshal(map[string]any{
		"requests": requests,
	})
	if err != nil {
		return nil, err
	}

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		vectors, retryable, retryAfter, err := c.doEmbedRequest(ctx, body, len(texts))
		if err == nil {
			return vectors, nil
		}
		if !retryable || attempt >= c.maxRetries {
			return nil, err
		}
		delay := retryDelay(attempt, c.retryBaseDelay, c.retryMaxDelay, retryAfter)
		if sleepErr := sleepContext(ctx, delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (c *Client) doEmbedRequest(ctx context.Context, body []byte, expectedCount int) ([][]float32, bool, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.urlFor("batchEmbedContents"), bytes.NewReader(body))
	if err != nil {
		return nil, false, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, "", ctx.Err()
		}
		return nil, isRetryableTransportError(err), "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		snippet := readErrorSnippet(resp.Body, maxErrorBodyBytes)
		retryable := resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599)
		if snippet == "" {
			return nil, retryable, resp.Header.Get("Retry-After"), fmt.Errorf("memorypalace: gemini embed failed (%d)", resp.StatusCode)
		}
		return nil, retryable, resp.Header.Get("Retry-After"), fmt.Errorf("memorypalace: gemini embed failed (%d): %s", resp.StatusCode, snippet)
	}

	raw, err := readAllLimited(resp.Body, maxResponseBodyBytes)
	if err != nil {
		return nil, false, "", err
	}

	var payload struct {
		Embeddings []struct {
			Values []float32 `json:"values"`
		} `json:"embeddings"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false, "", err
	}
	if len(payload.Embeddings) != expectedCount {
		return nil, false, "", fmt.Errorf("memorypalace: gemini embed returned %d embeddings for %d texts", len(payload.Embeddings), expectedCount)
	}
	out := make([][]float32, 0, len(payload.Embeddings))
	for _, embedding := range payload.Embeddings {
		out = append(out, embedding.Values)
	}
	return out, false, "", nil
}

func (c *Client) urlFor(method string) string {
	return fmt.Sprintf("%s/v1beta/models/%s:%s", strings.TrimRight(c.endpoint, "/"), normalizeModel(c.model), method)
}

func normalizeModel(model string) string {
	model = strings.TrimSpace(model)
	model = strings.TrimLeft(model, "/")
	model = strings.TrimPrefix(model, "models/")
	return strings.TrimSpace(model)
}

func newDefaultHTTPClient() *http.Client {
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.DialContext = (&net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ResponseHeaderTimeout = defaultHeaderTimeout
	transport.ExpectContinueTimeout = 1 * time.Second
	transport.IdleConnTimeout = 90 * time.Second

	return &http.Client{
		Timeout:       defaultHTTPTimeout,
		Transport:     transport,
		CheckRedirect: checkRedirect,
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= defaultMaxRedirects {
		return errTooManyRedirects
	}
	if len(via) > 0 && !sameOrigin(via[0].URL.Scheme, via[0].URL.Host, req.URL.Scheme, req.URL.Host) {
		for _, h := range sensitiveHeaders {
			req.Header.Del(h)
		}
	}
	return nil
}

func sameOrigin(schemeA, hostA, schemeB, hostB string) bool {
	return strings.EqualFold(schemeA, schemeB) && strings.EqualFold(hostA, hostB)
}

func readAllLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errBodyTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errBodyTooLarge
	}
	return data, nil
}

func readErrorSnippet(r io.Reader, maxBytes int64) string {
	if r == nil {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = maxErrorBodyBytes
	}
	data, _ := io.ReadAll(io.LimitReader(r, maxBytes))
	return strings.TrimSpace(string(data))
}

func isRetryableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		if secs < 0 {
			return 0, true
		}
		const maxSecs = int64(math.MaxInt64 / time.Second)
		if secs >= maxSecs {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(value); err == nil {
		d := t.Sub(now)
		if d < 0 {
			return 0, true
		}
		return d, true
	}
	return 0, false
}

func retryDelay(attempt int, base, maxDelay time.Duration, retryAfter string) time.Duration {
	if base <= 0 {
		base = defaultRetryBaseDelay
	}
	if maxDelay <= 0 {
		maxDelay = defaultRetryMaxDelay
	}
	if d, ok := parseRetryAfter(retryAfter, time.Now()); ok {
		if d > maxDelay {
			return maxDelay
		}
		return d
	}
	if attempt < 0 {
		attempt = 0
	}
	delay := base
	for i := 0; i < attempt && delay < maxDelay; i++ {
		if delay > maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	half := delay / 2
	if half <= 0 {
		return delay
	}
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

package httpx

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTimeout        = 30 * time.Second
	DefaultDialTimeout    = 10 * time.Second
	DefaultHeaderTimeout  = 30 * time.Second
	DefaultErrorBodyLimit = 64 * 1024 // 64 KiB
	DefaultMaxRedirects   = 10
)

var (
	// ErrBodyTooLarge is returned by ReadAllLimited when a response exceeds maxBytes.
	ErrBodyTooLarge = errors.New("http response body exceeds size limit")
	// ErrTooManyRedirects is returned when a request exceeds DefaultMaxRedirects.
	ErrTooManyRedirects = errors.New("stopped after too many redirects")
)

var sensitiveHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"X-Goog-Api-Key",
	"X-Api-Key",
	"Api-Key",
	"Cookie",
}

// NewTransport returns an http.Transport with bounded dial, TLS, header, and idle timeouts.
func NewTransport(headerTimeout time.Duration) *http.Transport {
	if headerTimeout <= 0 {
		headerTimeout = DefaultHeaderTimeout
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = (&net.Dialer{
		Timeout:   DefaultDialTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	base.TLSHandshakeTimeout = 10 * time.Second
	base.ResponseHeaderTimeout = headerTimeout
	base.ExpectContinueTimeout = 1 * time.Second
	base.IdleConnTimeout = 90 * time.Second
	return base
}

// CheckRedirect enforces a redirect cap and strips sensitive credential headers
// whenever a redirect crosses scheme/host/port boundaries.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= DefaultMaxRedirects {
		return ErrTooManyRedirects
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

// NewClient returns a bounded HTTP client suitable for standard request/response APIs.
func NewClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	headerTimeout := min(timeout, DefaultHeaderTimeout)
	return &http.Client{
		Timeout:       timeout,
		Transport:     NewTransport(headerTimeout),
		CheckRedirect: CheckRedirect,
	}
}

// NewStreamingClient returns an HTTP client for long-lived SSE/streaming responses.
// It omits Client.Timeout so active streams are not killed mid-body, while still
// bounding dial, TLS, and response-header latency and scrubbing cross-origin redirect credentials.
func NewStreamingClient(headerTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     NewTransport(headerTimeout),
		CheckRedirect: CheckRedirect,
	}
}

// ReadAllLimited reads up to maxBytes from r. If more than maxBytes are available,
// it returns ErrBodyTooLarge without reading the rest of the stream.
func ReadAllLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, ErrBodyTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrBodyTooLarge
	}
	return data, nil
}

// ReadErrorSnippet reads at most maxBytes (default DefaultErrorBodyLimit) from r
// and returns a trimmed string suitable for error messages.
func ReadErrorSnippet(r io.Reader, maxBytes int64) string {
	if r == nil {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = DefaultErrorBodyLimit
	}
	data, _ := io.ReadAll(io.LimitReader(r, maxBytes))
	return strings.TrimSpace(string(data))
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or HTTP-date).
func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(value); err == nil {
		if secs < 0 {
			return 0, true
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

// RetryDelay computes a bounded exponential backoff with full jitter, honoring
// Retry-After when present (clamped to maxDelay if maxDelay > 0).
func RetryDelay(attempt int, base, maxDelay time.Duration, retryAfter string) time.Duration {
	if base <= 0 {
		base = 250 * time.Millisecond
	}
	if maxDelay <= 0 {
		maxDelay = 10 * time.Second
	}
	if d, ok := ParseRetryAfter(retryAfter, time.Now()); ok {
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
	// Apply 50%..100% jitter so retries never collapse to 0 or thunder-herd.
	half := delay / 2
	if half <= 0 {
		return delay
	}
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// SleepContext waits for d or returns ctx.Err() if ctx is canceled first.
func SleepContext(ctx context.Context, d time.Duration) error {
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

package openaicodex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fritz/internal/config"
)

func TestCreateAuthorizationFlow(t *testing.T) {
	flow, err := CreateAuthorizationFlow(OAuthConfig{
		AuthorizeURL: "https://auth.openai.test/oauth/authorize",
		ClientID:     "client-123",
		RedirectURL:  "http://localhost:1455/auth/callback",
		Originator:   "fritz-test",
	})
	if err != nil {
		t.Fatalf("CreateAuthorizationFlow() error = %v", err)
	}
	if flow.State == "" || flow.Verifier == "" {
		t.Fatalf("flow = %#v", flow)
	}
	if !strings.Contains(flow.URL, "client_id=client-123") || !strings.Contains(flow.URL, "originator=fritz-test") {
		t.Fatalf("URL = %q", flow.URL)
	}
}

func TestParseAuthorizationInput(t *testing.T) {
	input := ParseAuthorizationInput("http://localhost:1455/auth/callback?code=abc&state=xyz")
	if input.Code != "abc" || input.State != "xyz" {
		t.Fatalf("input = %#v", input)
	}
	input = ParseAuthorizationInput("abc#xyz")
	if input.Code != "abc" || input.State != "xyz" {
		t.Fatalf("hash input = %#v", input)
	}
	input = ParseAuthorizationInput("just-code")
	if input.Code != "just-code" {
		t.Fatalf("raw input = %#v", input)
	}
}

func TestValidateAuthorizationInput(t *testing.T) {
	if _, err := ValidateAuthorizationInput(AuthorizationInput{Code: "abc", State: "xyz"}, "xyz"); err != nil {
		t.Fatalf("ValidateAuthorizationInput() error = %v", err)
	}
	if _, err := ValidateAuthorizationInput(AuthorizationInput{Code: "abc", State: "bad"}, "xyz"); err == nil {
		t.Fatal("expected state mismatch")
	}
	if _, err := ValidateAuthorizationInput(AuthorizationInput{Code: "abc"}, "xyz"); err == nil {
		t.Fatal("expected missing state")
	}
}

func TestExtractAccountID(t *testing.T) {
	token := fakeJWT(map[string]any{
		jwtClaimPath: map[string]any{
			"chatgpt_account_id": "acct_123",
		},
	})
	accountID, err := ExtractAccountID(token)
	if err != nil {
		t.Fatalf("ExtractAccountID() error = %v", err)
	}
	if accountID != "acct_123" {
		t.Fatalf("accountID = %q", accountID)
	}
}

func TestExchangeAuthorizationCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm() error = %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" {
			t.Fatalf("grant_type = %q", r.Form.Get("grant_type"))
		}
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"refresh","expires_in":60}`, fakeJWT(map[string]any{
			jwtClaimPath: map[string]any{"chatgpt_account_id": "acct_123"},
		}))
	}))
	defer server.Close()

	creds, err := ExchangeAuthorizationCode(context.Background(), OAuthConfig{
		TokenURL:    server.URL,
		ClientID:    "client-123",
		RedirectURL: "http://localhost:1455/auth/callback",
		HTTPClient:  server.Client(),
		Now: func() time.Time {
			return time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC)
		},
	}, "code-123", "verifier-123")
	if err != nil {
		t.Fatalf("ExchangeAuthorizationCode() error = %v", err)
	}
	if creds.AccountID != "acct_123" || creds.RefreshToken != "refresh" {
		t.Fatalf("creds = %#v", creds)
	}
	if !creds.ExpiresAt.Equal(time.Date(2026, 4, 6, 12, 1, 0, 0, time.UTC)) {
		t.Fatalf("ExpiresAt = %s", creds.ExpiresAt)
	}
}

func TestRefreshAccessTokenFallsBackAccountID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"access_token":"a.b.c","refresh_token":"refresh-2","expires_in":120}`)
	}))
	defer server.Close()

	creds, err := RefreshAccessToken(context.Background(), OAuthConfig{
		TokenURL:   server.URL,
		ClientID:   "client-123",
		HTTPClient: server.Client(),
	}, "refresh-1", "acct_fallback")
	if err != nil {
		t.Fatalf("RefreshAccessToken() error = %v", err)
	}
	if creds.AccountID != "acct_fallback" {
		t.Fatalf("AccountID = %q", creds.AccountID)
	}
}

func TestOAuthConfigFromRuntimeUsesBoundedHTTPClient(t *testing.T) {
	cfg := OAuthConfigFromRuntime(config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
	}))
	if cfg.HTTPClient == nil {
		t.Fatal("HTTPClient is nil")
	}
	if cfg.HTTPClient == http.DefaultClient {
		t.Fatal("HTTPClient must not be timeout-less http.DefaultClient")
	}
	if cfg.HTTPClient.Timeout <= 0 {
		t.Fatalf("HTTPClient.Timeout = %v, want > 0", cfg.HTTPClient.Timeout)
	}
}

func TestRefreshAccessTokenPreservesExistingRefreshTokenWhenOmitted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm() error = %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" {
			t.Fatalf("grant_type = %q", r.Form.Get("grant_type"))
		}
		// RFC 6749 §6: authorization server may omit refresh_token in refresh response.
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, fakeJWT(map[string]any{
			jwtClaimPath: map[string]any{"chatgpt_account_id": "acct_123"},
		}))
	}))
	defer server.Close()

	creds, err := RefreshAccessToken(context.Background(), OAuthConfig{
		TokenURL:   server.URL,
		ClientID:   "client-123",
		HTTPClient: server.Client(),
	}, "existing-refresh-token", "acct_fallback")
	if err != nil {
		t.Fatalf("RefreshAccessToken() error = %v", err)
	}
	if creds.RefreshToken != "existing-refresh-token" {
		t.Fatalf("RefreshToken = %q, want existing-refresh-token", creds.RefreshToken)
	}
	if creds.AccountID != "acct_123" {
		t.Fatalf("AccountID = %q, want acct_123", creds.AccountID)
	}
}

func TestExchangeTokenErrorIncludesHTTPStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid_grant", http.StatusBadRequest)
	}))
	defer server.Close()

	_, err := RefreshAccessToken(context.Background(), OAuthConfig{
		TokenURL:   server.URL,
		ClientID:   "client-123",
		HTTPClient: server.Client(),
	}, "refresh-1", "acct_123")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "400 Bad Request") || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("error = %v, want status and body snippet", err)
	}
}

func TestCallbackServerIgnoresStrayRequestsAndAcceptsValidCallback(t *testing.T) {
	cb, err := StartCallbackServer(OAuthConfig{
		RedirectURL: "http://127.0.0.1:0/auth/callback",
	}, "expected-state")
	if err != nil {
		t.Fatalf("StartCallbackServer() error = %v", err)
	}
	defer cb.Close(context.Background())

	baseURL := "http://" + cb.addrs()[0]
	client := &http.Client{Timeout: 5 * time.Second}

	waitDone := make(chan struct {
		code string
		err  error
	}, 1)
	go func() {
		code, err := cb.Wait(context.Background())
		waitDone <- struct {
			code string
			err  error
		}{code: code, err: err}
	}()

	// 1. Stray /favicon.ico -> 404, must not abort Wait.
	resp, err := client.Get(baseURL + "/favicon.ico")
	if err != nil {
		t.Fatalf("GET /favicon.ico error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/favicon.ico status = %d, want 404", resp.StatusCode)
	}

	// 2. Wrong method POST -> 405, must not abort Wait.
	resp, err = client.Post(baseURL+"/auth/callback?code=c&state=expected-state", "text/plain", nil)
	if err != nil {
		t.Fatalf("POST /auth/callback error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", resp.StatusCode)
	}

	// 3. Stray GET /auth/callback with no query params -> 400, must not abort Wait.
	resp, err = client.Get(baseURL + "/auth/callback")
	if err != nil {
		t.Fatalf("GET /auth/callback (empty) error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty callback status = %d, want 400", resp.StatusCode)
	}

	// 4. Stray GET with wrong state -> 400, must not abort Wait.
	resp, err = client.Get(baseURL + "/auth/callback?code=stale&state=wrong-state")
	if err != nil {
		t.Fatalf("GET /auth/callback (wrong state) error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong state status = %d, want 400", resp.StatusCode)
	}

	// 5. Forged OAuth error with wrong state -> 400, must not abort Wait.
	resp, err = client.Get(baseURL + "/auth/callback?error=access_denied&state=wrong-state")
	if err != nil {
		t.Fatalf("GET /auth/callback (forged error) error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged error status = %d, want 400", resp.StatusCode)
	}

	// 6. Real valid callback -> 200 and Wait returns the code.
	resp, err = client.Get(baseURL + "/auth/callback?code=real-code&state=expected-state")
	if err != nil {
		t.Fatalf("GET valid callback error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid callback status = %d, want 200", resp.StatusCode)
	}

	select {
	case got := <-waitDone:
		if got.err != nil {
			t.Fatalf("Wait() error = %v", got.err)
		}
		if got.code != "real-code" {
			t.Fatalf("Wait() code = %q, want real-code", got.code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for callback code")
	}
}

func TestCallbackServerReportsOAuthDenialWithMatchingState(t *testing.T) {
	cb, err := StartCallbackServer(OAuthConfig{
		RedirectURL: "http://127.0.0.1:0/auth/callback",
	}, "expected-state")
	if err != nil {
		t.Fatalf("StartCallbackServer() error = %v", err)
	}
	defer cb.Close(context.Background())

	baseURL := "http://" + cb.addrs()[0]
	client := &http.Client{Timeout: 5 * time.Second}

	resp, err := client.Get(baseURL + "/auth/callback?error=access_denied&error_description=user+declined&state=expected-state")
	if err != nil {
		t.Fatalf("GET denial error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}

	_, waitErr := cb.Wait(context.Background())
	if waitErr == nil {
		t.Fatal("expected OAuth denial error")
	}
	if !strings.Contains(waitErr.Error(), "access_denied") || !strings.Contains(waitErr.Error(), "user declined") {
		t.Fatalf("Wait() error = %v, want access_denied and description", waitErr)
	}
}

func TestCallbackServerBindsLocalhostAndShutsDownOnCancel(t *testing.T) {
	cb, err := StartCallbackServer(OAuthConfig{
		RedirectURL: "http://localhost:0/auth/callback",
	}, "state-1")
	if err != nil {
		t.Fatalf("StartCallbackServer(localhost) error = %v", err)
	}
	addrs := cb.addrs()
	if len(addrs) == 0 {
		t.Fatal("expected at least one listener address")
	}

	// Verify every bound address responds to HTTP.
	client := &http.Client{Timeout: 2 * time.Second}
	for _, addr := range addrs {
		resp, err := client.Get("http://" + addr + "/favicon.ico")
		if err != nil {
			t.Fatalf("GET %s error = %v", addr, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", addr, resp.StatusCode)
		}
	}

	// Canceling Wait context must cleanly shut down listeners.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = cb.Wait(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait(canceled) error = %v, want context.Canceled", err)
	}

	for _, addr := range addrs {
		conn, dialErr := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if dialErr == nil {
			conn.Close()
			t.Fatalf("listener %s still accepting connections after cancel", addr)
		}
	}
}

func TestParseAndValidateAuthorizationInputOAuthError(t *testing.T) {
	input := ParseAuthorizationInput("http://localhost:1455/auth/callback?error=access_denied&error_description=cancelled&state=xyz")
	if input.Error != "access_denied" || input.ErrorDescription != "cancelled" || input.State != "xyz" {
		t.Fatalf("input = %#v", input)
	}
	_, err := ValidateAuthorizationInput(input, "xyz")
	if err == nil || !strings.Contains(err.Error(), "access_denied") || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("ValidateAuthorizationInput() error = %v", err)
	}
}

func fakeJWT(payload map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	data, _ := json.Marshal(payload)
	body := base64.RawURLEncoding.EncodeToString(data)
	return header + "." + body + ".sig"
}

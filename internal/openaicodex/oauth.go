package openaicodex

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fritz/internal/authstore"
	"fritz/internal/config"
	"fritz/internal/httpx"
)

const (
	scope             = "openid profile email offline_access"
	jwtClaimPath      = "https://api.openai.com/auth"
	maxOAuthBodyBytes = 1 << 20 // 1 MiB
)

type OAuthConfig struct {
	AuthorizeURL string
	TokenURL     string
	ClientID     string
	RedirectURL  string
	Originator   string
	HTTPClient   *http.Client
	Now          func() time.Time
}

type AuthorizationFlow struct {
	State    string
	Verifier string
	URL      string
}

type AuthorizationInput struct {
	Code             string
	State            string
	Error            string
	ErrorDescription string
}

type CallbackServer struct {
	server    *http.Server
	listeners []net.Listener
	path      string
	codeCh    chan result
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

type result struct {
	code string
	err  error
}

func OAuthConfigFromRuntime(cfg config.Runtime) OAuthConfig {
	base := strings.TrimRight(cfg.OpenAICodexAuthBaseURL, "/")
	return OAuthConfig{
		AuthorizeURL: base + "/oauth/authorize",
		TokenURL:     base + "/oauth/token",
		ClientID:     cfg.OpenAICodexClientID,
		RedirectURL:  cfg.OpenAICodexRedirectURL,
		Originator:   cfg.OpenAICodexOriginator,
		HTTPClient:   httpx.NewClient(httpx.DefaultTimeout),
		Now:          func() time.Time { return time.Now().UTC() },
	}
}

func CreateAuthorizationFlow(cfg OAuthConfig) (AuthorizationFlow, error) {
	verifier, err := randomBase64URL(32)
	if err != nil {
		return AuthorizationFlow{}, err
	}
	state, err := randomHex(16)
	if err != nil {
		return AuthorizationFlow{}, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	u, err := url.Parse(cfg.AuthorizeURL)
	if err != nil {
		return AuthorizationFlow{}, err
	}
	query := u.Query()
	query.Set("response_type", "code")
	query.Set("client_id", cfg.ClientID)
	query.Set("redirect_uri", cfg.RedirectURL)
	query.Set("scope", scope)
	query.Set("code_challenge", challenge)
	query.Set("code_challenge_method", "S256")
	query.Set("state", state)
	query.Set("id_token_add_organizations", "true")
	query.Set("codex_cli_simplified_flow", "true")
	query.Set("originator", firstNonEmpty(cfg.Originator, "fritz"))
	u.RawQuery = query.Encode()
	return AuthorizationFlow{State: state, Verifier: verifier, URL: u.String()}, nil
}

func ParseAuthorizationInput(input string) AuthorizationInput {
	value := strings.TrimSpace(input)
	if value == "" {
		return AuthorizationInput{}
	}
	if u, err := url.Parse(value); err == nil && u.Scheme != "" {
		q := u.Query()
		return AuthorizationInput{
			Code:             strings.TrimSpace(q.Get("code")),
			State:            strings.TrimSpace(q.Get("state")),
			Error:            strings.TrimSpace(q.Get("error")),
			ErrorDescription: strings.TrimSpace(q.Get("error_description")),
		}
	}
	if strings.Contains(value, "#") {
		parts := strings.SplitN(value, "#", 2)
		return AuthorizationInput{
			Code:  strings.TrimSpace(parts[0]),
			State: strings.TrimSpace(parts[1]),
		}
	}
	if strings.Contains(value, "code=") || strings.Contains(value, "error=") {
		query, err := url.ParseQuery(value)
		if err == nil {
			return AuthorizationInput{
				Code:             strings.TrimSpace(query.Get("code")),
				State:            strings.TrimSpace(query.Get("state")),
				Error:            strings.TrimSpace(query.Get("error")),
				ErrorDescription: strings.TrimSpace(query.Get("error_description")),
			}
		}
	}
	return AuthorizationInput{Code: value}
}

func formatOAuthCallbackError(oauthErr, description string) error {
	oauthErr = strings.TrimSpace(oauthErr)
	description = strings.TrimSpace(description)
	if description != "" {
		return fmt.Errorf("oauth authorization failed (%s): %s", oauthErr, description)
	}
	return fmt.Errorf("oauth authorization failed: %s", oauthErr)
}

func ValidateAuthorizationInput(input AuthorizationInput, expectedState string) (string, error) {
	if strings.TrimSpace(input.Error) != "" {
		if expectedState != "" && input.State != "" && input.State != expectedState {
			return "", errors.New("oauth state mismatch")
		}
		return "", formatOAuthCallbackError(input.Error, input.ErrorDescription)
	}
	if strings.TrimSpace(input.Code) == "" {
		return "", errors.New("missing authorization code")
	}
	if expectedState != "" && input.State != "" && input.State != expectedState {
		return "", errors.New("oauth state mismatch")
	}
	if expectedState != "" && input.State == "" {
		return "", errors.New("missing oauth state")
	}
	return input.Code, nil
}

func listenCallback(hostPort string, scheme string) ([]net.Listener, error) {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		defaultPort := "80"
		if strings.EqualFold(scheme, "https") {
			defaultPort = "443"
		}
		if !strings.Contains(hostPort, ":") {
			host = hostPort
			port = defaultPort
		} else {
			ln, lerr := net.Listen("tcp", hostPort)
			if lerr != nil {
				return nil, lerr
			}
			return []net.Listener{ln}, nil
		}
	}
	if !strings.EqualFold(host, "localhost") {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
		if err != nil {
			return nil, err
		}
		return []net.Listener{ln}, nil
	}

	var listeners []net.Listener
	ln4, err4 := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
	if err4 == nil {
		listeners = append(listeners, ln4)
		if port == "0" || port == "" {
			if addr, ok := ln4.Addr().(*net.TCPAddr); ok {
				port = strconv.Itoa(addr.Port)
			}
		}
	}
	ln6, err6 := net.Listen("tcp6", net.JoinHostPort("::1", port))
	if err6 == nil {
		listeners = append(listeners, ln6)
	}
	if len(listeners) == 0 {
		return nil, fmt.Errorf("listen localhost:%s failed (ipv4: %v; ipv6: %v)", port, err4, err6)
	}
	return listeners, nil
}

func StartCallbackServer(cfg OAuthConfig, expectedState string) (*CallbackServer, error) {
	redirectURL, err := url.Parse(cfg.RedirectURL)
	if err != nil {
		return nil, err
	}
	if redirectURL.Host == "" {
		return nil, errors.New("redirect url must include host")
	}
	listeners, err := listenCallback(redirectURL.Host, redirectURL.Scheme)
	if err != nil {
		return nil, err
	}
	expectedPath := redirectURL.Path
	if expectedPath == "" {
		expectedPath = "/"
	}
	codeCh := make(chan result, 1)
	server := &CallbackServer{
		listeners: listeners,
		path:      expectedPath,
		codeCh:    codeCh,
	}
	server.server = &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != expectedPath {
				http.NotFound(w, r)
				return
			}
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			q := r.URL.Query()
			state := strings.TrimSpace(q.Get("state"))
			if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
				// Only abort login on OAuth error callbacks matching the expected state;
				// ignore stray or forged error probes without matching state.
				if expectedState != "" && state != expectedState {
					http.Error(w, "invalid oauth state", http.StatusBadRequest)
					return
				}
				cbErr := formatOAuthCallbackError(oauthErr, q.Get("error_description"))
				http.Error(w, cbErr.Error(), http.StatusBadRequest)
				select {
				case codeCh <- result{err: cbErr}:
				default:
				}
				return
			}
			code, err := ValidateAuthorizationInput(AuthorizationInput{
				Code:  strings.TrimSpace(q.Get("code")),
				State: state,
			}, expectedState)
			if err != nil {
				// Ignore stray/invalid requests (e.g. prefetches, stale tabs, missing state)
				// without aborting the login wait channel.
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "OpenAI Codex auth complete. You can close this window.")
			select {
			case codeCh <- result{code: code}:
			default:
			}
		}),
	}
	var activeListeners atomic.Int32
	activeListeners.Store(int32(len(listeners)))
	for _, ln := range listeners {
		server.wg.Add(1)
		go func(listener net.Listener) {
			defer server.wg.Done()
			err := server.server.Serve(listener)
			remaining := activeListeners.Add(-1)
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) && remaining == 0 {
				select {
				case codeCh <- result{err: err}:
				default:
				}
			}
		}(ln)
	}
	return server, nil
}

func (s *CallbackServer) addrs() []string {
	if s == nil {
		return nil
	}
	out := make([]string, 0, len(s.listeners))
	for _, ln := range s.listeners {
		out = append(out, ln.Addr().String())
	}
	return out
}

func (s *CallbackServer) Wait(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Close(shutdownCtx)
		return "", ctx.Err()
	case res := <-s.codeCh:
		return res.code, res.err
	}
}

func (s *CallbackServer) Close(ctx context.Context) error {
	if s == nil || s.server == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		err := s.server.Shutdown(ctx)
		if err != nil {
			_ = s.server.Close()
		}
		for _, ln := range s.listeners {
			_ = ln.Close()
		}
		s.wg.Wait()
		s.closeErr = err
	})
	return s.closeErr
}

func ExchangeAuthorizationCode(ctx context.Context, cfg OAuthConfig, code string, verifier string) (authstore.OAuthCredential, error) {
	token, err := exchangeToken(ctx, cfg, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {cfg.ClientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {cfg.RedirectURL},
	})
	if err != nil {
		return authstore.OAuthCredential{}, err
	}
	if strings.TrimSpace(token.RefreshToken) == "" {
		return authstore.OAuthCredential{}, errors.New("oauth token response missing refresh token")
	}
	accountID, err := ExtractAccountID(token.AccessToken)
	if err != nil {
		return authstore.OAuthCredential{}, err
	}
	return authstore.OAuthCredential{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		AccountID:    accountID,
		ExpiresAt:    cfg.now().Add(time.Duration(token.ExpiresIn) * time.Second),
	}, nil
}

func RefreshAccessToken(ctx context.Context, cfg OAuthConfig, refreshToken string, fallbackAccountID string) (authstore.OAuthCredential, error) {
	token, err := exchangeToken(ctx, cfg, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {cfg.ClientID},
	})
	if err != nil {
		return authstore.OAuthCredential{}, err
	}
	nextRefreshToken := strings.TrimSpace(token.RefreshToken)
	if nextRefreshToken == "" {
		nextRefreshToken = strings.TrimSpace(refreshToken)
	}
	if nextRefreshToken == "" {
		return authstore.OAuthCredential{}, errors.New("oauth token response missing refresh token")
	}
	accountID, err := ExtractAccountID(token.AccessToken)
	if err != nil {
		accountID = fallbackAccountID
	}
	if accountID == "" {
		return authstore.OAuthCredential{}, errors.New("missing chatgpt account id")
	}
	return authstore.OAuthCredential{
		AccessToken:  token.AccessToken,
		RefreshToken: nextRefreshToken,
		AccountID:    accountID,
		ExpiresAt:    cfg.now().Add(time.Duration(token.ExpiresIn) * time.Second),
	}, nil
}

func ExtractAccountID(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("failed to extract account id from token")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("failed to extract account id from token")
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return "", errors.New("failed to extract account id from token")
	}
	claim, _ := payload[jwtClaimPath].(map[string]any)
	accountID, _ := claim["chatgpt_account_id"].(string)
	if strings.TrimSpace(accountID) == "" {
		return "", errors.New("failed to extract account id from token")
	}
	return accountID, nil
}

func exchangeToken(ctx context.Context, cfg OAuthConfig, values url.Values) (tokenResponse, error) {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = httpx.NewClient(httpx.DefaultTimeout)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.TokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return tokenResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		snippet := httpx.ReadErrorSnippet(resp.Body, 4096)
		if snippet != "" {
			return tokenResponse{}, fmt.Errorf("oauth token exchange failed: %s: %s", resp.Status, snippet)
		}
		return tokenResponse{}, fmt.Errorf("oauth token exchange failed: %s", resp.Status)
	}
	body, err := httpx.ReadAllLimited(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("read oauth token response: %w", err)
	}
	var token tokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return tokenResponse{}, err
	}
	if strings.TrimSpace(token.AccessToken) == "" || token.ExpiresIn <= 0 {
		return tokenResponse{}, errors.New("oauth token response missing fields")
	}
	return token, nil
}

func (cfg OAuthConfig) now() time.Time {
	if cfg.Now != nil {
		return cfg.Now().UTC()
	}
	return time.Now().UTC()
}

func randomBase64URL(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

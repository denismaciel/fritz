package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"fritz/internal/httpx"
	"fritz/internal/logx"
)

const (
	DefaultEndpoint            = "https://api.telegram.org"
	defaultTelegramHTTPTimeout = 75 * time.Second
	defaultMaxAPIResponseBytes = 10 * 1024 * 1024 // 10 MiB
	defaultMaxDownloadBytes    = 20 * 1024 * 1024 // 20 MiB (Telegram Bot API file download limit)
)

type HTTPClient struct {
	client              *http.Client
	endpoint            string
	token               string
	maxAPIResponseBytes int64
	maxDownloadBytes    int64
}

// APIError represents a structured HTTP or Telegram Bot API error response.
type APIError struct {
	Method      string
	StatusCode  int
	ErrorCode   int
	Description string
	RetryAfter  time.Duration
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	desc := strings.TrimSpace(e.Description)
	code := e.ErrorCode
	if code == 0 {
		code = e.StatusCode
	}
	switch {
	case code > 0 && desc != "":
		return fmt.Sprintf("telegram %s failed (%d): %s", e.Method, code, desc)
	case code > 0:
		return fmt.Sprintf("telegram %s failed (%d)", e.Method, code)
	case desc != "":
		return fmt.Sprintf("telegram %s failed: %s", e.Method, desc)
	default:
		return fmt.Sprintf("telegram %s failed", e.Method)
	}
}

func (e *APIError) effectiveCode() int {
	if e == nil {
		return 0
	}
	if e.ErrorCode != 0 {
		return e.ErrorCode
	}
	return e.StatusCode
}

type File struct {
	FileID   string `json:"file_id"`
	FilePath string `json:"file_path"`
}

type BotInfo struct {
	ID       int64  `json:"id"`
	Username string `json:"username,omitempty"`
}

type GetUpdatesRequest struct {
	Offset         int64    `json:"offset,omitempty"`
	TimeoutSeconds int      `json:"timeout,omitempty"`
	AllowedUpdates []string `json:"allowed_updates,omitempty"`
}

type SendMessageRequest struct {
	ChatID    int64  `json:"chat_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode,omitempty"`
}

type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type SetMyCommandsRequest struct {
	Commands []BotCommand `json:"commands"`
}

type DeleteWebhookRequest struct {
	DropPendingUpdates bool `json:"drop_pending_updates"`
}

type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message,omitempty"`
}

type Message struct {
	MessageID int64     `json:"message_id"`
	From      *User     `json:"from,omitempty"`
	Chat      Chat      `json:"chat"`
	Date      int64     `json:"date,omitempty"`
	Text      string    `json:"text,omitempty"`
	Caption   string    `json:"caption,omitempty"`
	Photo     []Photo   `json:"photo,omitempty"`
	Document  *Document `json:"document,omitempty"`
	Voice     *Voice    `json:"voice,omitempty"`
	Audio     *Audio    `json:"audio,omitempty"`
}

type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

type Chat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title,omitempty"`
}

type Photo struct {
	FileID string `json:"file_id"`
}

type Document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

type Voice struct {
	FileID   string `json:"file_id"`
	MimeType string `json:"mime_type,omitempty"`
	Duration int    `json:"duration,omitempty"`
}

type Audio struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Duration int    `json:"duration,omitempty"`
}

type apiResponseParameters struct {
	RetryAfter int `json:"retry_after,omitempty"`
}

type apiResponse[T any] struct {
	OK          bool                   `json:"ok"`
	ErrorCode   int                    `json:"error_code,omitempty"`
	Description string                 `json:"description,omitempty"`
	Parameters  *apiResponseParameters `json:"parameters,omitempty"`
	Result      T                      `json:"result"`
}

func newDefaultHTTPClient() *http.Client {
	client := httpx.NewClient(defaultTelegramHTTPTimeout)
	if transport, ok := client.Transport.(*http.Transport); ok {
		transport.ResponseHeaderTimeout = defaultTelegramHTTPTimeout
	}
	return client
}

func NewHTTPClient(httpClient *http.Client, endpoint string, token string) *HTTPClient {
	if httpClient == nil || httpClient == http.DefaultClient {
		httpClient = newDefaultHTTPClient()
	}
	if strings.TrimSpace(endpoint) == "" {
		endpoint = DefaultEndpoint
	}
	return &HTTPClient{
		client:              httpClient,
		endpoint:            strings.TrimRight(endpoint, "/"),
		token:               strings.TrimSpace(token),
		maxAPIResponseBytes: defaultMaxAPIResponseBytes,
		maxDownloadBytes:    defaultMaxDownloadBytes,
	}
}

func (c *HTTPClient) httpClient() *http.Client {
	if c.client == nil || c.client == http.DefaultClient {
		return newDefaultHTTPClient()
	}
	return c.client
}

func (c *HTTPClient) apiResponseLimit() int64 {
	if c.maxAPIResponseBytes > 0 {
		return c.maxAPIResponseBytes
	}
	return defaultMaxAPIResponseBytes
}

func (c *HTTPClient) downloadLimit() int64 {
	if c.maxDownloadBytes > 0 {
		return c.maxDownloadBytes
	}
	return defaultMaxDownloadBytes
}

func (c *HTTPClient) GetUpdates(ctx context.Context, req GetUpdatesRequest) ([]Update, error) {
	return postAPI[[]Update](ctx, c, "getUpdates", req)
}

func (c *HTTPClient) GetMe(ctx context.Context) (BotInfo, error) {
	return postAPI[BotInfo](ctx, c, "getMe", map[string]string{})
}

func (c *HTTPClient) SendMessage(ctx context.Context, req SendMessageRequest) error {
	_, err := postAPI[json.RawMessage](ctx, c, "sendMessage", req)
	return err
}

func (c *HTTPClient) SetMyCommands(ctx context.Context, req SetMyCommandsRequest) error {
	_, err := postAPI[json.RawMessage](ctx, c, "setMyCommands", req)
	return err
}

func (c *HTTPClient) DeleteWebhook(ctx context.Context, req DeleteWebhookRequest) error {
	_, err := postAPI[json.RawMessage](ctx, c, "deleteWebhook", req)
	return err
}

func (c *HTTPClient) GetFile(ctx context.Context, fileID string) (File, error) {
	return postAPI[File](ctx, c, "getFile", map[string]string{"file_id": strings.TrimSpace(fileID)})
}

func (c *HTTPClient) DownloadFile(ctx context.Context, filePath string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/file/bot"+c.token+"/"+strings.TrimLeft(filePath, "/"), nil)
	if err != nil {
		return nil, redactTelegramError(err)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		err = redactTelegramError(err)
		logger := logx.Component("telegram")
		logger.Error().Err(err).Str("event", "telegram.api.download.error").Str("file_path", strings.TrimSpace(filePath)).Msg("")
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		snippet := httpx.ReadErrorSnippet(resp.Body, httpx.DefaultErrorBodyLimit)
		retryAfter, _ := httpx.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if snippet == "" {
			snippet = http.StatusText(resp.StatusCode)
		}
		apiErr := &APIError{
			Method:      "downloadFile",
			StatusCode:  resp.StatusCode,
			Description: snippet,
			RetryAfter:  retryAfter,
		}
		logger := logx.Component("telegram")
		logger.Error().Err(apiErr).Str("event", "telegram.api.download.status").Int("status", resp.StatusCode).Msg("")
		return nil, apiErr
	}
	data, err := httpx.ReadAllLimited(resp.Body, c.downloadLimit())
	if err != nil {
		err = redactTelegramError(err)
		logger := logx.Component("telegram")
		logger.Error().Err(err).Str("event", "telegram.api.download.read").Msg("")
		return nil, err
	}
	logger := logx.Component("telegram")
	logger.Debug().Str("event", "telegram.api.download.ok").Int("bytes", len(data)).Msg("")
	return data, nil
}

func postAPI[T any](ctx context.Context, c *HTTPClient, method string, payload any) (T, error) {
	var zero T
	body, err := json.Marshal(payload)
	if err != nil {
		return zero, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/bot"+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return zero, redactTelegramError(err)
	}
	request.Header.Set("content-type", "application/json")
	response, err := c.httpClient().Do(request)
	if err != nil {
		err = redactTelegramError(err)
		logger := logx.Component("telegram")
		logger.Error().Err(err).Str("event", "telegram.api.error").Str("method", method).Msg("")
		return zero, err
	}
	defer response.Body.Close()

	retryAfter, _ := httpx.ParseRetryAfter(response.Header.Get("Retry-After"), time.Now())

	raw, readErr := httpx.ReadAllLimited(response.Body, c.apiResponseLimit())
	if readErr != nil {
		if response.StatusCode >= 300 {
			apiErr := &APIError{
				Method:      method,
				StatusCode:  response.StatusCode,
				Description: http.StatusText(response.StatusCode),
				RetryAfter:  retryAfter,
			}
			logger := logx.Component("telegram")
			logger.Error().Err(apiErr).Str("event", "telegram.api.failed").Str("method", method).Int("status", response.StatusCode).Msg("")
			return zero, apiErr
		}
		readErr = redactTelegramError(readErr)
		logger := logx.Component("telegram")
		logger.Error().Err(readErr).Str("event", "telegram.api.read").Str("method", method).Msg("")
		return zero, readErr
	}

	var envelope apiResponse[T]
	if decodeErr := json.Unmarshal(raw, &envelope); decodeErr != nil {
		if response.StatusCode >= 300 {
			snippet := httpx.ReadErrorSnippet(bytes.NewReader(raw), httpx.DefaultErrorBodyLimit)
			if snippet == "" {
				snippet = http.StatusText(response.StatusCode)
			}
			apiErr := &APIError{
				Method:      method,
				StatusCode:  response.StatusCode,
				Description: snippet,
				RetryAfter:  retryAfter,
			}
			logger := logx.Component("telegram")
			logger.Error().Err(apiErr).Str("event", "telegram.api.failed").Str("method", method).Int("status", response.StatusCode).Msg("")
			return zero, apiErr
		}
		logger := logx.Component("telegram")
		logger.Error().Err(decodeErr).Str("event", "telegram.api.decode").Str("method", method).Msg("")
		return zero, decodeErr
	}

	if !envelope.OK || response.StatusCode >= 300 {
		if envelope.Parameters != nil && envelope.Parameters.RetryAfter > 0 {
			retryAfter = time.Duration(envelope.Parameters.RetryAfter) * time.Second
		}
		desc := strings.TrimSpace(envelope.Description)
		if desc == "" && response.StatusCode >= 300 {
			desc = http.StatusText(response.StatusCode)
		}
		apiErr := &APIError{
			Method:      method,
			StatusCode:  response.StatusCode,
			ErrorCode:   envelope.ErrorCode,
			Description: desc,
			RetryAfter:  retryAfter,
		}
		logger := logx.Component("telegram")
		logger.Error().Err(apiErr).Str("event", "telegram.api.failed").Str("method", method).Int("status", response.StatusCode).Msg("")
		return zero, apiErr
	}

	logger := logx.Component("telegram")
	logger.Debug().Str("event", "telegram.api.ok").Str("method", method).Msg("")
	return envelope.Result, nil
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string {
	return e.msg
}

func (e *redactedError) Unwrap() error {
	return e.err
}

func redactTelegramError(err error) error {
	if err == nil {
		return nil
	}
	return &redactedError{
		msg: telegramTokenPattern.ReplaceAllString(err.Error(), "${1}REDACTED/"),
		err: err,
	}
}

var telegramTokenPattern = regexp.MustCompile(`(/(?:file/)?bot)[^/]+/`)

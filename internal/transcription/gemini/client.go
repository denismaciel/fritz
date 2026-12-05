package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"fritz/internal/httpx"
	"fritz/internal/transcription"
)

const (
	defaultEndpoint        = "https://generativelanguage.googleapis.com"
	defaultModel           = "gemini-3-flash-preview"
	defaultHTTPTimeout     = 2 * time.Minute
	defaultPollInterval    = 500 * time.Millisecond
	defaultPollMaxInterval = 5 * time.Second
	defaultPollTimeout     = 60 * time.Second
	defaultDeleteTimeout   = 10 * time.Second
	maxResponseBytes       = 4 << 20 // 4 MiB
)

type Client struct {
	apiKey          string
	endpoint        string
	model           string
	httpClient      *http.Client
	pollInterval    time.Duration
	pollMaxInterval time.Duration
	pollTimeout     time.Duration
	deleteTimeout   time.Duration
}

type Option func(*Client)

func WithEndpoint(endpoint string) Option {
	return func(c *Client) {
		c.endpoint = strings.TrimRight(endpoint, "/")
	}
}

func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) {
		if httpClient != nil {
			c.httpClient = httpClient
		}
	}
}

func WithModel(model string) Option {
	return func(c *Client) {
		if strings.TrimSpace(model) != "" {
			c.model = strings.TrimSpace(model)
		}
	}
}

func NewClient(apiKey string, options ...Option) *Client {
	client := &Client{
		apiKey:          strings.TrimSpace(apiKey),
		endpoint:        defaultEndpoint,
		model:           defaultModel,
		httpClient:      httpx.NewClient(defaultHTTPTimeout),
		pollInterval:    defaultPollInterval,
		pollMaxInterval: defaultPollMaxInterval,
		pollTimeout:     defaultPollTimeout,
		deleteTimeout:   defaultDeleteTimeout,
	}
	for _, option := range options {
		if option != nil {
			option(client)
		}
	}
	return client
}

type geminiFile struct {
	Name     string           `json:"name"`
	URI      string           `json:"uri"`
	MIMEType string           `json:"mimeType"`
	State    string           `json:"state"`
	Error    *geminiFileError `json:"error,omitempty"`
}

type geminiFileError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *Client) client() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return httpx.NewClient(defaultHTTPTimeout)
}

func (c *Client) baseEndpoint() string {
	endpoint := strings.TrimRight(strings.TrimSpace(c.endpoint), "/")
	if endpoint == "" {
		return defaultEndpoint
	}
	return endpoint
}

func (c *Client) modelID() string {
	model := strings.TrimSpace(c.model)
	if model == "" {
		return defaultModel
	}
	return model
}

func (c *Client) Transcribe(ctx context.Context, input transcription.AudioInput) (string, error) {
	if strings.TrimSpace(c.apiKey) == "" {
		return "", errors.New("gemini api key missing")
	}
	if len(input.Bytes) == 0 {
		return "", errors.New("audio bytes missing")
	}
	mimeType := strings.TrimSpace(input.MIMEType)
	if mimeType == "" {
		mimeType = "audio/ogg"
	}
	uploadURL, err := c.startUpload(ctx, mimeType, len(input.Bytes), input.FileName)
	if err != nil {
		return "", err
	}
	uploaded, err := c.uploadBytes(ctx, uploadURL, input.Bytes)
	if uploaded.Name != "" {
		defer c.cleanupFile(ctx, uploaded.Name)
	}
	if err != nil {
		return "", err
	}
	uploaded, err = c.waitForFileActive(ctx, uploaded)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(uploaded.URI) == "" {
		return "", errors.New("gemini uploaded file uri missing")
	}
	fileMIME := strings.TrimSpace(uploaded.MIMEType)
	if fileMIME == "" {
		fileMIME = mimeType
	}
	return c.generateTranscript(ctx, uploaded.URI, fileMIME)
}

func (c *Client) startUpload(ctx context.Context, mimeType string, size int, fileName string) (string, error) {
	payload := map[string]any{
		"file": map[string]string{
			"display_name": displayName(fileName),
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseEndpoint()+"/upload/v1beta/files", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-goog-api-key", c.apiKey)
	req.Header.Set("x-goog-upload-protocol", "resumable")
	req.Header.Set("x-goog-upload-command", "start")
	req.Header.Set("x-goog-upload-header-content-length", fmt.Sprintf("%d", size))
	req.Header.Set("x-goog-upload-header-content-type", mimeType)

	resp, err := c.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", formatHTTPError("gemini upload start failed", resp.StatusCode, resp.Body)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	uploadURL := strings.TrimSpace(resp.Header.Get("x-goog-upload-url"))
	if uploadURL == "" {
		return "", errors.New("gemini upload url missing")
	}
	return uploadURL, nil
}

func (c *Client) uploadBytes(ctx context.Context, uploadURL string, body []byte) (geminiFile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(body))
	if err != nil {
		return geminiFile{}, err
	}
	req.Header.Set("content-length", fmt.Sprintf("%d", len(body)))
	req.Header.Set("x-goog-upload-offset", "0")
	req.Header.Set("x-goog-upload-command", "upload, finalize")

	resp, err := c.client().Do(req)
	if err != nil {
		return geminiFile{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return geminiFile{}, formatHTTPError("gemini upload finalize failed", resp.StatusCode, resp.Body)
	}
	data, err := httpx.ReadAllLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return geminiFile{}, fmt.Errorf("gemini upload finalize response read failed: %w", err)
	}
	var payload struct {
		File geminiFile `json:"file"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return geminiFile{}, err
	}
	file := payload.File
	file.Name = extractFileName(file.Name, file.URI)
	state := strings.ToUpper(strings.TrimSpace(file.State))
	if state == "FAILED" {
		return file, nil
	}
	if strings.TrimSpace(file.URI) == "" {
		return file, errors.New("gemini uploaded file uri missing")
	}
	return file, nil
}

func (c *Client) waitForFileActive(ctx context.Context, file geminiFile) (geminiFile, error) {
	state := strings.ToUpper(strings.TrimSpace(file.State))
	switch state {
	case "", "ACTIVE":
		return file, nil
	case "FAILED":
		return geminiFile{}, fileFailedError(file)
	}
	if file.Name == "" {
		return geminiFile{}, fmt.Errorf("gemini uploaded file name missing while in state %s", state)
	}

	pollTimeout := c.pollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultPollTimeout
	}
	pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()

	baseInterval := c.pollInterval
	if baseInterval <= 0 {
		baseInterval = defaultPollInterval
	}
	maxInterval := c.pollMaxInterval
	if maxInterval <= 0 {
		maxInterval = defaultPollMaxInterval
	}

	for attempt := 0; ; attempt++ {
		delay := httpx.RetryDelay(attempt, baseInterval, maxInterval, "")
		if err := httpx.SleepContext(pollCtx, delay); err != nil {
			if ctx.Err() != nil {
				return geminiFile{}, ctx.Err()
			}
			return geminiFile{}, fmt.Errorf("gemini uploaded file %s did not become ACTIVE before timeout (last state: %s): %w", file.Name, state, err)
		}

		updated, err := c.getFile(pollCtx, file.Name)
		if err != nil {
			if ctx.Err() != nil {
				return geminiFile{}, ctx.Err()
			}
			if pollCtx.Err() != nil {
				return geminiFile{}, fmt.Errorf("gemini uploaded file %s did not become ACTIVE before timeout (last state: %s): %w", file.Name, state, pollCtx.Err())
			}
			return geminiFile{}, err
		}
		if updated.Name == "" {
			updated.Name = file.Name
		}
		if updated.URI == "" {
			updated.URI = file.URI
		}
		if updated.MIMEType == "" {
			updated.MIMEType = file.MIMEType
		}
		file = updated
		state = strings.ToUpper(strings.TrimSpace(file.State))
		switch state {
		case "ACTIVE":
			return file, nil
		case "FAILED":
			return geminiFile{}, fileFailedError(file)
		case "PROCESSING", "STATE_UNSPECIFIED", "":
			// continue polling until ACTIVE or timeout
		default:
			return geminiFile{}, fmt.Errorf("gemini uploaded file %s entered unexpected state %q", file.Name, state)
		}
	}
}

func (c *Client) getFile(ctx context.Context, fileName string) (geminiFile, error) {
	fileName = extractFileName(fileName, "")
	if fileName == "" {
		return geminiFile{}, errors.New("gemini file name missing")
	}
	endpoint := fmt.Sprintf("%s/v1beta/%s", c.baseEndpoint(), fileName)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return geminiFile{}, err
	}
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.client().Do(req)
	if err != nil {
		return geminiFile{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return geminiFile{}, formatHTTPError("gemini file status failed", resp.StatusCode, resp.Body)
	}
	data, err := httpx.ReadAllLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return geminiFile{}, fmt.Errorf("gemini file status response read failed: %w", err)
	}
	var payload struct {
		geminiFile
		File *geminiFile `json:"file,omitempty"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return geminiFile{}, err
	}
	file := payload.geminiFile
	if payload.File != nil && file.State == "" && file.Name == "" && file.URI == "" {
		file = *payload.File
	}
	file.Name = extractFileName(file.Name, file.URI)
	return file, nil
}

func (c *Client) cleanupFile(ctx context.Context, fileName string) {
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	timeout := c.deleteTimeout
	if timeout <= 0 {
		timeout = defaultDeleteTimeout
	}
	deleteCtx, cancel := context.WithTimeout(base, timeout)
	defer cancel()
	_ = c.deleteFile(deleteCtx, fileName)
}

func (c *Client) deleteFile(ctx context.Context, fileName string) error {
	fileName = extractFileName(fileName, "")
	if fileName == "" {
		return nil
	}
	endpoint := fmt.Sprintf("%s/v1beta/%s", c.baseEndpoint(), fileName)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return formatHTTPError("gemini file delete failed", resp.StatusCode, resp.Body)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (c *Client) generateTranscript(ctx context.Context, fileURI string, mimeType string) (string, error) {
	payload := map[string]any{
		"contents": []map[string]any{
			{
				"parts": []map[string]any{
					{
						"text": "Transcribe this audio. Return only the spoken transcript as plain text. Do not add commentary or formatting.",
					},
					{
						"file_data": map[string]string{
							"mime_type": mimeType,
							"file_uri":  fileURI,
						},
					},
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", c.baseEndpoint(), c.modelID())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", formatHTTPError("gemini transcription failed", resp.StatusCode, resp.Body)
	}
	data, err := httpx.ReadAllLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return "", fmt.Errorf("gemini transcription response read failed: %w", err)
	}
	var payloadResp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(data, &payloadResp); err != nil {
		return "", err
	}
	for _, candidate := range payloadResp.Candidates {
		var out strings.Builder
		for _, part := range candidate.Content.Parts {
			if part.Thought {
				continue
			}
			out.WriteString(part.Text)
		}
		if text := strings.TrimSpace(out.String()); text != "" {
			return text, nil
		}
	}
	return "", errors.New("gemini transcription empty")
}

func formatHTTPError(prefix string, statusCode int, body io.Reader) error {
	snippet := httpx.ReadErrorSnippet(body, httpx.DefaultErrorBodyLimit)
	if snippet != "" {
		return fmt.Errorf("%s (status %d): %s", prefix, statusCode, snippet)
	}
	return fmt.Errorf("%s (status %d)", prefix, statusCode)
}

func fileFailedError(file geminiFile) error {
	if file.Error != nil && strings.TrimSpace(file.Error.Message) != "" {
		return fmt.Errorf("gemini uploaded file processing failed: %s", strings.TrimSpace(file.Error.Message))
	}
	if file.Name != "" {
		return fmt.Errorf("gemini uploaded file %s processing failed", file.Name)
	}
	return errors.New("gemini uploaded file processing failed")
}

func extractFileName(name, uri string) string {
	if trimmed := normalizeFileName(name); trimmed != "" {
		return trimmed
	}
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return ""
	}
	if parsed, err := url.Parse(uri); err == nil {
		if candidate := normalizeFileName(parsed.Path); strings.HasPrefix(candidate, "files/") {
			return candidate
		}
	}
	return ""
}

func normalizeFileName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, "/")
	s = strings.TrimPrefix(s, "v1beta/")
	return strings.TrimLeft(s, "/")
}

func displayName(fileName string) string {
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		return "audio"
	}
	return fileName
}

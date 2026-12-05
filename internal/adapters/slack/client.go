package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fritz/internal/config"
	"fritz/internal/httpx"
)

const (
	maxSlackAPIResponseBytes = 4 * 1024 * 1024 // 4 MiB
	maxSlackErrorBodyBytes   = httpx.DefaultErrorBodyLimit
	maxRateLimitAttempts     = 3
	defaultRateLimitBase     = 500 * time.Millisecond
	defaultRateLimitMax      = 10 * time.Second
)

type HTTPClient struct {
	client        *http.Client
	endpoint      string
	botToken      string
	appToken      string
	socketOptions SocketOptions
}

type apiResponse[T any] struct {
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
	URL       string `json:"url,omitempty"`
	UploadURL string `json:"upload_url,omitempty"`
	FileID    string `json:"file_id,omitempty"`
	TS        string `json:"ts,omitempty"`
	Files     []struct {
		ID string `json:"id,omitempty"`
	} `json:"files,omitempty"`
	Messages []HistoryMessage `json:"messages,omitempty"`
}

func NewHTTPClient(httpClient *http.Client, endpoint string, botToken string, appToken string) *HTTPClient {
	if httpClient == nil || httpClient == http.DefaultClient {
		httpClient = httpx.NewClient(httpx.DefaultTimeout)
	}
	if strings.TrimSpace(endpoint) == "" {
		endpoint = config.DefaultSlackAPIEndpoint
	}
	return &HTTPClient{
		client:   httpClient,
		endpoint: strings.TrimRight(endpoint, "/"),
		botToken: strings.TrimSpace(botToken),
		appToken: strings.TrimSpace(appToken),
	}
}

func (c *HTTPClient) OpenSocketConnection(ctx context.Context) (*SocketConn, error) {
	var response apiResponse[struct{}]
	if err := c.postJSON(ctx, c.appToken, "apps.connections.open", map[string]any{}, &response); err != nil {
		return nil, err
	}
	if strings.TrimSpace(response.URL) == "" {
		return nil, fmt.Errorf("slack socket url missing")
	}
	return DialSocketWithOptions(ctx, response.URL, c.socketOptions)
}

func (c *HTTPClient) PostMessage(ctx context.Context, req PostMessageRequest) error {
	var response apiResponse[json.RawMessage]
	return c.postJSON(ctx, c.botToken, "chat.postMessage", req, &response)
}

func (c *HTTPClient) StartStream(ctx context.Context, channelID string, threadTS string) (StreamHandle, error) {
	payload := map[string]any{
		"channel": channelID,
	}
	if strings.TrimSpace(threadTS) != "" {
		payload["thread_ts"] = threadTS
	}
	var response apiResponse[json.RawMessage]
	if err := c.postJSON(ctx, c.botToken, "chat.startStream", payload, &response); err != nil {
		return StreamHandle{}, err
	}
	if strings.TrimSpace(response.TS) == "" {
		return StreamHandle{}, fmt.Errorf("slack stream ts missing")
	}
	return StreamHandle{Channel: channelID, ThreadTS: threadTS, TS: response.TS}, nil
}

func (c *HTTPClient) AppendStream(ctx context.Context, handle StreamHandle, text string) error {
	if text == "" {
		return nil
	}
	var response apiResponse[json.RawMessage]
	return c.postJSON(ctx, c.botToken, "chat.appendStream", map[string]any{
		"channel":       handle.Channel,
		"ts":            handle.TS,
		"markdown_text": text,
	}, &response)
}

func (c *HTTPClient) StopStream(ctx context.Context, handle StreamHandle) error {
	var response apiResponse[json.RawMessage]
	return c.postJSON(ctx, c.botToken, "chat.stopStream", map[string]any{
		"channel": handle.Channel,
		"ts":      handle.TS,
	}, &response)
}

func (c *HTTPClient) SetStatus(ctx context.Context, ref AssistantThreadRef, status string) error {
	if strings.TrimSpace(ref.ChannelID) == "" || strings.TrimSpace(ref.ThreadTS) == "" {
		return nil
	}
	var response apiResponse[json.RawMessage]
	return c.postJSON(ctx, c.botToken, "assistant.threads.setStatus", map[string]any{
		"channel_id": ref.ChannelID,
		"thread_ts":  ref.ThreadTS,
		"status":     status,
	}, &response)
}

func (c *HTTPClient) SetTitle(ctx context.Context, ref AssistantThreadRef, title string) error {
	if strings.TrimSpace(ref.ChannelID) == "" || strings.TrimSpace(ref.ThreadTS) == "" || strings.TrimSpace(title) == "" {
		return nil
	}
	var response apiResponse[json.RawMessage]
	return c.postJSON(ctx, c.botToken, "assistant.threads.setTitle", map[string]any{
		"channel_id": ref.ChannelID,
		"thread_ts":  ref.ThreadTS,
		"title":      title,
	}, &response)
}

func (c *HTTPClient) SetSuggestedPrompts(ctx context.Context, ref AssistantThreadRef, prompts []SuggestedPrompt) error {
	if strings.TrimSpace(ref.ChannelID) == "" || strings.TrimSpace(ref.ThreadTS) == "" || len(prompts) == 0 {
		return nil
	}
	var response apiResponse[json.RawMessage]
	return c.postJSON(ctx, c.botToken, "assistant.threads.setSuggestedPrompts", map[string]any{
		"channel_id": ref.ChannelID,
		"thread_ts":  ref.ThreadTS,
		"prompts":    prompts,
	}, &response)
}

func (c *HTTPClient) ConversationsReplies(ctx context.Context, channelID string, ts string) ([]HistoryMessage, error) {
	var response apiResponse[json.RawMessage]
	form := url.Values{
		"channel": {channelID},
		"ts":      {ts},
	}
	if err := c.postForm(ctx, c.botToken, "conversations.replies", form, &response); err != nil {
		return nil, err
	}
	return response.Messages, nil
}

func (c *HTTPClient) UploadFile(ctx context.Context, req UploadFileRequest) error {
	var ticket apiResponse[json.RawMessage]
	form := url.Values{
		"filename": {req.Filename},
		"length":   {strconv.Itoa(len(req.Bytes))},
	}
	if err := c.postForm(ctx, c.botToken, "files.getUploadURLExternal", form, &ticket); err != nil {
		return err
	}
	uploadURL := strings.TrimSpace(ticket.UploadURL)
	if uploadURL == "" {
		return fmt.Errorf("slack upload url missing")
	}
	uploadReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(req.Bytes))
	if err != nil {
		return err
	}
	uploadReq.Header.Set("content-type", "application/octet-stream")
	uploadResp, err := c.client.Do(uploadReq)
	if err != nil {
		return err
	}
	defer uploadResp.Body.Close()
	if uploadResp.StatusCode >= 300 {
		snippet := httpx.ReadErrorSnippet(uploadResp.Body, maxSlackErrorBodyBytes)
		if snippet == "" {
			return fmt.Errorf("slack upload failed (status %d)", uploadResp.StatusCode)
		}
		return fmt.Errorf("slack upload failed (status %d): %s", uploadResp.StatusCode, snippet)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(uploadResp.Body, 4096))

	fileID := strings.TrimSpace(ticket.FileID)
	if fileID == "" {
		return fmt.Errorf("slack file id missing")
	}
	completePayload := map[string]any{
		"files": []map[string]any{{
			"id":    fileID,
			"title": req.Title,
		}},
		"channel_id": req.ChannelID,
	}
	if threadTS := strings.TrimSpace(req.ThreadTS); threadTS != "" {
		completePayload["thread_ts"] = threadTS
	}
	var complete apiResponse[json.RawMessage]
	return c.postJSON(ctx, c.botToken, "files.completeUploadExternal", completePayload, &complete)
}

func (c *HTTPClient) postJSON(ctx context.Context, token string, method string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.doAPIRequest(ctx, token, method, "application/json; charset=utf-8", body, out)
}

func (c *HTTPClient) postForm(ctx context.Context, token string, method string, values url.Values, out any) error {
	return c.doAPIRequest(ctx, token, method, "application/x-www-form-urlencoded", []byte(values.Encode()), out)
}

func (c *HTTPClient) doAPIRequest(ctx context.Context, token string, method string, contentType string, body []byte, out any) error {
	endpoint := c.endpoint + "/" + method
	for attempt := 0; attempt < maxRateLimitAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("content-type", contentType)
		req.Header.Set("authorization", "Bearer "+token)

		resp, err := c.client.Do(req)
		if err != nil {
			return err
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt+1 < maxRateLimitAttempts {
			retryAfter := resp.Header.Get("Retry-After")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			delay := httpx.RetryDelay(attempt, defaultRateLimitBase, defaultRateLimitMax, retryAfter)
			if err := httpx.SleepContext(ctx, delay); err != nil {
				return err
			}
			continue
		}

		if resp.StatusCode >= 300 {
			snippet := httpx.ReadErrorSnippet(resp.Body, maxSlackErrorBodyBytes)
			_ = resp.Body.Close()
			if snippet == "" {
				return fmt.Errorf("slack %s failed (status %d)", method, resp.StatusCode)
			}
			return fmt.Errorf("slack %s failed (status %d): %s", method, resp.StatusCode, snippet)
		}

		data, err := httpx.ReadAllLimited(resp.Body, maxSlackAPIResponseBytes)
		_ = resp.Body.Close()
		if err != nil {
			return fmt.Errorf("slack %s response read failed: %w", method, err)
		}
		if err := json.Unmarshal(data, out); err != nil {
			return err
		}
		switch typed := out.(type) {
		case *apiResponse[json.RawMessage]:
			if !typed.OK {
				return fmt.Errorf("slack %s failed: %s", method, strings.TrimSpace(typed.Error))
			}
		case *apiResponse[struct{}]:
			if !typed.OK {
				return fmt.Errorf("slack %s failed: %s", method, strings.TrimSpace(typed.Error))
			}
		}
		return nil
	}
	return fmt.Errorf("slack %s failed: rate limited", method)
}

package gemini

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"fritz/internal/httpx"
	"fritz/internal/logx"
	"fritz/internal/model"
	"fritz/internal/tool"
)

const (
	defaultEndpoint = "https://generativelanguage.googleapis.com"
	defaultModel    = "gemini-3-flash-preview"
	maxSSELineBytes = 64 * 1024 * 1024
	maxRetryDelay   = 10 * time.Second
)

type Client struct {
	apiKey           string
	endpoint         string
	model            string
	httpClient       *http.Client
	unaryHTTPClient  *http.Client
	retryMaxAttempts int
	retryBaseDelay   time.Duration
}

type Option func(*Client)

func WithEndpoint(endpoint string) Option {
	return func(c *Client) {
		c.endpoint = strings.TrimRight(endpoint, "/")
	}
}

func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) {
		c.httpClient = httpClient
		c.unaryHTTPClient = httpClient
	}
}

func WithModel(model string) Option {
	return func(c *Client) {
		c.model = model
	}
}

func WithRetryPolicy(maxAttempts int, baseDelay time.Duration) Option {
	return func(c *Client) {
		if maxAttempts > 0 {
			c.retryMaxAttempts = maxAttempts
		}
		if baseDelay > 0 {
			c.retryBaseDelay = baseDelay
		}
	}
}

func NewClient(apiKey string, options ...Option) Client {
	client := Client{
		apiKey:           apiKey,
		endpoint:         defaultEndpoint,
		model:            defaultModel,
		httpClient:       httpx.NewStreamingClient(httpx.DefaultHeaderTimeout),
		unaryHTTPClient:  httpx.NewClient(httpx.DefaultTimeout),
		retryMaxAttempts: 3,
		retryBaseDelay:   200 * time.Millisecond,
	}

	for _, option := range options {
		option(&client)
	}

	return client
}

func (c Client) unaryClient() *http.Client {
	if c.unaryHTTPClient != nil {
		return c.unaryHTTPClient
	}
	if c.httpClient != nil {
		return c.httpClient
	}
	return httpx.NewClient(httpx.DefaultTimeout)
}

func (c Client) streamClient() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return httpx.NewStreamingClient(httpx.DefaultHeaderTimeout)
}

func (c Client) maxAttempts() int {
	if c.retryMaxAttempts <= 0 {
		return 1
	}
	return c.retryMaxAttempts
}

func (c Client) Provider() string {
	return "gemini"
}

func (c Client) Endpoint() string {
	return c.endpoint
}

func (c Client) APIKey() string {
	return c.apiKey
}

func (c Client) Generate(ctx context.Context, req model.Request) (model.Response, error) {
	logger := logx.FromContext(ctx).With().
		Str("component", "model").
		Str("event", "model.generate").
		Str("provider", c.Provider()).
		Str("model", firstNonBlank(req.ModelID, c.model)).
		Int("messages", len(req.Messages)).
		Int("tools", len(req.Tools)).
		Logger()
	bodyBytes, err := json.Marshal(buildRequest(req))
	if err != nil {
		logger.Error().Err(err).Str("stage", "marshal").Msg("")
		return model.Response{}, err
	}

	var lastErr error
	maxAttempts := c.maxAttempts()
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		start := time.Now()
		response, err := c.generateOnce(ctx, req, bodyBytes)
		if err == nil {
			logger.Info().Int("attempt", attempt).Dur("duration", time.Since(start)).Int("tool_calls", len(response.ToolCalls)).Int("text_len", len(strings.TrimSpace(response.Message.Text()))).Msg("")
			return response, nil
		}
		lastErr = err
		logger.Warn().Err(err).Int("attempt", attempt).Dur("duration", time.Since(start)).Msg("")
		if !shouldRetry(err) || attempt == maxAttempts {
			return model.Response{}, err
		}
		delay := httpx.RetryDelay(attempt-1, c.retryBaseDelay, maxRetryDelay, retryAfterHeader(err))
		if err := httpx.SleepContext(ctx, delay); err != nil {
			return model.Response{}, err
		}
	}
	return model.Response{}, lastErr
}

func (c Client) generateOnce(ctx context.Context, req model.Request, bodyBytes []byte) (model.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.urlFor(req.ModelID, "generateContent"), bytes.NewReader(bodyBytes))
	if err != nil {
		return model.Response{}, err
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.unaryClient().Do(httpReq)
	if err != nil {
		return model.Response{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return model.Response{}, newRequestError("generate", resp)
	}

	data, err := httpx.ReadAllLimited(resp.Body, maxSSELineBytes)
	if err != nil {
		return model.Response{}, fmt.Errorf("read gemini generate response: %w", err)
	}
	var payload generateContentResponse
	if err := json.Unmarshal(data, &payload); err != nil {
		return model.Response{}, err
	}
	return convertResponse(payload)
}

func (c Client) StreamGenerate(
	ctx context.Context,
	req model.Request,
	emit func(model.StreamEvent) error,
) (model.Response, error) {
	logger := logx.FromContext(ctx).With().
		Str("component", "model").
		Str("event", "model.stream").
		Str("provider", c.Provider()).
		Str("model", firstNonBlank(req.ModelID, c.model)).
		Int("messages", len(req.Messages)).
		Int("tools", len(req.Tools)).
		Logger()
	bodyBytes, err := json.Marshal(buildRequest(req))
	if err != nil {
		logger.Error().Err(err).Str("stage", "marshal").Msg("")
		return model.Response{}, err
	}

	var lastErr error
	maxAttempts := c.maxAttempts()
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		start := time.Now()
		response, emitted, err := c.streamGenerateOnce(ctx, req, bodyBytes, emit)
		if err == nil {
			logger.Info().Int("attempt", attempt).Dur("duration", time.Since(start)).Int("tool_calls", len(response.ToolCalls)).Int("text_len", len(strings.TrimSpace(response.Message.Text()))).Msg("")
			return response, nil
		}
		lastErr = err
		logger.Warn().Err(err).Int("attempt", attempt).Dur("duration", time.Since(start)).Bool("emitted", emitted).Msg("")
		if emitted || !shouldRetry(err) || attempt == maxAttempts {
			return model.Response{}, err
		}
		delay := httpx.RetryDelay(attempt-1, c.retryBaseDelay, maxRetryDelay, retryAfterHeader(err))
		if err := httpx.SleepContext(ctx, delay); err != nil {
			return model.Response{}, err
		}
	}
	return model.Response{}, lastErr
}

func (c Client) streamGenerateOnce(
	ctx context.Context,
	req model.Request,
	bodyBytes []byte,
	emit func(model.StreamEvent) error,
) (model.Response, bool, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.urlFor(req.ModelID, "streamGenerateContent"), bytes.NewReader(bodyBytes))
	if err != nil {
		return model.Response{}, false, err
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)
	query := httpReq.URL.Query()
	query.Set("alt", "sse")
	httpReq.URL.RawQuery = query.Encode()

	resp, err := c.streamClient().Do(httpReq)
	if err != nil {
		return model.Response{}, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return model.Response{}, false, newRequestError("stream", resp)
	}

	emitted := false
	var wrappedEmit func(model.StreamEvent) error
	if emit != nil {
		wrappedEmit = func(event model.StreamEvent) error {
			emitted = true
			return emit(event)
		}
	}
	response, err := decodeSSE(resp.Body, wrappedEmit)
	if err != nil {
		return model.Response{}, emitted, err
	}
	return response, emitted, nil
}

func (c Client) urlFor(modelID string, method string) string {
	if modelID == "" {
		modelID = c.model
	}
	return fmt.Sprintf("%s/v1beta/models/%s:%s", strings.TrimRight(c.endpoint, "/"), modelID, method)
}

type requestBody struct {
	SystemInstruction *content          `json:"system_instruction,omitempty"`
	Contents          []content         `json:"contents"`
	Tools             []apiTool         `json:"tools,omitempty"`
	GenerationConfig  *generationConfig `json:"generationConfig,omitempty"`
}

type generationConfig struct {
	ThinkingConfig *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingConfig struct {
	IncludeThoughts bool `json:"includeThoughts,omitempty"`
}

type content struct {
	Role  string    `json:"role"`
	Parts []apiPart `json:"parts"`
}

type apiTool struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  tool.Parameters `json:"parameters"`
}

type apiPart struct {
	Text             string               `json:"text,omitempty"`
	InlineData       *apiInlineData       `json:"inline_data,omitempty"`
	Thought          bool                 `json:"thought,omitempty"`
	FunctionCall     *apiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *apiFunctionResponse `json:"functionResponse,omitempty"`
	ThoughtSignature string               `json:"thoughtSignature,omitempty"`
}

type apiInlineData struct {
	MIMEType string `json:"mime_type"`
	Data     string `json:"data"`
}

type apiFunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type apiFunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

func buildRequest(req model.Request) requestBody {
	body := requestBody{
		Contents: make([]content, 0, len(req.Messages)),
		GenerationConfig: &generationConfig{
			ThinkingConfig: &thinkingConfig{
				IncludeThoughts: true,
			},
		},
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		body.SystemInstruction = &content{
			Parts: []apiPart{{Text: req.SystemPrompt}},
		}
	}

	for _, message := range req.Messages {
		parts := make([]apiPart, 0, len(message.Parts))
		for _, part := range message.Parts {
			api := apiPart{
				Text:             part.Text,
				Thought:          part.Thought,
				ThoughtSignature: part.ThoughtSignature,
			}
			if part.ImageData != "" {
				api.InlineData = &apiInlineData{
					MIMEType: part.ImageMIMEType,
					Data:     part.ImageData,
				}
			}
			if part.ToolCall != nil {
				api.FunctionCall = &apiFunctionCall{
					ID:   part.ToolCall.ID,
					Name: part.ToolCall.Name,
					Args: part.ToolCall.Args,
				}
			}
			if part.ToolResult != nil {
				response := map[string]any{
					"parts":    part.ToolResult.Parts,
					"is_error": part.ToolResult.IsError,
				}
				if part.ToolResult.Details != nil {
					response["details"] = part.ToolResult.Details
				}
				api.FunctionResponse = &apiFunctionResponse{
					ID:       part.ToolResult.CallID,
					Name:     part.ToolResult.Name,
					Response: response,
				}
			}
			parts = append(parts, api)
		}
		if len(body.Contents) > 0 &&
			message.Role == model.UserRole &&
			isToolResultContent(body.Contents[len(body.Contents)-1]) &&
			isToolResultParts(parts) {
			body.Contents[len(body.Contents)-1].Parts = append(body.Contents[len(body.Contents)-1].Parts, parts...)
		} else {
			body.Contents = append(body.Contents, content{
				Role:  string(message.Role),
				Parts: parts,
			})
		}
	}

	if len(req.Tools) > 0 {
		declarations := make([]functionDeclaration, 0, len(req.Tools))
		for _, def := range req.Tools {
			declarations = append(declarations, functionDeclaration{
				Name:        def.Name,
				Description: def.Description,
				Parameters:  def.Parameters,
			})
		}
		body.Tools = []apiTool{{FunctionDeclarations: declarations}}
	}

	return body
}

func isToolResultContent(c content) bool {
	return c.Role == string(model.UserRole) && isToolResultParts(c.Parts)
}

func isToolResultParts(parts []apiPart) bool {
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if part.FunctionResponse == nil {
			return false
		}
	}
	return true
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

type generateContentResponse struct {
	Candidates []struct {
		Content struct {
			Parts []apiPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason,omitempty"`
	} `json:"candidates"`
	UsageMetadata *apiUsageMetadata `json:"usageMetadata,omitempty"`
}

type apiUsageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount,omitempty"`
	CandidatesTokenCount    int `json:"candidatesTokenCount,omitempty"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount,omitempty"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
	TotalTokenCount         int `json:"totalTokenCount,omitempty"`
}

func convertUsage(meta *apiUsageMetadata) *model.Usage {
	if meta == nil {
		return nil
	}
	return &model.Usage{
		InputTokens:       meta.PromptTokenCount,
		OutputTokens:      meta.CandidatesTokenCount,
		ReasoningTokens:   meta.ThoughtsTokenCount,
		CachedInputTokens: meta.CachedContentTokenCount,
	}
}

func convertResponse(payload generateContentResponse) (model.Response, error) {
	if len(payload.Candidates) == 0 {
		return model.Response{}, errors.New("gemini response had no candidates")
	}

	candidate := payload.Candidates[0]
	if err := checkFatalFinishReason(candidate.FinishReason); err != nil {
		return model.Response{}, err
	}

	parts := candidate.Content.Parts
	msgParts := make([]model.Part, 0, len(parts))
	text := strings.Builder{}
	toolCalls := make([]tool.Call, 0)

	for _, part := range parts {
		msgPart := model.Part{
			Text:             part.Text,
			Thought:          part.Thought,
			ThoughtSignature: part.ThoughtSignature,
		}
		if part.Text != "" && !part.Thought {
			text.WriteString(part.Text)
		}
		if part.FunctionCall != nil {
			args := part.FunctionCall.Args
			if args == nil {
				args = map[string]any{}
			}
			call := tool.Call{
				ID:   part.FunctionCall.ID,
				Name: part.FunctionCall.Name,
				Args: args,
			}
			msgPart.ToolCall = &call
			toolCalls = append(toolCalls, call)
		}
		msgParts = append(msgParts, msgPart)
	}

	if len(msgParts) == 0 {
		if candidate.FinishReason != "" && candidate.FinishReason != "STOP" && candidate.FinishReason != "FINISH_REASON_UNSPECIFIED" {
			return model.Response{}, fmt.Errorf("gemini response had no parts (finishReason=%s)", candidate.FinishReason)
		}
		return model.Response{}, errors.New("gemini response had no parts")
	}

	return model.Response{
		Message: model.Message{
			Role:  model.ModelRole,
			Parts: msgParts,
		},
		Text:      text.String(),
		ToolCalls: toolCalls,
		Usage:     convertUsage(payload.UsageMetadata),
	}, nil
}

func checkFatalFinishReason(reason string) error {
	switch strings.TrimSpace(reason) {
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL":
		return fmt.Errorf("gemini stream terminated with finishReason=%s", reason)
	default:
		return nil
	}
}

func decodeSSE(body io.Reader, emit func(model.StreamEvent) error) (model.Response, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	var finalText strings.Builder
	var toolCalls []tool.Call
	var msgParts []model.Part
	var usage *model.Usage
	var finishReason string
	var sawDone bool
	var dataLines []string

	flushEvent := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" {
			return nil
		}
		if payload == "[DONE]" {
			sawDone = true
			return nil
		}

		var chunk generateContentResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return fmt.Errorf("decode gemini sse event: %w", err)
		}
		if chunk.UsageMetadata != nil {
			usage = convertUsage(chunk.UsageMetadata)
		}
		if len(chunk.Candidates) == 0 {
			return nil
		}
		candidate := chunk.Candidates[0]
		if r := strings.TrimSpace(candidate.FinishReason); r != "" && r != "FINISH_REASON_UNSPECIFIED" {
			finishReason = r
			if err := checkFatalFinishReason(finishReason); err != nil {
				return err
			}
		}

		for _, part := range candidate.Content.Parts {
			msgPart := model.Part{
				Text:             part.Text,
				Thought:          part.Thought,
				ThoughtSignature: part.ThoughtSignature,
			}
			if part.Text != "" && part.Thought {
				if emit != nil {
					if err := emit(model.StreamEvent{ReasoningDelta: part.Text}); err != nil {
						return err
					}
				}
			}
			if part.Text != "" && !part.Thought {
				finalText.WriteString(part.Text)
				if emit != nil {
					if err := emit(model.StreamEvent{TextDelta: part.Text}); err != nil {
						return err
					}
				}
			}
			if part.FunctionCall != nil {
				args := part.FunctionCall.Args
				if args == nil {
					args = map[string]any{}
				}
				call := tool.Call{
					ID:   part.FunctionCall.ID,
					Name: part.FunctionCall.Name,
					Args: args,
				}
				msgPart.ToolCall = &call
				toolCalls = append(toolCalls, call)
			}
			if msgPart.Text != "" || msgPart.ToolCall != nil || msgPart.ThoughtSignature != "" {
				msgParts = append(msgParts, msgPart)
			}
		}
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flushEvent(); err != nil {
				return model.Response{}, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			dataLines = append(dataLines, value)
		}
	}

	if err := scanner.Err(); err != nil {
		return model.Response{}, fmt.Errorf("decode gemini sse stream: %w", err)
	}
	if err := flushEvent(); err != nil {
		return model.Response{}, err
	}
	if finishReason == "" && !sawDone {
		return model.Response{}, errors.New("gemini sse stream ended before finishReason")
	}
	if len(msgParts) == 0 {
		if finishReason != "" && finishReason != "STOP" {
			return model.Response{}, fmt.Errorf("gemini response had no parts (finishReason=%s)", finishReason)
		}
		return model.Response{}, errors.New("gemini response had no parts")
	}

	return model.Response{
		Message: model.Message{
			Role:  model.ModelRole,
			Parts: msgParts,
		},
		Text:      finalText.String(),
		ToolCalls: toolCalls,
		Usage:     usage,
	}, nil
}

type RequestError struct {
	Operation  string
	StatusCode int
	Status     string
	Body       string
	RetryAfter string
}

func (e *RequestError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("gemini %s request failed: %s: %s", e.Operation, e.Status, e.Body)
	}
	return fmt.Sprintf("gemini %s request failed: %s", e.Operation, e.Status)
}

func newRequestError(operation string, resp *http.Response) error {
	return &RequestError{
		Operation:  operation,
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Body:       httpx.ReadErrorSnippet(resp.Body, 4096),
		RetryAfter: resp.Header.Get("Retry-After"),
	}
}

func retryAfterHeader(err error) string {
	var reqErr *RequestError
	if errors.As(err, &reqErr) {
		return reqErr.RetryAfter
	}
	return ""
}

func shouldRetry(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, httpx.ErrTooManyRedirects) || errors.Is(err, httpx.ErrBodyTooLarge) {
		return false
	}
	var reqErr *RequestError
	if errors.As(err, &reqErr) {
		return reqErr.StatusCode == http.StatusTooManyRequests || reqErr.StatusCode >= 500
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return true
		}
		return shouldRetry(urlErr.Err)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

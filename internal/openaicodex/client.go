package openaicodex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"fritz/internal/httpx"
	"fritz/internal/model"
	"fritz/internal/provider"
	"fritz/internal/tool"
)

const (
	defaultEndpoint = "https://chatgpt.com/backend-api"
	maxSSELineBytes = 64 * 1024 * 1024
)

type AuthFunc func(context.Context) (provider.RequestAuth, error)
type Option func(*Client)

type Client struct {
	resolveAuth AuthFunc
	endpoint    string
	model       string
	httpClient  *http.Client
}

type requestBody struct {
	Model             string                 `json:"model"`
	Store             bool                   `json:"store"`
	Stream            bool                   `json:"stream"`
	Instructions      string                 `json:"instructions,omitempty"`
	Input             []any                  `json:"input,omitempty"`
	Tools             []responseTool         `json:"tools,omitempty"`
	ToolChoice        string                 `json:"tool_choice,omitempty"`
	ParallelToolCalls bool                   `json:"parallel_tool_calls,omitempty"`
	Text              responseTextOpts       `json:"text,omitempty"`
	Reasoning         *responseReasoningOpts `json:"reasoning,omitempty"`
	Include           []string               `json:"include,omitempty"`
	ServiceTier       string                 `json:"service_tier,omitempty"`
}

type responseTextOpts struct {
	Verbosity string `json:"verbosity,omitempty"`
}

type responseReasoningOpts struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type responseTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type partialToolCall struct {
	id           string
	callID       string
	name         string
	argumentsRaw string
	outIndex     int
	hasOutIndex  bool
}

func WithEndpoint(endpoint string) Option {
	return func(c *Client) {
		c.endpoint = strings.TrimRight(endpoint, "/")
	}
}

func WithModel(modelID string) Option {
	return func(c *Client) {
		c.model = modelID
	}
}

func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) {
		c.httpClient = httpClient
	}
}

func NewClient(resolveAuth AuthFunc, options ...Option) Client {
	client := Client{
		resolveAuth: resolveAuth,
		endpoint:    defaultEndpoint,
		httpClient:  httpx.NewStreamingClient(httpx.DefaultHeaderTimeout),
	}
	for _, option := range options {
		option(&client)
	}
	return client
}

func (c Client) Generate(ctx context.Context, req model.Request) (model.Response, error) {
	return c.StreamGenerate(ctx, req, func(model.StreamEvent) error { return nil })
}

func (c Client) StreamGenerate(ctx context.Context, req model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
	if c.resolveAuth == nil {
		return model.Response{}, fmt.Errorf("missing auth resolver")
	}
	auth, err := c.resolveAuth(ctx)
	if err != nil {
		return model.Response{}, err
	}
	bodyBytes, err := json.Marshal(buildRequestBody(req, fallbackModel(req.ModelID, c.model)))
	if err != nil {
		return model.Response{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, resolveCodexURL(c.endpoint), bytes.NewReader(bodyBytes))
	if err != nil {
		return model.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if auth.BearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+auth.BearerToken)
	}
	if auth.AccountID != "" {
		httpReq.Header.Set("chatgpt-account-id", auth.AccountID)
	}
	for key, value := range auth.Headers {
		httpReq.Header.Set(key, value)
	}
	if httpReq.Header.Get("OpenAI-Beta") == "" {
		httpReq.Header.Set("OpenAI-Beta", "responses=experimental")
	}
	httpClient := c.httpClient
	if httpClient == nil {
		httpClient = httpx.NewStreamingClient(httpx.DefaultHeaderTimeout)
	}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return model.Response{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		snippet := httpx.ReadErrorSnippet(resp.Body, 4096)
		if snippet != "" {
			return model.Response{}, fmt.Errorf("codex request failed: %s: %s", resp.Status, snippet)
		}
		return model.Response{}, fmt.Errorf("codex request failed: %s", resp.Status)
	}
	return decodeSSE(resp.Body, emit)
}

func buildRequestBody(req model.Request, modelID string) requestBody {
	baseModel, reasoning := parseModelID(modelID)
	body := requestBody{
		Model:             baseModel,
		Store:             false,
		Stream:            true,
		Instructions:      req.SystemPrompt,
		Input:             buildInput(req.Messages),
		Text:              responseTextOpts{Verbosity: "medium"},
		Reasoning:         reasoning,
		Include:           []string{"reasoning.encrypted_content"},
		ToolChoice:        "auto",
		ParallelToolCalls: true,
		ServiceTier:       "priority",
	}
	if len(req.Tools) > 0 {
		body.Tools = make([]responseTool, 0, len(req.Tools))
		for _, definition := range req.Tools {
			body.Tools = append(body.Tools, responseTool{
				Type:        "function",
				Name:        definition.Name,
				Description: definition.Description,
				Parameters:  normalizeParameters(definition.Parameters),
			})
		}
	}
	return body
}

func normalizeParameters(params tool.Parameters) map[string]any {
	out := map[string]any{
		"type": params.Type,
	}
	properties := map[string]any{}
	for key, value := range params.Properties {
		properties[key] = normalizeProperty(value)
	}
	if params.Type == "object" {
		out["properties"] = properties
	} else if len(properties) > 0 {
		out["properties"] = properties
	}
	if len(params.Required) > 0 {
		out["required"] = append([]string(nil), params.Required...)
	}
	return out
}

func normalizeProperty(prop tool.Property) map[string]any {
	out := map[string]any{
		"type": prop.Type,
	}
	if prop.Description != "" {
		out["description"] = prop.Description
	}
	properties := map[string]any{}
	for key, value := range prop.Properties {
		properties[key] = normalizeProperty(value)
	}
	if prop.Type == "object" {
		out["properties"] = properties
	} else if len(properties) > 0 {
		out["properties"] = properties
	}
	if len(prop.Required) > 0 {
		out["required"] = append([]string(nil), prop.Required...)
	}
	if prop.Items != nil {
		out["items"] = normalizeProperty(*prop.Items)
	}
	return out
}

func buildInput(messages []model.Message) []any {
	out := make([]any, 0, len(messages))
	for index, msg := range messages {
		switch msg.Role {
		case model.UserRole:
			userParts := make([]map[string]any, 0, len(msg.Parts))
			flushUser := func() {
				if len(userParts) == 0 {
					return
				}
				out = append(out, map[string]any{
					"role":    "user",
					"content": userParts,
				})
				userParts = nil
			}
			for _, part := range msg.Parts {
				switch {
				case part.ToolResult != nil:
					flushUser()
					out = append(out, map[string]any{
						"type":    "function_call_output",
						"call_id": part.ToolResult.CallID,
						"output":  buildToolOutput(*part.ToolResult),
					})
				case part.Text != "" && !part.Thought:
					userParts = append(userParts, map[string]any{
						"type": "input_text",
						"text": part.Text,
					})
				case part.ImageData != "" && part.ImageMIMEType != "":
					userParts = append(userParts, map[string]any{
						"type":      "input_image",
						"image_url": "data:" + part.ImageMIMEType + ";base64," + part.ImageData,
						"detail":    "auto",
					})
				}
			}
			flushUser()
		case model.ModelRole:
			assistantParts := make([]map[string]any, 0, len(msg.Parts))
			msgSeq := 0
			flushAssistant := func() {
				if len(assistantParts) == 0 {
					return
				}
				msgID := fmt.Sprintf("msg_%d", index)
				if msgSeq > 0 {
					msgID = fmt.Sprintf("msg_%d_%d", index, msgSeq)
				}
				msgSeq++
				out = append(out, map[string]any{
					"type":    "message",
					"id":      msgID,
					"role":    "assistant",
					"status":  "completed",
					"content": assistantParts,
				})
				assistantParts = nil
			}
			for _, part := range msg.Parts {
				switch {
				case part.Text != "" && !part.Thought:
					assistantParts = append(assistantParts, map[string]any{
						"type":        "output_text",
						"text":        part.Text,
						"annotations": []any{},
					})
				case part.ToolCall != nil:
					flushAssistant()
					out = append(out, map[string]any{
						"type":      "function_call",
						"id":        toolCallItemID(part.ToolCall.ID),
						"call_id":   part.ToolCall.ID,
						"name":      part.ToolCall.Name,
						"arguments": marshalToolArgs(part.ToolCall.Args),
					})
				}
			}
			flushAssistant()
		}
	}
	return out
}

func marshalToolArgs(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	data, err := json.Marshal(args)
	if err != nil || len(data) == 0 || string(data) == "null" {
		return "{}"
	}
	return string(data)
}

func buildToolOutput(result tool.Result) any {
	hasImage := false
	for _, part := range result.Parts {
		if part.Kind == tool.ImagePartKind && part.Data != "" && part.MIMEType != "" {
			hasImage = true
			break
		}
	}
	if !hasImage {
		text := strings.TrimSpace(result.Text())
		if text == "" {
			text = "(empty tool result)"
		}
		if result.IsError && !hasErrorPrefix(text) {
			return "Error: " + text
		}
		return text
	}

	items := make([]map[string]any, 0, len(result.Parts)+1)
	errorMarked := !result.IsError
	for _, part := range result.Parts {
		switch part.Kind {
		case tool.TextPartKind:
			text := strings.TrimSpace(part.Text)
			if text == "" {
				continue
			}
			if !errorMarked {
				if !hasErrorPrefix(text) {
					text = "Error: " + text
				}
				errorMarked = true
			}
			items = append(items, map[string]any{
				"type": "input_text",
				"text": text,
			})
		case tool.ImagePartKind:
			if part.Data == "" || part.MIMEType == "" {
				continue
			}
			items = append(items, map[string]any{
				"type":      "input_image",
				"image_url": "data:" + part.MIMEType + ";base64," + part.Data,
				"detail":    "auto",
			})
		}
	}
	if !errorMarked {
		items = append([]map[string]any{{
			"type": "input_text",
			"text": "Error: tool execution failed",
		}}, items...)
	}
	if len(items) == 0 {
		if result.IsError {
			return "Error: (empty tool result)"
		}
		return "(empty tool result)"
	}
	return items
}

func hasErrorPrefix(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return strings.HasPrefix(lower, "error:") || strings.HasPrefix(lower, "error ")
}

func toolCallItemID(callID string) string {
	sanitized := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r
		case r >= 'A' && r <= 'Z':
			return r
		case r >= '0' && r <= '9':
			return r
		case r == '_' || r == '-':
			return r
		default:
			return '_'
		}
	}, callID)
	if !strings.HasPrefix(sanitized, "fc_") {
		sanitized = "fc_" + sanitized
	}
	if len(sanitized) > 64 {
		sanitized = sanitized[:64]
	}
	return sanitized
}

func resolveCodexURL(endpoint string) string {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	switch {
	case strings.HasSuffix(base, "/codex/responses"):
		return base
	case strings.HasSuffix(base, "/codex"):
		return base + "/responses"
	default:
		return base + "/codex/responses"
	}
}

type sseState struct {
	response         model.Response
	textBuf          strings.Builder
	reasoningBuf     strings.Builder
	toolsByItemID    map[string]*partialToolCall
	toolsByOutIndex  map[int]*partialToolCall
	activeTools      map[*partialToolCall]struct{}
	completed        bool
	sawMessageItem   bool
	currentReasoning bool
}

func newSSEState() *sseState {
	return &sseState{
		response:        model.Response{Message: model.Message{Role: model.ModelRole}},
		toolsByItemID:   map[string]*partialToolCall{},
		toolsByOutIndex: map[int]*partialToolCall{},
		activeTools:     map[*partialToolCall]struct{}{},
	}
}

func (s *sseState) registerTool(pt *partialToolCall) {
	s.activeTools[pt] = struct{}{}
	if pt.id != "" {
		s.toolsByItemID[pt.id] = pt
	}
	if pt.hasOutIndex {
		s.toolsByOutIndex[pt.outIndex] = pt
	}
}

func (s *sseState) removeTool(pt *partialToolCall) {
	if pt == nil {
		return
	}
	delete(s.activeTools, pt)
	if pt.id != "" && s.toolsByItemID[pt.id] == pt {
		delete(s.toolsByItemID, pt.id)
	}
	if pt.hasOutIndex && s.toolsByOutIndex[pt.outIndex] == pt {
		delete(s.toolsByOutIndex, pt.outIndex)
	}
}

func (s *sseState) lookupTool(event map[string]any, item map[string]any) (*partialToolCall, error) {
	itemID := stringValue(event["item_id"])
	if itemID == "" && item != nil {
		itemID = stringValue(item["id"])
	}
	if itemID != "" {
		if pt, ok := s.toolsByItemID[itemID]; ok {
			return pt, nil
		}
	}
	outIdx, hasOutIdx := intValue(event["output_index"])
	if hasOutIdx {
		if pt, ok := s.toolsByOutIndex[outIdx]; ok {
			return pt, nil
		}
	}
	if itemID == "" && !hasOutIdx {
		if len(s.activeTools) == 1 {
			for pt := range s.activeTools {
				return pt, nil
			}
		}
		if len(s.activeTools) > 1 {
			return nil, errors.New("ambiguous codex function_call_arguments event without item_id or output_index")
		}
	}
	return nil, nil
}

func decodeSSE(body io.Reader, emit func(model.StreamEvent) error) (model.Response, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)
	var chunk []string
	state := newSSEState()
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := consumeSSEChunk(chunk, emit, state); err != nil {
				return model.Response{}, err
			}
			chunk = chunk[:0]
			continue
		}
		chunk = append(chunk, line)
	}
	if err := scanner.Err(); err != nil {
		return model.Response{}, fmt.Errorf("decode openai codex sse stream: %w", err)
	}
	if len(chunk) > 0 {
		if err := consumeSSEChunk(chunk, emit, state); err != nil {
			return model.Response{}, err
		}
	}
	if !state.completed {
		return model.Response{}, errors.New("codex sse stream ended before completion")
	}
	if len(state.activeTools) > 0 {
		return model.Response{}, errors.New("codex sse stream ended with incomplete tool call")
	}
	if state.textBuf.Len() > 0 && !state.sawMessageItem {
		state.response.Message.Parts = append(state.response.Message.Parts, model.Part{Text: state.textBuf.String()})
	}
	state.response.Text = state.textBuf.String()
	if state.response.Text == "" {
		state.response.Text = state.response.Message.Text()
	}
	if state.reasoningBuf.Len() > 0 {
		state.response.Message.Parts = append([]model.Part{{Text: state.reasoningBuf.String(), Thought: true}}, state.response.Message.Parts...)
	}
	return state.response, nil
}

func consumeSSEChunk(
	lines []string,
	emit func(model.StreamEvent) error,
	state *sseState,
) error {
	if len(lines) == 0 {
		return nil
	}
	var dataLines []string
	for _, line := range lines {
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if len(dataLines) == 0 {
		return nil
	}
	payload := strings.Join(dataLines, "\n")
	if payload == "[DONE]" {
		state.completed = true
		return nil
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return fmt.Errorf("decode codex sse event: %w", err)
	}
	eventType, _ := event["type"].(string)
	switch eventType {
	case "error":
		return fmt.Errorf("codex error: %s", codexErrorMessage(event))
	case "response.failed":
		if resp, _ := event["response"].(map[string]any); resp != nil {
			if errPayload, _ := resp["error"].(map[string]any); errPayload != nil {
				if message := nestedErrorMessage(errPayload); message != "" {
					return errorsNew(message)
				}
			}
		}
		return errorsNew("codex response failed")
	case "response.incomplete":
		if reason := codexIncompleteReason(event); reason != "" {
			return fmt.Errorf("codex response incomplete: %s", reason)
		}
		return errors.New("codex response incomplete")
	case "response.completed", "response.done":
		if resp, _ := event["response"].(map[string]any); resp != nil {
			status := strings.TrimSpace(stringValue(resp["status"]))
			switch status {
			case "failed":
				if errPayload, _ := resp["error"].(map[string]any); errPayload != nil {
					if message := nestedErrorMessage(errPayload); message != "" {
						return errorsNew(message)
					}
				}
				return errorsNew("codex response failed")
			case "incomplete":
				if reason := codexIncompleteReason(event); reason != "" {
					return fmt.Errorf("codex response incomplete: %s", reason)
				}
				return errors.New("codex response incomplete")
			}
			if usage := extractCodexUsage(resp["usage"]); usage != nil {
				state.response.Usage = usage
			}
		}
		state.completed = true
	case "response.output_item.added":
		item, _ := event["item"].(map[string]any)
		itemType, _ := item["type"].(string)
		switch itemType {
		case "reasoning":
			state.currentReasoning = true
		case "function_call":
			outIdx, hasOutIdx := intValue(event["output_index"])
			pt := &partialToolCall{
				id:           stringValue(item["id"]),
				callID:       stringValue(item["call_id"]),
				name:         stringValue(item["name"]),
				argumentsRaw: stringValue(item["arguments"]),
				outIndex:     outIdx,
				hasOutIndex:  hasOutIdx,
			}
			state.registerTool(pt)
		}
	case "response.reasoning_summary_text.delta":
		delta := stringValue(event["delta"])
		state.reasoningBuf.WriteString(delta)
		if emit != nil {
			if err := emit(model.StreamEvent{ReasoningDelta: delta}); err != nil {
				return err
			}
		}
	case "response.reasoning_summary_part.done":
		state.reasoningBuf.WriteString("\n\n")
		if emit != nil {
			if err := emit(model.StreamEvent{ReasoningDelta: "\n\n"}); err != nil {
				return err
			}
		}
	case "response.output_text.delta", "response.refusal.delta":
		delta := stringValue(event["delta"])
		state.textBuf.WriteString(delta)
		if emit != nil {
			if err := emit(model.StreamEvent{TextDelta: delta}); err != nil {
				return err
			}
		}
	case "response.function_call_arguments.delta":
		pt, err := state.lookupTool(event, nil)
		if err != nil {
			return err
		}
		if pt == nil {
			itemID := stringValue(event["item_id"])
			outIdx, hasOutIdx := intValue(event["output_index"])
			if itemID != "" || hasOutIdx {
				pt = &partialToolCall{
					id:          itemID,
					outIndex:    outIdx,
					hasOutIndex: hasOutIdx,
				}
				state.registerTool(pt)
			}
		}
		if pt != nil {
			pt.argumentsRaw += stringValue(event["delta"])
		}
	case "response.function_call_arguments.done":
		pt, err := state.lookupTool(event, nil)
		if err != nil {
			return err
		}
		if pt != nil {
			if arguments := stringValue(event["arguments"]); arguments != "" {
				pt.argumentsRaw = arguments
			}
		}
	case "response.output_item.done":
		item, _ := event["item"].(map[string]any)
		itemType, _ := item["type"].(string)
		switch itemType {
		case "message":
			text := joinedOutputText(item)
			if text != "" {
				state.sawMessageItem = true
				state.response.Message.Parts = append(state.response.Message.Parts, model.Part{Text: text})
			}
		case "function_call":
			pt, err := state.lookupTool(event, item)
			if err != nil {
				return err
			}
			call, err := partialToolFromItem(item, pt)
			state.removeTool(pt)
			if err != nil {
				return err
			}
			state.response.Message.Parts = append(state.response.Message.Parts, model.Part{ToolCall: &call})
			state.response.ToolCalls = append(state.response.ToolCalls, call)
		case "reasoning":
			state.currentReasoning = false
		}
	}
	return nil
}

func codexIncompleteReason(event map[string]any) string {
	resp, _ := event["response"].(map[string]any)
	if resp == nil {
		return ""
	}
	if details, _ := resp["incomplete_details"].(map[string]any); details != nil {
		if reason := strings.TrimSpace(stringValue(details["reason"])); reason != "" {
			return reason
		}
	}
	return ""
}

func extractCodexUsage(raw any) *model.Usage {
	usageMap, _ := raw.(map[string]any)
	if len(usageMap) == 0 {
		return nil
	}
	usage := &model.Usage{}
	if v, ok := intValue(usageMap["input_tokens"]); ok {
		usage.InputTokens = v
	}
	if v, ok := intValue(usageMap["output_tokens"]); ok {
		usage.OutputTokens = v
	}
	if details, _ := usageMap["input_tokens_details"].(map[string]any); details != nil {
		if v, ok := intValue(details["cached_tokens"]); ok {
			usage.CachedInputTokens = v
		}
	}
	if details, _ := usageMap["output_tokens_details"].(map[string]any); details != nil {
		if v, ok := intValue(details["reasoning_tokens"]); ok {
			usage.ReasoningTokens = v
		}
	}
	return usage
}

func intValue(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	default:
		return 0, false
	}
}

func codexErrorMessage(event map[string]any) string {
	for _, value := range []any{event["message"], event["error"], event["response"]} {
		if message := nestedErrorMessage(value); message != "" {
			return message
		}
	}
	data, err := json.Marshal(event)
	if err == nil && len(data) > 0 {
		return string(data)
	}
	return "unknown error"
}

func nestedErrorMessage(value any) string {
	switch value := value.(type) {
	case string:
		return strings.TrimSpace(value)
	case map[string]any:
		for _, key := range []string{"message", "detail", "error", "code", "type"} {
			if message := nestedErrorMessage(value[key]); message != "" {
				return message
			}
		}
	}
	return ""
}

func partialToolFromItem(item map[string]any, current *partialToolCall) (tool.Call, error) {
	call := tool.Call{
		ID:   stringValue(item["call_id"]),
		Name: stringValue(item["name"]),
		Args: map[string]any{},
	}
	raw := stringValue(item["arguments"])
	if current != nil {
		if call.ID == "" {
			call.ID = current.callID
		}
		if call.Name == "" {
			call.Name = current.name
		}
		if raw == "" {
			raw = current.argumentsRaw
		}
	}
	if strings.TrimSpace(call.Name) == "" {
		return tool.Call{}, errors.New("codex function_call missing tool name")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		var args map[string]any
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return tool.Call{}, fmt.Errorf("decode codex tool %q arguments: %w", call.Name, err)
		}
		if args == nil {
			return tool.Call{}, fmt.Errorf("decode codex tool %q arguments: expected JSON object", call.Name)
		}
		call.Args = args
	}
	return call, nil
}

func joinedOutputText(item map[string]any) string {
	content, _ := item["content"].([]any)
	var out strings.Builder
	for _, raw := range content {
		part, _ := raw.(map[string]any)
		partType, _ := part["type"].(string)
		switch partType {
		case "output_text":
			out.WriteString(stringValue(part["text"]))
		case "refusal":
			out.WriteString(stringValue(part["refusal"]))
		}
	}
	return out.String()
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

func fallbackModel(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return "gpt-5.4"
}

func parseModelID(id string) (string, *responseReasoningOpts) {
	if id == "" {
		return "", nil
	}

	efforts := []string{"minimal", "low", "medium", "high", "xhigh"}
	for _, effort := range efforts {
		suffix := "-" + effort + "-reasoning"
		if strings.Contains(id, suffix) {
			return strings.ReplaceAll(id, suffix, ""), &responseReasoningOpts{
				Effort:  effort,
				Summary: "auto",
			}
		}
	}

	return id, nil
}

func errorsNew(message string) error {
	return fmt.Errorf("%s", message)
}

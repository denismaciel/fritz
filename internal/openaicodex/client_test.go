package openaicodex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fritz/internal/model"
	"fritz/internal/provider"
	"fritz/internal/tool"
)

func TestClientSendsCodexHeadersAndBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer token-123" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := r.Header.Get("chatgpt-account-id"); got != "acct_123" {
			t.Fatalf("chatgpt-account-id = %q", got)
		}
		if got := r.Header.Get("OpenAI-Beta"); got != "responses=experimental" {
			t.Fatalf("OpenAI-Beta = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		if body["model"] != "gpt-5.4" {
			t.Fatalf("model = %#v", body["model"])
		}
		if body["instructions"] != "sys" {
			t.Fatalf("instructions = %#v", body["instructions"])
		}
		if body["service_tier"] != "priority" {
			t.Fatalf("service_tier = %#v", body["service_tier"])
		}
		input, _ := body["input"].([]any)
		if len(input) != 1 {
			t.Fatalf("input = %#v", body["input"])
		}
		firstInput, _ := input[0].(map[string]any)
		content, _ := firstInput["content"].([]any)
		if len(content) != 2 {
			t.Fatalf("content = %#v", firstInput["content"])
		}
		secondContent, _ := content[1].(map[string]any)
		if secondContent["type"] != "input_image" {
			t.Fatalf("content[1] = %#v", secondContent)
		}
		tools, _ := body["tools"].([]any)
		if len(tools) != 1 {
			t.Fatalf("tools = %#v", body["tools"])
		}
		firstTool, _ := tools[0].(map[string]any)
		params, _ := firstTool["parameters"].(map[string]any)
		if _, ok := params["properties"]; !ok {
			t.Fatalf("parameters missing properties: %#v", params)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer server.Close()

	client := NewClient(func(context.Context) (provider.RequestAuth, error) {
		return provider.RequestAuth{
			BearerToken: "token-123",
			AccountID:   "acct_123",
			Headers: map[string]string{
				"originator": "fritz",
			},
		}, nil
	}, WithEndpoint(server.URL+"/backend-api"), WithModel("gpt-5.4"), WithHTTPClient(server.Client()))

	resp, err := client.Generate(context.Background(), model.Request{
		SystemPrompt: "sys",
		Messages: []model.Message{model.MessageWithImages(model.UserRole, "hi", []tool.ContentPart{
			tool.ImagePart("image/png", "Zm9v"),
		})},
		Tools: []tool.Definition{{
			Name:        "read",
			Description: "Read file",
			Parameters: tool.Parameters{
				Type:       "object",
				Properties: map[string]tool.Property{},
			},
		}},
	})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q", resp.Text)
	}
}

func TestDecodeSSEBuildsResponse(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","item":{"type":"reasoning"}}`,
		"",
		`data: {"type":"response.reasoning_summary_text.delta","delta":"think"}`,
		"",
		`data: {"type":"response.reasoning_summary_part.done"}`,
		"",
		`data: {"type":"response.output_item.added","item":{"type":"message"}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"hel"}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"lo"}`,
		"",
		`data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"hello"}]}}`,
		"",
		`data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_call_1","call_id":"call-1","name":"read","arguments":"{\"path\":\"REA"}}`,
		"",
		`data: {"type":"response.function_call_arguments.delta","delta":"DME.md\"}"}`,
		"",
		`data: {"type":"response.output_item.done","item":{"type":"function_call","id":"fc_call_1","call_id":"call-1","name":"read"}}`,
		"",
		`data: {"type":"response.completed","response":{"status":"completed"}}`,
		"",
	}, "\n")

	var gotText strings.Builder
	var gotReasoning strings.Builder
	resp, err := decodeSSE(strings.NewReader(body), func(event model.StreamEvent) error {
		gotText.WriteString(event.TextDelta)
		gotReasoning.WriteString(event.ReasoningDelta)
		return nil
	})
	if err != nil {
		t.Fatalf("decodeSSE() error = %v", err)
	}
	if gotText.String() != "hello" {
		t.Fatalf("TextDelta = %q", gotText.String())
	}
	if !strings.Contains(gotReasoning.String(), "think") {
		t.Fatalf("ReasoningDelta = %q", gotReasoning.String())
	}
	if resp.Text != "hello" {
		t.Fatalf("resp.Text = %q", resp.Text)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read" || resp.ToolCalls[0].Args["path"] != "README.md" {
		t.Fatalf("ToolCalls = %#v", resp.ToolCalls)
	}
	if resp.Message.ReasoningText() == "" {
		t.Fatalf("ReasoningText() = %q", resp.Message.ReasoningText())
	}
}

func TestDecodeSSEReturnsNestedCodexError(t *testing.T) {
	body := "data: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"message\":\"internal failure\"}}\n\n"

	_, err := decodeSSE(strings.NewReader(body), nil)
	if err == nil || err.Error() != "codex error: internal failure" {
		t.Fatalf("decodeSSE() error = %v", err)
	}
}

func TestNewClientUsesBoundedStreamingHTTPClient(t *testing.T) {
	client := NewClient(func(context.Context) (provider.RequestAuth, error) {
		return provider.RequestAuth{}, nil
	})
	if client.httpClient == nil {
		t.Fatal("httpClient is nil")
	}
	if client.httpClient == http.DefaultClient {
		t.Fatal("httpClient must not be http.DefaultClient")
	}
	if client.httpClient.CheckRedirect == nil {
		t.Fatal("expected CheckRedirect to be configured")
	}
}

func TestClientHTTPErrorIncludesStatusCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewClient(func(context.Context) (provider.RequestAuth, error) {
		return provider.RequestAuth{BearerToken: "tok", AccountID: "acct"}, nil
	}, WithEndpoint(server.URL), WithHTTPClient(server.Client()))

	_, err := client.Generate(context.Background(), model.Request{
		Messages: []model.Message{model.TextMessage(model.UserRole, "hi")},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "429 Too Many Requests") || !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Fatalf("error = %v, want HTTP status and body", err)
	}
}

func TestBuildToolOutputPreservesReadToolImageAndMultipleImagesAndError(t *testing.T) {
	// BUG-26 repro: read a real PNG via tool.NewReadTool and pass result to buildToolOutput.
	dir := t.TempDir()
	// Minimal valid PNG signature + header bytes recognized by detectSupportedImageMimeType.
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	imgPath := filepath.Join(dir, "sample.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	readTool := tool.NewReadTool(dir, 0)
	res, err := readTool.Run(context.Background(), tool.Call{
		ID:   "call-img",
		Name: "read",
		Args: map[string]any{"path": "sample.png"},
	})
	if err != nil {
		t.Fatalf("readTool.Run() error = %v", err)
	}

	output := buildToolOutput(res)
	items, ok := output.([]map[string]any)
	if !ok {
		t.Fatalf("buildToolOutput(read PNG) = %T (%#v), want []map[string]any", output, output)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2: %#v", len(items), items)
	}
	if items[0]["type"] != "input_text" || !strings.Contains(items[0]["text"].(string), "image/png") {
		t.Fatalf("items[0] = %#v", items[0])
	}
	if items[1]["type"] != "input_image" || !strings.HasPrefix(items[1]["image_url"].(string), "data:image/png;base64,") {
		t.Fatalf("items[1] = %#v", items[1])
	}

	// Multiple images + IsError preserved.
	multi := buildToolOutput(tool.Result{
		CallID:  "call-multi",
		Name:    "inspect",
		IsError: true,
		Parts: []tool.ContentPart{
			tool.TextPart("partial capture"),
			tool.ImagePart("image/png", "Zm9v"),
			tool.ImagePart("image/jpeg", "YmFy"),
		},
	})
	multiItems, ok := multi.([]map[string]any)
	if !ok || len(multiItems) != 3 {
		t.Fatalf("multi output = %#v", multi)
	}
	if !strings.HasPrefix(multiItems[0]["text"].(string), "Error: ") {
		t.Fatalf("expected error prefix in multiItems[0]: %#v", multiItems[0])
	}
	if multiItems[1]["type"] != "input_image" || multiItems[2]["type"] != "input_image" {
		t.Fatalf("expected two input_image entries: %#v", multiItems)
	}

	// Text-only error result preserves IsError.
	errText := buildToolOutput(tool.Result{
		CallID:  "call-err",
		Name:    "bash",
		IsError: true,
		Parts:   []tool.ContentPart{tool.TextPart("exit status 1")},
	})
	if s, ok := errText.(string); !ok || !strings.HasPrefix(s, "Error: ") {
		t.Fatalf("errText = %#v, want Error: prefix", errText)
	}
}

func TestBuildInputPreservesAssistantTextOrderAndSerializesNilArgsAsEmptyObject(t *testing.T) {
	// BUG-55 repro: assistant preamble text before function_call + nil Args.
	input := buildInput([]model.Message{
		{
			Role: model.ModelRole,
			Parts: []model.Part{
				{Text: "Checking the directory first."},
				{ToolCall: &tool.Call{ID: "c1", Name: "ls", Args: nil}},
			},
		},
	})

	if len(input) != 2 {
		t.Fatalf("len(input) = %d, want 2: %#v", len(input), input)
	}
	first, _ := input[0].(map[string]any)
	second, _ := input[1].(map[string]any)
	if first["type"] != "message" || first["role"] != "assistant" {
		t.Fatalf("input[0] = %#v, want assistant message BEFORE function_call", first)
	}
	if second["type"] != "function_call" || second["name"] != "ls" {
		t.Fatalf("input[1] = %#v, want function_call AFTER assistant message", second)
	}
	if second["arguments"] != "{}" {
		t.Fatalf("arguments = %q, want {}", second["arguments"])
	}
}

func TestDecodeSSEInterleavedParallelToolCalls(t *testing.T) {
	// BUG-27 repro: interleaved parallel tool calls keyed by item_id and output_index.
	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call-1","name":"read","arguments":""}}`,
		"",
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_2","call_id":"call-2","name":"grep","arguments":""}}`,
		"",
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"path\":"}`,
		"",
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":1,"delta":"{\"pattern\":"}`,
		"",
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"README.md\"}"}`,
		"",
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":1,"delta":"\"BUG-27\"}"}`,
		"",
		`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_2","call_id":"call-2","name":"grep"}}`,
		"",
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call-1","name":"read"}}`,
		"",
		`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":40},"output_tokens":55,"output_tokens_details":{"reasoning_tokens":15}}}}`,
		"",
	}, "\n")

	resp, err := decodeSSE(strings.NewReader(body), nil)
	if err != nil {
		t.Fatalf("decodeSSE() error = %v", err)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2: %#v", len(resp.ToolCalls), resp.ToolCalls)
	}
	byID := map[string]tool.Call{}
	for _, tc := range resp.ToolCalls {
		byID[tc.ID] = tc
	}
	if byID["call-1"].Name != "read" || byID["call-1"].Args["path"] != "README.md" {
		t.Fatalf("call-1 = %#v", byID["call-1"])
	}
	if byID["call-2"].Name != "grep" || byID["call-2"].Args["pattern"] != "BUG-27" {
		t.Fatalf("call-2 = %#v", byID["call-2"])
	}
	if resp.Usage == nil {
		t.Fatal("expected Usage to be populated")
	}
	if resp.Usage.InputTokens != 120 || resp.Usage.OutputTokens != 55 || resp.Usage.ReasoningTokens != 15 || resp.Usage.CachedInputTokens != 40 {
		t.Fatalf("Usage = %#v", resp.Usage)
	}
}

func TestDecodeSSERejectsMalformedToolJSON(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call-1","name":"read","arguments":"{\"path\":"}}`,
		"",
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call-1","name":"read"}}`,
		"",
		`data: {"type":"response.completed","response":{"status":"completed"}}`,
		"",
	}, "\n")

	if _, err := decodeSSE(strings.NewReader(body), nil); err == nil {
		t.Fatal("expected error for malformed tool JSON")
	}
}

func TestDecodeSSERejectsTruncatedStreamWithoutCompletion(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","item":{"type":"message"}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"partial text"}`,
		"",
	}, "\n")

	if _, err := decodeSSE(strings.NewReader(body), nil); err == nil {
		t.Fatal("expected error for truncated SSE stream without response.completed")
	}
}

func TestDecodeSSERejectsIncompleteResponseEvent(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"partial"}`,
		"",
		`data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`,
		"",
	}, "\n")

	_, err := decodeSSE(strings.NewReader(body), nil)
	if err == nil || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("decodeSSE() error = %v, want incomplete reason", err)
	}
}

func TestDecodeSSERejectsUnfinishedToolCallAtCompletion(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call-1","name":"read","arguments":"{\"path\":\"a\"}"}}`,
		"",
		`data: {"type":"response.completed","response":{"status":"completed"}}`,
		"",
	}, "\n")

	if _, err := decodeSSE(strings.NewReader(body), nil); err == nil {
		t.Fatal("expected error for unfinished tool call")
	}
}

package httpapi

import (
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
	"time"

	"fritz/internal/httpx"
	"fritz/internal/observe"
	"fritz/internal/protocol/sse"
	"fritz/internal/redact"
)

const maxJSONResponseBytes int64 = 16 << 20 // 16 MiB

var (
	defaultHTTPClient      = httpx.NewClient(httpx.DefaultTimeout)
	defaultStreamingClient = httpx.NewStreamingClient(httpx.DefaultHeaderTimeout)
)

type RunSummary struct {
	RunID       string
	SessionPath string
}

type RunsResponse struct {
	Runs []observe.RunInfo `json:"runs"`
}

func NewUnixSocketClient(socketPath string) *http.Client {
	dialer := &net.Dialer{
		Timeout:   httpx.DefaultDialTimeout,
		KeepAlive: 30 * time.Second,
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socketPath)
			},
			IdleConnTimeout: 90 * time.Second,
		},
		CheckRedirect: httpx.CheckRedirect,
	}
}

func streamRun(ctx context.Context, client *http.Client, baseURL string, req RunRequest, emit func(sseEvent map[string]any) error) error {
	if client == nil {
		client = defaultStreamingClient
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/runs", bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server error: %s", httpx.ReadErrorSnippet(resp.Body, httpx.DefaultErrorBodyLimit))
	}
	return sse.Read(resp.Body, func(event sse.Event) error {
		if event.Data == "[DONE]" {
			return nil
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		return emit(payload)
	})
}

func StreamRunPayloads(ctx context.Context, client *http.Client, baseURL string, req RunRequest, emit func(map[string]any) error) error {
	return streamRun(ctx, client, baseURL, req, emit)
}

func GetGatewaySession(ctx context.Context, client *http.Client, baseURL string, key string) (GatewaySessionResponse, error) {
	if client == nil {
		client = defaultHTTPClient
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/gateway/session?key="+url.QueryEscape(key), nil)
	if err != nil {
		return GatewaySessionResponse{}, err
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return GatewaySessionResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GatewaySessionResponse{}, fmt.Errorf("server error: %s", httpx.ReadErrorSnippet(resp.Body, httpx.DefaultErrorBodyLimit))
	}
	data, err := httpx.ReadAllLimited(resp.Body, maxJSONResponseBytes)
	if err != nil {
		return GatewaySessionResponse{}, err
	}
	var out GatewaySessionResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return GatewaySessionResponse{}, err
	}
	return out, nil
}

func ListRuns(ctx context.Context, client *http.Client, baseURL string) ([]observe.RunInfo, error) {
	if client == nil {
		client = defaultHTTPClient
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/runs", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server error: %s", httpx.ReadErrorSnippet(resp.Body, httpx.DefaultErrorBodyLimit))
	}
	data, err := httpx.ReadAllLimited(resp.Body, maxJSONResponseBytes)
	if err != nil {
		return nil, err
	}
	var out RunsResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out.Runs, nil
}

func AttachRun(ctx context.Context, client *http.Client, baseURL string, runID string, out io.Writer) error {
	if client == nil {
		client = defaultStreamingClient
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return errors.New("missing run id")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/runs/"+url.PathEscape(runID)+"/events", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server error: %s", httpx.ReadErrorSnippet(resp.Body, httpx.DefaultErrorBodyLimit))
	}
	return renderAGUIStream(resp.Body, out)
}

func RenderAGUIRun(ctx context.Context, client *http.Client, baseURL string, req RunRequest, out io.Writer) (RunSummary, error) {
	var summary RunSummary
	err := streamRun(ctx, client, baseURL, req, func(payload map[string]any) error {
		switch payload["type"] {
		case "RUN_STARTED":
			summary.RunID, _ = payload["runId"].(string)
			summary.SessionPath, _ = payload["sessionPath"].(string)
		case "TEXT_MESSAGE_CONTENT":
			if delta, ok := payload["delta"].(string); ok {
				if _, err := io.WriteString(out, redact.String(delta)); err != nil {
					return err
				}
			}
		case "TEXT_MESSAGE_END":
			if _, err := io.WriteString(out, "\n"); err != nil {
				return err
			}
		case "TOOL_CALL_START":
			name, _ := payload["toolName"].(string)
			if _, err := fmt.Fprintf(out, "[tool] %s\n", name); err != nil {
				return err
			}
		case "RUN_ERROR":
			message, _ := payload["message"].(string)
			return errors.New(redact.String(message))
		}
		return nil
	})
	return summary, err
}

func renderAGUIStream(in io.Reader, out io.Writer) error {
	toolNames := map[string]string{}
	return sse.Read(in, func(event sse.Event) error {
		if event.Data == "[DONE]" {
			return nil
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(event.Data), &payload); err != nil {
			return err
		}
		return renderAGUIPayload(payload, toolNames, out)
	})
}

func renderAGUIPayload(payload map[string]any, toolNames map[string]string, out io.Writer) error {
	switch payload["type"] {
	case "TEXT_MESSAGE_CONTENT":
		if delta, ok := payload["delta"].(string); ok {
			_, err := io.WriteString(out, redact.String(delta))
			return err
		}
	case "TEXT_MESSAGE_END":
		_, err := io.WriteString(out, "\n")
		return err
	case "REASONING_MESSAGE_CONTENT":
		if delta, ok := payload["delta"].(string); ok {
			_, err := fmt.Fprintf(out, "[thinking] %s\n", redact.String(delta))
			return err
		}
	case "TOOL_CALL_START":
		name, _ := payload["toolName"].(string)
		if callID, ok := payload["toolCallId"].(string); ok && callID != "" && toolNames != nil {
			toolNames[callID] = name
		}
		_, err := fmt.Fprintf(out, "[tool] %s\n", name)
		return err
	case "TOOL_CALL_ARGS":
		if args, ok := payload["args"]; ok && args != nil {
			toolName := ""
			if callID, ok := payload["toolCallId"].(string); ok && toolNames != nil {
				toolName = toolNames[callID]
			}
			var scrubbed any
			if argsMap, ok := args.(map[string]any); ok {
				scrubbed = redact.ToolArgs(toolName, argsMap)
			} else {
				scrubbed = redact.Default().ScrubValue(args)
			}
			_, err := fmt.Fprintf(out, "[args] %v\n", scrubbed)
			return err
		}
	case "RUN_ERROR":
		message, _ := payload["message"].(string)
		return errors.New(redact.String(message))
	}
	return nil
}

func CancelRun(ctx context.Context, client *http.Client, baseURL string, runID string) error {
	if client == nil {
		client = defaultHTTPClient
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return errors.New("missing run id")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/runs/"+url.PathEscape(runID)+"/cancel", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server error: %s", httpx.ReadErrorSnippet(resp.Body, httpx.DefaultErrorBodyLimit))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

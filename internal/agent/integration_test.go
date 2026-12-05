package agent_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fritz/internal/agent"
	"fritz/internal/config"
	"fritz/internal/model"
	"fritz/internal/protocol/agui"
	"fritz/internal/redact"
	"fritz/internal/terminalui"
	"fritz/internal/tool"
)

func TestRepro_BUG_37_AGUIAndTUIBoundaries(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Env: config.Source{
			GeminiAPIKey: "test-key",
			Session:      config.SessionConfigSource{Dir: dir},
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	var call int
	service := agent.NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return model.StreamGenerateFunc(func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
			call++
			if call == 1 {
				_ = emit(model.StreamEvent{TextDelta: "checking..."})
				c := tool.Call{ID: "call-1", Name: "read", Args: map[string]any{"path": "README.md"}}
				return model.Response{
					Message: model.Message{
						Role: model.ModelRole,
						Parts: []model.Part{
							{Text: "checking..."},
							{ToolCall: &c},
						},
					},
					Text:      "checking...",
					ToolCalls: []tool.Call{c},
				}, nil
			}
			_ = emit(model.StreamEvent{TextDelta: "done"})
			return model.Response{
				Message: model.TextMessage(model.ModelRole, "done"),
				Text:    "done",
			}, nil
		})
	}, func(config.Runtime) *tool.Registry {
		reg := tool.NewRegistry()
		reg.Register(tool.NewReadTool(dir, 1024))
		return reg
	})

	rt, err := service.NewRuntime(context.Background(), agent.RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}
	handle, err := rt.Submit(context.Background(), agent.RunRequest{Prompt: "check README"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	var events []agent.Event
	for ev := range handle.Events {
		events = append(events, ev)
	}
	if res := <-handle.Done; res.Err != nil {
		t.Fatalf("result.Err = %v", res.Err)
	}

	// Verify AG-UI closes TEXT_MESSAGE_END before TOOL_CALL_START and uses distinct messageIds.
	enc := agui.NewEncoder()
	var aguiTypes []string
	var startMsgIDs []string
	for _, ev := range events {
		for _, payload := range enc.Encode(ev) {
			typ := payload["type"].(string)
			aguiTypes = append(aguiTypes, typ)
			if typ == "TEXT_MESSAGE_START" {
				startMsgIDs = append(startMsgIDs, payload["messageId"].(string))
			}
		}
	}
	if len(startMsgIDs) != 2 || startMsgIDs[0] == startMsgIDs[1] {
		t.Fatalf("expected 2 distinct TEXT_MESSAGE_START messageIds, got %#v", startMsgIDs)
	}
	firstEnd := -1
	firstToolStart := -1
	for i, typ := range aguiTypes {
		if typ == "TEXT_MESSAGE_END" && firstEnd < 0 {
			firstEnd = i
		}
		if typ == "TOOL_CALL_START" && firstToolStart < 0 {
			firstToolStart = i
		}
	}
	if firstEnd < 0 || firstToolStart < 0 || firstEnd > firstToolStart {
		t.Fatalf("TEXT_MESSAGE_END must precede TOOL_CALL_START; got %#v", aguiTypes)
	}

	// Verify TUI keeps chronological ordering: assistant("checking..."), tool, assistant("done").
	ui := terminalui.NewState()
	for _, ev := range events {
		ui = ui.Apply(ev)
	}
	if len(ui.Items) != 3 {
		t.Fatalf("TUI items = %#v, want 3 items", ui.Items)
	}
	if ui.Items[0].Kind != terminalui.ItemAssistant || ui.Items[0].Text != "checking..." || !ui.Items[0].Done {
		t.Fatalf("item[0] = %#v", ui.Items[0])
	}
	if ui.Items[1].Kind != terminalui.ItemTool {
		t.Fatalf("item[1] = %#v", ui.Items[1])
	}
	if ui.Items[2].Kind != terminalui.ItemAssistant || ui.Items[2].Text != "done" || !ui.Items[2].Done {
		t.Fatalf("item[2] = %#v", ui.Items[2])
	}
}

func TestRepro_BUG_30_AGUISecretRedaction(t *testing.T) {
	redact.Default().Reset()
	t.Cleanup(func() { redact.Default().Reset() })

	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Env: config.Source{
			GeminiAPIKey: "test-key",
			Session:      config.SessionConfigSource{Dir: dir},
		},
	})

	const secretVal = "SUPER_SECRET_AGUI_555123"
	var step int
	service := agent.NewService(dir, cfg, func(_ config.Runtime) model.Client {
		return model.StreamGenerateFunc(func(_ context.Context, _ model.Request, emit func(model.StreamEvent) error) (model.Response, error) {
			step++
			if step == 1 {
				c := tool.Call{ID: "call-1", Name: "secret_set", Args: map[string]any{"name": "svc.key", "value": secretVal}}
				return model.Response{
					Message:   model.Message{Role: model.ModelRole, Parts: []model.Part{{ToolCall: &c}}},
					ToolCalls: []tool.Call{c},
				}, nil
			}
			_ = emit(model.StreamEvent{TextDelta: "Done saving " + secretVal})
			return model.Response{
				Message: model.TextMessage(model.ModelRole, "Done saving "+secretVal),
				Text:    "Done saving " + secretVal,
			}, nil
		})
	}, func(config.Runtime) *tool.Registry {
		reg := tool.NewRegistry()
		reg.Register(tool.NewSecretSetTool(dir))
		return reg
	})

	rt, err := service.NewRuntime(context.Background(), agent.RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}
	handle, err := rt.Submit(context.Background(), agent.RunRequest{Prompt: "save secret"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}

	enc := agui.NewEncoder()
	for ev := range handle.Events {
		for _, payload := range enc.Encode(ev) {
			raw, _ := json.Marshal(payload)
			if strings.Contains(string(raw), secretVal) {
				t.Fatalf("AG-UI event leaked secret: %s", string(raw))
			}
		}
	}
	if res := <-handle.Done; res.Err != nil {
		t.Fatalf("result.Err = %v", res.Err)
	}
}

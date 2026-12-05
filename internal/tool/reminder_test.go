package tool

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fritz/internal/config"
)

func TestReminderToolsUseCurrentSessionPath(t *testing.T) {
	cwd := t.TempDir()
	registry := NewRegistry()
	registry.Register(NewReminderSetToolWithNow(cwd, func() time.Time {
		return time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)
	}))
	registry.Register(NewReminderListTool(cwd))
	registry.Register(NewReminderDeleteTool(cwd))

	ctx := WithRunContext(context.Background(), RunContext{
		SessionPath: "/tmp/current-session.jsonl",
	})
	setResult, err := registry.Run(ctx, Call{
		ID:   "1",
		Name: "reminder_set",
		Args: map[string]any{
			"when": "2h",
			"text": "send the invoice",
		},
	})
	if err != nil {
		t.Fatalf("reminder_set error = %v", err)
	}
	if !strings.Contains(setResult.Text(), "Reminder") {
		t.Fatalf("setResult = %q", setResult.Text())
	}

	listResult, err := registry.Run(context.Background(), Call{
		ID:   "2",
		Name: "reminder_list",
		Args: map[string]any{},
	})
	if err != nil {
		t.Fatalf("reminder_list error = %v", err)
	}
	if !strings.Contains(listResult.Text(), "send the invoice") || !strings.Contains(listResult.Text(), "/tmp/current-session.jsonl") {
		t.Fatalf("listResult = %q", listResult.Text())
	}
}

func TestReminderToolsForConfigRespectCustomSessionDir(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(cwd, "xdg-state"))

	customSessionDir := filepath.Join(cwd, "custom-state", "sessions")
	src := config.DefaultSource()
	src.Session.Dir = customSessionDir
	cfg := config.Resolve(config.Sources{Defaults: src})

	wantPath := filepath.Join(cwd, "custom-state", "gateway", "reminders", "reminders.json")
	if got := ResolveReminderPath(cwd, cfg.Session.Dir); got != wantPath {
		t.Fatalf("ResolveReminderPath(custom) = %q, want %q", got, wantPath)
	}
	relPath := ResolveReminderPath(cwd, filepath.Join("rel-state", "sessions"))
	wantRel := filepath.Join(cwd, "rel-state", "gateway", "reminders", "reminders.json")
	if relPath != wantRel {
		t.Fatalf("ResolveReminderPath(relative) = %q, want %q", relPath, wantRel)
	}

	now := func() time.Time { return time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC) }
	registry := NewRegistry()
	registry.Register(NewReminderSetToolForConfigWithNow(cwd, cfg, now))
	registry.Register(NewReminderListToolForConfig(cwd, cfg))
	registry.Register(NewReminderDeleteToolForConfig(cwd, cfg))

	ctx := WithRunContext(context.Background(), RunContext{
		SessionPath: filepath.Join(customSessionDir, "s1.jsonl"),
	})
	setResult, err := registry.Run(ctx, Call{
		ID:   "1",
		Name: "reminder_set",
		Args: map[string]any{
			"when": "30m",
			"text": "custom dir reminder",
		},
	})
	if err != nil {
		t.Fatalf("reminder_set error = %v", err)
	}
	if !strings.Contains(setResult.Text(), "Reminder") {
		t.Fatalf("setResult = %q", setResult.Text())
	}

	// Default-path list tool should NOT see custom-dir reminders; custom-dir list tool MUST see them.
	defaultList, err := NewReminderListTool(cwd).Run(context.Background(), Call{ID: "2", Name: "reminder_list"})
	if err != nil {
		t.Fatalf("default reminder_list error = %v", err)
	}
	if strings.Contains(defaultList.Text(), "custom dir reminder") {
		t.Fatalf("default store unexpectedly contains custom dir reminder: %q", defaultList.Text())
	}

	customList, err := registry.Run(context.Background(), Call{ID: "3", Name: "reminder_list"})
	if err != nil {
		t.Fatalf("custom reminder_list error = %v", err)
	}
	if !strings.Contains(customList.Text(), "custom dir reminder") {
		t.Fatalf("customList = %q", customList.Text())
	}

	// Verify AtPath constructors read/delete from the exact same store.
	atPathList, err := NewReminderListToolAtPath(wantPath).Run(context.Background(), Call{ID: "4", Name: "reminder_list"})
	if err != nil {
		t.Fatalf("atPath reminder_list error = %v", err)
	}
	if !strings.Contains(atPathList.Text(), "custom dir reminder") {
		t.Fatalf("atPathList = %q", atPathList.Text())
	}
}

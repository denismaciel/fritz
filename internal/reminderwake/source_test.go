package reminderwake

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fritz/internal/config"
	"fritz/internal/heartbeat"
	"fritz/internal/ingress"
	"fritz/internal/reminder"
)

func TestSourceTurnsDueReminderIntoTelegramWake(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)
	paths := ingress.ResolveStatePaths(dir, config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
	}))
	store := reminder.NewStoreAtPath(paths.ReminderPath)
	_, err := store.Set(now, reminder.ReminderInput{
		SessionPath: "/tmp/s1.jsonl",
		When:        now.Add(-time.Minute),
		Text:        "do the thing",
	})
	if err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	state := ingress.SessionMapFile{
		Version: ingress.CurrentStoreVersion,
		Sessions: map[string]string{
			"telegram:dm:7": "/tmp/s1.jsonl",
		},
	}
	if err := ingress.WriteJSONFileAtomic(paths.RoutingSessionMapPath, state); err != nil {
		t.Fatalf("WriteJSONFileAtomic() error = %v", err)
	}

	source := New(paths.ReminderPath, paths.RoutingSessionMapPath)
	wakes, err := source.Due(context.Background(), now)
	if err != nil {
		t.Fatalf("Due() error = %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("wakes = %#v", wakes)
	}
	if wakes[0].Channel != "telegram" || wakes[0].ChatID != "7" || wakes[0].UserID != "7" {
		t.Fatalf("wake = %#v", wakes[0])
	}
}

func TestSourceTurnsDueRemindersIntoSlackFivePartWakes(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)
	paths := ingress.ResolveStatePaths(dir, config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
	}))
	store := reminder.NewStoreAtPath(paths.ReminderPath)

	cases := []struct {
		name         string
		sessionKey   string
		sessionPath  string
		wantChatID   string
		wantThreadTS string
	}{
		{
			name:         "im thread",
			sessionKey:   "slack:im:T1:D1:123.45",
			sessionPath:  filepath.Join(dir, "s-im.jsonl"),
			wantChatID:   "D1",
			wantThreadTS: "123.45",
		},
		{
			name:         "assistant thread",
			sessionKey:   "slack:assistant:T1:D2:456.78",
			sessionPath:  filepath.Join(dir, "s-assistant.jsonl"),
			wantChatID:   "D2",
			wantThreadTS: "456.78",
		},
		{
			name:         "channel thread",
			sessionKey:   "slack:thread:T1:C9:1712345678.000100",
			sessionPath:  filepath.Join(dir, "s-thread.jsonl"),
			wantChatID:   "C9",
			wantThreadTS: "1712345678.000100",
		},
		{
			name:         "im without thread ts fallback",
			sessionKey:   "slack:im:T1:D3:D3",
			sessionPath:  filepath.Join(dir, "s-nothread.jsonl"),
			wantChatID:   "D3",
			wantThreadTS: "",
		},
	}

	sessions := map[string]string{}
	for _, tc := range cases {
		sessions[tc.sessionKey] = tc.sessionPath
		if _, err := store.Set(now, reminder.ReminderInput{
			SessionPath: tc.sessionPath,
			When:        now.Add(-time.Minute),
			Text:        "remind " + tc.name,
		}); err != nil {
			t.Fatalf("Set(%s) error = %v", tc.name, err)
		}
	}
	if err := ingress.WriteJSONFileAtomic(paths.RoutingSessionMapPath, ingress.SessionMapFile{
		Version:  ingress.CurrentStoreVersion,
		Sessions: sessions,
	}); err != nil {
		t.Fatalf("WriteJSONFileAtomic() error = %v", err)
	}

	source := NewForChannel(paths.ReminderPath, paths.RoutingSessionMapPath, "slack")
	wakes, err := source.Due(context.Background(), now)
	if err != nil {
		t.Fatalf("Due() error = %v", err)
	}
	if len(wakes) != len(cases) {
		t.Fatalf("len(wakes) = %d, want %d: %#v", len(wakes), len(cases), wakes)
	}
	byKey := map[string]heartbeat.Wake{}
	for _, w := range wakes {
		byKey[w.TargetKey] = w
	}
	for _, tc := range cases {
		w, ok := byKey[tc.sessionKey]
		if !ok {
			t.Fatalf("missing wake for %q; got %#v", tc.sessionKey, wakes)
		}
		if w.Channel != "slack" || w.ChatID != tc.wantChatID || w.ThreadTS != tc.wantThreadTS {
			t.Fatalf("%s: wake = %#v, want channel=slack chat=%q thread=%q", tc.name, w, tc.wantChatID, tc.wantThreadTS)
		}
		if !strings.Contains(w.Reason, "remind "+tc.name) {
			t.Fatalf("%s: wake.Reason = %q", tc.name, w.Reason)
		}
	}
}

func TestSourceDoesNotClaimWhenSessionMapMissingOrCorruptOrUnmapped(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)
	paths := ingress.ResolveStatePaths(dir, config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
	}))
	store := reminder.NewStoreAtPath(paths.ReminderPath)
	item, err := store.Set(now, reminder.ReminderInput{
		SessionPath: "/tmp/turn1.jsonl",
		When:        now.Add(-time.Minute),
		Text:        "first turn reminder",
	})
	if err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	source := New(paths.ReminderPath, paths.RoutingSessionMapPath)

	// 1. session-map.json does not exist yet: must NOT claim reminder.
	wakes, err := source.Due(context.Background(), now)
	if err != nil {
		t.Fatalf("Due(missing map) error = %v", err)
	}
	if len(wakes) != 0 {
		t.Fatalf("wakes = %#v, want empty", wakes)
	}
	list, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 1 || list[0].TriggeredAt != "" {
		t.Fatalf("reminder was prematurely claimed when map missing: %#v", list)
	}

	// 2. session-map.json is temporarily corrupt: must return error and NOT claim reminder.
	if err := os.MkdirAll(filepath.Dir(paths.RoutingSessionMapPath), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(paths.RoutingSessionMapPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := source.Due(context.Background(), now); err == nil {
		t.Fatal("Due(corrupt map) error = nil, want error")
	}
	list, err = store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 1 || list[0].TriggeredAt != "" {
		t.Fatalf("reminder was prematurely claimed on corrupt map: %#v", list)
	}

	// 3. session-map.json exists with an unparseable key: must NOT claim reminder.
	if err := ingress.WriteJSONFileAtomic(paths.RoutingSessionMapPath, ingress.SessionMapFile{
		Version:  ingress.CurrentStoreVersion,
		Sessions: map[string]string{"badkey": "/tmp/turn1.jsonl"},
	}); err != nil {
		t.Fatalf("WriteJSONFileAtomic() error = %v", err)
	}
	wakes, err = source.Due(context.Background(), now)
	if err != nil {
		t.Fatalf("Due(bad key) error = %v", err)
	}
	if len(wakes) != 0 {
		t.Fatalf("wakes = %#v, want empty", wakes)
	}
	list, err = store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 1 || list[0].TriggeredAt != "" {
		t.Fatalf("reminder was prematurely claimed on invalid key: %#v", list)
	}

	// 4. Once valid mapping appears, reminder IS claimed and delivered.
	if err := ingress.WriteJSONFileAtomic(paths.RoutingSessionMapPath, ingress.SessionMapFile{
		Version:  ingress.CurrentStoreVersion,
		Sessions: map[string]string{"slack:im:T1:D1:123.45": item.SessionPath},
	}); err != nil {
		t.Fatalf("WriteJSONFileAtomic() error = %v", err)
	}
	wakes, err = source.Due(context.Background(), now)
	if err != nil {
		t.Fatalf("Due(mapped) error = %v", err)
	}
	if len(wakes) != 1 || wakes[0].ChatID != "D1" || wakes[0].ThreadTS != "123.45" {
		t.Fatalf("wakes = %#v", wakes)
	}
	list, err = store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 1 || list[0].TriggeredAt == "" {
		t.Fatalf("reminder should now be marked triggered: %#v", list)
	}
}

func TestSourceChannelIsolationConcurrentTelegramAndSlack(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)
	paths := ingress.ResolveStatePaths(dir, config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
	}))
	store := reminder.NewStoreAtPath(paths.ReminderPath)
	if err := ingress.WriteJSONFileAtomic(paths.RoutingSessionMapPath, ingress.SessionMapFile{
		Version: ingress.CurrentStoreVersion,
		Sessions: map[string]string{
			"telegram:dm:42":       "/tmp/tg.jsonl",
			"slack:im:T1:D1:11.22": "/tmp/sl.jsonl",
		},
	}); err != nil {
		t.Fatalf("WriteJSONFileAtomic() error = %v", err)
	}

	for i := 0; i < 4; i++ {
		if _, err := store.Set(now, reminder.ReminderInput{
			SessionPath: "/tmp/tg.jsonl",
			When:        now.Add(-time.Minute),
			Text:        "tg reminder " + string(rune('a'+i)),
		}); err != nil {
			t.Fatalf("Set(tg) error = %v", err)
		}
		if _, err := store.Set(now, reminder.ReminderInput{
			SessionPath: "/tmp/sl.jsonl",
			When:        now.Add(-time.Minute),
			Text:        "sl reminder " + string(rune('a'+i)),
		}); err != nil {
			t.Fatalf("Set(sl) error = %v", err)
		}
	}

	tgSource := NewForChannel(paths.ReminderPath, paths.RoutingSessionMapPath, "telegram")
	// Also exercise context-scoped channel filtering via New(...).
	slSource := New(paths.ReminderPath, paths.RoutingSessionMapPath)

	var wg sync.WaitGroup
	var tgWakes, slWakes []heartbeat.Wake
	var tgErr, slErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		tgWakes, tgErr = tgSource.Due(context.Background(), now)
	}()
	go func() {
		defer wg.Done()
		slWakes, slErr = slSource.Due(heartbeat.ContextWithChannel(context.Background(), "slack"), now)
	}()
	wg.Wait()

	if tgErr != nil || slErr != nil {
		t.Fatalf("Due errors: tg=%v sl=%v", tgErr, slErr)
	}
	if len(tgWakes) != 4 {
		t.Fatalf("tgWakes = %d, want 4: %#v", len(tgWakes), tgWakes)
	}
	if len(slWakes) != 4 {
		t.Fatalf("slWakes = %d, want 4: %#v", len(slWakes), slWakes)
	}
	for _, w := range tgWakes {
		if w.Channel != "telegram" || w.ChatID != "42" {
			t.Fatalf("unexpected tg wake: %#v", w)
		}
	}
	for _, w := range slWakes {
		if w.Channel != "slack" || w.ChatID != "D1" || w.ThreadTS != "11.22" {
			t.Fatalf("unexpected sl wake: %#v", w)
		}
	}
}

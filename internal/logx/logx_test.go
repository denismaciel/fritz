package logx

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestConfigureWritesJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.jsonl")
	closeFn, err := Configure(Config{Path: path, Level: "debug"})
	if err != nil {
		t.Fatalf("Configure() error = %v", err)
	}
	defer func() { _ = closeFn() }()

	logger := Component("test")
	logger.Info().Str("event", "hello").Int("n", 1).Msg("")

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if row["service"] != "fritz" || row["component"] != "test" || row["event"] != "hello" {
		t.Fatalf("row = %#v", row)
	}
}

func TestWithContextOverridesBase(t *testing.T) {
	ctx := WithContext(context.Background(), Component("ctx").With().Str("event", "ctx").Logger())
	logger := FromContext(ctx)
	if logger.GetLevel() != Base().GetLevel() {
		t.Fatalf("logger level = %v", logger.GetLevel())
	}
}

func TestConfigureSequentialCloserDoesNotCloseNewerLogger(t *testing.T) {
	dir := t.TempDir()
	path1 := filepath.Join(dir, "one.jsonl")
	path2 := filepath.Join(dir, "two.jsonl")

	close1, err := Configure(Config{Path: path1, Level: "info"})
	if err != nil {
		t.Fatalf("Configure(1) error = %v", err)
	}
	close2, err := Configure(Config{Path: path2, Level: "info"})
	if err != nil {
		t.Fatalf("Configure(2) error = %v", err)
	}
	defer func() { _ = close2() }()

	if err := close1(); err != nil {
		t.Fatalf("close1() error = %v", err)
	}
	if got := Path(); got != path2 {
		t.Fatalf("Path() after stale close1() = %q, want %q", got, path2)
	}

	logger := Component("after-stale-close")
	logger.Info().Str("event", "still-open").Msg("")

	data, err := os.ReadFile(path2)
	if err != nil {
		t.Fatalf("ReadFile(path2) error = %v", err)
	}
	if !strings.Contains(string(data), `"event":"still-open"`) {
		t.Fatalf("expected log line in %s, got %q", path2, string(data))
	}
}

func TestConfigureAndCloseConcurrentWritesNoRace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "race.jsonl")
	closeFn, err := Configure(Config{Path: path, Level: "debug"})
	if err != nil {
		t.Fatalf("Configure() error = %v", err)
	}

	logger := Component("race")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 50 {
				logger.Info().Int("worker", id).Int("seq", j).Msg("concurrent")
				fresh := Component("fresh")
				fresh.Debug().Int("worker", id).Int("seq", j).Msg("fresh")
			}
		}(i)
	}

	if err := closeFn(); err != nil {
		t.Fatalf("closeFn() error = %v", err)
	}
	// Closing twice must be idempotent.
	if err := closeFn(); err != nil {
		t.Fatalf("second closeFn() error = %v", err)
	}
	wg.Wait()
}

package ingress

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fritz/internal/config"
)

func TestResolveStatePaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
	})
	paths := ResolveStatePaths(dir, cfg)
	if paths.Root != config.DefaultWorkspaceGatewayRoot(dir) {
		t.Fatalf("Root = %q", paths.Root)
	}
	if paths.RoutingSessionMapPath != filepath.Join(config.DefaultWorkspaceGatewayRoot(dir), "routing", "session-map.json") {
		t.Fatalf("RoutingSessionMapPath = %q", paths.RoutingSessionMapPath)
	}
	if paths.TelegramAllowlistPath != filepath.Join(config.DefaultWorkspaceGatewayRoot(dir), "telegram", "allowlist.json") {
		t.Fatalf("TelegramAllowlistPath = %q", paths.TelegramAllowlistPath)
	}
	if paths.BindingsCurrentPath != filepath.Join(config.DefaultWorkspaceGatewayRoot(dir), "bindings", "current.json") {
		t.Fatalf("BindingsCurrentPath = %q", paths.BindingsCurrentPath)
	}
	if paths.HeartbeatStatePath != filepath.Join(config.DefaultWorkspaceGatewayRoot(dir), "heartbeat", "state.json") {
		t.Fatalf("HeartbeatStatePath = %q", paths.HeartbeatStatePath)
	}
}

func TestWriteJSONFileAtomicAndReadJSONFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	want := SessionMapFile{
		Version:  CurrentStoreVersion,
		Sessions: map[string]string{"a": "/tmp/a.jsonl"},
	}
	if err := WriteJSONFileAtomic(path, want); err != nil {
		t.Fatalf("WriteJSONFileAtomic() error = %v", err)
	}
	got, exists, err := ReadJSONFile(path, SessionMapFile{})
	if err != nil {
		t.Fatalf("ReadJSONFile() error = %v", err)
	}
	if !exists {
		t.Fatal("exists = false")
	}
	if got.Version != want.Version || got.Sessions["a"] != want.Sessions["a"] {
		t.Fatalf("got = %#v", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("temp file leaked: %q", entry.Name())
		}
	}
}

func TestEnsureLayoutWritesMetaAndBindings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	cfg := config.Resolve(config.Sources{
		Defaults: config.Source{
			Session: config.SessionConfigSource{
				Dir: filepath.Join(dir, ".fritz", "sessions"),
			},
		},
	})
	paths := ResolveStatePaths(dir, cfg)
	now := time.Date(2026, 4, 3, 12, 0, 0, 0, time.UTC)
	if err := EnsureLayout(paths, now); err != nil {
		t.Fatalf("EnsureLayout() error = %v", err)
	}
	meta, exists, err := ReadJSONFile(paths.MetaPath, MetaFile{})
	if err != nil {
		t.Fatalf("ReadJSONFile(meta) error = %v", err)
	}
	if !exists || meta.Version != CurrentStoreVersion || meta.CreatedAt == "" {
		t.Fatalf("meta = %#v", meta)
	}
	bindings, exists, err := ReadJSONFile(paths.BindingsCurrentPath, BindingsFile{})
	if err != nil {
		t.Fatalf("ReadJSONFile(bindings) error = %v", err)
	}
	if !exists || bindings.Version != CurrentStoreVersion || len(bindings.Bindings) != 0 {
		t.Fatalf("bindings = %#v", bindings)
	}
}

func TestResolveStatePathsUsesCustomSessionDirRoot(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Resolve(config.Sources{
		Defaults: config.Source{
			Session: config.SessionConfigSource{
				Dir: filepath.Join(dir, ".fritz", "sessions"),
			},
		},
	})
	paths := ResolveStatePaths(dir, cfg)
	if paths.Root != filepath.Join(dir, ".fritz", "gateway") {
		t.Fatalf("Root = %q", paths.Root)
	}
}

func TestWriteJSONFileAtomicPermissionsAndTightening(t *testing.T) {
	base := t.TempDir()
	// Case 1: Newly created nested directories should be 0700 and file 0600.
	nestedDir := filepath.Join(base, "gateway", "telegram")
	nestedPath := filepath.Join(nestedDir, "allowlist.json")
	if err := WriteJSONFileAtomic(nestedPath, TelegramAllowlistFile{
		Version: CurrentStoreVersion,
		Users:   []string{"u1"},
	}); err != nil {
		t.Fatalf("WriteJSONFileAtomic(nested) error = %v", err)
	}

	for _, dir := range []string{filepath.Join(base, "gateway"), nestedDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("Stat(%q) error = %v", dir, err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("dir %q mode = %o, want 700", dir, info.Mode().Perm())
		}
	}
	fileInfo, err := os.Stat(nestedPath)
	if err != nil {
		t.Fatalf("Stat(nestedPath) error = %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %o, want 600", fileInfo.Mode().Perm())
	}

	// Case 2: Existing permissive 0755 dir and 0644 file should be tightened.
	existingDir := filepath.Join(base, "legacy")
	existingPath := filepath.Join(existingDir, "state.json")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Chmod(existingDir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	if err := os.WriteFile(existingPath, []byte(`{"version":1}`+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if err := WriteJSONFileAtomic(existingPath, MetaFile{Version: CurrentStoreVersion}); err != nil {
		t.Fatalf("WriteJSONFileAtomic(existing) error = %v", err)
	}

	dirInfo, err := os.Stat(existingDir)
	if err != nil {
		t.Fatalf("Stat(existingDir) error = %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("existingDir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	existingFileInfo, err := os.Stat(existingPath)
	if err != nil {
		t.Fatalf("Stat(existingPath) error = %v", err)
	}
	if existingFileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("existingPath mode = %o, want 600", existingFileInfo.Mode().Perm())
	}
}

func TestWriteJSONFileAtomicConcurrentReadWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "offset.json")

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if err := WriteJSONFileAtomic(path, TelegramOffsetFile{
				Version:    CurrentStoreVersion,
				NextOffset: int64(i + 1),
			}); err != nil {
				errs <- fmt.Errorf("write %d: %w", i, err)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			got, exists, err := ReadJSONFile(path, TelegramOffsetFile{})
			if err != nil {
				errs <- fmt.Errorf("read %d: %w", i, err)
				return
			}
			if exists && got.Version != CurrentStoreVersion {
				errs <- fmt.Errorf("read %d: invalid version %d", i, got.Version)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent error = %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("temp file leaked: %q", entry.Name())
		}
	}
}

func TestUpdateJSONFileConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allowlist.json")
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := UpdateJSONFile(path, TelegramAllowlistFile{Version: CurrentStoreVersion}, func(cur TelegramAllowlistFile, _ bool) (TelegramAllowlistFile, bool, error) {
				if cur.Version == 0 {
					cur.Version = CurrentStoreVersion
				}
				cur.Users = append(cur.Users, fmt.Sprintf("user-%02d", i))
				return cur, true, nil
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("UpdateJSONFile() error = %v", err)
	}

	got, exists, err := ReadJSONFile(path, TelegramAllowlistFile{})
	if err != nil {
		t.Fatalf("ReadJSONFile() error = %v", err)
	}
	if !exists || len(got.Users) != workers {
		t.Fatalf("got = %#v, exists=%t, want %d users", got, exists, workers)
	}
}

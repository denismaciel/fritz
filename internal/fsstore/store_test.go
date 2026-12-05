package fsstore

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWriteFileAtomicPermissionsAndTightening(t *testing.T) {
	base := t.TempDir()

	// Newly created nested dirs should be 0700 and default file perm 0600.
	nestedDir := filepath.Join(base, "a", "b")
	nestedPath := filepath.Join(nestedDir, "state.json")
	if err := WriteFileAtomic(nestedPath, []byte(`{"ok":true}`+"\n"), 0); err != nil {
		t.Fatalf("WriteFileAtomic(nested) error = %v", err)
	}

	for _, dir := range []string{filepath.Join(base, "a"), nestedDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("Stat(%q) error = %v", dir, err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("dir %q mode = %o, want 700", dir, info.Mode().Perm())
		}
	}
	info, err := os.Stat(nestedPath)
	if err != nil {
		t.Fatalf("Stat(nestedPath) error = %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %o, want 600", info.Mode().Perm())
	}

	entries, err := os.ReadDir(nestedDir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("leaked temp file: %q", entry.Name())
		}
	}

	// Pre-existing permissive 0755 dir and 0644 file should be tightened.
	legacyDir := filepath.Join(base, "legacy")
	legacyPath := filepath.Join(legacyDir, "data.json")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Chmod(legacyDir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	if err := os.WriteFile(legacyPath, []byte("old"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if err := WriteFileAtomic(legacyPath, []byte("new"), DefaultFilePerm); err != nil {
		t.Fatalf("WriteFileAtomic(legacy) error = %v", err)
	}

	legacyDirInfo, err := os.Stat(legacyDir)
	if err != nil {
		t.Fatalf("Stat(legacyDir) error = %v", err)
	}
	if legacyDirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("legacyDir mode = %o, want 700", legacyDirInfo.Mode().Perm())
	}
	legacyFileInfo, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatalf("Stat(legacyPath) error = %v", err)
	}
	if legacyFileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("legacyFile mode = %o, want 600", legacyFileInfo.Mode().Perm())
	}
	raw, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(raw) != "new" {
		t.Fatalf("content = %q, want %q", string(raw), "new")
	}
}

func TestWriteFileAtomicCallsFileSyncAndDirSyncInOrder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "item.json")

	origSyncFile := syncFileFn
	origSyncDir := syncDirFn
	t.Cleanup(func() {
		syncFileFn = origSyncFile
		syncDirFn = origSyncDir
	})

	var events []string
	syncFileFn = func(file *os.File) error {
		// Target path must not exist yet when temp file is synced.
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("target file existed before file.Sync(): stat err = %v", err)
		}
		events = append(events, "file_sync")
		return file.Sync()
	}
	syncDirFn = func(syncTarget string) error {
		if syncTarget != dir {
			t.Errorf("syncDir(%q), want %q", syncTarget, dir)
		}
		// Target path must already exist when parent dir is synced.
		if _, err := os.Stat(path); err != nil {
			t.Errorf("target file missing during dir.Sync(): %v", err)
		}
		events = append(events, "dir_sync")
		return syncDir(syncTarget)
	}

	if err := WriteFileAtomic(path, []byte("hello"), DefaultFilePerm); err != nil {
		t.Fatalf("WriteFileAtomic() error = %v", err)
	}
	if len(events) != 2 || events[0] != "file_sync" || events[1] != "dir_sync" {
		t.Fatalf("sync events = %v, want [file_sync dir_sync]", events)
	}
}

func TestWriteFileAtomicSyncErrorPreservesExistingFileAndCleansTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	origSyncFile := syncFileFn
	t.Cleanup(func() { syncFileFn = origSyncFile })
	syncFileFn = func(*os.File) error {
		return errors.New("simulated fsync error")
	}

	err := WriteFileAtomic(path, []byte("corrupted"), DefaultFilePerm)
	if err == nil {
		t.Fatal("expected fsync error")
	}

	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("ReadFile() error = %v", readErr)
	}
	if string(got) != "original" {
		t.Fatalf("content = %q, want %q", string(got), "original")
	}

	entries, readDirErr := os.ReadDir(dir)
	if readDirErr != nil {
		t.Fatalf("ReadDir() error = %v", readDirErr)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("temp file leaked after sync failure: %q", entry.Name())
		}
	}
}

func TestWithLockSerializesConcurrentGoroutinesAndCleansRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")

	const goroutines = 20
	var active atomic.Int32
	var maxActive atomic.Int32
	var counter int

	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := WithLock(path, func() error {
				cur := active.Add(1)
				defer active.Add(-1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				counter++
				return nil
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("WithLock() error = %v", err)
	}

	if maxActive.Load() != 1 {
		t.Fatalf("max concurrent holders = %d, want 1", maxActive.Load())
	}
	if counter != goroutines {
		t.Fatalf("counter = %d, want %d", counter, goroutines)
	}

	locksMu.Lock()
	_, stillPresent := locks[canonicalLockKey(LockPath(path))]
	locksMu.Unlock()
	if stillPresent {
		t.Fatal("expected in-process lock registry entry to be cleaned up")
	}
}

func TestWithLockTightensExistingLockPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lockdir")
	path := filepath.Join(dir, "state.json")
	lockPath := LockPath(path)

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod(dir) error = %v", err)
	}
	if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(lock) error = %v", err)
	}

	if err := WithLock(path, func() error { return nil }); err != nil {
		t.Fatalf("WithLock() error = %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat(dir) error = %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	lockInfo, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("Stat(lock) error = %v", err)
	}
	if lockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode = %o, want 600", lockInfo.Mode().Perm())
	}
}

func TestUpdateJSONConcurrentReadModifyWrite(t *testing.T) {
	type doc struct {
		Count int      `json:"count"`
		Keys  []string `json:"keys"`
	}
	path := filepath.Join(t.TempDir(), "doc.json")

	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := UpdateJSON(path, doc{}, func(cur doc, _ bool) (doc, bool, error) {
				cur.Count++
				cur.Keys = append(cur.Keys, fmt.Sprintf("k-%02d", i))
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
		t.Fatalf("UpdateJSON() error = %v", err)
	}

	got, exists, err := ReadJSON(path, doc{})
	if err != nil {
		t.Fatalf("ReadJSON() error = %v", err)
	}
	if !exists || got.Count != workers || len(got.Keys) != workers {
		t.Fatalf("got = %#v, exists = %t, want count=%d", got, exists, workers)
	}

	// Verify write == false skips rewriting, and callback error propagates without mutating.
	wantErr := errors.New("abort update")
	err = UpdateJSON(path, doc{}, func(cur doc, _ bool) (doc, bool, error) {
		cur.Count = 999
		return cur, true, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if err := UpdateJSON(path, doc{}, func(cur doc, _ bool) (doc, bool, error) {
		cur.Count = 888
		return cur, false, nil
	}); err != nil {
		t.Fatalf("UpdateJSON(no-write) error = %v", err)
	}

	after, _, err := ReadJSON(path, doc{})
	if err != nil {
		t.Fatalf("ReadJSON(after) error = %v", err)
	}
	if after.Count != workers {
		t.Fatalf("after.Count = %d, want %d", after.Count, workers)
	}
}

func TestReadJSONMissingAndInvalid(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist")
	path := filepath.Join(dir, "state.json")

	type sample struct {
		V int `json:"v"`
	}
	got, exists, err := ReadJSON(path, sample{V: 7})
	if err != nil {
		t.Fatalf("ReadJSON(missing) error = %v", err)
	}
	if exists || got.V != 7 {
		t.Fatalf("ReadJSON(missing) = %#v, %t", got, exists)
	}
	// Reading a missing file must not create parent directories or lock files.
	if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected dir not to exist after ReadJSON, stat err = %v", statErr)
	}

	if err := WriteFileAtomic(path, []byte("{bad json"), DefaultFilePerm); err != nil {
		t.Fatalf("WriteFileAtomic() error = %v", err)
	}
	_, exists, err = ReadJSON(path, sample{})
	if err == nil || !exists {
		t.Fatalf("ReadJSON(invalid) = exists=%t err=%v, want exists=true non-nil err", exists, err)
	}
}

func TestWithLockCrossProcessFlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.json")

	const procs = 4
	const itersPerProc = 10
	var wg sync.WaitGroup
	errs := make(chan error, procs)

	for i := 0; i < procs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcessFlock$")
			cmd.Env = append(os.Environ(),
				"FSSTORE_FLOCK_HELPER=1",
				"FSSTORE_FLOCK_PATH="+path,
				"FSSTORE_FLOCK_ITERS="+strconv.Itoa(itersPerProc),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				errs <- fmt.Errorf("helper failed: %v\n%s", err, string(out))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	type counter struct {
		Count int `json:"count"`
	}
	got, exists, err := ReadJSON(path, counter{})
	if err != nil {
		t.Fatalf("ReadJSON() error = %v", err)
	}
	want := procs * itersPerProc
	if !exists || got.Count != want {
		t.Fatalf("cross-process count = %d (exists=%t), want %d", got.Count, exists, want)
	}
}

func TestHelperProcessFlock(t *testing.T) {
	if os.Getenv("FSSTORE_FLOCK_HELPER") != "1" {
		return
	}
	path := os.Getenv("FSSTORE_FLOCK_PATH")
	iters, err := strconv.Atoi(os.Getenv("FSSTORE_FLOCK_ITERS"))
	if err != nil {
		t.Fatalf("invalid iters: %v", err)
	}
	type counter struct {
		Count int `json:"count"`
	}
	for i := 0; i < iters; i++ {
		if err := UpdateJSON(path, counter{}, func(cur counter, _ bool) (counter, bool, error) {
			cur.Count++
			return cur, true, nil
		}); err != nil {
			t.Fatalf("UpdateJSON() error = %v", err)
		}
	}
}

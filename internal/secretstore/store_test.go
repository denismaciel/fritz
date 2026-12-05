package secretstore

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fritz/internal/config"
)

func TestResolvePaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	paths := ResolvePaths(dir)
	if paths.Root != config.WorkspaceStateRoot(dir) {
		t.Fatalf("Root = %q", paths.Root)
	}
	if paths.File != config.DefaultWorkspaceSecretsFile(dir) {
		t.Fatalf("File = %q", paths.File)
	}
}

func TestStoreRoundTripAndListRedaction(t *testing.T) {
	dir := t.TempDir()
	store := New(dir)
	store.now = func() time.Time { return time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC) }

	if err := store.Set("strava.api_key", "secret-1"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if err := store.Set("github.token", "secret-2"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	entry, ok, err := store.Get("strava.api_key")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok || entry.Value != "secret-1" {
		t.Fatalf("Get() = %#v, %t", entry, ok)
	}

	list, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 2 || list[0].Name != "github.token" || list[1].Name != "strava.api_key" {
		t.Fatalf("List() = %#v", list)
	}

	info, err := os.Stat(store.Path())
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
}

func TestStoreOverwriteDeleteAndValidation(t *testing.T) {
	dir := t.TempDir()
	store := New(dir)

	if err := store.Set("bad name", "x"); err == nil {
		t.Fatal("expected invalid name error")
	}
	if err := store.Set("strava.api_key", "one"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if err := store.Set("strava.api_key", "two"); err != nil {
		t.Fatalf("Set() overwrite error = %v", err)
	}
	entry, ok, err := store.Get("strava.api_key")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok || entry.Value != "two" {
		t.Fatalf("Get() = %#v, %t", entry, ok)
	}
	deleted, err := store.Delete("strava.api_key")
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if !deleted {
		t.Fatal("Delete() = false")
	}
	_, ok, err = store.Get("strava.api_key")
	if err != nil {
		t.Fatalf("Get() after delete error = %v", err)
	}
	if ok {
		t.Fatal("expected missing secret")
	}
}

func TestStoreConcurrentSetAndDelete(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	const total = 20
	var wg sync.WaitGroup
	errs := make(chan error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Allocate a separate Store per goroutine, mirroring internal/tool/secret.go.
			s := New(dir)
			name := fmt.Sprintf("svc.key_%02d", i)
			if err := s.Set(name, fmt.Sprintf("val-%02d", i)); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Set() error = %v", err)
	}

	store := New(dir)
	list, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != total {
		t.Fatalf("List() len = %d, want %d (lost updates)", len(list), total)
	}

	// Concurrently delete even keys and add 10 more keys.
	var wg2 sync.WaitGroup
	errs2 := make(chan error, total)
	for i := 0; i < total; i += 2 {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			s := New(dir)
			deleted, err := s.Delete(fmt.Sprintf("svc.key_%02d", i))
			if err != nil {
				errs2 <- err
				return
			}
			if !deleted {
				errs2 <- fmt.Errorf("expected key %02d to be deleted", i)
			}
		}(i)
	}
	for i := total; i < total+10; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			s := New(dir)
			if err := s.Set(fmt.Sprintf("svc.key_%02d", i), fmt.Sprintf("val-%02d", i)); err != nil {
				errs2 <- err
			}
		}(i)
	}
	wg2.Wait()
	close(errs2)
	for err := range errs2 {
		t.Fatalf("concurrent Delete/Set error = %v", err)
	}

	list, err = store.List()
	if err != nil {
		t.Fatalf("List() after concurrent delete/set error = %v", err)
	}
	wantRemaining := total/2 + 10
	if len(list) != wantRemaining {
		t.Fatalf("List() len = %d, want %d", len(list), wantRemaining)
	}
}

func TestStorePermissionsAndTightening(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))

	store := New(dir)
	parent := filepath.Dir(store.Path())
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Chmod(parent, 0o755); err != nil {
		t.Fatalf("Chmod(parent) error = %v", err)
	}
	if err := os.WriteFile(store.Path(), []byte(`{"version":1,"secrets":{}}`+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if err := store.Set("api.token", "secret"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	parentInfo, err := os.Stat(parent)
	if err != nil {
		t.Fatalf("Stat(parent) error = %v", err)
	}
	if parentInfo.Mode().Perm() != 0o700 {
		t.Fatalf("parent dir mode = %o, want 700", parentInfo.Mode().Perm())
	}

	fileInfo, err := os.Stat(store.Path())
	if err != nil {
		t.Fatalf("Stat(file) error = %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %o, want 600", fileInfo.Mode().Perm())
	}

	lockInfo, err := os.Stat(store.Path() + ".lock")
	if err != nil {
		t.Fatalf("Stat(lock) error = %v", err)
	}
	if lockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode = %o, want 600", lockInfo.Mode().Perm())
	}
}

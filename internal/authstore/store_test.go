package authstore

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fritz/internal/provider"
)

func TestFileStorePutGetDeleteOAuth(t *testing.T) {
	store := NewFileStore(t.TempDir())
	expiry := time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC)
	if err := store.PutOAuth(provider.OpenAICodex, OAuthCredential{
		AccessToken:  "access",
		RefreshToken: "refresh",
		AccountID:    "acct_123",
		ExpiresAt:    expiry,
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}

	got, ok, err := store.Get(provider.OpenAICodex)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok {
		t.Fatal("expected credential")
	}
	if got.Provider != provider.OpenAICodex {
		t.Fatalf("Provider = %q", got.Provider)
	}
	if got.OAuth == nil || got.OAuth.AccountID != "acct_123" || !got.OAuth.ExpiresAt.Equal(expiry) {
		t.Fatalf("OAuth = %#v", got.OAuth)
	}

	deleted, err := store.Delete(provider.OpenAICodex)
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if !deleted {
		t.Fatal("expected delete")
	}
	_, ok, err = store.Get(provider.OpenAICodex)
	if err != nil {
		t.Fatalf("Get() after delete error = %v", err)
	}
	if ok {
		t.Fatal("expected no credential after delete")
	}
}

func TestFileStorePutAPIKeyAndList(t *testing.T) {
	store := NewFileStore(t.TempDir())
	if err := store.PutAPIKey(provider.Gemini, "key-123"); err != nil {
		t.Fatalf("PutAPIKey() error = %v", err)
	}
	list, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("List() len = %d", len(list))
	}
	if list[0].Provider != provider.Gemini || list[0].Kind != "api_key" {
		t.Fatalf("List() = %#v", list)
	}
}

func TestFileStoreResolvePaths(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/tmp/state")
	paths := ResolvePaths("/tmp/work")
	if paths.File != filepath.Join("/tmp/state", "fritz", "workspaces", "--tmp--work", "auth.json") {
		t.Fatalf("File = %q", paths.File)
	}
	if paths.LockFile != filepath.Join("/tmp/state", "fritz", "workspaces", "--tmp--work", "auth.lock") {
		t.Fatalf("LockFile = %q", paths.LockFile)
	}
}

func TestFileStoreUpdateIsLockSafe(t *testing.T) {
	store := NewFileStore(t.TempDir())
	expiry := time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC)
	if err := store.PutOAuth(provider.OpenAICodex, OAuthCredential{
		AccessToken:  "access-0",
		RefreshToken: "refresh",
		AccountID:    "acct_123",
		ExpiresAt:    expiry,
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.Update(provider.OpenAICodex, func(current Credential, ok bool) (Credential, bool, error) {
				if !ok || current.OAuth == nil {
					return Credential{}, false, fmt.Errorf("missing credential in update: ok=%t current=%#v", ok, current)
				}
				next := *current.OAuth
				next.AccessToken += "x"
				return Credential{OAuth: &next}, true, nil
			}); err != nil {
				t.Errorf("Update() error = %v", err)
			}
		}()
	}
	wg.Wait()

	got, ok, err := store.Get(provider.OpenAICodex)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok || got.OAuth == nil {
		t.Fatalf("Get() = %#v ok=%t", got, ok)
	}
	if got.OAuth.AccessToken != "access-0xxxxxxxx" {
		t.Fatalf("AccessToken = %q", got.OAuth.AccessToken)
	}
}

func TestMemoryStoreUpdateDelete(t *testing.T) {
	store := NewMemoryStore()
	if err := store.PutAPIKey(provider.Gemini, "key-1"); err != nil {
		t.Fatalf("PutAPIKey() error = %v", err)
	}
	if err := store.Update(provider.Gemini, func(current Credential, ok bool) (Credential, bool, error) {
		if !ok {
			t.Fatal("expected current credential")
		}
		current.APIKey = "key-2"
		return current, true, nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	got, ok, err := store.Get(provider.Gemini)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok || got.APIKey != "key-2" {
		t.Fatalf("Get() = %#v ok=%t", got, ok)
	}
	deleted, err := store.Delete(provider.Gemini)
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if !deleted {
		t.Fatal("expected delete")
	}
}

func TestFileStorePermissionsAndTightening(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	paths := ResolvePaths(dir)

	parent := filepath.Dir(paths.File)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Chmod(parent, 0o755); err != nil {
		t.Fatalf("Chmod(parent) error = %v", err)
	}
	if err := os.WriteFile(paths.File, []byte(`{"version":1,"credentials":{}}`+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(auth) error = %v", err)
	}
	if err := os.WriteFile(paths.LockFile, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(lock) error = %v", err)
	}

	store := NewFileStore(dir)
	if err := store.PutAPIKey(provider.Gemini, "key-tight"); err != nil {
		t.Fatalf("PutAPIKey() error = %v", err)
	}

	parentInfo, err := os.Stat(parent)
	if err != nil {
		t.Fatalf("Stat(parent) error = %v", err)
	}
	if parentInfo.Mode().Perm() != 0o700 {
		t.Fatalf("parent mode = %o, want 700", parentInfo.Mode().Perm())
	}

	fileInfo, err := os.Stat(paths.File)
	if err != nil {
		t.Fatalf("Stat(file) error = %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %o, want 600", fileInfo.Mode().Perm())
	}

	lockInfo, err := os.Stat(paths.LockFile)
	if err != nil {
		t.Fatalf("Stat(lock) error = %v", err)
	}
	if lockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode = %o, want 600", lockInfo.Mode().Perm())
	}
}

func TestFileStoreConcurrentSeparateInstances(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	expiry := time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC)

	if err := NewFileStore(dir).PutOAuth(provider.OpenAICodex, OAuthCredential{
		AccessToken:  "base",
		RefreshToken: "refresh",
		AccountID:    "acct_123",
		ExpiresAt:    expiry,
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}

	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := NewFileStore(dir)
			err := s.Update(provider.OpenAICodex, func(current Credential, ok bool) (Credential, bool, error) {
				if !ok || current.OAuth == nil {
					return Credential{}, false, fmt.Errorf("missing oauth credential")
				}
				next := *current.OAuth
				next.AccessToken += "a"
				return Credential{OAuth: &next}, true, nil
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Update() error = %v", err)
	}

	got, ok, err := NewFileStore(dir).Get(provider.OpenAICodex)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok || got.OAuth == nil || len(got.OAuth.AccessToken) != len("base")+n {
		t.Fatalf("Get() = %#v, ok=%t", got, ok)
	}
}

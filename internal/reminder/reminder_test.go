package reminder

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestStoreSetListDeleteAndDue(t *testing.T) {
	store := NewStoreAt(filepath.Join(t.TempDir(), "reminders.json"))
	now := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)

	first, err := store.Set(now, ReminderInput{
		SessionPath: "/tmp/session-a.jsonl",
		When:        now.Add(time.Hour),
		Text:        "pay bill",
	})
	if err != nil {
		t.Fatalf("Set(first) error = %v", err)
	}
	_, err = store.Set(now, ReminderInput{
		SessionPath: "/tmp/session-b.jsonl",
		When:        now.Add(-time.Minute),
		Text:        "call mom",
	})
	if err != nil {
		t.Fatalf("Set(second) error = %v", err)
	}

	items, err := store.List()
	if err != nil || len(items) != 2 {
		t.Fatalf("List() = %#v, %v", items, err)
	}

	due, err := store.ClaimDue(now)
	if err != nil {
		t.Fatalf("ClaimDue() error = %v", err)
	}
	if len(due) != 1 || due[0].Text != "call mom" {
		t.Fatalf("due = %#v", due)
	}
	again, err := store.ClaimDue(now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ClaimDue(again) error = %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("again = %#v", again)
	}
	deleted, err := store.Delete(first.ID)
	if err != nil || !deleted {
		t.Fatalf("Delete() = %v, %v", deleted, err)
	}
}

func TestStoreConcurrentSetAndClaimDue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reminders", "reminders.json")
	now := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)

	const total = 20
	var wg sync.WaitGroup
	errs := make(chan error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Separate Store instance per goroutine (mirroring tool + heartbeat).
			s := NewStoreAt(path)
			when := now.Add(-time.Minute)
			if i%2 == 1 {
				when = now.Add(time.Hour)
			}
			_, err := s.Set(now, ReminderInput{
				SessionPath: fmt.Sprintf("/tmp/session-%02d.jsonl", i),
				When:        when,
				Text:        fmt.Sprintf("reminder-%02d", i),
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Set() error = %v", err)
	}

	items, err := NewStoreAt(path).List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != total {
		t.Fatalf("List() len = %d, want %d (lost updates)", len(items), total)
	}

	// Concurrently claim due reminders from 16 goroutines while also adding 5 more future reminders.
	const claimers = 16
	const extraSets = 5
	claimedCh := make(chan []Reminder, claimers)
	errCh := make(chan error, claimers+extraSets)
	var wg2 sync.WaitGroup
	for i := 0; i < claimers; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			due, err := NewStoreAt(path).ClaimDue(now)
			if err != nil {
				errCh <- err
				return
			}
			claimedCh <- due
		}()
	}
	for i := 0; i < extraSets; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			_, err := NewStoreAt(path).Set(now, ReminderInput{
				SessionPath: fmt.Sprintf("/tmp/extra-%02d.jsonl", i),
				When:        now.Add(2 * time.Hour),
				Text:        fmt.Sprintf("extra-%02d", i),
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg2.Wait()
	close(claimedCh)
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent ClaimDue/Set error = %v", err)
	}

	seen := map[string]int{}
	for batch := range claimedCh {
		for _, item := range batch {
			seen[item.ID]++
		}
	}
	wantDue := total / 2
	if len(seen) != wantDue {
		t.Fatalf("unique claimed = %d, want %d", len(seen), wantDue)
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("reminder %q claimed %d times, want 1", id, count)
		}
	}

	after, err := NewStoreAt(path).List()
	if err != nil {
		t.Fatalf("List() after claim error = %v", err)
	}
	if len(after) != total+extraSets {
		t.Fatalf("List() len = %d, want %d", len(after), total+extraSets)
	}
}

func TestStorePermissionsAndTightening(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "reminders")
	path := filepath.Join(dir, "reminders.json")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod(dir) error = %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"reminders":[]}`+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	now := time.Date(2026, 4, 3, 18, 0, 0, 0, time.UTC)
	store := NewStoreAt(path)
	if _, err := store.Set(now, ReminderInput{
		SessionPath: "/tmp/session.jsonl",
		When:        now.Add(time.Hour),
		Text:        "check perms",
	}); err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat(dir) error = %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %o, want 700", dirInfo.Mode().Perm())
	}

	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(file) error = %v", err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %o, want 600", fileInfo.Mode().Perm())
	}

	lockInfo, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatalf("Stat(lock) error = %v", err)
	}
	if lockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode = %o, want 600", lockInfo.Mode().Perm())
	}
}

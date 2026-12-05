package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRepro_BUG_11(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target.txt")
	if err := os.WriteFile(path, []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	const (
		waves   = 2000
		workers = 8
	)

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		violations  atomic.Int64
	)

	for range waves {
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := range workers {
			go func(id int) {
				defer wg.Done()
				<-start
				err := withFileMutationQueue(path, func() error {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					if cur > 1 {
						violations.Add(1)
					}
					if id%2 == 1 {
						runtime.Gosched()
					}
					inFlight.Add(-1)
					return nil
				})
				if err != nil {
					t.Errorf("withFileMutationQueue() error = %v", err)
				}
			}(w)
		}
		close(start)
		wg.Wait()
	}

	if v := violations.Load(); v > 0 {
		t.Fatalf("withFileMutationQueue violated mutual exclusion %d times (max concurrent in-flight = %d)", v, maxInFlight.Load())
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("maxInFlight = %d, want 1", maxInFlight.Load())
	}

	key := mutationQueueKey(path)
	fileMutationQueuesMu.Lock()
	_, leftover := fileMutationQueues[key]
	fileMutationQueuesMu.Unlock()
	if leftover {
		t.Fatalf("fileMutationQueues still has leftover entry for %q after all workers finished", key)
	}
}

func TestFileMutationQueueConcurrentEditsPreserveAllUpdates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "concurrent.txt")

	const workers = 10
	var initial strings.Builder
	for i := range workers {
		fmt.Fprintf(&initial, "line-%d: before\n", i)
	}
	if err := os.WriteFile(path, []byte(initial.String()), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	editTool := NewEditTool(dir, DefaultReadMaxBytes)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			<-start
			_, err := editTool.Run(context.Background(), Call{
				ID:   fmt.Sprintf("call-%d", id),
				Name: "edit",
				Args: map[string]any{
					"path": "concurrent.txt",
					"edits": []any{
						map[string]any{
							"oldText": fmt.Sprintf("line-%d: before\n", id),
							"newText": fmt.Sprintf("line-%d: after\n", id),
						},
					},
				},
			})
			if err != nil {
				errCh <- fmt.Errorf("worker %d: %w", id, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	content := string(data)
	for i := range workers {
		want := fmt.Sprintf("line-%d: after\n", i)
		if !strings.Contains(content, want) {
			t.Fatalf("lost update for worker %d; file content:\n%s", i, content)
		}
	}
}

func TestFileMutationQueueReleasesAndCleansUpAfterPanic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panic.txt")

	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_ = withFileMutationQueue(path, func() error {
			panic("boom")
		})
	}()
	if !didPanic {
		t.Fatal("expected panic to propagate")
	}

	key := mutationQueueKey(path)
	fileMutationQueuesMu.Lock()
	_, leftover := fileMutationQueues[key]
	fileMutationQueuesMu.Unlock()
	if leftover {
		t.Fatalf("fileMutationQueues still has leftover entry for %q after panic", key)
	}

	ran := false
	if err := withFileMutationQueue(path, func() error {
		ran = true
		return nil
	}); err != nil {
		t.Fatalf("subsequent withFileMutationQueue() error = %v", err)
	}
	if !ran {
		t.Fatal("subsequent callback did not run")
	}
}

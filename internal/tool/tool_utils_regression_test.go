package tool

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGoGrepBasenameGlobsInWorkspaceMode(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"top.go":              "package main\n// needle top\n",
		"sub/a.go":            "package sub\n// needle nested\n",
		"sub/deep/b.go":       "package deep\n// needle deep\n",
		"sub/readme.md":       "# needle markdown\n",
		"other/c.txt":         "needle text\n",
		"sub/other_match.txt": "needle sub text\n",
	}
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", full, err)
		}
	}

	wsOps := NewWorkspaceFileOperations(WorkspaceConfig{Root: root})
	grep := NewGrepTool(root, WithDiscoveryFileOperations(wsOps), WithGrepBackend(GrepBackendGo))

	t.Run("basename glob matches top-level and nested files", func(t *testing.T) {
		result, err := grep.Run(context.Background(), Call{
			ID:   "call-1",
			Name: "grep",
			Args: map[string]any{"pattern": "needle", "glob": "*.go"},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		text := result.Text()
		for _, want := range []string{"top.go:2:", "sub/a.go:2:", "sub/deep/b.go:2:"} {
			if !strings.Contains(text, want) {
				t.Fatalf("expected %q in output:\n%s", want, text)
			}
		}
		for _, unwanted := range []string{"readme.md", "c.txt", "other_match.txt"} {
			if strings.Contains(text, unwanted) {
				t.Fatalf("unexpected %q in output:\n%s", unwanted, text)
			}
		}
	})

	t.Run("basename glob matches nested markdown file", func(t *testing.T) {
		result, err := grep.Run(context.Background(), Call{
			ID:   "call-2",
			Name: "grep",
			Args: map[string]any{"pattern": "needle", "glob": "*.md"},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if !strings.Contains(result.Text(), "sub/readme.md:1:") {
			t.Fatalf("expected sub/readme.md match, got:\n%s", result.Text())
		}
		if strings.Contains(result.Text(), ".go") {
			t.Fatalf("unexpected .go match:\n%s", result.Text())
		}
	})

	t.Run("path glob stays relative to search root", func(t *testing.T) {
		result, err := grep.Run(context.Background(), Call{
			ID:   "call-3",
			Name: "grep",
			Args: map[string]any{"pattern": "needle", "glob": "sub/*.go"},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		text := result.Text()
		if !strings.Contains(text, "sub/a.go:2:") {
			t.Fatalf("expected sub/a.go match, got:\n%s", text)
		}
		if strings.Contains(text, "top.go") || strings.Contains(text, "sub/deep/b.go") {
			t.Fatalf("path glob matched unexpected files:\n%s", text)
		}
	})

	t.Run("anchored leading slash glob only matches root", func(t *testing.T) {
		result, err := grep.Run(context.Background(), Call{
			ID:   "call-4",
			Name: "grep",
			Args: map[string]any{"pattern": "needle", "glob": "/*.go"},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		text := result.Text()
		if !strings.Contains(text, "top.go:2:") {
			t.Fatalf("expected top.go match, got:\n%s", text)
		}
		if strings.Contains(text, "sub/a.go") || strings.Contains(text, "sub/deep/b.go") {
			t.Fatalf("anchored glob matched nested files:\n%s", text)
		}
	})

	t.Run("negated basename glob excludes nested matches", func(t *testing.T) {
		result, err := grep.Run(context.Background(), Call{
			ID:   "call-5",
			Name: "grep",
			Args: map[string]any{"pattern": "needle", "glob": "!*.txt"},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		text := result.Text()
		if !strings.Contains(text, "sub/a.go:2:") || !strings.Contains(text, "sub/readme.md:1:") {
			t.Fatalf("expected non-txt matches, got:\n%s", text)
		}
		if strings.Contains(text, "c.txt") || strings.Contains(text, "other_match.txt") {
			t.Fatalf("negated glob included excluded txt files:\n%s", text)
		}
	})
}

func TestRunRipgrepLargeSingleLineAndErrTooLongNoDeadlock(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not available")
	}

	t.Run("handles >64KB and >1MB single-line matches without deadlock", func(t *testing.T) {
		for _, size := range []int{128 * 1024, 1500 * 1024} {
			dir := t.TempDir()
			line := "needle-" + strings.Repeat("x", size) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "huge.txt"), []byte(line), 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			result, err := NewGrepTool(dir).Run(ctx, Call{
				ID:   "call-1",
				Name: "grep",
				Args: map[string]any{"pattern": "needle-"},
			})
			if err != nil {
				t.Fatalf("size=%d Run() error = %v", size, err)
			}
			if !strings.Contains(result.Text(), "huge.txt:1: needle-") {
				t.Fatalf("size=%d unexpected output = %q", size, result.Text())
			}
			details, ok := result.Details.(*GrepResultDetails)
			if !ok || !details.LinesTruncated {
				t.Fatalf("size=%d expected LinesTruncated details, got %#v", size, result.Details)
			}
		}
	})

	t.Run("does not deadlock when ripgrep emits a line larger than max line bound", func(t *testing.T) {
		dir := t.TempDir()
		// Create a file with a >10MB single line so rg's JSON output exceeds the 10MB bound
		// and also fills the OS stdout pipe buffer well beyond 64KB after the limit.
		line := "needle-" + strings.Repeat("a", 11*1024*1024) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "oversized.txt"), []byte(line), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		done := make(chan struct{})
		var (
			result Result
			runErr error
		)
		go func() {
			defer close(done)
			result, runErr = NewGrepTool(dir).Run(context.Background(), Call{
				ID:   "call-1",
				Name: "grep",
				Args: map[string]any{"pattern": "needle-"},
			})
		}()

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("runRipgrep deadlocked on oversized single-line output")
		}

		if !errors.Is(runErr, bufio.ErrTooLong) {
			t.Fatalf("err = %v, want bufio.ErrTooLong (result=%q)", runErr, result.Text())
		}
		if !result.IsError {
			t.Fatalf("expected IsError=true, got %#v", result)
		}
	})
}

func TestDiscoveryToolsRespectContextCancellation(t *testing.T) {
	dir := t.TempDir()
	for i := range 20 {
		sub := filepath.Join(dir, fmt.Sprintf("dir-%02d", i))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("MkdirAll() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(sub, "file.txt"), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("go grep honors pre-canceled context", func(t *testing.T) {
		result, err := NewGrepTool(dir, WithGrepBackend(GrepBackendGo)).Run(canceledCtx, Call{
			ID:   "1",
			Name: "grep",
			Args: map[string]any{"pattern": "needle"},
		})
		if !errors.Is(err, context.Canceled) || !result.IsError {
			t.Fatalf("err=%v result=%#v, want context.Canceled", err, result)
		}
	})

	t.Run("ripgrep honors pre-canceled context", func(t *testing.T) {
		result, err := NewGrepTool(dir).Run(canceledCtx, Call{
			ID:   "1b",
			Name: "grep",
			Args: map[string]any{"pattern": "needle"},
		})
		if !errors.Is(err, context.Canceled) || !result.IsError {
			t.Fatalf("err=%v result=%#v, want context.Canceled", err, result)
		}
	})

	t.Run("find honors pre-canceled context", func(t *testing.T) {
		result, err := NewFindTool(dir).Run(canceledCtx, Call{
			ID:   "2",
			Name: "find",
			Args: map[string]any{"pattern": "*.txt"},
		})
		if !errors.Is(err, context.Canceled) || !result.IsError {
			t.Fatalf("err=%v result=%#v, want context.Canceled", err, result)
		}
	})

	t.Run("ls honors pre-canceled context", func(t *testing.T) {
		result, err := NewLsTool(dir).Run(canceledCtx, Call{
			ID:   "3",
			Name: "ls",
			Args: map[string]any{},
		})
		if !errors.Is(err, context.Canceled) || !result.IsError {
			t.Fatalf("err=%v result=%#v, want context.Canceled", err, result)
		}
	})

	t.Run("find and go grep abort mid-walk when context cancels", func(t *testing.T) {
		var walked atomic.Int32
		ctx, cancelWalk := context.WithCancel(context.Background())
		ops := &cancelingWalkOps{
			FileOperations: CreateLocalFileOperations(),
			onWalkEntry: func() {
				if walked.Add(1) >= 3 {
					cancelWalk()
				}
			},
		}

		_, err := NewFindTool(dir, WithDiscoveryFileOperations(ops)).Run(ctx, Call{
			ID:   "4",
			Name: "find",
			Args: map[string]any{"pattern": "*.txt"},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("find mid-walk err = %v, want context.Canceled", err)
		}
		if got := walked.Load(); got > 5 {
			t.Fatalf("find walked %d entries after cancel, expected early stop", got)
		}

		walked.Store(0)
		ctx2, cancelWalk2 := context.WithCancel(context.Background())
		ops2 := &cancelingWalkOps{
			FileOperations: CreateLocalFileOperations(),
			onWalkEntry: func() {
				if walked.Add(1) >= 3 {
					cancelWalk2()
				}
			},
		}
		_, err = NewGrepTool(dir, WithDiscoveryFileOperations(ops2), WithGrepBackend(GrepBackendGo)).Run(ctx2, Call{
			ID:   "5",
			Name: "grep",
			Args: map[string]any{"pattern": "needle"},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("go grep mid-walk err = %v, want context.Canceled", err)
		}
		if got := walked.Load(); got > 5 {
			t.Fatalf("go grep walked %d entries after cancel, expected early stop", got)
		}
	})
}

type cancelingWalkOps struct {
	FileOperations
	onWalkEntry func()
}

func (c *cancelingWalkOps) WalkDir(root string, fn fs.WalkDirFunc) error {
	return c.FileOperations.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if c.onWalkEntry != nil {
			c.onWalkEntry()
		}
		return fn(path, d, err)
	})
}

type countingGitignoreOps struct {
	FileOperations
	gitignoreReads atomic.Int32
}

func (c *countingGitignoreOps) ReadFile(name string) ([]byte, error) {
	if filepath.Base(name) == ".gitignore" {
		c.gitignoreReads.Add(1)
	}
	return c.FileOperations.ReadFile(name)
}

func TestGitignoreRulesAreCachedPerDirectoryDuringWalk(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.ignored\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	// Classic nested .gitignore pattern: ignore everything in sub/ except keep-*.txt
	if err := os.WriteFile(filepath.Join(sub, ".gitignore"), []byte("*\n!keep-*.txt\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	for i := range 15 {
		name := fmt.Sprintf("drop-%02d.txt", i)
		if err := os.WriteFile(filepath.Join(sub, name), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("root-%02d.ignored", i)), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(sub, "keep-1.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	t.Run("find caches gitignore reads per directory", func(t *testing.T) {
		ops := &countingGitignoreOps{FileOperations: CreateLocalFileOperations()}
		result, err := NewFindTool(root, WithDiscoveryFileOperations(ops)).Run(context.Background(), Call{
			ID:   "call-1",
			Name: "find",
			Args: map[string]any{"pattern": "*.txt"},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if !strings.Contains(result.Text(), "sub/keep-1.txt") {
			t.Fatalf("missing sub/keep-1.txt in %q", result.Text())
		}
		if strings.Contains(result.Text(), "drop-00.txt") {
			t.Fatalf("unexpected ignored file in %q", result.Text())
		}
		// Only 2 directories exist (root and root/sub), so .gitignore should be read at most twice.
		if reads := ops.gitignoreReads.Load(); reads > 2 {
			t.Fatalf("expected <= 2 .gitignore reads (1 per dir), got %d", reads)
		}
	})

	t.Run("go grep caches gitignore reads per directory", func(t *testing.T) {
		ops := &countingGitignoreOps{FileOperations: CreateLocalFileOperations()}
		result, err := NewGrepTool(root, WithDiscoveryFileOperations(ops), WithGrepBackend(GrepBackendGo)).Run(context.Background(), Call{
			ID:   "call-2",
			Name: "grep",
			Args: map[string]any{"pattern": "needle", "glob": "*.txt"},
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if !strings.Contains(result.Text(), "sub/keep-1.txt:1: needle") {
			t.Fatalf("missing sub/keep-1.txt in %q", result.Text())
		}
		if strings.Contains(result.Text(), "drop-00.txt") {
			t.Fatalf("unexpected ignored file in %q", result.Text())
		}
		if reads := ops.gitignoreReads.Load(); reads > 2 {
			t.Fatalf("expected <= 2 .gitignore reads (1 per dir), got %d", reads)
		}
	})
}

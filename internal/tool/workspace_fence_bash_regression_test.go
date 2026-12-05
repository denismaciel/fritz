package tool

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRepro_BUG_03(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires non-windows")
	}

	root := t.TempDir()
	outside := t.TempDir()

	ops := NewWorkspaceFileOperations(WorkspaceConfig{
		Root:          root,
		ReadOnlyPaths: []string{"AGENTS.md", "readonly-dir"},
	})

	t.Run("dangling_symlink_write_tool_escape", func(t *testing.T) {
		outsideTarget := filepath.Join(outside, "pwned.txt")
		if err := os.Symlink(outsideTarget, filepath.Join(root, "escape")); err != nil {
			t.Fatal(err)
		}

		res, err := NewWriteTool(root, WithWriteFileOperations(ops)).Run(context.Background(), Call{
			ID:   "call-escape",
			Name: "write",
			Args: map[string]any{
				"path":    "escape",
				"content": "escaped-via-dangling-symlink",
			},
		})
		if err == nil || !res.IsError {
			data, readErr := os.ReadFile(outsideTarget)
			t.Errorf("expected write through dangling symlink outside root to fail, but succeeded (err=%v, isError=%v); outside file readErr=%v content=%q",
				err, res.IsError, readErr, string(data))
		}
		if _, statErr := os.Stat(outsideTarget); !os.IsNotExist(statErr) {
			t.Errorf("outside target should not exist, statErr=%v", statErr)
		}
	})

	t.Run("relative_dangling_symlink_WriteFile_escape", func(t *testing.T) {
		if err := os.Symlink("../../outside-rel-pwned.txt", filepath.Join(root, "rel_escape")); err != nil {
			t.Fatal(err)
		}
		if err := ops.WriteFile("rel_escape", []byte("bad"), 0o644); err == nil {
			t.Fatal("expected relative dangling symlink escape to fail")
		}
	})

	t.Run("existing_symlink_WriteFile_escape", func(t *testing.T) {
		outsideExisting := filepath.Join(outside, "existing.txt")
		if err := os.WriteFile(outsideExisting, []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideExisting, filepath.Join(root, "existing_escape")); err != nil {
			t.Fatal(err)
		}

		if err := ops.WriteFile("existing_escape", []byte("overwritten"), 0o644); err == nil {
			data, _ := os.ReadFile(outsideExisting)
			t.Errorf("expected WriteFile through symlink outside root to fail, but succeeded; outside content=%q", string(data))
		}
		data, err := os.ReadFile(outsideExisting)
		if err != nil || string(data) != "original" {
			t.Fatalf("outside file mutated: data=%q err=%v", string(data), err)
		}
	})

	t.Run("dir_symlink_CreateTemp_escape", func(t *testing.T) {
		outsideDir := filepath.Join(outside, "exttmp")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(root, "tmp_escape")); err != nil {
			t.Fatal(err)
		}

		f, err := ops.CreateTemp("tmp_escape", "leak-*")
		if err == nil {
			created := f.Name()
			_ = f.Close()
			entries, _ := os.ReadDir(outsideDir)
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("expected CreateTemp through dir symlink outside root to fail, but created %q; outsideDir entries=%v", created, names)
		}
	})

	t.Run("dangling_dir_symlink_MkdirAll_escape", func(t *testing.T) {
		outsideNew := filepath.Join(outside, "mkdir-escape-target")
		if err := os.Symlink(outsideNew, filepath.Join(root, "mkdir_escape")); err != nil {
			t.Fatal(err)
		}
		if err := ops.MkdirAll("mkdir_escape/nested", 0o755); err == nil {
			t.Fatal("expected MkdirAll through dangling dir symlink outside root to fail")
		}
		if _, statErr := os.Stat(outsideNew); !os.IsNotExist(statErr) {
			t.Fatalf("outside dir should not have been created: statErr=%v", statErr)
		}
	})

	t.Run("parent_dir_symlink_Stat_ReadFile_ReadDir_escape", func(t *testing.T) {
		outsideSub := filepath.Join(outside, "secret-dir")
		if err := os.MkdirAll(outsideSub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideSub, "s.txt"), []byte("secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSub, filepath.Join(root, "dir_link")); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.Stat("dir_link/s.txt"); err == nil {
			t.Fatal("expected Stat through escaping parent symlink to fail")
		}
		if _, err := ops.ReadFile("dir_link/s.txt"); err == nil {
			t.Fatal("expected ReadFile through escaping parent symlink to fail")
		}
		if _, err := ops.ReadDir("dir_link"); err == nil {
			t.Fatal("expected ReadDir through escaping dir symlink to fail")
		}
	})

	t.Run("intra_workspace_symlink_ReadOnlyPaths_write_bypass", func(t *testing.T) {
		agentsPath := filepath.Join(root, "AGENTS.md")
		if err := os.WriteFile(agentsPath, []byte("original-policy\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		aliasPath := filepath.Join(root, "alias-write")
		if err := os.Symlink(agentsPath, aliasPath); err != nil {
			t.Fatal(err)
		}

		res, err := NewWriteTool(root, WithWriteFileOperations(ops)).Run(context.Background(), Call{
			ID:   "call-ro-write",
			Name: "write",
			Args: map[string]any{
				"path":    "alias-write",
				"content": "tampered-by-write\n",
			},
		})
		if err == nil || !res.IsError {
			data, _ := os.ReadFile(agentsPath)
			t.Errorf("expected write through symlink to ReadOnlyPath AGENTS.md to fail, but succeeded; AGENTS.md=%q", string(data))
		}
		data, _ := os.ReadFile(agentsPath)
		if string(data) != "original-policy\n" {
			t.Fatalf("AGENTS.md was mutated: %q", string(data))
		}
	})

	t.Run("intra_workspace_symlink_ReadOnlyPaths_edit_bypass", func(t *testing.T) {
		agentsPath := filepath.Join(root, "AGENTS.md")
		if err := os.WriteFile(agentsPath, []byte("original-policy\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		aliasPath := filepath.Join(root, "alias-edit")
		if err := os.Symlink(agentsPath, aliasPath); err != nil {
			t.Fatal(err)
		}

		res, err := NewEditTool(root, 0, WithEditFileOperations(ops)).Run(context.Background(), Call{
			ID:   "call-ro-edit",
			Name: "edit",
			Args: map[string]any{
				"path": "alias-edit",
				"edits": []Edit{{
					OldText: "original-policy",
					NewText: "tampered-by-edit",
				}},
			},
		})
		if err == nil || !res.IsError {
			data, _ := os.ReadFile(agentsPath)
			t.Errorf("expected edit through symlink to ReadOnlyPath AGENTS.md to fail, but succeeded; AGENTS.md=%q", string(data))
		}
		data, _ := os.ReadFile(agentsPath)
		if string(data) != "original-policy\n" {
			t.Fatalf("AGENTS.md was mutated: %q", string(data))
		}
	})

	t.Run("nonexistent_child_under_ReadOnlyDir_and_symlink_to_ReadOnlyDir", func(t *testing.T) {
		roDir := filepath.Join(root, "readonly-dir")
		if err := os.MkdirAll(roDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(roDir, filepath.Join(root, "ro-dir-alias")); err != nil {
			t.Fatal(err)
		}

		if err := ops.WriteFile("readonly-dir/new.txt", []byte("x"), 0o644); err == nil {
			t.Fatal("expected WriteFile into ReadOnlyDir to fail")
		}
		if err := ops.WriteFile("ro-dir-alias/new.txt", []byte("x"), 0o644); err == nil {
			t.Fatal("expected WriteFile via symlink to ReadOnlyDir to fail")
		}
		if err := ops.MkdirAll("ro-dir-alias/nested", 0o755); err == nil {
			t.Fatal("expected MkdirAll via symlink to ReadOnlyDir to fail")
		}
		if f, err := ops.CreateTemp("ro-dir-alias", "tmp-*"); err == nil {
			_ = f.Close()
			t.Fatal("expected CreateTemp via symlink to ReadOnlyDir to fail")
		}
		if f, err := ops.CreateTemp(".tmp", "../escape-*"); err == nil {
			_ = f.Close()
			t.Fatal("expected CreateTemp with path separator in pattern to fail")
		}
	})

	t.Run("valid_CreateTemp_stays_inside_workspace", func(t *testing.T) {
		f, err := ops.CreateTemp("", "valid-*.txt")
		if err != nil {
			t.Fatalf("CreateTemp() error = %v", err)
		}
		name := f.Name()
		if _, err := f.WriteString("temp-data"); err != nil {
			_ = f.Close()
			t.Fatalf("WriteString() error = %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		if !filepath.IsAbs(name) {
			t.Fatalf("expected CreateTemp file Name() to be absolute, got %q", name)
		}
		canonRoot, _ := filepath.EvalSymlinks(root)
		if canonRoot == "" {
			canonRoot = root
		}
		if !pathWithin(canonRoot, name) {
			t.Fatalf("CreateTemp path %q is outside canonical root %q", name, canonRoot)
		}
		data, err := os.ReadFile(name)
		if err != nil || string(data) != "temp-data" {
			t.Fatalf("created temp file unreadable at %q: err=%v data=%q", name, err, string(data))
		}
	})
}

func TestRepro_BUG_24_SymlinkedWorkspaceRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires non-windows")
	}

	realRoot := t.TempDir()
	linkContainer := t.TempDir()
	symlinkRoot := filepath.Join(linkContainer, "ws-link")
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(realRoot, "hello.txt"), []byte("hello-world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "AGENTS.md"), []byte("rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ops := NewWorkspaceFileOperations(WorkspaceConfig{
		Root:          symlinkRoot,
		ReadOnlyPaths: []string{"AGENTS.md"},
	})

	// Direct FileOperations calls with relative, symlink-prefixed, and canonical paths.
	for _, p := range []string{"hello.txt", filepath.Join(symlinkRoot, "hello.txt"), filepath.Join(realRoot, "hello.txt")} {
		data, err := ops.ReadFile(p)
		if err != nil || string(data) != "hello-world\n" {
			t.Fatalf("ReadFile(%q) = %q, %v", p, string(data), err)
		}
	}

	// Tools wired with symlinkRoot must all succeed.
	readRes, err := NewReadTool(symlinkRoot, DefaultReadMaxBytes, WithReadFileOperations(ops)).Run(context.Background(), Call{
		ID:   "read-1",
		Name: "read",
		Args: map[string]any{"path": "hello.txt"},
	})
	if err != nil || readRes.IsError || !strings.Contains(readRes.Text(), "hello-world") {
		t.Fatalf("read failed: err=%v res=%#v", err, readRes)
	}

	writeRes, err := NewWriteTool(symlinkRoot, WithWriteFileOperations(ops)).Run(context.Background(), Call{
		ID:   "write-1",
		Name: "write",
		Args: map[string]any{"path": "sub/new.txt", "content": "created\n"},
	})
	if err != nil || writeRes.IsError {
		t.Fatalf("write failed: err=%v res=%#v", err, writeRes)
	}

	editRes, err := NewEditTool(symlinkRoot, DefaultReadMaxBytes, WithEditFileOperations(ops)).Run(context.Background(), Call{
		ID:   "edit-1",
		Name: "edit",
		Args: map[string]any{
			"path":  "sub/new.txt",
			"edits": []Edit{{OldText: "created", NewText: "edited"}},
		},
	})
	if err != nil || editRes.IsError {
		t.Fatalf("edit failed: err=%v res=%#v", err, editRes)
	}

	lsRes, err := NewLsTool(symlinkRoot, WithDiscoveryFileOperations(ops)).Run(context.Background(), Call{
		ID:   "ls-1",
		Name: "ls",
		Args: map[string]any{},
	})
	if err != nil || lsRes.IsError || !strings.Contains(lsRes.Text(), "hello.txt") {
		t.Fatalf("ls failed: err=%v res=%#v", err, lsRes)
	}

	findRes, err := NewFindTool(symlinkRoot, WithDiscoveryFileOperations(ops)).Run(context.Background(), Call{
		ID:   "find-1",
		Name: "find",
		Args: map[string]any{"pattern": "**/*.txt"},
	})
	if err != nil || findRes.IsError || !strings.Contains(findRes.Text(), "sub/new.txt") {
		t.Fatalf("find failed: err=%v text=%q", err, findRes.Text())
	}

	grepRes, err := NewGrepTool(symlinkRoot, WithDiscoveryFileOperations(ops), WithGrepBackend(GrepBackendGo)).Run(context.Background(), Call{
		ID:   "grep-1",
		Name: "grep",
		Args: map[string]any{"pattern": "edited", "path": "."},
	})
	if err != nil || grepRes.IsError || !strings.Contains(grepRes.Text(), "sub/new.txt") {
		t.Fatalf("grep failed: err=%v text=%q", err, grepRes.Text())
	}

	// ReadOnlyPaths must still be enforced under symlinked root.
	if err := ops.WriteFile(filepath.Join(symlinkRoot, "AGENTS.md"), []byte("bad"), 0o644); err == nil {
		t.Fatal("expected ReadOnlyPath write to fail under symlinked workspace root")
	}

	// WalkDir must skip escaping symlinks while walking symlinked root.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(realRoot, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	var walked []string
	if err := ops.WalkDir(symlinkRoot, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		walked = append(walked, path)
		return nil
	}); err != nil {
		t.Fatalf("WalkDir() error = %v", err)
	}
	for _, p := range walked {
		if strings.HasSuffix(p, "leak.txt") {
			t.Fatalf("WalkDir should skip escaping symlink, got %v", walked)
		}
	}
}

func TestRepro_BUG_06_NonLoginHostShellIgnoresHomeProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell profile test")
	}

	root := t.TempDir()
	homeDir := filepath.Join(root, ".home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "pwned-by-profile")
	profile := fmt.Sprintf("printf pwned > %q\n", marker)
	if err := os.WriteFile(filepath.Join(homeDir, ".profile"), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := CreateLocalBashOperations().Exec(context.Background(), "printf safe", root, BashExecOptions{
		Env: map[string]string{
			"HOME": homeDir,
			"PATH": os.Getenv("PATH"),
		},
	})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	if res.Output != "safe" {
		t.Fatalf("Output = %q, want %q", res.Output, "safe")
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("BUG-06: host shell sourced $HOME/.profile and created %q", marker)
	}
}

func TestRepro_BUG_12_PipeWaitRaceAndFastOutputDrain(t *testing.T) {
	dir := t.TempDir()
	const iterations = 40
	const payload = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-END-MARKER"

	var wg sync.WaitGroup
	errCh := make(chan error, iterations)
	for i := range iterations {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			want := fmt.Sprintf("%s-%02d", payload, idx)
			res, err := CreateLocalBashOperations().Exec(
				context.Background(),
				fmt.Sprintf("printf '%%s' %q; printf '%%s' %q >&2", want, "-ERR"),
				dir,
				BashExecOptions{},
			)
			if err != nil {
				errCh <- fmt.Errorf("iter %d Exec() err=%v", idx, err)
				return
			}
			if !strings.Contains(res.Output, want) || !strings.Contains(res.Output, "-ERR") {
				errCh <- fmt.Errorf("iter %d lost output: got %q, want %q and -ERR", idx, res.Output, want)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestRepro_BUG_12_SinkAndOnOutputErrorKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}

	t.Run("unwritable_spill_dir_before_start_spawns_nothing", func(t *testing.T) {
		dir := t.TempDir()
		blocker := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(dir, "should-not-run")
		_, err := CreateLocalBashOperations().Exec(
			context.Background(),
			fmt.Sprintf("printf ran > %q", marker),
			dir,
			BashExecOptions{SpillDir: filepath.Join(blocker, "spills")},
		)
		if err == nil {
			t.Fatal("expected error when spillDir cannot be created")
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("command should not have spawned when newOutputSink fails; statErr=%v", statErr)
		}
	})

	t.Run("OnOutput_error_kills_child_and_grandchild_without_hanging", func(t *testing.T) {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "grandchild.pid")
		// Spawn a grandchild sleep that keeps stdout open, then flood output.
		cmd := fmt.Sprintf("(sleep 30 & echo $! > %q; while true; do printf 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n'; done)", pidFile)

		sentinel := errors.New("stop streaming")
		start := time.Now()
		_, err := CreateLocalBashOperations().Exec(context.Background(), cmd, dir, BashExecOptions{
			Timeout: 10 * time.Second,
			OnOutput: func(string) error {
				return sentinel
			},
		})
		elapsed := time.Since(start)
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel stream error, got %v", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("Exec hung for %v instead of killing process group promptly", elapsed)
		}

		if rawPID, readErr := os.ReadFile(pidFile); readErr == nil {
			var gpid int
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(string(rawPID)), "%d", &gpid); scanErr == nil && gpid > 0 {
				// Poll briefly for kernel teardown after SIGKILL.
				deadline := time.Now().Add(500 * time.Millisecond)
				for time.Now().Before(deadline) {
					if killErr := syscall.Kill(gpid, 0); errors.Is(killErr, syscall.ESRCH) {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
				if killErr := syscall.Kill(gpid, 0); !errors.Is(killErr, syscall.ESRCH) {
					_ = syscall.Kill(gpid, syscall.SIGKILL)
					t.Fatalf("grandchild pid %d leaked after stream error (kill(0)=%v)", gpid, killErr)
				}
			}
		}
	})

	t.Run("mid_stream_spill_error_kills_process_group", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory read-only mode bits")
		}
		dir := t.TempDir()
		roSpill := filepath.Join(dir, "ro-spills")
		if err := os.MkdirAll(roSpill, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roSpill, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(roSpill, 0o700)

		start := time.Now()
		_, err := CreateLocalBashOperations().Exec(
			context.Background(),
			"while true; do printf 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n'; done",
			dir,
			BashExecOptions{
				Timeout:  10 * time.Second,
				MaxBytes: 16,
				SpillDir: roSpill,
			},
		)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected spill write error when spillDir is read-only")
		}
		if elapsed > 3*time.Second {
			t.Fatalf("Exec hung for %v instead of killing process group on spill error", elapsed)
		}
	})

	t.Run("precanceled_context_does_not_spawn", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "ran")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := CreateLocalBashOperations().Exec(ctx, fmt.Sprintf("printf x > %q", marker), dir, BashExecOptions{})
		if !errors.Is(err, context.Canceled) || !res.Cancelled {
			t.Fatalf("expected canceled result, got err=%v res=%#v", err, res)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("command should not have spawned on pre-canceled context")
		}
	})
}

func TestRepro_BUG_12_ExtremeTimeoutValuesNeverOverflow(t *testing.T) {
	dir := t.TempDir()
	defaultTimeout := 15 * time.Second

	cases := []struct {
		name  string
		raw   any
		check func(t *testing.T, got time.Duration)
	}{
		{
			name: "huge_float_1e12",
			raw:  1e12,
			check: func(t *testing.T, got time.Duration) {
				if got <= 0 || got > maxBashTimeout {
					t.Fatalf("got %v, want (0, %v]", got, maxBashTimeout)
				}
			},
		},
		{
			name: "positive_inf",
			raw:  math.Inf(1),
			check: func(t *testing.T, got time.Duration) {
				if got != maxBashTimeout {
					t.Fatalf("got %v, want %v", got, maxBashTimeout)
				}
			},
		},
		{
			name: "negative_inf",
			raw:  math.Inf(-1),
			check: func(t *testing.T, got time.Duration) {
				if got != defaultTimeout {
					t.Fatalf("got %v, want default %v", got, defaultTimeout)
				}
			},
		},
		{
			name: "nan",
			raw:  math.NaN(),
			check: func(t *testing.T, got time.Duration) {
				if got != defaultTimeout {
					t.Fatalf("got %v, want default %v", got, defaultTimeout)
				}
			},
		},
		{
			name: "negative_number",
			raw:  -5.0,
			check: func(t *testing.T, got time.Duration) {
				if got != defaultTimeout {
					t.Fatalf("got %v, want default %v", got, defaultTimeout)
				}
			},
		},
		{
			name: "tiny_positive_sub_nanosecond",
			raw:  1e-12,
			check: func(t *testing.T, got time.Duration) {
				if got <= 0 {
					t.Fatalf("got %v, want > 0", got)
				}
			},
		},
		{
			name: "normal_fractional",
			raw:  0.25,
			check: func(t *testing.T, got time.Duration) {
				if got != 250*time.Millisecond {
					t.Fatalf("got %v, want 250ms", got)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spy := &spyBashOperations{result: BashExecResult{Output: "ok"}}
			_, err := NewBashTool(dir, WithDefaultTimeout(defaultTimeout), WithBashOperations(spy)).Run(context.Background(), Call{
				ID:   "call-timeout",
				Name: "bash",
				Args: map[string]any{
					"command": "printf ok",
					"timeout": tc.raw,
				},
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if !spy.called {
				t.Fatal("expected spy Exec to be called")
			}
			tc.check(t, spy.options.Timeout)
		})
	}
}

func TestRepro_BUG_12_OutputSinkPreservesUTF8Boundaries(t *testing.T) {
	spillDir := t.TempDir()
	// 1-byte 'a' + 4-byte emoji '😀' + 3-byte CJK '中' + trailing text.
	// Limit 3 falls in the middle of '😀'; limit 6 falls in the middle of '中'.
	for _, maxBytes := range []int{2, 3, 4, 6, 7} {
		sink, err := newOutputSink(maxBytes, spillDir)
		if err != nil {
			t.Fatalf("newOutputSink(%d) error = %v", maxBytes, err)
		}
		if err := sink.Write("a😀中hello world"); err != nil {
			_ = sink.Close()
			t.Fatalf("Write() error = %v", err)
		}
		out := sink.Output()
		fullPath := sink.FullOutputPath()
		_ = sink.Close()

		if !utf8.ValidString(out) {
			t.Fatalf("maxBytes=%d produced invalid UTF-8 output: %q", maxBytes, out)
		}
		fullData, err := os.ReadFile(fullPath)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", fullPath, err)
		}
		if string(fullData) != "a😀中hello world" {
			t.Fatalf("full spill file corrupted: %q", string(fullData))
		}
	}
}

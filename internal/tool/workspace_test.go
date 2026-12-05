package tool

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWorkspaceFileOperations(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(other, "secret.txt"), filepath.Join(root, "leak")); err != nil {
			t.Fatal(err)
		}
	}

	ops := NewWorkspaceFileOperations(WorkspaceConfig{
		Root:          root,
		ReadOnlyPaths: []string{"AGENTS.md"},
	})

	if data, err := ops.ReadFile(filepath.Join(root, "ok.txt")); err != nil || string(data) != "ok" {
		t.Fatalf("ReadFile ok = %q, %v", data, err)
	}
	if _, err := ops.ReadFile(filepath.Join(other, "secret.txt")); err == nil {
		t.Fatal("expected absolute path outside workspace to fail")
	}
	if _, err := ops.ReadFile("../secret.txt"); err == nil {
		t.Fatal("expected relative escape to fail")
	}
	if runtime.GOOS != "windows" {
		if _, err := ops.ReadFile("leak"); err == nil {
			t.Fatal("expected symlink escape to fail")
		}
	}
	if err := ops.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("x"), 0o644); err == nil {
		t.Fatal("expected read-only path write to fail")
	}
}

func TestWorkspaceToolsRejectEscapes(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	ops := NewWorkspaceFileOperations(WorkspaceConfig{Root: root, ReadOnlyPaths: []string{"AGENTS.md"}})

	result, err := NewReadTool(root, DefaultReadMaxBytes, WithReadFileOperations(ops)).Run(context.Background(), Call{
		ID:   "call-1",
		Name: "read",
		Args: map[string]any{"path": filepath.Join(other, "secret.txt")},
	})
	if err == nil || !result.IsError {
		t.Fatalf("expected read outside workspace error, got err=%v result=%#v", err, result)
	}

	result, err = NewWriteTool(root, WithWriteFileOperations(ops)).Run(context.Background(), Call{
		ID:   "call-2",
		Name: "write",
		Args: map[string]any{"path": "AGENTS.md", "content": "mutated"},
	})
	if err == nil || !strings.Contains(result.Text(), "read-only") {
		t.Fatalf("expected read-only write error, got err=%v text=%q", err, result.Text())
	}
}

func TestWorkspaceFileOperationsEdgeCases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test requires non-windows")
	}

	t.Run("read-only dot locks entire workspace", func(t *testing.T) {
		root := t.TempDir()
		ops := NewWorkspaceFileOperations(WorkspaceConfig{
			Root:          root,
			ReadOnlyPaths: []string{"."},
		})
		if err := ops.WriteFile("anything.txt", []byte("x"), 0o644); err == nil {
			t.Fatal("expected write to fail when workspace root '.' is read-only")
		}
		if err := ops.MkdirAll("sub", 0o755); err == nil {
			t.Fatal("expected MkdirAll to fail when workspace root '.' is read-only")
		}
		if f, err := ops.CreateTemp("", "tmp-*"); err == nil {
			_ = f.Close()
			t.Fatal("expected CreateTemp to fail when workspace root '.' is read-only")
		}
	})

	t.Run("symlinked ReadOnlyPath protects canonical target", func(t *testing.T) {
		root := t.TempDir()
		realPolicy := filepath.Join(root, "real-policy.md")
		if err := os.WriteFile(realPolicy, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realPolicy, filepath.Join(root, "policy-link.md")); err != nil {
			t.Fatal(err)
		}
		ops := NewWorkspaceFileOperations(WorkspaceConfig{
			Root:          root,
			ReadOnlyPaths: []string{"./policy-link.md"},
		})
		if err := ops.WriteFile("real-policy.md", []byte("tampered"), 0o644); err == nil {
			t.Fatal("expected write to canonical target of symlinked ReadOnlyPath to fail")
		}
	})

	t.Run("symlink loop fails cleanly", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink("b", filepath.Join(root, "a")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("a", filepath.Join(root, "b")); err != nil {
			t.Fatal(err)
		}
		ops := NewWorkspaceFileOperations(WorkspaceConfig{Root: root})
		if _, err := ops.ReadFile("a"); err == nil {
			t.Fatal("expected symlink loop error")
		}
	})

	t.Run("ReadDir returns sorted entries", func(t *testing.T) {
		root := t.TempDir()
		for _, name := range []string{"c.txt", "a.txt", "b.txt"} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ops := NewWorkspaceFileOperations(WorkspaceConfig{Root: root})
		entries, err := ops.ReadDir(".")
		if err != nil {
			t.Fatalf("ReadDir() error = %v", err)
		}
		if len(entries) != 3 || entries[0].Name() != "a.txt" || entries[1].Name() != "b.txt" || entries[2].Name() != "c.txt" {
			t.Fatalf("unexpected sorted entries: %#v", entries)
		}
	})
}

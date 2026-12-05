package expansion

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestExpandFiles(t *testing.T) {
	tmp := t.TempDir()
	readme := filepath.Join(tmp, "README.md")
	if err := os.WriteFile(readme, []byte("Hello README"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	subDir := filepath.Join(tmp, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "note.txt"), []byte("Nested note"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	tests := []struct {
		name     string
		text     string
		expected string
		wantErr  bool
	}{
		{
			name:     "no expansion",
			text:     "hello world",
			expected: "hello world",
		},
		{
			name:     "expand README.md",
			text:     "Summarize @README.md",
			expected: "Summarize \n\nFile: README.md\n```\nHello README\n```\n",
		},
		{
			name:     "expand at start of string",
			text:     "@README.md summarize",
			expected: "\n\nFile: README.md\n```\nHello README\n```\n summarize",
		},
		{
			name:     "expand after newline and tab",
			text:     "Check\n@sub/note.txt\t@README.md",
			expected: "Check\n\n\nFile: sub/note.txt\n```\nNested note\n```\n\t\n\nFile: README.md\n```\nHello README\n```\n",
		},
		{
			name:     "missing token left untouched",
			text:     "Summarize @missing.txt",
			expected: "Summarize @missing.txt",
		},
		{
			name:     "directory token left untouched",
			text:     "Inspect @sub",
			expected: "Inspect @sub",
		},
		{
			name:     "mixed non-existent token and valid file",
			text:     "Check @types/node and @README.md",
			expected: "Check @types/node and \n\nFile: README.md\n```\nHello README\n```\n",
		},
		{
			name:     "dot-slash relative path normalized",
			text:     "Check @./README.md",
			expected: "Check \n\nFile: README.md\n```\nHello README\n```\n",
		},
		{
			name:     "in-root parent segment resolving inside root",
			text:     "Check @sub/../README.md",
			expected: "Check \n\nFile: README.md\n```\nHello README\n```\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExpandFiles(tt.text, tmp)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ExpandFiles() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.expected {
				t.Fatalf("ExpandFiles() = %q, expected %q", got, tt.expected)
			}
		})
	}
}

func TestRepro_BUG_01(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()

	const sentinel = "OUTSIDE_WORKSPACE_SENTINEL"
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte(sentinel), 0o600); err != nil {
		t.Fatalf("WriteFile(outsideFile) error = %v", err)
	}
	insideFile := filepath.Join(workDir, "README.md")
	if err := os.WriteFile(insideFile, []byte("INSIDE_CONTENT"), 0o644); err != nil {
		t.Fatalf("WriteFile(insideFile) error = %v", err)
	}
	subDir := filepath.Join(workDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.Symlink("README.md", filepath.Join(workDir, "local-link.md")); err != nil {
		t.Fatalf("os.Symlink(local) error = %v", err)
	}

	t.Run("email_address_not_treated_as_file", func(t *testing.T) {
		const prompt = "email alice@example.com or bob@README.md"
		got, err := ExpandFiles(prompt, workDir)
		if err != nil {
			t.Fatalf("ExpandFiles(%q) unexpectedly failed: %v", prompt, err)
		}
		if got != prompt {
			t.Fatalf("ExpandFiles(%q) = %q, want %q", prompt, got, prompt)
		}
	})

	t.Run("mentions_and_scoped_packages_not_hard_error", func(t *testing.T) {
		const prompt = "ping <@U12345> and @botname about @types/node and @scope/pkg"
		got, err := ExpandFiles(prompt, workDir)
		if err != nil {
			t.Fatalf("ExpandFiles(%q) unexpectedly failed: %v", prompt, err)
		}
		if got != prompt {
			t.Fatalf("ExpandFiles(%q) = %q, want %q", prompt, got, prompt)
		}
	})

	t.Run("non_whitespace_prefixed_tokens_ignored", func(t *testing.T) {
		const prompt = "foo@README.md @@README.md (@README.md) <@README.md> @README.md@example.com"
		got, err := ExpandFiles(prompt, workDir)
		if err != nil {
			t.Fatalf("ExpandFiles(%q) unexpectedly failed: %v", prompt, err)
		}
		if got != prompt {
			t.Fatalf("ExpandFiles(%q) = %q, want %q", prompt, got, prompt)
		}
	})

	t.Run("enotdir_path_left_untouched", func(t *testing.T) {
		const prompt = "check @README.md/child and @README.md/"
		got, err := ExpandFiles(prompt, workDir)
		if err != nil {
			t.Fatalf("ExpandFiles(%q) unexpectedly failed: %v", prompt, err)
		}
		if got != prompt {
			t.Fatalf("ExpandFiles(%q) = %q, want %q", prompt, got, prompt)
		}
	})

	t.Run("absolute_path_outside_workspace_blocked", func(t *testing.T) {
		got, err := ExpandFiles("read @"+outsideFile, workDir)
		if err == nil {
			t.Fatalf("ExpandFiles(outside absolute) succeeded with %q, want error", got)
		}
		if strings.Contains(got, sentinel) {
			t.Fatalf("ExpandFiles embedded outside sentinel: %q", got)
		}
	})

	t.Run("absolute_path_inside_workspace_blocked", func(t *testing.T) {
		got, err := ExpandFiles("read @"+insideFile, workDir)
		if err == nil {
			t.Fatalf("ExpandFiles(inside absolute) succeeded with %q, want error", got)
		}
	})

	t.Run("parent_traversal_outside_workspace_blocked", func(t *testing.T) {
		relOutside, err := filepath.Rel(workDir, outsideFile)
		if err != nil {
			t.Fatalf("filepath.Rel() error = %v", err)
		}
		got, err := ExpandFiles("read @"+relOutside, workDir)
		if err == nil {
			t.Fatalf("ExpandFiles(parent traversal %q) succeeded with %q, want error", relOutside, got)
		}
		if strings.Contains(got, sentinel) {
			t.Fatalf("ExpandFiles traversed outside workspace via %q and embedded contents: %q", relOutside, got)
		}
	})

	t.Run("nested_parent_traversal_blocked", func(t *testing.T) {
		got, err := ExpandFiles("read @sub/../../secret.txt", workDir)
		if err == nil {
			t.Fatalf("ExpandFiles(nested traversal) succeeded with %q, want error", got)
		}
	})

	t.Run("symlink_escape_outside_workspace_blocked", func(t *testing.T) {
		linkPath := filepath.Join(workDir, "escape.txt")
		if err := os.Symlink(outsideFile, linkPath); err != nil {
			t.Fatalf("os.Symlink() error = %v", err)
		}
		got, err := ExpandFiles("read @escape.txt", workDir)
		if err == nil {
			t.Fatalf("ExpandFiles(symlink escape) succeeded with %q, want error", got)
		}
		if strings.Contains(got, sentinel) {
			t.Fatalf("ExpandFiles followed symlink outside workspace (%s -> %s) and embedded contents: %q", linkPath, outsideFile, got)
		}
	})

	t.Run("directory_symlink_escape_blocked", func(t *testing.T) {
		dirLink := filepath.Join(workDir, "escape-dir")
		if err := os.Symlink(outsideDir, dirLink); err != nil {
			t.Fatalf("os.Symlink() error = %v", err)
		}
		got, err := ExpandFiles("read @escape-dir/secret.txt", workDir)
		if err == nil {
			t.Fatalf("ExpandFiles(dir symlink escape) succeeded with %q, want error", got)
		}
		if strings.Contains(got, sentinel) {
			t.Fatalf("ExpandFiles followed dir symlink outside workspace and embedded contents: %q", got)
		}
	})

	t.Run("broken_symlink_outside_workspace_blocked", func(t *testing.T) {
		brokenOutside := filepath.Join(workDir, "broken-escape.txt")
		if err := os.Symlink(filepath.Join(outsideDir, "does-not-exist.txt"), brokenOutside); err != nil {
			t.Fatalf("os.Symlink() error = %v", err)
		}
		if _, err := ExpandFiles("read @broken-escape.txt", workDir); err == nil {
			t.Fatal("expected error for broken symlink pointing outside workspace")
		}
	})

	t.Run("in_root_relative_symlink_allowed", func(t *testing.T) {
		got, err := ExpandFilesInRoot("read @local-link.md", workDir)
		if err != nil {
			t.Fatalf("ExpandFilesInRoot(local symlink) error = %v", err)
		}
		if !strings.Contains(got, "INSIDE_CONTENT") {
			t.Fatalf("ExpandFilesInRoot(local symlink) = %q, want INSIDE_CONTENT", got)
		}
	})

	t.Run("file_contents_not_reexpanded", func(t *testing.T) {
		selfRef := filepath.Join(workDir, "contains-at.txt")
		if err := os.WriteFile(selfRef, []byte("nested @/etc/passwd and @README.md"), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		got, err := ExpandFilesInRoot("read @contains-at.txt", workDir)
		if err != nil {
			t.Fatalf("ExpandFilesInRoot() error = %v", err)
		}
		if !strings.Contains(got, "nested @/etc/passwd and @README.md") {
			t.Fatalf("unexpected re-expansion: %q", got)
		}
		if strings.Contains(got, "INSIDE_CONTENT") {
			t.Fatalf("file content should not be re-expanded: %q", got)
		}
	})

	t.Run("file_size_limit_enforced", func(t *testing.T) {
		bigFile := filepath.Join(workDir, "big.bin")
		if err := os.WriteFile(bigFile, bytes.Repeat([]byte("a"), DefaultMaxFileBytes+1), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		if _, err := ExpandFilesInRoot("read @big.bin", workDir); err == nil {
			t.Fatal("expected size limit error for oversized file")
		}
	})

	t.Run("total_size_limit_enforced", func(t *testing.T) {
		chunk := bytes.Repeat([]byte("b"), DefaultMaxFileBytes)
		var tokens []string
		for i := 0; i < (DefaultMaxTotalBytes/DefaultMaxFileBytes)+1; i++ {
			name := filepath.Join(workDir, "chunk-"+string(rune('a'+i))+".txt")
			if err := os.WriteFile(name, chunk, 0o644); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			tokens = append(tokens, "@"+filepath.Base(name))
		}
		if _, err := ExpandFilesInRoot(strings.Join(tokens, " "), workDir); err == nil {
			t.Fatal("expected total size limit error")
		}
	})

	t.Run("concurrent_expand_race_safe", func(t *testing.T) {
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := ExpandFilesInRoot("read @README.md and ping @botname", workDir)
				if err != nil {
					t.Errorf("ExpandFilesInRoot() error = %v", err)
					return
				}
				if !strings.Contains(got, "INSIDE_CONTENT") || !strings.Contains(got, "@botname") {
					t.Errorf("unexpected result: %q", got)
				}
			}()
		}
		wg.Wait()
	})
}

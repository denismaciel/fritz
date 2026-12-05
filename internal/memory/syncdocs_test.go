package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncFilesystemDocumentsCreateUpdateDeleteRestore(t *testing.T) {
	root := t.TempDir()
	docPath := filepath.Join(root, "docs", "note.md")
	writeMemoryFile(t, docPath, "sqlite first")

	engine := newTestEngine(t, root)
	results, err := SyncFilesystemDocuments(context.Background(), root, engine)
	if err != nil {
		t.Fatalf("SyncFilesystemDocuments(create) error = %v", err)
	}
	if len(results) != 1 || results[0].Action != "created" {
		t.Fatalf("results = %#v", results)
	}

	hits, err := SearchDocuments(context.Background(), engine, "sqlite", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(sqlite) error = %v", err)
	}
	if len(hits) != 1 || hits[0].Chunk.Path != "docs/note.md" {
		t.Fatalf("hits = %#v", hits)
	}

	writeMemoryFile(t, docPath, "duckdb second")
	results, err = SyncFilesystemDocuments(context.Background(), root, engine)
	if err != nil {
		t.Fatalf("SyncFilesystemDocuments(update) error = %v", err)
	}
	if len(results) != 1 || results[0].Action != "updated" {
		t.Fatalf("results = %#v", results)
	}
	hits, err = SearchDocuments(context.Background(), engine, "duckdb", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(duckdb) error = %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %#v", hits)
	}

	if err := os.Remove(docPath); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	results, err = SyncFilesystemDocuments(context.Background(), root, engine)
	if err != nil {
		t.Fatalf("SyncFilesystemDocuments(delete) error = %v", err)
	}
	if len(results) != 1 || results[0].Action != "missing" {
		t.Fatalf("results = %#v", results)
	}
	hits, err = SearchDocuments(context.Background(), engine, "duckdb", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(after delete) error = %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("hits = %#v", hits)
	}

	writeMemoryFile(t, docPath, "duckdb second")
	results, err = SyncFilesystemDocuments(context.Background(), root, engine)
	if err != nil {
		t.Fatalf("SyncFilesystemDocuments(restore) error = %v", err)
	}
	if len(results) != 1 || results[0].Action != "updated" {
		t.Fatalf("results = %#v", results)
	}
	hits, err = SearchDocuments(context.Background(), engine, "duckdb", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(after restore) error = %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %#v", hits)
	}
}

func TestSyncFilesystemDocumentsSkipsIgnoredDirsAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	writeMemoryFile(t, filepath.Join(root, "docs", "keep.md"), "visible alpine note")
	writeMemoryFile(t, filepath.Join(root, ".git", "config.txt"), "secret gitmetadata")
	writeMemoryFile(t, filepath.Join(root, "node_modules", "pkg", "index.js"), "console.log('ignorednpm')")
	writeMemoryFile(t, filepath.Join(root, "vendor", "dep", "dep.go"), "package ignoredvendor")
	writeMemoryFile(t, filepath.Join(outside, "escape.md"), "outside secret escape")

	if err := os.Symlink(filepath.Join(outside, "escape.md"), filepath.Join(root, "escape-link.md")); err != nil {
		t.Fatalf("Symlink(file) error = %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape-dir")); err != nil {
		t.Fatalf("Symlink(dir) error = %v", err)
	}

	engine := newTestEngine(t, t.TempDir())
	results, err := SyncFilesystemDocuments(context.Background(), root, engine)
	if err != nil {
		t.Fatalf("SyncFilesystemDocuments() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1 (%#v)", len(results), results)
	}

	for _, forbidden := range []string{"gitmetadata", "ignorednpm", "ignoredvendor", "escape"} {
		hits, err := SearchDocuments(context.Background(), engine, forbidden, 5)
		if err != nil {
			t.Fatalf("SearchDocuments(%q) error = %v", forbidden, err)
		}
		if len(hits) != 0 {
			t.Fatalf("forbidden term %q matched %#v", forbidden, hits)
		}
	}

	keepHits, err := SearchDocuments(context.Background(), engine, "alpine", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(alpine) error = %v", err)
	}
	if len(keepHits) != 1 {
		t.Fatalf("keepHits = %#v, want 1", keepHits)
	}
}

func TestSyncFilesystemDocumentsSkipsOversizedFileByDefault(t *testing.T) {
	root := t.TempDir()
	writeMemoryFile(t, filepath.Join(root, "small.md"), "compact obsidian document")
	oversized := make([]byte, 2*1024*1024)
	for i := range oversized {
		oversized[i] = 'a'
	}
	copy(oversized, []byte("oversizedmarker "))
	if err := os.WriteFile(filepath.Join(root, "huge.md"), oversized, 0o644); err != nil {
		t.Fatalf("WriteFile(huge.md) error = %v", err)
	}

	engine := newTestEngine(t, t.TempDir())
	results, err := SyncFilesystemDocuments(context.Background(), root, engine)
	if err != nil {
		t.Fatalf("SyncFilesystemDocuments() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1 (%#v)", len(results), results)
	}
	hits, err := SearchDocuments(context.Background(), engine, "oversizedmarker", 5)
	if err != nil {
		t.Fatalf("SearchDocuments() error = %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("oversized file was indexed: %#v", hits)
	}
}

func TestSyncFilesystemDocumentsWithOptionsBoundsCountAndSize(t *testing.T) {
	root := t.TempDir()
	writeMemoryFile(t, filepath.Join(root, "a.md"), "short alpha")
	writeMemoryFile(t, filepath.Join(root, "b.md"), "short beta")
	writeMemoryFile(t, filepath.Join(root, "c.md"), "short gamma")
	writeMemoryFile(t, filepath.Join(root, "d.md"), "short delta")
	writeMemoryFile(t, filepath.Join(root, "big.md"), "this content exceeds the custom max file size bound by plenty of bytes")

	engine := newTestEngine(t, t.TempDir())
	results, err := SyncFilesystemDocumentsWithOptions(context.Background(), root, engine, SyncFilesystemOptions{
		MaxFileSize: 20,
		MaxFiles:    2,
	})
	if err != nil {
		t.Fatalf("SyncFilesystemDocumentsWithOptions() error = %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2 (%#v)", len(results), results)
	}
}

func TestSyncFilesystemDocumentsRecoversFromTOCTOUAndVanishedFiles(t *testing.T) {
	root := t.TempDir()
	keepPath := filepath.Join(root, "keep.md")
	vanishedPath := filepath.Join(root, "vanished.md")
	writeMemoryFile(t, keepPath, "surviving quartz note")

	engine := newTestEngine(t, t.TempDir())
	files := []SyncDocFile{
		{
			AbsolutePath: vanishedPath,
			DisplayPath:  "vanished.md",
			Title:        "vanished.md",
			SourceKind:   "document",
			Scope:        root,
			Metadata:     map[string]string{"path": "vanished.md"},
		},
		{
			AbsolutePath: keepPath,
			DisplayPath:  "keep.md",
			Title:        "keep.md",
			SourceKind:   "document",
			Scope:        root,
			Metadata:     map[string]string{"path": "keep.md"},
		},
	}

	results, seen, err := syncDocFiles(context.Background(), engine, "filesystem", root, files, DefaultMaxSyncFileBytes)
	if err != nil {
		t.Fatalf("syncDocFiles() error = %v", err)
	}
	if len(results) != 1 || len(seen) != 1 {
		t.Fatalf("results=%d seen=%d, want 1 each", len(results), len(seen))
	}
	if _, ok := seen[keepPath]; !ok {
		t.Fatalf("expected keepPath in seen: %#v", seen)
	}
}

func TestSyncFilesystemDocumentsRespectsCanceledContext(t *testing.T) {
	root := t.TempDir()
	writeMemoryFile(t, filepath.Join(root, "doc.md"), "hello")

	engine := newTestEngine(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SyncFilesystemDocuments(ctx, root, engine); err == nil {
		t.Fatal("SyncFilesystemDocuments(canceled) error = nil, want context.Canceled")
	}
}

func TestReadBoundedRegularFileAndSyncDocFilesHandleSymlinkedRoot(t *testing.T) {
	realRoot := filepath.Join(t.TempDir(), "real-root")
	outside := t.TempDir()
	writeMemoryFile(t, filepath.Join(realRoot, "note.md"), "symlinked root content")
	writeMemoryFile(t, filepath.Join(outside, "secret.md"), "outside secret")

	symlinkRoot := filepath.Join(t.TempDir(), "symlink-root")
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Fatalf("Symlink(root) error = %v", err)
	}
	escapeLink := filepath.Join(realRoot, "escape.md")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), escapeLink); err != nil {
		t.Fatalf("Symlink(escape) error = %v", err)
	}

	noteViaSymlink := filepath.Join(symlinkRoot, "note.md")
	data, info, ok := readBoundedRegularFile(symlinkRoot, noteViaSymlink, DefaultMaxSyncFileBytes)
	if !ok || info == nil || string(data) != "symlinked root content" {
		t.Fatalf("readBoundedRegularFile(valid via symlinked root) = (%q, %v, %v)", string(data), info, ok)
	}

	escapeViaSymlink := filepath.Join(symlinkRoot, "escape.md")
	if _, _, ok := readBoundedRegularFile(symlinkRoot, escapeViaSymlink, DefaultMaxSyncFileBytes); ok {
		t.Fatal("readBoundedRegularFile(escape link under symlinked root) = true, want false")
	}

	engine := newTestEngine(t, t.TempDir())
	results, seen, err := syncDocFiles(context.Background(), engine, "filesystem", symlinkRoot, []SyncDocFile{
		{
			AbsolutePath: noteViaSymlink,
			DisplayPath:  "note.md",
			Title:        "note.md",
			SourceKind:   "document",
			Scope:        symlinkRoot,
			Metadata:     map[string]string{"path": "note.md"},
		},
		{
			AbsolutePath: escapeViaSymlink,
			DisplayPath:  "escape.md",
			Title:        "escape.md",
			SourceKind:   "document",
			Scope:        symlinkRoot,
			Metadata:     map[string]string{"path": "escape.md"},
		},
	}, DefaultMaxSyncFileBytes)
	if err != nil {
		t.Fatalf("syncDocFiles(symlinked root) error = %v", err)
	}
	if len(results) != 1 || len(seen) != 1 {
		t.Fatalf("results=%d seen=%d, want 1 each", len(results), len(seen))
	}
	if _, ok := seen[noteViaSymlink]; !ok {
		t.Fatalf("expected %q in seen: %#v", noteViaSymlink, seen)
	}
}

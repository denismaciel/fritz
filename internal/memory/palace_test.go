package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"fritz/pkg/memorypalace"
	mpsqlite "fritz/pkg/memorypalace/sqlite"
)

func newTestEngine(t *testing.T, root string) *memorypalace.Engine {
	t.Helper()
	adapter, err := mpsqlite.Open(filepath.Join(root, "palace.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = adapter.Close()
	})
	engine, err := memorypalace.NewEngine(adapter, adapter, nil)
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	if err := engine.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return engine
}

func writeMemoryFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
}

func TestIndexDocumentsAndSearchDocuments(t *testing.T) {
	root := t.TempDir()
	writeMemoryFile(t, filepath.Join(root, "MEMORY.md"), "Uses sqlite and gemini embeddings.")
	writeMemoryFile(t, filepath.Join(root, "memory", "2026-04-15.md"), "Plan: add vector search.")

	engine := newTestEngine(t, root)
	if err := IndexDocuments(context.Background(), root, engine); err != nil {
		t.Fatalf("IndexDocuments() error = %v", err)
	}

	hits, err := SearchDocuments(context.Background(), engine, "sqlite", 5)
	if err != nil {
		t.Fatalf("SearchDocuments() error = %v", err)
	}
	if len(hits) == 0 {
		t.Fatalf("hits = %#v", hits)
	}
	if hits[0].Chunk.Path != "MEMORY.md" {
		t.Fatalf("hit = %#v", hits[0])
	}
}

func TestIndexDocumentsUpdatesChangedContentAndTombstonesRemovedFiles(t *testing.T) {
	root := t.TempDir()
	mainPath := filepath.Join(root, "MEMORY.md")
	journalPath := filepath.Join(root, "memory", "2026-04-15.md")
	writeMemoryFile(t, mainPath, "Uses sqlite and gemini embeddings.")
	writeMemoryFile(t, journalPath, "Plan: add vector search.")

	engine := newTestEngine(t, root)
	if err := IndexDocuments(context.Background(), root, engine); err != nil {
		t.Fatalf("IndexDocuments(first) error = %v", err)
	}

	writeMemoryFile(t, mainPath, "Uses duckdb and gemini embeddings.")
	if err := os.Remove(journalPath); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if err := IndexDocuments(context.Background(), root, engine); err != nil {
		t.Fatalf("IndexDocuments(second) error = %v", err)
	}

	duckHits, err := SearchDocuments(context.Background(), engine, "duckdb", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(duckdb) error = %v", err)
	}
	if len(duckHits) == 0 || duckHits[0].Chunk.Path != "MEMORY.md" {
		t.Fatalf("duck hits = %#v", duckHits)
	}

	vectorHits, err := SearchDocuments(context.Background(), engine, "vector", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(vector) error = %v", err)
	}
	if len(vectorHits) != 0 {
		t.Fatalf("vector hits = %#v", vectorHits)
	}
}

func TestIndexDocumentsIsolatesWorkspacesSharingEngine(t *testing.T) {
	dbRoot := t.TempDir()
	wsA := filepath.Join(t.TempDir(), "workspace-a")
	wsB := filepath.Join(t.TempDir(), "workspace-b")
	writeMemoryFile(t, filepath.Join(wsA, "MEMORY.md"), "Workspace alpha uses postgres.")
	writeMemoryFile(t, filepath.Join(wsA, "memory", "2026-04-15.md"), "Alpha journal notes about kafka.")
	writeMemoryFile(t, filepath.Join(wsB, "MEMORY.md"), "Workspace beta uses clickhouse.")
	writeMemoryFile(t, filepath.Join(wsB, "memory", "2026-04-15.md"), "Beta journal notes about nats.")

	engine := newTestEngine(t, dbRoot)
	if err := IndexDocuments(context.Background(), wsA, engine); err != nil {
		t.Fatalf("IndexDocuments(wsA) error = %v", err)
	}
	if err := IndexDocuments(context.Background(), wsB, engine); err != nil {
		t.Fatalf("IndexDocuments(wsB) error = %v", err)
	}

	// Both workspaces' MEMORY.md and journal rows must coexist and remain active.
	syncRows, err := engine.ListSourceSyncByKind(context.Background(), durableMemorySyncKind)
	if err != nil {
		t.Fatalf("ListSourceSyncByKind() error = %v", err)
	}
	if len(syncRows) != 4 {
		t.Fatalf("len(syncRows) = %d, want 4 (%#v)", len(syncRows), syncRows)
	}
	for _, row := range syncRows {
		if row.Status != memorypalace.SyncStatusActive {
			t.Fatalf("sync row %s (%s) status = %q, want active", row.SourceID, row.ExternalRef, row.Status)
		}
	}

	alphaHits, err := SearchDocuments(context.Background(), engine, "postgres", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(postgres) error = %v", err)
	}
	if len(alphaHits) != 1 {
		t.Fatalf("alpha hits = %#v, want 1", alphaHits)
	}

	betaHits, err := SearchDocuments(context.Background(), engine, "clickhouse", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(clickhouse) error = %v", err)
	}
	if len(betaHits) != 1 {
		t.Fatalf("beta hits = %#v, want 1", betaHits)
	}

	// Removing wsA's journal marks only wsA's journal missing; wsB remains untouched.
	if err := os.Remove(filepath.Join(wsA, "memory", "2026-04-15.md")); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if err := IndexDocuments(context.Background(), wsA, engine); err != nil {
		t.Fatalf("IndexDocuments(wsA second) error = %v", err)
	}

	kafkaHits, err := SearchDocuments(context.Background(), engine, "kafka", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(kafka) error = %v", err)
	}
	if len(kafkaHits) != 0 {
		t.Fatalf("kafka hits = %#v, want 0", kafkaHits)
	}

	natsHits, err := SearchDocuments(context.Background(), engine, "nats", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(nats) error = %v", err)
	}
	if len(natsHits) != 1 {
		t.Fatalf("nats hits = %#v, want 1", natsHits)
	}
}

func TestIndexDocumentsIsolatesNestedWorkspacesAndNormalizesRelativePaths(t *testing.T) {
	dbRoot := t.TempDir()
	parentWS := t.TempDir()
	childWS := filepath.Join(parentWS, "subproject")
	writeMemoryFile(t, filepath.Join(parentWS, "MEMORY.md"), "Parent workspace stores redwood.")
	writeMemoryFile(t, filepath.Join(childWS, "MEMORY.md"), "Child workspace stores sequoia.")

	engine := newTestEngine(t, dbRoot)
	if err := IndexDocuments(context.Background(), childWS, engine); err != nil {
		t.Fatalf("IndexDocuments(child) error = %v", err)
	}
	if err := IndexDocuments(context.Background(), parentWS, engine); err != nil {
		t.Fatalf("IndexDocuments(parent) error = %v", err)
	}

	// Indexing parent must not mark child's MEMORY.md missing.
	childHits, err := SearchDocuments(context.Background(), engine, "sequoia", 5)
	if err != nil {
		t.Fatalf("SearchDocuments(sequoia) error = %v", err)
	}
	if len(childHits) != 1 {
		t.Fatalf("child hits = %#v, want 1", childHits)
	}

	// Indexing via relative path resolves to the same canonical source without duplicates.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if err := os.Chdir(parentWS); err != nil {
		t.Fatalf("Chdir() error = %v", err)
	}
	if err := IndexDocuments(context.Background(), ".", engine); err != nil {
		t.Fatalf("IndexDocuments(.) error = %v", err)
	}

	syncRows, err := engine.ListSourceSyncByKind(context.Background(), durableMemorySyncKind)
	if err != nil {
		t.Fatalf("ListSourceSyncByKind() error = %v", err)
	}
	if len(syncRows) != 2 {
		t.Fatalf("len(syncRows) = %d, want 2 (%#v)", len(syncRows), syncRows)
	}
}

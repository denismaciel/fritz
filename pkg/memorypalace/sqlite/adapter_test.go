package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fritz/pkg/memorypalace"
)

func openTestAdapter(t *testing.T) *Adapter {
	t.Helper()
	path := filepath.Join(t.TempDir(), "palace.db")
	adapter, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := adapter.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	t.Cleanup(func() {
		_ = adapter.Close()
	})
	return adapter
}

func seedSourceWithChunk(t *testing.T, adapter *Adapter, sourceID, wing, room, path, content string, status memorypalace.SyncStatus) memorypalace.Chunk {
	t.Helper()
	now := time.Unix(10, 0).UTC()
	src := memorypalace.Source{
		ID:          sourceID,
		Kind:        "document",
		Path:        path,
		Title:       filepath.Base(path),
		ExternalRef: "/tmp/" + sourceID + "/" + path,
		ContentHash: sourceID,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	entry := memorypalace.Entry{
		ID:          "entry-" + sourceID,
		SourceID:    sourceID,
		Seq:         0,
		Kind:        "document_body",
		Text:        content,
		ContentHash: sourceID,
		EventAt:     now,
		CreatedAt:   now,
	}
	chunk := memorypalace.Chunk{
		ID:        "chunk-" + sourceID,
		SourceID:  sourceID,
		Ordinal:   0,
		Kind:      "document_span",
		Wing:      wing,
		Room:      room,
		Path:      path,
		Content:   content,
		CreatedAt: now,
		UpdatedAt: now,
	}
	sync := memorypalace.SourceSync{
		SourceID:      sourceID,
		SyncKind:      "filesystem",
		ExternalRef:   src.ExternalRef,
		LastSeenAt:    now,
		LastScannedAt: now,
		ContentHash:   sourceID,
		Status:        status,
	}
	if err := adapter.ReplaceSourceDocument(
		context.Background(),
		src,
		[]memorypalace.Entry{entry},
		[]memorypalace.Chunk{chunk},
		[]memorypalace.ChunkEntry{{ChunkID: chunk.ID, EntryID: entry.ID, Ordinal: 0}},
		sync,
	); err != nil {
		t.Fatalf("ReplaceSourceDocument(%s) error = %v", sourceID, err)
	}
	return chunk
}

func TestAdapterReplaceSourceDocumentAndKeywordSearch(t *testing.T) {
	adapter := openTestAdapter(t)
	now := time.Unix(10, 0).UTC()
	src := memorypalace.Source{
		ID:          "source-1",
		Kind:        "document",
		Scope:       "workspace",
		Path:        "notes/note.md",
		Title:       "note.md",
		ExternalRef: "/tmp/note.md",
		ContentHash: "abc",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	entries := []memorypalace.Entry{{
		ID:          "entry-1",
		SourceID:    src.ID,
		Seq:         0,
		Kind:        "document_body",
		Text:        "prefers sqlite with fts",
		ContentHash: "abc",
		EventAt:     now,
		CreatedAt:   now,
	}}
	chunks := []memorypalace.Chunk{{
		ID:        "chunk-1",
		SourceID:  src.ID,
		Ordinal:   0,
		Kind:      "document_span",
		Wing:      "durable-memory",
		Room:      "general",
		Path:      "notes/note.md",
		Content:   "prefers sqlite with fts",
		StartSeq:  0,
		EndSeq:    0,
		CreatedAt: now,
		UpdatedAt: now,
	}}
	links := []memorypalace.ChunkEntry{{ChunkID: "chunk-1", EntryID: "entry-1", Ordinal: 0}}
	sync := memorypalace.SourceSync{
		SourceID:      src.ID,
		SyncKind:      "filesystem",
		ExternalRef:   "/tmp/note.md",
		LastSeenAt:    now,
		LastScannedAt: now,
		ContentHash:   "abc",
		Status:        memorypalace.SyncStatusActive,
	}
	if err := adapter.ReplaceSourceDocument(context.Background(), src, entries, chunks, links, sync); err != nil {
		t.Fatalf("ReplaceSourceDocument() error = %v", err)
	}

	gotSource, err := adapter.GetSource(context.Background(), src.ID)
	if err != nil {
		t.Fatalf("GetSource() error = %v", err)
	}
	if gotSource.ExternalRef != src.ExternalRef || gotSource.Scope != src.Scope {
		t.Fatalf("source = %#v", gotSource)
	}

	gotEntries, err := adapter.ListEntries(context.Background(), src.ID)
	if err != nil {
		t.Fatalf("ListEntries() error = %v", err)
	}
	if len(gotEntries) != 1 || gotEntries[0].Text != "prefers sqlite with fts" {
		t.Fatalf("entries = %#v", gotEntries)
	}

	gotSync, err := adapter.GetSourceSyncByExternalRef(context.Background(), "filesystem", "/tmp/note.md")
	if err != nil {
		t.Fatalf("GetSourceSyncByExternalRef() error = %v", err)
	}
	if gotSync.Status != memorypalace.SyncStatusActive {
		t.Fatalf("sync = %#v", gotSync)
	}

	gotChunk, err := adapter.GetChunk(context.Background(), "chunk-1")
	if err != nil {
		t.Fatalf("GetChunk() error = %v", err)
	}
	if gotChunk.Content != "prefers sqlite with fts" || gotChunk.Kind != "document_span" {
		t.Fatalf("chunk = %#v", gotChunk)
	}

	hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query: "sqlite",
		Mode:  memorypalace.SearchModeKeyword,
		Limit: 3,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(hits) != 1 || hits[0].Chunk.ID != "chunk-1" {
		t.Fatalf("hits = %#v", hits)
	}
}

func TestAdapterFTS5SpecialCharacterQueries(t *testing.T) {
	adapter := openTestAdapter(t)
	seedSourceWithChunk(t, adapter, "s1", "docs", "general", "docs/note.md",
		"uses sqlite-vec on 2026-04-15 in /a/b.go and docs/note.md at http://example.com:8080", memorypalace.SyncStatusActive)
	seedSourceWithChunk(t, adapter, "s2", "docs", "general", "ops.md",
		"literal NEAR NOT AND OR operators plus café-bar", memorypalace.SyncStatusActive)

	cases := []struct {
		query   string
		wantID  string
		wantHit bool
	}{
		{query: "sqlite-vec", wantID: "chunk-s1", wantHit: true},
		{query: "2026-04-15", wantID: "chunk-s1", wantHit: true},
		{query: "/a/b.go", wantID: "chunk-s1", wantHit: true},
		{query: "docs/note.md", wantID: "chunk-s1", wantHit: true},
		{query: "http:", wantID: "chunk-s1", wantHit: true},
		{query: "http://example.com:8080", wantID: "chunk-s1", wantHit: true},
		{query: "NEAR", wantID: "chunk-s2", wantHit: true},
		{query: "NOT", wantID: "chunk-s2", wantHit: true},
		{query: "AND", wantID: "chunk-s2", wantHit: true},
		{query: "OR", wantID: "chunk-s2", wantHit: true},
		{query: "NEAR NOT AND OR", wantID: "chunk-s2", wantHit: true},
		{query: "café-bar", wantID: "chunk-s2", wantHit: true},
		{query: `"sqlite`, wantID: "chunk-s1", wantHit: true},
		{query: `"unbalanced sqlite`, wantHit: false},
		{query: `(sqlite-vec)`, wantID: "chunk-s1", wantHit: true},
		{query: `sqlite*`, wantID: "chunk-s1", wantHit: true},
		{query: `^sqlite`, wantID: "chunk-s1", wantHit: true},
		{query: `foo:bar`, wantHit: false},
		{query: `NEAR/5`, wantHit: false},
		{query: `"""`, wantHit: false},
		{query: `---`, wantHit: false},
		{query: `///`, wantHit: false},
		{query: `()`, wantHit: false},
		{query: "sqlite\x00vec", wantID: "chunk-s1", wantHit: true},
	}

	for _, tc := range cases {
		hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
			Query: tc.query,
			Mode:  memorypalace.SearchModeKeyword,
			Limit: 5,
		})
		if err != nil {
			t.Fatalf("Search(%q) returned unexpected syntax error: %v", tc.query, err)
		}
		if tc.wantHit {
			if len(hits) == 0 || hits[0].Chunk.ID != tc.wantID {
				t.Fatalf("Search(%q) hits = %#v, want top hit %q", tc.query, hits, tc.wantID)
			}
		}
	}
}

func TestAdapterHybridSearchFallsBackToVectorOnKeywordError(t *testing.T) {
	adapter := openTestAdapter(t)
	if !adapter.caps.Vector {
		t.Skip("sqlite-vec unavailable in test env")
	}
	c1 := seedSourceWithChunk(t, adapter, "s1", "docs", "general", "a.md", "alpha", memorypalace.SyncStatusActive)
	if err := adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
		{Chunk: c1, Vector: []float32{1, 0, 0}, Embedder: "test-model"},
	}); err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}
	// Simulate an FTS5 failure by dropping chunks_fts.
	if _, err := adapter.db.ExecContext(context.Background(), `DROP TABLE chunks_fts`); err != nil {
		t.Fatalf("DROP TABLE chunks_fts error = %v", err)
	}
	hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query:       "alpha",
		QueryVector: []float32{1, 0, 0},
		Embedder:    "test-model",
		Mode:        memorypalace.SearchModeHybrid,
		Limit:       3,
	})
	if err != nil {
		t.Fatalf("hybrid Search() should fall back to vector on keyword error, got err = %v", err)
	}
	if len(hits) != 1 || hits[0].Chunk.ID != c1.ID {
		t.Fatalf("fallback hits = %#v, want %q", hits, c1.ID)
	}
}

func TestAdapterBM25ScoreMonotonic(t *testing.T) {
	adapter := openTestAdapter(t)
	seedSourceWithChunk(t, adapter, "high-tf", "docs", "general", "high.md",
		"zebra zebra zebra zebra zebra zebra", memorypalace.SyncStatusActive)
	seedSourceWithChunk(t, adapter, "low-tf", "docs", "general", "low.md",
		"zebra and many other unrelated filler words about storage engines and networks", memorypalace.SyncStatusActive)
	// Add extra docs so IDF is well-defined and distinct.
	for i := 0; i < 5; i++ {
		seedSourceWithChunk(t, adapter, fmt.Sprintf("bg-%d", i), "docs", "general", fmt.Sprintf("bg%d.md", i),
			"background document without target term", memorypalace.SyncStatusActive)
	}

	hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query: "zebra",
		Mode:  memorypalace.SearchModeKeyword,
		Limit: 5,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("len(hits) = %d, want 2", len(hits))
	}
	if hits[0].Chunk.ID != "chunk-high-tf" {
		t.Fatalf("hits[0] = %q, want chunk-high-tf", hits[0].Chunk.ID)
	}
	if !(hits[0].Score > hits[1].Score) {
		t.Fatalf("BM25 score inverted: hits[0].Score=%v <= hits[1].Score=%v", hits[0].Score, hits[1].Score)
	}
	if !(hits[0].KeywordScore > hits[1].KeywordScore) {
		t.Fatalf("KeywordScore inverted: hits[0]=%v <= hits[1]=%v", hits[0].KeywordScore, hits[1].KeywordScore)
	}
	for i, hit := range hits {
		if hit.Score <= 0 || hit.Score >= 1 {
			t.Fatalf("hit[%d].Score = %v, want strictly in (0, 1)", i, hit.Score)
		}
	}
}

func TestAdapterKeywordSearchNoFilterStarvation(t *testing.T) {
	adapter := openTestAdapter(t)
	for i := 0; i < 20; i++ {
		seedSourceWithChunk(t, adapter, fmt.Sprintf("a-%02d", i), "a", "room1", fmt.Sprintf("a/doc%02d.md", i),
			"needle needle needle needle", memorypalace.SyncStatusActive)
	}
	seedSourceWithChunk(t, adapter, "b-01", "b", "room2", "b/100%_exact/note1.md",
		"needle once with filler text", memorypalace.SyncStatusActive)
	seedSourceWithChunk(t, adapter, "b-02", "b", "room2", "b/100%_exact/note2.md",
		"needle once with more filler text", memorypalace.SyncStatusActive)

	hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query: "needle",
		Mode:  memorypalace.SearchModeKeyword,
		Limit: 2,
		Filter: memorypalace.SearchFilter{
			Wing: "b",
		},
	})
	if err != nil {
		t.Fatalf("Search(wing=b) error = %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("wing=b starved: got %d hits, want 2", len(hits))
	}

	// Verify PathPrefix with SQL LIKE metacharacters (% and _) matches literally.
	prefixHits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query: "needle",
		Mode:  memorypalace.SearchModeKeyword,
		Limit: 5,
		Filter: memorypalace.SearchFilter{
			PathPrefix: "b/100%_exact/",
		},
	})
	if err != nil {
		t.Fatalf("Search(pathPrefix) error = %v", err)
	}
	if len(prefixHits) != 2 {
		t.Fatalf("pathPrefix hits = %d, want 2", len(prefixHits))
	}

	// Verify SourceID + Room filters push down cleanly.
	srcHits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query: "needle",
		Mode:  memorypalace.SearchModeKeyword,
		Limit: 2,
		Filter: memorypalace.SearchFilter{
			SourceID: "b-02",
			Room:     "room2",
		},
	})
	if err != nil {
		t.Fatalf("Search(source+room) error = %v", err)
	}
	if len(srcHits) != 1 || srcHits[0].Chunk.ID != "chunk-b-02" {
		t.Fatalf("source+room hits = %#v", srcHits)
	}
}

func TestAdapterVectorSearchNoKNNStarvationAndInactiveExclusion(t *testing.T) {
	adapter := openTestAdapter(t)
	if !adapter.caps.Vector {
		t.Skip("sqlite-vec unavailable in test env")
	}
	var records []memorypalace.IndexRecord
	// 20 close vectors in wing "a" (10 active, 10 missing/tombstoned).
	for i := 0; i < 20; i++ {
		status := memorypalace.SyncStatusActive
		if i >= 10 {
			status = memorypalace.SyncStatusMissing
		}
		c := seedSourceWithChunk(t, adapter, fmt.Sprintf("va-%02d", i), "a", "r1", fmt.Sprintf("a/%02d.md", i),
			"vector item", status)
		records = append(records, memorypalace.IndexRecord{
			Chunk:    c,
			Vector:   []float32{1.0, float32(i) * 0.001, 0},
			Embedder: "vmodel",
		})
	}
	// 2 farther active vectors in wing "b".
	cb1 := seedSourceWithChunk(t, adapter, "vb-01", "b", "r2", "b/1.md", "target one", memorypalace.SyncStatusActive)
	cb2 := seedSourceWithChunk(t, adapter, "vb-02", "b", "r2", "b/2.md", "target two", memorypalace.SyncStatusActive)
	records = append(records,
		memorypalace.IndexRecord{Chunk: cb1, Vector: []float32{0.5, 0.5, 0}, Embedder: "vmodel"},
		memorypalace.IndexRecord{Chunk: cb2, Vector: []float32{0.4, 0.6, 0}, Embedder: "vmodel"},
	)
	if err := adapter.Upsert(context.Background(), records); err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}

	// Filtered by Wing="b" with Limit=2 (20 closer rows in Wing="a" > 5*Limit=10).
	hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query:       "target",
		QueryVector: []float32{1, 0, 0},
		Embedder:    "vmodel",
		Mode:        memorypalace.SearchModeVector,
		Limit:       2,
		Filter:      memorypalace.SearchFilter{Wing: "b"},
	})
	if err != nil {
		t.Fatalf("vector Search(wing=b) error = %v", err)
	}
	if len(hits) != 2 || hits[0].Chunk.ID != cb1.ID || hits[1].Chunk.ID != cb2.ID {
		t.Fatalf("wing=b vector hits = %#v, want [%s, %s]", hits, cb1.ID, cb2.ID)
	}

	// Mark all wing "a" sources missing/tombstoned so 20 nearest vectors are inactive.
	for i := 0; i < 10; i++ {
		if err := adapter.MarkSourceMissing(context.Background(), "filesystem", fmt.Sprintf("/tmp/va-%02d/a/%02d.md", i, i), time.Unix(50, 0).UTC()); err != nil {
			t.Fatalf("MarkSourceMissing() error = %v", err)
		}
	}
	activeHits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query:       "target",
		QueryVector: []float32{1, 0, 0},
		Embedder:    "vmodel",
		Mode:        memorypalace.SearchModeVector,
		Limit:       2,
	})
	if err != nil {
		t.Fatalf("vector Search(active only) error = %v", err)
	}
	if len(activeHits) != 2 || activeHits[0].Chunk.ID != cb1.ID || activeHits[1].Chunk.ID != cb2.ID {
		t.Fatalf("active vector hits after 20 inactive = %#v", activeHits)
	}

	// Verify filtered fallback using vec_distance_L2 directly.
	blob, err := serializeVector([]float32{1, 0, 0})
	if err != nil {
		t.Fatalf("serializeVector() error = %v", err)
	}
	fbHits, err := adapter.searchVectorFilteredFallback(context.Background(), blob, memorypalace.SearchRequest{
		Query:       "target",
		QueryVector: []float32{1, 0, 0},
		Limit:       2,
		Filter:      memorypalace.SearchFilter{Wing: "b"},
	})
	if err != nil {
		t.Fatalf("searchVectorFilteredFallback() error = %v", err)
	}
	if len(fbHits) != 2 || fbHits[0].Chunk.ID != cb1.ID || fbHits[1].Chunk.ID != cb2.ID {
		t.Fatalf("fallback hits = %#v", fbHits)
	}
}

func TestAdapterVectorReUpsertNoCapAndIntegrity(t *testing.T) {
	t.Run("re-upsert replaces vector without constraint error", func(t *testing.T) {
		adapter := openTestAdapter(t)
		if !adapter.caps.Vector {
			t.Skip("sqlite-vec unavailable in test env")
		}
		c1 := seedSourceWithChunk(t, adapter, "s1", "docs", "r1", "a.md", "alpha", memorypalace.SyncStatusActive)
		c2 := seedSourceWithChunk(t, adapter, "s2", "docs", "r1", "b.md", "beta", memorypalace.SyncStatusActive)

		if err := adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
			{Chunk: c1, Vector: []float32{1, 0, 0}, Embedder: "model-v1"},
			{Chunk: c2, Vector: []float32{0, 1, 0}, Embedder: "model-v1"},
		}); err != nil {
			t.Fatalf("initial Upsert() error = %v", err)
		}
		// Re-upsert c1 to match [0, 0, 1].
		if err := adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
			{Chunk: c1, Vector: []float32{0, 0, 1}, Embedder: "model-v1"},
		}); err != nil {
			t.Fatalf("re-Upsert() error = %v", err)
		}
		hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
			Query:       "test",
			QueryVector: []float32{0, 0, 1},
			Embedder:    "model-v1",
			Mode:        memorypalace.SearchModeVector,
			Limit:       1,
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(hits) != 1 || hits[0].Chunk.ID != c1.ID || hits[0].VectorDistance > 1e-5 {
			t.Fatalf("re-upserted hit = %#v, want c1 with distance ~0", hits)
		}

		// Dimension mismatch on upsert fails cleanly.
		err = adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
			{Chunk: c1, Vector: []float32{1, 0, 0, 0}, Embedder: "model-v1"},
		})
		if !errors.Is(err, memorypalace.ErrInvalidRequest) {
			t.Fatalf("dim mismatch Upsert() error = %v, want ErrInvalidRequest", err)
		}

		// Embedder model mismatch (same dimension!) on upsert fails cleanly.
		err = adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
			{Chunk: c1, Vector: []float32{1, 0, 0}, Embedder: "model-v2"},
		})
		if !errors.Is(err, memorypalace.ErrInvalidRequest) {
			t.Fatalf("embedder mismatch Upsert() error = %v, want ErrInvalidRequest", err)
		}

		// Inconsistent dimensions within a single batch fail cleanly.
		err = adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
			{Chunk: c1, Vector: []float32{1, 0, 0}, Embedder: "model-v1"},
			{Chunk: c2, Vector: []float32{1, 0}, Embedder: "model-v1"},
		})
		if !errors.Is(err, memorypalace.ErrInvalidRequest) {
			t.Fatalf("mixed-dim batch Upsert() error = %v, want ErrInvalidRequest", err)
		}

		// Query vector dimension mismatch fails cleanly.
		_, err = adapter.Search(context.Background(), memorypalace.SearchRequest{
			Query:       "test",
			QueryVector: []float32{1, 0},
			Embedder:    "model-v1",
			Mode:        memorypalace.SearchModeVector,
		})
		if !errors.Is(err, memorypalace.ErrInvalidRequest) {
			t.Fatalf("query dim mismatch Search() error = %v, want ErrInvalidRequest", err)
		}

		// Query embedder mismatch fails cleanly.
		_, err = adapter.Search(context.Background(), memorypalace.SearchRequest{
			Query:       "test",
			QueryVector: []float32{1, 0, 0},
			Embedder:    "model-v2",
			Mode:        memorypalace.SearchModeVector,
		})
		if !errors.Is(err, memorypalace.ErrInvalidRequest) {
			t.Fatalf("query embedder mismatch Search() error = %v, want ErrInvalidRequest", err)
		}
	})

	t.Run("atomic ensureVectorTable rollback leaves no desynced metadata", func(t *testing.T) {
		adapter := openTestAdapter(t)
		if !adapter.caps.Vector {
			t.Skip("sqlite-vec unavailable in test env")
		}
		tx, err := adapter.db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx() error = %v", err)
		}
		if err := adapter.ensureVectorTableTx(context.Background(), tx, 3, "model-a"); err != nil {
			_ = tx.Rollback()
			t.Fatalf("ensureVectorTableTx() error = %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("Rollback() error = %v", err)
		}
		dim, name, err := adapter.vectorMeta(context.Background())
		if err != nil {
			t.Fatalf("vectorMeta() error = %v", err)
		}
		if dim != 0 || name != "" {
			t.Fatalf("rolled-back vectorMeta = (%d, %q), want (0, '')", dim, name)
		}
		// Subsequent upsert with a different dimension (4) must succeed cleanly.
		c1 := seedSourceWithChunk(t, adapter, "s-rb", "docs", "r1", "rb.md", "rollback ok", memorypalace.SyncStatusActive)
		if err := adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
			{Chunk: c1, Vector: []float32{1, 0, 0, 0}, Embedder: "model-b"},
		}); err != nil {
			t.Fatalf("Upsert(dim=4) after rollback error = %v", err)
		}
	})

	t.Run("no vector capability skips vector writes gracefully", func(t *testing.T) {
		adapter := openTestAdapter(t)
		adapter.caps.Vector = false
		c1 := seedSourceWithChunk(t, adapter, "s1", "docs", "r1", "a.md", "alpha", memorypalace.SyncStatusActive)
		if err := adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
			{Chunk: c1, Vector: []float32{1, 0, 0}, Embedder: "model-v1"},
		}); err != nil {
			t.Fatalf("Upsert() with !caps.Vector error = %v, want nil", err)
		}
	})
}

func TestAdapterMarkSourceMissingExcludesDefaultSearch(t *testing.T) {
	adapter := openTestAdapter(t)
	t1 := time.Unix(10, 0).UTC()
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	src := memorypalace.Source{
		ID:          "source-1",
		Kind:        "document",
		Path:        "note.md",
		Title:       "note.md",
		ExternalRef: "/tmp/note.md",
		ContentHash: "abc",
		CreatedAt:   t1,
		UpdatedAt:   t1,
	}
	entries := []memorypalace.Entry{{
		ID:          "entry-1",
		SourceID:    src.ID,
		Seq:         0,
		Kind:        "document_body",
		Text:        "prefers sqlite with fts",
		ContentHash: "abc",
		EventAt:     t1,
		CreatedAt:   t1,
	}}
	chunks := []memorypalace.Chunk{{
		ID:        "chunk-1",
		SourceID:  src.ID,
		Ordinal:   0,
		Kind:      "document_span",
		Wing:      "documents",
		Room:      "general",
		Path:      "note.md",
		Content:   "prefers sqlite with fts",
		StartSeq:  0,
		EndSeq:    0,
		CreatedAt: t1,
		UpdatedAt: t1,
	}}
	if err := adapter.ReplaceSourceDocument(context.Background(), src, entries, chunks, nil, memorypalace.SourceSync{
		SourceID:      src.ID,
		SyncKind:      "filesystem",
		ExternalRef:   "/tmp/note.md",
		LastSeenAt:    t1,
		LastScannedAt: t1,
		ContentHash:   "abc",
		Status:        memorypalace.SyncStatusActive,
	}); err != nil {
		t.Fatalf("ReplaceSourceDocument() error = %v", err)
	}
	if err := adapter.MarkSourceMissing(context.Background(), "filesystem", "/tmp/note.md", t2); err != nil {
		t.Fatalf("MarkSourceMissing() error = %v", err)
	}

	gotSync, err := adapter.GetSourceSync(context.Background(), src.ID)
	if err != nil {
		t.Fatalf("GetSourceSync() error = %v", err)
	}
	if gotSync.Status != memorypalace.SyncStatusMissing {
		t.Fatalf("status = %q, want missing", gotSync.Status)
	}
	if !gotSync.LastSeenAt.Equal(t1) {
		t.Fatalf("MarkSourceMissing overwrote LastSeenAt: got %v, want %v", gotSync.LastSeenAt, t1)
	}
	if !gotSync.LastScannedAt.Equal(t2) {
		t.Fatalf("LastScannedAt = %v, want %v", gotSync.LastScannedAt, t2)
	}

	// Tombstoned status must NOT be downgraded to missing and LastSeenAt must stay t1.
	gotSync.Status = memorypalace.SyncStatusTombstoned
	if err := adapter.UpsertSourceSync(context.Background(), gotSync); err != nil {
		t.Fatalf("UpsertSourceSync(tombstoned) error = %v", err)
	}
	if err := adapter.MarkSourceMissing(context.Background(), "filesystem", "/tmp/note.md", t3); err != nil {
		t.Fatalf("MarkSourceMissing(tombstoned) error = %v", err)
	}
	afterTombstone, err := adapter.GetSourceSync(context.Background(), src.ID)
	if err != nil {
		t.Fatalf("GetSourceSync(tombstoned) error = %v", err)
	}
	if afterTombstone.Status != memorypalace.SyncStatusTombstoned {
		t.Fatalf("MarkSourceMissing downgraded tombstone to %q", afterTombstone.Status)
	}
	if !afterTombstone.LastSeenAt.Equal(t1) {
		t.Fatalf("LastSeenAt changed on tombstone: got %v, want %v", afterTombstone.LastSeenAt, t1)
	}
	if !afterTombstone.LastScannedAt.Equal(t3) {
		t.Fatalf("LastScannedAt = %v, want %v", afterTombstone.LastScannedAt, t3)
	}

	hits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query: "sqlite",
		Mode:  memorypalace.SearchModeKeyword,
		Limit: 3,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("hits = %#v", hits)
	}

	hits, err = adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query: "sqlite",
		Mode:  memorypalace.SearchModeKeyword,
		Limit: 3,
		Filter: memorypalace.SearchFilter{
			IncludeInactive: true,
		},
	})
	if err != nil {
		t.Fatalf("Search(include inactive) error = %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %#v", hits)
	}
}

func TestAdapterPragmasSurviveConnectionReconnect(t *testing.T) {
	// Include spaces in the path to verify URI encoding in buildDSN.
	path := filepath.Join(t.TempDir(), "dir with spaces", "palace.db")
	adapter, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer adapter.Close()
	if err := adapter.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}

	// Force the connection pool to drop and recreate connections.
	adapter.db.SetMaxIdleConns(0)

	var fk int
	if err := adapter.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys error = %v", err)
	}
	if fk != 1 {
		t.Fatalf("PRAGMA foreign_keys after reconnect = %d, want 1", fk)
	}
	var busy int
	if err := adapter.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatalf("PRAGMA busy_timeout error = %v", err)
	}
	if busy != 5000 {
		t.Fatalf("PRAGMA busy_timeout after reconnect = %d, want 5000", busy)
	}
	var journal string
	if err := adapter.db.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		t.Fatalf("PRAGMA journal_mode error = %v", err)
	}
	if !strings.EqualFold(journal, "wal") {
		t.Fatalf("PRAGMA journal_mode = %q, want wal", journal)
	}

	// Also verify :memory: open works with PRAGMAs enabled.
	memAdapter, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) error = %v", err)
	}
	defer memAdapter.Close()
	if err := memAdapter.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf(":memory: PRAGMA foreign_keys = %d, err = %v", fk, err)
	}
}

func TestAdapterGetChunksBatchedPreservesOrderAndLargeBatch(t *testing.T) {
	adapter := openTestAdapter(t)
	now := time.Unix(10, 0).UTC()
	src := memorypalace.Source{ID: "src-big", Kind: "document", Path: "big.md", CreatedAt: now, UpdatedAt: now}
	const total = 550 // exceeds chunkBatchSize (500)
	chunks := make([]memorypalace.Chunk, total)
	ids := make([]string, 0, total+2)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("chunk-%04d", i)
		chunks[i] = memorypalace.Chunk{
			ID:        id,
			SourceID:  src.ID,
			Ordinal:   i,
			Kind:      "document_span",
			Wing:      "docs",
			Room:      "general",
			Path:      "big.md",
			Content:   fmt.Sprintf("content %d", i),
			CreatedAt: now,
			UpdatedAt: now,
		}
	}
	if err := adapter.UpsertSource(context.Background(), src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	if err := adapter.ReplaceChunks(context.Background(), src.ID, chunks); err != nil {
		t.Fatalf("ReplaceChunks() error = %v", err)
	}

	// Request in reverse order with a missing ID and a duplicate ID.
	ids = append(ids, "missing-id")
	for i := total - 1; i >= 0; i-- {
		ids = append(ids, fmt.Sprintf("chunk-%04d", i))
	}
	ids = append(ids, "chunk-0000")

	got, err := adapter.GetChunks(context.Background(), ids)
	if err != nil {
		t.Fatalf("GetChunks() error = %v", err)
	}
	if len(got) != total+1 {
		t.Fatalf("len(got) = %d, want %d", len(got), total+1)
	}
	if got[0].ID != fmt.Sprintf("chunk-%04d", total-1) || got[total-1].ID != "chunk-0000" || got[total].ID != "chunk-0000" {
		t.Fatalf("order mismatch: first=%s last2=%s,%s", got[0].ID, got[total-1].ID, got[total].ID)
	}
}

func TestAdapterEngineEndToEndSyncFailureRecoveryAndNoOrphans(t *testing.T) {
	adapter := openTestAdapter(t)
	if !adapter.caps.Vector {
		t.Skip("sqlite-vec unavailable in test env")
	}

	var shouldFail bool
	var embedCalls int
	embedder := testEmbedder{
		dim:  3,
		name: "e2e-model",
		fn: func(_ context.Context, texts []string) ([][]float32, error) {
			embedCalls++
			if shouldFail {
				return nil, errors.New("upstream embed error")
			}
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0, 0}
			}
			return out, nil
		},
	}
	engine, err := memorypalace.NewEngine(adapter, adapter, embedder)
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}

	req := memorypalace.SyncSource{
		SyncKind:    "filesystem",
		ExternalRef: "/tmp/e2e.md",
		Path:        "e2e.md",
		SourceKind:  "document",
		Content:     "alpha version one",
		SeenAt:      time.Unix(10, 0).UTC(),
	}

	// 1. Initial sync fails embedding -> keyword searchable, LastError set, 0 vec rows.
	shouldFail = true
	res1, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(1) error = %v", err)
	}
	if res1.IndexError == "" {
		t.Fatalf("expected IndexError on fail")
	}
	kwHits, err := engine.Search(context.Background(), memorypalace.SearchRequest{Query: "alpha", Mode: memorypalace.SearchModeKeyword})
	if err != nil || len(kwHits) != 1 {
		t.Fatalf("keyword search after embed failure: hits=%#v err=%v", kwHits, err)
	}

	// 2. Identical content sync succeeds -> retries, vectors indexed, LastError cleared.
	shouldFail = false
	res2, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(2) error = %v", err)
	}
	if res2.Action != "updated" || res2.IndexError != "" {
		t.Fatalf("res2 = %#v", res2)
	}
	vecHits, err := engine.Search(context.Background(), memorypalace.SearchRequest{Query: "alpha", Mode: memorypalace.SearchModeVector})
	if err != nil || len(vecHits) != 1 {
		t.Fatalf("vector search after recovery: hits=%#v err=%v", vecHits, err)
	}

	// 3. Identical content again -> unchanged, embedder not called.
	callsBefore := embedCalls
	res3, err := engine.SyncDocument(context.Background(), req)
	if err != nil || res3.Action != "unchanged" || embedCalls != callsBefore {
		t.Fatalf("res3 = %#v err=%v calls=%d/%d", res3, err, embedCalls, callsBefore)
	}

	// 4. Content updated + embedder fails -> old stale vectors cleaned up (0 orphans!), LastError set.
	shouldFail = true
	req.Content = "beta version two"
	res4, err := engine.SyncDocument(context.Background(), req)
	if err != nil || res4.IndexError == "" {
		t.Fatalf("res4 = %#v err=%v", res4, err)
	}
	var orphanCount int
	if err := adapter.db.QueryRow(`SELECT COUNT(*) FROM chunk_vec WHERE source_id = ?`, res1.SourceID).Scan(&orphanCount); err != nil {
		t.Fatalf("count chunk_vec error = %v", err)
	}
	if orphanCount != 0 {
		t.Fatalf("found %d orphan vectors in chunk_vec after failed update", orphanCount)
	}

	// 5. Retry updated content when embedder recovers -> vector search works for new content.
	shouldFail = false
	res5, err := engine.SyncDocument(context.Background(), req)
	if err != nil || res5.IndexError != "" {
		t.Fatalf("res5 = %#v err=%v", res5, err)
	}
	vecHits2, err := engine.Search(context.Background(), memorypalace.SearchRequest{Query: "beta", Mode: memorypalace.SearchModeVector})
	if err != nil || len(vecHits2) != 1 || vecHits2[0].Chunk.Content != "beta version two" {
		t.Fatalf("vecHits2 = %#v err=%v", vecHits2, err)
	}

	// 6. RebuildSource on a source without source_sync row -> no FK violation.
	now := time.Unix(20, 0).UTC()
	noSyncSrc := memorypalace.Source{ID: "nosync-src", Kind: "document", Path: "ns.md", CreatedAt: now, UpdatedAt: now}
	if err := adapter.UpsertSource(context.Background(), noSyncSrc); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	if err := adapter.ReplaceEntries(context.Background(), noSyncSrc.ID, []memorypalace.Entry{{
		ID:        "ns-entry",
		SourceID:  noSyncSrc.ID,
		Seq:       0,
		Kind:      "document_body",
		Text:      "no sync row rebuild",
		EventAt:   now,
		CreatedAt: now,
	}}); err != nil {
		t.Fatalf("ReplaceEntries() error = %v", err)
	}
	if err := engine.RebuildSource(context.Background(), noSyncSrc.ID); err != nil {
		t.Fatalf("RebuildSource(no sync row) error = %v", err)
	}
}

type testEmbedder struct {
	fn   func(ctx context.Context, texts []string) ([][]float32, error)
	dim  int
	name string
}

func (e testEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return e.fn(ctx, texts)
}
func (e testEmbedder) Dim() int     { return e.dim }
func (e testEmbedder) Name() string { return e.name }

func TestAdapterDeleteSourceRemovesRows(t *testing.T) {
	adapter := openTestAdapter(t)
	now := time.Unix(10, 0).UTC()
	src := memorypalace.Source{
		ID:          "source-1",
		Kind:        "document",
		Path:        "note.md",
		Title:       "note.md",
		ExternalRef: "/tmp/note.md",
		ContentHash: "abc",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := adapter.ReplaceSourceDocument(context.Background(), src, []memorypalace.Entry{{
		ID:          "entry-1",
		SourceID:    src.ID,
		Seq:         0,
		Kind:        "document_body",
		Text:        "hello",
		ContentHash: "abc",
		EventAt:     now,
		CreatedAt:   now,
	}}, []memorypalace.Chunk{{
		ID:        "chunk-1",
		SourceID:  src.ID,
		Ordinal:   0,
		Kind:      "document_span",
		Wing:      "documents",
		Room:      "general",
		Path:      "note.md",
		Content:   "hello",
		CreatedAt: now,
		UpdatedAt: now,
	}}, nil, memorypalace.SourceSync{
		SourceID:      src.ID,
		SyncKind:      "filesystem",
		ExternalRef:   "/tmp/note.md",
		LastSeenAt:    now,
		LastScannedAt: now,
		ContentHash:   "abc",
		Status:        memorypalace.SyncStatusActive,
	}); err != nil {
		t.Fatalf("ReplaceSourceDocument() error = %v", err)
	}
	if err := adapter.DeleteSource(context.Background(), src.ID); err != nil {
		t.Fatalf("DeleteSource() error = %v", err)
	}
	_, err := adapter.GetChunk(context.Background(), "chunk-1")
	if !errors.Is(err, memorypalace.ErrNotFound) {
		t.Fatalf("GetChunk() error = %v, want ErrNotFound", err)
	}
	_, err = adapter.GetSourceSync(context.Background(), src.ID)
	if !errors.Is(err, memorypalace.ErrNotFound) {
		t.Fatalf("GetSourceSync() error = %v, want ErrNotFound", err)
	}
}

func TestAdapterVectorAndHybridSearch(t *testing.T) {
	adapter := openTestAdapter(t)
	if !adapter.caps.Vector {
		t.Skip("sqlite-vec unavailable in test env")
	}
	now := time.Unix(10, 0).UTC()
	src := memorypalace.Source{
		ID:          "source-1",
		Kind:        "document",
		Path:        "note.md",
		Title:       "note.md",
		ExternalRef: "/tmp/note.md",
		ContentHash: "abc",
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	chunks := []memorypalace.Chunk{
		{ID: "chunk-1", SourceID: src.ID, Ordinal: 0, Kind: "document_span", Path: "note.md", Content: "sqlite search", Wing: "documents", Room: "general", CreatedAt: now, UpdatedAt: now},
		{ID: "chunk-2", SourceID: src.ID, Ordinal: 1, Kind: "document_span", Path: "note.md", Content: "duckdb batch", Wing: "documents", Room: "general", CreatedAt: now, UpdatedAt: now},
	}
	if err := adapter.ReplaceSourceDocument(context.Background(), src, []memorypalace.Entry{{
		ID:          "entry-1",
		SourceID:    src.ID,
		Seq:         0,
		Kind:        "document_body",
		Text:        "sqlite search\nduckdb batch",
		ContentHash: "abc",
		EventAt:     now,
		CreatedAt:   now,
	}}, chunks, []memorypalace.ChunkEntry{
		{ChunkID: "chunk-1", EntryID: "entry-1", Ordinal: 0},
		{ChunkID: "chunk-2", EntryID: "entry-1", Ordinal: 1},
	}, memorypalace.SourceSync{
		SourceID:      src.ID,
		SyncKind:      "filesystem",
		ExternalRef:   "/tmp/note.md",
		LastSeenAt:    now,
		LastScannedAt: now,
		ContentHash:   "abc",
		Status:        memorypalace.SyncStatusActive,
	}); err != nil {
		t.Fatalf("ReplaceSourceDocument() error = %v", err)
	}
	if err := adapter.Upsert(context.Background(), []memorypalace.IndexRecord{
		{Chunk: chunks[0], Vector: []float32{1, 0, 0}},
		{Chunk: chunks[1], Vector: []float32{0, 1, 0}},
	}); err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}

	vectorHits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query:       "sqlite",
		QueryVector: []float32{1, 0, 0},
		Mode:        memorypalace.SearchModeVector,
		Limit:       2,
	})
	if err != nil {
		t.Fatalf("vector Search() error = %v", err)
	}
	if len(vectorHits) == 0 || vectorHits[0].Chunk.ID != "chunk-1" {
		t.Fatalf("vector hits = %#v", vectorHits)
	}

	hybridHits, err := adapter.Search(context.Background(), memorypalace.SearchRequest{
		Query:       "sqlite",
		QueryVector: []float32{1, 0, 0},
		Mode:        memorypalace.SearchModeHybrid,
		Limit:       2,
	})
	if err != nil {
		t.Fatalf("hybrid Search() error = %v", err)
	}
	if len(hybridHits) == 0 || hybridHits[0].Chunk.ID != "chunk-1" {
		t.Fatalf("hybrid hits = %#v", hybridHits)
	}
}

func TestRRFAndScoreNormalization(t *testing.T) {
	// normalizeBM25 must be strictly decreasing with rawBM25 (more negative = higher score).
	if !(normalizeBM25(-10) > normalizeBM25(-1) && normalizeBM25(-1) > normalizeBM25(-0.1) && normalizeBM25(-0.1) > normalizeBM25(0) && normalizeBM25(0) > normalizeBM25(1)) {
		t.Fatalf("normalizeBM25 not strictly monotonic")
	}
	if math.Abs(normalizeVectorDistance(0)-1.0) > 1e-9 || !(normalizeVectorDistance(0.1) > normalizeVectorDistance(2.0)) {
		t.Fatalf("normalizeVectorDistance unexpected values")
	}

	kw := []memorypalace.SearchHit{
		{Chunk: memorypalace.Chunk{ID: "c1"}, KeywordScore: 3.0},
		{Chunk: memorypalace.Chunk{ID: "c2"}, KeywordScore: 1.0},
	}
	vec := []memorypalace.SearchHit{
		{Chunk: memorypalace.Chunk{ID: "c2"}, VectorDistance: 0.1},
		{Chunk: memorypalace.Chunk{ID: "c3"}, VectorDistance: 0.2},
	}
	fused := fuseHybrid(kw, vec, 2)
	if len(fused) != 2 || fused[0].Chunk.ID != "c2" {
		t.Fatalf("fuseHybrid() = %#v, want c2 ranked first", fused)
	}
	if fused[0].KeywordScore != 1.0 || fused[0].VectorDistance != 0.1 {
		t.Fatalf("fused[0] lost component scores: %#v", fused[0])
	}
}

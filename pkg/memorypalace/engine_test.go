package memorypalace

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeStore struct {
	mu                     sync.Mutex
	sources                map[string]Source
	syncs                  map[string]SourceSync
	entries                map[string][]Entry
	chunks                 map[string][]Chunk
	links                  map[string][]ChunkEntry
	deleted                string
	upsertSourceSyncCalled int
	rejectEmptySyncID      bool
	events                 []string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		sources: map[string]Source{},
		syncs:   map[string]SourceSync{},
		entries: map[string][]Entry{},
		chunks:  map[string][]Chunk{},
		links:   map[string][]ChunkEntry{},
	}
}

func (f *fakeStore) Migrate(context.Context) error { return nil }

func (f *fakeStore) UpsertSource(_ context.Context, src Source) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sources[src.ID] = src
	f.events = append(f.events, "store.UpsertSource")
	return nil
}

func (f *fakeStore) GetSource(_ context.Context, sourceID string) (Source, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src, ok := f.sources[sourceID]
	if !ok {
		return Source{}, ErrNotFound
	}
	return src, nil
}

func (f *fakeStore) ReplaceSourceDocument(_ context.Context, src Source, entries []Entry, chunks []Chunk, links []ChunkEntry, sync SourceSync) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sources[src.ID] = src
	f.entries[src.ID] = append([]Entry(nil), entries...)
	f.chunks[src.ID] = append([]Chunk(nil), chunks...)
	f.links[src.ID] = append([]ChunkEntry(nil), links...)
	if sync.SourceID != "" {
		f.syncs[src.ID] = sync
	}
	f.events = append(f.events, "store.ReplaceSourceDocument")
	return nil
}

func (f *fakeStore) ReplaceEntries(_ context.Context, sourceID string, entries []Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[sourceID] = append([]Entry(nil), entries...)
	return nil
}

func (f *fakeStore) ReplaceChunks(_ context.Context, sourceID string, chunks []Chunk) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chunks[sourceID] = append([]Chunk(nil), chunks...)
	f.events = append(f.events, "store.ReplaceChunks")
	return nil
}

func (f *fakeStore) ReplaceChunkEntries(_ context.Context, sourceID string, links []ChunkEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.links[sourceID] = append([]ChunkEntry(nil), links...)
	return nil
}

func (f *fakeStore) ListEntries(_ context.Context, sourceID string) ([]Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Entry(nil), f.entries[sourceID]...), nil
}

func (f *fakeStore) UpsertSourceSync(_ context.Context, sync SourceSync) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upsertSourceSyncCalled++
	if f.rejectEmptySyncID && sync.SourceID == "" {
		return errors.New("FOREIGN KEY constraint failed: empty source_id")
	}
	f.syncs[sync.SourceID] = sync
	f.events = append(f.events, "store.UpsertSourceSync")
	return nil
}

func (f *fakeStore) GetSourceSync(_ context.Context, sourceID string) (SourceSync, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sync, ok := f.syncs[sourceID]
	if !ok {
		return SourceSync{}, ErrNotFound
	}
	return sync, nil
}

func (f *fakeStore) GetSourceSyncByExternalRef(_ context.Context, syncKind string, externalRef string) (SourceSync, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, sync := range f.syncs {
		if sync.SyncKind == syncKind && sync.ExternalRef == externalRef {
			return sync, nil
		}
	}
	return SourceSync{}, ErrNotFound
}

func (f *fakeStore) ListSourceSyncByKind(_ context.Context, syncKind string) ([]SourceSync, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []SourceSync
	for _, sync := range f.syncs {
		if sync.SyncKind == syncKind {
			out = append(out, sync)
		}
	}
	return out, nil
}

func (f *fakeStore) MarkSourceMissing(_ context.Context, syncKind string, externalRef string, seenAt time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for sourceID, sync := range f.syncs {
		if sync.SyncKind == syncKind && sync.ExternalRef == externalRef {
			if sync.Status != SyncStatusTombstoned {
				sync.Status = SyncStatusMissing
			}
			sync.LastScannedAt = seenAt
			f.syncs[sourceID] = sync
			return nil
		}
	}
	return nil
}

func (f *fakeStore) DeleteSource(_ context.Context, sourceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sources, sourceID)
	delete(f.syncs, sourceID)
	delete(f.entries, sourceID)
	delete(f.chunks, sourceID)
	delete(f.links, sourceID)
	f.deleted = sourceID
	return nil
}

func (f *fakeStore) GetChunk(_ context.Context, chunkID string) (Chunk, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, chunks := range f.chunks {
		for _, chunk := range chunks {
			if chunk.ID == chunkID {
				return chunk, nil
			}
		}
	}
	return Chunk{}, ErrNotFound
}

func (f *fakeStore) GetChunks(ctx context.Context, chunkIDs []string) ([]Chunk, error) {
	out := make([]Chunk, 0, len(chunkIDs))
	for _, chunkID := range chunkIDs {
		chunk, err := f.GetChunk(ctx, chunkID)
		if err == nil {
			out = append(out, chunk)
		}
	}
	return out, nil
}

func (f *fakeStore) ListBySource(_ context.Context, sourceID string) ([]Chunk, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Chunk(nil), f.chunks[sourceID]...), nil
}

type fakeIndex struct {
	mu              sync.Mutex
	deletedBySource string
	upserted        []IndexRecord
	searchReq       SearchRequest
	searchHits      []SearchHit
	caps            Capabilities
	upsertErr       error
	events          *[]string
	eventsMu        *sync.Mutex
}

func (f *fakeIndex) recordEvent(name string) {
	if f.events == nil {
		return
	}
	if f.eventsMu != nil {
		f.eventsMu.Lock()
		defer f.eventsMu.Unlock()
	}
	*f.events = append(*f.events, name)
}

func (f *fakeIndex) Migrate(context.Context) error { return nil }

func (f *fakeIndex) DeleteBySource(_ context.Context, sourceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedBySource = sourceID
	f.recordEvent("index.DeleteBySource")
	return nil
}

func (f *fakeIndex) Upsert(_ context.Context, records []IndexRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordEvent("index.Upsert")
	if f.upsertErr != nil {
		return f.upsertErr
	}
	f.upserted = append([]IndexRecord(nil), records...)
	return nil
}

func (f *fakeIndex) Search(_ context.Context, req SearchRequest) ([]SearchHit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchReq = req
	return append([]SearchHit(nil), f.searchHits...), nil
}

func (f *fakeIndex) Capabilities(context.Context) (Capabilities, error) { return f.caps, nil }

type fakeEmbedder struct {
	vectors [][]float32
	err     error
	dim     int
	name    string
}

func (f fakeEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.vectors, nil
}

func (f fakeEmbedder) Dim() int {
	if f.dim != 0 {
		return f.dim
	}
	return 3
}

func (f fakeEmbedder) Name() string {
	if f.name != "" {
		return f.name
	}
	return "fake"
}

type funcEmbedder struct {
	fn   func(ctx context.Context, texts []string) ([][]float32, error)
	dim  int
	name string
}

func (f funcEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return f.fn(ctx, texts)
}

func (f funcEmbedder) Dim() int     { return f.dim }
func (f funcEmbedder) Name() string { return f.name }

func TestEngineIndexSourceEmbedsAndUpserts(t *testing.T) {
	store := newFakeStore()
	index := &fakeIndex{}
	engine, err := NewEngine(store, index, fakeEmbedder{
		vectors: [][]float32{{1, 2, 3}},
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	src := Source{ID: "src-1", Kind: "memory", Path: "MEMORY.md", Title: "Memory"}
	chunks := []Chunk{{ID: "chunk-1", Content: "hello"}}
	if err := engine.IndexSource(context.Background(), src, chunks); err != nil {
		t.Fatalf("IndexSource() error = %v", err)
	}
	if store.sources["src-1"].ID != "src-1" {
		t.Fatalf("source = %#v", store.sources["src-1"])
	}
	if len(index.upserted) != 1 {
		t.Fatalf("upserted = %#v", index.upserted)
	}
	if got := index.upserted[0].Vector; len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Fatalf("vector = %#v", got)
	}
	if index.upserted[0].Embedder != "fake" {
		t.Fatalf("embedder = %q, want fake", index.upserted[0].Embedder)
	}
}

func TestEngineIndexSourceRejectsMismatchedEmbedCountAndDim(t *testing.T) {
	t.Run("count mismatch", func(t *testing.T) {
		store := newFakeStore()
		index := &fakeIndex{}
		engine, err := NewEngine(store, index, fakeEmbedder{
			vectors: [][]float32{{1, 2, 3}}, // 1 vector for 2 chunks
			dim:     3,
		})
		if err != nil {
			t.Fatalf("NewEngine() error = %v", err)
		}
		err = engine.IndexSource(context.Background(), Source{ID: "src-1", Path: "a.md"}, []Chunk{
			{ID: "c1", Content: "one"},
			{ID: "c2", Content: "two"},
		})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("IndexSource() error = %v, want ErrInvalidRequest", err)
		}
		if len(store.sources) != 0 || len(index.upserted) != 0 {
			t.Fatalf("store/index mutated despite embed count mismatch")
		}
	})

	t.Run("dim mismatch", func(t *testing.T) {
		store := newFakeStore()
		index := &fakeIndex{}
		engine, err := NewEngine(store, index, fakeEmbedder{
			vectors: [][]float32{{1, 2}}, // dim 2 != 3
			dim:     3,
		})
		if err != nil {
			t.Fatalf("NewEngine() error = %v", err)
		}
		err = engine.IndexSource(context.Background(), Source{ID: "src-1", Path: "a.md"}, []Chunk{
			{ID: "c1", Content: "one"},
		})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("IndexSource() error = %v, want ErrInvalidRequest", err)
		}
	})
}

func TestEngineSyncDocumentCreateUpdateUnchanged(t *testing.T) {
	store := newFakeStore()
	index := &fakeIndex{}
	engine, err := NewEngine(store, index, fakeEmbedder{
		vectors: [][]float32{{1, 2, 3}},
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	req := SyncSource{
		SyncKind:    "filesystem",
		ExternalRef: "/tmp/note.md",
		Path:        "note.md",
		Title:       "note.md",
		SourceKind:  "document",
		Content:     "hello sqlite world",
		SeenAt:      time.Unix(10, 0).UTC(),
	}
	created, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(create) error = %v", err)
	}
	if created.Action != "created" {
		t.Fatalf("create action = %#v", created)
	}
	if len(store.entries[created.SourceID]) != 1 || len(store.chunks[created.SourceID]) != 1 {
		t.Fatalf("store state = %#v %#v", store.entries, store.chunks)
	}

	unchanged, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(unchanged) error = %v", err)
	}
	if unchanged.Action != "unchanged" {
		t.Fatalf("unchanged action = %#v", unchanged)
	}

	req.Content = "hello sqlite world updated"
	updated, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(updated) error = %v", err)
	}
	if updated.Action != "updated" {
		t.Fatalf("updated action = %#v", updated)
	}
	if got := store.chunks[updated.SourceID][0].Content; got != "hello sqlite world updated" {
		t.Fatalf("chunk content = %q", got)
	}
}

func TestEngineSyncDocumentKeepsKeywordRowsOnVectorFailure(t *testing.T) {
	store := newFakeStore()
	index := &fakeIndex{upsertErr: errors.New("vector upsert failed")}
	engine, err := NewEngine(store, index, fakeEmbedder{
		vectors: [][]float32{{1, 2, 3}},
	})
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	got, err := engine.SyncDocument(context.Background(), SyncSource{
		SyncKind:    "filesystem",
		ExternalRef: "/tmp/note.md",
		Path:        "note.md",
		SourceKind:  "document",
		Content:     "hello sqlite world",
	})
	if err != nil {
		t.Fatalf("SyncDocument() error = %v", err)
	}
	if got.IndexError == "" {
		t.Fatalf("IndexError = %q", got.IndexError)
	}
	if len(store.chunks[got.SourceID]) == 0 {
		t.Fatalf("chunks missing after vector failure")
	}
	sync, err := store.GetSourceSync(context.Background(), got.SourceID)
	if err != nil {
		t.Fatalf("GetSourceSync() error = %v", err)
	}
	if sync.LastError == "" {
		t.Fatalf("sync = %#v", sync)
	}
}

func TestEngineSyncDocumentRetriesAfterEmbedFailureAndPreservesLastError(t *testing.T) {
	store := newFakeStore()
	index := &fakeIndex{events: &store.events, eventsMu: &store.mu}
	var calls int
	embedder := funcEmbedder{
		dim:  3,
		name: "flaky-model",
		fn: func(_ context.Context, texts []string) ([][]float32, error) {
			store.mu.Lock()
			store.events = append(store.events, "embedder.Embed")
			store.mu.Unlock()
			calls++
			switch calls {
			case 1:
				return nil, errors.New("transient 503")
			case 2:
				return nil, errors.New("still failing 503")
			default:
				out := make([][]float32, len(texts))
				for i := range texts {
					out[i] = []float32{1, 2, 3}
				}
				return out, nil
			}
		},
	}
	engine, err := NewEngine(store, index, embedder)
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	req := SyncSource{
		SyncKind:    "filesystem",
		ExternalRef: "/tmp/retry.md",
		Path:        "retry.md",
		SourceKind:  "document",
		Content:     "retry me please",
		SeenAt:      time.Unix(100, 0).UTC(),
	}

	// Call 1: embedder fails before store mutation; keyword chunks saved + LastError recorded.
	res1, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(1) error = %v", err)
	}
	if res1.IndexError == "" {
		t.Fatalf("call 1 expected IndexError, got %#v", res1)
	}
	if store.events[0] != "embedder.Embed" {
		t.Fatalf("expected embedder.Embed BEFORE store mutations, events = %v", store.events)
	}
	sync1, err := store.GetSourceSync(context.Background(), res1.SourceID)
	if err != nil {
		t.Fatalf("GetSourceSync(1) error = %v", err)
	}
	if sync1.LastError != "transient 503" {
		t.Fatalf("sync1.LastError = %q, want transient 503", sync1.LastError)
	}

	// Call 2: identical content, embedder still fails; must NOT return unchanged and must NOT clear LastError.
	res2, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(2) error = %v", err)
	}
	if res2.Action == "unchanged" {
		t.Fatalf("call 2 should retry failed sync, not return unchanged")
	}
	if res2.IndexError != "still failing 503" {
		t.Fatalf("call 2 IndexError = %q, want still failing 503", res2.IndexError)
	}
	sync2, _ := store.GetSourceSync(context.Background(), res1.SourceID)
	if sync2.LastError != "still failing 503" {
		t.Fatalf("sync2.LastError = %q, want still failing 503", sync2.LastError)
	}

	// Call 3: identical content, embedder succeeds; must retry, upsert vectors, and clear LastError.
	res3, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(3) error = %v", err)
	}
	if res3.Action != "updated" || res3.IndexError != "" {
		t.Fatalf("call 3 result = %#v, want action=updated indexErr=''", res3)
	}
	if len(index.upserted) != 1 || index.upserted[0].Embedder != "flaky-model" {
		t.Fatalf("call 3 upserted = %#v", index.upserted)
	}
	sync3, _ := store.GetSourceSync(context.Background(), res1.SourceID)
	if sync3.LastError != "" {
		t.Fatalf("sync3.LastError = %q, want empty", sync3.LastError)
	}

	// Call 4: identical content after recovery -> unchanged fast-path, no embed call.
	callsBefore := calls
	res4, err := engine.SyncDocument(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncDocument(4) error = %v", err)
	}
	if res4.Action != "unchanged" {
		t.Fatalf("call 4 action = %q, want unchanged", res4.Action)
	}
	if calls != callsBefore {
		t.Fatalf("call 4 invoked embedder on healthy unchanged doc")
	}
}

func TestEngineRebuildSource(t *testing.T) {
	store := newFakeStore()
	index := &fakeIndex{}
	engine, err := NewEngine(store, index, nil)
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	created, err := engine.SyncDocument(context.Background(), SyncSource{
		SyncKind:    "filesystem",
		ExternalRef: "/tmp/note.md",
		Path:        "note.md",
		SourceKind:  "document",
		Content:     "hello sqlite world",
	})
	if err != nil {
		t.Fatalf("SyncDocument() error = %v", err)
	}
	store.entries[created.SourceID][0].Text = "rebuilt world"
	if err := engine.RebuildSource(context.Background(), created.SourceID); err != nil {
		t.Fatalf("RebuildSource() error = %v", err)
	}
	if got := store.chunks[created.SourceID][0].Content; got != "rebuilt world" {
		t.Fatalf("rebuilt chunk = %q", got)
	}
}

func TestEngineRebuildSourcePropagatesErrorsAndSkipsEmptySyncFK(t *testing.T) {
	t.Run("no sync row never writes empty source_id", func(t *testing.T) {
		store := newFakeStore()
		store.rejectEmptySyncID = true
		index := &fakeIndex{}
		engine, err := NewEngine(store, index, fakeEmbedder{
			vectors: [][]float32{{1, 2, 3}},
		})
		if err != nil {
			t.Fatalf("NewEngine() error = %v", err)
		}
		src := Source{ID: "src-nosync", Kind: "document", Path: "a.md"}
		_ = store.UpsertSource(context.Background(), src)
		_ = store.ReplaceEntries(context.Background(), src.ID, []Entry{{
			ID:       "entry-1",
			SourceID: src.ID,
			Seq:      0,
			Kind:     "document_body",
			Text:     "hello without sync row",
		}})

		if err := engine.RebuildSource(context.Background(), src.ID); err != nil {
			t.Fatalf("RebuildSource() error = %v", err)
		}
		if store.upsertSourceSyncCalled != 0 {
			t.Fatalf("UpsertSourceSync called %d times for source without sync row", store.upsertSourceSyncCalled)
		}
	})

	t.Run("embed error returned and preserves existing chunks", func(t *testing.T) {
		store := newFakeStore()
		store.rejectEmptySyncID = true
		index := &fakeIndex{}
		embedErr := errors.New("embed backend down")
		engine, err := NewEngine(store, index, fakeEmbedder{err: embedErr})
		if err != nil {
			t.Fatalf("NewEngine() error = %v", err)
		}
		src := Source{ID: "src-err", Kind: "document", Path: "b.md"}
		_ = store.UpsertSource(context.Background(), src)
		_ = store.ReplaceEntries(context.Background(), src.ID, []Entry{{
			ID:       "entry-1",
			SourceID: src.ID,
			Seq:      0,
			Kind:     "document_body",
			Text:     "new text",
		}})
		_ = store.ReplaceChunks(context.Background(), src.ID, []Chunk{{ID: "old-chunk", SourceID: src.ID, Content: "old text"}})
		_ = store.UpsertSourceSync(context.Background(), SourceSync{
			SourceID:    src.ID,
			SyncKind:    "filesystem",
			ExternalRef: "/tmp/b.md",
			Status:      SyncStatusActive,
		})

		err = engine.RebuildSource(context.Background(), src.ID)
		if !errors.Is(err, embedErr) {
			t.Fatalf("RebuildSource() error = %v, want %v", err, embedErr)
		}
		if got := store.chunks[src.ID][0].ID; got != "old-chunk" {
			t.Fatalf("existing chunks mutated on failed rebuild: %#v", store.chunks[src.ID])
		}
		syncState, _ := store.GetSourceSync(context.Background(), src.ID)
		if syncState.LastError != embedErr.Error() {
			t.Fatalf("LastError = %q, want %q", syncState.LastError, embedErr.Error())
		}
	})
}

func TestEngineSyncDocumentConcurrentSameSourceSerialized(t *testing.T) {
	store := newFakeStore()
	index := &fakeIndex{}
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	embedder := funcEmbedder{
		dim:  3,
		name: "slow-model",
		fn: func(_ context.Context, texts []string) ([][]float32, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 2, 3}
			}
			return out, nil
		},
	}
	engine, err := NewEngine(store, index, embedder)
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := engine.SyncDocument(context.Background(), SyncSource{
				SyncKind:    "filesystem",
				ExternalRef: "/tmp/shared.md",
				Path:        "shared.md",
				SourceKind:  "document",
				Content:     fmt.Sprintf("version %d", i),
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent SyncDocument error = %v", err)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent embeddings for same source = %d, want 1 (serialized)", got)
	}
}

func TestEngineSearchHybridFallsBackWithoutEmbedder(t *testing.T) {
	index := &fakeIndex{searchHits: []SearchHit{{Chunk: Chunk{ID: "chunk-1"}}}}
	engine, err := NewEngine(newFakeStore(), index, nil)
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	hits, err := engine.Search(context.Background(), SearchRequest{
		Query: "hello",
		Mode:  SearchModeHybrid,
		Limit: 5,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %#v", hits)
	}
	if len(index.searchReq.QueryVector) != 0 {
		t.Fatalf("query vector = %#v", index.searchReq.QueryVector)
	}
}

func TestEngineSearchVectorNeedsEmbedder(t *testing.T) {
	engine, err := NewEngine(newFakeStore(), &fakeIndex{}, nil)
	if err != nil {
		t.Fatalf("NewEngine() error = %v", err)
	}
	_, err = engine.Search(context.Background(), SearchRequest{
		Query: "hello",
		Mode:  SearchModeVector,
	})
	if !errors.Is(err, ErrMissingEmbedder) {
		t.Fatalf("Search() error = %v, want ErrMissingEmbedder", err)
	}
}

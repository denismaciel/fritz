package memorypalace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
)

const pendingVectorIndexError = "vector indexing pending"

type atomicDocumentStore interface {
	ReplaceSourceDocumentWithVectors(ctx context.Context, src Source, entries []Entry, chunks []Chunk, links []ChunkEntry, sync SourceSync, records []IndexRecord) error
}

type keyedLockEntry struct {
	mu   sync.Mutex
	refs int
}

type Engine struct {
	store    MemoryStore
	index    RetrievalIndex
	embedder Embedder

	locksMu sync.Mutex
	locks   map[string]*keyedLockEntry
}

func NewEngine(store MemoryStore, index RetrievalIndex, embedder Embedder) (*Engine, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: store is nil", ErrInvalidRequest)
	}
	if index == nil {
		return nil, fmt.Errorf("%w: index is nil", ErrInvalidRequest)
	}
	return &Engine{
		store:    store,
		index:    index,
		embedder: embedder,
		locks:    make(map[string]*keyedLockEntry),
	}, nil
}

func (e *Engine) lockKey(key string) func() {
	e.locksMu.Lock()
	if e.locks == nil {
		e.locks = make(map[string]*keyedLockEntry)
	}
	entry, ok := e.locks[key]
	if !ok {
		entry = &keyedLockEntry{}
		e.locks[key] = entry
	}
	entry.refs++
	e.locksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		e.locksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(e.locks, key)
		}
		e.locksMu.Unlock()
	}
}

func (e *Engine) sameBackend() bool {
	if e.store == nil || e.index == nil {
		return false
	}
	ts := reflect.TypeOf(e.store)
	ti := reflect.TypeOf(e.index)
	if ts != ti || !ts.Comparable() {
		return false
	}
	return any(e.store) == any(e.index)
}

func (e *Engine) Migrate(ctx context.Context) error {
	if err := e.store.Migrate(ctx); err != nil {
		return err
	}
	return e.index.Migrate(ctx)
}

func (e *Engine) Capabilities(ctx context.Context) (Capabilities, error) {
	return e.index.Capabilities(ctx)
}

func (e *Engine) ListSourceSyncByKind(ctx context.Context, syncKind string) ([]SourceSync, error) {
	if strings.TrimSpace(syncKind) == "" {
		return nil, fmt.Errorf("%w: sync kind required", ErrInvalidRequest)
	}
	return e.store.ListSourceSyncByKind(ctx, syncKind)
}

func (e *Engine) IndexSource(ctx context.Context, src Source, chunks []Chunk) error {
	if strings.TrimSpace(src.ID) == "" {
		return fmt.Errorf("%w: source id required", ErrInvalidRequest)
	}
	unlockSrc := e.lockKey("src:" + src.ID)
	defer unlockSrc()

	now := time.Now().UTC()
	if src.CreatedAt.IsZero() {
		src.CreatedAt = now
	}
	src.UpdatedAt = now
	chunksCopy := append([]Chunk(nil), chunks...)
	for i := range chunksCopy {
		chunksCopy[i].SourceID = src.ID
		if strings.TrimSpace(chunksCopy[i].ID) == "" {
			return fmt.Errorf("%w: chunk id required", ErrInvalidRequest)
		}
		if chunksCopy[i].CreatedAt.IsZero() {
			chunksCopy[i].CreatedAt = now
		}
		chunksCopy[i].UpdatedAt = now
	}

	records, err := e.buildIndexRecords(ctx, chunksCopy)
	if err != nil {
		return err
	}
	if err := e.store.UpsertSource(ctx, src); err != nil {
		return err
	}
	if err := e.store.ReplaceChunks(ctx, src.ID, chunksCopy); err != nil {
		return err
	}
	if err := e.index.DeleteBySource(ctx, src.ID); err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	return e.index.Upsert(ctx, records)
}

func (e *Engine) SyncDocument(ctx context.Context, doc SyncSource) (SyncResult, error) {
	if strings.TrimSpace(doc.SyncKind) == "" {
		return SyncResult{}, fmt.Errorf("%w: sync kind required", ErrInvalidRequest)
	}
	if strings.TrimSpace(doc.ExternalRef) == "" {
		return SyncResult{}, fmt.Errorf("%w: external ref required", ErrInvalidRequest)
	}

	unlockRef := e.lockKey("ref:" + doc.SyncKind + "\x00" + doc.ExternalRef)
	defer unlockRef()

	seenAt := doc.SeenAt.UTC()
	if seenAt.IsZero() {
		seenAt = time.Now().UTC()
	}
	existingSync, err := e.store.GetSourceSyncByExternalRef(ctx, doc.SyncKind, doc.ExternalRef)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return SyncResult{}, err
	}
	sourceID := strings.TrimSpace(doc.SourceID)
	if existingSync.SourceID != "" {
		sourceID = existingSync.SourceID
	}
	if sourceID == "" {
		sourceID = stableID("src", doc.SyncKind, doc.ExternalRef)
	}

	unlockSrc := e.lockKey("src:" + sourceID)
	defer unlockSrc()

	contentHash := hashString(doc.Content)
	result := SyncResult{
		SourceID:    sourceID,
		ContentHash: contentHash,
	}
	syncState := SourceSync{
		SourceID:      sourceID,
		SyncKind:      doc.SyncKind,
		ExternalRef:   doc.ExternalRef,
		LastSeenAt:    seenAt,
		LastScannedAt: seenAt,
		SourceVersion: strings.TrimSpace(doc.SourceVersion),
		ContentHash:   contentHash,
		Status:        SyncStatusActive,
		Metadata:      cloneMap(doc.Metadata),
	}

	if existingSync.SourceID != "" &&
		existingSync.ContentHash == contentHash &&
		existingSync.Status == SyncStatusActive &&
		strings.TrimSpace(existingSync.LastError) == "" {
		source, err := e.existingSourceOrDefault(ctx, sourceID, doc, seenAt, contentHash)
		if err != nil {
			return SyncResult{}, err
		}
		if err := e.store.UpsertSource(ctx, source); err != nil {
			return SyncResult{}, err
		}
		if err := e.store.UpsertSourceSync(ctx, syncState); err != nil {
			return SyncResult{}, err
		}
		result.Action = "unchanged"
		return result, nil
	}

	source, err := e.existingSourceOrDefault(ctx, sourceID, doc, seenAt, contentHash)
	if err != nil {
		return SyncResult{}, err
	}
	entries := e.documentEntries(source, doc, seenAt, contentHash)
	chunks, links, err := deriveDocument(source, entries)
	if err != nil {
		return SyncResult{}, err
	}
	for i := range entries {
		if entries[i].CreatedAt.IsZero() {
			entries[i].CreatedAt = seenAt
		}
	}
	for i := range chunks {
		if chunks[i].CreatedAt.IsZero() {
			chunks[i].CreatedAt = seenAt
		}
		chunks[i].UpdatedAt = seenAt
	}

	result.ChunkCount = len(chunks)
	if existingSync.SourceID == "" {
		result.Action = "created"
	} else {
		result.Action = "updated"
	}

	// Compute embeddings BEFORE mutating canonical rows or deleting vectors.
	records, embedErr := e.buildIndexRecords(ctx, chunks)
	if embedErr != nil {
		syncState.LastError = embedErr.Error()
		if err := e.store.ReplaceSourceDocument(ctx, source, entries, chunks, links, syncState); err != nil {
			return SyncResult{}, err
		}
		if !e.sameBackend() {
			_ = e.index.DeleteBySource(ctx, sourceID)
		}
		result.IndexError = embedErr.Error()
		return result, nil
	}

	if len(records) == 0 {
		syncState.LastError = ""
		if err := e.store.ReplaceSourceDocument(ctx, source, entries, chunks, links, syncState); err != nil {
			return SyncResult{}, err
		}
		if !e.sameBackend() {
			if err := e.index.DeleteBySource(ctx, sourceID); err != nil {
				syncState.LastError = err.Error()
				_ = e.store.UpsertSourceSync(ctx, syncState)
				result.IndexError = err.Error()
				return result, nil
			}
		}
		return result, nil
	}

	if atomicStore, ok := e.store.(atomicDocumentStore); ok && e.sameBackend() {
		syncState.LastError = ""
		err := atomicStore.ReplaceSourceDocumentWithVectors(ctx, source, entries, chunks, links, syncState, records)
		if err == nil {
			return result, nil
		}
		var vecErr *VectorIndexError
		if !errors.As(err, &vecErr) {
			return SyncResult{}, err
		}
		// Keep keyword rows indexed while durably recording the vector failure.
		syncState.LastError = vecErr.Error()
		if storeErr := e.store.ReplaceSourceDocument(ctx, source, entries, chunks, links, syncState); storeErr != nil {
			return SyncResult{}, storeErr
		}
		result.IndexError = vecErr.Error()
		return result, nil
	}

	// Crash-safe two-phase sync for separate store and index backends:
	// persist LastError as pending before vector upsert so any crash or
	// failure triggers a retry on the next sync.
	syncState.LastError = pendingVectorIndexError
	if err := e.store.ReplaceSourceDocument(ctx, source, entries, chunks, links, syncState); err != nil {
		return SyncResult{}, err
	}
	if err := e.index.DeleteBySource(ctx, sourceID); err != nil {
		syncState.LastError = err.Error()
		_ = e.store.UpsertSourceSync(ctx, syncState)
		result.IndexError = err.Error()
		return result, nil
	}
	if err := e.index.Upsert(ctx, records); err != nil {
		syncState.LastError = err.Error()
		_ = e.store.UpsertSourceSync(ctx, syncState)
		result.IndexError = err.Error()
		return result, nil
	}
	syncState.LastError = ""
	if err := e.store.UpsertSourceSync(ctx, syncState); err != nil {
		return SyncResult{}, err
	}
	return result, nil
}

func (e *Engine) MarkMissing(ctx context.Context, syncKind string, externalRef string, seenAt time.Time) error {
	if strings.TrimSpace(syncKind) == "" {
		return fmt.Errorf("%w: sync kind required", ErrInvalidRequest)
	}
	if strings.TrimSpace(externalRef) == "" {
		return fmt.Errorf("%w: external ref required", ErrInvalidRequest)
	}
	unlockRef := e.lockKey("ref:" + syncKind + "\x00" + externalRef)
	defer unlockRef()

	if seenAt.IsZero() {
		seenAt = time.Now().UTC()
	}
	return e.store.MarkSourceMissing(ctx, syncKind, externalRef, seenAt.UTC())
}

func (e *Engine) RebuildSource(ctx context.Context, sourceID string) error {
	if strings.TrimSpace(sourceID) == "" {
		return fmt.Errorf("%w: source id required", ErrInvalidRequest)
	}
	unlockSrc := e.lockKey("src:" + sourceID)
	defer unlockSrc()

	source, err := e.store.GetSource(ctx, sourceID)
	if err != nil {
		return err
	}
	entries, err := e.store.ListEntries(ctx, sourceID)
	if err != nil {
		return err
	}
	syncState, err := e.store.GetSourceSync(ctx, sourceID)
	hasSync := true
	if errors.Is(err, ErrNotFound) {
		hasSync = false
	} else if err != nil {
		return err
	}

	now := time.Now().UTC()
	source.UpdatedAt = now
	if hasSync {
		syncState.LastScannedAt = now
		if syncState.Status == "" {
			syncState.Status = SyncStatusActive
		}
	}
	chunks, links, err := deriveDocument(source, entries)
	if err != nil {
		return err
	}
	for i := range chunks {
		if chunks[i].CreatedAt.IsZero() {
			chunks[i].CreatedAt = now
		}
		chunks[i].UpdatedAt = now
	}

	records, embedErr := e.buildIndexRecords(ctx, chunks)
	if embedErr != nil {
		if hasSync {
			syncState.LastError = embedErr.Error()
			_ = e.store.UpsertSourceSync(ctx, syncState)
		}
		return embedErr
	}

	if len(records) > 0 {
		if atomicStore, ok := e.store.(atomicDocumentStore); ok && e.sameBackend() {
			if hasSync {
				syncState.LastError = ""
			}
			if err := atomicStore.ReplaceSourceDocumentWithVectors(ctx, source, entries, chunks, links, syncState, records); err != nil {
				if hasSync {
					syncState.LastError = err.Error()
					_ = e.store.UpsertSourceSync(ctx, syncState)
				}
				return err
			}
			return nil
		}
	}

	if hasSync {
		if len(records) > 0 {
			syncState.LastError = pendingVectorIndexError
		} else {
			syncState.LastError = ""
		}
	}
	if err := e.store.ReplaceSourceDocument(ctx, source, entries, chunks, links, syncState); err != nil {
		return err
	}
	if !e.sameBackend() || len(records) == 0 {
		if err := e.index.DeleteBySource(ctx, sourceID); err != nil {
			if hasSync {
				syncState.LastError = err.Error()
				_ = e.store.UpsertSourceSync(ctx, syncState)
			}
			return err
		}
	}
	if len(records) > 0 {
		if err := e.index.Upsert(ctx, records); err != nil {
			if hasSync {
				syncState.LastError = err.Error()
				_ = e.store.UpsertSourceSync(ctx, syncState)
			}
			return err
		}
		if hasSync {
			syncState.LastError = ""
			if err := e.store.UpsertSourceSync(ctx, syncState); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) PruneSource(ctx context.Context, sourceID string) error {
	return e.DeleteSource(ctx, sourceID)
}

func (e *Engine) DeleteSource(ctx context.Context, sourceID string) error {
	if strings.TrimSpace(sourceID) == "" {
		return fmt.Errorf("%w: source id required", ErrInvalidRequest)
	}
	unlockSrc := e.lockKey("src:" + sourceID)
	defer unlockSrc()

	if err := e.index.DeleteBySource(ctx, sourceID); err != nil {
		return err
	}
	return e.store.DeleteSource(ctx, sourceID)
}

func (e *Engine) Search(ctx context.Context, req SearchRequest) ([]SearchHit, error) {
	if strings.TrimSpace(req.Query) == "" {
		return nil, fmt.Errorf("%w: query required", ErrInvalidRequest)
	}
	if req.Limit <= 0 {
		req.Limit = 10
	}
	if req.Mode == "" {
		req.Mode = SearchModeHybrid
	}
	switch req.Mode {
	case SearchModeKeyword:
	case SearchModeVector:
		if err := e.attachQueryVector(ctx, &req); err != nil {
			return nil, err
		}
	case SearchModeHybrid:
		if err := e.attachQueryVector(ctx, &req); err != nil && !errors.Is(err, ErrMissingEmbedder) {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: unknown mode %q", ErrInvalidRequest, req.Mode)
	}
	return e.index.Search(ctx, req)
}

func (e *Engine) buildIndexRecords(ctx context.Context, chunks []Chunk) ([]IndexRecord, error) {
	if e.embedder == nil || len(chunks) == 0 {
		return nil, nil
	}
	vectors, err := e.embedChunks(ctx, chunks)
	if err != nil {
		return nil, err
	}
	embedderName := strings.TrimSpace(e.embedder.Name())
	records := make([]IndexRecord, 0, len(chunks))
	for i, chunk := range chunks {
		records = append(records, IndexRecord{
			Chunk:    chunk,
			Vector:   vectors[i],
			Embedder: embedderName,
		})
	}
	return records, nil
}

func (e *Engine) embedChunks(ctx context.Context, chunks []Chunk) ([][]float32, error) {
	if e.embedder == nil || len(chunks) == 0 {
		return nil, nil
	}
	texts := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		texts = append(texts, chunk.Content)
	}
	vectors, err := e.embedder.Embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	if len(vectors) != len(chunks) {
		return nil, fmt.Errorf("%w: embedder returned %d vectors for %d chunks", ErrInvalidRequest, len(vectors), len(chunks))
	}
	expectedDim := e.embedder.Dim()
	for i, vec := range vectors {
		if len(vec) == 0 {
			return nil, fmt.Errorf("%w: embedder returned empty vector for chunk %d", ErrInvalidRequest, i)
		}
		if expectedDim > 0 && len(vec) != expectedDim {
			return nil, fmt.Errorf("%w: embedder vector %d dimension mismatch have=%d want=%d", ErrInvalidRequest, i, len(vec), expectedDim)
		}
	}
	return vectors, nil
}

func (e *Engine) attachQueryVector(ctx context.Context, req *SearchRequest) error {
	if len(req.QueryVector) > 0 {
		if e.embedder != nil && strings.TrimSpace(req.Embedder) == "" {
			req.Embedder = strings.TrimSpace(e.embedder.Name())
		}
		return nil
	}
	if e.embedder == nil {
		return ErrMissingEmbedder
	}
	vectors, err := e.embedder.Embed(ctx, []string{req.Query})
	if err != nil {
		return err
	}
	if len(vectors) != 1 {
		return fmt.Errorf("%w: embedder returned %d query vectors", ErrInvalidRequest, len(vectors))
	}
	if len(vectors[0]) == 0 {
		return fmt.Errorf("%w: embedder returned empty query vector", ErrInvalidRequest)
	}
	if expectedDim := e.embedder.Dim(); expectedDim > 0 && len(vectors[0]) != expectedDim {
		return fmt.Errorf("%w: embedder query vector dimension mismatch have=%d want=%d", ErrInvalidRequest, len(vectors[0]), expectedDim)
	}
	req.QueryVector = vectors[0]
	if strings.TrimSpace(req.Embedder) == "" {
		req.Embedder = strings.TrimSpace(e.embedder.Name())
	}
	return nil
}

func (e *Engine) existingSourceOrDefault(ctx context.Context, sourceID string, doc SyncSource, now time.Time, contentHash string) (Source, error) {
	existing, err := e.store.GetSource(ctx, sourceID)
	switch {
	case err == nil:
		existing.Kind = defaultString(doc.SourceKind, existing.Kind, "document")
		existing.Scope = defaultString(doc.Scope, existing.Scope)
		existing.Path = defaultString(doc.Path, existing.Path, displayPath(doc.ExternalRef))
		existing.Title = defaultString(doc.Title, existing.Title, filepath.Base(existing.Path))
		existing.ExternalRef = defaultString(doc.ExternalRef, existing.ExternalRef)
		existing.ContentHash = contentHash
		existing.UpdatedAt = now
		existing.Metadata = mergeMaps(existing.Metadata, doc.Metadata)
		return existing, nil
	case !errors.Is(err, ErrNotFound):
		return Source{}, err
	default:
		return Source{
			ID:          sourceID,
			Kind:        defaultString(doc.SourceKind, "document"),
			Scope:       strings.TrimSpace(doc.Scope),
			Path:        defaultString(doc.Path, displayPath(doc.ExternalRef)),
			Title:       defaultString(doc.Title, filepath.Base(defaultString(doc.Path, doc.ExternalRef))),
			ExternalRef: strings.TrimSpace(doc.ExternalRef),
			ContentHash: contentHash,
			Metadata:    cloneMap(doc.Metadata),
			CreatedAt:   now,
			UpdatedAt:   now,
		}, nil
	}
}

func (e *Engine) documentEntries(source Source, doc SyncSource, now time.Time, contentHash string) []Entry {
	entryID := stableID("entry", source.ID, "document_body")
	return []Entry{{
		ID:          entryID,
		SourceID:    source.ID,
		Seq:         0,
		Kind:        "document_body",
		Role:        "document",
		Text:        doc.Content,
		ContentHash: contentHash,
		EventAt:     now,
		CreatedAt:   now,
		Metadata:    cloneMap(doc.Metadata),
	}}
}

func displayPath(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	return filepath.Base(ref)
}

func defaultString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mergeMaps(a map[string]string, b map[string]string) map[string]string {
	out := cloneMap(a)
	for k, v := range b {
		out[k] = v
	}
	return out
}

func hashString(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func stableID(prefix string, parts ...string) string {
	hash := sha256.New()
	for _, part := range parts {
		_, _ = hash.Write([]byte(part))
		_, _ = hash.Write([]byte{0})
	}
	sum := hash.Sum(nil)
	return prefix + "-" + hex.EncodeToString(sum[:8])
}

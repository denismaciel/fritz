package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fritz/pkg/memorypalace"
)

const (
	driverName        = "sqlite3"
	defaultLimit      = 10
	chunkBatchSize    = 500
	metaVectorDim     = "vector_dimension"
	metaVectorName    = "vector_embedder"
	activeSyncState   = string(memorypalace.SyncStatusActive)
	defaultBusyMillis = "5000"
)

type Adapter struct {
	db   *sql.DB
	path string
	caps memorypalace.Capabilities
}

func Open(path string) (*Adapter, error) {
	if err := ensureDriver(); err != nil {
		return nil, err
	}
	dsn, isMemory := buildDSN(path)
	if !isMemory && !strings.HasPrefix(path, "file:") && path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	a := &Adapter{db: db, path: path}
	if err := a.configure(isMemory); err != nil {
		db.Close()
		return nil, err
	}
	caps, err := a.probeCapabilities(context.Background())
	if err != nil {
		db.Close()
		return nil, err
	}
	a.caps = caps
	return a, nil
}

func buildDSN(path string) (string, bool) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || trimmed == ":memory:" {
		q := url.Values{}
		q.Set("_foreign_keys", "on")
		q.Set("_busy_timeout", defaultBusyMillis)
		return "file::memory:?" + q.Encode(), true
	}
	if strings.HasPrefix(trimmed, "file:") {
		isMem := strings.Contains(trimmed, ":memory:") || strings.Contains(trimmed, "mode=memory")
		u, err := url.Parse(trimmed)
		if err == nil {
			q := u.Query()
			if q.Get("_foreign_keys") == "" && q.Get("_fk") == "" {
				q.Set("_foreign_keys", "on")
			}
			if q.Get("_busy_timeout") == "" {
				q.Set("_busy_timeout", defaultBusyMillis)
			}
			if !isMem && q.Get("_journal_mode") == "" {
				q.Set("_journal_mode", "WAL")
			}
			u.RawQuery = q.Encode()
			return u.String(), isMem
		}
		sep := "?"
		if strings.Contains(trimmed, "?") {
			sep = "&"
		}
		extra := "_foreign_keys=on&_busy_timeout=" + defaultBusyMillis
		if !isMem {
			extra += "&_journal_mode=WAL"
		}
		return trimmed + sep + extra, isMem
	}
	q := url.Values{}
	q.Set("_foreign_keys", "on")
	q.Set("_busy_timeout", defaultBusyMillis)
	q.Set("_journal_mode", "WAL")
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(trimmed),
		RawQuery: q.Encode(),
	}
	return u.String(), false
}

func (a *Adapter) Close() error {
	if a == nil || a.db == nil {
		return nil
	}
	return a.db.Close()
}

func (a *Adapter) Migrate(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS sources (
			source_id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			scope TEXT NOT NULL DEFAULT '',
			path TEXT NOT NULL,
			title TEXT NOT NULL,
			external_ref TEXT NOT NULL DEFAULT '',
			content_hash TEXT NOT NULL,
			metadata_json TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS entries (
			entry_id TEXT PRIMARY KEY,
			source_id TEXT NOT NULL REFERENCES sources(source_id) ON DELETE CASCADE,
			seq INTEGER NOT NULL,
			parent_entry_id TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			text TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			content_hash TEXT NOT NULL,
			event_at TEXT NOT NULL,
			created_at TEXT NOT NULL,
			metadata_json TEXT NOT NULL,
			UNIQUE(source_id, seq)
		)`,
		`CREATE INDEX IF NOT EXISTS entries_by_source ON entries(source_id, seq)`,
		`CREATE TABLE IF NOT EXISTS chunks (
			chunk_id TEXT PRIMARY KEY,
			source_id TEXT NOT NULL REFERENCES sources(source_id) ON DELETE CASCADE,
			ordinal INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'document_span',
			wing TEXT NOT NULL,
			room TEXT NOT NULL,
			path TEXT NOT NULL,
			content TEXT NOT NULL,
			start_seq INTEGER NOT NULL DEFAULT 0,
			end_seq INTEGER NOT NULL DEFAULT 0,
			metadata_json TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			UNIQUE(source_id, ordinal)
		)`,
		`CREATE INDEX IF NOT EXISTS chunks_by_source ON chunks(source_id, ordinal)`,
		`CREATE TABLE IF NOT EXISTS chunk_entries (
			chunk_id TEXT NOT NULL REFERENCES chunks(chunk_id) ON DELETE CASCADE,
			entry_id TEXT NOT NULL REFERENCES entries(entry_id) ON DELETE CASCADE,
			ordinal INTEGER NOT NULL,
			PRIMARY KEY(chunk_id, entry_id)
		)`,
		`CREATE INDEX IF NOT EXISTS chunk_entries_by_entry ON chunk_entries(entry_id, ordinal)`,
		`CREATE TABLE IF NOT EXISTS source_sync (
			source_id TEXT PRIMARY KEY REFERENCES sources(source_id) ON DELETE CASCADE,
			sync_kind TEXT NOT NULL,
			external_ref TEXT NOT NULL,
			last_seen_at TEXT NOT NULL,
			last_scanned_at TEXT NOT NULL,
			source_version TEXT NOT NULL DEFAULT '',
			content_hash TEXT NOT NULL DEFAULT '',
			sync_status TEXT NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			metadata_json TEXT NOT NULL,
			UNIQUE(sync_kind, external_ref)
		)`,
		`CREATE INDEX IF NOT EXISTS source_sync_by_kind ON source_sync(sync_kind, external_ref)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
			chunk_id UNINDEXED,
			source_id UNINDEXED,
			wing UNINDEXED,
			room UNINDEXED,
			path UNINDEXED,
			content,
			tokenize = 'unicode61'
		)`,
	}
	for _, stmt := range stmts {
		if _, err := a.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	columns := []struct {
		table      string
		column     string
		definition string
	}{
		{"sources", "scope", "TEXT NOT NULL DEFAULT ''"},
		{"sources", "external_ref", "TEXT NOT NULL DEFAULT ''"},
		{"chunks", "kind", "TEXT NOT NULL DEFAULT 'document_span'"},
		{"chunks", "start_seq", "INTEGER NOT NULL DEFAULT 0"},
		{"chunks", "end_seq", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, column := range columns {
		if err := a.ensureColumn(ctx, column.table, column.column, column.definition); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) Capabilities(context.Context) (memorypalace.Capabilities, error) {
	return a.caps, nil
}

func (a *Adapter) UpsertSource(ctx context.Context, src memorypalace.Source) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.upsertSourceTx(ctx, tx, src); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Adapter) GetSource(ctx context.Context, sourceID string) (memorypalace.Source, error) {
	row := a.db.QueryRowContext(ctx, `SELECT `+sourceColumns+` FROM sources WHERE source_id = ?`, sourceID)
	return scanSource(row)
}

func (a *Adapter) ReplaceSourceDocument(ctx context.Context, src memorypalace.Source, entries []memorypalace.Entry, chunks []memorypalace.Chunk, links []memorypalace.ChunkEntry, sync memorypalace.SourceSync) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.replaceSourceDocumentTx(ctx, tx, src, entries, chunks, links, sync); err != nil {
		return err
	}
	return tx.Commit()
}

// ReplaceSourceDocumentWithVectors atomically replaces canonical document rows
// and vector embeddings in a single SQLite transaction. Vector-stage errors are
// wrapped in *memorypalace.VectorIndexError after rolling back the transaction.
func (a *Adapter) ReplaceSourceDocumentWithVectors(
	ctx context.Context,
	src memorypalace.Source,
	entries []memorypalace.Entry,
	chunks []memorypalace.Chunk,
	links []memorypalace.ChunkEntry,
	sync memorypalace.SourceSync,
	records []memorypalace.IndexRecord,
) error {
	var withVectors []memorypalace.IndexRecord
	var dim int
	var embedderName string
	if a.caps.Vector && len(records) > 0 {
		var err error
		withVectors, dim, embedderName, err = validateVectorRecords(records)
		if err != nil {
			return &memorypalace.VectorIndexError{Err: err}
		}
	}

	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := a.replaceSourceDocumentTx(ctx, tx, src, entries, chunks, links, sync); err != nil {
		return err
	}
	if a.caps.Vector && len(withVectors) > 0 {
		if err := a.ensureVectorTableTx(ctx, tx, dim, embedderName); err != nil {
			return &memorypalace.VectorIndexError{Err: err}
		}
		if err := a.upsertVectorsTx(ctx, tx, withVectors); err != nil {
			return &memorypalace.VectorIndexError{Err: err}
		}
	}
	return tx.Commit()
}

func (a *Adapter) replaceSourceDocumentTx(
	ctx context.Context,
	tx *sql.Tx,
	src memorypalace.Source,
	entries []memorypalace.Entry,
	chunks []memorypalace.Chunk,
	links []memorypalace.ChunkEntry,
	sync memorypalace.SourceSync,
) error {
	if err := a.upsertSourceTx(ctx, tx, src); err != nil {
		return err
	}
	if err := a.replaceEntriesTx(ctx, tx, src.ID, entries); err != nil {
		return err
	}
	if err := a.replaceChunksTx(ctx, tx, src.ID, chunks); err != nil {
		return err
	}
	if err := a.replaceChunkEntriesTx(ctx, tx, src.ID, links); err != nil {
		return err
	}
	if sync.SourceID != "" {
		if err := a.upsertSourceSyncTx(ctx, tx, sync); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) ReplaceEntries(ctx context.Context, sourceID string, entries []memorypalace.Entry) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.replaceEntriesTx(ctx, tx, sourceID, entries); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Adapter) ReplaceChunks(ctx context.Context, sourceID string, chunks []memorypalace.Chunk) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.replaceChunksTx(ctx, tx, sourceID, chunks); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Adapter) ReplaceChunkEntries(ctx context.Context, sourceID string, links []memorypalace.ChunkEntry) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.replaceChunkEntriesTx(ctx, tx, sourceID, links); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Adapter) ListEntries(ctx context.Context, sourceID string) ([]memorypalace.Entry, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT `+entryColumns+` FROM entries WHERE source_id = ? ORDER BY seq ASC`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntries(rows)
}

func (a *Adapter) UpsertSourceSync(ctx context.Context, sync memorypalace.SourceSync) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.upsertSourceSyncTx(ctx, tx, sync); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Adapter) GetSourceSync(ctx context.Context, sourceID string) (memorypalace.SourceSync, error) {
	row := a.db.QueryRowContext(ctx, `SELECT `+sourceSyncColumns+` FROM source_sync WHERE source_id = ?`, sourceID)
	return scanSourceSync(row)
}

func (a *Adapter) GetSourceSyncByExternalRef(ctx context.Context, syncKind string, externalRef string) (memorypalace.SourceSync, error) {
	row := a.db.QueryRowContext(ctx, `SELECT `+sourceSyncColumns+` FROM source_sync WHERE sync_kind = ? AND external_ref = ?`, syncKind, externalRef)
	return scanSourceSync(row)
}

func (a *Adapter) ListSourceSyncByKind(ctx context.Context, syncKind string) ([]memorypalace.SourceSync, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT `+sourceSyncColumns+` FROM source_sync WHERE sync_kind = ? ORDER BY external_ref ASC`, syncKind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSourceSyncRows(rows)
}

func (a *Adapter) MarkSourceMissing(ctx context.Context, syncKind string, externalRef string, seenAt time.Time) error {
	_, err := a.db.ExecContext(ctx, `
		UPDATE source_sync
		SET last_scanned_at = ?,
			sync_status = CASE
				WHEN sync_status = ? THEN sync_status
				ELSE ?
			END
		WHERE sync_kind = ? AND external_ref = ?
	`,
		seenAt.UTC().Format(time.RFC3339Nano),
		string(memorypalace.SyncStatusTombstoned),
		string(memorypalace.SyncStatusMissing),
		syncKind,
		externalRef,
	)
	return err
}

func (a *Adapter) DeleteSource(ctx context.Context, sourceID string) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks_fts WHERE source_id = ?`, sourceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_vec WHERE source_id = ?`, sourceID); err != nil && !isNoSuchTable(err) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sources WHERE source_id = ?`, sourceID); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Adapter) GetChunk(ctx context.Context, chunkID string) (memorypalace.Chunk, error) {
	row := a.db.QueryRowContext(ctx, `SELECT `+chunkColumns+` FROM chunks WHERE chunk_id = ?`, chunkID)
	return scanChunk(row)
}

func (a *Adapter) GetChunks(ctx context.Context, chunkIDs []string) ([]memorypalace.Chunk, error) {
	if len(chunkIDs) == 0 {
		return []memorypalace.Chunk{}, nil
	}
	unique := make([]string, 0, len(chunkIDs))
	seen := make(map[string]struct{}, len(chunkIDs))
	for _, id := range chunkIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}

	byID := make(map[string]memorypalace.Chunk, len(unique))
	for start := 0; start < len(unique); start += chunkBatchSize {
		end := start + chunkBatchSize
		if end > len(unique) {
			end = len(unique)
		}
		batch := unique[start:end]
		placeholders := strings.Repeat("?,", len(batch))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := a.db.QueryContext(ctx, `SELECT `+chunkColumns+` FROM chunks WHERE chunk_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		fetched, scanErr := scanChunks(rows)
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		for _, chunk := range fetched {
			byID[chunk.ID] = chunk
		}
	}

	out := make([]memorypalace.Chunk, 0, len(chunkIDs))
	for _, id := range chunkIDs {
		if chunk, ok := byID[id]; ok {
			out = append(out, chunk)
		}
	}
	return out, nil
}

func (a *Adapter) ListBySource(ctx context.Context, sourceID string) ([]memorypalace.Chunk, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT `+chunkColumns+` FROM chunks WHERE source_id = ? ORDER BY ordinal ASC`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanChunks(rows)
}

func (a *Adapter) configure(isMemory bool) error {
	pragmas := []string{
		`PRAGMA foreign_keys = ON`,
		`PRAGMA busy_timeout = ` + defaultBusyMillis,
	}
	if !isMemory {
		pragmas = append(pragmas, `PRAGMA journal_mode = WAL`)
	}
	for _, stmt := range pragmas {
		if _, err := a.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) probeCapabilities(ctx context.Context) (memorypalace.Capabilities, error) {
	caps := memorypalace.Capabilities{
		Driver:  driverName,
		Keyword: false,
		Vector:  false,
	}
	if err := a.db.QueryRowContext(ctx, `SELECT sqlite_version()`).Scan(&caps.SQLiteVersion); err != nil {
		return caps, err
	}
	if err := a.db.QueryRowContext(ctx, `SELECT vec_version()`).Scan(&caps.VectorVersion); err == nil {
		caps.Vector = true
	}
	if _, err := a.db.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.__fts_probe USING fts5(content)`); err == nil {
		caps.Keyword = true
		_, _ = a.db.ExecContext(ctx, `DROP TABLE temp.__fts_probe`)
	}
	return caps, nil
}

func (a *Adapter) ensureColumn(ctx context.Context, table string, column string, definition string) error {
	ok, err := a.columnExists(ctx, table, column)
	if err != nil || ok {
		return err
	}
	_, err = a.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, definition))
	return err
}

func (a *Adapter) columnExists(ctx context.Context, table string, column string) (bool, error) {
	rows, err := a.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (a *Adapter) upsertSourceTx(ctx context.Context, tx *sql.Tx, src memorypalace.Source) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO sources (
			source_id, kind, scope, path, title, external_ref, content_hash, metadata_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET
			kind = excluded.kind,
			scope = excluded.scope,
			path = excluded.path,
			title = excluded.title,
			external_ref = excluded.external_ref,
			content_hash = excluded.content_hash,
			metadata_json = excluded.metadata_json,
			updated_at = excluded.updated_at
	`,
		src.ID,
		defaultString(src.Kind, "memory"),
		src.Scope,
		src.Path,
		defaultString(src.Title, filepath.Base(src.Path)),
		src.ExternalRef,
		src.ContentHash,
		mustJSON(src.Metadata),
		src.CreatedAt.UTC().Format(time.RFC3339Nano),
		src.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

func (a *Adapter) replaceEntriesTx(ctx context.Context, tx *sql.Tx, sourceID string, entries []memorypalace.Entry) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE source_id = ?`, sourceID); err != nil {
		return err
	}
	for _, entry := range entries {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO entries (
				entry_id, source_id, seq, parent_entry_id, kind, role, name, status, text, payload_json, content_hash, event_at, created_at, metadata_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			entry.ID,
			sourceID,
			entry.Seq,
			entry.ParentEntryID,
			entry.Kind,
			entry.Role,
			entry.Name,
			entry.Status,
			entry.Text,
			defaultString(entry.PayloadJSON, "{}"),
			entry.ContentHash,
			entry.EventAt.UTC().Format(time.RFC3339Nano),
			entry.CreatedAt.UTC().Format(time.RFC3339Nano),
			mustJSON(entry.Metadata),
		); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) replaceChunksTx(ctx context.Context, tx *sql.Tx, sourceID string, chunks []memorypalace.Chunk) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks_fts WHERE source_id = ?`, sourceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_vec WHERE source_id = ?`, sourceID); err != nil && !isNoSuchTable(err) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE source_id = ?`, sourceID); err != nil {
		return err
	}
	for _, chunk := range chunks {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks (
				chunk_id, source_id, ordinal, kind, wing, room, path, content, start_seq, end_seq, metadata_json, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			chunk.ID,
			sourceID,
			chunk.Ordinal,
			defaultString(chunk.Kind, "document_span"),
			defaultString(chunk.Wing, "durable-memory"),
			defaultString(chunk.Room, "general"),
			chunk.Path,
			chunk.Content,
			chunk.StartSeq,
			chunk.EndSeq,
			mustJSON(chunk.Metadata),
			chunk.CreatedAt.UTC().Format(time.RFC3339Nano),
			chunk.UpdatedAt.UTC().Format(time.RFC3339Nano),
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunks_fts (chunk_id, source_id, wing, room, path, content)
			VALUES (?, ?, ?, ?, ?, ?)
		`,
			chunk.ID,
			sourceID,
			defaultString(chunk.Wing, "durable-memory"),
			defaultString(chunk.Room, "general"),
			chunk.Path,
			chunk.Content,
		); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) replaceChunkEntriesTx(ctx context.Context, tx *sql.Tx, sourceID string, links []memorypalace.ChunkEntry) error {
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM chunk_entries
		WHERE chunk_id IN (SELECT chunk_id FROM chunks WHERE source_id = ?)
	`, sourceID); err != nil {
		return err
	}
	for _, link := range links {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunk_entries (chunk_id, entry_id, ordinal)
			VALUES (?, ?, ?)
		`, link.ChunkID, link.EntryID, link.Ordinal); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) upsertSourceSyncTx(ctx context.Context, tx *sql.Tx, sync memorypalace.SourceSync) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO source_sync (
			source_id, sync_kind, external_ref, last_seen_at, last_scanned_at, source_version, content_hash, sync_status, last_error, metadata_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_id) DO UPDATE SET
			sync_kind = excluded.sync_kind,
			external_ref = excluded.external_ref,
			last_seen_at = excluded.last_seen_at,
			last_scanned_at = excluded.last_scanned_at,
			source_version = excluded.source_version,
			content_hash = excluded.content_hash,
			sync_status = excluded.sync_status,
			last_error = excluded.last_error,
			metadata_json = excluded.metadata_json
	`,
		sync.SourceID,
		sync.SyncKind,
		sync.ExternalRef,
		sync.LastSeenAt.UTC().Format(time.RFC3339Nano),
		sync.LastScannedAt.UTC().Format(time.RFC3339Nano),
		sync.SourceVersion,
		sync.ContentHash,
		defaultSyncStatus(sync.Status),
		sync.LastError,
		mustJSON(sync.Metadata),
	)
	return err
}

func defaultString(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func defaultSyncStatus(status memorypalace.SyncStatus) string {
	if strings.TrimSpace(string(status)) == "" {
		return activeSyncState
	}
	return string(status)
}

func mustJSON(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func parseJSONMap(raw string) map[string]string {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]string{}
	}
	if out == nil {
		return map[string]string{}
	}
	return out
}

func parseTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

func isNoSuchTable(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no such table")
}

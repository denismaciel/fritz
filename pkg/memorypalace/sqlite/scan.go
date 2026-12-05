package sqlite

import (
	"database/sql"
	"errors"

	"fritz/pkg/memorypalace"
)

const (
	sourceColumns       = `source_id, kind, scope, path, title, external_ref, content_hash, metadata_json, created_at, updated_at`
	entryColumns        = `entry_id, source_id, seq, parent_entry_id, kind, role, name, status, text, payload_json, content_hash, event_at, created_at, metadata_json`
	chunkColumns        = `chunk_id, source_id, ordinal, kind, wing, room, path, content, start_seq, end_seq, metadata_json, created_at, updated_at`
	chunkColumnsAliased = `c.chunk_id, c.source_id, c.ordinal, c.kind, c.wing, c.room, c.path, c.content, c.start_seq, c.end_seq, c.metadata_json, c.created_at, c.updated_at`
	sourceSyncColumns   = `source_id, sync_kind, external_ref, last_seen_at, last_scanned_at, source_version, content_hash, sync_status, last_error, metadata_json`
)

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSource(row rowScanner) (memorypalace.Source, error) {
	var src memorypalace.Source
	var metadataJSON, createdAt, updatedAt string
	err := row.Scan(
		&src.ID,
		&src.Kind,
		&src.Scope,
		&src.Path,
		&src.Title,
		&src.ExternalRef,
		&src.ContentHash,
		&metadataJSON,
		&createdAt,
		&updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return memorypalace.Source{}, memorypalace.ErrNotFound
	}
	if err != nil {
		return memorypalace.Source{}, err
	}
	src.Metadata = parseJSONMap(metadataJSON)
	src.CreatedAt = parseTime(createdAt)
	src.UpdatedAt = parseTime(updatedAt)
	return src, nil
}

func scanChunk(row rowScanner) (memorypalace.Chunk, error) {
	var chunk memorypalace.Chunk
	var metadataJSON, createdAt, updatedAt string
	err := row.Scan(
		&chunk.ID,
		&chunk.SourceID,
		&chunk.Ordinal,
		&chunk.Kind,
		&chunk.Wing,
		&chunk.Room,
		&chunk.Path,
		&chunk.Content,
		&chunk.StartSeq,
		&chunk.EndSeq,
		&metadataJSON,
		&createdAt,
		&updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return memorypalace.Chunk{}, memorypalace.ErrNotFound
	}
	if err != nil {
		return memorypalace.Chunk{}, err
	}
	chunk.Metadata = parseJSONMap(metadataJSON)
	chunk.CreatedAt = parseTime(createdAt)
	chunk.UpdatedAt = parseTime(updatedAt)
	return chunk, nil
}

func scanChunkWithMetric(row rowScanner) (memorypalace.Chunk, float64, error) {
	var chunk memorypalace.Chunk
	var metadataJSON, createdAt, updatedAt string
	var metric float64
	if err := row.Scan(
		&chunk.ID,
		&chunk.SourceID,
		&chunk.Ordinal,
		&chunk.Kind,
		&chunk.Wing,
		&chunk.Room,
		&chunk.Path,
		&chunk.Content,
		&chunk.StartSeq,
		&chunk.EndSeq,
		&metadataJSON,
		&createdAt,
		&updatedAt,
		&metric,
	); err != nil {
		return memorypalace.Chunk{}, 0, err
	}
	chunk.Metadata = parseJSONMap(metadataJSON)
	chunk.CreatedAt = parseTime(createdAt)
	chunk.UpdatedAt = parseTime(updatedAt)
	return chunk, metric, nil
}

func scanChunks(rows *sql.Rows) ([]memorypalace.Chunk, error) {
	var chunks []memorypalace.Chunk
	for rows.Next() {
		chunk, err := scanChunk(rows)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, chunk)
	}
	return chunks, rows.Err()
}

func scanEntry(row rowScanner) (memorypalace.Entry, error) {
	var entry memorypalace.Entry
	var metadataJSON, eventAt, createdAt string
	if err := row.Scan(
		&entry.ID,
		&entry.SourceID,
		&entry.Seq,
		&entry.ParentEntryID,
		&entry.Kind,
		&entry.Role,
		&entry.Name,
		&entry.Status,
		&entry.Text,
		&entry.PayloadJSON,
		&entry.ContentHash,
		&eventAt,
		&createdAt,
		&metadataJSON,
	); err != nil {
		return memorypalace.Entry{}, err
	}
	entry.EventAt = parseTime(eventAt)
	entry.CreatedAt = parseTime(createdAt)
	entry.Metadata = parseJSONMap(metadataJSON)
	return entry, nil
}

func scanEntries(rows *sql.Rows) ([]memorypalace.Entry, error) {
	var entries []memorypalace.Entry
	for rows.Next() {
		entry, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func scanSourceSync(row rowScanner) (memorypalace.SourceSync, error) {
	var sync memorypalace.SourceSync
	var seenAt, scannedAt, metadataJSON, status string
	err := row.Scan(
		&sync.SourceID,
		&sync.SyncKind,
		&sync.ExternalRef,
		&seenAt,
		&scannedAt,
		&sync.SourceVersion,
		&sync.ContentHash,
		&status,
		&sync.LastError,
		&metadataJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return memorypalace.SourceSync{}, memorypalace.ErrNotFound
	}
	if err != nil {
		return memorypalace.SourceSync{}, err
	}
	sync.LastSeenAt = parseTime(seenAt)
	sync.LastScannedAt = parseTime(scannedAt)
	sync.Status = memorypalace.SyncStatus(status)
	sync.Metadata = parseJSONMap(metadataJSON)
	return sync, nil
}

func scanSourceSyncRows(rows *sql.Rows) ([]memorypalace.SourceSync, error) {
	var out []memorypalace.SourceSync
	for rows.Next() {
		sync, err := scanSourceSync(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sync)
	}
	return out, rows.Err()
}

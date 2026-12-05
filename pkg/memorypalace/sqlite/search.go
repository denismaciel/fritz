package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"fritz/pkg/memorypalace"
)

const maxVecKNNK = 4096

func (a *Adapter) Upsert(ctx context.Context, records []memorypalace.IndexRecord) error {
	if len(records) == 0 || !a.caps.Vector {
		return nil
	}
	withVectors, dim, embedderName, err := validateVectorRecords(records)
	if err != nil {
		return err
	}
	if len(withVectors) == 0 {
		return nil
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := a.ensureVectorTableTx(ctx, tx, dim, embedderName); err != nil {
		return err
	}
	if err := a.upsertVectorsTx(ctx, tx, withVectors); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *Adapter) DeleteBySource(ctx context.Context, sourceID string) error {
	_, err := a.db.ExecContext(ctx, `DELETE FROM chunk_vec WHERE source_id = ?`, sourceID)
	if isNoSuchTable(err) {
		return nil
	}
	return err
}

func (a *Adapter) Search(ctx context.Context, req memorypalace.SearchRequest) ([]memorypalace.SearchHit, error) {
	if strings.TrimSpace(req.Query) == "" {
		return nil, memorypalace.ErrInvalidRequest
	}
	if req.Limit <= 0 {
		req.Limit = defaultLimit
	}
	if req.Mode == "" {
		req.Mode = memorypalace.SearchModeHybrid
	}
	switch req.Mode {
	case memorypalace.SearchModeKeyword:
		return a.searchKeyword(ctx, req)
	case memorypalace.SearchModeVector:
		if len(req.QueryVector) == 0 {
			return nil, memorypalace.ErrMissingEmbedder
		}
		if !a.caps.Vector {
			return nil, memorypalace.ErrVectorUnsupported
		}
		return a.searchVector(ctx, req)
	case memorypalace.SearchModeHybrid:
		keywordHits, kwErr := a.searchKeyword(ctx, req)
		if kwErr != nil {
			if ctx.Err() != nil || len(req.QueryVector) == 0 || !a.caps.Vector {
				return nil, kwErr
			}
			vectorHits, vecErr := a.searchVector(ctx, req)
			if vecErr != nil {
				return nil, kwErr
			}
			return vectorHits, nil
		}
		if len(req.QueryVector) == 0 || !a.caps.Vector {
			return keywordHits, nil
		}
		vectorHits, err := a.searchVector(ctx, req)
		if err != nil {
			if errors.Is(err, memorypalace.ErrVectorUnsupported) {
				return keywordHits, nil
			}
			return nil, err
		}
		if len(vectorHits) == 0 {
			return keywordHits, nil
		}
		return fuseHybrid(keywordHits, vectorHits, req.Limit), nil
	default:
		return nil, memorypalace.ErrInvalidRequest
	}
}

func validateVectorRecords(records []memorypalace.IndexRecord) ([]memorypalace.IndexRecord, int, string, error) {
	var withVectors []memorypalace.IndexRecord
	var dim int
	var embedderName string
	for _, record := range records {
		if len(record.Vector) == 0 {
			continue
		}
		if strings.TrimSpace(record.Chunk.ID) == "" {
			return nil, 0, "", fmt.Errorf("%w: chunk id required for vector upsert", memorypalace.ErrInvalidRequest)
		}
		if dim == 0 {
			dim = len(record.Vector)
		} else if len(record.Vector) != dim {
			return nil, 0, "", fmt.Errorf("%w: inconsistent vector dimensions in batch have=%d want=%d", memorypalace.ErrInvalidRequest, len(record.Vector), dim)
		}
		name := strings.TrimSpace(record.Embedder)
		if name != "" {
			if embedderName == "" {
				embedderName = name
			} else if embedderName != name {
				return nil, 0, "", fmt.Errorf("%w: inconsistent embedder names in batch have=%q want=%q", memorypalace.ErrInvalidRequest, name, embedderName)
			}
		}
		withVectors = append(withVectors, record)
	}
	return withVectors, dim, embedderName, nil
}

func (a *Adapter) ensureVectorTableTx(ctx context.Context, tx *sql.Tx, dim int, embedderName string) error {
	if !a.caps.Vector {
		return nil
	}
	if dim <= 0 {
		return fmt.Errorf("%w: vector dimension must be positive", memorypalace.ErrInvalidRequest)
	}
	currentDim, currentName, err := a.vectorMetaTx(ctx, tx)
	if err != nil {
		return err
	}
	if currentDim == 0 {
		stmt := fmt.Sprintf(`
			CREATE VIRTUAL TABLE IF NOT EXISTS chunk_vec USING vec0(
				chunk_id TEXT PRIMARY KEY,
				source_id TEXT,
				embedding FLOAT[%d]
			)
		`, dim)
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
		if err := upsertMetaTx(ctx, tx, metaVectorDim, strconv.Itoa(dim)); err != nil {
			return err
		}
		if embedderName != "" {
			if err := upsertMetaTx(ctx, tx, metaVectorName, embedderName); err != nil {
				return err
			}
		}
		return nil
	}
	if currentDim != dim {
		return fmt.Errorf("%w: vector dimension mismatch have=%d want=%d", memorypalace.ErrInvalidRequest, dim, currentDim)
	}
	if embedderName != "" {
		if currentName != "" && currentName != embedderName {
			return fmt.Errorf("%w: vector embedder mismatch have=%q want=%q", memorypalace.ErrInvalidRequest, embedderName, currentName)
		}
		if currentName == "" {
			if err := upsertMetaTx(ctx, tx, metaVectorName, embedderName); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Adapter) upsertVectorsTx(ctx context.Context, tx *sql.Tx, records []memorypalace.IndexRecord) error {
	for _, record := range records {
		blob, err := serializeVector(record.Vector)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_vec WHERE chunk_id = ?`, record.Chunk.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chunk_vec (chunk_id, source_id, embedding)
			VALUES (?, ?, ?)
		`, record.Chunk.ID, record.Chunk.SourceID, blob); err != nil {
			return err
		}
	}
	return nil
}

func upsertMetaTx(ctx context.Context, tx *sql.Tx, key string, value string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO meta(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	return err
}

func (a *Adapter) vectorMeta(ctx context.Context) (int, string, error) {
	return queryVectorMeta(ctx, a.db)
}

func (a *Adapter) vectorMetaTx(ctx context.Context, tx *sql.Tx) (int, string, error) {
	return queryVectorMeta(ctx, tx)
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func queryVectorMeta(ctx context.Context, q queryRower) (int, string, error) {
	var dim int
	var rawDim string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaVectorDim).Scan(&rawDim)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", err
	}
	if err == nil && strings.TrimSpace(rawDim) != "" {
		parsed, parseErr := strconv.Atoi(strings.TrimSpace(rawDim))
		if parseErr != nil {
			return 0, "", fmt.Errorf("invalid vector dimension metadata %q: %w", rawDim, parseErr)
		}
		dim = parsed
	}
	var embedderName string
	err = q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaVectorName).Scan(&embedderName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", err
	}
	return dim, strings.TrimSpace(embedderName), nil
}

// escapeFTSQuery converts arbitrary user input into a safe FTS5 MATCH query.
// Each whitespace-delimited term that contains at least one Unicode letter or
// number is double-quoted with internal quotes escaped so punctuation, paths,
// hyphens, colons, parentheses, and FTS5 boolean/NEAR operators are treated as
// literal search terms rather than query syntax.
func escapeFTSQuery(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\x00", " ")
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return ""
	}
	terms := make([]string, 0, len(fields))
	for _, field := range fields {
		if !hasFTSTokenRune(field) {
			continue
		}
		escaped := strings.ReplaceAll(field, `"`, `""`)
		terms = append(terms, `"`+escaped+`"`)
	}
	return strings.Join(terms, " ")
}

func hasFTSTokenRune(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

func appendSearchFilterClauses(filter memorypalace.SearchFilter, query *strings.Builder, args *[]any) {
	if !filter.IncludeInactive {
		query.WriteString(` AND (ss.source_id IS NULL OR ss.sync_status = ?)`)
		*args = append(*args, activeSyncState)
	}
	if filter.SourceID != "" {
		query.WriteString(` AND c.source_id = ?`)
		*args = append(*args, filter.SourceID)
	}
	if filter.Wing != "" {
		query.WriteString(` AND c.wing = ?`)
		*args = append(*args, filter.Wing)
	}
	if filter.Room != "" {
		query.WriteString(` AND c.room = ?`)
		*args = append(*args, filter.Room)
	}
	if filter.PathPrefix != "" {
		query.WriteString(` AND substr(c.path, 1, length(?)) = ?`)
		*args = append(*args, filter.PathPrefix, filter.PathPrefix)
	}
}

func (a *Adapter) searchKeyword(ctx context.Context, req memorypalace.SearchRequest) ([]memorypalace.SearchHit, error) {
	ftsQuery := escapeFTSQuery(req.Query)
	if ftsQuery == "" {
		return nil, nil
	}
	var query strings.Builder
	query.WriteString(`SELECT ` + chunkColumnsAliased + `, bm25(chunks_fts) AS rank
		FROM chunks_fts
		JOIN chunks AS c ON c.chunk_id = chunks_fts.chunk_id
		LEFT JOIN source_sync AS ss ON ss.source_id = c.source_id
		WHERE chunks_fts MATCH ?`)
	args := []any{ftsQuery}
	appendSearchFilterClauses(req.Filter, &query, &args)
	query.WriteString(` ORDER BY rank ASC LIMIT ?`)
	args = append(args, req.Limit)

	rows, err := a.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []memorypalace.SearchHit
	for rows.Next() {
		chunk, rawBM25, err := scanChunkWithMetric(rows)
		if err != nil {
			return nil, err
		}
		hits = append(hits, memorypalace.SearchHit{
			Chunk:        chunk,
			Score:        normalizeBM25(rawBM25),
			KeywordScore: -rawBM25,
		})
	}
	return hits, rows.Err()
}

func (a *Adapter) searchVector(ctx context.Context, req memorypalace.SearchRequest) ([]memorypalace.SearchHit, error) {
	currentDim, currentName, err := a.vectorMeta(ctx)
	if err != nil {
		return nil, err
	}
	if currentDim > 0 && len(req.QueryVector) != currentDim {
		return nil, fmt.Errorf("%w: query vector dimension mismatch have=%d want=%d", memorypalace.ErrInvalidRequest, len(req.QueryVector), currentDim)
	}
	if reqName := strings.TrimSpace(req.Embedder); currentName != "" && reqName != "" && currentName != reqName {
		return nil, fmt.Errorf("%w: query vector embedder mismatch have=%q want=%q", memorypalace.ErrInvalidRequest, reqName, currentName)
	}

	blob, err := serializeVector(req.QueryVector)
	if err != nil {
		return nil, err
	}

	var totalVectors int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunk_vec`).Scan(&totalVectors); err != nil {
		if isNoSuchTable(err) {
			return nil, nil
		}
		return nil, err
	}
	if totalVectors == 0 {
		return nil, nil
	}

	maxK := totalVectors
	if maxK > maxVecKNNK {
		maxK = maxVecKNNK
	}
	k := req.Limit * 5
	if k < req.Limit {
		k = req.Limit
	}
	if k > maxK {
		k = maxK
	}

	for {
		hits, err := a.searchVectorKNN(ctx, blob, k, req)
		if err != nil {
			if isNoSuchTable(err) {
				return nil, nil
			}
			return nil, err
		}
		if len(hits) >= req.Limit || k >= totalVectors {
			return hits, nil
		}
		if k >= maxK {
			return a.searchVectorFilteredFallback(ctx, blob, req)
		}
		nextK := k * 4
		if nextK > maxK {
			nextK = maxK
		}
		k = nextK
	}
}

func (a *Adapter) searchVectorKNN(ctx context.Context, blob []byte, k int, req memorypalace.SearchRequest) ([]memorypalace.SearchHit, error) {
	var query strings.Builder
	query.WriteString(`SELECT ` + chunkColumnsAliased + `, v.distance
		FROM chunk_vec AS v
		JOIN chunks AS c ON c.chunk_id = v.chunk_id
		LEFT JOIN source_sync AS ss ON ss.source_id = c.source_id
		WHERE v.embedding MATCH ?
		  AND k = ?`)
	args := []any{blob, k}
	appendSearchFilterClauses(req.Filter, &query, &args)
	query.WriteString(` ORDER BY v.distance ASC LIMIT ?`)
	args = append(args, req.Limit)

	rows, err := a.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []memorypalace.SearchHit
	for rows.Next() {
		chunk, distance, err := scanChunkWithMetric(rows)
		if err != nil {
			return nil, err
		}
		hits = append(hits, memorypalace.SearchHit{
			Chunk:          chunk,
			Score:          normalizeVectorDistance(distance),
			VectorDistance: distance,
		})
	}
	return hits, rows.Err()
}

func (a *Adapter) searchVectorFilteredFallback(ctx context.Context, blob []byte, req memorypalace.SearchRequest) ([]memorypalace.SearchHit, error) {
	var query strings.Builder
	query.WriteString(`SELECT ` + chunkColumnsAliased + `, vec_distance_L2(v.embedding, ?) AS distance
		FROM chunk_vec AS v
		JOIN chunks AS c ON c.chunk_id = v.chunk_id
		LEFT JOIN source_sync AS ss ON ss.source_id = c.source_id
		WHERE 1=1`)
	args := []any{blob}
	appendSearchFilterClauses(req.Filter, &query, &args)
	query.WriteString(` ORDER BY distance ASC LIMIT ?`)
	args = append(args, req.Limit)

	rows, err := a.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []memorypalace.SearchHit
	for rows.Next() {
		chunk, distance, err := scanChunkWithMetric(rows)
		if err != nil {
			return nil, err
		}
		hits = append(hits, memorypalace.SearchHit{
			Chunk:          chunk,
			Score:          normalizeVectorDistance(distance),
			VectorDistance: distance,
		})
	}
	return hits, rows.Err()
}

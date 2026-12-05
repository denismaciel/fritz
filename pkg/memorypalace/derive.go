package memorypalace

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	documentChunkKind     = "document_span"
	documentDeriveVersion = "v1"
	maxChunkChars         = 900
)

func deriveDocument(source Source, entries []Entry) ([]Chunk, []ChunkEntry, error) {
	if strings.TrimSpace(source.ID) == "" {
		return nil, nil, fmt.Errorf("%w: source id required", ErrInvalidRequest)
	}
	sorted := append([]Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Seq == sorted[j].Seq {
			return sorted[i].ID < sorted[j].ID
		}
		return sorted[i].Seq < sorted[j].Seq
	})

	var chunks []Chunk
	var links []ChunkEntry
	for _, entry := range sorted {
		if strings.TrimSpace(entry.ID) == "" {
			return nil, nil, fmt.Errorf("%w: entry id required", ErrInvalidRequest)
		}
		if strings.TrimSpace(entry.Text) == "" {
			continue
		}
		parts := splitDocumentText(entry.Text, maxChunkChars)
		for idx, part := range parts {
			chunkID := stableID("chunk", source.ID, entry.ID, fmt.Sprintf("%d", idx), part)
			metadata := map[string]string{
				"derivation_version": documentDeriveVersion,
				"entry_id":           entry.ID,
				"entry_kind":         entry.Kind,
				"source_kind":        source.Kind,
			}
			if wing := firstNonEmpty(entry.Metadata["wing"], source.Metadata["wing"]); wing != "" {
				metadata["wing"] = wing
			}
			if room := firstNonEmpty(entry.Metadata["room"], source.Metadata["room"]); room != "" {
				metadata["room"] = room
			}
			chunks = append(chunks, Chunk{
				ID:       chunkID,
				SourceID: source.ID,
				Ordinal:  len(chunks),
				Kind:     documentChunkKind,
				Wing:     firstNonEmpty(entry.Metadata["wing"], source.Metadata["wing"], "documents"),
				Room:     firstNonEmpty(entry.Metadata["room"], source.Metadata["room"], "general"),
				Path:     source.Path,
				Content:  part,
				StartSeq: entry.Seq,
				EndSeq:   entry.Seq,
				Metadata: metadata,
			})
			links = append(links, ChunkEntry{
				ChunkID: chunkID,
				EntryID: entry.ID,
				Ordinal: idx,
			})
		}
	}
	return chunks, links, nil
}

func splitDocumentText(text string, limit int) []string {
	text = normalizeLineEndings(text)
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return []string{text}
	}
	paragraphs := splitParagraphs(text)
	if len(paragraphs) == 0 {
		return []string{text}
	}
	var out []string
	var current []string
	currentRunes := 0
	flush := func() {
		if len(current) == 0 {
			return
		}
		out = append(out, strings.Join(current, "\n\n"))
		current = nil
		currentRunes = 0
	}
	for _, para := range paragraphs {
		paraRunes := utf8.RuneCountInString(para)
		if paraRunes > limit {
			flush()
			out = append(out, splitLongParagraph(para, limit)...)
			continue
		}
		nextRunes := currentRunes + paraRunes
		if len(current) > 0 {
			nextRunes += 2 // "\n\n"
		}
		if nextRunes > limit {
			flush()
		}
		current = append(current, para)
		currentRunes += paraRunes
		if len(current) > 1 {
			currentRunes += 2
		}
	}
	flush()
	if len(out) == 0 {
		return []string{text}
	}
	return out
}

func normalizeLineEndings(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return text
}

func splitParagraphs(text string) []string {
	lines := strings.Split(text, "\n")
	var out []string
	var current []string
	flush := func() {
		if len(current) == 0 {
			return
		}
		para := strings.TrimSpace(strings.Join(current, "\n"))
		if para != "" {
			out = append(out, para)
		}
		current = nil
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		current = append(current, line)
	}
	flush()
	return out
}

func splitLongParagraph(text string, limit int) []string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) == 0 {
		return nil
	}
	if limit <= 0 || len(runes) <= limit {
		return []string{string(runes)}
	}
	var out []string
	start := 0
	for start < len(runes) {
		for start < len(runes) && unicode.IsSpace(runes[start]) {
			start++
		}
		if start >= len(runes) {
			break
		}
		end := start + limit
		if end >= len(runes) {
			part := strings.TrimSpace(string(runes[start:]))
			if part != "" {
				out = append(out, part)
			}
			break
		}
		splitAt := end
		if !unicode.IsSpace(runes[end]) && !unicode.IsSpace(runes[end-1]) {
			for i := end - 1; i > start; i-- {
				if unicode.IsSpace(runes[i]) {
					splitAt = i
					break
				}
			}
		}
		part := strings.TrimSpace(string(runes[start:splitAt]))
		if part != "" {
			out = append(out, part)
		}
		start = splitAt
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

package memorypalace

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDeriveDocumentStableAndChunked(t *testing.T) {
	source := Source{
		ID:   "src-1",
		Kind: "document",
		Path: "docs/note.md",
		Metadata: map[string]string{
			"wing": "filesystem",
		},
	}
	entry := Entry{
		ID:       "entry-1",
		SourceID: "src-1",
		Seq:      0,
		Kind:     "document_body",
		Text:     "first paragraph\n\n" + strings.Repeat("long ", 300),
	}

	chunksA, linksA, err := deriveDocument(source, []Entry{entry})
	if err != nil {
		t.Fatalf("deriveDocument() error = %v", err)
	}
	chunksB, linksB, err := deriveDocument(source, []Entry{entry})
	if err != nil {
		t.Fatalf("deriveDocument() second error = %v", err)
	}
	if len(chunksA) < 2 {
		t.Fatalf("chunks = %#v", chunksA)
	}
	if len(chunksA) != len(chunksB) || len(linksA) != len(linksB) {
		t.Fatalf("non-deterministic lengths: %d %d / %d %d", len(chunksA), len(chunksB), len(linksA), len(linksB))
	}
	for i := range chunksA {
		if chunksA[i].ID != chunksB[i].ID {
			t.Fatalf("chunk ids differ: %q != %q", chunksA[i].ID, chunksB[i].ID)
		}
		if chunksA[i].Kind != "document_span" {
			t.Fatalf("chunk kind = %#v", chunksA[i])
		}
		if linksA[i].Ordinal != i {
			t.Fatalf("linksA[%d].Ordinal = %d, want %d", i, linksA[i].Ordinal, i)
		}
	}
}

func TestDeriveDocumentCRLFAndWhitespaceBlankLines(t *testing.T) {
	source := Source{ID: "src-crlf", Kind: "document", Path: "win.md"}
	p1 := strings.Repeat("alpha ", 100)
	p2 := strings.Repeat("beta ", 100)
	p3 := strings.Repeat("gamma ", 100)
	entry := Entry{
		ID:       "entry-crlf",
		SourceID: source.ID,
		Seq:      0,
		Kind:     "document_body",
		Text:     p1 + "\r\n\r\n" + p2 + "\r\n   \t  \r\n" + p3,
	}

	chunks, links, err := deriveDocument(source, []Entry{entry})
	if err != nil {
		t.Fatalf("deriveDocument() error = %v", err)
	}
	if len(chunks) != 3 {
		t.Fatalf("len(chunks) = %d, want 3 (each paragraph ~500-600 chars)", len(chunks))
	}
	for i, chunk := range chunks {
		if strings.Contains(chunk.Content, "\r") {
			t.Fatalf("chunk %d still contains CR: %q", i, chunk.Content)
		}
		if links[i].Ordinal != i {
			t.Fatalf("link[%d].Ordinal = %d, want %d", i, links[i].Ordinal, i)
		}
	}
	if !strings.HasPrefix(chunks[0].Content, "alpha") || !strings.HasPrefix(chunks[1].Content, "beta") || !strings.HasPrefix(chunks[2].Content, "gamma") {
		t.Fatalf("unexpected paragraph boundaries: %q | %q | %q", chunks[0].Content[:10], chunks[1].Content[:10], chunks[2].Content[:10])
	}
}

func TestDeriveDocumentWordBoundarySplitting(t *testing.T) {
	// Construct a single paragraph > maxChunkChars with distinctive words.
	words := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		words = append(words, "microservice")
	}
	text := strings.Join(words, " ")

	parts := splitDocumentText(text, maxChunkChars)
	if len(parts) < 3 {
		t.Fatalf("len(parts) = %d, want >= 3", len(parts))
	}
	reconstructed := strings.Join(parts, " ")
	if reconstructed != text {
		t.Fatalf("reconstructed text differs from original")
	}
	for i, part := range parts {
		if utf8.RuneCountInString(part) > maxChunkChars {
			t.Fatalf("part %d rune count = %d > %d", i, utf8.RuneCountInString(part), maxChunkChars)
		}
		for _, w := range strings.Fields(part) {
			if w != "microservice" {
				t.Fatalf("part %d split mid-word: got token %q", i, w)
			}
		}
	}

	// Unbroken long token (no spaces) must still split cleanly without looping.
	unbroken := strings.Repeat("x", maxChunkChars*2+17)
	hardParts := splitDocumentText(unbroken, maxChunkChars)
	if len(hardParts) != 3 {
		t.Fatalf("len(hardParts) = %d, want 3", len(hardParts))
	}
	if strings.Join(hardParts, "") != unbroken {
		t.Fatalf("unbroken reconstruction mismatch")
	}
}

func TestDeriveDocumentRuneLengthsNotBytes(t *testing.T) {
	// 500 3-byte CJK runes = 1500 bytes (> 900 bytes), but <= 900 runes!
	cjk := strings.Repeat("漢", 500)
	parts := splitDocumentText(cjk, maxChunkChars)
	if len(parts) != 1 {
		t.Fatalf("500 runes should fit in 1 chunk of max %d runes, got %d chunks", maxChunkChars, len(parts))
	}
	if parts[0] != cjk {
		t.Fatalf("content mismatch")
	}

	// Two 500-rune paragraphs should become 2 chunks, each valid UTF-8 and <= 900 runes.
	twoParas := cjk + "\n\n" + strings.Repeat("語", 500)
	parts2 := splitDocumentText(twoParas, maxChunkChars)
	if len(parts2) != 2 {
		t.Fatalf("len(parts2) = %d, want 2", len(parts2))
	}
	for i, p := range parts2 {
		if !utf8.ValidString(p) {
			t.Fatalf("part %d invalid UTF-8", i)
		}
		if utf8.RuneCountInString(p) > maxChunkChars {
			t.Fatalf("part %d runes = %d > %d", i, utf8.RuneCountInString(p), maxChunkChars)
		}
	}
}

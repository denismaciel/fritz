package slack

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRepro_BUG_34_SlackTableHeaderAndCodeSpan(t *testing.T) {
	input := "| H1 | H2 |\n| --- | --- |\n| A | B |\n| C | D |\n\nCheck `a < b & c > d` inline."
	rendered := markdownToSlackMessages(input)
	if len(rendered) != 1 {
		t.Fatalf("rendered len = %d, want 1", len(rendered))
	}
	got := flattenRenderedText(rendered)

	if !strings.Contains(got, "| H1 | H2 |") {
		t.Errorf("table header dropped in output:\n%s", got)
	}
	if !strings.Contains(got, "| --- | --- |") {
		t.Errorf("table separator malformed in output:\n%s", got)
	}
	if !strings.Contains(got, "| A | B |") || !strings.Contains(got, "| C | D |") {
		t.Errorf("table body rows missing in output:\n%s", got)
	}
	if strings.Contains(got, "&amp;lt;") || strings.Contains(got, "&amp;gt;") || strings.Contains(got, "&amp;amp;") {
		t.Errorf("CodeSpan double-escaped entities in output:\n%s", got)
	}
	if !strings.Contains(got, "`a &lt; b &amp; c &gt; d`") {
		t.Errorf("CodeSpan not escaped once as expected in output:\n%s", got)
	}
}

func TestRepro_BUG_52_SlackUTF8RuneSafeSplittingAndTruncation(t *testing.T) {
	t.Run("splitToMaxLength_utf8_single_line", func(t *testing.T) {
		// 3500 multi-byte runes (4-byte emoji + 3-byte CJK) > 3000 rune limit.
		line := strings.Repeat("🚀漢", 1750)
		chunks := splitToMaxLength(line, maxSectionTextLength)
		if len(chunks) != 2 {
			t.Fatalf("chunks len = %d, want 2", len(chunks))
		}
		var rebuilt strings.Builder
		for idx, chunk := range chunks {
			if !utf8.ValidString(chunk) {
				t.Fatalf("chunk %d is invalid UTF-8", idx)
			}
			if rc := utf8.RuneCountInString(chunk); rc > maxSectionTextLength {
				t.Fatalf("chunk %d rune count = %d, exceeds %d", idx, rc, maxSectionTextLength)
			}
			rebuilt.WriteString(chunk)
		}
		if rebuilt.String() != line {
			t.Fatalf("rebuilt string did not match original")
		}
	})

	t.Run("splitToMaxLength_multiline_utf8", func(t *testing.T) {
		line := strings.Repeat("é", 12)
		input := line + "\n" + line + "\n" + line
		chunks := splitToMaxLength(input, 20)
		if len(chunks) != 3 {
			t.Fatalf("chunks len = %d, want 3: %#v", len(chunks), chunks)
		}
		for idx, chunk := range chunks {
			if !utf8.ValidString(chunk) {
				t.Fatalf("chunk %d invalid UTF-8", idx)
			}
		}
	})

	t.Run("truncateFallbackText_utf8_safe", func(t *testing.T) {
		// 4500 3-byte runes; byte slicing at 4000 would corrupt UTF-8.
		input := strings.Repeat("中", 4500)
		got := truncateFallbackText(input)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateFallbackText produced invalid UTF-8")
		}
		if !strings.HasSuffix(got, "\n\n[truncated]") {
			t.Fatalf("expected truncated suffix")
		}
		prefix := strings.TrimSuffix(got, "\n\n[truncated]")
		if utf8.RuneCountInString(prefix) != maxFallbackTextLength {
			t.Fatalf("prefix rune count = %d, want %d", utf8.RuneCountInString(prefix), maxFallbackTextLength)
		}
	})
}

func TestMarkdownToSlackMessagesCoversAllBlocksAndPagination(t *testing.T) {
	md := strings.Join([]string{
		"# Heading",
		"",
		"Paragraph with **bold**, _italic_, ~~strike~~, [link](https://example.com), https://auto.example.com, and ![alt](https://img.example.com/a.png).",
		"",
		"> Quoted line",
		"",
		"1. First",
		"2. Second",
		"   - Nested bullet",
		"",
		"---",
		"",
		"    indented code",
	}, "\n")

	rendered := markdownToSlackMessages(md)
	if len(rendered) != 1 {
		t.Fatalf("rendered len = %d, want 1", len(rendered))
	}
	got := flattenRenderedText(rendered)
	for _, want := range []string{
		"*Heading*",
		"*bold*",
		"_italic_",
		"~strike~",
		"<https://example.com|link>",
		"<https://auto.example.com>",
		"<https://img.example.com/a.png|alt>",
		"> Quoted line",
		"1. First",
		"2. Second",
		"• Nested bullet",
		"--------",
		"indented code",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, got)
		}
	}

	// Empty markdown returns fallback message.
	empty := markdownToSlackMessages("   ")
	if len(empty) != 1 || !strings.Contains(empty[0].Text, "no text to display") {
		t.Fatalf("empty = %#v", empty)
	}

	// >50 blocks paginate across multiple Slack messages.
	var many []string
	for i := 0; i < maxBlocksPerMessage+5; i++ {
		many = append(many, "section")
	}
	paginated := sectionsToMessages(many)
	if len(paginated) != 2 {
		t.Fatalf("paginated len = %d, want 2", len(paginated))
	}
	if len(paginated[0].Blocks) != maxBlocksPerMessage || len(paginated[1].Blocks) != 5 {
		t.Fatalf("block counts = %d, %d", len(paginated[0].Blocks), len(paginated[1].Blocks))
	}
}

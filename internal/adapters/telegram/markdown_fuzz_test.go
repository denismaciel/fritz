package telegram

import "testing"

func FuzzMarkdownToTelegramHTML(f *testing.F) {
	f.Add("# Heading\n\n| A | B |\n| - | - |\n| `a < b` | **bold** |")
	f.Add("```go\nfmt.Println(\"<tag>&\")\n```")
	f.Add("> quote with `inline <code> & amp` and [link](https://example.com?a=1&b=2)")
	f.Add("unclosed **bold _italic `code")
	f.Fuzz(func(t *testing.T, input string) {
		_ = markdownToTelegramHTML(input)
	})
}

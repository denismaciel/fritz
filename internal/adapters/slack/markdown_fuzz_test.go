package slack

import "testing"

func FuzzMarkdownToSlackMessages(f *testing.F) {
	f.Add("# Heading\n\n| Col1 | Col2 |\n| ---- | ---- |\n| `a & b` | *text* |")
	f.Add("```sh\necho 'hello <world> & friends'\n```")
	f.Add(string([]byte{0xf0, 0x9f, 0x9a, 0x80}) + " unicode emoji chunking test")
	f.Fuzz(func(t *testing.T, input string) {
		_ = markdownToSlackMessages(input)
	})
}

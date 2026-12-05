package telegram

import (
	"strings"
	"testing"
)

func TestMarkdownToTelegramHTMLRendersCommonMarkdown(t *testing.T) {
	rendered := markdownToTelegramHTML("### Title\n\n- **one**\n- `two`\n\n```go\nfmt.Println(\"<hi>\")\n```")
	for _, want := range []string{
		"<b>Title</b>",
		"• <b>one</b>",
		"• <code>two</code>",
		"<pre>go\nfmt.Println(&#34;&lt;hi&gt;&#34;)</pre>",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered missing %q:\n%s", want, rendered)
		}
	}
}

func TestMarkdownToTelegramHTMLPreservesGFMTableHeadersAndEscapesOnce(t *testing.T) {
	input := "| **H1** | H2 |\n| --- | --- |\n| `a < b` | **Bold** & \"quoted\" |\n\n`a < b & \"c\" > d`"
	rendered := markdownToTelegramHTML(input)

	for _, want := range []string{
		"<pre>H1 | H2\n--- | ---\na &lt; b | Bold &amp; &#34;quoted&#34;</pre>",
		"<code>a &lt; b &amp; &#34;c&#34; &gt; d</code>",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered missing %q:\n%s", want, rendered)
		}
	}
	for _, forbidden := range []string{
		"&amp;lt;",
		"&amp;gt;",
		"&amp;amp;",
		"&amp;#34;",
		"&lt;b&gt;",
		"&lt;code&gt;",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("rendered unexpectedly contains %q:\n%s", forbidden, rendered)
		}
	}
}

func TestMarkdownToTelegramHTMLPreservesRawHTMLAsEscapedText(t *testing.T) {
	rendered := markdownToTelegramHTML("Pass <chat_id> to continue.")
	want := "Pass &lt;chat_id&gt; to continue."
	if rendered != want {
		t.Fatalf("rendered = %q, want %q", rendered, want)
	}
}

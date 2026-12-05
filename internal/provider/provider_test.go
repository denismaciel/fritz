package provider

import "testing"

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    Kind
		wantErr bool
	}{
		{name: "empty defaults to gemini", input: "", want: Gemini},
		{name: "whitespace defaults to gemini", input: "   ", want: Gemini},
		{name: "gemini", input: "gemini", want: Gemini},
		{name: "gemini with spaces", input: " gemini ", want: Gemini},
		{name: "openai-codex", input: "openai-codex", want: OpenAICodex},
		{name: "openai-codex with spaces", input: " openai-codex ", want: OpenAICodex},
		{name: "unsupported provider", input: "anthropic", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Parse(%q) = (%q, nil), want error", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) error = %v", tt.input, err)
			}
			if got != tt.want {
				t.Fatalf("Parse(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestMustParse(t *testing.T) {
	if got := MustParse(""); got != Gemini {
		t.Fatalf("MustParse(\"\") = %q, want %q", got, Gemini)
	}
	if got := MustParse("openai-codex"); got != OpenAICodex {
		t.Fatalf("MustParse(\"openai-codex\") = %q, want %q", got, OpenAICodex)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected MustParse to panic on unsupported provider")
		}
	}()
	_ = MustParse("nope")
}

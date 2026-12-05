package sse

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestWriteAndReadRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteData(&buf, "line1\nline2"); err != nil {
		t.Fatalf("WriteData() error = %v", err)
	}
	if err := WriteJSON(&buf, map[string]any{"ok": true}); err != nil {
		t.Fatalf("WriteJSON() error = %v", err)
	}
	if err := WriteDone(&buf); err != nil {
		t.Fatalf("WriteDone() error = %v", err)
	}

	var got []string
	if err := Read(&buf, func(ev Event) error {
		got = append(got, ev.Data)
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	want := []string{"line1\nline2", `{"ok":true}`, "[DONE]"}
	if len(got) != len(want) {
		t.Fatalf("got = %#v want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q want %q", i, got[i], want[i])
		}
	}
}

func TestWriteDataNormalizesCarriageReturns_BUG_51(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteData(&buf, "a\r\nb\rc\nd"); err != nil {
		t.Fatalf("WriteData() error = %v", err)
	}
	if strings.Contains(buf.String(), "\r") {
		t.Fatalf("wire output still contains CR: %q", buf.String())
	}

	var got []string
	if err := Read(&buf, func(ev Event) error {
		got = append(got, ev.Data)
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if len(got) != 1 || got[0] != "a\nb\nc\nd" {
		t.Fatalf("got = %#v, want [a\\nb\\nc\\nd]", got)
	}
}

func TestReadLargePayloadExceeding1MiB_BUG_51(t *testing.T) {
	// 2 MiB single-line SSE data payload (exceeds old 1 MiB bufio.Scanner limit).
	large := strings.Repeat("a", 2*1024*1024)
	var buf bytes.Buffer
	if err := WriteData(&buf, large); err != nil {
		t.Fatalf("WriteData() error = %v", err)
	}

	var got []string
	if err := Read(&buf, func(ev Event) error {
		got = append(got, ev.Data)
		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if len(got) != 1 || len(got[0]) != len(large) {
		t.Fatalf("got %d events (len0=%d), want 1 event of len %d", len(got), len(got[0]), len(large))
	}
}

func TestReadEnforcesMaxEventBytes(t *testing.T) {
	t.Run("single_line_too_large", func(t *testing.T) {
		payload := "data: " + strings.Repeat("x", 2048) + "\n\n"
		err := ReadWithMaxEventBytes(strings.NewReader(payload), 1024, func(Event) error {
			t.Fatal("emit should not be called for oversized event")
			return nil
		})
		if !errors.Is(err, ErrEventTooLarge) {
			t.Fatalf("err = %v, want ErrEventTooLarge", err)
		}
	})

	t.Run("multiline_event_too_large", func(t *testing.T) {
		var sb strings.Builder
		for i := 0; i < 10; i++ {
			sb.WriteString("data: ")
			sb.WriteString(strings.Repeat("x", 200))
			sb.WriteByte('\n')
		}
		sb.WriteByte('\n')
		err := ReadWithMaxEventBytes(strings.NewReader(sb.String()), 1024, func(Event) error {
			t.Fatal("emit should not be called for oversized multiline event")
			return nil
		})
		if !errors.Is(err, ErrEventTooLarge) {
			t.Fatalf("err = %v, want ErrEventTooLarge", err)
		}
	})

	t.Run("exact_limit_succeeds", func(t *testing.T) {
		payload := "data: " + strings.Repeat("x", 1024) + "\n\n"
		var got string
		err := ReadWithMaxEventBytes(strings.NewReader(payload), 1024, func(ev Event) error {
			got = ev.Data
			return nil
		})
		if err != nil {
			t.Fatalf("ReadWithMaxEventBytes() error = %v", err)
		}
		if len(got) != 1024 {
			t.Fatalf("len(got) = %d, want 1024", len(got))
		}
	})
}

func TestReadDoesNotFlushUnterminatedFrameOnEOF_BUG_51(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "partial_line_no_newline",
			input: `data: {"partial":`,
			want:  nil,
		},
		{
			name:  "single_newline_no_blank_line",
			input: "data: {\"partial\":\n",
			want:  nil,
		},
		{
			name:  "complete_then_truncated",
			input: "data: {\"ok\":true}\n\ndata: {\"partial\":",
			want:  []string{`{"ok":true}`},
		},
		{
			name:  "crlf_frames_with_comments",
			input: ": keepalive\r\nevent: message\r\ndata: hello\r\ndata: world\r\n\r\n",
			want:  []string{"hello\nworld"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			if err := Read(strings.NewReader(tc.input), func(ev Event) error {
				got = append(got, ev.Data)
				return nil
			}); err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got = %#v, want %#v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("got[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestReadPropagatesEmitErrorAndIOError(t *testing.T) {
	wantErr := errors.New("stop")
	err := Read(strings.NewReader("data: one\n\ndata: two\n\n"), func(ev Event) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}

	readErr := errors.New("broken pipe")
	err = Read(errReader{err: readErr}, func(Event) error { return nil })
	if !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want %v", err, readErr)
	}
}

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) {
	return 0, e.err
}

package sse

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const DefaultMaxEventBytes = 16 * 1024 * 1024

var ErrEventTooLarge = errors.New("sse event exceeds maximum size")

type Event struct {
	Data string
}

func WriteData(w io.Writer, data string) error {
	normalized := strings.ReplaceAll(data, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		if _, err := fmt.Fprintf(w, "data: %s\n", line); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func WriteJSON(w io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return WriteData(w, string(data))
}

func WriteDone(w io.Writer) error {
	return WriteData(w, "[DONE]")
}

func Read(r io.Reader, emit func(Event) error) error {
	return ReadWithMaxEventBytes(r, DefaultMaxEventBytes, emit)
}

func ReadWithMaxEventBytes(r io.Reader, maxBytes int, emit func(Event) error) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxEventBytes
	}
	br := bufio.NewReaderSize(r, 64*1024)
	maxLineBytes := maxBytes + 64
	var data bytes.Buffer

	flush := func() error {
		if data.Len() == 0 {
			return nil
		}
		text := strings.TrimSuffix(data.String(), "\n")
		data.Reset()
		return emit(Event{Data: text})
	}

	for {
		line, complete, err := readLineBounded(br, maxLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Per the SSE spec, discard any incomplete/unterminated frame at EOF.
				return nil
			}
			return fmt.Errorf("read sse stream: %w", err)
		}
		if !complete {
			return nil
		}
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		value := strings.TrimPrefix(line, "data:")
		value = strings.TrimPrefix(value, " ")
		if data.Len()+len(value) > maxBytes {
			return fmt.Errorf("read sse stream: %w", ErrEventTooLarge)
		}
		data.WriteString(value)
		data.WriteByte('\n')
	}
}

func readLineBounded(br *bufio.Reader, maxLineBytes int) (string, bool, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(line)+len(frag) > maxLineBytes {
				return "", false, ErrEventTooLarge
			}
			line = append(line, frag...)
		}
		if err == nil {
			line = bytes.TrimSuffix(line, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
			return string(line), true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return "", false, io.EOF
		}
		return "", false, err
	}
}

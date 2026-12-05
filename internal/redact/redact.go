package redact

import (
	"sort"
	"strings"
	"sync"
)

const Placeholder = "[REDACTED]"

const minSecretLen = 4

// Scrubber redacts registered literal secret values and sensitive tool arguments.
type Scrubber struct {
	mu       sync.RWMutex
	secrets  map[string]struct{}
	replacer *strings.Replacer
}

// New creates an isolated Scrubber instance.
func New(initial ...string) *Scrubber {
	s := &Scrubber{
		secrets: make(map[string]struct{}),
	}
	s.Add(initial...)
	return s
}

var defaultScrubber = New()

// Default returns the process-wide default Scrubber.
func Default() *Scrubber {
	return defaultScrubber
}

// Register adds one or more literal secret values to the default Scrubber.
func Register(secrets ...string) {
	defaultScrubber.Add(secrets...)
}

// String scrubs all registered secrets from s using the default Scrubber.
func String(s string) string {
	return defaultScrubber.ScrubString(s)
}

// ToolArgs scrubs sensitive fields and registered secret values from tool arguments
// using the default Scrubber.
func ToolArgs(toolName string, args map[string]any) map[string]any {
	return defaultScrubber.ScrubToolArgs(toolName, args)
}

// Add registers one or more literal secret values for redaction.
// Empty or very short (<4 bytes) strings are ignored to avoid false positives.
func (s *Scrubber) Add(secrets ...string) {
	if s == nil || len(secrets) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, raw := range secrets {
		if len(raw) < minSecretLen {
			continue
		}
		if _, exists := s.secrets[raw]; !exists {
			s.secrets[raw] = struct{}{}
			changed = true
		}
	}
	if changed {
		s.rebuildLocked()
	}
}

// Reset removes all registered secret values (intended for tests).
func (s *Scrubber) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = make(map[string]struct{})
	s.replacer = nil
}

func (s *Scrubber) rebuildLocked() {
	if len(s.secrets) == 0 {
		s.replacer = nil
		return
	}
	vals := make([]string, 0, len(s.secrets))
	for v := range s.secrets {
		vals = append(vals, v)
	}
	// Longest first so longer tokens are matched before shorter substrings.
	sort.Slice(vals, func(i, j int) bool {
		if len(vals[i]) != len(vals[j]) {
			return len(vals[i]) > len(vals[j])
		}
		return vals[i] < vals[j]
	})
	pairs := make([]string, 0, len(vals)*2)
	for _, v := range vals {
		pairs = append(pairs, v, Placeholder)
	}
	s.replacer = strings.NewReplacer(pairs...)
}

// ScrubString replaces all registered secret literals in input with Placeholder.
func (s *Scrubber) ScrubString(input string) string {
	if s == nil || input == "" {
		return input
	}
	s.mu.RLock()
	r := s.replacer
	s.mu.RUnlock()
	if r == nil {
		return input
	}
	return r.Replace(input)
}

// ScrubValue recursively clones and redacts strings inside maps and slices.
func (s *Scrubber) ScrubValue(v any) any {
	switch val := v.(type) {
	case string:
		return s.ScrubString(val)
	case map[string]any:
		return s.ScrubMap(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = s.ScrubValue(item)
		}
		return out
	case []string:
		out := make([]string, len(val))
		for i, item := range val {
			out[i] = s.ScrubString(item)
		}
		return out
	default:
		return v
	}
}

// ScrubMap returns a deep-cloned map with all string values scrubbed.
func (s *Scrubber) ScrubMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = s.ScrubValue(v)
	}
	return out
}

// ScrubToolArgs clones args, scrubs registered secrets, and unconditionally masks
// sensitive payload fields for secret-writing tools such as secret_set.
func (s *Scrubber) ScrubToolArgs(toolName string, args map[string]any) map[string]any {
	if args == nil {
		return nil
	}
	out := s.ScrubMap(args)
	if isSecretWriteTool(toolName) {
		for _, key := range []string{"value", "secret", "token", "password", "api_key", "apiKey"} {
			if raw, ok := args[key]; ok {
				if str, ok := raw.(string); ok && len(str) >= minSecretLen {
					s.Add(str)
				}
				out[key] = Placeholder
			}
		}
	}
	return out
}

func isSecretWriteTool(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return n == "secret_set" || n == "set_secret"
}

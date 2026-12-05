package memorypalace

import "errors"

var (
	ErrInvalidRequest    = errors.New("memorypalace: invalid request")
	ErrNotFound          = errors.New("memorypalace: not found")
	ErrMissingEmbedder   = errors.New("memorypalace: missing embedder")
	ErrVectorUnsupported = errors.New("memorypalace: vector search unsupported")
	ErrDriverUnsupported = errors.New("memorypalace: sqlite driver unsupported")
)

// VectorIndexError wraps failures occurring during vector table indexing so
// callers can distinguish vector-stage errors from canonical store failures.
type VectorIndexError struct {
	Err error
}

func (e *VectorIndexError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *VectorIndexError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

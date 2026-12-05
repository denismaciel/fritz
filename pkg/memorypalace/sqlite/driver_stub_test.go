//go:build !cgo

package sqlite

import (
	"errors"
	"testing"

	"fritz/pkg/memorypalace"
)

func TestOpenWithoutCGOReturnsDriverUnsupported(t *testing.T) {
	_, err := Open(":memory:")
	if !errors.Is(err, memorypalace.ErrDriverUnsupported) {
		t.Fatalf("Open() error = %v, want ErrDriverUnsupported", err)
	}
	if errors.Is(err, memorypalace.ErrVectorUnsupported) {
		t.Fatalf("Open() error = %v, should not wrap ErrVectorUnsupported", err)
	}
}

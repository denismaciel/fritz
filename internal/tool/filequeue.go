package tool

import (
	"path/filepath"
	"sync"
)

type fileMutationLock struct {
	mu   sync.Mutex
	refs int
}

var (
	fileMutationQueues   = map[string]*fileMutationLock{}
	fileMutationQueuesMu sync.Mutex
)

func withFileMutationQueue(filePath string, fn func() error) error {
	key := mutationQueueKey(filePath)

	fileMutationQueuesMu.Lock()
	entry, ok := fileMutationQueues[key]
	if !ok {
		entry = &fileMutationLock{}
		fileMutationQueues[key] = entry
	}
	entry.refs++
	fileMutationQueuesMu.Unlock()

	entry.mu.Lock()
	defer func() {
		entry.mu.Unlock()
		fileMutationQueuesMu.Lock()
		entry.refs--
		if entry.refs == 0 && fileMutationQueues[key] == entry {
			delete(fileMutationQueues, key)
		}
		fileMutationQueuesMu.Unlock()
	}()

	return fn()
}

func mutationQueueKey(filePath string) string {
	resolved := filepath.Clean(filePath)
	if real, err := filepath.EvalSymlinks(resolved); err == nil {
		return real
	}
	parent := filepath.Dir(resolved)
	if realParent, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(realParent, filepath.Base(resolved))
	}
	return resolved
}

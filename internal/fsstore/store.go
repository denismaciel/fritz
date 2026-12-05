package fsstore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	DefaultDirPerm  os.FileMode = 0o700
	DefaultFilePerm os.FileMode = 0o600
)

type lockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	locksMu sync.Mutex
	locks   = map[string]*lockEntry{}

	syncFileFn = func(file *os.File) error { return file.Sync() }
	syncDirFn  = syncDir
)

// LockPath returns the default sidecar lock file path for a state file path.
func LockPath(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	return path + ".lock"
}

// WithLock acquires both an in-process per-path mutex and a POSIX flock on
// path+".lock" before running fn.
func WithLock(path string, fn func() error) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("fsstore: path must not be empty")
	}
	return WithLockFile(LockPath(path), fn)
}

// WithLockFile acquires both an in-process per-path mutex and a POSIX flock on
// lockPath before running fn.
func WithLockFile(lockPath string, fn func() error) error {
	if strings.TrimSpace(lockPath) == "" {
		return errors.New("fsstore: lock path must not be empty")
	}
	if fn == nil {
		return errors.New("fsstore: lock callback must not be nil")
	}

	unlockInProcess := acquireInProcessLock(canonicalLockKey(lockPath))
	defer unlockInProcess()

	if err := ensureDir(filepath.Dir(lockPath)); err != nil {
		return err
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, DefaultFilePerm)
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()

	if info, err := file.Stat(); err == nil && info.Mode().Perm() != DefaultFilePerm {
		if err := file.Chmod(DefaultFilePerm); err != nil {
			return err
		}
	}

	if err := flockLock(file); err != nil {
		return err
	}
	defer func() {
		_ = flockUnlock(file)
	}()

	return fn()
}

// WriteFileAtomic durably writes data to path using a same-directory temp file,
// restrictive permissions (defaulting to 0600, parent dirs 0700), file fsync,
// atomic rename, and parent directory fsync.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("fsstore: path must not be empty")
	}
	if perm == 0 {
		perm = DefaultFilePerm
	}

	dir := filepath.Dir(path)
	if err := ensureDir(dir); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	closed := false
	cleanup := true
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := syncFileFn(tmp); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	if err := syncDirFn(dir); err != nil {
		return err
	}
	return nil
}

// ReadJSON reads and unmarshals a JSON file into fallback. If the file does not
// exist, it returns (fallback, false, nil) without creating directories or lock files.
func ReadJSON[T any](path string, fallback T) (T, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fallback, false, nil
		}
		return fallback, false, err
	}
	value := fallback
	if err := json.Unmarshal(raw, &value); err != nil {
		return fallback, true, err
	}
	return value, true, nil
}

// WriteJSONAtomic marshals value as indented JSON with a trailing newline and
// writes it atomically with 0600 permissions and full fsync durability.
func WriteJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return WriteFileAtomic(path, data, DefaultFilePerm)
}

// UpdateJSON performs a locked, crash-safe read-modify-write JSON transaction on path.
// If fn returns write == false and err == nil, no write is performed.
func UpdateJSON[T any](path string, fallback T, fn func(current T, exists bool) (next T, write bool, err error)) error {
	if fn == nil {
		return errors.New("fsstore: update callback must not be nil")
	}
	return WithLock(path, func() error {
		current, exists, err := ReadJSON(path, fallback)
		if err != nil {
			return err
		}
		next, write, err := fn(current, exists)
		if err != nil || !write {
			return err
		}
		return WriteJSONAtomic(path, next)
	})
}

func acquireInProcessLock(key string) func() {
	locksMu.Lock()
	entry, ok := locks[key]
	if !ok {
		entry = &lockEntry{}
		locks[key] = entry
	}
	entry.refs++
	locksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		locksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(locks, key)
		}
		locksMu.Unlock()
	}
}

func canonicalLockKey(lockPath string) string {
	cleaned := filepath.Clean(lockPath)
	if abs, err := filepath.Abs(cleaned); err == nil {
		return abs
	}
	return cleaned
}

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, DefaultDirPerm); err != nil {
		return err
	}
	if dir == "." || dir == string(filepath.Separator) {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSticky != 0 {
		return nil
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, DefaultDirPerm); err != nil && !errors.Is(err, os.ErrPermission) {
			return err
		}
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		if isDirSyncUnsupported(syncErr) {
			return closeErr
		}
		return syncErr
	}
	return closeErr
}

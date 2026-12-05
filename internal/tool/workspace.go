package tool

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

type CommandSandbox string

const (
	CommandSandboxLocal CommandSandbox = ""
	CommandSandboxFence CommandSandbox = "fence"
)

const maxSymlinkHops = 40

type WorkspaceConfig struct {
	Root           string
	ReadOnlyPaths  []string
	Env            map[string]string
	HomeDir        string
	TempDir        string
	SpillDir       string
	CommandSandbox CommandSandbox
}

func (c WorkspaceConfig) Enabled() bool {
	return strings.TrimSpace(c.Root) != ""
}

func (c WorkspaceConfig) rootClean() string {
	clean := filepath.Clean(c.Root)
	if abs, err := filepath.Abs(clean); err == nil {
		return filepath.Clean(abs)
	}
	return clean
}

// canonicalRoot returns the symlink-resolved absolute workspace root.
// If the root itself does not yet exist, it resolves the deepest existing
// ancestor via filepath.EvalSymlinks and re-appends the remaining path tail.
func (c WorkspaceConfig) canonicalRoot() string {
	clean := c.rootClean()
	if clean == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return resolveNearestExistingSymlinks(clean)
}

func resolveNearestExistingSymlinks(absPath string) string {
	cur := filepath.Clean(absPath)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(absPath)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func (c WorkspaceConfig) homeDir() string {
	if strings.TrimSpace(c.HomeDir) != "" {
		return c.HomeDir
	}
	return ".home"
}

func (c WorkspaceConfig) tempDir() string {
	if strings.TrimSpace(c.TempDir) != "" {
		return c.TempDir
	}
	return ".tmp"
}

func (c WorkspaceConfig) spillDir() string {
	if strings.TrimSpace(c.SpillDir) != "" {
		return c.SpillDir
	}
	return filepath.Join(".fritz", "spills")
}

func (c WorkspaceConfig) ResolvedSpillDir() string {
	if !c.Enabled() {
		return ""
	}
	return filepath.Join(c.canonicalRoot(), filepath.FromSlash(c.spillDir()))
}

func NewWorkspaceFileOperations(cfg WorkspaceConfig) FileOperations {
	return workspaceFileOperations{cfg: cfg, ops: CreateLocalFileOperations()}
}

type workspaceFileOperations struct {
	cfg WorkspaceConfig
	ops FileOperations
}

func (o workspaceFileOperations) openRoot() (*os.Root, string, error) {
	canonRoot := o.cfg.canonicalRoot()
	r, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, "", err
	}
	return r, canonRoot, nil
}

func (o workspaceFileOperations) Stat(name string) (os.FileInfo, error) {
	if !o.cfg.Enabled() {
		return o.ops.Stat(filepath.Clean(name))
	}
	_, resolvedRel, err := o.resolveCanonicalRel(name)
	if err != nil {
		return nil, err
	}
	r, _, err := o.openRoot()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.Stat(resolvedRel)
}

func (o workspaceFileOperations) ReadFile(name string) ([]byte, error) {
	if !o.cfg.Enabled() {
		return o.ops.ReadFile(filepath.Clean(name))
	}
	_, resolvedRel, err := o.resolveCanonicalRel(name)
	if err != nil {
		return nil, err
	}
	r, _, err := o.openRoot()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.ReadFile(resolvedRel)
}

func (o workspaceFileOperations) WriteFile(name string, data []byte, perm os.FileMode) error {
	if !o.cfg.Enabled() {
		return o.ops.WriteFile(filepath.Clean(name), data, perm)
	}
	lexicalRel, resolvedRel, err := o.resolveCanonicalRel(name)
	if err != nil {
		return err
	}
	if o.isReadOnlyRel(lexicalRel) || o.isReadOnlyRel(resolvedRel) {
		return fmt.Errorf("path %q is read-only", o.displayRel(resolvedRel))
	}
	r, _, err := o.openRoot()
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := r.OpenFile(resolvedRel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, perm&fs.ModePerm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func (o workspaceFileOperations) MkdirAll(path string, perm os.FileMode) error {
	if !o.cfg.Enabled() {
		return o.ops.MkdirAll(filepath.Clean(path), perm)
	}
	lexicalRel, resolvedRel, err := o.resolveCanonicalRel(path)
	if err != nil {
		return err
	}
	if o.isReadOnlyRel(lexicalRel) || o.isReadOnlyRel(resolvedRel) {
		return fmt.Errorf("path %q is read-only", o.displayRel(resolvedRel))
	}
	r, _, err := o.openRoot()
	if err != nil {
		return err
	}
	defer r.Close()
	if resolvedRel == "." {
		return nil
	}
	return r.MkdirAll(resolvedRel, perm&fs.ModePerm)
}

func (o workspaceFileOperations) ReadDir(name string) ([]os.DirEntry, error) {
	if !o.cfg.Enabled() {
		return o.ops.ReadDir(filepath.Clean(name))
	}
	_, resolvedRel, err := o.resolveCanonicalRel(name)
	if err != nil {
		return nil, err
	}
	r, _, err := o.openRoot()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.Open(resolvedRel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return entries, nil
}

func (o workspaceFileOperations) WalkDir(root string, fn fs.WalkDirFunc) error {
	if !o.cfg.Enabled() {
		return o.ops.WalkDir(filepath.Clean(root), fn)
	}
	lexicalRel, resolvedRel, err := o.resolveCanonicalRel(root)
	if err != nil {
		return err
	}
	r, _, err := o.openRoot()
	if err != nil {
		return err
	}
	defer r.Close()

	// Preserve caller's root path prefix so callers using filepath.Rel(root, current)
	// work even when WorkspaceConfig.Root traverses a symlink.
	callerRoot := filepath.Clean(root)
	if !filepath.IsAbs(callerRoot) {
		callerRoot = filepath.Join(o.cfg.rootClean(), lexicalRel)
	}
	fsStart := filepath.ToSlash(resolvedRel)

	return fs.WalkDir(r.FS(), fsStart, func(fsPath string, d fs.DirEntry, walkErr error) error {
		subRel, relErr := filepath.Rel(resolvedRel, filepath.FromSlash(fsPath))
		current := callerRoot
		if relErr == nil && subRel != "." {
			current = filepath.Join(callerRoot, subRel)
		}
		if walkErr != nil {
			return fn(current, d, walkErr)
		}
		if d != nil && d.Type()&fs.ModeSymlink != 0 {
			if _, _, err := o.resolveCanonicalRel(filepath.FromSlash(fsPath)); err != nil {
				return nil
			}
		}
		return fn(current, d, nil)
	})
}

func (o workspaceFileOperations) CreateTemp(dir string, pattern string) (*os.File, error) {
	if !o.cfg.Enabled() {
		return o.ops.CreateTemp(dir, pattern)
	}
	if strings.TrimSpace(dir) == "" {
		dir = o.cfg.tempDir()
	}
	if strings.ContainsAny(pattern, `/\`) {
		return nil, &os.PathError{Op: "createtemp", Path: pattern, Err: errors.New("pattern contains path separator")}
	}
	lexicalRel, resolvedRel, err := o.resolveCanonicalRel(dir)
	if err != nil {
		return nil, err
	}
	if o.isReadOnlyRel(lexicalRel) || o.isReadOnlyRel(resolvedRel) {
		return nil, fmt.Errorf("path %q is read-only", o.displayRel(resolvedRel))
	}
	r, _, err := o.openRoot()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if resolvedRel != "." {
		if err := r.MkdirAll(resolvedRel, 0o700); err != nil {
			return nil, err
		}
	}
	prefix, suffix := splitTempPattern(pattern)
	for range 10000 {
		token, err := randomTempToken()
		if err != nil {
			return nil, err
		}
		candidate := prefix + token + suffix
		relFile := candidate
		if resolvedRel != "." {
			relFile = filepath.Join(resolvedRel, candidate)
		}
		if o.isReadOnlyRel(relFile) {
			return nil, fmt.Errorf("path %q is read-only", o.displayRel(relFile))
		}
		f, err := r.OpenFile(relFile, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return nil, err
	}
	return nil, &os.PathError{Op: "createtemp", Path: filepath.Join(resolvedRel, pattern), Err: os.ErrExist}
}

func splitTempPattern(pattern string) (prefix, suffix string) {
	if pos := strings.LastIndexByte(pattern, '*'); pos != -1 {
		return pattern[:pos], pattern[pos+1:]
	}
	return pattern, ""
}

func randomTempToken() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// resolveRelPath validates name lexically against both the configured root and
// its canonical symlink-resolved root, returning a clean path relative to root.
func (o workspaceFileOperations) resolveRelPath(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.HasPrefix(name, "~") {
		return "", fmt.Errorf("home paths are not allowed: %q", name)
	}
	rawRoot := o.cfg.rootClean()
	canonRoot := o.cfg.canonicalRoot()
	cleaned := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(cleaned) {
		if rel, ok := relWithin(rawRoot, cleaned); ok {
			return rel, nil
		}
		if canonRoot != rawRoot {
			if rel, ok := relWithin(canonRoot, cleaned); ok {
				return rel, nil
			}
		}
		return "", fmt.Errorf("path %q escapes workspace", name)
	}
	if !isRelWithin(cleaned) {
		return "", fmt.Errorf("path %q escapes workspace", name)
	}
	return cleaned, nil
}

// resolveCanonicalRel resolves name lexically and then walks every path
// component under canonicalRoot with os.Lstat + os.Readlink so existing,
// parent-directory, and dangling symlinks cannot escape canonicalRoot.
// It returns both the lexical relative path and the fully dereferenced
// canonical relative path inside canonicalRoot.
func (o workspaceFileOperations) resolveCanonicalRel(name string) (lexicalRel string, resolvedRel string, err error) {
	lexicalRel, err = o.resolveRelPath(name)
	if err != nil {
		return "", "", err
	}
	rawRoot := o.cfg.rootClean()
	canonRoot := o.cfg.canonicalRoot()

	resolvedRel, err = walkAndResolveSymlinks(rawRoot, canonRoot, lexicalRel, name)
	if err != nil {
		return "", "", err
	}
	return lexicalRel, resolvedRel, nil
}

func walkAndResolveSymlinks(rawRoot, canonRoot, startRel, originalName string) (string, error) {
	queue := splitRelComponents(startRel)
	cur := canonRoot
	hops := 0

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]

		switch comp {
		case "", ".":
			continue
		case "..":
			if cur == canonRoot {
				return "", fmt.Errorf("path %q escapes workspace", originalName)
			}
			cur = filepath.Dir(cur)
			continue
		}

		next := filepath.Join(cur, comp)
		info, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Non-existent component: advance cur so remaining components
				// (including any ".." attempts) are still checked.
				cur = next
				continue
			}
			// If an intermediate component is a non-directory (e.g. ENOTDIR),
			// advance so the underlying OS operation produces the natural error
			// after containment and read-only checks.
			if errors.Is(err, syscall.ENOTDIR) {
				cur = next
				continue
			}
			return "", err
		}

		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", fmt.Errorf("path %q: too many levels of symbolic links", originalName)
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				cleanedTarget := filepath.Clean(target)
				relTarget, ok := relWithin(canonRoot, cleanedTarget)
				if !ok && rawRoot != canonRoot {
					relTarget, ok = relWithin(rawRoot, cleanedTarget)
				}
				if !ok {
					return "", fmt.Errorf("path %q escapes workspace", originalName)
				}
				cur = canonRoot
				targetComps := splitRelComponents(relTarget)
				queue = append(targetComps, queue...)
			} else {
				targetComps := splitRelComponents(filepath.FromSlash(target))
				queue = append(targetComps, queue...)
			}
			continue
		}

		cur = next
	}

	rel, ok := relWithin(canonRoot, cur)
	if !ok {
		return "", fmt.Errorf("path %q escapes workspace", originalName)
	}
	return rel, nil
}

func splitRelComponents(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	slash := filepath.ToSlash(rel)
	parts := strings.Split(slash, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		out = append(out, p)
	}
	return out
}

func relWithin(root, absPath string) (string, bool) {
	rel, err := filepath.Rel(root, absPath)
	if err != nil {
		return "", false
	}
	rel = filepath.Clean(rel)
	if !isRelWithin(rel) {
		return "", false
	}
	return rel, true
}

func isRelWithin(rel string) bool {
	if rel == "" {
		return false
	}
	if filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (o workspaceFileOperations) isReadOnlyRel(rel string) bool {
	rel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	rawRoot := o.cfg.rootClean()
	canonRoot := o.cfg.canonicalRoot()

	return slices.ContainsFunc(o.cfg.ReadOnlyPaths, func(entry string) bool {
		if strings.TrimSpace(entry) == "" {
			return false
		}
		roRel, ok := normalizeReadOnlyRel(rawRoot, canonRoot, entry)
		if !ok {
			return false
		}
		if matchesReadOnlyRel(rel, roRel) {
			return true
		}
		// Also match the canonical symlink target of the ReadOnlyPath entry if
		// the entry itself traverses a symlink inside the workspace.
		if canonRO, err := walkAndResolveSymlinks(rawRoot, canonRoot, roRel, entry); err == nil {
			canonRO = filepath.ToSlash(filepath.Clean(canonRO))
			if matchesReadOnlyRel(rel, canonRO) {
				return true
			}
		}
		return false
	})
}

func normalizeReadOnlyRel(rawRoot, canonRoot, entry string) (string, bool) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimSpace(entry)))
	if cleaned == "" {
		return "", false
	}
	if filepath.IsAbs(cleaned) {
		if rel, ok := relWithin(canonRoot, cleaned); ok {
			return filepath.ToSlash(rel), true
		}
		if rawRoot != canonRoot {
			if rel, ok := relWithin(rawRoot, cleaned); ok {
				return filepath.ToSlash(rel), true
			}
		}
		return "", false
	}
	if !isRelWithin(cleaned) {
		return "", false
	}
	return filepath.ToSlash(cleaned), true
}

func matchesReadOnlyRel(rel, readOnly string) bool {
	if readOnly == "." {
		return true
	}
	return rel == readOnly || strings.HasPrefix(rel, readOnly+"/")
}

func (o workspaceFileOperations) displayRel(rel string) string {
	return filepath.ToSlash(filepath.Clean(rel))
}

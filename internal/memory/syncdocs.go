package memory

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fritz/pkg/memorypalace"
)

const (
	DefaultMaxSyncFileBytes int64 = 1 << 20 // 1 MiB
	DefaultMaxSyncFiles           = 2000
)

var syncDocExtensions = []string{
	".md",
	".txt",
	".go",
	".py",
	".js",
	".ts",
	".json",
	".yaml",
	".yml",
	".sql",
	".toml",
}

var defaultSyncIgnoreDirs = []string{
	".git",
	".hg",
	".svn",
	"node_modules",
	"vendor",
	".venv",
	"venv",
	"__pycache__",
	".cache",
	"dist",
	"build",
	"target",
	".next",
	".direnv",
}

type SyncFilesystemOptions struct {
	MaxFileSize int64
	MaxFiles    int
	IgnoreDirs  []string
}

type SyncDocFile struct {
	AbsolutePath string
	DisplayPath  string
	Title        string
	SourceKind   string
	Scope        string
	Metadata     map[string]string
}

func SyncFilesystemDocuments(ctx context.Context, root string, engine *memorypalace.Engine) ([]memorypalace.SyncResult, error) {
	return SyncFilesystemDocumentsWithOptions(ctx, root, engine, SyncFilesystemOptions{})
}

func SyncFilesystemDocumentsWithOptions(ctx context.Context, root string, engine *memorypalace.Engine, opts SyncFilesystemOptions) ([]memorypalace.SyncResult, error) {
	if engine == nil {
		return nil, fmt.Errorf("%w: engine required", memorypalace.ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := canonicalWorkspaceRoot(root)
	if err != nil {
		return nil, err
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: root %q is not a directory", memorypalace.ErrInvalidRequest, root)
	}
	opts = normalizeSyncOptions(opts)

	files, err := scanSyncDocFiles(ctx, root, opts)
	if err != nil {
		return nil, err
	}
	results, seen, err := syncDocFiles(ctx, engine, "filesystem", root, files, opts.MaxFileSize)
	if err != nil {
		return nil, err
	}
	existing, err := engine.ListSourceSyncByKind(ctx, "filesystem")
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	for _, sync := range existing {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !pathWithinRoot(root, sync.ExternalRef) {
			continue
		}
		if _, ok := seen[sync.ExternalRef]; ok {
			continue
		}
		if err := engine.MarkMissing(ctx, "filesystem", sync.ExternalRef, now); err != nil {
			return nil, err
		}
		results = append(results, memorypalace.SyncResult{
			SourceID:    sync.SourceID,
			Action:      "missing",
			ContentHash: sync.ContentHash,
		})
	}
	return results, nil
}

func normalizeSyncOptions(opts SyncFilesystemOptions) SyncFilesystemOptions {
	if opts.MaxFileSize <= 0 {
		opts.MaxFileSize = DefaultMaxSyncFileBytes
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = DefaultMaxSyncFiles
	}
	if opts.IgnoreDirs == nil {
		opts.IgnoreDirs = defaultSyncIgnoreDirs
	}
	return opts
}

func scanSyncDocFiles(ctx context.Context, root string, opts SyncFilesystemOptions) ([]SyncDocFile, error) {
	ignoreSet := make(map[string]struct{}, len(opts.IgnoreDirs))
	for _, name := range opts.IgnoreDirs {
		name = strings.TrimSpace(name)
		if name != "" {
			ignoreSet[name] = struct{}{}
		}
	}

	var files []SyncDocFile
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == root {
				return walkErr
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if path != root {
				if _, ignored := ignoreSet[d.Name()]; ignored {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if !isSyncDocExtension(filepath.Ext(d.Name())) {
			return nil
		}
		if !pathWithinRoot(root, path) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if !info.Mode().IsRegular() || info.Size() > opts.MaxFileSize {
			return nil
		}
		if len(files) >= opts.MaxFiles {
			return filepath.SkipAll
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		files = append(files, SyncDocFile{
			AbsolutePath: path,
			DisplayPath:  rel,
			Title:        filepath.Base(rel),
			SourceKind:   "document",
			Scope:        root,
			Metadata: map[string]string{
				"path": rel,
				"wing": "filesystem",
				"room": "general",
			},
		})
		return nil
	})
	return files, err
}

func syncDocFiles(ctx context.Context, engine *memorypalace.Engine, syncKind string, scope string, files []SyncDocFile, maxFileSize int64) ([]memorypalace.SyncResult, map[string]struct{}, error) {
	if maxFileSize <= 0 {
		maxFileSize = DefaultMaxSyncFileBytes
	}
	results := make([]memorypalace.SyncResult, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		content, info, ok := readBoundedRegularFile(scope, file.AbsolutePath, maxFileSize)
		if !ok {
			continue
		}
		seen[file.AbsolutePath] = struct{}{}
		result, err := engine.SyncDocument(ctx, memorypalace.SyncSource{
			SyncKind:      syncKind,
			ExternalRef:   file.AbsolutePath,
			Path:          file.DisplayPath,
			Title:         defaultTitle(file.Title, filepath.Base(file.DisplayPath)),
			Scope:         defaultTitle(file.Scope, scope),
			SourceKind:    defaultTitle(file.SourceKind, "document"),
			SourceVersion: fileVersionFromInfo(info),
			Content:       string(content),
			Metadata:      cloneMetadata(file.Metadata),
			SeenAt:        time.Now().UTC(),
		})
		if err != nil {
			return nil, nil, err
		}
		results = append(results, result)
	}
	return results, seen, nil
}

func readBoundedRegularFile(root string, path string, maxBytes int64) ([]byte, os.FileInfo, bool) {
	if maxBytes <= 0 {
		return nil, nil, false
	}
	canonicalRoot, err := canonicalWorkspaceRoot(root)
	if err != nil {
		return nil, nil, false
	}
	if !pathWithinRoot(root, path) && !pathWithinRoot(canonicalRoot, path) {
		return nil, nil, false
	}
	linfo, err := os.Lstat(path)
	if err != nil || !linfo.Mode().IsRegular() || linfo.Size() > maxBytes {
		return nil, nil, false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !pathWithinRoot(canonicalRoot, resolved) {
		return nil, nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) || finfo.Size() > maxBytes {
		return nil, nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, nil, false
	}
	return data, finfo, true
}

func isSyncDocExtension(ext string) bool {
	ext = strings.ToLower(strings.TrimSpace(ext))
	return ext != "" && slices.Contains(syncDocExtensions, ext)
}

func pathWithinRoot(root string, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if root == target {
		return true
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func defaultTitle(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func cloneMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fritz/pkg/memorypalace"
)

const durableMemorySyncKind = "durable-memory"

func IndexDocuments(ctx context.Context, cwd string, engine *memorypalace.Engine) error {
	if engine == nil {
		return fmt.Errorf("%w: engine required", memorypalace.ErrInvalidRequest)
	}
	root, err := canonicalWorkspaceRoot(cwd)
	if err != nil {
		return err
	}
	docs, err := Load(root)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(docs))
	for _, doc := range docs {
		source := toSyncSource(root, doc)
		seen[source.ExternalRef] = struct{}{}
		if _, err := engine.SyncDocument(ctx, source); err != nil {
			return err
		}
	}
	existing, err := engine.ListSourceSyncByKind(ctx, durableMemorySyncKind)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, sync := range existing {
		if !isDurableMemoryPathForRoot(root, sync.ExternalRef) {
			continue
		}
		if _, ok := seen[sync.ExternalRef]; ok {
			continue
		}
		if err := engine.MarkMissing(ctx, durableMemorySyncKind, sync.ExternalRef, now); err != nil {
			return err
		}
	}
	return nil
}

func SearchDocuments(ctx context.Context, engine *memorypalace.Engine, query string, limit int) ([]memorypalace.SearchHit, error) {
	if engine == nil {
		return nil, fmt.Errorf("%w: engine required", memorypalace.ErrInvalidRequest)
	}
	return engine.Search(ctx, memorypalace.SearchRequest{
		Query: query,
		Limit: limit,
	})
}

func toSyncSource(root string, doc Document) memorypalace.SyncSource {
	docPath := filepath.Clean(doc.Path)
	rel := docPath
	if relPath, err := filepath.Rel(root, docPath); err == nil {
		rel = filepath.ToSlash(relPath)
	}
	room := "general"
	if strings.Contains(rel, "/") {
		room = "journal"
	}
	version := fileVersion(docPath)
	return memorypalace.SyncSource{
		SourceID:      stableID("src", root, rel),
		SyncKind:      durableMemorySyncKind,
		ExternalRef:   docPath,
		Path:          rel,
		Title:         filepath.Base(rel),
		Scope:         root,
		SourceKind:    "memory-file",
		SourceVersion: version,
		Content:       doc.Content,
		Metadata: map[string]string{
			"path": rel,
			"wing": "durable-memory",
			"room": room,
		},
	}
}

func canonicalWorkspaceRoot(cwd string) (string, error) {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

func isDurableMemoryPathForRoot(root string, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	paths := ResolvePaths(root)
	if target == paths.MainPath {
		return true
	}
	return filepath.Dir(target) == paths.Dir
}

func fileVersion(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fileVersionFromInfo(info)
}

func fileVersionFromInfo(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", info.ModTime().UTC().UnixNano(), info.Size())
}

func stableID(prefix string, parts ...string) string {
	hash := sha256.New()
	for _, part := range parts {
		_, _ = hash.Write([]byte(part))
		_, _ = hash.Write([]byte{0})
	}
	sum := hash.Sum(nil)
	return prefix + "-" + hex.EncodeToString(sum[:8])
}

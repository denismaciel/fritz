package expansion

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	// DefaultMaxFileBytes caps the size of any single expanded @file.
	DefaultMaxFileBytes = 256 * 1024
	// DefaultMaxTotalBytes caps the total expanded file bytes across one prompt.
	DefaultMaxTotalBytes = 1024 * 1024
)

// filePattern matches @path tokens only at start-of-string or preceded by whitespace.
var filePattern = regexp.MustCompile(`(^|\s)@([\w.\-/]+)`)

// ExpandFiles expands workspace-local @path tokens confined to cwd.
func ExpandFiles(text string, cwd string) (string, error) {
	return ExpandFilesInRoot(text, cwd)
}

// ExpandFilesInRoot expands @path tokens strictly confined within root.
// Absolute paths, parent traversals escaping root, symlink escapes, and oversized files are rejected.
// Non-existent relative @tokens (such as mentions or scoped packages) and directories are left untouched.
func ExpandFilesInRoot(text string, root string) (string, error) {
	return expandFilesInRoot(text, root, DefaultMaxFileBytes, DefaultMaxTotalBytes)
}

func expandFilesInRoot(text string, root string, maxFileBytes int64, maxTotalBytes int64) (string, error) {
	if !strings.Contains(text, "@") {
		return text, nil
	}
	matches := filePattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, nil
	}

	root = strings.TrimSpace(root)
	if root == "" {
		return "", errors.New("expansion root is required")
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return "", fmt.Errorf("open expansion root %s: %w", root, err)
	}
	defer rootDir.Close()

	var (
		out        strings.Builder
		lastEnd    int
		totalBytes int64
	)
	out.Grow(len(text))

	for _, match := range matches {
		matchStart, matchEnd := match[0], match[1]
		prefixStart, prefixEnd := match[2], match[3]
		pathStart, pathEnd := match[4], match[5]

		out.WriteString(text[lastEnd:matchStart])
		prefix := text[prefixStart:prefixEnd]
		rawPath := text[pathStart:pathEnd]
		token := text[prefixEnd:matchEnd]

		if matchEnd < len(text) && text[matchEnd] == '@' {
			out.WriteString(prefix)
			out.WriteString(token)
			lastEnd = matchEnd
			continue
		}

		data, rel, ok, err := readConfinedFile(rootDir, rawPath, maxFileBytes)
		if err != nil {
			return "", err
		}
		if !ok {
			out.WriteString(prefix)
			out.WriteString(token)
			lastEnd = matchEnd
			continue
		}

		totalBytes += int64(len(data))
		if totalBytes > maxTotalBytes {
			return "", fmt.Errorf("expanded file contents exceed maximum total size (%d bytes)", maxTotalBytes)
		}

		out.WriteString(prefix)
		fmt.Fprintf(&out, "\n\nFile: %s\n```\n%s\n```\n", rel, string(data))
		lastEnd = matchEnd
	}
	out.WriteString(text[lastEnd:])
	return out.String(), nil
}

func readConfinedFile(rootDir *os.Root, rawPath string, maxFileBytes int64) ([]byte, string, bool, error) {
	if filepath.IsAbs(rawPath) || strings.HasPrefix(rawPath, "/") || strings.HasPrefix(rawPath, "\\") {
		return nil, "", false, fmt.Errorf("path %q escapes workspace root: absolute paths are not allowed", rawPath)
	}
	clean := filepath.Clean(rawPath)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, "", false, fmt.Errorf("path %q escapes workspace root", rawPath)
	}

	info, err := rootDir.Stat(rawPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, "", false, nil
		}
		return nil, "", false, fmt.Errorf("error accessing %s: %w", rawPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", false, nil
	}
	if info.Size() > maxFileBytes {
		return nil, "", false, fmt.Errorf("file %s exceeds maximum expansion size (%d bytes)", filepath.ToSlash(clean), maxFileBytes)
	}

	file, err := rootDir.Open(rawPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, "", false, nil
		}
		return nil, "", false, fmt.Errorf("error reading %s: %w", rawPath, err)
	}
	defer file.Close()

	openedInfo, err := file.Stat()
	if err != nil {
		return nil, "", false, fmt.Errorf("error stating %s: %w", rawPath, err)
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, "", false, nil
	}
	if openedInfo.Size() > maxFileBytes {
		return nil, "", false, fmt.Errorf("file %s exceeds maximum expansion size (%d bytes)", filepath.ToSlash(clean), maxFileBytes)
	}

	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, "", false, fmt.Errorf("error reading %s: %w", rawPath, err)
	}
	if int64(len(data)) > maxFileBytes {
		return nil, "", false, fmt.Errorf("file %s exceeds maximum expansion size (%d bytes)", filepath.ToSlash(clean), maxFileBytes)
	}

	return data, filepath.ToSlash(clean), true, nil
}

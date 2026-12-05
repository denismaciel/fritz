package tool

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
)

func requireStringArg(root string, call Call, key string) (string, Result, error) {
	raw, ok := call.Args[key].(string)
	if !ok || raw == "" {
		err := fmt.Errorf("missing required arg: %s", key)
		return "", errorResult(call, err), err
	}
	return raw, Result{}, nil
}

func requirePathWithinRoot(root string, call Call, rawPath string) (string, Result, error) {
	resolved := ResolveToCwd(rawPath, root)
	root = filepath.Clean(root)
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		err := fmt.Errorf("path %q escapes root", rawPath)
		return "", errorResult(call, err), err
	}
	return resolved, Result{}, nil
}

func errorResult(call Call, err error) Result {
	return ErrorTextResult(call, err)
}

func detectSupportedImageMimeType(data []byte) string {
	mimeType := http.DetectContentType(data)
	switch mimeType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mimeType
	default:
		return ""
	}
}

func intArg(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case float32:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

func floatArg(value any) float64 {
	switch v := value.(type) {
	case int:
		return float64(v)
	case int32:
		return float64(v)
	case int64:
		return float64(v)
	case float32:
		return float64(v)
	case float64:
		return v
	default:
		return 0
	}
}

func boolArg(value any) bool {
	flag, _ := value.(bool)
	return flag
}

func stringValue(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

var errStopWalk = errors.New("stop walk")

func collectSearchFiles(ctx context.Context, ops FileOperations, path string) ([]string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	info, err := ops.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{path}, nil
	}
	ignoreMatcher := newGitignoreMatcher(ops, path)
	var files []string
	err = ops.WalkDir(path, func(current string, d fs.DirEntry, walkErr error) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if current != path && ignoreMatcher.shouldIgnore(current, true) {
				return filepath.SkipDir
			}
			return nil
		}
		if ignoreMatcher.shouldIgnore(current, false) {
			return nil
		}
		files = append(files, current)
		return nil
	})
	return files, err
}

func buildPatternMatcher(pattern string, literal bool, ignoreCase bool) (func(string) bool, error) {
	if literal {
		if ignoreCase {
			pattern = strings.ToLower(pattern)
			return func(line string) bool { return strings.Contains(strings.ToLower(line), pattern) }, nil
		}
		return func(line string) bool { return strings.Contains(line, pattern) }, nil
	}
	if ignoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	return re.MatchString, nil
}

func shouldIgnore(ops FileOperations, path string, root string, isDir bool) bool {
	return newGitignoreMatcher(ops, root).shouldIgnore(path, isDir)
}

type gitignoreRule struct {
	BaseDir  string
	Pattern  string
	Negated  bool
	DirOnly  bool
	Anchored bool
}

type gitignoreMatcher struct {
	ops        FileOperations
	root       string
	dirRules   map[string][]gitignoreRule
	chainRules map[string][]gitignoreRule
}

func newGitignoreMatcher(ops FileOperations, root string) *gitignoreMatcher {
	return &gitignoreMatcher{
		ops:        ops,
		root:       filepath.Clean(root),
		dirRules:   map[string][]gitignoreRule{},
		chainRules: map[string][]gitignoreRule{},
	}
}

func (m *gitignoreMatcher) shouldIgnore(path string, isDir bool) bool {
	path = filepath.Clean(path)
	if path == m.root {
		return false
	}
	rel, err := filepath.Rel(m.root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	rel = filepath.ToSlash(rel)
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == ".git" || part == "node_modules" {
			return true
		}
	}
	parentDir := filepath.Dir(path)
	ignored := false
	for _, rule := range m.rulesForDir(parentDir) {
		if !rule.matches(path, m.root, isDir) {
			continue
		}
		ignored = !rule.Negated
	}
	return ignored
}

func (m *gitignoreMatcher) rulesForDir(dir string) []gitignoreRule {
	dir = filepath.Clean(dir)
	if rules, ok := m.chainRules[dir]; ok {
		return rules
	}
	var parentRules []gitignoreRule
	if dir != m.root && dir != "." && dir != "/" {
		parent := filepath.Dir(dir)
		if parent != dir {
			if rel, err := filepath.Rel(m.root, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				parentRules = m.rulesForDir(parent)
			}
		}
	}
	ownRules := m.loadDirRules(dir)
	var combined []gitignoreRule
	if len(ownRules) == 0 {
		combined = parentRules
	} else {
		combined = make([]gitignoreRule, 0, len(parentRules)+len(ownRules))
		combined = append(combined, parentRules...)
		combined = append(combined, ownRules...)
	}
	m.chainRules[dir] = combined
	return combined
}

func (m *gitignoreMatcher) loadDirRules(dir string) []gitignoreRule {
	if rules, ok := m.dirRules[dir]; ok {
		return rules
	}
	rules := parseGitignoreFile(m.ops, dir)
	m.dirRules[dir] = rules
	return rules
}

func loadGitignoreRules(ops FileOperations, root string, path string) []gitignoreRule {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if path == root {
		dir = root
	}
	return newGitignoreMatcher(ops, root).rulesForDir(dir)
}

func parseGitignoreFile(ops FileOperations, dir string) []gitignoreRule {
	data, err := ops.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		return nil
	}
	var rules []gitignoreRule
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := gitignoreRule{BaseDir: dir}
		if strings.HasPrefix(line, "!") {
			rule.Negated = true
			line = strings.TrimPrefix(line, "!")
		}
		if strings.HasSuffix(line, "/") {
			rule.DirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			rule.Anchored = true
			line = strings.TrimPrefix(line, "/")
		}
		if line == "" {
			continue
		}
		rule.Pattern = filepath.ToSlash(line)
		rules = append(rules, rule)
	}
	return rules
}

func globMatch(pattern string, value string) bool {
	pattern = filepath.ToSlash(pattern)
	value = filepath.ToSlash(value)
	return matchGlobSegments(splitGlob(pattern), splitGlob(value))
}

func (r gitignoreRule) matches(path string, root string, isDir bool) bool {
	if r.DirOnly && !isDir {
		return false
	}
	relToBase, err := filepath.Rel(r.BaseDir, path)
	if err != nil {
		return false
	}
	relToBase = filepath.ToSlash(relToBase)
	baseName := filepath.Base(relToBase)
	pattern := filepath.ToSlash(r.Pattern)

	if r.Anchored || strings.Contains(pattern, "/") {
		return globMatch(pattern, relToBase)
	}
	if globMatch(pattern, baseName) {
		return true
	}
	return globMatch("**/"+pattern, relToBase)
}

func splitGlob(value string) []string {
	value = strings.Trim(filepath.ToSlash(value), "/")
	if value == "" {
		return nil
	}
	return strings.Split(value, "/")
}

func matchGlobSegments(pattern []string, value []string) bool {
	if len(pattern) == 0 {
		return len(value) == 0
	}
	if pattern[0] == "**" {
		if matchGlobSegments(pattern[1:], value) {
			return true
		}
		if len(value) == 0 {
			return false
		}
		return matchGlobSegments(pattern, value[1:])
	}
	if len(value) == 0 {
		return false
	}
	ok, err := filepath.Match(pattern[0], value[0])
	if err != nil || !ok {
		return false
	}
	return matchGlobSegments(pattern[1:], value[1:])
}

func max(a int, b int) int {
	if a > b {
		return a
	}
	return b
}

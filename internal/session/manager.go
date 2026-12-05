package session

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"fritz/internal/chat"
	"fritz/internal/config"
	"fritz/internal/model"
	"fritz/internal/prompt"
	"fritz/internal/tool"
)

const CurrentSessionVersion = 1

const maxSessionLineBytes = 64 * 1024 * 1024

type EntryType string

const (
	SessionEntryType             EntryType = "session"
	MessageEntryType             EntryType = "message"
	ModelChangeEntryType         EntryType = "model_change"
	ThinkingLevelChangeEntryType EntryType = "thinking_level_change"
	CompactionEntryType          EntryType = "compaction"
	BranchSummaryEntryType       EntryType = "branch_summary"
	SessionInfoEntryType         EntryType = "session_info"
)

type MessageKind string

const (
	UserPromptKind    MessageKind = "user_prompt"
	ModelResponseKind MessageKind = "model_response"
	ToolResultKind    MessageKind = "tool_result"
)

type Line struct {
	Type EntryType `json:"type"`

	Version       int     `json:"version,omitempty"`
	ID            string  `json:"id"`
	ParentID      *string `json:"parentId,omitempty"`
	Timestamp     string  `json:"timestamp"`
	Cwd           string  `json:"cwd,omitempty"`
	ParentSession string  `json:"parentSession,omitempty"`

	Kind    MessageKind   `json:"kind,omitempty"`
	Message model.Message `json:"message,omitempty"`
	Text    string        `json:"text,omitempty"`

	Provider      string `json:"provider,omitempty"`
	ModelID       string `json:"modelId,omitempty"`
	ThinkingLevel string `json:"thinkingLevel,omitempty"`

	Summary             string          `json:"summary,omitempty"`
	FirstKeptEntryID    string          `json:"firstKeptEntryId,omitempty"`
	MessagesBefore      int             `json:"messagesBefore,omitempty"`
	ReplacementMessages []model.Message `json:"replacementMessages,omitempty"`
	FromID              string          `json:"fromId,omitempty"`
	Details             json.RawMessage `json:"details,omitempty"`

	Name string `json:"name,omitempty"`
}

func (l Line) IsHeader() bool {
	return l.Type == SessionEntryType && l.Cwd != ""
}

func (l Line) HasParent() bool {
	return l.ParentID != nil
}

type SessionInfo struct {
	Path            string
	ID              string
	Cwd             string
	Name            string
	ParentSession   string
	Created         time.Time
	Modified        time.Time
	MessageCount    int
	FirstMessage    string
	AllMessagesText string
}

type Ref struct {
	ID   string
	Path string
}

type Metadata struct {
	ID            string
	Path          string
	Dir           string
	Cwd           string
	ParentSession string
	LeafID        string
	Persisted     bool
	Created       time.Time
	Modified      time.Time
}

type Context struct {
	Messages      []model.Message
	Transcript    chat.Transcript
	ModelID       string
	ThinkingLevel string
}

type TreeNode struct {
	Entry    Line
	Children []TreeNode
}

type Manager struct {
	mu          sync.RWMutex
	sessionID   string
	sessionFile string
	sessionRoot string
	sessionDir  string
	cwd         string
	persist     bool
	flushed     bool
	lines       []Line
	byID        map[string]Line
	leafID      string
}

func Create(cwd string, sessionRoot string) (*Manager, error) {
	dir, err := resolveSessionDir(cwd, sessionRoot)
	if err != nil {
		return nil, err
	}
	manager := &Manager{
		sessionRoot: sessionRoot,
		sessionDir:  dir,
		cwd:         cwd,
		persist:     true,
		byID:        map[string]Line{},
	}
	if err := manager.newSession(""); err != nil {
		return nil, err
	}
	return manager, nil
}

func ContinueRecent(cwd string, sessionRoot string) (*Manager, error) {
	dir, err := resolveSessionDir(cwd, sessionRoot)
	if err != nil {
		return nil, err
	}
	path, err := mostRecentSessionFile(dir)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return Create(cwd, sessionRoot)
	}
	return Open(path, sessionRoot)
}

func Open(path string, sessionRoot string) (*Manager, error) {
	return openSession(path, sessionRoot, true)
}

func openSession(path string, sessionRoot string, repair bool) (*Manager, error) {
	resolved := filepath.Clean(path)
	lines, dirty, err := loadLinesFromFile(resolved)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 || !lines[0].IsHeader() {
		return nil, fmt.Errorf("invalid session file %q", resolved)
	}
	lines = migrateLines(lines)
	if repair && dirty {
		if err := rewriteLines(resolved, lines); err != nil {
			return nil, err
		}
	}
	header := lines[0]
	dir := filepath.Dir(resolved)
	if strings.TrimSpace(sessionRoot) != "" {
		dir, err = resolveSessionDir(header.Cwd, sessionRoot)
		if err != nil {
			return nil, err
		}
	}
	manager := &Manager{
		sessionID:   header.ID,
		sessionFile: resolved,
		sessionRoot: sessionRoot,
		sessionDir:  dir,
		cwd:         header.Cwd,
		persist:     true,
		flushed:     true,
		lines:       lines,
		byID:        map[string]Line{},
	}
	manager.rebuildIndex()
	return manager, nil
}

func InMemory(cwd string) *Manager {
	manager := &Manager{
		cwd:     cwd,
		persist: false,
		byID:    map[string]Line{},
	}
	_ = manager.newSession("")
	return manager
}

func ForkFrom(sourcePath string, targetCwd string, sessionRoot string) (*Manager, error) {
	sourceLines, _, err := loadLinesFromFile(sourcePath)
	if err != nil {
		return nil, err
	}
	if len(sourceLines) == 0 || !sourceLines[0].IsHeader() {
		return nil, fmt.Errorf("invalid source session %q", sourcePath)
	}
	dir, err := resolveSessionDir(targetCwd, sessionRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	sessionID := newID()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	target := filepath.Join(dir, fmt.Sprintf("%s_%s.jsonl", fileTimestamp(now), sessionID))
	header := Line{
		Type:          SessionEntryType,
		Version:       CurrentSessionVersion,
		ID:            sessionID,
		Timestamp:     now,
		Cwd:           targetCwd,
		ParentSession: filepath.Clean(sourcePath),
	}
	lines := make([]Line, 0, len(sourceLines))
	lines = append(lines, header)
	lines = append(lines, sourceLines[1:]...)
	if err := rewriteLines(target, lines); err != nil {
		return nil, err
	}
	return Open(target, sessionRoot)
}

func List(cwd string, sessionRoot string) ([]SessionInfo, error) {
	dir, err := resolveSessionDir(cwd, sessionRoot)
	if err != nil {
		return nil, err
	}
	return listSessionsFromDir(dir)
}

func ListAll(cwd string, sessionRoot string) ([]SessionInfo, error) {
	defaultLayout := strings.TrimSpace(sessionRoot) == ""
	base := config.WorkspacesStateRoot()
	if !defaultLayout {
		dir, err := resolveSessionDir(cwd, sessionRoot)
		if err != nil {
			return nil, err
		}
		base = filepath.Dir(dir)
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []SessionInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		workspaceDir := filepath.Join(base, entry.Name())
		if defaultLayout {
			workspaceDir = filepath.Join(workspaceDir, "sessions")
		}
		infos, err := listSessionsFromDir(workspaceDir)
		if err != nil {
			continue
		}
		out = append(out, infos...)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Modified.After(out[j].Modified)
	})
	return out, nil
}

func (m *Manager) newSession(parentSession string) error {
	m.sessionID = newUUIDLike()
	m.leafID = ""
	m.flushed = false
	m.lines = []Line{{
		Type:          SessionEntryType,
		Version:       CurrentSessionVersion,
		ID:            m.sessionID,
		Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		Cwd:           m.cwd,
		ParentSession: parentSession,
	}}
	m.byID = map[string]Line{}
	if !m.persist {
		return nil
	}
	if err := os.MkdirAll(m.sessionDir, 0o700); err != nil {
		return err
	}
	m.sessionFile = filepath.Join(m.sessionDir, fmt.Sprintf("%s_%s.jsonl", fileTimestamp(m.lines[0].Timestamp), m.sessionID))
	return nil
}

func (m *Manager) setParentSession(parentSession string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.lines) == 0 {
		return errors.New("session has no header")
	}
	updated := append([]Line(nil), m.lines...)
	updated[0].ParentSession = parentSession
	if m.persist && m.sessionFile != "" {
		if err := rewriteLines(m.sessionFile, updated); err != nil {
			return err
		}
		m.flushed = true
	}
	m.lines = updated
	return nil
}

func (m *Manager) SetSessionFile(path string) error {
	m.mu.RLock()
	sessionRoot := m.sessionRoot
	m.mu.RUnlock()

	opened, err := Open(path, sessionRoot)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionID = opened.sessionID
	m.sessionFile = opened.sessionFile
	m.sessionRoot = opened.sessionRoot
	m.sessionDir = opened.sessionDir
	m.cwd = opened.cwd
	m.persist = opened.persist
	m.flushed = opened.flushed
	m.lines = opened.lines
	m.byID = opened.byID
	m.leafID = opened.leafID
	return nil
}

func (m *Manager) rebuildIndex() {
	m.byID = make(map[string]Line, len(m.lines))
	m.leafID = ""
	for _, line := range m.lines[1:] {
		m.byID[line.ID] = line
		m.leafID = line.ID
	}
}

func (m *Manager) appendLineLocked(line Line) error {
	if err := m.persistLineLocked(line); err != nil {
		return err
	}
	m.lines = append(m.lines, line)
	m.byID[line.ID] = line
	m.leafID = line.ID
	return nil
}

func (m *Manager) persistLineLocked(line Line) error {
	if !m.persist || m.sessionFile == "" {
		return nil
	}
	hasModel := line.Type == MessageEntryType && line.Kind == ModelResponseKind
	if !hasModel {
		for _, existing := range m.lines[1:] {
			if existing.Type == MessageEntryType && existing.Kind == ModelResponseKind {
				hasModel = true
				break
			}
		}
	}
	if !hasModel {
		m.flushed = false
		return nil
	}
	if !m.flushed {
		candidate := make([]Line, len(m.lines)+1)
		copy(candidate, m.lines)
		candidate[len(m.lines)] = line
		if err := rewriteLines(m.sessionFile, candidate); err != nil {
			return err
		}
		m.flushed = true
		return nil
	}
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(m.sessionFile, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	needLeadingNewline := false
	if info, statErr := file.Stat(); statErr == nil && info.Size() > 0 {
		var last [1]byte
		if _, readErr := file.ReadAt(last[:], info.Size()-1); readErr == nil && last[0] != '\n' {
			needLeadingNewline = true
		}
	}
	payload := make([]byte, 0, len(data)+2)
	if needLeadingNewline {
		payload = append(payload, '\n')
	}
	payload = append(payload, data...)
	payload = append(payload, '\n')
	if _, err := file.Write(payload); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func (m *Manager) AppendPrompt(prompt string) (Line, error) {
	return m.AppendPromptWithImages(prompt, nil)
}

func (m *Manager) AppendPromptWithImages(prompt string, images []tool.ContentPart) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:      MessageEntryType,
		ID:        newID(),
		ParentID:  maybeString(m.leafID),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Kind:      UserPromptKind,
		Message:   model.MessageWithImages(model.UserRole, prompt, images),
		Text:      prompt,
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) AppendModelResponse(response model.Response) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:      MessageEntryType,
		ID:        newID(),
		ParentID:  maybeString(m.leafID),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Kind:      ModelResponseKind,
		Message:   response.Message,
		Text:      response.Text,
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) AppendToolResult(resultText string, resultMessage model.Message) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:      MessageEntryType,
		ID:        newID(),
		ParentID:  maybeString(m.leafID),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Kind:      ToolResultKind,
		Message:   resultMessage,
		Text:      resultText,
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) AppendModelChange(modelID string) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:      ModelChangeEntryType,
		ID:        newID(),
		ParentID:  maybeString(m.leafID),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		ModelID:   modelID,
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) AppendThinkingLevelChange(level string) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:          ThinkingLevelChangeEntryType,
		ID:            newID(),
		ParentID:      maybeString(m.leafID),
		Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		ThinkingLevel: level,
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) AppendCompaction(summary string, firstKeptEntryID string, messagesBefore int, replacementMessages []model.Message) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:                CompactionEntryType,
		ID:                  newID(),
		ParentID:            maybeString(m.leafID),
		Timestamp:           time.Now().UTC().Format(time.RFC3339Nano),
		Summary:             summary,
		FirstKeptEntryID:    firstKeptEntryID,
		MessagesBefore:      messagesBefore,
		ReplacementMessages: append([]model.Message(nil), replacementMessages...),
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) AppendBranchSummary(fromID string, summary string) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:      BranchSummaryEntryType,
		ID:        newID(),
		ParentID:  maybeString(m.leafID),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		FromID:    fromID,
		Summary:   summary,
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) AppendSessionInfo(name string) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := Line{
		Type:      SessionInfoEntryType,
		ID:        newID(),
		ParentID:  maybeString(m.leafID),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Name:      strings.TrimSpace(name),
	}
	return line, m.appendLineLocked(line)
}

func (m *Manager) GetSessionName() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.getSessionNameLocked()
}

func (m *Manager) getSessionNameLocked() string {
	for i := len(m.lines) - 1; i >= 1; i-- {
		if m.lines[i].Type == SessionInfoEntryType {
			return strings.TrimSpace(m.lines[i].Name)
		}
	}
	return ""
}

func (m *Manager) SessionRef() Ref {
	if m == nil {
		return Ref{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Ref{
		ID:   m.sessionID,
		Path: m.sessionFile,
	}
}

func (m *Manager) Metadata() Metadata {
	if m == nil {
		return Metadata{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.metadataLocked()
}

func (m *Manager) metadataLocked() Metadata {
	meta := Metadata{
		ID:        m.sessionID,
		Path:      m.sessionFile,
		Dir:       m.sessionDir,
		Cwd:       m.cwd,
		LeafID:    m.leafID,
		Persisted: m.persist,
	}
	if len(m.lines) > 0 {
		meta.ParentSession = m.lines[0].ParentSession
		if t, err := time.Parse(time.RFC3339Nano, m.lines[0].Timestamp); err == nil {
			meta.Created = t
		}
		if t, err := time.Parse(time.RFC3339Nano, m.lines[len(m.lines)-1].Timestamp); err == nil {
			meta.Modified = t
		}
	}
	return meta
}

func (m *Manager) SessionID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessionID
}

func (m *Manager) SessionFile() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessionFile
}

func (m *Manager) SessionDir() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessionDir
}

func (m *Manager) Cwd() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cwd
}

func (m *Manager) IsPersisted() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.persist
}

func (m *Manager) LeafID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.leafID
}

func (m *Manager) Header() Line {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.lines) == 0 {
		return Line{}
	}
	return m.lines[0]
}

func (m *Manager) Entries() []Line {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.lines) <= 1 {
		return nil
	}
	return append([]Line(nil), m.lines[1:]...)
}

func (m *Manager) Entry(id string) (Line, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	line, ok := m.byID[id]
	return line, ok
}

func (m *Manager) Branch(fromID string) []Line {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.branchLocked(fromID)
}

func (m *Manager) branchLocked(fromID string) []Line {
	currentID := fromID
	if currentID == "" {
		currentID = m.leafID
	}
	visited := make(map[string]struct{}, len(m.byID))
	var out []Line
	for currentID != "" {
		if _, seen := visited[currentID]; seen {
			break
		}
		visited[currentID] = struct{}{}
		line, ok := m.byID[currentID]
		if !ok {
			break
		}
		out = append(out, line)
		if line.ParentID == nil {
			break
		}
		currentID = *line.ParentID
	}
	reverseLines(out)
	return out
}

func (m *Manager) BuildContext() Context {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.buildContextLocked()
}

func (m *Manager) buildContextLocked() Context {
	return BuildContext(m.branchLocked(""))
}

func (m *Manager) buildActiveContext() activeContext {
	return buildActiveContext(m.Branch(""))
}

type treeBuildNode struct {
	entry    Line
	children []*treeBuildNode
}

func (m *Manager) Tree() []TreeNode {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.lines) <= 1 {
		return nil
	}
	nodes := make(map[string]*treeBuildNode, len(m.lines)-1)
	order := make([]string, 0, len(m.lines)-1)
	for _, line := range m.lines[1:] {
		if _, exists := nodes[line.ID]; !exists {
			order = append(order, line.ID)
		}
		nodes[line.ID] = &treeBuildNode{entry: line}
	}

	linkedParent := make(map[string]string, len(order))
	createsCycle := func(childID, parentID string) bool {
		cur := parentID
		for cur != "" {
			if cur == childID {
				return true
			}
			next, ok := linkedParent[cur]
			if !ok {
				return false
			}
			cur = next
		}
		return false
	}

	var rootPtrs []*treeBuildNode
	for _, id := range order {
		node := nodes[id]
		if node.entry.ParentID == nil {
			rootPtrs = append(rootPtrs, node)
			continue
		}
		parentID := *node.entry.ParentID
		parent := nodes[parentID]
		if parent == nil || createsCycle(id, parentID) {
			rootPtrs = append(rootPtrs, node)
			continue
		}
		parent.children = append(parent.children, node)
		linkedParent[id] = parentID
	}

	var project func(n *treeBuildNode, visiting map[string]struct{}) TreeNode
	project = func(n *treeBuildNode, visiting map[string]struct{}) TreeNode {
		tn := TreeNode{Entry: n.entry}
		if _, seen := visiting[n.entry.ID]; seen {
			return tn
		}
		visiting[n.entry.ID] = struct{}{}
		if len(n.children) > 0 {
			tn.Children = make([]TreeNode, 0, len(n.children))
			for _, child := range n.children {
				tn.Children = append(tn.Children, project(child, visiting))
			}
		}
		delete(visiting, n.entry.ID)
		return tn
	}

	roots := make([]TreeNode, 0, len(rootPtrs))
	for _, root := range rootPtrs {
		roots = append(roots, project(root, map[string]struct{}{}))
	}
	sort.Slice(roots, func(i, j int) bool {
		return roots[i].Entry.Timestamp < roots[j].Entry.Timestamp
	})
	return roots
}

func (m *Manager) MoveLeaf(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.moveLeafLocked(id)
}

func (m *Manager) moveLeafLocked(id string) error {
	if id == "" {
		m.leafID = ""
		return nil
	}
	if _, ok := m.byID[id]; !ok {
		return fmt.Errorf("entry %q not found", id)
	}
	m.leafID = id
	return nil
}

func (m *Manager) BranchWithSummary(targetID string, summary string) (Line, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prevLeaf := m.leafID
	if err := m.moveLeafLocked(targetID); err != nil {
		return Line{}, err
	}
	line := Line{
		Type:      BranchSummaryEntryType,
		ID:        newID(),
		ParentID:  maybeString(m.leafID),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		FromID:    targetID,
		Summary:   summary,
	}
	if err := m.appendLineLocked(line); err != nil {
		m.leafID = prevLeaf
		return Line{}, err
	}
	return line, nil
}

func (m *Manager) CreateBranchedSession(leafID string) (string, error) {
	m.mu.RLock()
	persist := m.persist
	branch := m.branchLocked(leafID)
	sessionRoot := m.sessionRoot
	sessionDir := m.sessionDir
	cwd := m.cwd
	parentSessionFile := m.sessionFile
	m.mu.RUnlock()

	if !persist {
		return "", errors.New("session is not persisted")
	}
	if len(branch) == 0 {
		return "", fmt.Errorf("entry %q not found", leafID)
	}
	manager := &Manager{
		sessionRoot: sessionRoot,
		sessionDir:  sessionDir,
		cwd:         cwd,
		persist:     true,
		byID:        map[string]Line{},
	}
	if err := manager.newSession(parentSessionFile); err != nil {
		return "", err
	}
	manager.lines = append(manager.lines, branch...)
	manager.rebuildIndex()
	if err := rewriteLines(manager.sessionFile, manager.lines); err != nil {
		return "", err
	}
	manager.flushed = true
	return manager.sessionFile, nil
}

func (m *Manager) Stats() SessionInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	context := m.buildContextLocked()
	meta := m.metadataLocked()
	info := SessionInfo{
		Path:          meta.Path,
		ID:            meta.ID,
		Cwd:           meta.Cwd,
		Name:          m.getSessionNameLocked(),
		ParentSession: meta.ParentSession,
		Created:       meta.Created,
		Modified:      meta.Modified,
		MessageCount:  len(context.Messages),
	}
	var allText strings.Builder
	if len(m.lines) > 1 {
		for _, line := range m.lines[1:] {
			if line.Type != MessageEntryType {
				continue
			}
			if info.FirstMessage == "" && line.Text != "" {
				info.FirstMessage = line.Text
			}
			if line.Text != "" {
				if allText.Len() > 0 {
					allText.WriteByte('\n')
				}
				allText.WriteString(line.Text)
			}
		}
	}
	info.AllMessagesText = allText.String()
	return info
}

type activeMessage struct {
	msg         model.Message
	entryID     string
	summaryText string
}

type activeTurn struct {
	turn         chat.Turn
	startMsgIdx  int
	startEntryID string
	endMsgIdx    int
}

type activeContext struct {
	messages      []activeMessage
	turns         []activeTurn
	transcript    chat.Transcript
	modelID       string
	thinkingLevel string
}

func BuildContext(branch []Line) Context {
	active := buildActiveContext(branch)
	messages := make([]model.Message, len(active.messages))
	for i, am := range active.messages {
		messages[i] = am.msg
	}
	return Context{
		Messages:      messages,
		Transcript:    active.transcript,
		ModelID:       active.modelID,
		ThinkingLevel: active.thinkingLevel,
	}
}

func buildActiveContext(branch []Line) activeContext {
	var (
		modelID              string
		thinkingLevel        string
		latestReplacementIdx = -1
		legacy               *Line
	)
	for i, line := range branch {
		switch line.Type {
		case ModelChangeEntryType:
			modelID = line.ModelID
		case ThinkingLevelChangeEntryType:
			thinkingLevel = line.ThinkingLevel
		case CompactionEntryType:
			if len(line.ReplacementMessages) > 0 {
				latestReplacementIdx = i
				legacy = nil
				continue
			}
			copyLine := line
			legacy = &copyLine
		}
	}

	var (
		activeMsgs []activeMessage
		start      int
	)
	if latestReplacementIdx >= 0 {
		compaction := branch[latestReplacementIdx]
		start = latestReplacementIdx + 1

		firstKeptIdx := 0
		hasExplicitStart := false
		if compaction.FirstKeptEntryID != "" {
			for i := 0; i < latestReplacementIdx; i++ {
				if branch[i].ID == compaction.FirstKeptEntryID {
					firstKeptIdx = i
					hasExplicitStart = true
					break
				}
			}
		}
		var candidates []Line
		for _, line := range branch[firstKeptIdx:latestReplacementIdx] {
			if line.Type == MessageEntryType || line.Type == BranchSummaryEntryType {
				candidates = append(candidates, line)
			}
		}

		repMsgs := compaction.ReplacementMessages
		offset := 0
		if len(repMsgs) > 0 && isReplacementSummaryMessage(repMsgs[0], compaction.Summary, compaction.FirstKeptEntryID == "") {
			activeMsgs = append(activeMsgs, activeMessage{
				msg:         repMsgs[0],
				entryID:     compaction.ID,
				summaryText: extractCompactionSummaryText(repMsgs[0].Text(), compaction.Summary),
			})
			offset = 1
		}
		rest := repMsgs[offset:]
		matchedIDs := matchReplacementEntryIDs(rest, candidates, hasExplicitStart)
		for i, msg := range rest {
			activeMsgs = append(activeMsgs, activeMessage{
				msg:         msg,
				entryID:     matchedIDs[i],
				summaryText: extractInlineSummaryText(msg),
			})
		}
	} else if legacy != nil {
		if legacy.Summary != "" {
			activeMsgs = append(activeMsgs, activeMessage{
				msg:         model.TextMessage(model.UserRole, prompt.BuildCompactionSummaryMessage(legacy.Summary)),
				entryID:     legacy.ID,
				summaryText: strings.TrimSpace(legacy.Summary),
			})
		}
		if legacy.FirstKeptEntryID != "" {
			for i, line := range branch {
				if line.ID == legacy.FirstKeptEntryID {
					start = i
					break
				}
			}
		}
	}

	for _, line := range branch[start:] {
		switch line.Type {
		case MessageEntryType:
			activeMsgs = append(activeMsgs, activeMessage{
				msg:         line.Message,
				entryID:     line.ID,
				summaryText: extractInlineSummaryText(line.Message),
			})
		case BranchSummaryEntryType:
			activeMsgs = append(activeMsgs, activeMessage{
				msg:         model.TextMessage(model.UserRole, "Branch summary:\n"+line.Summary),
				entryID:     line.ID,
				summaryText: strings.TrimSpace(line.Summary),
			})
		}
	}

	turns, transcript := pairActiveTurns(activeMsgs)
	return activeContext{
		messages:      activeMsgs,
		turns:         turns,
		transcript:    transcript,
		modelID:       modelID,
		thinkingLevel: thinkingLevel,
	}
}

func isReplacementSummaryMessage(msg model.Message, compactionSummary string, allowFallback bool) bool {
	if msg.Role != model.UserRole {
		return false
	}
	text := strings.TrimSpace(msg.Text())
	if text == "" {
		return false
	}
	if prompt.IsCompactionSummaryMessage(text) {
		return true
	}
	if allowFallback {
		summary := strings.TrimSpace(compactionSummary)
		if summary != "" && strings.Contains(text, summary) {
			return true
		}
	}
	return false
}

func extractCompactionSummaryText(msgText string, fallback string) string {
	trimmed := strings.TrimSpace(msgText)
	if prompt.IsCompactionSummaryMessage(trimmed) {
		body := strings.TrimSpace(strings.TrimPrefix(trimmed, prompt.CompactionSummaryPrefix()))
		if body != "" {
			return body
		}
	}
	if fb := strings.TrimSpace(fallback); fb != "" {
		return fb
	}
	return trimmed
}

func extractInlineSummaryText(msg model.Message) string {
	if msg.Role != model.UserRole {
		return ""
	}
	trimmed := strings.TrimSpace(msg.Text())
	if prompt.IsCompactionSummaryMessage(trimmed) {
		return strings.TrimSpace(strings.TrimPrefix(trimmed, prompt.CompactionSummaryPrefix()))
	}
	if strings.HasPrefix(trimmed, "Branch summary:\n") {
		return strings.TrimSpace(strings.TrimPrefix(trimmed, "Branch summary:\n"))
	}
	return ""
}

func candidateRole(line Line) model.Role {
	if line.Type == BranchSummaryEntryType {
		return model.UserRole
	}
	return line.Message.Role
}

func matchReplacementEntryIDs(msgs []model.Message, candidates []Line, hasExplicitStart bool) []string {
	ids := make([]string, len(msgs))
	if len(msgs) == 0 || len(candidates) == 0 {
		return ids
	}
	if hasExplicitStart && len(msgs) == len(candidates) {
		rolesMatch := true
		for i := range msgs {
			if candidateRole(candidates[i]) != msgs[i].Role {
				rolesMatch = false
				break
			}
		}
		if rolesMatch {
			for i := range candidates {
				ids[i] = candidates[i].ID
			}
			return ids
		}
	}
	cursor := 0
	for i, msg := range msgs {
		matched := -1
		for j := cursor; j < len(candidates); j++ {
			if candidateMatchesMessageExact(candidates[j], msg) {
				matched = j
				break
			}
		}
		if matched < 0 {
			for j := cursor; j < len(candidates); j++ {
				if candidateMatchesMessageApprox(candidates[j], msg) {
					matched = j
					break
				}
			}
		}
		if matched >= 0 {
			ids[i] = candidates[matched].ID
			cursor = matched + 1
		}
	}
	return ids
}

func candidateMatchesMessageExact(line Line, msg model.Message) bool {
	if candidateRole(line) != msg.Role {
		return false
	}
	if line.Type == BranchSummaryEntryType {
		return strings.TrimSpace(msg.Text()) == strings.TrimSpace("Branch summary:\n"+line.Summary)
	}
	if callID, ok := firstToolCallID(msg); ok {
		candID, candOK := firstToolCallID(line.Message)
		return candOK && candID == callID
	}
	if resID, ok := firstToolResultCallID(msg); ok {
		candID, candOK := firstToolResultCallID(line.Message)
		return candOK && candID == resID
	}
	msgText := strings.TrimSpace(msg.Text())
	candText := strings.TrimSpace(line.Message.Text())
	if msgText != "" || candText != "" {
		return msgText == candText
	}
	return messageHasImage(msg) && messageHasImage(line.Message)
}

func candidateMatchesMessageApprox(line Line, msg model.Message) bool {
	if candidateRole(line) != msg.Role {
		return false
	}
	if resID, ok := firstToolResultCallID(msg); ok {
		candID, candOK := firstToolResultCallID(line.Message)
		return candOK && candID == resID
	}
	msgText := strings.TrimSpace(msg.Text())
	candText := strings.TrimSpace(line.Message.Text())
	if strings.HasSuffix(msgText, "[truncated after compaction]") {
		prefix := strings.TrimSpace(strings.TrimSuffix(msgText, "[truncated after compaction]"))
		if prefix != "" && strings.HasPrefix(candText, prefix) {
			return true
		}
	}
	if strings.Contains(msgText, "[image omitted after compaction]") && messageHasImage(line.Message) {
		return true
	}
	return false
}

func firstToolCallID(msg model.Message) (string, bool) {
	for _, part := range msg.Parts {
		if part.ToolCall != nil && part.ToolCall.ID != "" {
			return part.ToolCall.ID, true
		}
	}
	return "", false
}

func firstToolResultCallID(msg model.Message) (string, bool) {
	for _, part := range msg.Parts {
		if part.ToolResult != nil && part.ToolResult.CallID != "" {
			return part.ToolResult.CallID, true
		}
	}
	return "", false
}

func messageHasImage(msg model.Message) bool {
	for _, part := range msg.Parts {
		if part.ImageData != "" || part.ImageMIMEType != "" {
			return true
		}
	}
	return false
}

func pairActiveTurns(messages []activeMessage) ([]activeTurn, chat.Transcript) {
	var (
		turns       []activeTurn
		transcript  chat.Transcript
		pendingUser string
		pendingIdx  = -1
	)
	for i, am := range messages {
		switch am.msg.Role {
		case model.UserRole:
			if messageHasToolResult(am.msg) {
				continue
			}
			text := strings.TrimSpace(am.msg.Text())
			if text == "" {
				continue
			}
			if am.summaryText != "" || prompt.IsCompactionSummaryMessage(text) || strings.HasPrefix(text, "Branch summary:\n") {
				pendingUser = ""
				pendingIdx = -1
				continue
			}
			pendingUser = text
			pendingIdx = i
		case model.ModelRole:
			if messageHasToolCall(am.msg) {
				continue
			}
			text := strings.TrimSpace(am.msg.Text())
			if text == "" || pendingUser == "" {
				continue
			}
			turn := chat.Turn{User: pendingUser, Assistant: text}
			turns = append(turns, activeTurn{
				turn:         turn,
				startMsgIdx:  pendingIdx,
				startEntryID: messages[pendingIdx].entryID,
				endMsgIdx:    i,
			})
			transcript = append(transcript, turn)
			pendingUser = ""
			pendingIdx = -1
		}
	}
	return turns, transcript
}

func transcriptFromMessages(messages []model.Message) chat.Transcript {
	active := make([]activeMessage, len(messages))
	for i, msg := range messages {
		active[i] = activeMessage{msg: msg}
	}
	_, transcript := pairActiveTurns(active)
	return transcript
}

func resolveSessionDir(cwd string, sessionRoot string) (string, error) {
	return config.ResolveSessionDir(cwd, sessionRoot)
}

func encodePath(cwd string) string {
	return config.WorkspaceKey(cwd)
}

func maybeString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func newID() string {
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func newUUIDLike() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func fileTimestamp(ts string) string {
	return strings.NewReplacer(":", "-", ".", "-").Replace(ts)
}

func loadLinesFromFile(path string) ([]Line, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()

	dirty := false
	if info, statErr := file.Stat(); statErr == nil && info.Size() > 0 {
		var last [1]byte
		if _, readErr := file.ReadAt(last[:], info.Size()-1); readErr == nil && last[0] != '\n' {
			dirty = true
		}
	}

	var lines []Line
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSessionLineBytes)
	for scanner.Scan() {
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		var line Line
		if err := json.Unmarshal([]byte(text), &line); err != nil {
			dirty = true
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, false, fmt.Errorf("load session lines from %s: %w", path, err)
	}
	return lines, dirty, nil
}

func rewriteLines(path string, lines []Line) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	bw := bufio.NewWriter(tmp)
	for _, line := range lines {
		data, err := json.Marshal(line)
		if err != nil {
			_ = tmp.Close()
			return err
		}
		data = append(data, '\n')
		if _, err := bw.Write(data); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	if err := syncDir(dir); err != nil {
		return err
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func migrateLines(lines []Line) []Line {
	if len(lines) == 0 {
		return lines
	}
	if lines[0].Type == SessionEntryType && lines[0].Version == 0 {
		lines[0].Version = CurrentSessionVersion
	}
	return lines
}

func listSessionsFromDir(dir string) ([]SessionInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []SessionInfo
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		manager, err := openSession(filepath.Join(dir, entry.Name()), "", false)
		if err != nil {
			continue
		}
		out = append(out, manager.Stats())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Modified.After(out[j].Modified)
	})
	return out, nil
}

func mostRecentSessionFile(dir string) (string, error) {
	sessions, err := listSessionsFromDir(dir)
	if err != nil || len(sessions) == 0 {
		return "", err
	}
	return sessions[0].Path, nil
}

func reverseLines(lines []Line) {
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
}

package ingress

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/logx"
	"fritz/internal/model"
	"fritz/internal/tool"
)

type ChatType string

const (
	ChatTypeDM    ChatType = "dm"
	ChatTypeGroup ChatType = "group"
)

type InboundMessage struct {
	Channel    string
	ChatType   ChatType
	ChatID     string
	UserID     string
	SessionKey string
	Text       string
	Images     []tool.ContentPart
	Metadata   map[string]string
}

type OutboundMessage struct {
	Channel string
	ChatID  string
	UserID  string
	Text    string
}

type HandleResult struct {
	SessionKey string
	Session    engine.SessionRef
	Messages   []OutboundMessage
}

type keyedLockEntry struct {
	ch   chan struct{}
	refs int
}

type keyedLocker struct {
	mu    sync.Mutex
	locks map[string]*keyedLockEntry
}

func newKeyedLocker() *keyedLocker {
	return &keyedLocker{locks: map[string]*keyedLockEntry{}}
}

func (l *keyedLocker) lock(ctx context.Context, key string) (func(), error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*keyedLockEntry{}
	}
	entry, ok := l.locks[key]
	if !ok {
		entry = &keyedLockEntry{ch: make(chan struct{}, 1)}
		l.locks[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	select {
	case entry.ch <- struct{}{}:
	case <-ctx.Done():
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.locks, key)
		}
		l.mu.Unlock()
		return nil, ctx.Err()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			<-entry.ch
			entry.refs--
			if entry.refs == 0 {
				delete(l.locks, key)
			}
			l.mu.Unlock()
		})
	}, nil
}

var sessionPathLocker = newKeyedLocker()

// LockSessionPath acquires an in-process per-session-file mutex so concurrent
// gateway turns, heartbeat runs, and other callers do not open and append to
// the same session JSONL concurrently.
func LockSessionPath(ctx context.Context, sessionPath string) (func(), error) {
	return sessionPathLocker.lock(ctx, canonicalSessionPath(sessionPath))
}

func canonicalSessionPath(sessionPath string) string {
	trimmed := strings.TrimSpace(sessionPath)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if abs, err := filepath.Abs(cleaned); err == nil {
		return abs
	}
	return cleaned
}

type Gateway struct {
	cwd          string
	cfg          config.Runtime
	engine       engine.Service
	router       Router
	paths        StatePaths
	sessionLocks *keyedLocker
	locksInitMu  sync.Mutex
}

func New(cwd string, cfg config.Runtime, service engine.Service) *Gateway {
	return NewWithRouter(cwd, cfg, service, DefaultRouter{})
}

func NewWithRouter(cwd string, cfg config.Runtime, service engine.Service, router Router) *Gateway {
	if router == nil {
		router = DefaultRouter{}
	}
	return &Gateway{
		cwd:          cwd,
		cfg:          cfg,
		engine:       service,
		router:       router,
		paths:        ResolveStatePaths(cwd, cfg),
		sessionLocks: newKeyedLocker(),
	}
}

func (g *Gateway) LockSessionKey(ctx context.Context, sessionKey string) (func(), error) {
	g.locksInitMu.Lock()
	if g.sessionLocks == nil {
		g.sessionLocks = newKeyedLocker()
	}
	locker := g.sessionLocks
	g.locksInitMu.Unlock()
	return locker.lock(ctx, sessionKey)
}

func (g *Gateway) StateRoot() string {
	return g.paths.Root
}

func (g *Gateway) Paths() StatePaths {
	return g.paths
}

func (g *Gateway) HandleInbound(ctx context.Context, message InboundMessage) (HandleResult, error) {
	return g.HandleInboundStream(ctx, message, nil)
}

func (g *Gateway) HandleInboundStream(ctx context.Context, message InboundMessage, emit func(engine.Event) error) (HandleResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	logger := logx.Component("gateway").With().
		Str("event", "gateway.inbound.handle").
		Str("channel", strings.TrimSpace(message.Channel)).
		Str("chat_type", string(message.ChatType)).
		Str("chat_id", strings.TrimSpace(message.ChatID)).
		Str("user_id", strings.TrimSpace(message.UserID)).
		Int("text_len", len(strings.TrimSpace(message.Text))).
		Logger()
	if strings.TrimSpace(message.Text) == "" {
		err := fmt.Errorf("empty inbound text")
		logger.Warn().Err(err).Msg("")
		return HandleResult{}, err
	}
	sessionKey, err := g.router.SessionKey(message)
	if err != nil {
		logger.Error().Err(err).Msg("")
		return HandleResult{}, err
	}
	logger = logger.With().Str("session_key", sessionKey).Logger()

	unlockKey, err := g.LockSessionKey(ctx, sessionKey)
	if err != nil {
		logger.Error().Err(err).Str("event", "gateway.session.lock").Msg("")
		return HandleResult{}, err
	}
	defer unlockKey()

	if err := EnsureLayout(g.paths, time.Now().UTC()); err != nil {
		logger.Error().Err(err).Str("event", "gateway.layout.ensure").Msg("")
		return HandleResult{}, err
	}
	mappedPath, err := g.sessionPath(sessionKey)
	if err != nil {
		logger.Error().Err(err).Str("event", "gateway.state.load").Msg("")
		return HandleResult{}, err
	}

	var lockedPath string
	var unlockPath func()
	defer func() {
		if unlockPath != nil {
			unlockPath()
		}
	}()

	options := engine.SessionOptions{}
	if mappedPath != "" {
		u, err := LockSessionPath(ctx, mappedPath)
		if err != nil {
			logger.Error().Err(err).Str("event", "gateway.session_path.lock").Str("session_path", mappedPath).Msg("")
			return HandleResult{}, err
		}
		unlockPath = u
		lockedPath = canonicalSessionPath(mappedPath)
		options.SessionPath = mappedPath
	}
	logger.Info().Str("event", "gateway.session.resolved").Str("session_path", options.SessionPath).Msg("")

	session, err := g.engine.Start(ctx, options)
	if err != nil {
		logger.Error().Err(err).Str("event", "gateway.engine.start").Msg("")
		return HandleResult{}, err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	run, err := session.Submit(runCtx, engine.RunRequest{Prompt: strings.TrimSpace(message.Text), Images: message.Images})
	if err != nil {
		logger.Error().Err(err).Str("event", "gateway.run.submit").Msg("")
		return HandleResult{}, err
	}

	persistSessionPath := func(path string) error {
		path = strings.TrimSpace(path)
		if path == "" || path == mappedPath {
			return nil
		}
		canonical := canonicalSessionPath(path)
		if canonical != lockedPath {
			u, err := LockSessionPath(ctx, path)
			if err != nil {
				return err
			}
			if unlockPath != nil {
				unlockPath()
			}
			unlockPath = u
			lockedPath = canonical
		}
		if err := g.setSessionPath(sessionKey, path); err != nil {
			return err
		}
		mappedPath = path
		return nil
	}

	replyText := ""
	var emitErr error
	var persistErr error
	if run.Events != nil {
		for event := range run.Events {
			if event.Session.Path != "" && emitErr == nil && persistErr == nil {
				if err := persistSessionPath(event.Session.Path); err != nil {
					persistErr = err
					logger.Error().Err(err).Str("event", "gateway.state.save").Str("session_path", event.Session.Path).Msg("")
					cancelRun()
					session.CancelRun(run.ID)
				}
			}
			if emit != nil && emitErr == nil && persistErr == nil {
				if err := emit(event); err != nil {
					emitErr = err
					logger.Error().Err(err).Str("event", "gateway.event.emit").Msg("")
					cancelRun()
					session.CancelRun(run.ID)
				}
			}
			if emitErr != nil || persistErr != nil {
				continue
			}
			if event.Kind != engine.EventMessageCompleted || event.Message == nil {
				continue
			}
			if event.Message.Role != model.ModelRole {
				continue
			}
			if text := strings.TrimSpace(event.Message.Text()); text != "" {
				replyText = text
			}
		}
	}

	var result engine.RunResult
	if run.Done != nil {
		result = <-run.Done
	}
	if emitErr != nil {
		return HandleResult{}, emitErr
	}
	if persistErr != nil {
		return HandleResult{}, persistErr
	}
	if result.Err != nil {
		logger.Error().Err(result.Err).Str("event", "gateway.run.done").Msg("")
		return HandleResult{}, result.Err
	}
	if replyText == "" {
		replyText = lastAssistantText(result.State.Messages)
	}
	if replyText == "" && len(result.State.Transcript) > 0 {
		replyText = strings.TrimSpace(result.State.Transcript[len(result.State.Transcript)-1].Assistant)
	}

	if resultPath := strings.TrimSpace(result.Session.Path); resultPath != "" && resultPath != mappedPath {
		if err := persistSessionPath(resultPath); err != nil {
			logger.Error().Err(err).Str("event", "gateway.state.save").Str("session_path", resultPath).Msg("")
			return HandleResult{}, err
		}
	}
	logger.Info().
		Str("event", "gateway.inbound.handled").
		Str("session_path", result.Session.Path).
		Int("reply_len", len(replyText)).
		Msg("")

	return HandleResult{
		SessionKey: sessionKey,
		Session:    result.Session,
		Messages: []OutboundMessage{{
			Channel: message.Channel,
			ChatID:  message.ChatID,
			UserID:  message.UserID,
			Text:    replyText,
		}},
	}, nil
}

func (g *Gateway) ClearSessionKey(ctx context.Context, sessionKey string) error {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return fmt.Errorf("missing session key")
	}
	unlockKey, err := g.LockSessionKey(ctx, sessionKey)
	if err != nil {
		return err
	}
	defer unlockKey()
	return g.deleteSessionPath(sessionKey)
}

func (g *Gateway) sessionPath(sessionKey string) (string, error) {
	state, err := g.loadState()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(state.Sessions[sessionKey]), nil
}

func (g *Gateway) loadState() (SessionMapFile, error) {
	state, exists, err := ReadJSONFile(g.paths.RoutingSessionMapPath, SessionMapFile{})
	if err != nil {
		return SessionMapFile{}, err
	}
	if exists && state.Version != 0 {
		return cloneSessionMapFile(state), nil
	}
	var out SessionMapFile
	err = UpdateJSONFile(g.paths.RoutingSessionMapPath, SessionMapFile{}, func(current SessionMapFile, curExists bool) (SessionMapFile, bool, error) {
		if !curExists {
			legacy, legacyExists, err := g.loadLegacyState()
			if err != nil {
				return SessionMapFile{}, false, err
			}
			if !legacyExists {
				out = normalizeSessionMapFile(SessionMapFile{})
				return out, false, nil
			}
			out = normalizeSessionMapFile(legacy)
			return out, true, nil
		}
		needsWrite := current.Version == 0
		out = normalizeSessionMapFile(current)
		return out, needsWrite, nil
	})
	if err != nil {
		return SessionMapFile{}, err
	}
	return cloneSessionMapFile(out), nil
}

func (g *Gateway) setSessionPath(sessionKey string, sessionPath string) error {
	sessionKey = strings.TrimSpace(sessionKey)
	sessionPath = strings.TrimSpace(sessionPath)
	return UpdateJSONFile(g.paths.RoutingSessionMapPath, SessionMapFile{}, func(current SessionMapFile, exists bool) (SessionMapFile, bool, error) {
		if !exists {
			legacy, legacyExists, err := g.loadLegacyState()
			if err != nil {
				return SessionMapFile{}, false, err
			}
			if legacyExists {
				current = legacy
			}
		}
		needsVersionWrite := !exists || current.Version == 0
		current = normalizeSessionMapFile(current)
		if current.Sessions[sessionKey] == sessionPath && !needsVersionWrite {
			return current, false, nil
		}
		current.Sessions[sessionKey] = sessionPath
		return current, true, nil
	})
}

func (g *Gateway) deleteSessionPath(sessionKey string) error {
	sessionKey = strings.TrimSpace(sessionKey)
	return UpdateJSONFile(g.paths.RoutingSessionMapPath, SessionMapFile{}, func(current SessionMapFile, exists bool) (SessionMapFile, bool, error) {
		migrated := false
		if !exists {
			legacy, legacyExists, err := g.loadLegacyState()
			if err != nil {
				return SessionMapFile{}, false, err
			}
			if !legacyExists {
				return normalizeSessionMapFile(SessionMapFile{}), false, nil
			}
			current = legacy
			migrated = true
		}
		needsVersionWrite := current.Version == 0
		current = normalizeSessionMapFile(current)
		_, hadKey := current.Sessions[sessionKey]
		delete(current.Sessions, sessionKey)
		if !hadKey && !migrated && !needsVersionWrite {
			return current, false, nil
		}
		return current, true, nil
	})
}

func normalizeSessionMapFile(state SessionMapFile) SessionMapFile {
	if state.Version == 0 {
		state.Version = CurrentStoreVersion
	}
	if state.Sessions == nil {
		state.Sessions = map[string]string{}
	}
	return state
}

func cloneSessionMapFile(state SessionMapFile) SessionMapFile {
	state = normalizeSessionMapFile(state)
	out := SessionMapFile{
		Version:  state.Version,
		Sessions: make(map[string]string, len(state.Sessions)),
	}
	for key, path := range state.Sessions {
		out.Sessions[key] = path
	}
	return out
}

func (g *Gateway) loadLegacyState() (SessionMapFile, bool, error) {
	data, err := os.ReadFile(g.paths.legacyStatePath)
	if err != nil {
		if os.IsNotExist(err) {
			return SessionMapFile{}, false, nil
		}
		return SessionMapFile{}, false, err
	}
	var legacy struct {
		Sessions map[string]string `json:"sessions"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return SessionMapFile{}, true, err
	}
	return SessionMapFile{
		Version:  CurrentStoreVersion,
		Sessions: legacy.Sessions,
	}, true, nil
}

func lastAssistantText(messages []model.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != model.ModelRole {
			continue
		}
		if text := strings.TrimSpace(messages[i].Text()); text != "" {
			return text
		}
	}
	return ""
}

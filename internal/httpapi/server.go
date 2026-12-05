package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"fritz/internal/chat"
	"fritz/internal/engine"
	"fritz/internal/observe"
	"fritz/internal/protocol/agui"
	"fritz/internal/protocol/aisdk"
	"fritz/internal/protocol/sse"
	"fritz/internal/session"
)

const DefaultMaxBodyBytes int64 = 4 << 20 // 4 MiB

type RunRequest struct {
	Prompt         string              `json:"prompt"`
	Session        SessionStartOptions `json:"session,omitempty"`
	GatewaySession string              `json:"gatewaySession,omitempty"`
}

type SessionStartOptions struct {
	Continue    bool   `json:"continue,omitempty"`
	SessionPath string `json:"sessionPath,omitempty"`
	ForkPath    string `json:"forkPath,omitempty"`
	NoSession   bool   `json:"noSession,omitempty"`
	NewSession  bool   `json:"newSession,omitempty"`
}

type ServerOptions struct {
	Hub             *observe.Hub
	SessionResolver SessionResolver
	SessionRoot     string
	AuthToken       string
	MaxBodyBytes    int64
}

type ServerOption func(*Server)

func WithHub(hub *observe.Hub) ServerOption {
	return func(s *Server) {
		s.hub = hub
	}
}

func WithSessionResolver(resolver SessionResolver) ServerOption {
	return func(s *Server) {
		s.sessionResolver = resolver
	}
}

func WithSessionRoot(dir string) ServerOption {
	return func(s *Server) {
		s.sessionRoot = strings.TrimSpace(dir)
	}
}

func WithAuthToken(token string) ServerOption {
	return func(s *Server) {
		s.authToken = token
	}
}

func WithMaxBodyBytes(limit int64) ServerOption {
	return func(s *Server) {
		if limit > 0 {
			s.maxBodyBytes = limit
		}
	}
}

type Server struct {
	service         engine.Service
	hub             *observe.Hub
	sessionResolver SessionResolver
	sessionRoot     string
	authToken       string
	maxBodyBytes    int64
}

type GatewaySessionResponse struct {
	Key        string          `json:"key"`
	Path       string          `json:"path"`
	Transcript chat.Transcript `json:"transcript"`
}

type SessionResolver interface {
	SessionPathForKey(context.Context, string) (string, error)
}

func NewServer(service engine.Service, opts ...ServerOption) *Server {
	s := &Server{
		service:      service,
		maxBodyBytes: DefaultMaxBodyBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func NewHandler(service engine.Service) http.Handler {
	return NewServer(service)
}

func NewHandlerWithHub(service engine.Service, hub *observe.Hub) http.Handler {
	return NewServer(service, WithHub(hub))
}

func NewHandlerWithOptions(service engine.Service, hub *observe.Hub, resolver SessionResolver) http.Handler {
	return NewServer(service, WithHub(hub), WithSessionResolver(resolver))
}

func NewHandlerWithConfig(service engine.Service, cfg ServerOptions) http.Handler {
	return NewServer(
		service,
		WithHub(cfg.Hub),
		WithSessionResolver(cfg.SessionResolver),
		WithSessionRoot(cfg.SessionRoot),
		WithAuthToken(cfg.AuthToken),
		WithMaxBodyBytes(cfg.MaxBodyBytes),
	)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r) {
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/runs":
		s.handleRun(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/runs":
		s.handleListRuns(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/runs/") && strings.HasSuffix(r.URL.Path, "/events"):
		s.handleRunEvents(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/gateway/session":
		s.handleGatewaySession(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/ai-sdk/chat":
		s.handleAISDKChat(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/runs/") && strings.HasSuffix(r.URL.Path, "/cancel"):
		s.handleCancel(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) bool {
	if s.authToken == "" {
		return true
	}
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(token), []byte(s.authToken)) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="fritz"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func (s *Server) maxBodyLimit() int64 {
	if s.maxBodyBytes > 0 {
		return s.maxBodyBytes
	}
	return DefaultMaxBodyBytes
}

func (s *Server) decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodyLimit())
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) handleGatewaySession(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return
	}
	if s.sessionResolver == nil {
		http.Error(w, "gateway session resolver not configured", http.StatusNotFound)
		return
	}
	path, err := s.sessionResolver.SessionPathForKey(r.Context(), key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(path) == "" {
		http.Error(w, fmt.Sprintf("gateway session %q is not bound", key), http.StatusNotFound)
		return
	}
	manager, err := session.Open(path, "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(GatewaySessionResponse{
		Key:        key,
		Path:       path,
		Transcript: manager.BuildContext().Transcript,
	})
}

func (s *Server) handleListRuns(w http.ResponseWriter, _ *http.Request) {
	if s.hub == nil {
		http.Error(w, "observe hub not configured", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"runs": s.hub.ListRuns(),
	})
}

func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		http.Error(w, "observe hub not configured", http.StatusNotFound)
		return
	}
	runID, ok := extractRunID(r, "/events")
	if !ok {
		http.NotFound(w, r)
		return
	}
	events, unsubscribe, ok := s.hub.Subscribe(runID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)
	encoder := agui.NewEncoder()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			if err := encoder.WriteEvent(w, event); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	var req RunRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		http.Error(w, "missing prompt", http.StatusBadRequest)
		return
	}
	options, err := s.resolveSessionOptions(r.Context(), req.Session, req.GatewaySession)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	runCtx, cancelRun := context.WithCancel(r.Context())
	defer cancelRun()

	runtime, err := s.service.Start(runCtx, options)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	handle, err := runtime.Submit(runCtx, engine.RunRequest{Prompt: req.Prompt})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	doneReceived := false
	defer func() {
		cancelRun()
		if !doneReceived {
			runtime.CancelRun(handle.ID)
			if handle.Events != nil {
				for range handle.Events {
				}
			}
			if handle.Done != nil {
				<-handle.Done
			}
		}
	}()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)
	encoder := agui.NewEncoder()
	for {
		select {
		case <-runCtx.Done():
			return
		case event, ok := <-handle.Events:
			if !ok {
				if handle.Done != nil {
					<-handle.Done
					doneReceived = true
				}
				return
			}
			if err := encoder.WriteEvent(w, event); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	runID, ok := extractRunID(r, "/cancel")
	if !ok {
		http.Error(w, "missing run id", http.StatusBadRequest)
		return
	}
	canceled := s.service.Cancel(runID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":    canceled,
		"runId": runID,
	})
}

type aiSDKChatRequest struct {
	Messages []aiSDKMessage      `json:"messages"`
	Session  SessionStartOptions `json:"session,omitempty"`
}

type aiSDKMessage struct {
	Role    string      `json:"role"`
	Content string      `json:"content,omitempty"`
	Parts   []aiSDKPart `json:"parts,omitempty"`
}

type aiSDKPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

func (s *Server) handleAISDKChat(w http.ResponseWriter, r *http.Request) {
	var req aiSDKChatRequest
	if !s.decodeJSONBody(w, r, &req) {
		return
	}
	prompt := extractAISDKPrompt(req.Messages)
	if strings.TrimSpace(prompt) == "" {
		http.Error(w, "missing user message", http.StatusBadRequest)
		return
	}
	options, err := s.resolveSessionOptions(r.Context(), req.Session, "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	runCtx, cancelRun := context.WithCancel(r.Context())
	defer cancelRun()

	runtime, err := s.service.Start(runCtx, options)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	handle, err := runtime.Submit(runCtx, engine.RunRequest{Prompt: prompt})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	doneReceived := false
	defer func() {
		cancelRun()
		if !doneReceived {
			runtime.CancelRun(handle.ID)
			if handle.Events != nil {
				for range handle.Events {
				}
			}
			if handle.Done != nil {
				<-handle.Done
			}
		}
	}()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("x-vercel-ai-ui-message-stream", "v1")
	flusher, _ := w.(http.Flusher)
	encoder := aisdk.NewEncoder()
	for {
		select {
		case <-runCtx.Done():
			return
		case event, ok := <-handle.Events:
			if !ok {
				if handle.Done != nil {
					<-handle.Done
					doneReceived = true
				}
				_ = sse.WriteDone(w)
				if flusher != nil {
					flusher.Flush()
				}
				return
			}
			if err := encoder.WriteEvent(w, event); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func extractAISDKPrompt(messages []aiSDKMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		if strings.TrimSpace(messages[i].Content) != "" {
			return messages[i].Content
		}
		var parts []string
		for _, part := range messages[i].Parts {
			if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
				parts = append(parts, part.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func toSessionOptions(options SessionStartOptions) engine.SessionOptions {
	return engine.SessionOptions{
		Continue:    options.Continue,
		SessionPath: options.SessionPath,
		ForkPath:    options.ForkPath,
		NoSession:   options.NoSession,
		NewSession:  options.NewSession,
	}
}

func (s *Server) resolveSessionOptions(ctx context.Context, options SessionStartOptions, gatewaySession string) (engine.SessionOptions, error) {
	out := toSessionOptions(options)
	gatewaySession = strings.TrimSpace(gatewaySession)
	if gatewaySession != "" {
		if s.sessionResolver == nil {
			return engine.SessionOptions{}, fmt.Errorf("gateway session resolver not configured")
		}
		path, err := s.sessionResolver.SessionPathForKey(ctx, gatewaySession)
		if err != nil {
			return engine.SessionOptions{}, err
		}
		if strings.TrimSpace(path) == "" {
			return engine.SessionOptions{}, fmt.Errorf("gateway session %q is not bound", gatewaySession)
		}
		out.SessionPath = path
		out.ForkPath = ""
		out.Continue = false
		out.NewSession = false
		out.NoSession = false
		return out, nil
	}
	if strings.TrimSpace(out.SessionPath) != "" {
		confined, err := s.validateClientPath(out.SessionPath, "sessionPath")
		if err != nil {
			return engine.SessionOptions{}, err
		}
		out.SessionPath = confined
	}
	if strings.TrimSpace(out.ForkPath) != "" {
		confined, err := s.validateClientPath(out.ForkPath, "forkPath")
		if err != nil {
			return engine.SessionOptions{}, err
		}
		out.ForkPath = confined
	}
	return out, nil
}

func (s *Server) validateClientPath(raw string, field string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("invalid %s", field)
	}
	if hasPathTraversal(raw) {
		return "", fmt.Errorf("%s must not contain path traversal segments", field)
	}
	if s.sessionRoot == "" {
		return filepath.Clean(raw), nil
	}
	return confinePathToRoot(s.sessionRoot, raw, field)
}

func hasPathTraversal(raw string) bool {
	replaced := strings.ReplaceAll(raw, "\\", "/")
	for _, seg := range strings.Split(replaced, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func confinePathToRoot(root string, candidate string, field string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("invalid session root: %w", err)
	}
	resolvedRoot, err := evalSymlinksOrAncestor(absRoot)
	if err != nil {
		return "", fmt.Errorf("invalid session root: %w", err)
	}
	var absCandidate string
	if filepath.IsAbs(candidate) {
		absCandidate = filepath.Clean(candidate)
	} else {
		absCandidate = filepath.Join(absRoot, candidate)
	}
	resolvedCandidate, err := evalSymlinksOrAncestor(absCandidate)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedCandidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s escapes configured session root", field)
	}
	return resolvedCandidate, nil
}

const maxSymlinkHops = 40

func evalSymlinksOrAncestor(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	vol := filepath.VolumeName(absPath)
	resolved := vol + string(filepath.Separator)
	pending := splitPathComponents(absPath)
	hops := 0

	for len(pending) > 0 {
		seg := pending[0]
		pending = pending[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, seg)
		fi, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				resolved = next
				continue
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", errors.New("too many symbolic links")
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if target == "" {
				return "", errors.New("empty symlink target")
			}
			if filepath.IsAbs(target) {
				resolved = filepath.VolumeName(target) + string(filepath.Separator)
			}
			targetParts := splitPathComponents(target)
			pending = append(targetParts, pending...)
			continue
		}
		resolved = next
	}
	return filepath.Clean(resolved), nil
}

func splitPathComponents(p string) []string {
	vol := filepath.VolumeName(p)
	rest := strings.TrimPrefix(p, vol)
	raw := strings.Split(rest, string(filepath.Separator))
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func extractRunID(r *http.Request, suffix string) (string, bool) {
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, "/runs/") || !strings.HasSuffix(escaped, suffix) {
		return "", false
	}
	segment := strings.TrimSuffix(strings.TrimPrefix(escaped, "/runs/"), suffix)
	if segment == "" || strings.Contains(segment, "/") {
		return "", false
	}
	runID, err := url.PathUnescape(segment)
	if err != nil {
		return "", false
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return "", false
	}
	return runID, true
}

func StreamRun(ctx context.Context, client *http.Client, baseURL string, req RunRequest, emit func(sseEvent map[string]any) error) error {
	return streamRun(ctx, client, baseURL, req, emit)
}

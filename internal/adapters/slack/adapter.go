package slack

import (
	"context"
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

	"fritz/internal/engine"
	"fritz/internal/httpx"
	"fritz/internal/ingress"
	"fritz/internal/logx"
)

const (
	maxRecentEvents            = 500
	defaultMaxConcurrentEvents = 8
	maxArtifactUploadBytes     = 50 * 1024 * 1024 // 50 MiB
	defaultReconnectBaseDelay  = 500 * time.Millisecond
	defaultReconnectMaxDelay   = 15 * time.Second
)

var errSocketDisconnect = errors.New("slack socket disconnect requested")

type Client interface {
	OpenSocketConnection(context.Context) (*SocketConn, error)
	PostMessage(context.Context, PostMessageRequest) error
	StartStream(context.Context, string, string) (StreamHandle, error)
	AppendStream(context.Context, StreamHandle, string) error
	StopStream(context.Context, StreamHandle) error
	SetStatus(context.Context, AssistantThreadRef, string) error
	SetTitle(context.Context, AssistantThreadRef, string) error
	SetSuggestedPrompts(context.Context, AssistantThreadRef, []SuggestedPrompt) error
	ConversationsReplies(context.Context, string, string) ([]HistoryMessage, error)
	UploadFile(context.Context, UploadFileRequest) error
}

type Handler interface {
	HandleInbound(context.Context, ingress.InboundMessage) (ingress.HandleResult, error)
	HandleInboundStream(context.Context, ingress.InboundMessage, func(engine.Event) error) (ingress.HandleResult, error)
	ClearSessionKey(context.Context, string) error
}

type Config struct {
	AllowedUsers    []string
	AllowedChannels []string
	Assistant       bool
}

type Adapter struct {
	paths   ingress.StatePaths
	client  Client
	handler Handler
	cfg     Config

	mu            sync.Mutex
	inFlight      map[string]struct{}
	sem           chan struct{}
	wg            sync.WaitGroup
	reconnectBase time.Duration
	reconnectMax  time.Duration
}

func NewAdapterWithPaths(paths ingress.StatePaths, client Client, handler Handler, cfg Config) *Adapter {
	return &Adapter{
		paths:         paths,
		client:        client,
		handler:       handler,
		cfg:           cfg,
		inFlight:      map[string]struct{}{},
		sem:           make(chan struct{}, defaultMaxConcurrentEvents),
		reconnectBase: defaultReconnectBaseDelay,
		reconnectMax:  defaultReconnectMaxDelay,
	}
}

func (a *Adapter) workerSem() chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sem == nil {
		a.sem = make(chan struct{}, defaultMaxConcurrentEvents)
	}
	return a.sem
}

func (a *Adapter) tryStartEvent(eventID string) bool {
	if eventID == "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inFlight == nil {
		a.inFlight = map[string]struct{}{}
	}
	if _, active := a.inFlight[eventID]; active {
		return false
	}
	if a.isSeenEvent(eventID) {
		return false
	}
	a.inFlight[eventID] = struct{}{}
	return true
}

func (a *Adapter) clearInFlight(eventID string) {
	if eventID == "" {
		return
	}
	a.mu.Lock()
	delete(a.inFlight, eventID)
	a.mu.Unlock()
}

func (a *Adapter) waitWorkers() {
	a.wg.Wait()
}

func (a *Adapter) reconnectDelay(attempt int) time.Duration {
	base := a.reconnectBase
	if base <= 0 {
		base = defaultReconnectBaseDelay
	}
	maxDelay := a.reconnectMax
	if maxDelay <= 0 {
		maxDelay = defaultReconnectMaxDelay
	}
	return httpx.RetryDelay(attempt, base, maxDelay, "")
}

func (a *Adapter) Run(ctx context.Context) error {
	logger := logx.Component("slack")
	if err := ingress.EnsureLayout(a.paths, time.Now().UTC()); err != nil {
		return err
	}
	defer a.waitWorkers()

	attempt := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		socket, err := a.client.OpenSocketConnection(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			logger.Error().Err(err).Str("event", "slack.socket.open").Msg("")
			delay := a.reconnectDelay(attempt)
			attempt++
			if err := httpx.SleepContext(ctx, delay); err != nil {
				return nil
			}
			continue
		}
		connectedAt := time.Now()
		err = a.consumeSocket(ctx, socket)
		_ = socket.Close()
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errSocketDisconnect) {
			attempt = 0
			logger.Info().Str("event", "slack.socket.disconnect").Msg("reconnecting")
			continue
		}
		if time.Since(connectedAt) >= 10*time.Second {
			attempt = 0
		}
		logger.Error().Err(err).Str("event", "slack.socket.consume").Msg("")
		delay := a.reconnectDelay(attempt)
		attempt++
		if err := httpx.SleepContext(ctx, delay); err != nil {
			return nil
		}
	}
}

func (a *Adapter) consumeSocket(ctx context.Context, socket *SocketConn) error {
	logger := logx.Component("slack")
	sem := a.workerSem()
	for {
		if ctx.Err() != nil {
			return nil
		}
		envelope, err := socket.ReadEnvelopeContext(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, errMalformedEnvelope) {
				logger.Error().Err(err).Str("event", "slack.socket.malformed").Msg("")
				continue
			}
			return err
		}
		switch envelope.Type {
		case "hello":
			continue
		case "disconnect":
			if id := strings.TrimSpace(envelope.EnvelopeID); id != "" {
				_ = socket.Ack(id)
			}
			return errSocketDisconnect
		case "events_api":
			var payload EventsAPIEnvelope
			if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
				logger.Error().Err(err).Str("event", "slack.socket.invalid_payload").Msg("")
				continue
			}
			var event Event
			if len(payload.Event) == 0 || json.Unmarshal(payload.Event, &event) != nil || strings.TrimSpace(event.Type) == "" {
				logger.Error().Str("event", "slack.socket.invalid_event").Str("event_id", payload.EventID).Msg("")
				continue
			}
			eventID := strings.TrimSpace(payload.EventID)
			if !a.tryStartEvent(eventID) {
				if id := strings.TrimSpace(envelope.EnvelopeID); id != "" {
					if err := socket.Ack(id); err != nil {
						return err
					}
				}
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				a.clearInFlight(eventID)
				return nil
			}
			if id := strings.TrimSpace(envelope.EnvelopeID); id != "" {
				if err := socket.Ack(id); err != nil {
					<-sem
					a.clearInFlight(eventID)
					return err
				}
			}
			a.wg.Add(1)
			go func(p EventsAPIEnvelope, id string) {
				defer a.wg.Done()
				defer func() { <-sem }()
				defer a.clearInFlight(id)
				if err := a.handleEventsAPI(ctx, p); err != nil {
					logger.Error().Err(err).Str("event_id", p.EventID).Msg("")
					return
				}
				_ = a.recordSeenEvent(id)
			}(payload, eventID)
		default:
			logger.Warn().Str("event", "slack.socket.ignored_envelope").Str("type", envelope.Type).Msg("")
		}
	}
}

func (a *Adapter) handleEventsAPI(ctx context.Context, payload EventsAPIEnvelope) error {
	var event Event
	if err := json.Unmarshal(payload.Event, &event); err != nil {
		return err
	}
	raw := map[string]any{}
	_ = json.Unmarshal(payload.Event, &raw)

	switch event.Type {
	case "assistant_thread_started":
		return a.handleAssistantThreadStarted(ctx, payload.TeamID, raw)
	case "assistant_thread_context_changed":
		return a.handleAssistantThreadContextChanged(ctx, payload.TeamID, raw)
	case "app_mention", "message":
		return a.handleMessageEvent(ctx, payload.TeamID, payload.EventID, event, raw)
	default:
		return nil
	}
}

func (a *Adapter) handleAssistantThreadStarted(ctx context.Context, teamID string, raw map[string]any) error {
	if !a.cfg.Assistant {
		return nil
	}
	userID, ref, routeKey, binding := a.bindingFromAssistantEvent(teamID, raw)
	if routeKey == "" || !a.allowed(userID, ref.ChannelID) {
		return nil
	}
	if err := a.upsertContext(binding); err != nil {
		return err
	}
	return a.client.SetSuggestedPrompts(ctx, ref, defaultSuggestedPrompts())
}

func (a *Adapter) handleAssistantThreadContextChanged(_ context.Context, teamID string, raw map[string]any) error {
	if !a.cfg.Assistant {
		return nil
	}
	userID, ref, routeKey, binding := a.bindingFromAssistantEvent(teamID, raw)
	if routeKey == "" || !a.allowed(userID, ref.ChannelID) {
		return nil
	}
	return a.upsertContext(binding)
}

func (a *Adapter) handleMessageEvent(ctx context.Context, teamID string, eventID string, event Event, raw map[string]any) error {
	if event.Subtype != "" || strings.TrimSpace(event.BotID) != "" {
		return nil
	}
	chatType := chatTypeForEvent(event)
	rootTS := threadRootTS(event)
	assistantBinding := a.lookupContext(teamID, event.Channel, rootTS)
	assistant := assistantBinding.RouteKey != ""
	if event.Type == "message" && chatType != ingress.ChatTypeDM && !assistant {
		return nil
	}
	if !a.allowed(event.User, event.Channel) {
		return a.client.PostMessage(ctx, PostMessageRequest{
			Channel:  event.Channel,
			ThreadTS: threadRootTS(event),
			Text:     "not authorized",
		})
	}

	text := normalizeEventText(event)
	if text == "" {
		return nil
	}
	sessionKey := buildRouteKey(teamID, event.Channel, rootTS, chatType, assistant)
	if strings.EqualFold(strings.TrimSpace(text), "/clear") {
		if err := a.handler.ClearSessionKey(ctx, sessionKey); err != nil {
			return err
		}
		if assistantBinding.RouteKey != "" {
			_ = a.deleteContext(assistantBinding.RouteKey)
		}
		return a.client.PostMessage(ctx, PostMessageRequest{
			Channel:  event.Channel,
			ThreadTS: rootTS,
			Text:     "history cleared",
		})
	}

	threadContext := ""
	if rootTS != "" {
		threadContext, _ = a.buildThreadContext(ctx, event.Channel, rootTS)
	}
	artifactsBase := filepath.Join(a.paths.SlackDir, "artifacts")
	artifactDir := filepath.Join(artifactsBase, sanitizePathPart(eventID))
	if !isPathWithinRoot(artifactsBase, artifactDir) {
		return fmt.Errorf("invalid slack artifact directory for event %q", eventID)
	}
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		return err
	}
	prompt := decoratePrompt(text, threadContext, artifactDir, assistantBinding)
	inbound := ingress.InboundMessage{
		Channel:    "slack",
		ChatType:   chatType,
		ChatID:     event.Channel,
		UserID:     event.User,
		SessionKey: sessionKey,
		Text:       prompt,
		Metadata: map[string]string{
			"team_id":    teamID,
			"channel_id": event.Channel,
			"thread_ts":  rootTS,
			"event_id":   eventID,
		},
	}

	ref := AssistantThreadRef{}
	if assistant {
		ref = AssistantThreadRef{ChannelID: event.Channel, ThreadTS: rootTS}
		_ = a.client.SetStatus(ctx, ref, "Thinking...")
		defer func() {
			clearCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = a.client.SetStatus(clearCtx, ref, "")
		}()
	}
	renderer := newFinalRenderer(a.client, event.Channel, rootTS)
	result, err := a.handler.HandleInboundStream(ctx, inbound, renderer.Emit)
	if err != nil {
		return err
	}
	if err := renderer.Finish(ctx, result); err != nil {
		return err
	}
	if assistant && strings.TrimSpace(assistantBinding.Title) == "" {
		title := summarizeTitle(text)
		if title != "" {
			_ = a.client.SetTitle(ctx, ref, title)
			assistantBinding.Title = title
			assistantBinding.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			_ = a.upsertContext(assistantBinding)
		}
	}
	return a.uploadArtifacts(ctx, artifactDir, event.Channel, rootTS)
}

func (a *Adapter) allowed(userID string, channelID string) bool {
	users, channels, err := a.loadAllowlist()
	if err != nil {
		logger := logx.Component("slack")
		logger.Error().Err(err).Str("event", "slack.allowlist.load").Msg("")
		return false
	}
	if len(users) == 0 && len(channels) == 0 {
		return false
	}
	userID = strings.TrimSpace(userID)
	channelID = strings.TrimSpace(channelID)
	if len(users) > 0 && len(channels) > 0 {
		if userID == "" || channelID == "" {
			return false
		}
		_, userOK := users[userID]
		_, channelOK := channels[channelID]
		return userOK && channelOK
	}
	if len(users) > 0 {
		if userID == "" {
			return false
		}
		_, ok := users[userID]
		return ok
	}
	if channelID == "" {
		return false
	}
	_, ok := channels[channelID]
	return ok
}

func (a *Adapter) loadAllowlist() (map[string]struct{}, map[string]struct{}, error) {
	users := map[string]struct{}{}
	channels := map[string]struct{}{}
	for _, value := range a.cfg.AllowedUsers {
		value = strings.TrimSpace(value)
		if value != "" {
			users[value] = struct{}{}
		}
	}
	for _, value := range a.cfg.AllowedChannels {
		value = strings.TrimSpace(value)
		if value != "" {
			channels[value] = struct{}{}
		}
	}
	state, exists, err := ingress.ReadJSONFile(a.paths.SlackAllowlistPath, ingress.SlackAllowlistFile{})
	if err != nil {
		return nil, nil, err
	}
	if exists && state.Version == 0 {
		_ = ingress.UpdateJSONFile(a.paths.SlackAllowlistPath, ingress.SlackAllowlistFile{}, func(current ingress.SlackAllowlistFile, currentExists bool) (ingress.SlackAllowlistFile, bool, error) {
			if !currentExists || current.Version != 0 {
				return current, false, nil
			}
			current.Version = ingress.CurrentStoreVersion
			return current, true, nil
		})
	}
	for _, value := range state.Users {
		value = strings.TrimSpace(value)
		if value != "" {
			users[value] = struct{}{}
		}
	}
	for _, value := range state.Channels {
		value = strings.TrimSpace(value)
		if value != "" {
			channels[value] = struct{}{}
		}
	}
	return users, channels, nil
}

func (a *Adapter) isSeenEvent(eventID string) bool {
	if strings.TrimSpace(eventID) == "" {
		return false
	}
	state, _, err := ingress.ReadJSONFile(a.paths.SlackEventStatePath, ingress.SlackEventStateFile{})
	if err != nil {
		return false
	}
	for _, candidate := range state.RecentEvents {
		if candidate == eventID {
			return true
		}
	}
	return false
}

func (a *Adapter) recordSeenEvent(eventID string) error {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return nil
	}
	return ingress.UpdateJSONFile(a.paths.SlackEventStatePath, ingress.SlackEventStateFile{}, func(state ingress.SlackEventStateFile, _ bool) (ingress.SlackEventStateFile, bool, error) {
		if state.Version == 0 {
			state.Version = ingress.CurrentStoreVersion
		}
		for _, existing := range state.RecentEvents {
			if existing == eventID {
				return state, false, nil
			}
		}
		state.RecentEvents = append(state.RecentEvents, eventID)
		if len(state.RecentEvents) > maxRecentEvents {
			state.RecentEvents = append([]string(nil), state.RecentEvents[len(state.RecentEvents)-maxRecentEvents:]...)
		}
		return state, true, nil
	})
}

func (a *Adapter) loadContexts() (ingress.SlackContextStateFile, error) {
	state, _, err := ingress.ReadJSONFile(a.paths.SlackContextStatePath, ingress.SlackContextStateFile{})
	if err != nil {
		return ingress.SlackContextStateFile{}, err
	}
	if state.Version == 0 {
		state.Version = ingress.CurrentStoreVersion
	}
	if state.Bindings == nil {
		state.Bindings = []ingress.SlackContextBinding{}
	}
	return state, nil
}

func (a *Adapter) upsertContext(binding ingress.SlackContextBinding) error {
	if strings.TrimSpace(binding.RouteKey) == "" {
		return nil
	}
	return ingress.UpdateJSONFile(a.paths.SlackContextStatePath, ingress.SlackContextStateFile{}, func(state ingress.SlackContextStateFile, _ bool) (ingress.SlackContextStateFile, bool, error) {
		if state.Version == 0 {
			state.Version = ingress.CurrentStoreVersion
		}
		found := false
		for index := range state.Bindings {
			if state.Bindings[index].RouteKey == binding.RouteKey {
				state.Bindings[index] = binding
				found = true
				break
			}
		}
		if !found {
			state.Bindings = append(state.Bindings, binding)
		}
		sort.Slice(state.Bindings, func(i, j int) bool {
			return state.Bindings[i].RouteKey < state.Bindings[j].RouteKey
		})
		return state, true, nil
	})
}

func (a *Adapter) deleteContext(routeKey string) error {
	return ingress.UpdateJSONFile(a.paths.SlackContextStatePath, ingress.SlackContextStateFile{}, func(state ingress.SlackContextStateFile, _ bool) (ingress.SlackContextStateFile, bool, error) {
		if state.Version == 0 {
			state.Version = ingress.CurrentStoreVersion
		}
		filtered := state.Bindings[:0]
		for _, binding := range state.Bindings {
			if binding.RouteKey == routeKey {
				continue
			}
			filtered = append(filtered, binding)
		}
		state.Bindings = filtered
		return state, true, nil
	})
}

func (a *Adapter) lookupContext(teamID string, channelID string, threadTS string) ingress.SlackContextBinding {
	state, err := a.loadContexts()
	if err != nil {
		return ingress.SlackContextBinding{}
	}
	wantRoute := buildRouteKey(teamID, channelID, threadTS, ingress.ChatTypeDM, true)
	for _, binding := range state.Bindings {
		if binding.RouteKey == wantRoute {
			return binding
		}
	}
	if strings.TrimSpace(threadTS) == "" {
		var latest ingress.SlackContextBinding
		for _, binding := range state.Bindings {
			if binding.TeamID != teamID || binding.ChannelID != channelID {
				continue
			}
			if latest.UpdatedAt < binding.UpdatedAt {
				latest = binding
			}
		}
		return latest
	}
	return ingress.SlackContextBinding{}
}

func (a *Adapter) bindingFromAssistantEvent(teamID string, raw map[string]any) (string, AssistantThreadRef, string, ingress.SlackContextBinding) {
	userID := ""
	channelID := stringField(raw, "channel")
	threadTS := stringField(raw, "thread_ts")
	contextMap := map[string]any{}
	if assistant, ok := raw["assistant_thread"].(map[string]any); ok {
		userID = stringField(assistant, "user_id")
		if channelID == "" {
			channelID = stringField(assistant, "channel_id")
		}
		if threadTS == "" {
			threadTS = stringField(assistant, "thread_ts")
		}
		if value, ok := assistant["context"].(map[string]any); ok {
			contextMap = value
		}
	}
	if userID == "" {
		userID = stringField(raw, "user")
	}
	if channelID == "" {
		return userID, AssistantThreadRef{}, "", ingress.SlackContextBinding{}
	}
	if contextMap == nil {
		contextMap = map[string]any{}
	}
	metadata := map[string]string{}
	for key, value := range contextMap {
		switch typed := value.(type) {
		case string:
			metadata[key] = typed
		case float64:
			metadata[key] = fmt.Sprintf("%v", typed)
		}
	}
	routeKey := buildRouteKey(teamID, channelID, threadTS, ingress.ChatTypeDM, true)
	binding := ingress.SlackContextBinding{
		RouteKey:  routeKey,
		TeamID:    teamID,
		ChannelID: channelID,
		ThreadTS:  threadTS,
		Metadata:  metadata,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	return userID, AssistantThreadRef{ChannelID: channelID, ThreadTS: threadTS}, routeKey, binding
}

func (a *Adapter) buildThreadContext(ctx context.Context, channelID string, threadTS string) (string, error) {
	messages, err := a.client.ConversationsReplies(ctx, channelID, threadTS)
	if err != nil {
		return "", err
	}
	if len(messages) == 0 {
		return "", nil
	}
	lines := make([]string, 0, len(messages))
	for _, item := range messages {
		text := strings.TrimSpace(item.Text)
		if text == "" {
			continue
		}
		author := "assistant"
		if item.User != "" {
			author = "<@" + item.User + ">"
		} else if item.BotID == "" {
			author = "unknown"
		}
		lines = append(lines, author+": "+text)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n"), nil
}

func (a *Adapter) uploadArtifacts(ctx context.Context, root string, channelID string, threadTS string) error {
	rootInfo, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("slack artifact root %q: symlinks are not allowed", filepath.Base(root))
	}
	if !rootInfo.IsDir() {
		return fmt.Errorf("slack artifact root %q is not a directory", filepath.Base(root))
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	absRoot, err := filepath.Abs(resolvedRoot)
	if err != nil {
		return err
	}

	items := []string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("slack artifact %q: symlinks are not allowed", filepath.Base(path))
		}
		resolvedPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		absPath, err := filepath.Abs(resolvedPath)
		if err != nil {
			return err
		}
		if !isPathWithinRoot(absRoot, absPath) {
			return fmt.Errorf("slack artifact %q escapes artifact root", filepath.Base(path))
		}
		if d.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("slack artifact %q: non-regular file not allowed", filepath.Base(path))
		}
		items = append(items, path)
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	sort.Strings(items)
	for _, path := range items {
		data, err := readSafeArtifact(absRoot, path)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			continue
		}
		if err := a.client.UploadFile(ctx, UploadFileRequest{
			ChannelID: channelID,
			ThreadTS:  threadTS,
			Title:     filepath.Base(path),
			Filename:  filepath.Base(path),
			Bytes:     data,
		}); err != nil {
			return err
		}
	}
	return nil
}

func readSafeArtifact(absRoot string, path string) ([]byte, error) {
	lstatInfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("slack artifact %q: symlinks are not allowed", filepath.Base(path))
	}
	if !lstatInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("slack artifact %q: non-regular file not allowed", filepath.Base(path))
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(resolvedPath)
	if err != nil {
		return nil, err
	}
	if !isPathWithinRoot(absRoot, absPath) {
		return nil, fmt.Errorf("slack artifact %q escapes artifact root", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	fdInfo, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(lstatInfo, fdInfo) || !fdInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("slack artifact %q changed during read", filepath.Base(path))
	}
	return httpx.ReadAllLimited(file, maxArtifactUploadBytes)
}

func isPathWithinRoot(root string, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

type finalRenderer struct {
	client   Client
	channel  string
	threadTS string
	buffer   strings.Builder
}

func newFinalRenderer(client Client, channel string, threadTS string) *finalRenderer {
	return &finalRenderer{client: client, channel: channel, threadTS: threadTS}
}

func (r *finalRenderer) Emit(event engine.Event) error {
	if event.Kind == engine.EventTextDelta && event.TextDelta != "" {
		r.buffer.WriteString(event.TextDelta)
	}
	return nil
}

func (r *finalRenderer) Finish(ctx context.Context, result ingress.HandleResult) error {
	texts := make([]string, 0, len(result.Messages))
	for _, outbound := range result.Messages {
		text := strings.TrimSpace(outbound.Text)
		if text != "" {
			texts = append(texts, text)
		}
	}
	if len(texts) == 0 {
		text := strings.TrimSpace(r.buffer.String())
		if text == "" {
			text = "I processed your request, but there was no text to display."
		}
		texts = append(texts, text)
	}
	for _, text := range texts {
		for _, rendered := range markdownToSlackMessages(text) {
			if err := r.client.PostMessage(ctx, PostMessageRequest{
				Channel:  r.channel,
				ThreadTS: r.threadTS,
				Text:     rendered.Text,
				Blocks:   rendered.Blocks,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func defaultSuggestedPrompts() []SuggestedPrompt {
	return []SuggestedPrompt{
		{Title: "Summarize thread", Message: "Summarize the current thread and highlight decisions."},
		{Title: "Review changes", Message: "Review the latest changes and call out risks."},
		{Title: "Plan next steps", Message: "Plan the next implementation steps for this discussion."},
	}
}

func decoratePrompt(question string, threadContext string, artifactDir string, binding ingress.SlackContextBinding) string {
	parts := []string{
		"Artifact handoff:",
		"- Only place files you want shared back to the Slack user in: " + artifactDir,
		"- Do not place throwaway, scratch, cache, or intermediate files there.",
		"- Keep artifacts for this run only.",
	}
	if strings.TrimSpace(threadContext) != "" {
		parts = append(parts,
			"Slack thread context:",
			threadContext,
		)
	}
	if len(binding.Metadata) > 0 {
		keys := make([]string, 0, len(binding.Metadata))
		for key := range binding.Metadata {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		lines := []string{"Assistant thread context:"}
		for _, key := range keys {
			lines = append(lines, key+": "+binding.Metadata[key])
		}
		parts = append(parts, strings.Join(lines, "\n"))
	}
	parts = append(parts, "Request:", question)
	return strings.Join(parts, "\n\n")
}

func normalizeEventText(event Event) string {
	text := strings.TrimSpace(event.Text)
	if event.Type == "app_mention" {
		fields := strings.Fields(text)
		filtered := fields[:0]
		for _, field := range fields {
			if strings.HasPrefix(field, "<@") && strings.HasSuffix(field, ">") {
				continue
			}
			filtered = append(filtered, field)
		}
		text = strings.TrimSpace(strings.Join(filtered, " "))
	}
	return text
}

func threadRootTS(event Event) string {
	if strings.TrimSpace(event.ThreadTS) != "" {
		return strings.TrimSpace(event.ThreadTS)
	}
	return strings.TrimSpace(event.TS)
}

func chatTypeForEvent(event Event) ingress.ChatType {
	if event.ChannelType == "im" || strings.HasPrefix(strings.TrimSpace(event.Channel), "D") {
		return ingress.ChatTypeDM
	}
	return ingress.ChatTypeGroup
}

func buildRouteKey(teamID string, channelID string, threadTS string, chatType ingress.ChatType, assistant bool) string {
	threadTS = strings.TrimSpace(threadTS)
	if threadTS == "" {
		threadTS = channelID
	}
	switch {
	case assistant:
		return fmt.Sprintf("slack:assistant:%s:%s:%s", teamID, channelID, threadTS)
	case chatType == ingress.ChatTypeDM:
		return fmt.Sprintf("slack:im:%s:%s:%s", teamID, channelID, threadTS)
	default:
		return fmt.Sprintf("slack:thread:%s:%s:%s", teamID, channelID, threadTS)
	}
}

func summarizeTitle(text string) string {
	text = strings.TrimSpace(text)
	runes := []rune(text)
	if len(runes) <= 80 {
		return text
	}
	return strings.TrimSpace(string(runes[:77])) + "..."
}

func sanitizePathPart(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "run"
	}
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "_")
	}
	out = strings.Trim(out, ".")
	if out == "" {
		return "run"
	}
	return out
}

func stringField(raw map[string]any, key string) string {
	if value, ok := raw[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

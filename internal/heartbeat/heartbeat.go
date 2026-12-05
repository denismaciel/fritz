package heartbeat

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"fritz/internal/logx"
)

const NoOpSentinel = "HEARTBEAT_OK"

type channelContextKey struct{}

func ContextWithChannel(ctx context.Context, channel string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	channel = strings.TrimSpace(channel)
	if channel == "" {
		return ctx
	}
	return context.WithValue(ctx, channelContextKey{}, channel)
}

func ChannelFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	channel, _ := ctx.Value(channelContextKey{}).(string)
	return strings.TrimSpace(channel)
}

type Wake struct {
	TargetKey   string `json:"targetKey"`
	Channel     string `json:"channel,omitempty"`
	ChatID      string `json:"chatId,omitempty"`
	UserID      string `json:"userId,omitempty"`
	ThreadTS    string `json:"threadTs,omitempty"`
	Reason      string `json:"reason,omitempty"`
	PendingText string `json:"pendingText,omitempty"`
}

func (w Wake) Key() string {
	return strings.TrimSpace(w.TargetKey)
}

func normalizeWake(w Wake) Wake {
	w.TargetKey = strings.TrimSpace(w.TargetKey)
	w.Channel = strings.TrimSpace(w.Channel)
	w.ChatID = strings.TrimSpace(w.ChatID)
	w.UserID = strings.TrimSpace(w.UserID)
	w.ThreadTS = strings.TrimSpace(w.ThreadTS)
	w.Reason = strings.TrimSpace(w.Reason)
	w.PendingText = strings.TrimSpace(w.PendingText)
	return w
}

func mergeWake(existing, incoming Wake) (Wake, bool) {
	existing = normalizeWake(existing)
	incoming = normalizeWake(incoming)
	changed := false
	if existing.Channel == "" && incoming.Channel != "" {
		existing.Channel = incoming.Channel
		changed = true
	}
	if existing.ChatID == "" && incoming.ChatID != "" {
		existing.ChatID = incoming.ChatID
		changed = true
	}
	if existing.UserID == "" && incoming.UserID != "" {
		existing.UserID = incoming.UserID
		changed = true
	}
	if existing.ThreadTS == "" && incoming.ThreadTS != "" {
		existing.ThreadTS = incoming.ThreadTS
		changed = true
	}
	if mergedReason, reasonChanged := mergeSegments(existing.Reason, incoming.Reason); reasonChanged {
		existing.Reason = mergedReason
		changed = true
	}
	if mergedPending, pendingChanged := mergeSegments(existing.PendingText, incoming.PendingText); pendingChanged {
		existing.PendingText = mergedPending
		changed = true
	}
	return existing, changed
}

func mergeSegments(existing, incoming string) (string, bool) {
	existing = strings.TrimSpace(existing)
	incoming = strings.TrimSpace(incoming)
	if incoming == "" {
		return existing, false
	}
	if existing == "" {
		return incoming, true
	}
	parts := splitSegments(existing)
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		seen[part] = struct{}{}
	}
	changed := false
	for _, part := range splitSegments(incoming) {
		if _, ok := seen[part]; ok {
			continue
		}
		seen[part] = struct{}{}
		parts = append(parts, part)
		changed = true
	}
	if !changed {
		return existing, false
	}
	return strings.Join(parts, "\n\n"), true
}

func splitSegments(value string) []string {
	raw := strings.Split(value, "\n\n")
	out := make([]string, 0, len(raw))
	for _, segment := range raw {
		segment = strings.TrimSpace(segment)
		if segment != "" {
			out = append(out, segment)
		}
	}
	return out
}

type Queue struct {
	mu    sync.Mutex
	order []string
	items map[string]Wake
}

func NewQueue() *Queue {
	return &Queue{items: map[string]Wake{}}
}

func (q *Queue) Enqueue(w Wake) bool {
	added, _ := q.enqueueMerge(w)
	return added
}

func (q *Queue) enqueueMerge(w Wake) (added bool, changed bool) {
	w = normalizeWake(w)
	key := w.Key()
	if key == "" {
		return false, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.items == nil {
		q.items = map[string]Wake{}
	}
	if existing, ok := q.items[key]; ok {
		merged, mergedChanged := mergeWake(existing, w)
		q.items[key] = merged
		return false, mergedChanged
	}
	q.items[key] = w
	q.order = append(q.order, key)
	return true, true
}

func (q *Queue) Dequeue() (Wake, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.order) == 0 {
		return Wake{}, false
	}
	key := q.order[0]
	q.order = q.order[1:]
	item := q.items[key]
	delete(q.items, key)
	return item, true
}

func (q *Queue) Snapshot() []Wake {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Wake, 0, len(q.order))
	for _, key := range q.order {
		out = append(out, q.items[key])
	}
	return out
}

func (q *Queue) Restore(items []Wake) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.order = nil
	q.items = map[string]Wake{}
	for _, item := range items {
		item = normalizeWake(item)
		key := item.Key()
		if key == "" {
			continue
		}
		if existing, ok := q.items[key]; ok {
			merged, _ := mergeWake(existing, item)
			q.items[key] = merged
			continue
		}
		q.items[key] = item
		q.order = append(q.order, key)
	}
}

func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.order)
}

type Source interface {
	Due(context.Context, time.Time) ([]Wake, error)
}

type NullSource struct{}

func (NullSource) Due(context.Context, time.Time) ([]Wake, error) {
	return nil, nil
}

type MultiSource struct {
	Sources []Source
}

func CombineSources(sources ...Source) Source {
	filtered := make([]Source, 0, len(sources))
	for _, source := range sources {
		if source == nil {
			continue
		}
		filtered = append(filtered, source)
	}
	if len(filtered) == 0 {
		return NullSource{}
	}
	if len(filtered) == 1 {
		return filtered[0]
	}
	return MultiSource{Sources: filtered}
}

func (m MultiSource) Due(ctx context.Context, now time.Time) ([]Wake, error) {
	var out []Wake
	var errs []error
	for _, source := range m.Sources {
		items, err := source.Due(ctx, now)
		if len(items) > 0 {
			out = append(out, items...)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return out, joinErrors(errs)
}

type Result struct {
	Text       string
	Actionable bool
}

type Runner interface {
	Run(context.Context, Wake) (Result, error)
}

type Sender interface {
	Send(context.Context, Wake, string) error
}

type ChannelSender interface {
	Channel() string
}

type State struct {
	Version   int    `json:"version"`
	LastTick  string `json:"lastTick,omitempty"`
	LastRunAt string `json:"lastRunAt,omitempty"`
	Pending   []Wake `json:"pending,omitempty"`
}

type Store interface {
	Load() (State, error)
	Save(State) error
}

type Manager struct {
	interval  time.Duration
	queue     *Queue
	source    Source
	runner    Runner
	sender    Sender
	store     Store
	now       func() time.Time
	wakeCh    chan struct{}
	tickMu    sync.Mutex
	persistMu sync.Mutex
	cfgMu     sync.RWMutex
	channel   string
	onError   func(error)
}

func NewManager(interval time.Duration, source Source, runner Runner, sender Sender, store Store) (*Manager, error) {
	if interval <= 0 {
		interval = time.Minute
	}
	if source == nil {
		source = NullSource{}
	}
	manager := &Manager{
		interval: interval,
		queue:    NewQueue(),
		source:   source,
		runner:   runner,
		sender:   sender,
		store:    store,
		now:      func() time.Time { return time.Now().UTC() },
		wakeCh:   make(chan struct{}, 1),
	}
	if store != nil {
		state, err := store.Load()
		if err != nil {
			return nil, err
		}
		manager.queue.Restore(state.Pending)
	}
	return manager, nil
}

func (m *Manager) WithErrorHandler(fn func(error)) *Manager {
	m.cfgMu.Lock()
	m.onError = fn
	m.cfgMu.Unlock()
	return m
}

func (m *Manager) WithChannel(channel string) *Manager {
	m.cfgMu.Lock()
	m.channel = strings.TrimSpace(channel)
	m.cfgMu.Unlock()
	return m
}

func (m *Manager) effectiveChannel() string {
	m.cfgMu.RLock()
	ch := m.channel
	m.cfgMu.RUnlock()
	if ch != "" {
		return ch
	}
	if cs, ok := m.sender.(ChannelSender); ok {
		return strings.TrimSpace(cs.Channel())
	}
	return ""
}

func (m *Manager) notifyError(err error) {
	if err == nil {
		return
	}
	m.cfgMu.RLock()
	fn := m.onError
	m.cfgMu.RUnlock()
	if fn != nil {
		fn(err)
	}
}

func (m *Manager) signalWake() {
	if m.wakeCh == nil {
		return
	}
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *Manager) Enqueue(w Wake) bool {
	added, changed := m.queue.enqueueMerge(w)
	if added || changed {
		logger := logx.Component("heartbeat")
		logger.Info().Str("event", "heartbeat.queue.enqueue").Str("target_key", strings.TrimSpace(w.TargetKey)).Bool("merged", !added).Msg("")
		_ = m.persist("")
		m.signalWake()
	}
	return added
}

func (m *Manager) Tick(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.tickMu.Lock()
	defer m.tickMu.Unlock()

	now := m.now().UTC()
	tickStamp := now.Format(time.RFC3339Nano)
	logger := logx.Component("heartbeat").With().Str("event", "heartbeat.tick").Str("now", tickStamp).Logger()

	channel := m.effectiveChannel()
	dueCtx := ctx
	if channel != "" {
		dueCtx = ContextWithChannel(ctx, channel)
	}

	var tickErrs []error
	due, dueErr := m.source.Due(dueCtx, now)
	if dueErr != nil {
		logger.Error().Err(dueErr).Str("stage", "source.due").Msg("")
		if ctx.Err() != nil {
			return ctx.Err()
		}
		tickErrs = append(tickErrs, dueErr)
	}

	logger.Info().Int("due", len(due)).Int("queued", m.queue.Len()).Msg("")
	for _, wake := range due {
		m.queue.enqueueMerge(wake)
	}
	if err := m.persist(tickStamp); err != nil {
		logger.Error().Err(err).Str("stage", "persist.before").Msg("")
		tickErrs = append(tickErrs, err)
	}

	budget := m.queue.Len()
	for i := 0; i < budget; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wake, ok := m.queue.Dequeue()
		if !ok {
			break
		}
		if wake.Key() == "" {
			continue
		}
		if channel != "" && wake.Channel != "" && !strings.EqualFold(wake.Channel, channel) {
			logger.Warn().
				Str("stage", "target.skip").
				Str("target_key", wake.TargetKey).
				Str("wake_channel", wake.Channel).
				Str("manager_channel", channel).
				Msg("")
			continue
		}

		// Step 1: Deliver already-rendered PendingText without re-running LLM/tools.
		if strings.TrimSpace(wake.PendingText) != "" {
			if err := m.persist(tickStamp); err != nil {
				logger.Error().Err(err).Str("stage", "persist.before_send").Str("target_key", wake.TargetKey).Msg("")
				tickErrs = append(tickErrs, err)
			}
			if m.sender == nil {
				err := errors.New("heartbeat sender is nil")
				m.queue.enqueueMerge(wake)
				_ = m.persist(tickStamp)
				logger.Error().Err(err).Str("stage", "send.error").Str("target_key", wake.TargetKey).Msg("")
				tickErrs = append(tickErrs, err)
				continue
			}
			if err := m.sender.Send(ctx, wake, wake.PendingText); err != nil {
				m.queue.enqueueMerge(wake)
				_ = m.persist(tickStamp)
				logger.Error().Err(err).Str("stage", "send.error").Str("target_key", wake.TargetKey).Msg("")
				if ctx.Err() != nil {
					return ctx.Err()
				}
				tickErrs = append(tickErrs, err)
				continue
			}
			wake.PendingText = ""
			if strings.TrimSpace(wake.Reason) == "" {
				if err := m.persist(tickStamp); err != nil {
					logger.Error().Err(err).Str("stage", "persist.after").Str("target_key", wake.TargetKey).Msg("")
					tickErrs = append(tickErrs, err)
				}
				continue
			}
		}

		// Step 2: Run the runner for this wake.
		logger.Info().Str("stage", "run.start").Str("target_key", wake.TargetKey).Msg("")
		if m.runner == nil {
			err := errors.New("heartbeat runner is nil")
			m.queue.enqueueMerge(wake)
			_ = m.persist(tickStamp)
			logger.Error().Err(err).Str("stage", "run.error").Str("target_key", wake.TargetKey).Msg("")
			tickErrs = append(tickErrs, err)
			continue
		}
		result, err := m.runner.Run(ctx, wake)
		if err != nil {
			m.queue.enqueueMerge(wake)
			_ = m.persist(tickStamp)
			logger.Error().Err(err).Str("stage", "run.error").Str("target_key", wake.TargetKey).Msg("")
			if ctx.Err() != nil {
				return ctx.Err()
			}
			tickErrs = append(tickErrs, err)
			continue
		}
		text := strings.TrimSpace(result.Text)
		logger.Info().Str("stage", "run.finish").Str("target_key", wake.TargetKey).Bool("actionable", result.Actionable).Int("text_len", len(text)).Msg("")
		if result.Actionable && text != "" {
			// Persist removal before Send so a crash after Send does not duplicate delivery.
			if err := m.persist(tickStamp); err != nil {
				logger.Error().Err(err).Str("stage", "persist.before_send").Str("target_key", wake.TargetKey).Msg("")
				tickErrs = append(tickErrs, err)
			}
			if m.sender == nil {
				err := errors.New("heartbeat sender is nil")
				retryWake := wake
				retryWake.Reason = ""
				retryWake.PendingText = text
				m.queue.enqueueMerge(retryWake)
				_ = m.persist(tickStamp)
				logger.Error().Err(err).Str("stage", "send.error").Str("target_key", wake.TargetKey).Msg("")
				tickErrs = append(tickErrs, err)
				continue
			}
			if err := m.sender.Send(ctx, wake, text); err != nil {
				retryWake := wake
				retryWake.Reason = ""
				retryWake.PendingText = text
				m.queue.enqueueMerge(retryWake)
				_ = m.persist(tickStamp)
				logger.Error().Err(err).Str("stage", "send.error").Str("target_key", wake.TargetKey).Msg("")
				if ctx.Err() != nil {
					return ctx.Err()
				}
				tickErrs = append(tickErrs, err)
				continue
			}
		}
		if err := m.persist(tickStamp); err != nil {
			logger.Error().Err(err).Str("stage", "persist.after").Str("target_key", wake.TargetKey).Msg("")
			tickErrs = append(tickErrs, err)
		}
	}

	logger.Info().Str("stage", "done").Int("queued", m.queue.Len()).Int("errors", len(tickErrs)).Msg("")
	if err := m.persist(tickStamp); err != nil {
		logger.Error().Err(err).Str("stage", "persist.final").Msg("")
		tickErrs = append(tickErrs, err)
	}
	return joinErrors(tickErrs)
}

func (m *Manager) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	root := logx.Component("heartbeat")
	root.Info().Str("event", "heartbeat.run.start").Dur("interval", m.interval).Msg("")
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	runTick := func() bool {
		if err := m.Tick(ctx); err != nil {
			if ctx.Err() != nil {
				return false
			}
			root.Error().Err(err).Str("event", "heartbeat.tick.error").Msg("")
			m.notifyError(err)
		}
		return ctx.Err() == nil
	}

	for {
		select {
		case <-ctx.Done():
			root.Info().Str("event", "heartbeat.run.stop").Msg("")
			return nil
		case <-ticker.C:
			if !runTick() {
				root.Info().Str("event", "heartbeat.run.stop").Msg("")
				return nil
			}
		case <-m.wakeCh:
			if !runTick() {
				root.Info().Str("event", "heartbeat.run.stop").Msg("")
				return nil
			}
		}
	}
}

func (m *Manager) persist(lastTick string) error {
	if m.store == nil {
		return nil
	}
	m.persistMu.Lock()
	defer m.persistMu.Unlock()

	state, err := m.store.Load()
	if err != nil {
		return err
	}
	if state.Version == 0 {
		state.Version = 1
	}
	if lastTick != "" {
		state.LastTick = lastTick
		state.LastRunAt = lastTick
	}
	state.Pending = m.queue.Snapshot()
	return m.store.Save(state)
}

func Interpret(text string) Result {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || trimmed == NoOpSentinel {
		return Result{Text: "", Actionable: false}
	}
	return Result{Text: trimmed, Actionable: true}
}

func joinErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		return errors.Join(errs...)
	}
}

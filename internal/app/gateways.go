package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"fritz/internal/adapters/slack"
	"fritz/internal/adapters/telegram"
	"fritz/internal/command"
	"fritz/internal/config"
	"fritz/internal/engine"
	"fritz/internal/heartbeat"
	ingressruntime "fritz/internal/ingress"
	"fritz/internal/logx"
	"fritz/internal/model"
	"fritz/internal/observe"
	"fritz/internal/prompt"
	"fritz/internal/reminderwake"
	"fritz/internal/tool"
	"fritz/internal/trainingplan"
	transcriptiongemini "fritz/internal/transcription/gemini"
)

var newHeartbeatSource = func(config.Runtime) heartbeat.Source {
	return heartbeat.NullSource{}
}

func runTelegramProcess(
	ctx context.Context,
	args []string,
	out io.Writer,
	cwd string,
	newClient func(config.Runtime) model.Client,
	registry *tool.Registry,
) error {
	if hasHelpFlag(args) {
		printGatewayUsage(out)
		return nil
	}
	cmd, err := command.ParseTelegramProcess(args)
	if err != nil {
		return wrapError("command", err)
	}
	cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
	if err != nil {
		return wrapError("config", err)
	}
	closeLogger, err := configureLogger(cwd, cfg)
	if err != nil {
		return wrapError("config", err)
	}
	defer closeLogger()
	return runTelegram(ctx, out, cwd, cmd, cfg, newClient, registry)
}

func runTelegram(
	ctx context.Context,
	out io.Writer,
	cwd string,
	cmd command.Telegram,
	cfg config.Runtime,
	newClient func(cfg config.Runtime) model.Client,
	registry *tool.Registry,
) error {
	_ = out
	if err := cfg.ValidateTelegram(); err != nil {
		return wrapError("config", err)
	}
	service := newService(cwd, cfg, newClient, registry, prompt.ProfileGateway)
	hub := observe.NewHub(1024, 50)
	observedService := observe.WrapService(engine.WrapService(service), hub)
	gw := ingressruntime.New(cwd, cfg, observedService)

	client := telegram.NewHTTPClient(nil, cfg.Telegram.Endpoint, cfg.Telegram.BotToken)
	var training telegram.TrainingProvider
	if path := strings.TrimSpace(cfg.Telegram.TrainingDBPath); path != "" {
		training = trainingplan.NewReader(path)
	}
	adapter := telegram.NewAdapterWithPaths(gw.Paths(), client, gw, telegram.Config{
		PollTimeout:  cfg.Telegram.PollTimeout,
		PairingToken: cfg.Telegram.PairingToken,
		AllowedUsers: append([]string(nil), cfg.Telegram.AllowedUsers...),
		Training:     training,
		Transcriber: transcriptiongemini.NewClient(
			cfg.GeminiAPIKey,
			transcriptiongemini.WithEndpoint(cfg.GeminiEndpoint),
		),
	})

	manager, err := newHeartbeatManager(cfg, gw, observedService, telegram.NewSender(client))
	if err != nil {
		return wrapError("heartbeat", err)
	}

	if cmd.PollOnce {
		if manager != nil {
			if err := manager.Tick(ctx); err != nil {
				return wrapError("heartbeat", err)
			}
		}
		_, err := adapter.PollOnce(ctx)
		return wrapError("telegram", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	if socketPath := observeSocketPath(cwd, cmd.Config.ObserveSocket); socketPath != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := serveObserveSocket(runCtx, socketPath, observedService, hub, gw); err != nil && !errors.Is(err, context.Canceled) {
				logger := logx.Component("app")
				logger.Warn().
					Err(err).
					Str("event", "app.observe_socket.failed").
					Str("socket", socketPath).
					Msg("")
			}
		}()
	}

	if manager != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := manager.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger := logx.Component("app")
				logger.Warn().
					Err(err).
					Str("event", "app.heartbeat.failed").
					Msg("")
			}
		}()
	}

	return wrapError("telegram", adapter.Run(runCtx))
}

func runSlackProcess(
	ctx context.Context,
	args []string,
	out io.Writer,
	cwd string,
	newClient func(config.Runtime) model.Client,
	registry *tool.Registry,
) error {
	if hasHelpFlag(args) {
		printSlackUsage(out)
		return nil
	}
	cmd, err := command.ParseSlackProcess(args)
	if err != nil {
		return wrapError("command", err)
	}
	cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
	if err != nil {
		return wrapError("config", err)
	}
	closeLogger, err := configureLogger(cwd, cfg)
	if err != nil {
		return wrapError("config", err)
	}
	defer closeLogger()
	return runSlack(ctx, out, cwd, cmd, cfg, newClient, registry)
}

func runSlack(
	ctx context.Context,
	out io.Writer,
	cwd string,
	cmd command.Slack,
	cfg config.Runtime,
	newClient func(cfg config.Runtime) model.Client,
	registry *tool.Registry,
) error {
	_ = out
	if err := cfg.ValidateSlack(); err != nil {
		return wrapError("config", err)
	}
	service := newService(cwd, cfg, newClient, registry, prompt.ProfileGateway)
	hub := observe.NewHub(1024, 50)
	observedService := observe.WrapService(engine.WrapService(service), hub)
	gw := ingressruntime.New(cwd, cfg, observedService)

	client := slack.NewHTTPClient(nil, cfg.Slack.Endpoint, cfg.Slack.BotToken, cfg.Slack.AppToken)
	adapter := slack.NewAdapterWithPaths(gw.Paths(), client, gw, slack.Config{
		AllowedUsers:    append([]string(nil), cfg.Slack.AllowedUsers...),
		AllowedChannels: append([]string(nil), cfg.Slack.AllowedChannels...),
		Assistant:       cfg.Slack.Assistant,
	})

	manager, err := newHeartbeatManager(cfg, gw, observedService, slack.NewSender(client))
	if err != nil {
		return wrapError("heartbeat", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	if socketPath := observeSocketPath(cwd, cmd.Config.ObserveSocket); socketPath != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := serveObserveSocket(runCtx, socketPath, observedService, hub, gw); err != nil && !errors.Is(err, context.Canceled) {
				logger := logx.Component("app")
				logger.Warn().
					Err(err).
					Str("event", "app.observe_socket.failed").
					Str("socket", socketPath).
					Msg("")
			}
		}()
	}

	if manager != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := manager.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger := logx.Component("app")
				logger.Warn().
					Err(err).
					Str("event", "app.heartbeat.failed").
					Msg("")
			}
		}()
	}

	return wrapError("slack", adapter.Run(runCtx))
}

func newHeartbeatManager(
	cfg config.Runtime,
	gw *ingressruntime.Gateway,
	service engine.Service,
	sender heartbeat.Sender,
) (*heartbeat.Manager, error) {
	if !cfg.Heartbeat.Enabled {
		return nil, nil
	}
	source := heartbeat.CombineSources(
		newHeartbeatSource(cfg),
		reminderwake.New(gw.Paths().ReminderPath, gw.Paths().RoutingSessionMapPath),
	)
	return heartbeat.NewManager(
		cfg.Heartbeat.Interval,
		source,
		heartbeat.SessionRunner{
			Service:      service,
			SessionPaths: gw.SessionPathForKey,
			Prompt:       "Heartbeat check. If there is nothing actionable to do right now, reply exactly HEARTBEAT_OK.",
			PromptForWake: func(wake heartbeat.Wake) string {
				if strings.TrimSpace(wake.Reason) == "" {
					return "Heartbeat check. If there is nothing actionable to do right now, reply exactly HEARTBEAT_OK."
				}
				return "A reminder or scheduled task is due now.\n\n" + strings.TrimSpace(wake.Reason) + "\n\nReply only with the concrete user-facing reminder to send now. If nothing should be sent, reply exactly HEARTBEAT_OK."
			},
		},
		sender,
		heartbeat.NewJSONStoreForPaths(gw.Paths()),
	)
}

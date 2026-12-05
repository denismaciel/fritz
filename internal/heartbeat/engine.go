package heartbeat

import (
	"context"
	"strings"

	"fritz/internal/engine"
	"fritz/internal/ingress"
	"fritz/internal/logx"
	"fritz/internal/model"
)

type SessionRunner struct {
	Service       engine.Service
	SessionPaths  func(context.Context, string) (string, error)
	LockSession   func(context.Context, string) (func(), error)
	Prompt        string
	PromptForWake func(Wake) string
}

func (r SessionRunner) Run(ctx context.Context, wake Wake) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	logger := logx.Component("heartbeat").With().Str("event", "heartbeat.engine.run").Str("target_key", wake.TargetKey).Logger()

	if r.LockSession != nil && strings.TrimSpace(wake.TargetKey) != "" {
		unlockKey, err := r.LockSession(ctx, wake.TargetKey)
		if err != nil {
			logger.Error().Err(err).Str("stage", "session_key.lock").Msg("")
			return Result{}, err
		}
		defer unlockKey()
	}

	options := engine.SessionOptions{}
	if r.SessionPaths != nil {
		path, err := r.SessionPaths(ctx, wake.TargetKey)
		if err != nil {
			logger.Error().Err(err).Str("stage", "session_path").Msg("")
			return Result{}, err
		}
		options.SessionPath = strings.TrimSpace(path)
	}
	if options.SessionPath != "" {
		unlockPath, err := ingress.LockSessionPath(ctx, options.SessionPath)
		if err != nil {
			logger.Error().Err(err).Str("stage", "session_path.lock").Str("session_path", options.SessionPath).Msg("")
			return Result{}, err
		}
		defer unlockPath()
	}

	session, err := r.Service.Start(ctx, options)
	if err != nil {
		logger.Error().Err(err).Str("stage", "engine.start").Msg("")
		return Result{}, err
	}
	prompt := r.Prompt
	if r.PromptForWake != nil {
		prompt = r.PromptForWake(wake)
	} else if strings.TrimSpace(wake.Reason) != "" {
		prompt = strings.TrimSpace(prompt) + "\n\nDue work:\n" + strings.TrimSpace(wake.Reason)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	run, err := session.Submit(runCtx, engine.RunRequest{Prompt: prompt})
	if err != nil {
		logger.Error().Err(err).Str("stage", "submit").Msg("")
		return Result{}, err
	}
	text := ""
	if run.Events != nil {
		for event := range run.Events {
			if event.Kind != engine.EventMessageCompleted || event.Message == nil {
				continue
			}
			if event.Message.Role != model.ModelRole {
				continue
			}
			if value := strings.TrimSpace(event.Message.Text()); value != "" {
				text = value
			}
		}
	}
	var result engine.RunResult
	if run.Done != nil {
		result = <-run.Done
	}
	if result.Err != nil {
		logger.Error().Err(result.Err).Str("stage", "done").Msg("")
		return Result{}, result.Err
	}
	if text == "" {
		for i := len(result.State.Messages) - 1; i >= 0; i-- {
			msg := result.State.Messages[i]
			if msg.Role == model.UserRole {
				break
			}
			if msg.Role != model.ModelRole {
				continue
			}
			if value := strings.TrimSpace(msg.Text()); value != "" {
				text = value
				break
			}
		}
	}
	interpreted := Interpret(text)
	logger.Info().Bool("actionable", interpreted.Actionable).Int("text_len", len(strings.TrimSpace(interpreted.Text))).Msg("")
	return interpreted, nil
}

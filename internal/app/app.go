package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"fritz/internal/agent"
	"fritz/internal/auth"
	"fritz/internal/authstore"
	"fritz/internal/brand"
	"fritz/internal/command"
	"fritz/internal/config"
	"fritz/internal/gemini"
	"fritz/internal/logx"
	"fritz/internal/model"
	"fritz/internal/openaicodex"
	"fritz/internal/prompt"
	"fritz/internal/provider"
	"fritz/internal/tool"
)

func Run(ctx context.Context, args []string) error {
	return RunAgent(ctx, args)
}

func RunAgent(ctx context.Context, args []string) error {
	cwd := mustGetwd()
	return runWithProfile(ctx, args, os.Stdin, os.Stdout, func(cfg config.Runtime) model.Client {
		return defaultClientFactory(cwd, cfg)
	}, nil, prompt.ProfileCoding, false)
}

func RunTelegramProcess(ctx context.Context, args []string) error {
	cwd := mustGetwd()
	return runTelegramProcess(ctx, args, os.Stdout, cwd, func(cfg config.Runtime) model.Client {
		return defaultClientFactory(cwd, cfg)
	}, nil)
}

func RunSlackProcess(ctx context.Context, args []string) error {
	cwd := mustGetwd()
	return runSlackProcess(ctx, args, os.Stdout, cwd, func(cfg config.Runtime) model.Client {
		return defaultClientFactory(cwd, cfg)
	}, nil)
}

func defaultClientFactory(cwd string, cfg config.Runtime) model.Client {
	_ = cwd
	switch cfg.Provider {
	case provider.OpenAICodex:
		resolver := auth.NewResolver(newAuthStore())
		return openaicodex.NewClient(func(ctx context.Context) (provider.RequestAuth, error) {
			return resolver.Resolve(ctx, cfg)
		},
			openaicodex.WithEndpoint(cfg.OpenAICodexEndpoint),
			openaicodex.WithModel(cfg.ModelID),
		)
	default:
		return gemini.NewClient(
			cfg.GeminiAPIKey,
			gemini.WithEndpoint(cfg.GeminiEndpoint),
			gemini.WithModel(cfg.ModelID),
		)
	}
}

func run(
	ctx context.Context,
	args []string,
	in io.Reader,
	out io.Writer,
	newClient func(cfg config.Runtime) model.Client,
	registry *tool.Registry,
) error {
	return runWithProfile(ctx, args, in, out, newClient, registry, prompt.ProfileCoding, false)
}

func runWithProfile(
	ctx context.Context,
	args []string,
	in io.Reader,
	out io.Writer,
	newClient func(cfg config.Runtime) model.Client,
	registry *tool.Registry,
	profile prompt.Profile,
	allowTelegram bool,
) error {
	cmd, err := command.Parse(args)
	if err != nil {
		return wrapError("command", err)
	}

	if _, isHelp := cmd.(command.Help); isHelp {
		printAgentUsage(out)
		return nil
	}

	cwd := mustGetwd()

	switch cmd := cmd.(type) {
	case command.Doctor:
		cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
		if err != nil {
			return wrapError("config", err)
		}
		closeLogger, err := configureLogger(cwd, cfg)
		if err != nil {
			return wrapError("config", err)
		}
		defer closeLogger()
		return runDoctor(cwd, out, cfg)
	case command.Run:
		cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
		if err != nil {
			return wrapError("config", err)
		}
		closeLogger, err := configureLogger(cwd, cfg)
		if err != nil {
			return wrapError("config", err)
		}
		defer closeLogger()
		return runAgent(ctx, out, cwd, cmd, cfg, newClient, registry, profile)
	case command.Chat:
		cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
		if err != nil {
			return wrapError("config", err)
		}
		closeLogger, err := configureLogger(cwd, cfg)
		if err != nil {
			return wrapError("config", err)
		}
		defer closeLogger()
		return runChat(ctx, in, out, cwd, cmd, cfg, newClient, registry, profile)
	case command.Serve:
		cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
		if err != nil {
			return wrapError("config", err)
		}
		closeLogger, err := configureLogger(cwd, cfg)
		if err != nil {
			return wrapError("config", err)
		}
		defer closeLogger()
		return runServe(ctx, out, cwd, cmd, cfg, newClient, registry, profile)
	case command.Attach:
		return runAttach(ctx, out, cwd, cmd)
	case command.Telegram:
		if !allowTelegram {
			return wrapError("command", errors.New("use fritz-telegram"))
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
	case command.Slack:
		return wrapError("command", errors.New("use fritz-slack"))
	case command.AuthLogin:
		cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
		if err != nil {
			return wrapError("config", err)
		}
		closeLogger, err := configureLogger(cwd, cfg)
		if err != nil {
			return wrapError("config", err)
		}
		defer closeLogger()
		return runAuthLogin(ctx, in, out, cwd, cfg, cmd)
	case command.AuthLogout:
		cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
		if err != nil {
			return wrapError("config", err)
		}
		closeLogger, err := configureLogger(cwd, cfg)
		if err != nil {
			return wrapError("config", err)
		}
		defer closeLogger()
		return runAuthLogout(out, cwd, cfg, cmd)
	case command.AuthStatus:
		cfg, err := resolveRuntimeConfig(cwd, cmd.Config)
		if err != nil {
			return wrapError("config", err)
		}
		closeLogger, err := configureLogger(cwd, cfg)
		if err != nil {
			return wrapError("config", err)
		}
		defer closeLogger()
		return runAuthStatus(out, cwd, cfg, cmd)
	default:
		return wrapError("command", fmt.Errorf("unsupported command %T", cmd))
	}
}

func hasHelpFlag(args []string) bool {
	if len(args) == 1 && args[0] == "help" {
		return true
	}
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "-h" || arg == "--help" {
			return true
		}
	}
	return false
}

func mustGetwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

func resolveRuntimeConfig(cwd string, flags command.ConfigOptions) (config.Runtime, error) {
	globalFileSource, err := config.LoadFile(config.GlobalConfigPath())
	if err != nil && !os.IsNotExist(err) {
		return config.Runtime{}, err
	}
	fileSource, _, err := config.LoadForDir(cwd, flags.Path)
	if err != nil {
		return config.Runtime{}, err
	}
	return config.Resolve(config.Sources{
		Defaults:   config.DefaultSource(),
		GlobalFile: globalFileSource,
		File:       fileSource,
		Env:        config.LoadEnv(),
		Flags:      configSourceFromCommand(flags),
	}), nil
}

func runDoctor(cwd string, out io.Writer, cfg config.Runtime) error {
	sessionDir, err := config.ResolveSessionDir(cwd, cfg.Session.Dir)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "provider: %s\n", cfg.Provider)
	fmt.Fprintf(out, "endpoint: %s\n", providerEndpoint(cfg))
	fmt.Fprintf(out, "log_file: %s\n", config.ResolveLogFile(cwd, cfg.Log.File))
	fmt.Fprintf(out, "log_level: %s\n", cfg.Log.Level)
	switch cfg.Provider {
	case provider.Gemini:
		if cfg.HasGeminiAPIKey() {
			fmt.Fprintln(out, "GEMINI_API_KEY: set")
		} else {
			fmt.Fprintln(out, "GEMINI_API_KEY: missing")
		}
	case provider.OpenAICodex:
		fmt.Fprintf(out, "auth_base_url: %s\n", cfg.OpenAICodexAuthBaseURL)
		fmt.Fprintf(out, "oauth_client_id: %s\n", cfg.OpenAICodexClientID)
		fmt.Fprintf(out, "oauth_redirect_url: %s\n", cfg.OpenAICodexRedirectURL)
		status := "missing"
		if entry, ok, err := newAuthStore().Get(provider.OpenAICodex); err == nil && ok {
			status = authstore.FormatStatus(entry)
		}
		fmt.Fprintf(out, "openai_codex_auth: %s\n", status)
	default:
		fmt.Fprintln(out, "provider_auth: unknown")
	}
	fmt.Fprintf(out, "model: %s\n", cfg.ModelID)
	fmt.Fprintf(out, "session_dir: %s\n", sessionDir)
	fmt.Fprintf(out, "skills_disabled: %t\n", cfg.Prompt.NoSkills)
	return cfg.Validate()
}

func newService(cwd string, cfg config.Runtime, newClient func(cfg config.Runtime) model.Client, registry *tool.Registry, profile prompt.Profile) *agent.Service {
	return agent.NewServiceWithWorkspaceRegistryAndPromptProfile(cwd, cfg, newClient, func(cfg config.Runtime, workspace tool.WorkspaceConfig) *tool.Registry {
		if registry != nil {
			return registry
		}
		return toolRegistryForWorkspace(cwd, cfg, workspace, profile)
	}, profile)
}

func validateProviderAccess(ctx context.Context, cwd string, cfg config.Runtime) error {
	_ = cwd
	if err := cfg.Validate(); err != nil {
		return err
	}
	_, err := auth.NewResolver(newAuthStore()).Resolve(ctx, cfg)
	return err
}

func configureLogger(cwd string, cfg config.Runtime) (func(), error) {
	path := config.ResolveLogFile(cwd, cfg.Log.File)
	closeFn, err := logx.Configure(logx.Config{
		Path:  path,
		Level: cfg.Log.Level,
	})
	if err != nil {
		return nil, err
	}
	logger := logx.Component("app")
	logger.Info().
		Str("event", "app.logger.configured").
		Str("path", logx.Path()).
		Str("log_level", cfg.Log.Level).
		Msg("")
	return func() {
		_ = closeFn()
	}, nil
}

func configSourceFromCommand(options command.ConfigOptions) config.Source {
	return config.Source{
		Provider:               options.Provider,
		ModelID:                options.ModelID,
		GeminiEndpoint:         options.GeminiEndpoint,
		OpenAICodexEndpoint:    options.OpenAICodexEndpoint,
		OpenAICodexAuthBaseURL: options.OpenAICodexAuthBaseURL,
		OpenAICodexClientID:    options.OpenAICodexClientID,
		OpenAICodexOriginator:  options.OpenAICodexOriginator,
		OpenAICodexRedirectURL: options.OpenAICodexRedirectURL,
		Telegram: config.TelegramConfigSource{
			BotToken:       options.TelegramBotToken,
			Endpoint:       options.TelegramEndpoint,
			PollTimeout:    options.TelegramPollTimeout,
			PairingToken:   options.TelegramPairingToken,
			AllowedUsers:   append([]string(nil), options.TelegramAllowedUsers...),
			TrainingDBPath: options.TelegramTrainingDBPath,
		},
		Slack: config.SlackConfigSource{
			BotToken:        options.SlackBotToken,
			AppToken:        options.SlackAppToken,
			Endpoint:        options.SlackEndpoint,
			AllowedUsers:    append([]string(nil), options.SlackAllowedUsers...),
			AllowedChannels: append([]string(nil), options.SlackAllowedChannels...),
			Assistant:       options.SlackAssistantEnabled,
		},
		Heartbeat: config.HeartbeatConfigSource{
			Enabled:  options.HeartbeatEnabled,
			Interval: options.HeartbeatInterval,
		},
		Log: config.LogConfigSource{
			File:  options.LogFile,
			Level: options.LogLevel,
		},
		Chat: config.ChatConfigSource{
			ShowHelpOnStart: options.ChatHelp,
		},
		Session: config.SessionConfigSource{
			Dir:                    options.SessionDir,
			AutoCompact:            options.AutoCompact,
			CompactThresholdTurns:  options.CompactThresholdTurns,
			CompactKeepTurns:       options.CompactKeepTurns,
			CompactThresholdTokens: options.CompactThresholdTokens,
			CompactTargetTokens:    options.CompactTargetTokens,
		},
		Prompt: config.PromptConfigSource{
			NoSkills:   options.NoSkills,
			SkillPaths: append([]string(nil), options.SkillPaths...),
		},
		Runtime: config.RuntimeConfigSource{
			CommandTimeout: options.CommandTimeout,
		},
	}
}

func providerEndpoint(cfg config.Runtime) string {
	switch cfg.Provider {
	case provider.OpenAICodex:
		return cfg.OpenAICodexEndpoint
	default:
		return cfg.GeminiEndpoint
	}
}

func printAgentUsage(out io.Writer) {
	fmt.Fprintln(out, brand.CLIName)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "usage:")
	fmt.Fprintf(out, "  %s help\n", brand.CLIName)
	fmt.Fprintf(out, "  %s doctor\n", brand.CLIName)
	fmt.Fprintf(out, "  %s run <prompt>\n", brand.CLIName)
	fmt.Fprintf(out, "  %s chat\n", brand.CLIName)
	fmt.Fprintf(out, "  %s serve\n", brand.CLIName)
	fmt.Fprintf(out, "  %s attach [run-id]\n", brand.CLIName)
	fmt.Fprintf(out, "  %s auth login <provider>\n", brand.CLIName)
	fmt.Fprintf(out, "  %s auth logout <provider>\n", brand.CLIName)
	fmt.Fprintf(out, "  %s auth status [provider]\n", brand.CLIName)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "examples:")
	fmt.Fprintf(out, "  %s run %q\n", brand.CLIName, "summarize README.md")
	fmt.Fprintf(out, "  %s run %q\n", brand.CLIName, "/skill:task-pack-create add tickets")
	fmt.Fprintf(out, "  %s --continue chat\n", brand.CLIName)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "config flags:")
	fmt.Fprintln(out, "  --config <path>")
	fmt.Fprintln(out, "  --provider <name>")
	fmt.Fprintln(out, "  --model <id>")
	fmt.Fprintln(out, "  --gemini-endpoint <url>")
	fmt.Fprintln(out, "  --openai-codex-endpoint <url>")
	fmt.Fprintln(out, "  --openai-codex-auth-base-url <url>")
	fmt.Fprintln(out, "  --openai-codex-client-id <id>")
	fmt.Fprintln(out, "  --openai-codex-originator <value>")
	fmt.Fprintln(out, "  --openai-codex-redirect-url <url>")
	fmt.Fprintln(out, "  --log-file <path>")
	fmt.Fprintln(out, "  --log-level <level>")
	fmt.Fprintln(out, "  --server <url>")
	fmt.Fprintln(out, "  --observe-socket <path>")
	fmt.Fprintln(out, "  --gateway-session <key>")
	fmt.Fprintln(out, "  --listen <addr>")
	fmt.Fprintln(out, "  --session-dir <path>")
	fmt.Fprintln(out, "  --chat-help=<bool>")
	fmt.Fprintln(out, "  --auto-compact=<bool>")
	fmt.Fprintln(out, "  --compact-threshold <n>")
	fmt.Fprintln(out, "  --compact-keep <n>")
	fmt.Fprintln(out, "  --command-timeout <duration>")
	fmt.Fprintln(out, "  --skill <path>")
	fmt.Fprintln(out, "  --no-skills")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "session flags:")
	fmt.Fprintln(out, "  --continue, -c")
	fmt.Fprintln(out, "  --session <path>")
	fmt.Fprintln(out, "  --fork <path>")
	fmt.Fprintln(out, "  --new-session")
	fmt.Fprintln(out, "  --no-session")
}

func printGatewayUsage(out io.Writer) {
	fmt.Fprintln(out, "fritz-telegram")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "usage:")
	fmt.Fprintln(out, "  fritz-telegram [--poll-once]")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "config flags:")
	fmt.Fprintln(out, "  --telegram-bot-token <token>")
	fmt.Fprintln(out, "  --telegram-endpoint <url>")
	fmt.Fprintln(out, "  --telegram-poll-timeout <duration>")
	fmt.Fprintln(out, "  --telegram-pairing-token <token>")
	fmt.Fprintln(out, "  --telegram-allow-user <id>")
	fmt.Fprintln(out, "  --telegram-training-db <path>")
	fmt.Fprintln(out, "  --heartbeat=<bool>")
	fmt.Fprintln(out, "  --heartbeat-interval <duration>")
	fmt.Fprintln(out, "  --log-file <path>")
	fmt.Fprintln(out, "  --log-level <level>")
	fmt.Fprintln(out, "  --observe-socket <path>")
	fmt.Fprintln(out, "  --gateway-session <key>")
	fmt.Fprintln(out, "  --provider <name>")
	fmt.Fprintln(out, "  --model <id>")
	fmt.Fprintln(out, "  --gemini-endpoint <url>")
	fmt.Fprintln(out, "  --openai-codex-endpoint <url>")
	fmt.Fprintln(out, "  --openai-codex-auth-base-url <url>")
	fmt.Fprintln(out, "  --openai-codex-client-id <id>")
	fmt.Fprintln(out, "  --openai-codex-originator <value>")
	fmt.Fprintln(out, "  --openai-codex-redirect-url <url>")
}

func printSlackUsage(out io.Writer) {
	fmt.Fprintln(out, "fritz-slack")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "usage:")
	fmt.Fprintln(out, "  fritz-slack")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "config flags:")
	fmt.Fprintln(out, "  --slack-bot-token <token>")
	fmt.Fprintln(out, "  --slack-app-token <token>")
	fmt.Fprintln(out, "  --slack-endpoint <url>")
	fmt.Fprintln(out, "  --slack-allow-user <id>")
	fmt.Fprintln(out, "  --slack-allow-channel <id>")
	fmt.Fprintln(out, "  --slack-assistant=<bool>")
	fmt.Fprintln(out, "  --heartbeat=<bool>")
	fmt.Fprintln(out, "  --heartbeat-interval <duration>")
	fmt.Fprintln(out, "  --log-file <path>")
	fmt.Fprintln(out, "  --log-level <level>")
	fmt.Fprintln(out, "  --observe-socket <path>")
	fmt.Fprintln(out, "  --provider <name>")
	fmt.Fprintln(out, "  --model <id>")
	fmt.Fprintln(out, "  --gemini-endpoint <url>")
	fmt.Fprintln(out, "  --openai-codex-endpoint <url>")
	fmt.Fprintln(out, "  --openai-codex-auth-base-url <url>")
	fmt.Fprintln(out, "  --openai-codex-client-id <id>")
	fmt.Fprintln(out, "  --openai-codex-originator <value>")
	fmt.Fprintln(out, "  --openai-codex-redirect-url <url>")
}

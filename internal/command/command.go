package command

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fritz/internal/brand"
)

type Command interface {
	isCommand()
}

type SessionOptions struct {
	Continue   bool
	Session    string
	Fork       string
	NoSession  bool
	NewSession bool
}

type ConfigOptions struct {
	Path                   string
	Provider               string
	ModelID                string
	GeminiEndpoint         string
	OpenAICodexEndpoint    string
	OpenAICodexAuthBaseURL string
	OpenAICodexClientID    string
	OpenAICodexOriginator  string
	OpenAICodexRedirectURL string
	TelegramBotToken       string
	TelegramEndpoint       string
	TelegramPollTimeout    *time.Duration
	TelegramPairingToken   string
	TelegramAllowedUsers   []string
	TelegramTrainingDBPath string
	SlackBotToken          string
	SlackAppToken          string
	SlackEndpoint          string
	SlackAllowedUsers      []string
	SlackAllowedChannels   []string
	SlackAssistantEnabled  *bool
	HeartbeatEnabled       *bool
	HeartbeatInterval      *time.Duration
	LogFile                string
	LogLevel               string
	ServerURL              string
	ObserveSocket          string
	GatewaySession         string
	ListenAddr             string
	SessionDir             string
	ChatHelp               *bool
	AutoCompact            *bool
	CompactThresholdTurns  *int
	CompactKeepTurns       *int
	CompactThresholdTokens *int
	CompactTargetTokens    *int
	CommandTimeout         *time.Duration
	SkillPaths             []string
	NoSkills               *bool
}

type Help struct {
	Config ConfigOptions
}

func (Help) isCommand() {}

type Doctor struct {
	Config ConfigOptions
}

func (Doctor) isCommand() {}

type Run struct {
	Prompt  string
	Session SessionOptions
	Config  ConfigOptions
}

func (Run) isCommand() {}

type Chat struct {
	Session SessionOptions
	Config  ConfigOptions
}

func (Chat) isCommand() {}

type Serve struct {
	Config ConfigOptions
}

func (Serve) isCommand() {}

type Attach struct {
	RunID  string
	Config ConfigOptions
}

func (Attach) isCommand() {}

type Telegram struct {
	PollOnce bool
	Config   ConfigOptions
}

func (Telegram) isCommand() {}

type Slack struct {
	Config ConfigOptions
}

func (Slack) isCommand() {}

type AuthLogin struct {
	Provider string
	Config   ConfigOptions
}

func (AuthLogin) isCommand() {}

type AuthLogout struct {
	Provider string
	Config   ConfigOptions
}

func (AuthLogout) isCommand() {}

type AuthStatus struct {
	Provider string
	Config   ConfigOptions
}

func (AuthStatus) isCommand() {}

type parseScope struct {
	subcommand            string
	allowSession          bool
	allowPollOnce         bool
	allowHelp             bool
	earlyHelp             bool
	stopAtFirstPositional bool
	unknownArgErr         func(arg string) error
}

type optionState struct {
	session          SessionOptions
	cfg              ConfigOptions
	pollOnce         bool
	help             bool
	firstSessionFlag string
}

func Parse(args []string) (Command, error) {
	if len(args) == 0 {
		return Chat{}, nil
	}

	var state optionState
	remaining, sawDoubleDash, err := scanOptions(args, parseScope{
		allowSession:          true,
		allowHelp:             true,
		earlyHelp:             true,
		stopAtFirstPositional: true,
	}, &state)
	if err != nil {
		return nil, err
	}
	if state.help {
		return Help{Config: state.cfg}, nil
	}
	if len(remaining) == 0 {
		return Chat{Session: state.session, Config: state.cfg}, nil
	}

	subcmd := remaining[0]
	subArgs := remaining[1:]

	switch subcmd {
	case "help":
		if state.firstSessionFlag != "" {
			return nil, fmt.Errorf("flag %s is not supported by help", state.firstSessionFlag)
		}
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand: "help",
			allowHelp:  true,
			earlyHelp:  true,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		if len(pos) > 0 {
			return nil, fmt.Errorf("unexpected help arg %q", pos[0])
		}
		return Help{Config: state.cfg}, nil

	case "doctor":
		if state.firstSessionFlag != "" {
			return nil, fmt.Errorf("flag %s is not supported by doctor", state.firstSessionFlag)
		}
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand: "doctor",
			allowHelp:  true,
			earlyHelp:  true,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		if len(pos) > 0 {
			return nil, fmt.Errorf("unexpected doctor arg %q", pos[0])
		}
		return Doctor{Config: state.cfg}, nil

	case "chat":
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand:   "chat",
			allowSession: true,
			allowHelp:    true,
			earlyHelp:    true,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		if len(pos) > 0 {
			return nil, fmt.Errorf("unexpected chat arg %q", pos[0])
		}
		return Chat{Session: state.session, Config: state.cfg}, nil

	case "serve":
		if state.firstSessionFlag != "" {
			return nil, fmt.Errorf("flag %s is not supported by serve", state.firstSessionFlag)
		}
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand: "serve",
			allowHelp:  true,
			earlyHelp:  true,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		if len(pos) > 0 {
			return nil, fmt.Errorf("unexpected serve arg %q", pos[0])
		}
		return Serve{Config: state.cfg}, nil

	case "attach":
		if state.firstSessionFlag != "" {
			return nil, fmt.Errorf("flag %s is not supported by attach", state.firstSessionFlag)
		}
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand: "attach",
			allowHelp:  true,
			earlyHelp:  true,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		runID := ""
		if len(pos) > 0 {
			runID = strings.TrimSpace(pos[0])
		}
		if len(pos) > 1 {
			return nil, fmt.Errorf("unexpected attach arg %q", pos[1])
		}
		return Attach{RunID: runID, Config: state.cfg}, nil

	case "telegram":
		if state.firstSessionFlag != "" {
			return nil, fmt.Errorf("flag %s is not supported by telegram", state.firstSessionFlag)
		}
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand:    "telegram",
			allowPollOnce: true,
			allowHelp:     true,
			earlyHelp:     true,
			unknownArgErr: unknownTelegramArg,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		if len(pos) > 0 {
			return nil, unknownTelegramArg(pos[0])
		}
		return Telegram{PollOnce: state.pollOnce, Config: state.cfg}, nil

	case "auth":
		if state.firstSessionFlag != "" {
			return nil, fmt.Errorf("flag %s is not supported by auth", state.firstSessionFlag)
		}
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand: "auth",
			allowHelp:  true,
			earlyHelp:  true,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		return parseAuthArgs(state.cfg, pos)

	case "run":
		pos, err := parseSubcommandOptions(subArgs, sawDoubleDash, parseScope{
			subcommand:            "run",
			allowSession:          true,
			allowHelp:             true,
			earlyHelp:             true,
			stopAtFirstPositional: true,
		}, &state)
		if err != nil {
			return nil, err
		}
		if state.help {
			return Help{Config: state.cfg}, nil
		}
		prompt := strings.TrimSpace(strings.Join(pos, " "))
		if prompt == "" {
			return nil, errors.New("missing prompt")
		}
		if prompt == "chat" {
			return nil, fmt.Errorf(`use "%s chat" for interactive mode`, brand.CLIName)
		}
		return Run{Prompt: prompt, Session: state.session, Config: state.cfg}, nil

	default:
		return nil, fmt.Errorf("unknown command %q", subcmd)
	}
}

func ParseTelegramProcess(args []string) (Telegram, error) {
	var state optionState
	pos, _, err := scanOptions(args, parseScope{
		subcommand:    "telegram",
		allowPollOnce: true,
		unknownArgErr: unknownTelegramArg,
	}, &state)
	if err != nil {
		return Telegram{}, err
	}
	if len(pos) > 0 {
		return Telegram{}, unknownTelegramArg(pos[0])
	}
	return Telegram{PollOnce: state.pollOnce, Config: state.cfg}, nil
}

func ParseSlackProcess(args []string) (Slack, error) {
	var state optionState
	pos, _, err := scanOptions(args, parseScope{
		subcommand:    "slack",
		unknownArgErr: unknownSlackArg,
	}, &state)
	if err != nil {
		return Slack{}, err
	}
	if len(pos) > 0 {
		return Slack{}, unknownSlackArg(pos[0])
	}
	return Slack{Config: state.cfg}, nil
}

func parseSubcommandOptions(args []string, sawDoubleDash bool, scope parseScope, state *optionState) ([]string, error) {
	if sawDoubleDash {
		return append([]string(nil), args...), nil
	}
	pos, _, err := scanOptions(args, scope, state)
	return pos, err
}

func parseAuthArgs(cfg ConfigOptions, args []string) (Command, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf(`missing auth subcommand; use "%s auth login <provider>", "%s auth logout <provider>", or "%s auth status [provider]"`, brand.CLIName, brand.CLIName, brand.CLIName)
	}
	switch args[0] {
	case "login":
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			return nil, errors.New("missing auth provider")
		}
		if len(args) > 2 {
			return nil, fmt.Errorf("unexpected auth login arg %q", args[2])
		}
		return AuthLogin{Provider: strings.TrimSpace(args[1]), Config: cfg}, nil
	case "logout":
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			return nil, errors.New("missing auth provider")
		}
		if len(args) > 2 {
			return nil, fmt.Errorf("unexpected auth logout arg %q", args[2])
		}
		return AuthLogout{Provider: strings.TrimSpace(args[1]), Config: cfg}, nil
	case "status":
		if len(args) > 2 {
			return nil, fmt.Errorf("unexpected auth status arg %q", args[2])
		}
		if len(args) == 2 {
			return AuthStatus{Provider: strings.TrimSpace(args[1]), Config: cfg}, nil
		}
		return AuthStatus{Config: cfg}, nil
	default:
		return nil, fmt.Errorf("unknown auth subcommand %q", args[0])
	}
}

func scanOptions(args []string, scope parseScope, state *optionState) ([]string, bool, error) {
	positionals := make([]string, 0, len(args))
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			return positionals, true, nil
		}
		if isFlagToken(arg) {
			next, handled, err := consumeOption(args, i, scope, state)
			if err != nil {
				return nil, false, err
			}
			if handled {
				if state.help && scope.earlyHelp {
					return nil, false, nil
				}
				i = next
				continue
			}
			if scope.unknownArgErr != nil {
				return nil, false, scope.unknownArgErr(arg)
			}
			name, _, _ := strings.Cut(arg, "=")
			return nil, false, fmt.Errorf("unknown flag %q", name)
		}
		if scope.stopAtFirstPositional {
			positionals = append(positionals, args[i:]...)
			return positionals, false, nil
		}
		positionals = append(positionals, arg)
		i++
	}
	return positionals, false, nil
}

func consumeOption(args []string, i int, scope parseScope, state *optionState) (int, bool, error) {
	arg := args[i]
	if arg == "-h" || arg == "--help" {
		if !scope.allowHelp {
			return i, false, nil
		}
		state.help = true
		return i + 1, true, nil
	}

	name, eqVal, hasEq := strings.Cut(arg, "=")

	readString := func(missingMsg string) (string, int, error) {
		if hasEq {
			return eqVal, i + 1, nil
		}
		if i+1 >= len(args) {
			return "", i, errors.New(missingMsg)
		}
		return args[i+1], i + 2, nil
	}

	readBool := func() (bool, int, error) {
		if !hasEq {
			return true, i + 1, nil
		}
		v, err := parseBoolValue(name, eqVal)
		if err != nil {
			return false, i, err
		}
		return v, i + 1, nil
	}

	readInt := func(missingMsg string) (int, int, error) {
		raw, next, err := readString(missingMsg)
		if err != nil {
			return 0, i, err
		}
		v, err := strconv.Atoi(raw)
		if err != nil {
			return 0, i, fmt.Errorf("invalid int for %s: %q", name, raw)
		}
		return v, next, nil
	}

	readDuration := func(missingMsg string) (time.Duration, int, error) {
		raw, next, err := readString(missingMsg)
		if err != nil {
			return 0, i, err
		}
		v, err := time.ParseDuration(raw)
		if err != nil {
			return 0, i, fmt.Errorf("invalid duration for %s: %q", name, raw)
		}
		return v, next, nil
	}

	unsupportedForScope := func() error {
		if scope.unknownArgErr != nil {
			return scope.unknownArgErr(arg)
		}
		if scope.subcommand != "" {
			return fmt.Errorf("flag %s is not supported by %s", name, scope.subcommand)
		}
		return fmt.Errorf("unknown flag %q", name)
	}

	switch name {
	case "--continue", "-c":
		if !scope.allowSession {
			return i, false, unsupportedForScope()
		}
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		if state.firstSessionFlag == "" {
			state.firstSessionFlag = name
		}
		state.session.Continue = v
		return next, true, nil
	case "--session":
		if !scope.allowSession {
			return i, false, unsupportedForScope()
		}
		v, next, err := readString("missing session path")
		if err != nil {
			return i, false, err
		}
		if state.firstSessionFlag == "" {
			state.firstSessionFlag = name
		}
		state.session.Session = v
		return next, true, nil
	case "--fork":
		if !scope.allowSession {
			return i, false, unsupportedForScope()
		}
		v, next, err := readString("missing fork path")
		if err != nil {
			return i, false, err
		}
		if state.firstSessionFlag == "" {
			state.firstSessionFlag = name
		}
		state.session.Fork = v
		return next, true, nil
	case "--no-session":
		if !scope.allowSession {
			return i, false, unsupportedForScope()
		}
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		if state.firstSessionFlag == "" {
			state.firstSessionFlag = name
		}
		state.session.NoSession = v
		return next, true, nil
	case "--new-session":
		if !scope.allowSession {
			return i, false, unsupportedForScope()
		}
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		if state.firstSessionFlag == "" {
			state.firstSessionFlag = name
		}
		state.session.NewSession = v
		return next, true, nil

	case "--poll-once":
		if !scope.allowPollOnce {
			return i, false, unsupportedForScope()
		}
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		state.pollOnce = v
		return next, true, nil

	case "--config":
		v, next, err := readString("missing config path")
		if err != nil {
			return i, false, err
		}
		state.cfg.Path = v
		return next, true, nil
	case "--model":
		v, next, err := readString("missing model id")
		if err != nil {
			return i, false, err
		}
		state.cfg.ModelID = v
		return next, true, nil
	case "--provider":
		v, next, err := readString("missing provider")
		if err != nil {
			return i, false, err
		}
		state.cfg.Provider = v
		return next, true, nil
	case "--gemini-endpoint":
		v, next, err := readString("missing gemini endpoint")
		if err != nil {
			return i, false, err
		}
		state.cfg.GeminiEndpoint = v
		return next, true, nil
	case "--openai-codex-endpoint":
		v, next, err := readString("missing openai codex endpoint")
		if err != nil {
			return i, false, err
		}
		state.cfg.OpenAICodexEndpoint = v
		return next, true, nil
	case "--openai-codex-auth-base-url":
		v, next, err := readString("missing openai codex auth base url")
		if err != nil {
			return i, false, err
		}
		state.cfg.OpenAICodexAuthBaseURL = v
		return next, true, nil
	case "--openai-codex-client-id":
		v, next, err := readString("missing openai codex client id")
		if err != nil {
			return i, false, err
		}
		state.cfg.OpenAICodexClientID = v
		return next, true, nil
	case "--openai-codex-originator":
		v, next, err := readString("missing openai codex originator")
		if err != nil {
			return i, false, err
		}
		state.cfg.OpenAICodexOriginator = v
		return next, true, nil
	case "--openai-codex-redirect-url":
		v, next, err := readString("missing openai codex redirect url")
		if err != nil {
			return i, false, err
		}
		state.cfg.OpenAICodexRedirectURL = v
		return next, true, nil
	case "--telegram-bot-token":
		v, next, err := readString("missing telegram bot token")
		if err != nil {
			return i, false, err
		}
		state.cfg.TelegramBotToken = v
		return next, true, nil
	case "--telegram-endpoint":
		v, next, err := readString("missing telegram endpoint")
		if err != nil {
			return i, false, err
		}
		state.cfg.TelegramEndpoint = v
		return next, true, nil
	case "--telegram-poll-timeout":
		v, next, err := readDuration("missing telegram poll timeout")
		if err != nil {
			return i, false, err
		}
		state.cfg.TelegramPollTimeout = &v
		return next, true, nil
	case "--telegram-pairing-token":
		v, next, err := readString("missing telegram pairing token")
		if err != nil {
			return i, false, err
		}
		state.cfg.TelegramPairingToken = v
		return next, true, nil
	case "--telegram-allow-user":
		v, next, err := readString("missing telegram allow user")
		if err != nil {
			return i, false, err
		}
		state.cfg.TelegramAllowedUsers = append(state.cfg.TelegramAllowedUsers, v)
		return next, true, nil
	case "--telegram-training-db":
		v, next, err := readString("missing telegram training database path")
		if err != nil {
			return i, false, err
		}
		state.cfg.TelegramTrainingDBPath = v
		return next, true, nil
	case "--slack-bot-token":
		v, next, err := readString("missing slack bot token")
		if err != nil {
			return i, false, err
		}
		state.cfg.SlackBotToken = v
		return next, true, nil
	case "--slack-app-token":
		v, next, err := readString("missing slack app token")
		if err != nil {
			return i, false, err
		}
		state.cfg.SlackAppToken = v
		return next, true, nil
	case "--slack-endpoint":
		v, next, err := readString("missing slack endpoint")
		if err != nil {
			return i, false, err
		}
		state.cfg.SlackEndpoint = v
		return next, true, nil
	case "--slack-allow-user":
		v, next, err := readString("missing slack allow user")
		if err != nil {
			return i, false, err
		}
		state.cfg.SlackAllowedUsers = append(state.cfg.SlackAllowedUsers, v)
		return next, true, nil
	case "--slack-allow-channel":
		v, next, err := readString("missing slack allow channel")
		if err != nil {
			return i, false, err
		}
		state.cfg.SlackAllowedChannels = append(state.cfg.SlackAllowedChannels, v)
		return next, true, nil
	case "--heartbeat-interval":
		v, next, err := readDuration("missing heartbeat interval")
		if err != nil {
			return i, false, err
		}
		state.cfg.HeartbeatInterval = &v
		return next, true, nil
	case "--log-file":
		v, next, err := readString("missing log file")
		if err != nil {
			return i, false, err
		}
		state.cfg.LogFile = v
		return next, true, nil
	case "--log-level":
		v, next, err := readString("missing log level")
		if err != nil {
			return i, false, err
		}
		state.cfg.LogLevel = v
		return next, true, nil
	case "--server":
		v, next, err := readString("missing server url")
		if err != nil {
			return i, false, err
		}
		state.cfg.ServerURL = v
		return next, true, nil
	case "--observe-socket":
		v, next, err := readString("missing observe socket")
		if err != nil {
			return i, false, err
		}
		state.cfg.ObserveSocket = v
		return next, true, nil
	case "--gateway-session":
		v, next, err := readString("missing gateway session")
		if err != nil {
			return i, false, err
		}
		state.cfg.GatewaySession = v
		return next, true, nil
	case "--listen":
		v, next, err := readString("missing listen address")
		if err != nil {
			return i, false, err
		}
		state.cfg.ListenAddr = v
		return next, true, nil
	case "--session-dir":
		v, next, err := readString("missing session dir")
		if err != nil {
			return i, false, err
		}
		state.cfg.SessionDir = v
		return next, true, nil
	case "--compact-threshold":
		v, next, err := readInt("missing compact threshold")
		if err != nil {
			return i, false, err
		}
		state.cfg.CompactThresholdTurns = &v
		return next, true, nil
	case "--compact-keep":
		v, next, err := readInt("missing compact keep")
		if err != nil {
			return i, false, err
		}
		state.cfg.CompactKeepTurns = &v
		return next, true, nil
	case "--compact-threshold-tokens":
		v, next, err := readInt("missing compact threshold tokens")
		if err != nil {
			return i, false, err
		}
		state.cfg.CompactThresholdTokens = &v
		return next, true, nil
	case "--compact-target-tokens":
		v, next, err := readInt("missing compact target tokens")
		if err != nil {
			return i, false, err
		}
		state.cfg.CompactTargetTokens = &v
		return next, true, nil
	case "--command-timeout":
		v, next, err := readDuration("missing command timeout")
		if err != nil {
			return i, false, err
		}
		state.cfg.CommandTimeout = &v
		return next, true, nil
	case "--skill":
		v, next, err := readString("missing skill path")
		if err != nil {
			return i, false, err
		}
		state.cfg.SkillPaths = append(state.cfg.SkillPaths, v)
		return next, true, nil
	case "--no-skills":
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		state.cfg.NoSkills = &v
		return next, true, nil
	case "--chat-help":
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		state.cfg.ChatHelp = &v
		return next, true, nil
	case "--auto-compact":
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		state.cfg.AutoCompact = &v
		return next, true, nil
	case "--heartbeat":
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		state.cfg.HeartbeatEnabled = &v
		return next, true, nil
	case "--slack-assistant":
		v, next, err := readBool()
		if err != nil {
			return i, false, err
		}
		state.cfg.SlackAssistantEnabled = &v
		return next, true, nil
	default:
		return i, false, nil
	}
}

func isFlagToken(arg string) bool {
	return len(arg) > 1 && strings.HasPrefix(arg, "-")
}

func parseBoolValue(name string, raw string) (bool, error) {
	switch raw {
	case "1", "true", "TRUE", "yes":
		return true, nil
	case "0", "false", "FALSE", "no":
		return false, nil
	default:
		return false, fmt.Errorf("invalid bool for %s: %q", name, raw)
	}
}

func unknownTelegramArg(arg string) error {
	return fmt.Errorf("unknown telegram arg %q", arg)
}

func unknownSlackArg(arg string) error {
	return fmt.Errorf("unknown slack arg %q", arg)
}

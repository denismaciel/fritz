package ingress

import (
	"path/filepath"
	"strings"

	"fritz/internal/config"
)

const CurrentStoreVersion = 1

type StatePaths struct {
	Root string

	MetaPath string

	RoutingDir            string
	RoutingSessionMapPath string

	TelegramDir           string
	TelegramOffsetPath    string
	TelegramAllowlistPath string
	TelegramPairingPath   string

	SlackDir              string
	SlackAllowlistPath    string
	SlackEventStatePath   string
	SlackContextStatePath string

	BindingsDir         string
	BindingsCurrentPath string

	HeartbeatDir       string
	HeartbeatStatePath string

	ReminderDir  string
	ReminderPath string

	legacyStatePath string
}

func ResolveStatePaths(cwd string, cfg config.Runtime) StatePaths {
	sessionDir := strings.TrimSpace(cfg.Session.Dir)
	root := config.DefaultWorkspaceGatewayRoot(cwd)
	if sessionDir != "" {
		if !filepath.IsAbs(sessionDir) {
			sessionDir = filepath.Join(cwd, sessionDir)
		}
		root = filepath.Join(filepath.Dir(filepath.Clean(sessionDir)), "gateway")
	}
	routingDir := filepath.Join(root, "routing")
	telegramDir := filepath.Join(root, "telegram")
	slackDir := filepath.Join(root, "slack")
	bindingsDir := filepath.Join(root, "bindings")
	heartbeatDir := filepath.Join(root, "heartbeat")
	reminderDir := filepath.Join(root, "reminders")
	return StatePaths{
		Root: root,

		MetaPath: filepath.Join(root, "meta.json"),

		RoutingDir:            routingDir,
		RoutingSessionMapPath: filepath.Join(routingDir, "session-map.json"),

		TelegramDir:           telegramDir,
		TelegramOffsetPath:    filepath.Join(telegramDir, "offset.json"),
		TelegramAllowlistPath: filepath.Join(telegramDir, "allowlist.json"),
		TelegramPairingPath:   filepath.Join(telegramDir, "pairing.json"),

		SlackDir:              slackDir,
		SlackAllowlistPath:    filepath.Join(slackDir, "allowlist.json"),
		SlackEventStatePath:   filepath.Join(slackDir, "events.json"),
		SlackContextStatePath: filepath.Join(slackDir, "context.json"),

		BindingsDir:         bindingsDir,
		BindingsCurrentPath: filepath.Join(bindingsDir, "current.json"),

		HeartbeatDir:       heartbeatDir,
		HeartbeatStatePath: filepath.Join(heartbeatDir, "state.json"),

		ReminderDir:  reminderDir,
		ReminderPath: filepath.Join(reminderDir, "reminders.json"),

		legacyStatePath: filepath.Join(root, "state.json"),
	}
}

func ResolveReminderPath(cwd string, cfg config.Runtime) string {
	return ResolveStatePaths(cwd, cfg).ReminderPath
}

func (p StatePaths) HeartbeatStatePathForChannel(channel string) string {
	ch := strings.ToLower(strings.TrimSpace(channel))
	if ch == "" {
		return p.HeartbeatStatePath
	}
	ch = strings.ReplaceAll(ch, "/", "_")
	ch = strings.ReplaceAll(ch, "\\", "_")
	ch = strings.ReplaceAll(ch, ":", "_")
	return filepath.Join(p.HeartbeatDir, "state-"+ch+".json")
}

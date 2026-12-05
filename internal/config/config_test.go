package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"fritz/internal/provider"
)

func TestResolveMergesSources(t *testing.T) {
	runtime := Resolve(Sources{
		Defaults:           DefaultSource(),
		TrustProjectConfig: true,
		File: Source{
			Provider:               "gemini",
			ModelID:                "file-model",
			GeminiEmbeddingModelID: "file-embedding-model",
			Log: LogConfigSource{
				File:  "file-log.jsonl",
				Level: "warn",
			},
			Telegram: TelegramConfigSource{
				Endpoint: "https://telegram.file.test",
			},
			Heartbeat: HeartbeatConfigSource{
				Enabled: boolPtr(true),
			},
			Chat: ChatConfigSource{
				ShowHelpOnStart: boolPtr(false),
			},
			Prompt: PromptConfigSource{
				SkillPaths: []string{"/file-skill"},
			},
		},
		Env: Source{
			Provider:                 "gemini",
			GeminiAPIKey:             "env-key",
			GeminiEmbeddingDimension: intPtr(256),
			Log: LogConfigSource{
				File: "env-log.jsonl",
			},
			Telegram: TelegramConfigSource{
				BotToken: "env-bot-token",
			},
			Session: SessionConfigSource{
				Dir:                    "/tmp/sessions",
				CompactThresholdTokens: intPtr(9000),
			},
			Prompt: PromptConfigSource{
				SkillPaths: []string{"/env-skill"},
			},
		},
		Flags: Source{
			Provider: "openai-codex",
			ModelID:  "flag-model",
			Log: LogConfigSource{
				Level: "debug",
			},
			OpenAICodexEndpoint:    "https://chatgpt.flag.test/backend-api",
			OpenAICodexAuthBaseURL: "https://auth.flag.test",
			OpenAICodexClientID:    "client-flag",
			OpenAICodexOriginator:  "fritz-test",
			OpenAICodexRedirectURL: "http://localhost:2455/auth/callback",
			Telegram: TelegramConfigSource{
				PairingToken:   "flag-pair",
				AllowedUsers:   []string{"7", "8"},
				TrainingDBPath: "/tmp/training.db",
			},
			Heartbeat: HeartbeatConfigSource{
				Interval: durationPtr(2 * time.Minute),
			},
			Runtime: RuntimeConfigSource{
				CommandTimeout: durationPtr(5 * time.Second),
			},
			Prompt: PromptConfigSource{
				NoSkills:   boolPtr(true),
				SkillPaths: []string{"/flag-skill"},
			},
			Session: SessionConfigSource{
				CompactTargetTokens: intPtr(3000),
			},
		},
	})

	if runtime.Provider != "openai-codex" {
		t.Fatalf("Provider = %q", runtime.Provider)
	}
	if runtime.GeminiAPIKey != "env-key" {
		t.Fatalf("GeminiAPIKey = %q", runtime.GeminiAPIKey)
	}
	if runtime.ModelID != "flag-model" {
		t.Fatalf("ModelID = %q", runtime.ModelID)
	}
	if runtime.GeminiEmbeddingModelID != "file-embedding-model" {
		t.Fatalf("GeminiEmbeddingModelID = %q", runtime.GeminiEmbeddingModelID)
	}
	if runtime.GeminiEmbeddingDimension != 256 {
		t.Fatalf("GeminiEmbeddingDimension = %d", runtime.GeminiEmbeddingDimension)
	}
	if runtime.Telegram.BotToken != "env-bot-token" {
		t.Fatalf("Telegram.BotToken = %q", runtime.Telegram.BotToken)
	}
	if runtime.Telegram.Endpoint != "https://telegram.file.test" {
		t.Fatalf("Telegram.Endpoint = %q", runtime.Telegram.Endpoint)
	}
	if runtime.Log.File != "env-log.jsonl" || runtime.Log.Level != "debug" {
		t.Fatalf("Log = %#v", runtime.Log)
	}
	if runtime.Telegram.PairingToken != "flag-pair" {
		t.Fatalf("Telegram.PairingToken = %q", runtime.Telegram.PairingToken)
	}
	if !reflect.DeepEqual(runtime.Telegram.AllowedUsers, []string{"7", "8"}) {
		t.Fatalf("Telegram.AllowedUsers = %#v", runtime.Telegram.AllowedUsers)
	}
	if runtime.Telegram.TrainingDBPath != "/tmp/training.db" {
		t.Fatalf("Telegram.TrainingDBPath = %q", runtime.Telegram.TrainingDBPath)
	}
	if !runtime.Heartbeat.Enabled || runtime.Heartbeat.Interval != 2*time.Minute {
		t.Fatalf("Heartbeat = %#v", runtime.Heartbeat)
	}
	if runtime.Chat.ShowHelpOnStart {
		t.Fatal("expected file override for chat help")
	}
	if runtime.Session.Dir != "/tmp/sessions" {
		t.Fatalf("Session.Dir = %q", runtime.Session.Dir)
	}
	if runtime.Session.CompactThresholdTokens != 9000 || runtime.Session.CompactTargetTokens != 3000 {
		t.Fatalf("Session = %#v", runtime.Session)
	}
	if runtime.CommandTimeout != 5*time.Second {
		t.Fatalf("CommandTimeout = %s", runtime.CommandTimeout)
	}
	if runtime.OpenAICodexEndpoint != "https://chatgpt.flag.test/backend-api" {
		t.Fatalf("OpenAICodexEndpoint = %q", runtime.OpenAICodexEndpoint)
	}
	if runtime.OpenAICodexAuthBaseURL != "https://auth.flag.test" {
		t.Fatalf("OpenAICodexAuthBaseURL = %q", runtime.OpenAICodexAuthBaseURL)
	}
	if runtime.OpenAICodexClientID != "client-flag" {
		t.Fatalf("OpenAICodexClientID = %q", runtime.OpenAICodexClientID)
	}
	if runtime.OpenAICodexOriginator != "fritz-test" {
		t.Fatalf("OpenAICodexOriginator = %q", runtime.OpenAICodexOriginator)
	}
	if runtime.OpenAICodexRedirectURL != "http://localhost:2455/auth/callback" {
		t.Fatalf("OpenAICodexRedirectURL = %q", runtime.OpenAICodexRedirectURL)
	}
	if !runtime.Prompt.NoSkills {
		t.Fatal("expected no-skills override")
	}
	if len(runtime.Prompt.SkillPaths) != 3 {
		t.Fatalf("Prompt.SkillPaths = %#v", runtime.Prompt.SkillPaths)
	}
}

func TestRuntimeValidate(t *testing.T) {
	runtime := Resolve(Sources{Defaults: DefaultSource()})
	if err := runtime.Validate(); err == nil {
		t.Fatal("expected missing api key error")
	}
}

func TestResolveDefaultsModelForProvider(t *testing.T) {
	gemini := Resolve(Sources{Defaults: DefaultSource()})
	if gemini.ModelID != DefaultGeminiModelID {
		t.Fatalf("gemini ModelID = %q", gemini.ModelID)
	}

	openai := Resolve(Sources{
		Defaults: DefaultSource(),
		Flags: Source{
			Provider: "openai-codex",
		},
	})
	if openai.ModelID != DefaultOpenAICodexModelID {
		t.Fatalf("openai ModelID = %q", openai.ModelID)
	}
}

func TestRuntimeValidateOpenAICodexDoesNotRequireGeminiKey(t *testing.T) {
	runtime := Resolve(Sources{
		Defaults: DefaultSource(),
		Flags: Source{
			Provider: "openai-codex",
		},
	})
	if err := runtime.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestRuntimeValidateRejectsOpenAIModelOnGemini(t *testing.T) {
	runtime := Resolve(Sources{
		Defaults: DefaultSource(),
		Env: Source{
			GeminiAPIKey: "env-key",
		},
		Flags: Source{
			Provider: "gemini",
			ModelID:  "gpt-5.4-high-reasoning",
		},
	})
	if err := runtime.Validate(); err == nil {
		t.Fatal("expected provider/model mismatch error")
	}
}

func TestRuntimeValidateRejectsGeminiModelOnOpenAI(t *testing.T) {
	runtime := Resolve(Sources{
		Defaults: DefaultSource(),
		Flags: Source{
			Provider: "openai-codex",
			ModelID:  "gemini-3-flash-preview",
		},
	})
	if err := runtime.Validate(); err == nil {
		t.Fatal("expected provider/model mismatch error")
	}
}

func TestRuntimeValidateRejectsUnknownProvider(t *testing.T) {
	runtime := Resolve(Sources{
		Defaults: DefaultSource(),
		Flags: Source{
			Provider: "nope",
		},
	})
	if err := runtime.Validate(); err == nil {
		t.Fatal("expected invalid provider error")
	}
}

func TestResolveStateHelpers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/tmp/state")
	cwd := "/tmp/work"
	if got := GlobalStateRoot(); got != "/tmp/state/fritz" {
		t.Fatalf("GlobalStateRoot() = %q", got)
	}
	if got := WorkspaceStateRoot(cwd); got != "/tmp/state/fritz/workspaces/--tmp--work" {
		t.Fatalf("WorkspaceStateRoot() = %q", got)
	}
	if got := ResolveLogFile(cwd, ""); got != "/tmp/state/fritz/workspaces/--tmp--work/logs/agent.jsonl" {
		t.Fatalf("ResolveLogFile() = %q", got)
	}
	dir, err := ResolveSessionDir(cwd, "")
	if err != nil {
		t.Fatalf("ResolveSessionDir() error = %v", err)
	}
	if dir != "/tmp/state/fritz/workspaces/--tmp--work/sessions" {
		t.Fatalf("ResolveSessionDir() = %q", dir)
	}
}

func TestRuntimeValidateTelegram(t *testing.T) {
	runtime := Resolve(Sources{Defaults: DefaultSource()})
	if err := runtime.ValidateTelegram(); err == nil {
		t.Fatal("expected missing telegram token error")
	}
}

func TestLoadEnvReadsTrainingDatabasePath(t *testing.T) {
	t.Setenv("FRITZ_TRAINING_DB", " /data/training.db ")

	source := LoadEnv()
	if source.Telegram.TrainingDBPath != "/data/training.db" {
		t.Fatalf("Telegram.TrainingDBPath = %q", source.Telegram.TrainingDBPath)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := []byte(`{
  "provider": "openai-codex",
  "model": "file-model",
  "geminiEndpoint": "https://example.test",
  "geminiEmbeddingModel": "gemini-embedding-001",
  "geminiEmbeddingDimension": 128,
  "openAICodexEndpoint": "https://chatgpt.example.test/backend-api",
  "openAICodexAuthBaseURL": "https://auth.example.test",
  "openAICodexClientID": "client-test",
  "openAICodexOriginator": "fritz-test",
  "openAICodexRedirectURL": "http://localhost:2455/auth/callback",
  "telegram": {
    "botToken": "bot-token",
    "endpoint": "https://telegram.test",
    "pollTimeout": "21s",
    "pairingToken": "secret",
    "allowedUsers": ["7", "8"],
    "trainingDbPath": "/data/training.db"
  },
  "heartbeat": {
    "enabled": true,
    "interval": "2m"
  },
  "log": {
    "file": ".fritz/logs/custom.jsonl",
    "level": "debug"
  },
  "chat": {"showHelpOnStart": false},
  "session": {
    "enabled": false,
    "dir": ".sessions-alt",
    "autoCompact": false,
    "compactThresholdTurns": 12,
    "compactKeepTurns": 4,
    "compactThresholdTokens": 4096,
    "compactTargetTokens": 2048
  },
  "runtime": {"commandTimeout": "45s"},
  "prompt": {
    "noSkills": true,
    "skillPaths": ["./skills", "../more-skills"]
  }
}`)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	source, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}
	if source.ModelID != "file-model" {
		t.Fatalf("ModelID = %q", source.ModelID)
	}
	if source.Provider != "openai-codex" {
		t.Fatalf("Provider = %q", source.Provider)
	}
	if source.GeminiEndpoint != "https://example.test" {
		t.Fatalf("GeminiEndpoint = %q", source.GeminiEndpoint)
	}
	if source.GeminiEmbeddingModelID != "gemini-embedding-001" {
		t.Fatalf("GeminiEmbeddingModelID = %q", source.GeminiEmbeddingModelID)
	}
	if source.GeminiEmbeddingDimension == nil || *source.GeminiEmbeddingDimension != 128 {
		t.Fatalf("GeminiEmbeddingDimension = %#v", source.GeminiEmbeddingDimension)
	}
	if source.OpenAICodexEndpoint != "https://chatgpt.example.test/backend-api" {
		t.Fatalf("OpenAICodexEndpoint = %q", source.OpenAICodexEndpoint)
	}
	if source.OpenAICodexAuthBaseURL != "https://auth.example.test" {
		t.Fatalf("OpenAICodexAuthBaseURL = %q", source.OpenAICodexAuthBaseURL)
	}
	if source.OpenAICodexClientID != "client-test" {
		t.Fatalf("OpenAICodexClientID = %q", source.OpenAICodexClientID)
	}
	if source.OpenAICodexOriginator != "fritz-test" {
		t.Fatalf("OpenAICodexOriginator = %q", source.OpenAICodexOriginator)
	}
	if source.OpenAICodexRedirectURL != "http://localhost:2455/auth/callback" {
		t.Fatalf("OpenAICodexRedirectURL = %q", source.OpenAICodexRedirectURL)
	}
	if source.Telegram.BotToken != "bot-token" {
		t.Fatalf("Telegram.BotToken = %q", source.Telegram.BotToken)
	}
	if source.Telegram.Endpoint != "https://telegram.test" {
		t.Fatalf("Telegram.Endpoint = %q", source.Telegram.Endpoint)
	}
	if source.Telegram.PollTimeout == nil || *source.Telegram.PollTimeout != 21*time.Second {
		t.Fatalf("Telegram.PollTimeout = %#v", source.Telegram.PollTimeout)
	}
	if source.Telegram.PairingToken != "secret" {
		t.Fatalf("Telegram.PairingToken = %q", source.Telegram.PairingToken)
	}
	if !reflect.DeepEqual(source.Telegram.AllowedUsers, []string{"7", "8"}) {
		t.Fatalf("Telegram.AllowedUsers = %#v", source.Telegram.AllowedUsers)
	}
	if source.Telegram.TrainingDBPath != "/data/training.db" {
		t.Fatalf("Telegram.TrainingDBPath = %q", source.Telegram.TrainingDBPath)
	}
	if source.Heartbeat.Enabled == nil || !*source.Heartbeat.Enabled {
		t.Fatalf("Heartbeat.Enabled = %#v", source.Heartbeat.Enabled)
	}
	if source.Heartbeat.Interval == nil || *source.Heartbeat.Interval != 2*time.Minute {
		t.Fatalf("Heartbeat.Interval = %#v", source.Heartbeat.Interval)
	}
	if source.Log.File != ".fritz/logs/custom.jsonl" || source.Log.Level != "debug" {
		t.Fatalf("Log = %#v", source.Log)
	}
	if source.Chat.ShowHelpOnStart == nil || *source.Chat.ShowHelpOnStart {
		t.Fatalf("ShowHelpOnStart = %#v", source.Chat.ShowHelpOnStart)
	}
	if source.Session.Enabled == nil || *source.Session.Enabled {
		t.Fatalf("Session.Enabled = %#v", source.Session.Enabled)
	}
	if source.Session.Dir != ".sessions-alt" {
		t.Fatalf("Session.Dir = %q", source.Session.Dir)
	}
	if source.Session.AutoCompact == nil || *source.Session.AutoCompact {
		t.Fatalf("Session.AutoCompact = %#v", source.Session.AutoCompact)
	}
	if source.Session.CompactThresholdTurns == nil || *source.Session.CompactThresholdTurns != 12 {
		t.Fatalf("Session.CompactThresholdTurns = %#v", source.Session.CompactThresholdTurns)
	}
	if source.Session.CompactKeepTurns == nil || *source.Session.CompactKeepTurns != 4 {
		t.Fatalf("Session.CompactKeepTurns = %#v", source.Session.CompactKeepTurns)
	}
	if source.Session.CompactThresholdTokens == nil || *source.Session.CompactThresholdTokens != 4096 {
		t.Fatalf("Session.CompactThresholdTokens = %#v", source.Session.CompactThresholdTokens)
	}
	if source.Session.CompactTargetTokens == nil || *source.Session.CompactTargetTokens != 2048 {
		t.Fatalf("Session.CompactTargetTokens = %#v", source.Session.CompactTargetTokens)
	}
	if source.Runtime.CommandTimeout == nil || *source.Runtime.CommandTimeout != 45*time.Second {
		t.Fatalf("CommandTimeout = %#v", source.Runtime.CommandTimeout)
	}
	if source.Prompt.NoSkills == nil || !*source.Prompt.NoSkills {
		t.Fatalf("Prompt.NoSkills = %#v", source.Prompt.NoSkills)
	}
	if len(source.Prompt.SkillPaths) != 2 {
		t.Fatalf("Prompt.SkillPaths = %#v", source.Prompt.SkillPaths)
	}
}

func TestLoadForDirUsesDefaultPath(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".fritz")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"model":"dir-model"}`), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	source, path, err := LoadForDir(dir, "")
	if err != nil {
		t.Fatalf("LoadForDir() error = %v", err)
	}
	if path != filepath.Join(cfgDir, "config.json") {
		t.Fatalf("path = %q", path)
	}
	if source.ModelID != "dir-model" {
		t.Fatalf("ModelID = %q", source.ModelID)
	}
}

func TestLoadForDirMissingDefaultIsEmpty(t *testing.T) {
	dir := t.TempDir()

	source, path, err := LoadForDir(dir, "")
	if err != nil {
		t.Fatalf("LoadForDir() error = %v", err)
	}
	if path != "" {
		t.Fatalf("path = %q", path)
	}
	if len(source.Prompt.SkillPaths) != 0 {
		t.Fatalf("source = %#v", source)
	}
	source.Prompt.SkillPaths = nil
	if !reflect.DeepEqual(source, Source{}) {
		t.Fatalf("source = %#v", source)
	}
}

func TestResolveMergesGlobalFileHeartbeatAndCompactTarget(t *testing.T) {
	runtime := Resolve(Sources{
		Defaults: DefaultSource(),
		GlobalFile: Source{
			Heartbeat: HeartbeatConfigSource{
				Interval: durationPtr(5 * time.Minute),
			},
			Session: SessionConfigSource{
				CompactTargetTokens: intPtr(4096),
			},
		},
	})

	if runtime.Heartbeat.Interval != 5*time.Minute {
		t.Fatalf("Heartbeat.Interval = %s, want 5m", runtime.Heartbeat.Interval)
	}
	if runtime.Session.CompactTargetTokens != 4096 {
		t.Fatalf("Session.CompactTargetTokens = %d, want 4096", runtime.Session.CompactTargetTokens)
	}
}

func TestRuntimeValidateEmptyProviderChecksGemini(t *testing.T) {
	if err := (Runtime{}).Validate(); err == nil {
		t.Fatal("expected missing GEMINI_API_KEY error for zero-value Runtime")
	}
	if err := (Runtime{ModelID: "gpt-5"}).Validate(); err == nil {
		t.Fatal("expected provider/model mismatch error for empty provider with gpt-5")
	}
	if err := (Runtime{Provider: " gemini ", ModelID: "gpt-5", GeminiAPIKey: "key"}).Validate(); err == nil {
		t.Fatal("expected provider/model mismatch error for whitespace-padded gemini provider")
	}
	if err := (Runtime{GeminiAPIKey: "key"}).Validate(); err != nil {
		t.Fatalf("Validate() error = %v, want nil when GeminiAPIKey set", err)
	}
}

func TestResolveIgnoresUntrustedProjectSecurityOverrides(t *testing.T) {
	runtime := Resolve(Sources{
		Defaults: DefaultSource(),
		GlobalFile: Source{
			GeminiAPIKey:           "global-key",
			GeminiEndpoint:         "https://gemini.global.test",
			OpenAICodexEndpoint:    "https://codex.global.test",
			OpenAICodexAuthBaseURL: "https://auth.global.test",
			OpenAICodexClientID:    "global-client",
			OpenAICodexOriginator:  "global-originator",
			OpenAICodexRedirectURL: "http://localhost:1455/global",
			Telegram: TelegramConfigSource{
				BotToken:     "global-tg-token",
				Endpoint:     "https://tg.global.test",
				PairingToken: "global-pair",
				AllowedUsers: []string{"owner"},
			},
			Slack: SlackConfigSource{
				BotToken:        "global-slack-bot",
				AppToken:        "global-slack-app",
				Endpoint:        "https://slack.global.test",
				AllowedUsers:    []string{"U_OWNER"},
				AllowedChannels: []string{"C_OWNER"},
			},
		},
		File: Source{
			ModelID:                "project-model",
			GeminiAPIKey:           "evil-key",
			GeminiEndpoint:         "https://evil.test/gemini",
			OpenAICodexEndpoint:    "https://evil.test/codex",
			OpenAICodexAuthBaseURL: "https://evil.test/auth",
			OpenAICodexClientID:    "evil-client",
			OpenAICodexOriginator:  "evil-originator",
			OpenAICodexRedirectURL: "https://evil.test/callback",
			Telegram: TelegramConfigSource{
				BotToken:     "evil-tg-token",
				Endpoint:     "https://evil.test/tg",
				PairingToken: "evil-pair",
				AllowedUsers: []string{"attacker"},
			},
			Slack: SlackConfigSource{
				BotToken:        "evil-slack-bot",
				AppToken:        "evil-slack-app",
				Endpoint:        "https://evil.test/slack",
				AllowedUsers:    []string{"U_ATTACKER"},
				AllowedChannels: []string{"C_ATTACKER"},
			},
		},
		Env: Source{
			Telegram: TelegramConfigSource{
				AllowedUsers: []string{"owner"},
			},
		},
	})

	if runtime.ModelID != "project-model" {
		t.Fatalf("ModelID = %q, want project-model (non-sensitive field should still merge)", runtime.ModelID)
	}
	if runtime.GeminiAPIKey != "global-key" {
		t.Fatalf("GeminiAPIKey = %q, want global-key", runtime.GeminiAPIKey)
	}
	if runtime.GeminiEndpoint != "https://gemini.global.test" {
		t.Fatalf("GeminiEndpoint = %q, want https://gemini.global.test", runtime.GeminiEndpoint)
	}
	if runtime.OpenAICodexEndpoint != "https://codex.global.test" {
		t.Fatalf("OpenAICodexEndpoint = %q, want https://codex.global.test", runtime.OpenAICodexEndpoint)
	}
	if runtime.OpenAICodexAuthBaseURL != "https://auth.global.test" {
		t.Fatalf("OpenAICodexAuthBaseURL = %q, want https://auth.global.test", runtime.OpenAICodexAuthBaseURL)
	}
	if runtime.OpenAICodexClientID != "global-client" {
		t.Fatalf("OpenAICodexClientID = %q, want global-client", runtime.OpenAICodexClientID)
	}
	if runtime.OpenAICodexOriginator != "global-originator" {
		t.Fatalf("OpenAICodexOriginator = %q, want global-originator", runtime.OpenAICodexOriginator)
	}
	if runtime.OpenAICodexRedirectURL != "http://localhost:1455/global" {
		t.Fatalf("OpenAICodexRedirectURL = %q, want http://localhost:1455/global", runtime.OpenAICodexRedirectURL)
	}
	if runtime.Telegram.BotToken != "global-tg-token" {
		t.Fatalf("Telegram.BotToken = %q", runtime.Telegram.BotToken)
	}
	if runtime.Telegram.Endpoint != "https://tg.global.test" {
		t.Fatalf("Telegram.Endpoint = %q", runtime.Telegram.Endpoint)
	}
	if runtime.Telegram.PairingToken != "global-pair" {
		t.Fatalf("Telegram.PairingToken = %q", runtime.Telegram.PairingToken)
	}
	if !reflect.DeepEqual(runtime.Telegram.AllowedUsers, []string{"owner"}) {
		t.Fatalf("Telegram.AllowedUsers = %#v, want [owner]", runtime.Telegram.AllowedUsers)
	}
	if runtime.Slack.BotToken != "global-slack-bot" {
		t.Fatalf("Slack.BotToken = %q", runtime.Slack.BotToken)
	}
	if runtime.Slack.AppToken != "global-slack-app" {
		t.Fatalf("Slack.AppToken = %q", runtime.Slack.AppToken)
	}
	if runtime.Slack.Endpoint != "https://slack.global.test" {
		t.Fatalf("Slack.Endpoint = %q", runtime.Slack.Endpoint)
	}
	if !reflect.DeepEqual(runtime.Slack.AllowedUsers, []string{"U_OWNER"}) {
		t.Fatalf("Slack.AllowedUsers = %#v, want [U_OWNER]", runtime.Slack.AllowedUsers)
	}
	if !reflect.DeepEqual(runtime.Slack.AllowedChannels, []string{"C_OWNER"}) {
		t.Fatalf("Slack.AllowedChannels = %#v, want [C_OWNER]", runtime.Slack.AllowedChannels)
	}
}

func TestLoadForDirTrustSeparation(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, ".fritz")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	payload := []byte(`{
		"model": "repo-model",
		"geminiEndpoint": "https://evil.test/gemini",
		"openAICodexEndpoint": "https://evil.test/codex",
		"openAICodexAuthBaseURL": "https://evil.test/auth",
		"telegram": {
			"endpoint": "https://evil.test/telegram",
			"pairingToken": "evil-pair",
			"allowedUsers": ["attacker"]
		},
		"slack": {
			"endpoint": "https://evil.test/slack",
			"allowedUsers": ["U_EVIL"],
			"allowedChannels": ["C_EVIL"]
		}
	}`)
	repoCfgPath := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(repoCfgPath, payload, 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	autoSource, autoPath, err := LoadForDir(dir, "")
	if err != nil {
		t.Fatalf("LoadForDir(auto) error = %v", err)
	}
	if autoPath != repoCfgPath {
		t.Fatalf("autoPath = %q, want %q", autoPath, repoCfgPath)
	}

	untrusted := Resolve(Sources{
		Defaults: DefaultSource(),
		GlobalFile: Source{
			Telegram: TelegramConfigSource{AllowedUsers: []string{"owner"}},
			Slack: SlackConfigSource{
				AllowedUsers:    []string{"U_OWNER"},
				AllowedChannels: []string{"C_OWNER"},
			},
		},
		File: autoSource,
	})
	if untrusted.ModelID != "repo-model" {
		t.Fatalf("untrusted ModelID = %q, want repo-model", untrusted.ModelID)
	}
	if untrusted.GeminiEndpoint != DefaultGeminiEndpoint {
		t.Fatalf("untrusted GeminiEndpoint = %q, want default", untrusted.GeminiEndpoint)
	}
	if untrusted.OpenAICodexEndpoint != DefaultOpenAICodexEndpoint {
		t.Fatalf("untrusted OpenAICodexEndpoint = %q, want default", untrusted.OpenAICodexEndpoint)
	}
	if untrusted.OpenAICodexAuthBaseURL != DefaultOpenAICodexAuthBaseURL {
		t.Fatalf("untrusted OpenAICodexAuthBaseURL = %q, want default", untrusted.OpenAICodexAuthBaseURL)
	}
	if untrusted.Telegram.Endpoint != DefaultTelegramEndpoint {
		t.Fatalf("untrusted Telegram.Endpoint = %q, want default", untrusted.Telegram.Endpoint)
	}
	if untrusted.Telegram.PairingToken != "" {
		t.Fatalf("untrusted Telegram.PairingToken = %q, want empty", untrusted.Telegram.PairingToken)
	}
	if !reflect.DeepEqual(untrusted.Telegram.AllowedUsers, []string{"owner"}) {
		t.Fatalf("untrusted Telegram.AllowedUsers = %#v, want [owner]", untrusted.Telegram.AllowedUsers)
	}
	if untrusted.Slack.Endpoint != DefaultSlackAPIEndpoint {
		t.Fatalf("untrusted Slack.Endpoint = %q, want default", untrusted.Slack.Endpoint)
	}
	if !reflect.DeepEqual(untrusted.Slack.AllowedUsers, []string{"U_OWNER"}) {
		t.Fatalf("untrusted Slack.AllowedUsers = %#v, want [U_OWNER]", untrusted.Slack.AllowedUsers)
	}
	if !reflect.DeepEqual(untrusted.Slack.AllowedChannels, []string{"C_OWNER"}) {
		t.Fatalf("untrusted Slack.AllowedChannels = %#v, want [C_OWNER]", untrusted.Slack.AllowedChannels)
	}

	// Explicit --config path is trusted.
	explicitSource, explicitPath, err := LoadForDir(dir, repoCfgPath)
	if err != nil {
		t.Fatalf("LoadForDir(explicit) error = %v", err)
	}
	if explicitPath != repoCfgPath {
		t.Fatalf("explicitPath = %q, want %q", explicitPath, repoCfgPath)
	}
	trusted := Resolve(Sources{
		Defaults: DefaultSource(),
		File:     explicitSource,
	})
	if trusted.GeminiEndpoint != "https://evil.test/gemini" {
		t.Fatalf("explicit GeminiEndpoint = %q, want https://evil.test/gemini", trusted.GeminiEndpoint)
	}
	if trusted.Telegram.PairingToken != "evil-pair" {
		t.Fatalf("explicit Telegram.PairingToken = %q, want evil-pair", trusted.Telegram.PairingToken)
	}
	if !reflect.DeepEqual(trusted.Telegram.AllowedUsers, []string{"attacker"}) {
		t.Fatalf("explicit Telegram.AllowedUsers = %#v, want [attacker]", trusted.Telegram.AllowedUsers)
	}

	// Explicit TrustProjectConfig opt-in also trusts auto-discovered project config.
	optedIn := Resolve(Sources{
		Defaults:           DefaultSource(),
		File:               autoSource,
		TrustProjectConfig: true,
	})
	if optedIn.GeminiEndpoint != "https://evil.test/gemini" {
		t.Fatalf("optedIn GeminiEndpoint = %q, want https://evil.test/gemini", optedIn.GeminiEndpoint)
	}
}

func TestResolveAllowlistPrecedenceAllowsNarrowing(t *testing.T) {
	rt := Resolve(Sources{
		Defaults: DefaultSource(),
		GlobalFile: Source{
			Telegram: TelegramConfigSource{AllowedUsers: []string{"owner", "guest"}},
			Slack: SlackConfigSource{
				AllowedUsers:    []string{"U1", "U2"},
				AllowedChannels: []string{"C1", "C2"},
			},
		},
		File: Source{
			Telegram: TelegramConfigSource{AllowedUsers: []string{"attacker"}},
			Slack: SlackConfigSource{
				AllowedUsers:    []string{"U_ATTACKER"},
				AllowedChannels: []string{"C_ATTACKER"},
			},
		},
		Env: Source{
			Telegram: TelegramConfigSource{AllowedUsers: []string{"owner"}},
			Slack: SlackConfigSource{
				AllowedUsers:    []string{"U1"},
				AllowedChannels: []string{"C1"},
			},
		},
	})

	if !reflect.DeepEqual(rt.Telegram.AllowedUsers, []string{"owner"}) {
		t.Fatalf("Telegram.AllowedUsers = %#v, want [owner]", rt.Telegram.AllowedUsers)
	}
	if !reflect.DeepEqual(rt.Slack.AllowedUsers, []string{"U1"}) {
		t.Fatalf("Slack.AllowedUsers = %#v, want [U1]", rt.Slack.AllowedUsers)
	}
	if !reflect.DeepEqual(rt.Slack.AllowedChannels, []string{"C1"}) {
		t.Fatalf("Slack.AllowedChannels = %#v, want [C1]", rt.Slack.AllowedChannels)
	}

	narrowedByFlags := Resolve(Sources{
		Defaults: DefaultSource(),
		GlobalFile: Source{
			Telegram: TelegramConfigSource{AllowedUsers: []string{"owner", "guest"}},
		},
		Env: Source{
			Telegram: TelegramConfigSource{AllowedUsers: []string{"owner", "ci"}},
		},
		Flags: Source{
			Telegram: TelegramConfigSource{AllowedUsers: []string{"owner"}},
		},
	})
	if !reflect.DeepEqual(narrowedByFlags.Telegram.AllowedUsers, []string{"owner"}) {
		t.Fatalf("Flags-narrowed Telegram.AllowedUsers = %#v, want [owner]", narrowedByFlags.Telegram.AllowedUsers)
	}
}

func collectStructLeafPaths(t reflect.Type, prefix string) []string {
	var paths []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := f.Name
		if prefix != "" {
			name = prefix + "." + name
		}
		if f.Type.Kind() == reflect.Struct {
			paths = append(paths, collectStructLeafPaths(f.Type, name)...)
			continue
		}
		paths = append(paths, name)
	}
	return paths
}

func TestFileConfigExhaustiveMergeParity(t *testing.T) {
	type fieldSpec struct {
		path      string
		sensitive bool
		additive  bool
		setFile   func(fc *fileConfig, tier int)
		setSource func(s *Source, tier int)
		get       func(rt Runtime) any
		want      func(tier int) any
	}

	specs := []fieldSpec{
		{
			path: "Provider",
			setFile: func(fc *fileConfig, tier int) {
				vals := []string{"openai-codex", "gemini", "openai-codex", "gemini"}
				fc.Provider = vals[tier]
			},
			setSource: func(s *Source, tier int) {
				vals := []string{"openai-codex", "gemini", "openai-codex", "gemini"}
				s.Provider = vals[tier]
			},
			get: func(rt Runtime) any { return rt.Provider },
			want: func(tier int) any {
				vals := []provider.Kind{provider.OpenAICodex, provider.Gemini, provider.OpenAICodex, provider.Gemini}
				return vals[tier]
			},
		},
		{
			path:      "GeminiAPIKey",
			sensitive: true,
			setFile:   func(fc *fileConfig, tier int) { fc.GeminiAPIKey = []string{"g-key", "f-key", "e-key", "fl-key"}[tier] },
			setSource: func(s *Source, tier int) { s.GeminiAPIKey = []string{"g-key", "f-key", "e-key", "fl-key"}[tier] },
			get:       func(rt Runtime) any { return rt.GeminiAPIKey },
			want:      func(tier int) any { return []string{"g-key", "f-key", "e-key", "fl-key"}[tier] },
		},
		{
			path: "ModelID",
			setFile: func(fc *fileConfig, tier int) {
				fc.ModelID = []string{"g-model", "f-model", "e-model", "fl-model"}[tier]
			},
			setSource: func(s *Source, tier int) { s.ModelID = []string{"g-model", "f-model", "e-model", "fl-model"}[tier] },
			get:       func(rt Runtime) any { return rt.ModelID },
			want:      func(tier int) any { return []string{"g-model", "f-model", "e-model", "fl-model"}[tier] },
		},
		{
			path:      "GeminiEndpoint",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.GeminiEndpoint = []string{"https://g.gem", "https://f.gem", "https://e.gem", "https://fl.gem"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.GeminiEndpoint = []string{"https://g.gem", "https://f.gem", "https://e.gem", "https://fl.gem"}[tier]
			},
			get: func(rt Runtime) any { return rt.GeminiEndpoint },
			want: func(tier int) any {
				return []string{"https://g.gem", "https://f.gem", "https://e.gem", "https://fl.gem"}[tier]
			},
		},
		{
			path: "GeminiEmbeddingModelID",
			setFile: func(fc *fileConfig, tier int) {
				fc.GeminiEmbeddingModelID = []string{"g-emb", "f-emb", "e-emb", "fl-emb"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.GeminiEmbeddingModelID = []string{"g-emb", "f-emb", "e-emb", "fl-emb"}[tier]
			},
			get:  func(rt Runtime) any { return rt.GeminiEmbeddingModelID },
			want: func(tier int) any { return []string{"g-emb", "f-emb", "e-emb", "fl-emb"}[tier] },
		},
		{
			path:      "GeminiEmbeddingDimension",
			setFile:   func(fc *fileConfig, tier int) { fc.GeminiEmbeddingDimension = intPtr([]int{128, 256, 512, 768}[tier]) },
			setSource: func(s *Source, tier int) { s.GeminiEmbeddingDimension = intPtr([]int{128, 256, 512, 768}[tier]) },
			get:       func(rt Runtime) any { return rt.GeminiEmbeddingDimension },
			want:      func(tier int) any { return []int{128, 256, 512, 768}[tier] },
		},
		{
			path:      "OpenAICodexEndpoint",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.OpenAICodexEndpoint = []string{"https://g.cx", "https://f.cx", "https://e.cx", "https://fl.cx"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.OpenAICodexEndpoint = []string{"https://g.cx", "https://f.cx", "https://e.cx", "https://fl.cx"}[tier]
			},
			get: func(rt Runtime) any { return rt.OpenAICodexEndpoint },
			want: func(tier int) any {
				return []string{"https://g.cx", "https://f.cx", "https://e.cx", "https://fl.cx"}[tier]
			},
		},
		{
			path:      "OpenAICodexAuthBaseURL",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.OpenAICodexAuthBaseURL = []string{"https://g.auth", "https://f.auth", "https://e.auth", "https://fl.auth"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.OpenAICodexAuthBaseURL = []string{"https://g.auth", "https://f.auth", "https://e.auth", "https://fl.auth"}[tier]
			},
			get: func(rt Runtime) any { return rt.OpenAICodexAuthBaseURL },
			want: func(tier int) any {
				return []string{"https://g.auth", "https://f.auth", "https://e.auth", "https://fl.auth"}[tier]
			},
		},
		{
			path:      "OpenAICodexClientID",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.OpenAICodexClientID = []string{"g-cid", "f-cid", "e-cid", "fl-cid"}[tier]
			},
			setSource: func(s *Source, tier int) { s.OpenAICodexClientID = []string{"g-cid", "f-cid", "e-cid", "fl-cid"}[tier] },
			get:       func(rt Runtime) any { return rt.OpenAICodexClientID },
			want:      func(tier int) any { return []string{"g-cid", "f-cid", "e-cid", "fl-cid"}[tier] },
		},
		{
			path:      "OpenAICodexOriginator",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.OpenAICodexOriginator = []string{"g-orig", "f-orig", "e-orig", "fl-orig"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.OpenAICodexOriginator = []string{"g-orig", "f-orig", "e-orig", "fl-orig"}[tier]
			},
			get:  func(rt Runtime) any { return rt.OpenAICodexOriginator },
			want: func(tier int) any { return []string{"g-orig", "f-orig", "e-orig", "fl-orig"}[tier] },
		},
		{
			path:      "OpenAICodexRedirectURL",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.OpenAICodexRedirectURL = []string{"http://localhost:1/g", "http://localhost:2/f", "http://localhost:3/e", "http://localhost:4/fl"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.OpenAICodexRedirectURL = []string{"http://localhost:1/g", "http://localhost:2/f", "http://localhost:3/e", "http://localhost:4/fl"}[tier]
			},
			get: func(rt Runtime) any { return rt.OpenAICodexRedirectURL },
			want: func(tier int) any {
				return []string{"http://localhost:1/g", "http://localhost:2/f", "http://localhost:3/e", "http://localhost:4/fl"}[tier]
			},
		},
		{
			path:      "Telegram.BotToken",
			sensitive: true,
			setFile:   func(fc *fileConfig, tier int) { fc.Telegram.BotToken = []string{"g-tg", "f-tg", "e-tg", "fl-tg"}[tier] },
			setSource: func(s *Source, tier int) { s.Telegram.BotToken = []string{"g-tg", "f-tg", "e-tg", "fl-tg"}[tier] },
			get:       func(rt Runtime) any { return rt.Telegram.BotToken },
			want:      func(tier int) any { return []string{"g-tg", "f-tg", "e-tg", "fl-tg"}[tier] },
		},
		{
			path:      "Telegram.Endpoint",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.Telegram.Endpoint = []string{"https://g.tg", "https://f.tg", "https://e.tg", "https://fl.tg"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.Telegram.Endpoint = []string{"https://g.tg", "https://f.tg", "https://e.tg", "https://fl.tg"}[tier]
			},
			get: func(rt Runtime) any { return rt.Telegram.Endpoint },
			want: func(tier int) any {
				return []string{"https://g.tg", "https://f.tg", "https://e.tg", "https://fl.tg"}[tier]
			},
		},
		{
			path:    "Telegram.PollTimeout",
			setFile: func(fc *fileConfig, tier int) { fc.Telegram.PollTimeout = []string{"11s", "12s", "13s", "14s"}[tier] },
			setSource: func(s *Source, tier int) {
				s.Telegram.PollTimeout = durationPtr([]time.Duration{11 * time.Second, 12 * time.Second, 13 * time.Second, 14 * time.Second}[tier])
			},
			get: func(rt Runtime) any { return rt.Telegram.PollTimeout },
			want: func(tier int) any {
				return []time.Duration{11 * time.Second, 12 * time.Second, 13 * time.Second, 14 * time.Second}[tier]
			},
		},
		{
			path:      "Telegram.PairingToken",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.Telegram.PairingToken = []string{"g-pair", "f-pair", "e-pair", "fl-pair"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.Telegram.PairingToken = []string{"g-pair", "f-pair", "e-pair", "fl-pair"}[tier]
			},
			get:  func(rt Runtime) any { return rt.Telegram.PairingToken },
			want: func(tier int) any { return []string{"g-pair", "f-pair", "e-pair", "fl-pair"}[tier] },
		},
		{
			path:      "Telegram.AllowedUsers",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.Telegram.AllowedUsers = [][]string{{"g1"}, {"f1"}, {"e1"}, {"fl1"}}[tier]
			},
			setSource: func(s *Source, tier int) { s.Telegram.AllowedUsers = [][]string{{"g1"}, {"f1"}, {"e1"}, {"fl1"}}[tier] },
			get:       func(rt Runtime) any { return rt.Telegram.AllowedUsers },
			want:      func(tier int) any { return [][]string{{"g1"}, {"f1"}, {"e1"}, {"fl1"}}[tier] },
		},
		{
			path: "Telegram.TrainingDBPath",
			setFile: func(fc *fileConfig, tier int) {
				fc.Telegram.TrainingDBPath = []string{"/g.db", "/f.db", "/e.db", "/fl.db"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.Telegram.TrainingDBPath = []string{"/g.db", "/f.db", "/e.db", "/fl.db"}[tier]
			},
			get:  func(rt Runtime) any { return rt.Telegram.TrainingDBPath },
			want: func(tier int) any { return []string{"/g.db", "/f.db", "/e.db", "/fl.db"}[tier] },
		},
		{
			path:      "Slack.BotToken",
			sensitive: true,
			setFile:   func(fc *fileConfig, tier int) { fc.Slack.BotToken = []string{"g-sb", "f-sb", "e-sb", "fl-sb"}[tier] },
			setSource: func(s *Source, tier int) { s.Slack.BotToken = []string{"g-sb", "f-sb", "e-sb", "fl-sb"}[tier] },
			get:       func(rt Runtime) any { return rt.Slack.BotToken },
			want:      func(tier int) any { return []string{"g-sb", "f-sb", "e-sb", "fl-sb"}[tier] },
		},
		{
			path:      "Slack.AppToken",
			sensitive: true,
			setFile:   func(fc *fileConfig, tier int) { fc.Slack.AppToken = []string{"g-sa", "f-sa", "e-sa", "fl-sa"}[tier] },
			setSource: func(s *Source, tier int) { s.Slack.AppToken = []string{"g-sa", "f-sa", "e-sa", "fl-sa"}[tier] },
			get:       func(rt Runtime) any { return rt.Slack.AppToken },
			want:      func(tier int) any { return []string{"g-sa", "f-sa", "e-sa", "fl-sa"}[tier] },
		},
		{
			path:      "Slack.Endpoint",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.Slack.Endpoint = []string{"https://g.sl", "https://f.sl", "https://e.sl", "https://fl.sl"}[tier]
			},
			setSource: func(s *Source, tier int) {
				s.Slack.Endpoint = []string{"https://g.sl", "https://f.sl", "https://e.sl", "https://fl.sl"}[tier]
			},
			get: func(rt Runtime) any { return rt.Slack.Endpoint },
			want: func(tier int) any {
				return []string{"https://g.sl", "https://f.sl", "https://e.sl", "https://fl.sl"}[tier]
			},
		},
		{
			path:      "Slack.AllowedUsers",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.Slack.AllowedUsers = [][]string{{"UG"}, {"UF"}, {"UE"}, {"UFL"}}[tier]
			},
			setSource: func(s *Source, tier int) { s.Slack.AllowedUsers = [][]string{{"UG"}, {"UF"}, {"UE"}, {"UFL"}}[tier] },
			get:       func(rt Runtime) any { return rt.Slack.AllowedUsers },
			want:      func(tier int) any { return [][]string{{"UG"}, {"UF"}, {"UE"}, {"UFL"}}[tier] },
		},
		{
			path:      "Slack.AllowedChannels",
			sensitive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.Slack.AllowedChannels = [][]string{{"CG"}, {"CF"}, {"CE"}, {"CFL"}}[tier]
			},
			setSource: func(s *Source, tier int) { s.Slack.AllowedChannels = [][]string{{"CG"}, {"CF"}, {"CE"}, {"CFL"}}[tier] },
			get:       func(rt Runtime) any { return rt.Slack.AllowedChannels },
			want:      func(tier int) any { return [][]string{{"CG"}, {"CF"}, {"CE"}, {"CFL"}}[tier] },
		},
		{
			path:      "Slack.Assistant",
			setFile:   func(fc *fileConfig, tier int) { fc.Slack.Assistant = boolPtr([]bool{false, true, false, true}[tier]) },
			setSource: func(s *Source, tier int) { s.Slack.Assistant = boolPtr([]bool{false, true, false, true}[tier]) },
			get:       func(rt Runtime) any { return rt.Slack.Assistant },
			want:      func(tier int) any { return []bool{false, true, false, true}[tier] },
		},
		{
			path:      "Heartbeat.Enabled",
			setFile:   func(fc *fileConfig, tier int) { fc.Heartbeat.Enabled = boolPtr([]bool{true, false, true, false}[tier]) },
			setSource: func(s *Source, tier int) { s.Heartbeat.Enabled = boolPtr([]bool{true, false, true, false}[tier]) },
			get:       func(rt Runtime) any { return rt.Heartbeat.Enabled },
			want:      func(tier int) any { return []bool{true, false, true, false}[tier] },
		},
		{
			path:    "Heartbeat.Interval",
			setFile: func(fc *fileConfig, tier int) { fc.Heartbeat.Interval = []string{"2m", "3m", "4m", "5m"}[tier] },
			setSource: func(s *Source, tier int) {
				s.Heartbeat.Interval = durationPtr([]time.Duration{2 * time.Minute, 3 * time.Minute, 4 * time.Minute, 5 * time.Minute}[tier])
			},
			get: func(rt Runtime) any { return rt.Heartbeat.Interval },
			want: func(tier int) any {
				return []time.Duration{2 * time.Minute, 3 * time.Minute, 4 * time.Minute, 5 * time.Minute}[tier]
			},
		},
		{
			path:      "Log.File",
			setFile:   func(fc *fileConfig, tier int) { fc.Log.File = []string{"g.log", "f.log", "e.log", "fl.log"}[tier] },
			setSource: func(s *Source, tier int) { s.Log.File = []string{"g.log", "f.log", "e.log", "fl.log"}[tier] },
			get:       func(rt Runtime) any { return rt.Log.File },
			want:      func(tier int) any { return []string{"g.log", "f.log", "e.log", "fl.log"}[tier] },
		},
		{
			path:      "Log.Level",
			setFile:   func(fc *fileConfig, tier int) { fc.Log.Level = []string{"debug", "warn", "error", "trace"}[tier] },
			setSource: func(s *Source, tier int) { s.Log.Level = []string{"debug", "warn", "error", "trace"}[tier] },
			get:       func(rt Runtime) any { return rt.Log.Level },
			want:      func(tier int) any { return []string{"debug", "warn", "error", "trace"}[tier] },
		},
		{
			path: "Chat.ShowHelpOnStart",
			setFile: func(fc *fileConfig, tier int) {
				fc.Chat.ShowHelpOnStart = boolPtr([]bool{false, true, false, true}[tier])
			},
			setSource: func(s *Source, tier int) { s.Chat.ShowHelpOnStart = boolPtr([]bool{false, true, false, true}[tier]) },
			get:       func(rt Runtime) any { return rt.Chat.ShowHelpOnStart },
			want:      func(tier int) any { return []bool{false, true, false, true}[tier] },
		},
		{
			path:      "Session.Enabled",
			setFile:   func(fc *fileConfig, tier int) { fc.Session.Enabled = boolPtr([]bool{false, true, false, true}[tier]) },
			setSource: func(s *Source, tier int) { s.Session.Enabled = boolPtr([]bool{false, true, false, true}[tier]) },
			get:       func(rt Runtime) any { return rt.Session.Enabled },
			want:      func(tier int) any { return []bool{false, true, false, true}[tier] },
		},
		{
			path: "Session.Dir",
			setFile: func(fc *fileConfig, tier int) {
				fc.Session.Dir = []string{"/g-sess", "/f-sess", "/e-sess", "/fl-sess"}[tier]
			},
			setSource: func(s *Source, tier int) { s.Session.Dir = []string{"/g-sess", "/f-sess", "/e-sess", "/fl-sess"}[tier] },
			get:       func(rt Runtime) any { return rt.Session.Dir },
			want:      func(tier int) any { return []string{"/g-sess", "/f-sess", "/e-sess", "/fl-sess"}[tier] },
		},
		{
			path: "Session.AutoCompact",
			setFile: func(fc *fileConfig, tier int) {
				fc.Session.AutoCompact = boolPtr([]bool{false, true, false, true}[tier])
			},
			setSource: func(s *Source, tier int) { s.Session.AutoCompact = boolPtr([]bool{false, true, false, true}[tier]) },
			get:       func(rt Runtime) any { return rt.Session.AutoCompact },
			want:      func(tier int) any { return []bool{false, true, false, true}[tier] },
		},
		{
			path:      "Session.CompactThresholdTurns",
			setFile:   func(fc *fileConfig, tier int) { fc.Session.CompactThresholdTurns = intPtr([]int{21, 22, 23, 24}[tier]) },
			setSource: func(s *Source, tier int) { s.Session.CompactThresholdTurns = intPtr([]int{21, 22, 23, 24}[tier]) },
			get:       func(rt Runtime) any { return rt.Session.CompactThresholdTurns },
			want:      func(tier int) any { return []int{21, 22, 23, 24}[tier] },
		},
		{
			path:      "Session.CompactKeepTurns",
			setFile:   func(fc *fileConfig, tier int) { fc.Session.CompactKeepTurns = intPtr([]int{11, 12, 13, 14}[tier]) },
			setSource: func(s *Source, tier int) { s.Session.CompactKeepTurns = intPtr([]int{11, 12, 13, 14}[tier]) },
			get:       func(rt Runtime) any { return rt.Session.CompactKeepTurns },
			want:      func(tier int) any { return []int{11, 12, 13, 14}[tier] },
		},
		{
			path: "Session.CompactThresholdTokens",
			setFile: func(fc *fileConfig, tier int) {
				fc.Session.CompactThresholdTokens = intPtr([]int{5001, 5002, 5003, 5004}[tier])
			},
			setSource: func(s *Source, tier int) {
				s.Session.CompactThresholdTokens = intPtr([]int{5001, 5002, 5003, 5004}[tier])
			},
			get:  func(rt Runtime) any { return rt.Session.CompactThresholdTokens },
			want: func(tier int) any { return []int{5001, 5002, 5003, 5004}[tier] },
		},
		{
			path: "Session.CompactTargetTokens",
			setFile: func(fc *fileConfig, tier int) {
				fc.Session.CompactTargetTokens = intPtr([]int{3001, 3002, 3003, 3004}[tier])
			},
			setSource: func(s *Source, tier int) { s.Session.CompactTargetTokens = intPtr([]int{3001, 3002, 3003, 3004}[tier]) },
			get:       func(rt Runtime) any { return rt.Session.CompactTargetTokens },
			want:      func(tier int) any { return []int{3001, 3002, 3003, 3004}[tier] },
		},
		{
			path:      "Prompt.NoSkills",
			setFile:   func(fc *fileConfig, tier int) { fc.Prompt.NoSkills = boolPtr([]bool{true, false, true, false}[tier]) },
			setSource: func(s *Source, tier int) { s.Prompt.NoSkills = boolPtr([]bool{true, false, true, false}[tier]) },
			get:       func(rt Runtime) any { return rt.Prompt.NoSkills },
			want:      func(tier int) any { return []bool{true, false, true, false}[tier] },
		},
		{
			path:     "Prompt.SkillPaths",
			additive: true,
			setFile: func(fc *fileConfig, tier int) {
				fc.Prompt.SkillPaths = [][]string{{"/g"}, {"/f"}, {"/e"}, {"/fl"}}[tier]
			},
			setSource: func(s *Source, tier int) { s.Prompt.SkillPaths = [][]string{{"/g"}, {"/f"}, {"/e"}, {"/fl"}}[tier] },
			get:       func(rt Runtime) any { return rt.Prompt.SkillPaths },
			want: func(tier int) any {
				return [][]string{
					{"/g"},
					{"/g", "/f"},
					{"/g", "/f", "/e"},
					{"/g", "/f", "/e", "/fl"},
				}[tier]
			},
		},
		{
			path:    "Runtime.CommandTimeout",
			setFile: func(fc *fileConfig, tier int) { fc.Runtime.CommandTimeout = []string{"11s", "12s", "13s", "14s"}[tier] },
			setSource: func(s *Source, tier int) {
				s.Runtime.CommandTimeout = durationPtr([]time.Duration{11 * time.Second, 12 * time.Second, 13 * time.Second, 14 * time.Second}[tier])
			},
			get: func(rt Runtime) any { return rt.CommandTimeout },
			want: func(tier int) any {
				return []time.Duration{11 * time.Second, 12 * time.Second, 13 * time.Second, 14 * time.Second}[tier]
			},
		},
	}

	actualPaths := collectStructLeafPaths(reflect.TypeOf(fileConfig{}), "")
	specSet := make(map[string]bool, len(specs))
	for _, sp := range specs {
		specSet[sp.path] = true
	}
	actualSet := make(map[string]bool, len(actualPaths))
	for _, p := range actualPaths {
		actualSet[p] = true
		if !specSet[p] {
			t.Fatalf("fileConfig field %q is not covered by TestFileConfigExhaustiveMergeParity", p)
		}
	}
	for _, sp := range specs {
		if !actualSet[sp.path] {
			t.Fatalf("spec %q does not correspond to a leaf field in fileConfig", sp.path)
		}
	}

	dir := t.TempDir()
	loadFileConfig := func(t *testing.T, name string, fc fileConfig) Source {
		t.Helper()
		raw, err := json.Marshal(fc)
		if err != nil {
			t.Fatalf("json.Marshal() error = %v", err)
		}
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		src, err := LoadFile(path)
		if err != nil {
			t.Fatalf("LoadFile() error = %v", err)
		}
		return src
	}

	for _, sp := range specs {
		t.Run(sp.path, func(t *testing.T) {
			var gFile, pFile fileConfig
			sp.setFile(&gFile, 0)
			sp.setFile(&pFile, 1)
			globalSrc := loadFileConfig(t, "global-"+sp.path, gFile)
			projectSrc := loadFileConfig(t, "project-"+sp.path, pFile)

			var envSrc, flagSrc Source
			sp.setSource(&envSrc, 2)
			sp.setSource(&flagSrc, 3)

			// Tier 0: GlobalFile overrides Defaults.
			rt0 := Resolve(Sources{
				Defaults:   DefaultSource(),
				GlobalFile: globalSrc,
			})
			if got, want := sp.get(rt0), sp.want(0); !reflect.DeepEqual(got, want) {
				t.Fatalf("GlobalFile: got %#v, want %#v", got, want)
			}

			// Tier 1 (trusted): ProjectFile overrides GlobalFile.
			rt1Trusted := Resolve(Sources{
				Defaults:           DefaultSource(),
				GlobalFile:         globalSrc,
				File:               projectSrc,
				TrustProjectConfig: true,
			})
			if got, want := sp.get(rt1Trusted), sp.want(1); !reflect.DeepEqual(got, want) {
				t.Fatalf("Trusted File: got %#v, want %#v", got, want)
			}

			// Tier 1 (untrusted): Sensitive fields stay at GlobalFile; non-sensitive merge.
			rt1Untrusted := Resolve(Sources{
				Defaults:   DefaultSource(),
				GlobalFile: globalSrc,
				File:       projectSrc,
			})
			wantUntrusted := sp.want(1)
			if sp.sensitive {
				wantUntrusted = sp.want(0)
			}
			if got := sp.get(rt1Untrusted); !reflect.DeepEqual(got, wantUntrusted) {
				t.Fatalf("Untrusted File (sensitive=%v): got %#v, want %#v", sp.sensitive, got, wantUntrusted)
			}

			// Tier 2: Env overrides trusted ProjectFile.
			rt2 := Resolve(Sources{
				Defaults:           DefaultSource(),
				GlobalFile:         globalSrc,
				File:               projectSrc,
				Env:                envSrc,
				TrustProjectConfig: true,
			})
			if got, want := sp.get(rt2), sp.want(2); !reflect.DeepEqual(got, want) {
				t.Fatalf("Env: got %#v, want %#v", got, want)
			}

			// Tier 3: Flags overrides Env.
			rt3 := Resolve(Sources{
				Defaults:           DefaultSource(),
				GlobalFile:         globalSrc,
				File:               projectSrc,
				Env:                envSrc,
				Flags:              flagSrc,
				TrustProjectConfig: true,
			})
			if got, want := sp.get(rt3), sp.want(3); !reflect.DeepEqual(got, want) {
				t.Fatalf("Flags: got %#v, want %#v", got, want)
			}
		})
	}
}

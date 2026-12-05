package command

import (
	"reflect"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want any
	}{
		{
			name: "empty args becomes chat",
			args: nil,
			want: Chat{},
		},
		{
			name: "flags only becomes chat",
			args: []string{"--continue"},
			want: Chat{
				Session: SessionOptions{
					Continue: true,
				},
			},
		},
		{
			name: "explicit help",
			args: []string{"help"},
			want: Help{},
		},
		{
			name: "dash help",
			args: []string{"-h"},
			want: Help{},
		},
		{
			name: "doctor",
			args: []string{"doctor"},
			want: Doctor{},
		},
		{
			name: "chat",
			args: []string{"chat"},
			want: Chat{},
		},
		{
			name: "serve",
			args: []string{"serve"},
			want: Serve{},
		},
		{
			name: "attach",
			args: []string{"attach", "run-000001"},
			want: Attach{RunID: "run-000001"},
		},
		{
			name: "telegram",
			args: []string{"telegram"},
			want: Telegram{},
		},
		{
			name: "auth login",
			args: []string{"auth", "login", "openai-codex"},
			want: AuthLogin{Provider: "openai-codex"},
		},
		{
			name: "auth logout",
			args: []string{"auth", "logout", "openai-codex"},
			want: AuthLogout{Provider: "openai-codex"},
		},
		{
			name: "auth status",
			args: []string{"auth", "status", "openai-codex"},
			want: AuthStatus{Provider: "openai-codex"},
		},
		{
			name: "telegram poll once",
			args: []string{"telegram", "--poll-once"},
			want: Telegram{PollOnce: true},
		},
		{
			name: "run prompt",
			args: []string{"run", "hi", "there"},
			want: Run{Prompt: "hi there"},
		},
		{
			name: "session flags",
			args: []string{"--continue", "--session", "/tmp/a.jsonl", "--fork", "/tmp/b.jsonl", "chat"},
			want: Chat{
				Session: SessionOptions{
					Continue: true,
					Session:  "/tmp/a.jsonl",
					Fork:     "/tmp/b.jsonl",
				},
			},
		},
		{
			name: "config flags",
			args: []string{
				"--config", "/tmp/config.json",
				"--provider", "openai-codex",
				"--model", "flag-model",
				"--gemini-endpoint", "https://example.test",
				"--openai-codex-endpoint", "https://chatgpt.example.test/backend-api",
				"--openai-codex-auth-base-url", "https://auth.example.test",
				"--openai-codex-client-id", "client-123",
				"--openai-codex-originator", "fritz-test",
				"--openai-codex-redirect-url", "http://localhost:2455/auth/callback",
				"--telegram-endpoint", "https://telegram.example.test",
				"--telegram-poll-timeout", "25s",
				"--telegram-pairing-token", "pair-secret",
				"--telegram-allow-user", "7",
				"--telegram-allow-user", "8",
				"--telegram-training-db", "/data/training.db",
				"--heartbeat=true",
				"--heartbeat-interval", "2m",
				"--log-file", "/tmp/agent.jsonl",
				"--log-level", "debug",
				"--session-dir", "/tmp/sessions",
				"--chat-help=false",
				"--auto-compact=false",
				"--compact-threshold", "11",
				"--compact-keep", "5",
				"--compact-threshold-tokens", "4096",
				"--compact-target-tokens", "2048",
				"--command-timeout", "45s",
				"--skill", "/tmp/skill-a",
				"--skill", "/tmp/skill-b",
				"--no-skills",
				"--server", "http://127.0.0.1:8080",
				"--observe-socket", "/tmp/fritz.sock",
				"--gateway-session", "telegram:dm:7",
				"--listen", ":9000",
				"doctor",
			},
			want: Doctor{
				Config: ConfigOptions{
					Path:                   "/tmp/config.json",
					Provider:               "openai-codex",
					ModelID:                "flag-model",
					GeminiEndpoint:         "https://example.test",
					OpenAICodexEndpoint:    "https://chatgpt.example.test/backend-api",
					OpenAICodexAuthBaseURL: "https://auth.example.test",
					OpenAICodexClientID:    "client-123",
					OpenAICodexOriginator:  "fritz-test",
					OpenAICodexRedirectURL: "http://localhost:2455/auth/callback",
					TelegramEndpoint:       "https://telegram.example.test",
					TelegramPollTimeout:    durationPtr(25 * time.Second),
					TelegramPairingToken:   "pair-secret",
					TelegramAllowedUsers:   []string{"7", "8"},
					TelegramTrainingDBPath: "/data/training.db",
					HeartbeatEnabled:       boolPtr(true),
					HeartbeatInterval:      durationPtr(2 * time.Minute),
					LogFile:                "/tmp/agent.jsonl",
					LogLevel:               "debug",
					SessionDir:             "/tmp/sessions",
					ChatHelp:               boolPtr(false),
					AutoCompact:            boolPtr(false),
					CompactThresholdTurns:  intPtr(11),
					CompactKeepTurns:       intPtr(5),
					CompactThresholdTokens: intPtr(4096),
					CompactTargetTokens:    intPtr(2048),
					CommandTimeout:         durationPtr(45 * time.Second),
					SkillPaths:             []string{"/tmp/skill-a", "/tmp/skill-b"},
					NoSkills:               boolPtr(true),
					ServerURL:              "http://127.0.0.1:8080",
					ObserveSocket:          "/tmp/fritz.sock",
					GatewaySession:         "telegram:dm:7",
					ListenAddr:             ":9000",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.args)
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Parse() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "unknown command",
			args:    []string{"nope"},
			wantErr: `unknown command "nope"`,
		},
		{
			name:    "missing prompt",
			args:    []string{"run"},
			wantErr: "missing prompt",
		},
		{
			name:    "reject run chat",
			args:    []string{"run", "chat"},
			wantErr: `use "fritz chat" for interactive mode`,
		},
		{
			name:    "missing session path",
			args:    []string{"--session"},
			wantErr: "missing session path",
		},
		{
			name:    "missing fork path",
			args:    []string{"--fork"},
			wantErr: "missing fork path",
		},
		{
			name:    "missing config path",
			args:    []string{"--config"},
			wantErr: "missing config path",
		},
		{
			name:    "missing provider",
			args:    []string{"--provider"},
			wantErr: "missing provider",
		},
		{
			name:    "invalid heartbeat bool",
			args:    []string{"--heartbeat=maybe", "doctor"},
			wantErr: `invalid bool for --heartbeat: "maybe"`,
		},
		{
			name:    "invalid heartbeat interval",
			args:    []string{"--heartbeat-interval", "later", "doctor"},
			wantErr: `invalid duration for --heartbeat-interval: "later"`,
		},
		{
			name:    "missing log file",
			args:    []string{"--log-file"},
			wantErr: "missing log file",
		},
		{
			name:    "missing log level",
			args:    []string{"--log-level"},
			wantErr: "missing log level",
		},
		{
			name:    "missing telegram allow user",
			args:    []string{"--telegram-allow-user"},
			wantErr: "missing telegram allow user",
		},
		{
			name:    "missing telegram pairing token",
			args:    []string{"--telegram-pairing-token"},
			wantErr: "missing telegram pairing token",
		},
		{
			name:    "missing telegram training database path",
			args:    []string{"--telegram-training-db"},
			wantErr: "missing telegram training database path",
		},
		{
			name:    "invalid telegram poll timeout",
			args:    []string{"--telegram-poll-timeout", "later", "doctor"},
			wantErr: `invalid duration for --telegram-poll-timeout: "later"`,
		},
		{
			name:    "invalid chat help",
			args:    []string{"--chat-help=maybe", "doctor"},
			wantErr: `invalid bool for --chat-help: "maybe"`,
		},
		{
			name:    "invalid compact threshold",
			args:    []string{"--compact-threshold", "nope", "doctor"},
			wantErr: `invalid int for --compact-threshold: "nope"`,
		},
		{
			name:    "invalid command timeout",
			args:    []string{"--command-timeout", "later", "doctor"},
			wantErr: `invalid duration for --command-timeout: "later"`,
		},
		{
			name:    "missing skill path",
			args:    []string{"--skill"},
			wantErr: "missing skill path",
		},
		{
			name:    "telegram bad arg",
			args:    []string{"telegram", "--bad"},
			wantErr: `unknown telegram arg "--bad"`,
		},
		{
			name:    "missing auth subcommand",
			args:    []string{"auth"},
			wantErr: `missing auth subcommand; use "fritz auth login <provider>", "fritz auth logout <provider>", or "fritz auth status [provider]"`,
		},
		{
			name:    "missing auth provider",
			args:    []string{"auth", "login"},
			wantErr: "missing auth provider",
		},
		{
			name:    "unknown auth subcommand",
			args:    []string{"auth", "nope"},
			wantErr: `unknown auth subcommand "nope"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(tt.args)
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("Parse() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func boolPtr(v bool) *bool { return &v }

func intPtr(v int) *int { return &v }

func durationPtr(v time.Duration) *time.Duration { return &v }

func TestParseBug50AndRef07Regressions(t *testing.T) {
	t.Run("flag=value after subcommand", func(t *testing.T) {
		got, err := Parse([]string{"chat", "--model=gpt-5"})
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		chatCmd, ok := got.(Chat)
		if !ok {
			t.Fatalf("Parse() = %T, want Chat", got)
		}
		if chatCmd.Config.ModelID != "gpt-5" {
			t.Fatalf("ModelID = %q, want gpt-5", chatCmd.Config.ModelID)
		}
	})

	t.Run("unknown flag after serve rejected", func(t *testing.T) {
		if _, err := Parse([]string{"serve", "--bogus"}); err == nil {
			t.Fatal("expected error for unknown flag after serve")
		}
		if _, err := Parse([]string{"serve", "--port", "9000"}); err == nil {
			t.Fatal("expected error for unknown --port flag after serve")
		}
	})

	t.Run("run stops flag parsing at prompt boundary", func(t *testing.T) {
		got, err := Parse([]string{"run", "--model=gpt-5", "explain", "--model", "flag", "--bogus", "-h"})
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		want := Run{
			Prompt: "explain --model flag --bogus -h",
			Config: ConfigOptions{ModelID: "gpt-5"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Parse() = %#v, want %#v", got, want)
		}
	})

	t.Run("run double-dash allows prompt starting with dash", func(t *testing.T) {
		got, err := Parse([]string{"run", "--model=gpt-5", "--", "--continue", "-h", "hello"})
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		want := Run{
			Prompt: "--continue -h hello",
			Config: ConfigOptions{ModelID: "gpt-5"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Parse() = %#v, want %#v", got, want)
		}
	})

	t.Run("flag=value across all types before and after subcommands", func(t *testing.T) {
		got, err := Parse([]string{
			"doctor",
			"--config=/tmp/cfg.json",
			"--provider=openai-codex",
			"--model=gpt-5.4",
			"--gemini-endpoint=https://example.test?a=1&b=2",
			"--openai-codex-endpoint=https://chatgpt.test/backend-api",
			"--openai-codex-auth-base-url=https://auth.test",
			"--openai-codex-client-id=cid=1",
			"--openai-codex-originator=orig",
			"--openai-codex-redirect-url=http://localhost:1455/cb?x=1",
			"--telegram-bot-token=tg-tok",
			"--telegram-endpoint=https://tg.test",
			"--telegram-poll-timeout=15s",
			"--telegram-pairing-token=pair",
			"--telegram-allow-user=7",
			"--telegram-allow-user=8",
			"--telegram-training-db=/tmp/train.db",
			"--slack-bot-token=sb-tok",
			"--slack-app-token=sa-tok",
			"--slack-endpoint=https://slack.test",
			"--slack-allow-user=U1",
			"--slack-allow-channel=C1",
			"--slack-assistant=false",
			"--heartbeat",
			"--heartbeat-interval=3m",
			"--log-file=/tmp/a.jsonl",
			"--log-level=warn",
			"--server=http://127.0.0.1:8080",
			"--observe-socket=/tmp/fritz.sock",
			"--gateway-session=telegram:dm:7",
			"--listen=:9090",
			"--session-dir=/tmp/sess",
			"--chat-help",
			"--auto-compact",
			"--compact-threshold=15",
			"--compact-keep=6",
			"--compact-threshold-tokens=8192",
			"--compact-target-tokens=4096",
			"--command-timeout=20s",
			"--skill=/s1",
			"--skill=/s2",
			"--no-skills=false",
		})
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		want := Doctor{
			Config: ConfigOptions{
				Path:                   "/tmp/cfg.json",
				Provider:               "openai-codex",
				ModelID:                "gpt-5.4",
				GeminiEndpoint:         "https://example.test?a=1&b=2",
				OpenAICodexEndpoint:    "https://chatgpt.test/backend-api",
				OpenAICodexAuthBaseURL: "https://auth.test",
				OpenAICodexClientID:    "cid=1",
				OpenAICodexOriginator:  "orig",
				OpenAICodexRedirectURL: "http://localhost:1455/cb?x=1",
				TelegramBotToken:       "tg-tok",
				TelegramEndpoint:       "https://tg.test",
				TelegramPollTimeout:    durationPtr(15 * time.Second),
				TelegramPairingToken:   "pair",
				TelegramAllowedUsers:   []string{"7", "8"},
				TelegramTrainingDBPath: "/tmp/train.db",
				SlackBotToken:          "sb-tok",
				SlackAppToken:          "sa-tok",
				SlackEndpoint:          "https://slack.test",
				SlackAllowedUsers:      []string{"U1"},
				SlackAllowedChannels:   []string{"C1"},
				SlackAssistantEnabled:  boolPtr(false),
				HeartbeatEnabled:       boolPtr(true),
				HeartbeatInterval:      durationPtr(3 * time.Minute),
				LogFile:                "/tmp/a.jsonl",
				LogLevel:               "warn",
				ServerURL:              "http://127.0.0.1:8080",
				ObserveSocket:          "/tmp/fritz.sock",
				GatewaySession:         "telegram:dm:7",
				ListenAddr:             ":9090",
				SessionDir:             "/tmp/sess",
				ChatHelp:               boolPtr(true),
				AutoCompact:            boolPtr(true),
				CompactThresholdTurns:  intPtr(15),
				CompactKeepTurns:       intPtr(6),
				CompactThresholdTokens: intPtr(8192),
				CompactTargetTokens:    intPtr(4096),
				CommandTimeout:         durationPtr(20 * time.Second),
				SkillPaths:             []string{"/s1", "/s2"},
				NoSkills:               boolPtr(false),
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Parse() = %#v\nwant %#v", got, want)
		}
	})

	t.Run("session flag=value forms on chat and run", func(t *testing.T) {
		got, err := Parse([]string{
			"chat",
			"--continue=true",
			"--session=/tmp/s.jsonl",
			"--fork=/tmp/f.jsonl",
			"--no-session=false",
			"--new-session=true",
		})
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		want := Chat{
			Session: SessionOptions{
				Continue:   true,
				Session:    "/tmp/s.jsonl",
				Fork:       "/tmp/f.jsonl",
				NoSession:  false,
				NewSession: true,
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Parse() = %#v, want %#v", got, want)
		}
	})

	t.Run("subcommand flags after positional args on attach and auth", func(t *testing.T) {
		gotAttach, err := Parse([]string{"attach", "run-42", "--observe-socket=/tmp/o.sock"})
		if err != nil {
			t.Fatalf("Parse(attach) error = %v", err)
		}
		if !reflect.DeepEqual(gotAttach, Attach{RunID: "run-42", Config: ConfigOptions{ObserveSocket: "/tmp/o.sock"}}) {
			t.Fatalf("Parse(attach) = %#v", gotAttach)
		}

		gotAuth, err := Parse([]string{"auth", "login", "openai-codex", "--openai-codex-client-id=cid"})
		if err != nil {
			t.Fatalf("Parse(auth) error = %v", err)
		}
		if !reflect.DeepEqual(gotAuth, AuthLogin{Provider: "openai-codex", Config: ConfigOptions{OpenAICodexClientID: "cid"}}) {
			t.Fatalf("Parse(auth) = %#v", gotAuth)
		}
	})

	t.Run("early help recognition across subcommands", func(t *testing.T) {
		cases := [][]string{
			{"help"},
			{"-h"},
			{"--help"},
			{"--config=/missing.json", "--help"},
			{"chat", "--help"},
			{"doctor", "-h"},
			{"serve", "--help"},
			{"attach", "-h"},
			{"telegram", "--help"},
			{"auth", "--help"},
			{"run", "--help"},
		}
		for _, args := range cases {
			got, err := Parse(args)
			if err != nil {
				t.Fatalf("Parse(%v) error = %v", args, err)
			}
			if _, ok := got.(Help); !ok {
				t.Fatalf("Parse(%v) = %T, want Help", args, got)
			}
		}

		// Prompt after -- or after first prompt word must NOT trigger help.
		got1, err := Parse([]string{"run", "--", "--help"})
		if err != nil || !reflect.DeepEqual(got1, Run{Prompt: "--help"}) {
			t.Fatalf("Parse(run -- --help) = (%#v, %v)", got1, err)
		}
		got2, err := Parse([]string{"run", "explain", "--help"})
		if err != nil || !reflect.DeepEqual(got2, Run{Prompt: "explain --help"}) {
			t.Fatalf("Parse(run explain --help) = (%#v, %v)", got2, err)
		}
		got3, err := Parse([]string{"run", "-"})
		if err != nil || !reflect.DeepEqual(got3, Run{Prompt: "-"}) {
			t.Fatalf("Parse(run -) = (%#v, %v)", got3, err)
		}
	})

	t.Run("subcommand flag scoping and unknown flags/args errors", func(t *testing.T) {
		errCases := []struct {
			name string
			args []string
		}{
			{name: "unknown top-level flag", args: []string{"--bogus"}},
			{name: "unknown flag with eq", args: []string{"chat", "--bogus=1"}},
			{name: "unknown flag after doctor", args: []string{"doctor", "--bogus"}},
			{name: "unknown flag after help", args: []string{"help", "--bogus"}},
			{name: "unknown flag after attach", args: []string{"attach", "run-1", "--bogus"}},
			{name: "unknown flag after auth", args: []string{"auth", "status", "--bogus"}},
			{name: "unknown flag before run prompt", args: []string{"run", "--bogus", "hello"}},
			{name: "unexpected arg after doctor", args: []string{"doctor", "extra"}},
			{name: "unexpected arg after chat", args: []string{"chat", "extra"}},
			{name: "unexpected arg after serve", args: []string{"serve", "extra"}},
			{name: "unexpected arg after help", args: []string{"help", "extra"}},
			{name: "unexpected arg after attach", args: []string{"attach", "r1", "r2"}},
			{name: "unexpected arg after auth login", args: []string{"auth", "login", "openai-codex", "extra"}},
			{name: "unexpected arg after auth logout", args: []string{"auth", "logout", "openai-codex", "extra"}},
			{name: "unexpected arg after auth status", args: []string{"auth", "status", "openai-codex", "extra"}},
			{name: "session flag before serve", args: []string{"--continue", "serve"}},
			{name: "session flag after serve", args: []string{"serve", "--continue"}},
			{name: "session flag before doctor", args: []string{"--session=/tmp/a.jsonl", "doctor"}},
			{name: "session flag after doctor", args: []string{"doctor", "--no-session"}},
			{name: "session flag after attach", args: []string{"attach", "--continue"}},
			{name: "session flag after telegram", args: []string{"telegram", "--continue"}},
			{name: "session flag after auth", args: []string{"auth", "status", "--continue"}},
			{name: "poll-once on chat", args: []string{"chat", "--poll-once"}},
			{name: "poll-once on serve", args: []string{"serve", "--poll-once"}},
			{name: "poll-once invalid bool on telegram", args: []string{"telegram", "--poll-once=maybe"}},
			{name: "invalid int with eq", args: []string{"chat", "--compact-threshold=abc"}},
			{name: "invalid duration with eq", args: []string{"chat", "--command-timeout=nope"}},
		}
		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := Parse(tc.args)
				if err == nil {
					t.Fatalf("Parse(%v) = %#v, want error", tc.args, got)
				}
			})
		}
	})

	t.Run("ParseTelegramProcess and ParseSlackProcess", func(t *testing.T) {
		tg, err := ParseTelegramProcess([]string{"--model=gpt-5", "--poll-once=true", "--telegram-allow-user=7"})
		if err != nil {
			t.Fatalf("ParseTelegramProcess() error = %v", err)
		}
		if !tg.PollOnce || tg.Config.ModelID != "gpt-5" || !reflect.DeepEqual(tg.Config.TelegramAllowedUsers, []string{"7"}) {
			t.Fatalf("ParseTelegramProcess() = %#v", tg)
		}
		if _, err := ParseTelegramProcess([]string{"--bogus"}); err == nil {
			t.Fatal("expected error for unknown telegram flag")
		}
		if _, err := ParseTelegramProcess([]string{"--continue"}); err == nil {
			t.Fatal("expected error for session flag on telegram process")
		}

		sl, err := ParseSlackProcess([]string{"--model=gpt-5", "--slack-assistant=false", "--slack-allow-channel=C1"})
		if err != nil {
			t.Fatalf("ParseSlackProcess() error = %v", err)
		}
		if sl.Config.ModelID != "gpt-5" || sl.Config.SlackAssistantEnabled == nil || *sl.Config.SlackAssistantEnabled || !reflect.DeepEqual(sl.Config.SlackAllowedChannels, []string{"C1"}) {
			t.Fatalf("ParseSlackProcess() = %#v", sl)
		}
		if _, err := ParseSlackProcess([]string{"--poll-once"}); err == nil {
			t.Fatal("expected error for --poll-once on slack process")
		}
		if _, err := ParseSlackProcess([]string{"--bogus"}); err == nil {
			t.Fatal("expected error for unknown slack flag")
		}
	})
}

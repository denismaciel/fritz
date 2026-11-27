# fritz

A small, self-contained coding agent written in Go, with an interactive terminal UI, HTTP streaming server, and native Telegram and Slack gateways.

This repository builds three binaries:

- `fritz` — CLI agent, interactive terminal UI, and HTTP server
- `fritz-telegram` — Telegram bot gateway
- `fritz-slack` — Slack Socket Mode gateway

## Install

Run directly with Nix:

```sh
nix run github:denismaciel/fritz -- --help
nix run github:denismaciel/fritz#fritz-telegram -- --help
nix run github:denismaciel/fritz#fritz-slack -- --help
```

Or build and install locally from a checkout (requires Go 1.25+ and a C compiler for SQLite):

```sh
make install   # installs bin/fritz to ~/.local/bin (override with PREFIX=...)
```

## Quick start

Configure a model provider — Gemini (default) via `GEMINI_API_KEY`, or OpenAI Codex via subscription OAuth (`fritz auth login openai-codex`):

```sh
export GEMINI_API_KEY="..."
fritz doctor                    # verify provider, model, and session paths
fritz run "summarize README.md" # one-shot prompt
fritz chat                      # interactive terminal UI (or line mode when piped)
```

## Usage

### Agent CLI (`fritz`)

```sh
fritz doctor                      # check provider, model, auth, and session config
fritz run "<prompt>"              # run one prompt and stream output
fritz chat                        # interactive session (TUI on TTY)
fritz --continue chat             # resume the previous session
fritz serve --listen :8080        # start the AG-UI HTTP streaming server
fritz attach [run-id]             # attach to a running gateway/observe session
fritz auth login openai-codex     # OAuth login for OpenAI Codex
fritz auth status [provider]      # inspect stored credentials
fritz auth logout openai-codex    # remove stored credentials
```

Session flags: `--continue` / `-c`, `--session <path>`, `--fork <path>`, `--new-session`, `--no-session`.
Common config flags: `--provider <gemini|openai-codex>`, `--model <id>`, `--config <path>`, `--command-timeout <duration>`, `--skill <path>`, `--no-skills`. Run `fritz --help` for the full flag list.

### Telegram gateway (`fritz-telegram`)

Requires `TELEGRAM_BOT_TOKEN` (optional `FRITZ_TELEGRAM_ALLOWED_USERS`, `FRITZ_TELEGRAM_PAIRING_TOKEN`, `FRITZ_TELEGRAM_ENDPOINT`, `FRITZ_TRAINING_DB`):

```sh
fritz-telegram --help
fritz-telegram
```

- Supports `--poll-once` for single-poll testing and `/clear` to reset a chat session.
- Setting `FRITZ_TRAINING_DB` (or `telegram.trainingDbPath` in config) enables model-free `/training` (`/training today`) and `/training week` (`/training_week`) commands backed by a training SQLite database, registered in the bot's Telegram command menu on startup.

### Slack gateway (`fritz-slack`)

Native Slack Socket Mode + Web API gateway. Requires `SLACK_BOT_TOKEN` and `SLACK_APP_TOKEN` (optional `FRITZ_SLACK_ENDPOINT`, `FRITZ_SLACK_ALLOWED_USERS`, `FRITZ_SLACK_ALLOWED_CHANNELS`, `FRITZ_SLACK_ASSISTANT_ENABLED`):

```sh
fritz-slack --help
fritz-slack
```

Features:

- Direct-message and thread routing through Fritz ingress/session state
- Assistant thread context persistence and streamed replies (`chat.startStream` / `chat.appendStream` / `chat.stopStream`)
- Run-scoped file uploads via Slack external upload APIs
- Native `/clear` session reset

## Configuration

Settings load in increasing precedence:

1. Built-in defaults (provider `gemini`, model `gemini-3-flash-preview`; or `gpt-5.4-high-reasoning` for `openai-codex`)
2. Global config (`$XDG_CONFIG_HOME/fritz/config.json` or `~/.config/fritz/config.json`)
3. Project config (`.fritz/config.json`, or `--config <path>`)
4. Environment variables (`GEMINI_API_KEY`, `FRITZ_PROVIDER`, `FRITZ_MODEL`, etc.)
5. Command-line flags

See [docs/openai-codex-subscription-auth.md](docs/openai-codex-subscription-auth.md) for OpenAI Codex auth setup and [docs/README.md](docs/README.md) for design docs and runbooks.

## Development

See [docs/development.md](docs/development.md) for local setup, building all binaries, and running checks and tests.

## License

MIT. See [LICENSE](LICENSE).

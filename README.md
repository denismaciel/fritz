# fritz

A small coding agent written in Go.

This repo builds these binaries:

- `fritz` — CLI agent
- `fritz-telegram` — Telegram gateway for `fritz`
- `fritz-slack` — Slack Socket Mode gateway for `fritz`
- `fritz-codex-telegram` — Python Telegram gateway backed by the Codex SDK

## Quick start

```sh
nix run github:denismaciel/fritz -- --help
nix run github:denismaciel/fritz#fritz-telegram -- --help
nix run github:denismaciel/fritz#fritz-slack -- --help
nix run github:denismaciel/fritz#fritz-codex-telegram
```

Or install locally:

```sh
make install
```

## Development

```sh
nix develop
make test
make build
uv run pytest
```

Run a real SDK smoke test with the same Codex home used by the CLI:

```sh
FRITZ_WORKSPACE=/home/denis/fritz \
CODEX_HOME=/home/denis/.codex \
FRITZ_CODEX_BIN=/path/to/codex \
fritz-codex-smoke
```

The gateway starts and resumes persistent Codex threads under `CODEX_HOME`.
Production settings on Cata are:

```sh
FRITZ_WORKSPACE=/home/denis/fritz
CODEX_HOME=/home/denis/.codex
FRITZ_CODEX_BIN=/etc/profiles/per-user/denis/bin/codex
FRITZ_MODEL=gpt-5.6-sol
FRITZ_REASONING_EFFORT=high
```

Codex turns use `danger-full-access` and approval mode `never`. `/thread` returns
the thread ID and a fully qualified `codex resume` command, allowing the Telegram
conversation to be continued in the interactive CLI. Telegram offsets,
allowlists, pairings, and group context reuse the existing Go gateway state.

For the NixOS service, select the Codex package and put the Codex binary on the
service path explicitly:

```nix
services.fritzTelegram = {
  package = inputs.fritz.packages.${pkgs.stdenv.hostPlatform.system}.fritz-codex-telegram;
  extraPackages = [ inputs.self.packages.${pkgs.stdenv.hostPlatform.system}.codex ];
  extraEnvironment = {
    CODEX_HOME = "/home/denis/.codex";
    FRITZ_CODEX_BIN = "${inputs.self.packages.${pkgs.stdenv.hostPlatform.system}.codex}/bin/codex";
    FRITZ_MODEL = "gpt-5.6-sol";
    FRITZ_REASONING_EFFORT = "high";
    FRITZ_WORKSPACE = "/home/denis/fritz";
  };
};
```

## Usage

```sh
fritz --help
fritz doctor
fritz run "hi"
fritz chat
fritz-telegram --help
fritz-slack --help
```

## Config

Configuration is loaded from, in order:

- `.fritz/config.json`
- environment variables
- command-line flags

Infra outside this repo: NixOS services, Telegram secrets, and host-specific config.

## Slack gateway

`fritz-slack` is the native Slack transport. It uses Slack Socket Mode and the Slack Web API directly instead of a separate Slack-side wrapper.

Required env/config:

- `SLACK_BOT_TOKEN`
- `SLACK_APP_TOKEN`
- optional `FRITZ_SLACK_ENDPOINT`
- optional `FRITZ_SLACK_ALLOWED_USERS`
- optional `FRITZ_SLACK_ALLOWED_CHANNELS`
- optional `FRITZ_SLACK_ASSISTANT_ENABLED`

Typical local run:

```sh
fritz-slack --help
fritz-slack
```

Current behavior:

- native DM + thread routing through Fritz ingress/session state
- assistant thread context persistence and assistant API calls
- streamed Slack replies via `chat.startStream` / `chat.appendStream` / `chat.stopStream`
- run-scoped file upload via Slack external upload APIs
- native `/clear` session reset

## Telegram training plan command

Set `FRITZ_TRAINING_DB` (or `telegram.trainingDbPath` in config) to a Fritz
training SQLite database. Authorized users then get native, model-free commands:

- `/training` or `/training today` — today's workout, including structured steps
- `/training week` or `/training_week` — the current Monday-Sunday plan

The gateway registers these commands in the bot's Telegram command menu at startup.

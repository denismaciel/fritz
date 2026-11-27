# Development

## Environment

Enter the Nix development shell for Go 1.25+, CGO/SQLite dependencies, and development tools:

```sh
nix develop
```

## Build, check, and test

```sh
make build          # build binary
make install        # install binary to $(PREFIX)/bin (default ~/.local/bin)
make fmt            # format Go sources with gofmt
make check          # static checks (go vet, formatting)
make test           # run Go test suite
```

Build the gateway binaries individually or via Nix:

```sh
go build -o bin/fritz ./cmd/fritz
go build -o bin/fritz-telegram ./cmd/fritz-telegram
go build -o bin/fritz-slack ./cmd/fritz-slack
```

Or with Nix flake outputs:

```sh
nix build .#fritz
nix build .#fritz-telegram
nix build .#fritz-slack
```

## Repository layout

| Path | Contents |
| --- | --- |
| `cmd/fritz` | CLI agent, TUI, and HTTP server entrypoint |
| `cmd/fritz-telegram` | Telegram gateway entrypoint |
| `cmd/fritz-slack` | Slack Socket Mode gateway entrypoint |
| `internal/app` | CLI dispatch, provider wiring, gateway process runners |
| `internal/agent`, `internal/engine`, `internal/session` | Agent loop, sessions, and context compaction |
| `internal/config` | Layered config resolution (defaults, global/project JSON, env, flags) |
| `internal/tool` | Built-in workspace tools (`bash`, `read`, `write`, `edit`, `find`, `grep`, `ls`, web search, reminders, secrets) |
| `internal/adapters/` | Telegram and Slack transport adapters |
| `internal/terminalui` | Bubble Tea terminal UI |
| `internal/httpapi`, `internal/protocol/` | AG-UI / AI SDK SSE streaming server and observe Unix socket |
| `pkg/memorypalace` | Standalone SQLite + embedding memory engine |
| `docs/` | Design notes, task packs, reference inventories, and runbooks |

## Further reading

- [Documentation index](README.md)
- [Roadmap](../plan.md)
- [OpenAI Codex subscription auth](openai-codex-subscription-auth.md)
- [Runbooks](runbooks/README.md)

from __future__ import annotations

import os
import re
from dataclasses import dataclass
from pathlib import Path


def _workspace_key(path: Path) -> str:
    clean = str(path.resolve()).replace(":", "")
    return clean.replace("/", "--")


def default_gateway_root(workspace: Path) -> Path:
    state_home = os.environ.get("XDG_STATE_HOME")
    if state_home:
        root = Path(state_home)
    else:
        root = Path(os.environ.get("HOME", str(Path.home()))) / ".local" / "state"
    return root / "fritz" / "workspaces" / _workspace_key(workspace) / "gateway"


def _list_env(name: str) -> frozenset[str]:
    value = os.environ.get(name, "")
    return frozenset(part for part in re.split(r"[\s,]+", value.strip()) if part)


@dataclass(frozen=True, slots=True)
class Settings:
    bot_token: str
    workspace: Path
    gateway_root: Path
    codex_home: Path
    codex_bin: str | None
    model: str
    reasoning_effort: str
    telegram_endpoint: str
    poll_timeout_seconds: int
    pairing_token: str
    allowed_users: frozenset[str]
    max_parallel_turns: int
    gemini_api_key: str = ""
    gemini_endpoint: str = "https://generativelanguage.googleapis.com"
    gemini_model: str = "gemini-3-flash-preview"

    @classmethod
    def from_env(cls, *, require_bot_token: bool = True) -> "Settings":
        workspace = Path(os.environ.get("FRITZ_WORKSPACE", os.getcwd())).resolve()
        bot_token = os.environ.get("TELEGRAM_BOT_TOKEN", "").strip()
        if require_bot_token and not bot_token:
            raise ValueError("missing TELEGRAM_BOT_TOKEN")
        codex_home = Path(
            os.environ.get("CODEX_HOME", str(Path.home() / ".codex"))
        ).resolve()
        if not codex_home.is_dir():
            raise ValueError(f"CODEX_HOME does not exist: {codex_home}")
        gateway_root_value = os.environ.get("FRITZ_GATEWAY_ROOT", "").strip()
        gateway_root = (
            Path(gateway_root_value).resolve()
            if gateway_root_value
            else default_gateway_root(workspace)
        )
        return cls(
            bot_token=bot_token,
            workspace=workspace,
            gateway_root=gateway_root,
            codex_home=codex_home,
            codex_bin=os.environ.get("FRITZ_CODEX_BIN") or None,
            model=os.environ.get("FRITZ_MODEL", "gpt-5.6-sol").strip(),
            reasoning_effort=os.environ.get("FRITZ_REASONING_EFFORT", "high").strip(),
            telegram_endpoint=os.environ.get(
                "FRITZ_TELEGRAM_ENDPOINT", "https://api.telegram.org"
            ).rstrip("/"),
            poll_timeout_seconds=int(os.environ.get("FRITZ_TELEGRAM_POLL_TIMEOUT", "20")),
            pairing_token=os.environ.get("FRITZ_TELEGRAM_PAIRING_TOKEN", "").strip(),
            allowed_users=_list_env("FRITZ_TELEGRAM_ALLOWED_USERS"),
            max_parallel_turns=max(1, int(os.environ.get("FRITZ_MAX_PARALLEL_TURNS", "2"))),
            gemini_api_key=os.environ.get("GEMINI_API_KEY", "").strip(),
            gemini_endpoint=os.environ.get(
                "FRITZ_GEMINI_ENDPOINT", "https://generativelanguage.googleapis.com"
            ).rstrip("/"),
            gemini_model=os.environ.get(
                "FRITZ_GEMINI_TRANSCRIPTION_MODEL", "gemini-3-flash-preview"
            ).strip(),
        )

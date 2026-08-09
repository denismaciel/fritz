from __future__ import annotations

import asyncio
import json
import os
import tempfile
from pathlib import Path
from typing import Any


def _read_json(path: Path, fallback: dict[str, Any]) -> dict[str, Any]:
    try:
        value = json.loads(path.read_text())
    except FileNotFoundError:
        return fallback
    if not isinstance(value, dict):
        raise ValueError(f"expected JSON object in {path}")
    return value


def _write_json_atomic(path: Path, value: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temporary = tempfile.mkstemp(prefix=f"{path.name}.", suffix=".tmp", dir=path.parent)
    try:
        with os.fdopen(fd, "w") as handle:
            json.dump(value, handle, indent=2, sort_keys=True)
            handle.write("\n")
        os.chmod(temporary, 0o600)
        os.replace(temporary, path)
    except BaseException:
        try:
            os.unlink(temporary)
        except FileNotFoundError:
            pass
        raise


class ThreadStore:
    def __init__(self, path: Path) -> None:
        self.path = path
        self._lock = asyncio.Lock()

    async def get(self, route_key: str) -> str | None:
        async with self._lock:
            state = _read_json(self.path, {"version": 1, "threads": {}})
            threads = state.get("threads", {})
            value = threads.get(route_key) if isinstance(threads, dict) else None
            return str(value) if value else None

    async def put(self, route_key: str, thread_id: str) -> None:
        async with self._lock:
            state = _read_json(self.path, {"version": 1, "threads": {}})
            threads = state.setdefault("threads", {})
            if not isinstance(threads, dict):
                threads = {}
                state["threads"] = threads
            threads[route_key] = thread_id
            state["version"] = 1
            _write_json_atomic(self.path, state)

    async def pop(self, route_key: str) -> str | None:
        async with self._lock:
            state = _read_json(self.path, {"version": 1, "threads": {}})
            threads = state.setdefault("threads", {})
            if not isinstance(threads, dict):
                threads = {}
                state["threads"] = threads
            value = threads.pop(route_key, None)
            state["version"] = 1
            _write_json_atomic(self.path, state)
            return str(value) if value else None


class TelegramState:
    def __init__(self, telegram_root: Path) -> None:
        self.root = telegram_root
        self._lock = asyncio.Lock()

    async def offset(self) -> int:
        async with self._lock:
            state = _read_json(self.root / "offset.json", {"version": 1, "nextOffset": 0})
            return int(state.get("nextOffset", 0))

    async def set_offset(self, value: int) -> None:
        async with self._lock:
            _write_json_atomic(
                self.root / "offset.json", {"version": 1, "nextOffset": value}
            )

    async def allowed_users(self) -> set[str]:
        async with self._lock:
            state = _read_json(self.root / "allowlist.json", {"version": 1, "users": []})
            users = state.get("users", [])
            return {str(value) for value in users} if isinstance(users, list) else set()

    async def allow(self, user_id: str, chat_id: str) -> None:
        async with self._lock:
            allow_path = self.root / "allowlist.json"
            allowed = _read_json(allow_path, {"version": 1, "users": []})
            users = {str(value) for value in allowed.get("users", [])}
            users.add(user_id)
            _write_json_atomic(allow_path, {"version": 1, "users": sorted(users)})

            pairing_path = self.root / "pairing.json"
            pairings = _read_json(pairing_path, {"version": 1, "paired": []})
            records = pairings.get("paired", [])
            if not isinstance(records, list):
                records = []
            already_paired = any(
                str(item.get("userId")) == user_id
                for item in records
                if isinstance(item, dict)
            )
            if not already_paired:
                from datetime import datetime, timezone

                records.append(
                    {
                        "userId": user_id,
                        "chatId": chat_id,
                        "pairedAt": datetime.now(timezone.utc).isoformat(),
                    }
                )
            _write_json_atomic(pairing_path, {"version": 1, "paired": records})

    async def group_messages(self, chat_id: str) -> list[dict[str, str]]:
        async with self._lock:
            state = _read_json(
                self.root / "groups" / f"{_safe_name(chat_id)}.json",
                {"version": 1, "chatId": chat_id, "messages": []},
            )
            messages = state.get("messages", [])
            return [item for item in messages if isinstance(item, dict)]

    async def append_group_message(self, chat_id: str, message: dict[str, str]) -> None:
        async with self._lock:
            path = self.root / "groups" / f"{_safe_name(chat_id)}.json"
            state = _read_json(
                path, {"version": 1, "chatId": chat_id, "messages": []}
            )
            messages = state.get("messages", [])
            if not isinstance(messages, list):
                messages = []
            messages.append(message)
            state.update(
                {"version": 1, "chatId": chat_id, "messages": messages[-80:]}
            )
            _write_json_atomic(path, state)


def _safe_name(value: str) -> str:
    return value.replace("/", "_").replace("\\", "_").replace(":", "_") or "unknown"

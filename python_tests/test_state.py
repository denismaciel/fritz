from __future__ import annotations

import json
from pathlib import Path

import pytest

from fritz_gateway.state import TelegramState, ThreadStore


@pytest.mark.asyncio
async def test_thread_store_uses_separate_codex_map(tmp_path: Path) -> None:
    path = tmp_path / "routing" / "codex-thread-map.json"
    store = ThreadStore(path)

    await store.put("telegram:dm:7", "thread-1")

    assert await store.get("telegram:dm:7") == "thread-1"
    assert json.loads(path.read_text()) == {
        "threads": {"telegram:dm:7": "thread-1"},
        "version": 1,
    }


@pytest.mark.asyncio
async def test_telegram_state_reads_existing_go_allowlist_shape(tmp_path: Path) -> None:
    root = tmp_path / "telegram"
    root.mkdir()
    (root / "allowlist.json").write_text('{"version":1,"users":["7"]}\n')
    state = TelegramState(root)

    assert await state.allowed_users() == {"7"}
    await state.allow("8", "42")

    assert await state.allowed_users() == {"7", "8"}
    pairings = json.loads((root / "pairing.json").read_text())
    assert pairings["paired"][0]["userId"] == "8"

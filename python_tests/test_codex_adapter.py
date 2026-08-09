from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from types import SimpleNamespace

import pytest

from fritz_gateway.codex_adapter import CodexConversations
from fritz_gateway.config import Settings
from fritz_gateway.state import ThreadStore


class FakeThread:
    def __init__(self, thread_id: str) -> None:
        self.id = thread_id
        self.names: list[str] = []
        self.inputs: list[object] = []

    async def set_name(self, name: str) -> None:
        self.names.append(name)

    async def run(self, value: object) -> object:
        self.inputs.append(value)
        return SimpleNamespace(id="turn-1", final_response="hello from Codex")


class FakeCodex:
    def __init__(self) -> None:
        self.started: list[dict[str, object]] = []
        self.resumed: list[tuple[str, dict[str, object]]] = []
        self.archived: list[str] = []
        self.threads: dict[str, FakeThread] = {}

    async def thread_start(self, **kwargs: object) -> FakeThread:
        self.started.append(kwargs)
        thread = FakeThread(f"thread-{len(self.started)}")
        self.threads[thread.id] = thread
        return thread

    async def thread_resume(self, thread_id: str, **kwargs: object) -> FakeThread:
        self.resumed.append((thread_id, kwargs))
        return self.threads[thread_id]

    async def thread_archive(self, thread_id: str) -> None:
        self.archived.append(thread_id)


@dataclass
class FakeInput:
    value: str


class FakeJsonRpcError(Exception):
    message = ""
    data = None


FAKE_SDK = SimpleNamespace(
    ApprovalMode=SimpleNamespace(deny_all="deny_all"),
    Sandbox=SimpleNamespace(full_access="full_access"),
    TextInput=FakeInput,
    ImageInput=FakeInput,
    JsonRpcError=FakeJsonRpcError,
)


def settings(tmp_path: Path) -> Settings:
    codex_home = tmp_path / ".codex"
    codex_home.mkdir()
    return Settings(
        bot_token="token",
        workspace=tmp_path,
        gateway_root=tmp_path / "state",
        codex_home=codex_home,
        codex_bin="/bin/codex",
        model="gpt-5.6-sol",
        reasoning_effort="high",
        telegram_endpoint="https://api.telegram.test",
        poll_timeout_seconds=1,
        pairing_token="pair",
        allowed_users=frozenset({"7"}),
        max_parallel_turns=2,
    )


@pytest.mark.asyncio
async def test_starts_persists_and_resumes_codex_thread(tmp_path: Path) -> None:
    store = ThreadStore(tmp_path / "threads.json")
    fake = FakeCodex()
    conversations = CodexConversations(settings(tmp_path), store, client=fake, sdk=FAKE_SDK)

    first = await conversations.run(
        "telegram:dm:7", "hi", thread_name="Fritz · Telegram DM · denis"
    )
    second = await conversations.run(
        "telegram:dm:7", "again", thread_name="Fritz · Telegram DM · denis"
    )

    assert first == second == "hello from Codex"
    assert await store.get("telegram:dm:7") == "thread-1"
    assert fake.started[0]["model"] == "gpt-5.6-sol"
    assert fake.started[0]["config"] == {"model_reasoning_effort": "high"}
    assert fake.started[0]["sandbox"] == "full_access"
    assert fake.started[0]["approval_mode"] == "deny_all"
    assert fake.started[0]["service_name"] == "fritz-telegram"
    assert fake.threads["thread-1"].names == ["Fritz · Telegram DM · denis"]
    assert fake.resumed[0][0] == "thread-1"
    assert fake.resumed[0][1]["sandbox"] == "full_access"
    assert fake.resumed[0][1]["approval_mode"] == "deny_all"


@pytest.mark.asyncio
async def test_clear_archives_and_removes_mapping(tmp_path: Path) -> None:
    store = ThreadStore(tmp_path / "threads.json")
    fake = FakeCodex()
    conversations = CodexConversations(settings(tmp_path), store, client=fake, sdk=FAKE_SDK)
    await conversations.run("telegram:dm:7", "hi", thread_name="Fritz")

    assert await conversations.clear("telegram:dm:7") is True
    assert await store.get("telegram:dm:7") is None
    assert fake.archived == ["thread-1"]
    assert await conversations.clear("telegram:dm:7") is False

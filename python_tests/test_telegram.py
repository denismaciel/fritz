from __future__ import annotations

from pathlib import Path

import httpx
import pytest

from fritz_gateway.config import Settings
from fritz_gateway.state import TelegramState
from fritz_gateway.telegram import TelegramAPI, TelegramGateway, split_text


class FakeAPI:
    def __init__(self, updates: list[dict] | None = None) -> None:
        self.updates = updates or []
        self.calls: list[tuple[str, dict]] = []
        self.downloads: dict[str, tuple[bytes, str]] = {}

    async def call(self, method: str, payload: dict) -> object:
        self.calls.append((method, payload))
        if method == "getUpdates":
            result, self.updates = self.updates, []
            return result
        return {}

    async def download(self, file_id: str) -> tuple[bytes, str]:
        return self.downloads[file_id]


class FakeConversations:
    def __init__(self) -> None:
        self.runs: list[dict] = []
        self.cleared: list[str] = []
        self.threads: dict[str, str] = {}

    async def run(self, route_key: str, prompt: str, **kwargs: object) -> str:
        self.runs.append({"route_key": route_key, "prompt": prompt, **kwargs})
        self.threads.setdefault(route_key, "thread-1")
        return "pong"

    async def clear(self, route_key: str) -> bool:
        self.cleared.append(route_key)
        self.threads.pop(route_key, None)
        return True

    async def thread_id(self, route_key: str) -> str | None:
        return self.threads.get(route_key)


class FakeTranscriber:
    def __init__(self, transcript: str) -> None:
        self.transcript = transcript
        self.calls: list[tuple[bytes, str, str]] = []

    async def transcribe(self, body: bytes, mime_type: str, file_name: str) -> str:
        self.calls.append((body, mime_type, file_name))
        return self.transcript


def settings(tmp_path: Path, *, allowed: frozenset[str] = frozenset({"7"})) -> Settings:
    codex_home = tmp_path / ".codex"
    codex_home.mkdir(exist_ok=True)
    return Settings(
        bot_token="token",
        workspace=tmp_path,
        gateway_root=tmp_path / "gateway",
        codex_home=codex_home,
        codex_bin=None,
        model="gpt-5.6-sol",
        reasoning_effort="high",
        telegram_endpoint="https://api.telegram.test",
        poll_timeout_seconds=1,
        pairing_token="secret",
        allowed_users=allowed,
        max_parallel_turns=2,
    )


def dm_update(update_id: int, text: str) -> dict:
    return {
        "update_id": update_id,
        "message": {
            "message_id": update_id,
            "date": 1,
            "chat": {"id": 42, "type": "private"},
            "from": {"id": 7, "username": "denis"},
            "text": text,
        },
    }


@pytest.mark.asyncio
async def test_authorized_dm_runs_codex_and_persists_offset(tmp_path: Path) -> None:
    cfg = settings(tmp_path)
    state = TelegramState(cfg.gateway_root / "telegram")
    api = FakeAPI([dm_update(3, "hi")])
    conversations = FakeConversations()
    gateway = TelegramGateway(cfg, conversations, state, api)  # type: ignore[arg-type]

    assert await gateway.poll_once() == 1

    assert conversations.runs[0]["route_key"] == "telegram:dm:7"
    assert conversations.runs[0]["prompt"] == "hi"
    assert ("sendMessage", {"chat_id": 42, "text": "pong"}) in api.calls
    assert await state.offset() == 4


@pytest.mark.asyncio
async def test_thread_command_returns_cli_resume_command(tmp_path: Path) -> None:
    cfg = settings(tmp_path)
    state = TelegramState(cfg.gateway_root / "telegram")
    api = FakeAPI([dm_update(3, "/thread")])
    conversations = FakeConversations()
    conversations.threads["telegram:dm:7"] = "019abc"
    gateway = TelegramGateway(cfg, conversations, state, api)  # type: ignore[arg-type]

    await gateway.poll_once()

    sent = [payload["text"] for method, payload in api.calls if method == "sendMessage"]
    assert sent == [
        "Thread: 019abc\n\n"
        f"codex resume --cd {tmp_path} --model gpt-5.6-sol "
        "--sandbox danger-full-access --ask-for-approval never "
        "--config model_reasoning_effort=high 019abc"
    ]


@pytest.mark.asyncio
async def test_pairing_reuses_existing_state_format(tmp_path: Path) -> None:
    cfg = settings(tmp_path, allowed=frozenset())
    state = TelegramState(cfg.gateway_root / "telegram")
    api = FakeAPI([dm_update(3, "/start secret")])
    conversations = FakeConversations()
    gateway = TelegramGateway(cfg, conversations, state, api)  # type: ignore[arg-type]

    await gateway.poll_once()

    assert await state.allowed_users() == {"7"}
    assert not conversations.runs


@pytest.mark.asyncio
async def test_group_context_only_runs_when_addressed(tmp_path: Path) -> None:
    cfg = settings(tmp_path)
    state = TelegramState(cfg.gateway_root / "telegram")
    api = FakeAPI()
    conversations = FakeConversations()
    gateway = TelegramGateway(cfg, conversations, state, api)  # type: ignore[arg-type]
    gateway.bot_username = "borinho_bot"

    base = {
        "chat": {"id": -99, "type": "group", "title": "Friends"},
        "from": {"id": 7, "username": "denis"},
        "date": 1,
    }
    await gateway.handle_update(
        {"update_id": 1, "message": {**base, "message_id": 1, "text": "context"}}
    )
    await gateway.handle_update(
        {
            "update_id": 2,
            "message": {**base, "message_id": 2, "text": "@borinho_bot summarize"},
        }
    )

    assert len(conversations.runs) == 1
    assert "context" in conversations.runs[0]["prompt"]
    assert "Addressed request:\ndenis (id 7): summarize" in conversations.runs[0]["prompt"]


@pytest.mark.asyncio
async def test_voice_note_is_transcribed_before_codex_turn(tmp_path: Path) -> None:
    cfg = settings(tmp_path)
    state = TelegramState(cfg.gateway_root / "telegram")
    api = FakeAPI()
    api.downloads["voice-1"] = (b"ogg-bytes", "voice/file_1.oga")
    conversations = FakeConversations()
    transcriber = FakeTranscriber("hello from voice")
    gateway = TelegramGateway(
        cfg,
        conversations,
        state,
        api,  # type: ignore[arg-type]
        transcriber=transcriber,  # type: ignore[arg-type]
    )

    update = dm_update(3, "")
    update["message"].pop("text")
    update["message"]["voice"] = {
        "file_id": "voice-1",
        "mime_type": "audio/ogg",
        "duration": 4,
    }
    await gateway.handle_update(update)

    assert conversations.runs[0]["prompt"] == "[Audio]\nTranscript:\nhello from voice"
    assert transcriber.calls == [(b"ogg-bytes", "audio/ogg", "voice.ogg")]


def test_split_text_respects_telegram_limit() -> None:
    chunks = split_text("hello " * 1000, 3900)
    assert len(chunks) >= 2
    assert all(len(chunk) <= 3900 for chunk in chunks)


@pytest.mark.asyncio
async def test_telegram_transport_errors_do_not_leak_bot_token(tmp_path: Path) -> None:
    cfg = settings(tmp_path)

    def fail(_: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("offline")

    client = httpx.AsyncClient(transport=httpx.MockTransport(fail))
    api = TelegramAPI(cfg, client=client)
    with pytest.raises(RuntimeError) as error:
        await api.call("getMe", {})
    await client.aclose()

    assert cfg.bot_token not in str(error.value)
    assert str(error.value) == "Telegram getMe request failed"

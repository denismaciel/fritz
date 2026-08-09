from __future__ import annotations

import asyncio
import logging

from fritz_gateway.codex_adapter import CodexConversations
from fritz_gateway.config import Settings
from fritz_gateway.state import TelegramState, ThreadStore
from fritz_gateway.telegram import TelegramAPI, TelegramGateway
from fritz_gateway.transcription import GeminiTranscriber


async def run() -> None:
    settings = Settings.from_env()
    thread_store = ThreadStore(settings.gateway_root / "routing" / "codex-thread-map.json")
    telegram_state = TelegramState(settings.gateway_root / "telegram")
    api = TelegramAPI(settings)
    transcriber = (
        GeminiTranscriber(
            settings.gemini_api_key,
            endpoint=settings.gemini_endpoint,
            model=settings.gemini_model,
            client=api.client,
        )
        if settings.gemini_api_key
        else None
    )
    try:
        async with CodexConversations(settings, thread_store) as conversations:
            gateway = TelegramGateway(
                settings, conversations, telegram_state, api, transcriber=transcriber
            )
            await gateway.run()
    finally:
        await api.close()


def main() -> None:
    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s %(levelname)s %(name)s %(message)s",
    )
    # Telegram authenticates in the URL path. httpx logs complete request URLs at
    # INFO, so transport logs must stay above INFO to avoid disclosing bot tokens.
    logging.getLogger("httpx").setLevel(logging.WARNING)
    logging.getLogger("httpcore").setLevel(logging.WARNING)
    asyncio.run(run())


if __name__ == "__main__":
    main()

from __future__ import annotations

import argparse
import asyncio

from fritz_gateway.codex_adapter import CodexConversations
from fritz_gateway.config import Settings
from fritz_gateway.state import ThreadStore


async def run(prompt: str) -> None:
    settings = Settings.from_env(require_bot_token=False)
    store = ThreadStore(settings.gateway_root / "routing" / "codex-thread-map.json")
    async with CodexConversations(settings, store) as conversations:
        response = await conversations.run(
            "smoke:codex-sdk",
            prompt,
            thread_name="Fritz · Codex SDK smoke test",
        )
        thread_id = await conversations.thread_id("smoke:codex-sdk")
    print(f"Thread: {thread_id}")
    print(response)


def main() -> None:
    parser = argparse.ArgumentParser(description="Run a real Fritz Codex SDK turn")
    parser.add_argument(
        "prompt",
        nargs="?",
        default="Reply exactly FRITZ_CODEX_OK.",
    )
    args = parser.parse_args()
    asyncio.run(run(args.prompt))


if __name__ == "__main__":
    main()

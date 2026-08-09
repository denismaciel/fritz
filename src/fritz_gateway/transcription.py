from __future__ import annotations

from pathlib import Path
from typing import Any

import httpx


class GeminiTranscriber:
    def __init__(
        self,
        api_key: str,
        *,
        endpoint: str = "https://generativelanguage.googleapis.com",
        model: str = "gemini-3-flash-preview",
        client: httpx.AsyncClient,
    ) -> None:
        self.api_key = api_key
        self.endpoint = endpoint.rstrip("/")
        self.model = model
        self.client = client

    async def transcribe(self, body: bytes, mime_type: str, file_name: str) -> str:
        if not self.api_key:
            raise RuntimeError("Gemini API key missing")
        if not body:
            raise RuntimeError("Audio attachment is empty")
        mime_type = mime_type or "audio/ogg"
        upload_url = await self._start_upload(len(body), mime_type, file_name)
        file_uri, uploaded_mime = await self._upload(upload_url, body)
        return await self._generate(file_uri, uploaded_mime or mime_type)

    async def _start_upload(self, size: int, mime_type: str, file_name: str) -> str:
        response = await self._request(
            "POST",
            f"{self.endpoint}/upload/v1beta/files",
            headers={
                "content-type": "application/json",
                "x-goog-api-key": self.api_key,
                "x-goog-upload-protocol": "resumable",
                "x-goog-upload-command": "start",
                "x-goog-upload-header-content-length": str(size),
                "x-goog-upload-header-content-type": mime_type,
            },
            json={"file": {"display_name": Path(file_name or "voice.ogg").name}},
        )
        upload_url = response.headers.get("x-goog-upload-url", "").strip()
        if not upload_url:
            raise RuntimeError("Gemini upload URL missing")
        return upload_url

    async def _upload(self, upload_url: str, body: bytes) -> tuple[str, str]:
        response = await self._request(
            "POST",
            upload_url,
            headers={
                "content-length": str(len(body)),
                "x-goog-upload-offset": "0",
                "x-goog-upload-command": "upload, finalize",
            },
            content=body,
        )
        payload = _json(response, "Gemini upload")
        file = payload.get("file", {})
        uri = str(file.get("uri", "")).strip() if isinstance(file, dict) else ""
        mime = str(file.get("mimeType", "")).strip() if isinstance(file, dict) else ""
        if not uri:
            raise RuntimeError("Gemini uploaded file URI missing")
        return uri, mime

    async def _generate(self, file_uri: str, mime_type: str) -> str:
        response = await self._request(
            "POST",
            f"{self.endpoint}/v1beta/models/{self.model}:generateContent",
            headers={
                "content-type": "application/json",
                "x-goog-api-key": self.api_key,
            },
            json={
                "contents": [
                    {
                        "parts": [
                            {
                                "text": (
                                    "Transcribe this audio. Return only the spoken transcript "
                                    "as plain text. Do not add commentary or formatting."
                                )
                            },
                            {
                                "file_data": {
                                    "mime_type": mime_type,
                                    "file_uri": file_uri,
                                }
                            },
                        ]
                    }
                ]
            },
        )
        payload = _json(response, "Gemini transcription")
        pieces: list[str] = []
        for candidate in payload.get("candidates", []):
            if not isinstance(candidate, dict):
                continue
            content = candidate.get("content", {})
            if not isinstance(content, dict):
                continue
            for part in content.get("parts", []):
                if isinstance(part, dict) and part.get("text"):
                    pieces.append(str(part["text"]))
        transcript = "".join(pieces).strip()
        if not transcript:
            raise RuntimeError("Gemini transcription was empty")
        return transcript

    async def _request(self, method: str, url: str, **kwargs: Any) -> httpx.Response:
        try:
            response = await self.client.request(method, url, **kwargs)
        except httpx.HTTPError:
            raise RuntimeError("Gemini transcription request failed") from None
        if response.is_error:
            raise RuntimeError(
                f"Gemini transcription request failed with HTTP {response.status_code}"
            )
        return response


def _json(response: httpx.Response, operation: str) -> dict[str, Any]:
    try:
        payload = response.json()
    except ValueError:
        raise RuntimeError(f"{operation} returned invalid JSON") from None
    if not isinstance(payload, dict):
        raise RuntimeError(f"{operation} returned an invalid response")
    return payload

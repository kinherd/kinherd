# SPDX-License-Identifier: Apache-2.0
"""Thin helpers for calling a Kinherd hub with the official ``openai`` package.

The hub speaks OpenAI's API at ``<hub>/openai/v1``; this module only fills in the defaults and reads the
hub's extra response headers (``X-AIGW-Path``: was the request served on your LAN or through the cloud).

    import kinherd
    client = kinherd.client()                        # KINHERD_HUB, KINHERD_KEY from the environment
    reply, path = kinherd.chat(client, "qwen2.5-1.5b-instruct", "Hello!")
    print(reply.choices[0].message.content, path.local)
"""

from __future__ import annotations

import base64
import mimetypes
import os
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any, Iterable, Mapping, Optional, Union

if TYPE_CHECKING:
    import openai  # at run time only inside client() and async_client(): kinherd.sealing works without it

__all__ = ["client", "async_client", "base_url", "Path", "path_of", "chat", "image_part", "HEADER_PATH",
           "HEADER_PATH_DETAIL", "HEADER_PATH_MISSING", "DEFAULT_HUB"]

DEFAULT_HUB = "http://localhost:8080"
HEADER_PATH = "X-AIGW-Path"                  # local | cloud
HEADER_PATH_DETAIL = "X-AIGW-Path-Detail"    # ipc | direct-lan | hub-lan | hub-public | direct-public | cloud-provider
HEADER_PATH_MISSING = "X-AIGW-Path-Missing"  # on a local-only refusal: client-lan, node-lan, no-cloud


def _env(name: str) -> Optional[str]:
    """$KINHERD_<name>, or $AIGW_<name>, its name before Kinherd."""
    return os.environ.get("KINHERD_" + name) or os.environ.get("AIGW_" + name)


def base_url(hub: Optional[str] = None) -> str:
    """The OpenAI base URL of a hub: ``<hub>/openai/v1`` (``hub`` defaults to $KINHERD_HUB, then localhost:8080)."""
    hub = (hub or _env("HUB") or DEFAULT_HUB).rstrip("/")
    if hub.endswith("/openai/v1"):
        return hub
    return hub + "/openai/v1"


def _key(key: Optional[str]) -> str:
    key = key or _env("KEY")
    if not key:
        raise ValueError("no client key: pass key=… or set KINHERD_KEY, formerly AIGW_KEY (a hub client key, sk-aigw-…)")
    return key


def client(hub: Optional[str] = None, key: Optional[str] = None, **kwargs: Any) -> openai.OpenAI:
    """An ``openai.OpenAI`` client for the hub. Extra keyword arguments go to ``openai.OpenAI``."""
    import openai
    return openai.OpenAI(base_url=base_url(hub), api_key=_key(key), **kwargs)


def async_client(hub: Optional[str] = None, key: Optional[str] = None, **kwargs: Any) -> openai.AsyncOpenAI:
    """An ``openai.AsyncOpenAI`` client for the hub."""
    import openai
    return openai.AsyncOpenAI(base_url=base_url(hub), api_key=_key(key), **kwargs)


@dataclass(frozen=True)
class Path:
    """How the hub served a request (docs/SERVER.md, "Local only and the path indicator")."""

    path: str = ""            # "local" or "cloud" ("" when the request ran nowhere)
    detail: str = ""          # e.g. "hub-lan", "hub-public", "cloud-provider"
    missing: tuple = field(default_factory=tuple)  # what a local-only key lacked

    @property
    def local(self) -> bool:
        return self.path == "local"


def path_of(response: Any) -> Path:
    """The path of a response: a raw response (``client.….with_raw_response.create(...)``), an
    ``httpx.Response``, an ``openai.APIStatusError``, or a plain headers mapping."""
    headers: Mapping[str, str]
    if isinstance(response, Mapping):
        headers = response
    elif hasattr(response, "headers"):
        headers = response.headers
    elif hasattr(response, "response"):
        headers = response.response.headers
    else:
        raise TypeError("path_of wants a raw response, an httpx.Response, an APIStatusError or headers")
    get = headers.get
    missing = tuple(m for m in (get(HEADER_PATH_MISSING) or "").split(",") if m)
    return Path(path=get(HEADER_PATH) or "", detail=get(HEADER_PATH_DETAIL) or "", missing=missing)


Message = Union[str, Mapping[str, Any]]


def chat(c: openai.OpenAI, model: str, messages: Union[Message, Iterable[Message]], **kwargs: Any):
    """Run one non-streaming chat completion and return ``(completion, Path)``.

    ``messages`` may be a single string (one user message) or OpenAI messages. Other keyword arguments
    (``temperature``, ``max_tokens``, …) go to ``chat.completions.create``.
    """
    if isinstance(messages, str):
        messages = [{"role": "user", "content": messages}]
    raw = c.chat.completions.with_raw_response.create(model=model, messages=list(messages), **kwargs)
    return raw.parse(), path_of(raw)


def image_part(image: Union[str, os.PathLike, bytes], mime: Optional[str] = None) -> dict:
    """An ``image_url`` content part with the image inline as a data URL (the hub never fetches remote URLs).

    ``image`` is a file path or the image bytes; ``mime`` defaults to the file's type (or image/jpeg).
    """
    if isinstance(image, (bytes, bytearray)):
        data = bytes(image)
    else:
        with open(image, "rb") as f:
            data = f.read()
        mime = mime or mimetypes.guess_type(str(image))[0]
    mime = mime or "image/jpeg"
    url = "data:%s;base64,%s" % (mime, base64.b64encode(data).decode("ascii"))
    return {"type": "image_url", "image_url": {"url": url}}

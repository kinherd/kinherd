# SPDX-License-Identifier: Apache-2.0
"""Thin helpers for calling a Kinherd hub with the official ``openai`` package.

The hub speaks OpenAI's API at ``<hub>/openai/v1``; this module only fills in the defaults and reads the
hub's extra response headers (``X-AIGW-Path``: was the request served on your LAN or through the cloud).

    import kinherd
    client = kinherd.client()                        # KINHERD_HUB, KINHERD_KEY from the environment
    reply, path = kinherd.chat(client, "qwen2.5-1.5b-instruct", "Hello!")
    print(reply.choices[0].message.content, path.local)

Image and embedding models also run on the hub's native API, without ``openai``:

    kinherd.run("efficientnet-lite4", "photo.jpg").labels

``kinherd.sealing`` (needs ``cryptography``) seals requests to the node that runs them.
"""

from __future__ import annotations

import base64
import json
import mimetypes
import os
import urllib.parse
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any, Iterable, List, Mapping, Optional, Union

from ._http import HubError, __version__, call  # noqa: F401

if TYPE_CHECKING:
    import openai  # at run time only inside client() and async_client(): kinherd.sealing works without it

__all__ = ["client", "async_client", "base_url", "Path", "path_of", "chat", "image_part", "run", "RunResult", "report", "HubError",
           "HEADER_PATH", "HEADER_PATH_DETAIL", "HEADER_PATH_MISSING", "DEFAULT_HUB"]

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
    if not (key.isascii() and key.isprintable()):
        raise ValueError("the client key has a character that no key has, such as … or a line break: copy the whole key")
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
    ``httpx.Response``, an ``openai.APIStatusError``, a ``HubError``, or a plain headers mapping."""
    headers: Mapping[str, str]
    if hasattr(response, "get"):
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
    completion = raw.parse()
    if isinstance(completion, str):  # what openai makes of a 200 that is not JSON
        raise HubError("protocol", f"the answer is not JSON; is {c.base_url} the hub's address?", raw.status_code, raw.headers)
    return completion, path_of(raw)


@dataclass(frozen=True)
class RunResult:
    """The answer of ``run()``."""

    raw: dict   # the whole JSON answer: model, output, backend, ms, servedBy, timings, …
    path: Path  # how the hub served it

    @property
    def labels(self) -> Optional[List[dict]]:
        """``[{"label": …, "score": …}, …]`` of a classifier, best first; None for other models."""
        return self.raw["output"].get("labels")

    @property
    def embedding(self) -> Optional[List[float]]:
        """The vector of an embedding model; None for other models."""
        return self.raw["output"].get("embedding")


def run(model: str, image: Union[str, os.PathLike, bytes, None] = None, *, text: Optional[str] = None,
        hub: Optional[str] = None, key: Optional[str] = None, timeout: float = 100.0) -> RunResult:
    """Run an image or embedding model on the hub's native API (``POST /v1/models/{id}/run``).

    Give an ``image`` (a file path or the bytes) or, for a text-embedding model, ``text=…``. ``hub`` and ``key`` default
    to the environment as in ``client()``. Sent once, never repeated. Raises HubError; chat models need ``chat()``.
    """
    if (image is None) == (text is None):
        raise ValueError("run wants an image (a path or bytes) or text=…")
    mime: Optional[str] = None
    if text is not None:
        data, mime = text.encode(), "text/plain; charset=utf-8"
    elif isinstance(image, (bytes, bytearray)):
        data = bytes(image)
    else:
        with open(image, "rb") as f:
            data = f.read()
        mime = mimetypes.guess_type(str(image))[0]
    root, key = base_url(hub)[:-len("/openai/v1")], _key(key)
    name = urllib.parse.quote(model, safe="")
    # the hub looks at the bytes to tell which kind of image it is
    status, headers, obj = call(root, key, "POST", f"/v1/models/{name}/run", data, mime or "application/octet-stream",
                                timeout=timeout, cap=_MAX_ANSWER)
    if 200 <= status < 300 and isinstance(obj.get("output"), dict):
        return RunResult(obj, path_of(headers))
    err = obj.get("error")
    err = err if isinstance(err, dict) else {"code": "protocol", "message": "not the answer of a run"}
    code, message = str(err.get("code")), str(err.get("message"))
    if status in (400, 404, 415) and _task(root, key, name) == "chat":
        message = f"{model} is a chat model: use kinherd.chat() or client().chat.completions, not run()"
    raise HubError(code, message, status, headers)


_MAX_ANSWER = 64 << 20


def _task(root: str, key: str, name: str) -> Optional[str]:
    """The task of a model, None when the hub does not say."""
    try:
        return call(root, key, "GET", "/openai/v1/models/" + name, timeout=10, cap=_MAX_ANSWER)[2].get("task")
    except HubError:
        return None


def report(request: str, reason: str, *, hub: Optional[str] = None, key: Optional[str] = None, timeout: float = 30.0) -> dict:
    """Report a request that another account's device answered for credits (docs/CREDITS.md, "Reports").

    ``request`` is the answer's ``X-Request-ID``: ``meta["requestId"]`` of a sealed run, or ``request_id`` of the
    ``SealingError`` when the answer does not open. ``key`` is the key that made the request. ``reason`` is ``unreadable``,
    ``incomplete``, ``wrong``, ``harmful`` or ``misuse``. An operator of the hub looks at it; it gives no credits back.
    Returns the stored report; a second one for the same request changes nothing (``duplicate``). Raises HubError.
    """
    status, headers, obj = call(base_url(hub)[:-len("/openai/v1")], _key(key), "POST", "/v1/credits/reports",
                                json.dumps({"request": request, "reason": reason}).encode(), "application/json",
                                timeout=timeout, cap=_MAX_ANSWER)
    if 200 <= status < 300:
        return obj
    err = obj.get("error")
    err = err if isinstance(err, dict) else {"code": "protocol", "message": "not the answer of a hub"}
    raise HubError(str(err.get("code")), str(err.get("message")), status, headers)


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

# SPDX-License-Identifier: Apache-2.0
"""Offline tests: the openai client talks to an httpx.MockTransport, never the network."""

import json
import os
import sys

import openai
import pytest

try:  # newer openai releases use httpx2, older ones httpx
    import httpx2 as httpx
except ImportError:
    import httpx

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "src"))
import kinherd  # noqa: E402

SEEN = []


def hub(request: httpx.Request) -> httpx.Response:
    SEEN.append(request)
    path_headers = {"X-AIGW-Path": "local", "X-AIGW-Path-Detail": "hub-lan"}
    body = json.loads(request.content or b"{}")
    if body.get("model") == "a-web-page":
        return httpx.Response(200, headers={"Content-Type": "text/html"}, text="<html>welcome</html>")
    if request.url.path == "/openai/v1/chat/completions" and body.get("model") == "lan-only":
        return httpx.Response(409, headers={"X-AIGW-Path-Missing": "client-lan,node-lan"},
                              json={"error": {"code": "not_local", "message": "this key is local only", "type": "invalid_request_error"}})
    if request.url.path == "/openai/v1/chat/completions" and body.get("stream"):
        chunks = ["Hel", "lo"]
        lines = "".join("data: %s\n\n" % json.dumps({"id": "c1", "object": "chat.completion.chunk", "created": 1, "model": body["model"],
                                                     "choices": [{"index": 0, "delta": {"content": c}, "finish_reason": None}]}) for c in chunks)
        return httpx.Response(200, headers={**path_headers, "Content-Type": "text/event-stream"}, content=lines + "data: [DONE]\n\n")
    if request.url.path == "/openai/v1/chat/completions":
        return httpx.Response(200, headers=path_headers, json={
            "id": "c1", "object": "chat.completion", "created": 1, "model": body["model"],
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "hi"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4}})
    return httpx.Response(404, json={"error": {"code": "not_found", "message": "no", "type": "not_found_error"}})


@pytest.fixture
def c(monkeypatch):
    monkeypatch.setenv("KINHERD_HUB", "http://hub.lan:8080/")
    monkeypatch.setenv("KINHERD_KEY", "sk-aigw-test")
    SEEN.clear()
    return kinherd.client(http_client=httpx.Client(transport=httpx.MockTransport(hub)), max_retries=0)


@pytest.fixture(autouse=True)
def no_env(monkeypatch):
    for name in ("KINHERD_HUB", "KINHERD_KEY", "AIGW_HUB", "AIGW_KEY"):
        monkeypatch.delenv(name, raising=False)


def test_base_url():
    assert kinherd.base_url() == "http://localhost:8080/openai/v1"
    assert kinherd.base_url("https://ai.example.org/") == "https://ai.example.org/openai/v1"
    assert kinherd.base_url("https://ai.example.org/openai/v1") == "https://ai.example.org/openai/v1"


def test_key_required():
    with pytest.raises(ValueError, match="KINHERD_KEY.*AIGW_KEY"):
        kinherd.client()


def test_environment_names(monkeypatch):
    monkeypatch.setenv("AIGW_HUB", "http://old:1")
    monkeypatch.setenv("AIGW_KEY", "old-key")
    old = kinherd.client()
    assert (str(old.base_url), old.api_key) == ("http://old:1/openai/v1/", "old-key")
    monkeypatch.setenv("KINHERD_HUB", "http://new:1")
    monkeypatch.setenv("KINHERD_KEY", "new-key")
    new = kinherd.client()
    assert (str(new.base_url), new.api_key) == ("http://new:1/openai/v1/", "new-key")


def test_old_import_name():
    import aigateway
    assert all(getattr(aigateway, n) is getattr(kinherd, n) for n in kinherd.__all__)
    assert aigateway.__all__ == kinherd.__all__


def test_chat_answered_by_a_web_page(c):
    with pytest.raises(kinherd.HubError, match="http://hub.lan:8080/openai/v1/ the hub's address") as e:
        kinherd.chat(c, "a-web-page", "hello")
    assert (e.value.code, e.value.status) == ("protocol", 200)


def test_chat_and_path(c):
    reply, path = kinherd.chat(c, "llm", "hello", temperature=0)
    assert reply.choices[0].message.content == "hi" and reply.usage.total_tokens == 4
    assert path.local and path.detail == "hub-lan" and path.missing == ()
    req = SEEN[-1]
    assert str(req.url) == "http://hub.lan:8080/openai/v1/chat/completions"
    assert req.headers["Authorization"] == "Bearer sk-aigw-test"
    assert json.loads(req.content)["messages"] == [{"role": "user", "content": "hello"}]


def test_stream(c):
    text = "".join(ch.choices[0].delta.content or "" for ch in c.chat.completions.create(model="llm", stream=True, messages=[{"role": "user", "content": "x"}]))
    assert text == "Hello"


def test_local_refusal_path(c):
    with pytest.raises(openai.APIStatusError) as e:
        c.chat.completions.create(model="lan-only", messages=[{"role": "user", "content": "x"}])
    assert e.value.status_code == 409
    assert kinherd.path_of(e.value).missing == ("client-lan", "node-lan")


def test_image_part(tmp_path):
    p = tmp_path / "a.png"
    p.write_bytes(b"\x89PNG\r\n")
    part = kinherd.image_part(p)
    assert part == {"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0K"}}
    assert kinherd.image_part(b"\xff\xd8\xff")["image_url"]["url"].startswith("data:image/jpeg;base64,")

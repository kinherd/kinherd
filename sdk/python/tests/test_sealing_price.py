# SPDX-License-Identifier: Apache-2.0
"""The question for the job keys: it names the size of the request, and a 402 or 429 keeps the hub's words."""

import json

import pytest
from test_run import error, serve

pytest.importorskip("cryptography")
from kinherd import sealing  # noqa: E402


def refusal(url, body=b"12345"):
    with pytest.raises(sealing.SealingError) as e:
        sealing.run_sealed(url, "k", "m", "text/plain", body, {})
    return e.value.code, e.value.message, e.value.status


def test_size():
    with serve(lambda path: (200, {}, json.dumps({"keys": []}))) as (url, seen):
        refusal(url)
        refusal(url, b"")
    assert [path for _, path, _, _ in seen] == ["/v1/sealing/keys?model=m&bytes=119", "/v1/sealing/keys?model=m"]
    for ct in "text/plain", "x" * 255:
        env, _ = sealing.seal_request(sealing.x25519_public(bytes(range(32))), sealing.Binding("tv", "m"), ct, b"12345")
        assert len(env) == sealing.REQUEST_OVERHEAD + len(ct) + 5


@pytest.mark.parametrize("code", ["max_price_exceeded", "insufficient_credits"])
def test_too_dear(code):
    with serve(lambda path: error(402, code, "m costs 12 credits")) as (url, seen):
        assert refusal(url) == (code, "m costs 12 credits", 402)
        with pytest.raises(sealing.SealingError) as e:
            sealing.chat_sealed(url, "k", "m", "hi", {})
        assert e.value.code == code
    assert all(method == "GET" for method, _, _, _ in seen)


@pytest.mark.parametrize("code, wait", [("busy", "1"), ("rate_limited", "540")])
def test_later(code, wait):
    with serve(lambda path: (429, {"Retry-After": wait}, json.dumps({"error": {"code": code, "message": "try again"}}))) as (url, seen):
        for ask in (lambda: sealing.run_sealed(url, "k", "m", "text/plain", b"1", {}), lambda: sealing.chat_sealed(url, "k", "m", "hi", {})):
            with pytest.raises(sealing.SealingError) as e:
                ask()
            assert (e.value.code, e.value.message, e.value.status, e.value.headers.get("Retry-After")) == (code, "try again", 429, wait)
    assert all(method == "GET" for method, _, _, _ in seen)


def test_other_refusals():
    with serve(lambda path: error(404, "model_not_found", "no model m")) as (url, _):
        code, message, status = refusal(url)
        assert (code, status) == ("job_key_unknown", 404) and "no model m" in message
    with serve(lambda path: (402, {}, '{"error": "pay"}')) as (url, _):  # not a hub's
        assert refusal(url)[0] == "job_key_unknown"

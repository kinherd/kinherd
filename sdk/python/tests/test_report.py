# SPDX-License-Identifier: Apache-2.0
"""kinherd.report(), and where a sealed run keeps the number that it takes."""

import base64
import json
import time

import pytest
from test_run import error, serve

import kinherd


def test_report():
    stored = {"report": 3, "entry": 12, "reason": "wrong", "duplicate": False}
    with serve(lambda path: (200, {}, json.dumps(stored))) as (url, seen):
        assert kinherd.report("use-0001", "wrong", hub=url, key="k") == stored
    (method, path, headers, body), = seen
    assert (method, path, headers["Authorization"], headers["Content-Type"]) == ("POST", "/v1/credits/reports", "Bearer k", "application/json")
    assert json.loads(body) == {"request": "use-0001", "reason": "wrong"}
    for status, code in (404, "not_found"), (400, "bad_request"), (429, "quota_exceeded"):
        with serve(lambda path: error(status, code, "no")) as (url, _):
            with pytest.raises(kinherd.HubError) as e:
                kinherd.report("use-0001", "wrong", hub=url, key="k")
            assert (e.value.status, e.value.code, e.value.message) == (status, code, "no")


def test_number_of_a_sealed_run():
    pytest.importorskip("cryptography")
    from kinherd import sealing as s
    job, device, now = bytes(range(32)), bytes(range(1, 33)), int(time.time())
    key = s.sign_jobkey_ed25519(s.x25519_public(job), device, now - 10, now + 3600)
    good = {"output": {"embedding": [1]}}

    def run(answer):
        """One run whose 200 is answer(the sealed good answer)."""

        def hub(path):
            if path.startswith("/v1/sealing/keys"):
                return 200, {}, json.dumps({"keys": [{"node": "tv", "jobKey": key}]})
            opened = s.open_request(job, s.Binding("tv", "m"), seen[-1][3])
            sealed = base64.b64encode(opened.seal_response("application/json", json.dumps(good).encode())).decode()
            return 200, {"X-Request-ID": "use-0001"}, json.dumps({"charged": 1, **answer(sealed)})

        with serve(hub) as (url, seen):
            return s.run_sealed(url, "k", "m", "text/plain", b"hi", {}, trust_on_first_use=True)

    assert run(lambda sealed: {"sealed": sealed}) == (200, {"charged": 1, "requestId": "use-0001"}, good)
    for bad in {"sealed": "no base64!"}, {"sealed": base64.b64encode(bytes(200)).decode()}, {}:
        with pytest.raises(s.SealingError) as e:
            run(lambda sealed: bad)
        assert (e.value.code, e.value.request_id) == ("sealed_invalid", "use-0001")

# SPDX-License-Identifier: Apache-2.0
"""Offline: a local-only refusal (409 not_local) is raised after one request with the client's default retries.

The fake hub serves ../../testdata/not_local_refusal.json, which the hub's own test
(server/internal/server/noretry_test.go) checks against what the hub sends. Runs with unittest or pytest.
"""

import json
import os
import sys
import unittest

import openai

try:  # newer openai releases use httpx2, older ones httpx
    import httpx2 as httpx
except ImportError:
    import httpx

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "src"))
import aigateway  # noqa: E402

with open(os.path.join(HERE, "..", "..", "testdata", "not_local_refusal.json")) as f:
    REFUSAL = json.load(f)


def fake_hub(headers):
    seen = []

    def handle(request):
        seen.append(request)
        return httpx.Response(REFUSAL["status"], headers=headers, json=REFUSAL["body"])

    return seen, handle


def create(headers):
    seen, handle = fake_hub(headers)
    # The client's default max_retries on purpose: that is what the README examples use.
    c = aigateway.client(hub="http://hub.lan:8080", key="sk-aigw-test", http_client=httpx.Client(transport=httpx.MockTransport(handle)))
    with unittest.TestCase().assertRaises(openai.APIStatusError) as e:
        c.chat.completions.create(model="llm", messages=[{"role": "user", "content": "x"}])
    return seen, e.exception


class NotLocalNoRetry(unittest.TestCase):
    def test_refusal_is_sent_once(self):
        seen, err = create(REFUSAL["headers"])
        self.assertEqual(err.status_code, 409)
        self.assertEqual(err.code, "not_local")
        self.assertEqual(aigateway.path_of(err).missing, ("client-lan",))
        self.assertEqual(len(seen), 1, "the refusal was retried")

    def test_without_the_header_the_sdk_retries(self):
        # What a hub without the header gets: the openai default retries every 409 (here 1 + 2 tries).
        headers = {k: v for k, v in REFUSAL["headers"].items() if k.lower() != "x-should-retry"}
        seen, err = create(headers)
        self.assertEqual(err.status_code, 409)
        self.assertEqual(len(seen), 1 + openai.DEFAULT_MAX_RETRIES)


if __name__ == "__main__":
    unittest.main()

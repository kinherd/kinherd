# SPDX-License-Identifier: Apache-2.0
"""kinherd.run() against a small hub on 127.0.0.1. Runs with unittest or pytest, without the openai package."""

import contextlib
import http.server
import json
import os
import sys
import threading
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "src"))
import kinherd  # noqa: E402

PNG = b"\x89PNG\r\n\x1a\n"
TASKS = {"cls": "image-classification", "text": "text-embedding", "llm": "chat"}


def error(status, code, message, **headers):
    return status, {"Content-Type": "application/json", **headers}, json.dumps({"error": {"code": code, "message": message}})


@contextlib.contextmanager
def serve(answer):
    """A server that records (method, path, headers, body) and answers with answer(path): (status, headers, body) or None to hang up."""
    seen = []

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.do_POST()

        def do_POST(self):
            seen.append((self.command, self.path, self.headers, self.rfile.read(int(self.headers.get("Content-Length") or 0))))
            got = answer(self.path)
            if got is None:
                self.close_connection = True
                return
            status, headers, body = got
            self.send_response(status)
            for k, v in headers.items():
                self.send_header(k, v)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body.encode())

        def log_message(self, *args):
            pass

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    try:
        yield "http://127.0.0.1:%d" % srv.server_address[1], seen
    finally:
        srv.shutdown()
        srv.server_close()


def hub(path):
    if path.startswith("/openai/v1/models/"):
        return 200, {}, json.dumps({"task": TASKS[path.rsplit("/", 1)[1]]})
    model = path.split("/")[3]
    if model == "llm":
        return error(415, "unsupported_media_type", "body is not a JPEG, PNG, WebP, GIF, BMP, HEIF or AVIF image")
    output = {"embedding": [0.5, 1]} if model == "text" else {"labels": [{"label": "cat", "score": 0.9}]}
    return 200, {"X-Aigw-Path": "local", "X-Aigw-Path-Detail": "hub-lan"}, json.dumps({"model": {"id": model}, "output": output, "servedBy": "tv"})


class Run(unittest.TestCase):
    def refused(self, url, *args, **kwargs):
        with self.assertRaises(kinherd.HubError) as e:
            kinherd.run(*args, hub=url, key="k", **kwargs)
        return e.exception

    def test_image(self):
        with serve(hub) as (url, seen):
            r = kinherd.run("cls", PNG, hub=url + "/", key="k")
        self.assertEqual((r.labels, r.embedding, r.raw["servedBy"]), ([{"label": "cat", "score": 0.9}], None, "tv"))
        self.assertEqual((r.path.local, r.path.detail), (True, "hub-lan"))
        method, path, headers, body = seen[0]
        self.assertEqual((method, path, body), ("POST", "/v1/models/cls/run", PNG))
        self.assertEqual(headers["Authorization"], "Bearer k")
        self.assertEqual(headers["User-Agent"], "kinherd-python/" + kinherd.__version__)

    def test_content_types(self):
        import tempfile
        with serve(hub) as (url, seen), tempfile.TemporaryDirectory() as d:
            photo = os.path.join(d, "a.png")
            with open(photo, "wb") as f:
                f.write(PNG)
            kinherd.run("cls", photo, hub=url + "/openai/v1", key="k")
            kinherd.run("cls", PNG, hub=url, key="k")
            r = kinherd.run("text", text="olá", hub=url, key="k")
        self.assertEqual(r.embedding, [0.5, 1])
        self.assertEqual([(h["Content-Type"], b) for _, _, h, b in seen],
                         [("image/png", PNG), ("application/octet-stream", PNG), ("text/plain; charset=utf-8", "olá".encode())])

    def test_one_input(self):
        for kwargs in ({}, {"image": PNG, "text": "x"}):
            with self.assertRaises(ValueError):
                kinherd.run("cls", hub="http://127.0.0.1:9", key="k", **kwargs)

    def test_chat_model(self):
        with serve(hub) as (url, seen):
            e = self.refused(url, "llm", text="hello")
        self.assertEqual((e.status, e.code), (415, "unsupported_media_type"))
        self.assertIn("llm is a chat model: use kinherd.chat()", str(e))

    def test_hub_error(self):
        with serve(lambda path: error(409, "not_local", "local only", **{"X-Aigw-Path-Missing": "client-lan"})) as (url, seen):
            e = self.refused(url, "cls", PNG)
        self.assertEqual((str(e), e.status), ("not_local (409): local only", 409))
        self.assertEqual(kinherd.path_of(e).missing, ("client-lan",))
        self.assertEqual(len(seen), 1)

    def test_page_that_is_not_json(self):
        for status, code in ((403, "unavailable"), (502, "unavailable"), (200, "protocol")):
            with serve(lambda path: (status, {"Content-Type": "text/html"}, "<html>Attention</html>")) as (url, seen):
                e = self.refused(url, "cls", PNG)
            self.assertEqual((e.code, e.status), (code, status))
            self.assertIn(f"HTTP {status} with a body that is not a JSON object", str(e))
            self.assertEqual("may have run" in str(e), status == 502)

    def test_hub_down(self):
        with serve(hub) as (url, _):
            pass
        e = self.refused(url, "cls", PNG)
        self.assertEqual((e.code, e.status), ("unavailable", 0))
        self.assertIn("cannot reach the hub at " + url, str(e))

    def test_address_that_cannot_be_a_hubs(self):
        for url in ("localhost:8080", "http://127.0.0.1:port"):
            e = self.refused(url, "cls", PNG)
            self.assertEqual((e.code, e.status), ("unavailable", 0))
            self.assertIn("cannot reach the hub at " + url, str(e))

    def test_key_that_cannot_be_sent(self):
        with serve(hub) as (url, seen):
            for key in ("sk-aigw-…", "sk-aigw-a\n"):
                with self.assertRaisesRegex(ValueError, "the client key has a character that no key has"):
                    kinherd.run("cls", PNG, hub=url, key=key)
        self.assertEqual(seen, [])

    def test_no_answer_after_sending(self):
        with serve(lambda path: None) as (url, seen):
            e = self.refused(url, "cls", PNG)
        self.assertEqual((e.code, e.status), ("outcome_unknown", 0))
        self.assertIn("it may have run", str(e))
        self.assertEqual(len(seen), 1)

    def test_redirect_does_not_carry_the_key(self):
        with serve(hub) as (other, got):
            for status in (302, 307, 308):
                with serve(lambda path: (status, {"Location": other + path}, "")) as (url, _):
                    self.assertEqual(self.refused(url, "cls", PNG).code, "protocol")
        self.assertEqual(got, [])


if __name__ == "__main__":
    unittest.main()

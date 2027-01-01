#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Offline tests for gateway_client.py: python3 -I tools/gateway_client_test.py (uses only 127.0.0.1)."""
import http.server, importlib.util, json, os, threading, unittest

HERE = os.path.dirname(os.path.abspath(__file__))


def load(env):
    """A fresh copy of the module, imported with exactly these GATEWAY_* variables."""
    for k in [k for k in os.environ if k.startswith("GATEWAY_")]:
        del os.environ[k]
    os.environ.update(env)
    spec = importlib.util.spec_from_file_location("gateway_client_under_test", os.path.join(HERE, "gateway_client.py"))
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


class Handler(http.server.BaseHTTPRequestHandler):
    seen = []

    def do_GET(self):
        Handler.seen.append((self.path, self.headers.get("Authorization")))
        body = json.dumps({"ok": True}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *a):
        pass


class GatewayClientTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.srv = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()
        cls.url = f"http://127.0.0.1:{cls.srv.server_address[1]}"

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()
        cls.srv.server_close()

    def setUp(self):
        Handler.seen.clear()
        self.missing = os.path.join(HERE, "no-such-dir", "none.token")

    def test_no_default_url(self):
        m = load({"GATEWAY_CERT": ""})
        with self.assertRaises(m.GatewayError) as e:
            m.request("/livez")
        self.assertEqual(e.exception.code, "no_url")
        self.assertIn("GATEWAY_URL", str(e.exception))

    def test_source_has_no_lan_address(self):
        with open(os.path.join(HERE, "gateway_client.py")) as f:
            src = f.read()
        for prefix in ("192.168.", "10.0.", "172.16."):
            self.assertNotIn(prefix, src)

    def test_livez_without_token_file(self):
        m = load({"GATEWAY_URL": self.url, "GATEWAY_CERT": "", "GATEWAY_TOKEN_FILE": self.missing})
        self.assertEqual(m.request("/livez"), {"ok": True})
        self.assertEqual(Handler.seen, [("/livez", None)])

    def test_token_needed_elsewhere(self):
        m = load({"GATEWAY_URL": self.url, "GATEWAY_CERT": "", "GATEWAY_TOKEN_FILE": self.missing})
        with self.assertRaises(m.GatewayError) as e:
            m.request("/health")
        self.assertEqual(e.exception.code, "no_token")
        self.assertEqual(Handler.seen, [])

    def test_plain_http_only_for_localhost(self):
        for url in ("http://hub.example:8080", "http://127.0.0.1.example", "ftp://hub.example", "http://localhost@hub.example"):
            m = load({"GATEWAY_URL": url, "GATEWAY_CERT": ""})
            with self.assertRaises(m.GatewayError) as e:
                m.request("/livez")
            self.assertEqual(e.exception.code, "plain_http", url)
        self.assertEqual(Handler.seen, [])

    def test_redirect_is_not_followed(self):
        class Redirect(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(302)
                self.send_header("Location", self.server.target)
                self.send_header("Content-Length", "0")
                self.end_headers()
        other = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        first = http.server.HTTPServer(("127.0.0.1", 0), Redirect)
        first.target = f"http://127.0.0.1:{other.server_address[1]}/stolen"
        for srv in (other, first):
            threading.Thread(target=srv.serve_forever, daemon=True).start()
        tok = os.path.join(HERE, "redirect.token")
        with open(tok, "w") as f:
            f.write("secret-token")
        try:
            m = load({"GATEWAY_URL": f"http://127.0.0.1:{first.server_address[1]}", "GATEWAY_CERT": "", "GATEWAY_TOKEN_FILE": tok})
            with self.assertRaises(m.GatewayError):
                m.request("/health")
        finally:
            os.unlink(tok)
            first.shutdown(); other.shutdown()
        self.assertEqual(Handler.seen, [])

    def test_answers_that_are_not_json(self):
        class Page(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                if self.server.status is None:
                    self.close_connection = True   # hangs up
                    return
                self.send_response(self.server.status)
                self.send_header("Content-Length", "6")
                self.end_headers()
                self.wfile.write(b"<html>")
            log_message = Handler.log_message
        srv = http.server.HTTPServer(("127.0.0.1", 0), Page)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        try:
            m = load({"GATEWAY_URL": f"http://127.0.0.1:{srv.server_address[1]}", "GATEWAY_CERT": ""})
            for status, want in ((403, (403, "http_error")), (200, (200, "not_json")), (None, (0, "no_answer"))):
                srv.status = status
                with self.assertRaises(m.GatewayError) as e:
                    m.request("/livez")
                self.assertEqual((e.exception.status, e.exception.code), want)
        finally:
            srv.shutdown()
            srv.server_close()

    def test_bad_port_is_not_reported_as_sent(self):
        m = load({"GATEWAY_URL": "http://127.0.0.1:port", "GATEWAY_CERT": ""})
        with self.assertRaises(m.GatewayError) as e:
            m.request("/livez", b"x")
        self.assertEqual(e.exception.code, "unreachable")

    def test_unreachable_is_a_gateway_error(self):
        s = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        port = s.server_address[1]
        s.server_close()
        m = load({"GATEWAY_URL": f"http://127.0.0.1:{port}", "GATEWAY_CERT": ""})
        with self.assertRaises(m.GatewayError) as e:
            m.request("/livez")
        self.assertEqual(e.exception.code, "unreachable")


if __name__ == "__main__":
    unittest.main()

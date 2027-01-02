# SPDX-License-Identifier: Apache-2.0
"""Tests for kinherd.sealing against the shared vectors (python3 -m unittest test_aigw_sealing)."""

import copy
import json
import os
import subprocess
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "src"))
import kinherd  # noqa: E402
import kinherd.sealing as s  # noqa: E402

V = json.load(open(os.path.join(HERE, "testdata", "sealing_vectors.json")))
h = bytes.fromhex


class OldPath(unittest.TestCase):
    def test_loads_by_path_without_openai(self):
        code = """
import importlib.util, sys
sys.modules["openai"] = None  # importing it fails
path = list(sys.path)
spec = importlib.util.spec_from_file_location("aigw_sealing", sys.argv[1])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
assert sys.path == path
from kinherd import sealing
assert m.run_sealed is sealing.run_sealed and m.SealingError is sealing.SealingError and m._pin_for is sealing._pin_for
print(m.CONTENT_TYPE)
"""
        r = subprocess.run([sys.executable, "-c", code, os.path.join(HERE, "aigw_sealing.py")], cwd=os.sep,
                           capture_output=True, text=True, timeout=60)
        self.assertEqual((r.returncode, r.stdout.strip()), (0, "application/aigw-sealed"), r.stderr)


class RFC9180(unittest.TestCase):
    def test_a21(self):
        r = V["rfc9180"]
        sk_e, pk_e = s.derive_key_pair(h(r["ikmE"]))
        sk_r, pk_r = s.derive_key_pair(h(r["ikmR"]))
        self.assertEqual((sk_e.hex(), pk_e.hex(), sk_r.hex(), pk_r.hex()), (r["skEm"], r["pkEm"], r["skRm"], r["pkRm"]))
        enc, snd = s.setup_base_s(pk_r, h(r["info"]), sk_e)
        self.assertEqual(enc.hex(), r["enc"])
        self.assertEqual(snd.key.hex(), r["key"])
        self.assertEqual(snd.base_nonce.hex(), r["baseNonce"])
        rcv = s.setup_base_r(enc, sk_r, h(r["info"]))
        for e in r["encryptions"]:
            self.assertEqual(snd.seal(h(e["aad"]), h(e["pt"])).hex(), e["ct"])
            self.assertEqual(rcv.open(h(e["aad"]), h(e["ct"])), h(e["pt"]))


class Envelopes(unittest.TestCase):
    def setUp(self):
        self.jk = V["jobKey"]
        self.req, self.resp = V["request"], V["response"]
        self.b = s.Binding(self.req["node"], self.req["model"], self.req["jti"])

    def test_request_vector(self):
        env, pending = s.seal_request(h(self.jk["jobPub"]), self.b, self.req["contentType"], h(self.req["body"]),
                                      now=self.req["iat"], _sk_e=h(self.req["ephemeralSk"]), _rk_sk=h(self.req["responseSk"]))
        self.assertEqual(env.hex(), self.req["envelope"])
        o = s.open_request(h(self.jk["jobSk"]), self.b, env)
        self.assertEqual((o.content_type, o.iat, o.body), (self.req["contentType"], self.req["iat"], h(self.req["body"])))
        self.assertEqual(o.response_key.hex(), self.req["responsePub"])
        renv = o.seal_response(self.resp["contentType"], h(self.resp["body"]), _sk_e=h(self.resp["ephemeralSk"]))
        self.assertEqual(renv.hex(), self.resp["envelope"])
        self.assertEqual(pending.open_response(renv), (self.resp["contentType"], h(self.resp["body"])))

    def test_direct_vector(self):
        d = V["directRequest"]
        b = s.Binding(d["node"], d["model"], d["jti"])
        env, _ = s.seal_request(h(self.jk["jobPub"]), b, d["contentType"], h(d["body"]), now=d["iat"],
                                _sk_e=h(d["ephemeralSk"]), _rk_sk=h(d["responseSk"]))
        self.assertEqual(env.hex(), d["envelope"])
        with self.assertRaises(s.SealingError):  # the relay binding (no jti) does not open it
            s.open_request(h(self.jk["jobSk"]), s.Binding(d["node"], d["model"]), env)

    def test_header(self):
        kind, kid, enc = s.parse_header(h(self.req["envelope"]))
        self.assertEqual((kind, kid), (s.KIND_REQUEST, self.jk["kid"]))
        self.assertEqual(enc, s.x25519_public(h(self.req["ephemeralSk"])))

    def test_binding_and_tamper(self):
        env = h(self.req["envelope"])
        sk = h(self.jk["jobSk"])
        for b in (s.Binding("tv", self.b.model), s.Binding(self.b.node, "efficientnet-lite4"), s.Binding(self.b.node, self.b.model, "x")):
            with self.assertRaises(s.SealingError) as c:
                s.open_request(sk, b, env)
            self.assertEqual(c.exception.code, "sealed_invalid")
        for i in (5, 13, 20, 60, len(env) - 1):
            bad = bytearray(env)
            bad[i] ^= 1
            with self.assertRaises(s.SealingError):
                s.open_request(sk, self.b, bytes(bad))
        with self.assertRaises(s.SealingError) as c:
            s.open_request(bytes(32), self.b, env)
        self.assertEqual(c.exception.code, "job_key_unknown")

    def test_response_of_other_request(self):
        pub = h(self.jk["jobPub"])
        _, p1 = s.seal_request(pub, self.b, "image/jpeg", b"a")
        with self.assertRaises(s.SealingError):
            p1.open_response(h(self.resp["envelope"]))

    def test_roundtrip_random(self):
        pub, sk = h(self.jk["jobPub"]), h(self.jk["jobSk"])
        env, p = s.seal_request(pub, self.b, "text/plain; charset=utf-8", b"x" * 100000)
        o = s.open_request(sk, self.b, env)
        self.assertEqual(p.open_response(o.seal_response("application/json", b"{}")), ("application/json", b"{}"))


class JobKeys(unittest.TestCase):
    def test_ed25519(self):
        j = V["jobKey"]
        b = s.sign_jobkey_ed25519(h(j["jobPub"]), h(j["deviceSeed"]), j["bundle"]["iat"], j["bundle"]["exp"])
        self.assertEqual(b, j["bundle"])
        jk = s.JobKey.from_json(j["bundle"])
        self.assertEqual(jk.verify(now=j["now"], pinned_fingerprint=j["short"]), j["fingerprint"])
        # fail closed without a pin; TOFU only when asked for, and it hands back the fingerprint to store
        for pin in (None, "", "  "):
            with self.assertRaises(s.SealingError) as c:
                jk.verify(now=j["now"], pinned_fingerprint=pin)
            self.assertEqual(c.exception.code, "job_key_unpinned")
        self.assertEqual(jk.verify(now=j["now"], trust_on_first_use=True), j["fingerprint"])
        with self.assertRaises(s.SealingError) as c:  # a pin always wins over TOFU
            jk.verify(now=j["now"], pinned_fingerprint="0000 0000 0000 0000 0000", trust_on_first_use=True)
        self.assertEqual(c.exception.code, "job_key_mismatch")
        self.assertEqual(jk.fingerprint, j["fingerprint"])
        self.assertEqual(s.short_fingerprint(jk.fingerprint), j["short"])
        with self.assertRaises(s.SealingError) as c:
            jk.verify(now=j["now"], pinned_fingerprint="0000 0000 0000 0000 0000")
        self.assertEqual(c.exception.code, "job_key_mismatch")
        with self.assertRaises(s.SealingError):
            jk.verify(now=j["bundle"]["exp"], pinned_fingerprint=j["short"])
        bad = copy.deepcopy(j["bundle"])
        bad["exp"] += 1
        with self.assertRaises(s.SealingError):
            s.JobKey.from_json(bad).validate(now=j["now"])

    def test_v2(self):
        """Bundle v2 (per-buyer keys, docs/E2E.md §3): the Go reference signature, and no confusion with v1."""
        j = V["jobKey"]
        b = s.sign_jobkey_ed25519(h(j["jobPub"]), h(j["deviceSeed"]), 1798761600, 1799366400, v=2)
        self.assertEqual(b["sig"], "/dCNwC7IiOVc4C4xeNE+vkDJ7USt3A3nYsAps5h6Z/5qtznwJdcCKfHSbTbPpp97wYbI+YvsFEZRt37xREpRDg==")
        jk = s.JobKey.from_json(b)
        self.assertEqual(jk.v, 2)
        jk.validate(now=1798761600)
        for v in (1, 3, True):
            bad = dict(b, v=v)
            with self.assertRaises(s.SealingError):
                s.JobKey.from_json(bad).validate(now=1798761600)

    def test_es256(self):
        e = V["jobKeyES256"]
        jk = s.JobKey.from_json(e["bundle"])
        jk.verify(now=e["now"], pinned_fingerprint=e["fingerprint"])
        bad = copy.deepcopy(e["bundle"])
        bad["iat"] -= 1
        with self.assertRaises(s.SealingError):
            s.JobKey.from_json(bad).validate(now=e["now"])


class RelayHelper(unittest.TestCase):
    """run_sealed against a stub hub that plays the node with the vector job key."""

    def setUp(self):
        import base64
        import http.server
        import threading
        import time
        j = V["jobKey"]
        now = int(time.time())
        jk = s.sign_jobkey_ed25519(h(j["jobPub"]), h(j["deviceSeed"]), now - 60, now + 86400)
        job_sk = h(j["jobSk"])
        self.seen = []
        test = self

        class Hub(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def _send(self, st, obj):
                b = json.dumps(obj).encode()
                self.send_response(st)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(b)))
                self.end_headers()
                self.wfile.write(b)

            def _raw(self, raw):
                if raw is None:
                    return False
                st, b, hdrs = raw
                self.send_response(st)
                for k, v in hdrs.items():
                    self.send_header(k, v)
                self.send_header("Content-Length", str(len(b)))
                self.end_headers()
                self.wfile.write(b)
                return True

            def do_GET(self):
                test.agents.add(self.headers["User-Agent"])
                if self._raw(test.raw):
                    return
                self._send(200, {"model": "m", "keys": test.keys})

            def do_POST(self):
                env = self.rfile.read(int(self.headers["Content-Length"]))
                test.seen.append((self.headers["Content-Type"], env))
                test.agents.add(self.headers["User-Agent"])
                if test.hang_up:
                    self.close_connection = True
                    return
                if self._raw(test.raw_post):
                    return
                if test.answer is not None:
                    return self._send(*test.answer)
                o = s.open_request(job_sk, s.Binding("tv", "m"), env)
                test.opened.append((o.content_type, o.body))
                st, inner = test.node_answer or (200, {"echo": o.body.decode()})
                renv = o.seal_response("application/json", json.dumps(inner).encode())
                self._send(st, {"sealed": base64.b64encode(renv).decode(), "servedBy": "tv"})

        self.srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Hub)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.srv.server_address[1]}"
        self.fp = s.JobKey.from_json(jk).fingerprint
        self.jk = jk
        self.keys = [{"node": "tv", "jobKey": jk}]
        self.answer = None  # a plain (status, body) of the hub to a run
        self.node_answer = None  # the node's (status, body), sealed
        self.opened = []  # (content type, body) the node opened
        self.agents = set()
        self.hang_up = False  # no answer to a run
        self.raw = None  # served on GET (the keys)
        self.raw_post = None  # served on POST (the run)

    def tearDown(self):
        self.srv.shutdown()
        self.srv.server_close()

    def test_fail_closed_then_pinned(self):
        pins = {}
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"hi", pins)
        self.assertEqual(c.exception.code, "job_key_unpinned")
        for text in ("If it is yours, pin the one it shows", "A stranger's you cannot check", "trust_on_first_use=True"):
            self.assertIn(text, c.exception.message)
        self.assertEqual(self.seen, [])  # nothing was sent to an unpinned node
        st, meta, inner = s.run_sealed(self.url, "k", "m", "text/plain", b"hi", pins, trust_on_first_use=True)
        self.assertEqual((st, meta["servedBy"], inner), (200, "tv", {"echo": "hi"}))
        self.assertEqual(pins, {"tv": self.fp})
        self.assertEqual(self.seen[0][0], s.CONTENT_TYPE)
        self.assertNotIn(b"hi", self.seen[0][1][s.HEADER_LEN:])
        st, _, inner = s.run_sealed(self.url, "k", "m", "text/plain", b"again", pins)  # pinned now: no TOFU needed
        self.assertEqual(inner, {"echo": "again"})
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"hi", {"tv": "0" * 64}, trust_on_first_use=True)
        self.assertEqual(c.exception.code, "job_key_mismatch")


    def test_first_fingerprint_is_kept(self):
        """What the README says of a stranger's device: trusted once, then that device or an error."""
        other = s.sign_jobkey_ed25519(s.x25519_public(bytes(32)), bytes(range(32)), self.jk["iat"], self.jk["exp"])
        pins = {}
        s.run_sealed(self.url, "k", "m", "text/plain", b"hi", pins, trust_on_first_use=True)
        for name, code, text in (("tv", "job_key_mismatch", "installed again"), ("new", "job_key_unpinned", "under a new name")):
            self.keys = [{"node": name, "jobKey": other}]
            with self.assertRaises(s.SealingError) as c:
                s.run_sealed(self.url, "k", "m", "text/plain", b"hi", pins)
            self.assertEqual(c.exception.code, code)
            self.assertIn(text, c.exception.message)
        self.assertEqual((pins, len(self.seen)), ({"tv": self.fp}, 1))

    def test_pin_wins_over_tofu(self):
        other = s.sign_jobkey_ed25519(s.x25519_public(bytes(32)), bytes(range(32)), self.jk["iat"], self.jk["exp"])
        self.keys = [{"node": "evil", "jobKey": other}, {"node": "tv", "jobKey": self.jk}]
        pins = {"tv": self.fp}
        s.run_sealed(self.url, "k", "m", "text/plain", b"hi", pins, trust_on_first_use=True)
        self.assertEqual(pins, {"tv": self.fp})  # evil (offered first, unpinned) was never trusted
        self.assertEqual(s.parse_header(self.seen[-1][1])[1], self.jk["kid"])
        # pinned only by device key under another name: still the pinned node (also in the colon form)
        s.run_sealed(self.url, "k", "m", "text/plain", b"hi", {"old-name": self.fp})
        colon = ":".join(self.fp[i:i + 2] for i in range(0, 20, 2))
        s.run_sealed(self.url, "k", "m", "text/plain", b"hi", {"old-name": colon})
        with self.assertRaises(s.SealingError):  # too short to count as a pin: a 19-hex prefix is not enough
            s.run_sealed(self.url, "k", "m", "text/plain", b"hi", {"old-name": ":".join(self.fp[i:i + 2] for i in range(0, 18, 2))})
        # a pinned node with the wrong device key is refused even with TOFU and an unpinned valid key on offer
        unpinned = s.sign_jobkey_ed25519(s.x25519_public(bytes(32)), bytes(range(1, 33)), self.jk["iat"], self.jk["exp"])
        self.keys = [{"node": "tv", "jobKey": other}, {"node": "new", "jobKey": unpinned}]
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"hi", {"tv": self.fp[:20]}, trust_on_first_use=True)
        self.assertEqual(c.exception.code, "job_key_mismatch")

    def test_unsealed_answers(self):
        pins = {"tv": self.fp}
        for status, body, ok in ((200, {"output": {}}, False), (422, {"error": {"code": "inference_failed"}}, False),
                                 (429, {"error": {"code": "rate_limited"}}, True), (409, {"error": {"code": "job_key_unknown"}}, True)):
            self.answer = (status, body)
            if ok:
                st, _, inner = s.run_sealed(self.url, "k", "m", "text/plain", b"x", pins)
                self.assertEqual((st, inner), (status, None))
            else:
                with self.assertRaises(s.SealingError) as c:
                    s.run_sealed(self.url, "k", "m", "text/plain", b"x", pins)
                self.assertEqual(c.exception.code, "sealed_invalid")

    def test_malformed_key_entry(self):
        self.keys = [{"node": "x", "jobKey": {"v": 1}}, {"node": "tv", "jobKey": self.jk}]
        st, _, _ = s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual(st, 200)


    def test_redirect_does_not_carry_authorization(self):
        import http.server
        import threading
        got = []

        class Other(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_GET(self):
                got.append(self.headers.get("Authorization"))
                b = b'{"keys": []}'
                self.send_response(200)
                self.send_header("Content-Length", str(len(b)))
                self.end_headers()
                self.wfile.write(b)

        other = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Other)
        threading.Thread(target=other.serve_forever, daemon=True).start()
        try:
            self.raw = (302, b"", {"Location": f"http://localhost:{other.server_address[1]}/x"})
            with self.assertRaises(s.SealingError):
                s.run_sealed(self.url, "secret-key", "m", "text/plain", b"x", {"tv": self.fp})
            self.assertEqual(got, [])
        finally:
            other.shutdown()
            other.server_close()

    def test_non_json_error_body_is_sealing_error(self):
        self.raw = (502, b"<html>Bad gateway</html>", {"Content-Type": "text/html"})
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual(c.exception.code, "unavailable")  # a proxy page, not a tampered answer
        self.assertIn("502", str(c.exception))
        self.assertEqual(c.exception.status, 502)
        self.raw = (200, b"not json", {})
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual(c.exception.code, "sealed_invalid")

    def test_non_json_run_answer(self):
        self.raw_post = (504, b"<html>Gateway timeout</html>", {"Content-Type": "text/html"})
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual(c.exception.code, "unavailable")
        self.assertIn("504", str(c.exception))
        self.assertEqual(len(self.seen), 1)
        self.raw_post = (200, b"<html>ok</html>", {"Content-Type": "text/html"})
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual(c.exception.code, "sealed_invalid")  # a 2xx must carry a sealed JSON answer

    def test_user_agent(self):
        s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual(self.agents, {"kinherd-python/" + kinherd.__version__})

    def test_hub_down(self):
        self.srv.shutdown()
        self.srv.server_close()
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual((c.exception.code, c.exception.status), ("unavailable", 0))
        self.assertIn("cannot reach the hub at " + self.url, str(c.exception))

    def test_no_answer_to_a_run(self):
        self.hang_up = True
        with self.assertRaises(s.SealingError) as c:
            s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
        self.assertEqual(c.exception.code, "outcome_unknown")
        self.assertEqual(len(self.seen), 1)

    def test_chat_sealed(self):
        pins = {"tv": self.fp}
        self.node_answer = (200, {"object": "chat.completion", "choices": []})
        completion, meta = s.chat_sealed(self.url, "k", "m", "hi", pins, max_tokens=5)
        self.assertEqual((completion["object"], meta), ("chat.completion", {"servedBy": "tv"}))
        ct, body = self.opened[-1]
        self.assertEqual((ct, json.loads(body)), ("application/json", {"max_tokens": 5, "messages": [{"role": "user", "content": "hi"}]}))
        self.node_answer = (400, {"error": {"code": "bad_request", "message": "messages: empty"}})
        with self.assertRaises(s.SealingError) as c:  # the node's own words, from inside the sealed answer
            s.chat_sealed(self.url, "k", "m", [], pins)
        self.assertEqual((str(c.exception), c.exception.status), ("bad_request: messages: empty", 400))
        self.answer = (429, {"error": {"code": "rate_limited", "message": "slow down"}})
        with self.assertRaises(s.SealingError) as c:
            s.chat_sealed(self.url, "k", "m", "hi", pins)
        self.assertEqual((str(c.exception), c.exception.status), ("rate_limited: slow down", 429))
        with self.assertRaises(s.SealingError) as c:  # fails closed without a pin, like run_sealed
            s.chat_sealed(self.url, "k", "m", "hi", {})
        self.assertEqual(c.exception.code, "job_key_unpinned")

    def test_oversized_answer_is_refused(self):
        old = s.MAX_ENVELOPE
        s.MAX_ENVELOPE = 1024
        try:
            self.raw = (200, b'{"keys": [], "pad": "' + b"a" * 4096 + b'"}', {})
            with self.assertRaises(s.SealingError) as c:
                s.run_sealed(self.url, "k", "m", "text/plain", b"x", {"tv": self.fp})
            self.assertIn("larger", str(c.exception))
        finally:
            s.MAX_ENVELOPE = old


if __name__ == "__main__":
    unittest.main()

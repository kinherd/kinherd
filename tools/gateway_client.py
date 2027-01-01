#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Minimal Kinherd client (standard library only), API v1.

  python3 gateway_client.py health                         -> gateway summary
  python3 gateway_client.py livez                          -> {"ok": true} (no token needed)
  python3 gateway_client.py models                         -> installed models (those this token may use)
  python3 gateway_client.py run <model> photo.jpg [...]    -> JSON lines {file, model, ms, backend, path, served, output}
  python3 gateway_client.py embed photo.jpg [more.jpg ...] -> JSON lines {file, ms, path, served, embedding} (default embedding model)
  python3 gateway_client.py similar a.jpg b.jpg            -> cosine similarity of two photos
  python3 gateway_client.py metrics                        -> Prometheus text

Env: GATEWAY_URL (required, e.g. https://hub.example:8443), GATEWAY_TOKEN_FILE, GATEWAY_CERT (pinned self-signed
cert; set it empty, GATEWAY_CERT=, to use the system CA store for a hub with a public certificate),
GATEWAY_EMBED_MODEL (model for embed/similar; default: the gateway's default embedding model via /v1/embed).

"path" is how the hub served the run (X-AIGW-Path-Detail: hub-lan, hub-public, direct-lan, cloud-provider, ...) and
"served" is "Local ✓" when it never left the LAN, else "Not on your network" (docs/SERVER.md, "Local only and the path
indicator"). A local-only key that cannot be served locally fails with 409 not_local and says what was missing.
"""
import http.client, ipaddress, json, math, os, ssl, sys, urllib.error, urllib.parse, urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
URL = os.environ.get("GATEWAY_URL", "")
EMBED_MODEL = os.environ.get("GATEWAY_EMBED_MODEL")
_token = None
_ctx = None
last_path = None  # X-AIGW-Path-Detail of the last answer (None: not reported)

LOCAL_PATHS = ("ipc", "direct-lan", "hub-lan")


def served(detail):
    """'Local ✓' for a local path detail, 'Not on your network' for any other, None when unknown."""
    if not detail:
        return None
    return "Local ✓" if detail in LOCAL_PATHS else "Not on your network"


class GatewayError(Exception):
    """An API error: HTTP status plus the {"error":{"code","message"}} body."""

    def __init__(self, status, code, message, missing=None):
        super().__init__(f"{status} {code}: {message}" + (f" (missing: {missing})" if missing else ""))
        self.status, self.code, self.message, self.missing = status, code, message, missing


NO_TOKEN_PATHS = ("/livez",)


def _base_url():
    if not URL:
        raise GatewayError(0, "no_url", "set GATEWAY_URL to the hub, e.g. GATEWAY_URL=https://hub.example:8443")
    u = urllib.parse.urlsplit(URL)
    host = u.hostname or ""
    if u.scheme != "https" and not (u.scheme == "http" and _loopback(host)):
        raise GatewayError(0, "plain_http", f"GATEWAY_URL {URL!r}: the token is only sent over https:// (http:// only for localhost)")
    return URL.rstrip("/")


def _loopback(host):
    if host.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None   # an answer that redirects is an error: the token is not forwarded


def _context():
    global _ctx
    if _ctx is None:
        cert = os.environ.get("GATEWAY_CERT", os.path.join(HERE, "secrets", "gateway.crt"))
        try:
            _ctx = ssl.create_default_context(cafile=cert or None)
        except (OSError, ssl.SSLError) as e:
            raise GatewayError(0, "bad_cert", f"cannot load GATEWAY_CERT {cert!r}: {e}") from None
    return _ctx


def _token_value():
    global _token
    if _token is None:
        path = os.environ.get("GATEWAY_TOKEN_FILE", os.path.join(HERE, "secrets", "mac.token"))
        try:
            with open(path) as f:
                _token = f.read().strip()
        except OSError as e:
            raise GatewayError(0, "no_token", f"cannot read GATEWAY_TOKEN_FILE {path!r}: {e.strerror}") from None
    return _token


def _auth():
    return _token_value(), _context()


def request(path, body=None, raw=False):
    global last_path
    base = _base_url()
    ctx = _context()
    headers = {"Content-Type": "application/octet-stream",
               # Cloudflare's bot protection blocks the default "Python-urllib" agent.
               "User-Agent": "kinherd-client/0.2 (python)"}
    if path not in NO_TOKEN_PATHS:
        headers["Authorization"] = "Bearer " + _token_value()
    req = urllib.request.Request(base + path, data=body, method="POST" if body is not None else "GET", headers=headers)
    try:
        with urllib.request.build_opener(urllib.request.HTTPSHandler(context=ctx), _NoRedirect).open(req, timeout=120) as r:
            data = r.read()
            last_path = r.headers.get("X-AIGW-Path-Detail")
    except urllib.error.HTTPError as e:
        last_path = e.headers.get("X-AIGW-Path-Detail")
        try:
            err = json.loads(e.read())["error"]
            raise GatewayError(e.code, err.get("code"), err.get("message"), e.headers.get("X-AIGW-Path-Missing")) from None
        except (ValueError, KeyError, TypeError, AttributeError):
            raise GatewayError(e.code, "http_error", f"{e.reason}: not the hub's JSON; does something in front of it answer?") from None
    except (urllib.error.URLError, http.client.InvalidURL) as e:  # before the whole request was sent
        raise GatewayError(0, "unreachable", f"{base}: {getattr(e, 'reason', e)}") from None
    except (OSError, http.client.HTTPException) as e:
        raise GatewayError(0, "no_answer", f"{base}{path}: {e or type(e).__name__}" + ("; it may have run" if body is not None else "")) from None
    if raw:
        return data.decode()
    try:
        return json.loads(data)
    except ValueError:
        raise GatewayError(200, "not_json", f"{base}{path} answered with something that is not JSON; is it the hub's address?") from None


call = request  # backwards-compatible name


def run(model, image_bytes):
    """POST /v1/models/{model}/run -> full response dict."""
    return request(f"/v1/models/{model}/run", image_bytes)


def embed_bytes(image_bytes):
    """Embedding vector + response for one image, using GATEWAY_EMBED_MODEL or the /v1/embed alias."""
    r = run(EMBED_MODEL, image_bytes) if EMBED_MODEL else request("/v1/embed", image_bytes)
    return r["output"]["embedding"], r


def embed(path):
    with open(path, "rb") as f:
        return embed_bytes(f.read())


def cosine(x, y):
    return sum(i * j for i, j in zip(x, y)) / math.sqrt(sum(i * i for i in x) * sum(j * j for j in y))


def main(a):
    try:
        if not a or a[0] == "health":
            print(json.dumps(request("/health")))
        elif a[0] == "livez":
            print(json.dumps(request("/livez")))
        elif a[0] == "models":
            print(json.dumps(request("/v1/models"), indent=2))
        elif a[0] == "metrics":
            print(request("/metrics", raw=True), end="")
        elif a[0] == "run" and len(a) >= 3:
            for p in a[2:]:
                with open(p, "rb") as f:
                    r = run(a[1], f.read())
                d = last_path or r.get("path")
                print(json.dumps({"file": p, "model": r["model"], "ms": r["ms"], "backend": r["backend"], "path": d, "served": served(d),
                                  "output": r["output"]}, ensure_ascii=False))
        elif a[0] == "embed":
            for p in a[1:]:
                e, r = embed(p)
                d = last_path or r.get("path")
                print(json.dumps({"file": p, "ms": r["ms"], "path": d, "served": served(d), "embedding": e}, ensure_ascii=False))
        elif a[0] == "similar" and len(a) == 3:
            x = embed(a[1])
            d1 = last_path or x[1].get("path")
            y = embed(a[2])
            d2 = last_path or y[1].get("path")
            print(round(cosine(x[0], y[0]), 4), file=sys.stdout)
            print(f"path: {d1} / {d2} ({served(d1)} / {served(d2)})", file=sys.stderr)
        else:
            sys.exit(__doc__)
    except GatewayError as e:
        sys.exit(f"gateway error {e}")


if __name__ == "__main__":
    main(sys.argv[1:])

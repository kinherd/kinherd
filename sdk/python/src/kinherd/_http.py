# SPDX-License-Identifier: Apache-2.0
"""One request to the hub's native API (standard library only), with errors that say what happened."""

from __future__ import annotations

import http.client
import json
import urllib.error
import urllib.request
from typing import Any, Mapping, Optional, Tuple

__version__ = "0.1.0"
USER_AGENT = "kinherd-python/" + __version__  # bot protection in front of a hub may block Python's default agent


class HubError(Exception):
    """The hub refused a request, or gave no usable answer.

    ``code`` is the hub's error code (``unauthorized``, ``model_not_found``, ``not_local``, …) or one of this library:
    ``unavailable`` (the hub was not reached, or something in front of it answered), ``outcome_unknown`` (the request
    was sent but no answer came back: it may have run) and ``protocol`` (an answer that is not a hub's). ``status`` is
    the HTTP status, 0 without an answer; ``headers`` are the answer's (``path_of(error).missing``).
    """

    def __init__(self, code: str, message: str, status: int = 0, headers: Optional[Mapping[str, str]] = None):
        super().__init__(f"{code} ({status}): {message}" if status else f"{code}: {message}")
        self.code, self.message, self.status, self.headers = code, message, status, headers or {}


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None  # a redirect becomes an error: the key goes to no other address


def call(hub: str, key: str, method: str, path: str, data: Optional[bytes] = None, content_type: Optional[str] = None,
         *, timeout: float, cap: int) -> Tuple[int, Mapping[str, str], dict]:
    """(status, headers, JSON object) of one request; an answer with an error status is returned, not raised."""
    what = f"{method} {path}"
    headers = {"Authorization": "Bearer " + key, "User-Agent": USER_AGENT}
    if content_type:
        headers["Content-Type"] = content_type
    req = urllib.request.Request(hub.rstrip("/") + path, data=data, method=method, headers=headers)
    try:
        try:
            r = urllib.request.build_opener(_NoRedirect).open(req, timeout=timeout)
        except urllib.error.HTTPError as e:
            r = e
        with r:
            status, got, raw = r.status, r.headers, r.read(cap + 1)
    except (urllib.error.URLError, http.client.InvalidURL) as e:  # before the whole request was sent
        raise HubError("unavailable", f"cannot reach the hub at {hub}: {getattr(e, 'reason', e)}") from e
    except (OSError, http.client.HTTPException) as e:
        why = str(e) or type(e).__name__
        if method == "GET":
            raise HubError("unavailable", f"{what}: no answer from the hub at {hub}: {why}") from e
        raise HubError("outcome_unknown", f"{what}: no answer after the request was sent ({why}); it may have run") from e
    if 300 <= status < 400:
        raise HubError("protocol", f"{what}: the hub answered with a redirect ({status}), which is not followed", status, got)
    if len(raw) > cap:
        raise HubError("protocol", f"{what}: the answer is larger than {cap} bytes", status, got)
    try:
        obj = json.loads(raw)
    except ValueError:
        obj = None
    if isinstance(obj, dict):
        return status, got, obj
    if 200 <= status < 300:
        raise HubError("protocol", f"{what}: HTTP {status} with a body that is not a JSON object; is {hub} the hub's address?", status, got)
    late = "; the request may have run" if method != "GET" and status >= 500 else ""
    raise HubError("unavailable", f"{what}: HTTP {status} with a body that is not a JSON object, so not from the hub but from "
                   f"something in front of it (a proxy, a login page, bot protection){late}", status, got)

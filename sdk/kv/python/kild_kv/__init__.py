"""Client for a Kild key-value store (kv data API, D207). Standard library only (urllib), Python 3.9+.

    kv = KV.from_env("sessions")                 # SESSIONS_KV_URL + SESSIONS_KV_TOKEN
    kv.put("user/42", {"name": "Ada"}, ttl=3600)
    e = kv.get("user/42")                        # None when missing or expired
    kv.put("user/42", {"name": "Ada L."}, if_version=e.version)   # compare-and-set
    for k in kv.iter_keys(prefix="user/"):
        print(k.key)
    for ev in kv.watch(prefix="config/"):
        print(ev.type, ev.key)

Durations (ttl, request_timeout, backoff, watch_idle, retry_after) are seconds; ttl is rounded up to a whole
second. Times are unix ms, 0 meaning never.
"""
from __future__ import annotations

import base64
import functools
import json as _json
import math
import os
import random
import re
import socket
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from email.utils import parsedate_to_datetime
from http.client import HTTPException
from typing import Any, Callable, Dict, Iterator, List, Mapping, Optional, Union

__all__ = [
    "KV", "Entry", "KeyInfo", "ListPage", "WriteResult", "IncrResult", "Stats", "Event", "KVError",
    "KVNetworkError", "env_names",
]

# Defaults (each is a keyword argument of KV).
DEFAULT_REQUEST_TIMEOUT = 30.0  # seconds, each attempt of every request except watch
DEFAULT_RETRIES = 3  # tries again after a 429, a 503 or a network error
DEFAULT_BACKOFF_BASE = 0.5  # seconds, doubles with jitter
DEFAULT_BACKOFF_MAX = 30.0  # seconds; a Retry-After from the server is honoured as sent
DEFAULT_WATCH_IDLE = 45.0  # seconds without a byte (the server pings every 15 s) before a watch reconnects

Value = Union[str, bytes, bytearray, memoryview, Any]


class KVError(Exception):
    """A non-2xx answer (application/problem+json). retry_after is in seconds, 0.0 when absent."""

    def __init__(self, status: int, code: str = "", title: str = "", detail: str = "", retry_after: float = 0.0,
                 current_version: int = 0, index: int = -1, body: Any = None):
        self.status, self.code, self.title, self.detail = status, code, title, detail
        self.retry_after, self.current_version, self.index, self.body = retry_after, current_version, index, body
        msg = "kv: http %d" % status
        if code:
            msg += " " + code
        if title:
            msg += ": " + title
        if detail:
            msg += ": " + detail
        super().__init__(msg)

    @property
    def not_found(self) -> bool:
        """404 not_found: the key is missing or expired."""
        return self.status == 404 and self.code == "not_found"

    @property
    def version_mismatch(self) -> bool:
        """412: if_version or if_absent did not hold; see current_version (0: absent) and, for bulk, index."""
        return self.status == 412

    @property
    def too_old(self) -> bool:
        """410 from watch: list again and watch from the version read before the list."""
        return self.status == 410


class KVNetworkError(Exception):
    """The request never got an answer (DNS, refused, timeout, reset). sent is False when it never left."""

    def __init__(self, message: str, sent: bool = True):
        super().__init__(message)
        self.sent = sent


@dataclass
class Entry:
    key: str
    value: bytes
    version: int = 0
    expires_at: int = 0  # unix ms, 0: never
    content_type: str = ""

    def text(self) -> str:
        return self.value.decode("utf-8")

    def json(self) -> Any:
        try:
            return _json.loads(self.value)
        except ValueError as e:
            raise ValueError('kv: the value of "%s" is not valid JSON (content type "%s"): %s'
                             % (self.key, self.content_type, e))


@dataclass
class KeyInfo:
    key: str
    version: int = 0
    expires_at: int = 0
    size: int = 0
    content_type: str = ""
    value: Optional[bytes] = None  # only with values=True


@dataclass
class ListPage:
    keys: List[KeyInfo]
    cursor: str = ""  # empty on the last page


@dataclass
class WriteResult:
    version: int
    expires_at: int = 0


@dataclass
class IncrResult:
    value: int
    version: int


@dataclass
class Stats:
    keys: int
    size_bytes: int
    version: int  # the write counter: read it before a full listing and watch from it


@dataclass
class Event:
    type: str  # put, delete, expire, clear, resync
    key: str = ""
    ns: str = ""
    version: int = 0
    expires_at: int = 0


def env_names(name: Optional[str] = None) -> Dict[str, str]:
    """The variables from_env reads, the rule Connect uses (D272, pinned by sdk/envnames.json).

    Every run of characters other than ASCII letters and digits becomes one "_", the rest is upper-cased,
    a trailing "_KV" is dropped, and a prefix that starts with a digit or with KILD gets "KV_" in front.
    "sessions" gives SESSIONS_KV_URL and SESSIONS_KV_TOKEN; no name gives KV_URL and KV_TOKEN.
    """
    p = re.sub(r"[^A-Za-z0-9]+", "_", name or "").strip("_").upper()
    if p == "KV":
        p = ""
    elif p.endswith("_KV"):
        p = p[:-3]
    if p[:1].isdigit() or p == "KILD" or p.startswith("KILD_"):
        p = "KV_" + p
    p = p + "_" if p else ""
    return {"url": p + "KV_URL", "token": p + "KV_TOKEN"}


def _encode(value: Value):
    if isinstance(value, str):
        return value.encode("utf-8"), "text/plain; charset=utf-8"
    if isinstance(value, (bytes, bytearray, memoryview)):
        return bytes(value), "application/octet-stream"
    try:
        return _json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode("utf-8"), "application/json"
    except (TypeError, ValueError) as e:
        raise ValueError("kv: the value cannot be encoded as JSON (%s); pass str or bytes to store it as is" % e)


def _wire_bytes(w: Mapping[str, Any]) -> Optional[bytes]:
    """A JSON answer carries a value as "value" (JSON content), "text" (text/*) or "data" (base64)."""
    if isinstance(w.get("text"), str):
        return w["text"].encode("utf-8")
    if isinstance(w.get("data"), str):
        return base64.b64decode(w["data"])
    if "value" in w:
        return _json.dumps(w["value"], ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    return None


def _ttl(ttl: Optional[float]) -> int:
    if not ttl:
        return 0
    if ttl < 0:
        raise ValueError("kv: the ttl %r is negative; pass a positive number of seconds, or leave it out for the "
                         "store's default" % ttl)
    return int(math.ceil(ttl))


def _key_path(key: str) -> str:
    """Percent-encode each segment of a key and keep "/" literal."""
    return "/".join(urllib.parse.quote(s, safe="") for s in key.split("/"))


def _unsent(e: BaseException) -> bool:
    """Connection errors that prove the request never left."""
    r = getattr(e, "reason", e)
    return isinstance(r, (ConnectionRefusedError, socket.gaierror))


class _Fatal(Exception):
    def __init__(self, error: BaseException):
        self.error = error


class _Stay(urllib.request.HTTPRedirectHandler):
    """Following a redirect would carry the token to wherever it points."""

    def redirect_request(self, *_: object) -> None:
        return None


@functools.cache
def _opener() -> urllib.request.OpenerDirector:
    return urllib.request.build_opener(_Stay)


class KV:
    def __init__(self, url: str, token: str, *, namespace: str = "", request_timeout: float = DEFAULT_REQUEST_TIMEOUT,
                 retries: int = DEFAULT_RETRIES, backoff_base: float = DEFAULT_BACKOFF_BASE,
                 backoff_max: float = DEFAULT_BACKOFF_MAX, watch_idle: float = DEFAULT_WATCH_IDLE):
        url = (url or "").strip().rstrip("/")
        if not url:
            raise ValueError("kv: the store url is empty; pass the value of KV_URL (or <NAME>_KV_URL)")
        if not (token or "").strip():
            raise ValueError("kv: the store token is empty; pass the value of KV_TOKEN (or <NAME>_KV_TOKEN)")
        self.url, self._token, self.ns = url, token.strip(), namespace
        self.request_timeout, self.retries = request_timeout, max(0, retries)
        self.backoff_base, self.backoff_max, self.watch_idle = backoff_base, backoff_max, watch_idle
        self._open = _opener().open  # replaceable in tests

    @classmethod
    def from_env(cls, name: Optional[str] = None, env: Optional[Mapping[str, str]] = None, **kwargs: Any) -> "KV":
        """Build from the variables Kild sets when the canvas connects a service to a store."""
        env = os.environ if env is None else env
        n = env_names(name)
        for var in (n["url"], n["token"]):
            if not (env.get(var) or "").strip():
                raise ValueError(
                    "kv: the environment variable %s is not set; connect this service to the key-value store on "
                    "the Kild canvas, then redeploy it so the variable is injected" % var)
        return cls(env[n["url"]], env[n["token"]], **kwargs)

    def namespace(self, ns: str) -> "KV":
        """A client for another namespace of the same store ("" is the default namespace)."""
        c = KV(self.url, self._token, namespace=ns, request_timeout=self.request_timeout, retries=self.retries,
               backoff_base=self.backoff_base, backoff_max=self.backoff_max, watch_idle=self.watch_idle)
        c._open = self._open
        return c

    # -- keys ----------------------------------------------------------------------------------

    def get(self, key: str) -> Optional[Entry]:
        """The value, or None when the key is missing or expired."""
        try:
            h, raw = self._request("GET", "/keys/" + _key_path(key), retry="always")
        except KVError as e:
            if e.not_found:
                return None
            raise
        version = h.get("Kild-Version") or (h.get("ETag") or "").replace("W/", "").strip('"')
        try:
            expires = int(h.get("Kild-Expires-At") or 0)
        except ValueError:
            expires = 0
        return Entry(key, raw, int(version) if str(version).isdigit() else 0, expires, h.get("Content-Type") or "")

    def put(self, key: str, value: Value, *, ttl: Optional[float] = None, if_version: Optional[int] = None,
            if_absent: bool = False, keep_ttl: bool = False, content_type: Optional[str] = None) -> WriteResult:
        """str is stored as text/plain, bytes as application/octet-stream, anything else as JSON.

        Raises KVError with version_mismatch and current_version when if_version or if_absent does not hold.
        """
        raw, ct = _encode(value)
        if if_absent and if_version:
            raise ValueError("kv: if_version and if_absent cannot be combined; if_absent means the key must not exist")
        seconds = _ttl(ttl)
        h = {"Content-Type": content_type or ct}
        if if_version:
            h["If-Match"] = '"%d"' % if_version
        if if_absent:
            h["If-None-Match"] = "*"
        if keep_ttl:
            h["Kild-Keep-Ttl"] = "1"
        r = self._json_req("PUT", "/keys/" + _key_path(key), raw, h, {"ttl": str(seconds)} if seconds else None,
                           "unsent" if if_version or if_absent else "always")
        return WriteResult(r["version"], r.get("expiresAt") or 0)

    def delete(self, key: str, *, if_version: Optional[int] = None) -> bool:
        """Whether the key was there."""
        h = {"If-Match": '"%d"' % if_version} if if_version else {}
        r = self._json_req("DELETE", "/keys/" + _key_path(key), None, h, None, "unsent" if if_version else "always")
        return bool(r.get("deleted"))

    def list(self, *, prefix: str = "", cursor: str = "", limit: int = 0, values: bool = False) -> ListPage:
        """One page of keys, ordered by key bytes on stores with ordered lists."""
        q: Dict[str, str] = {}
        if prefix:
            q["prefix"] = prefix
        if cursor:
            q["cursor"] = cursor
        if limit:
            q["limit"] = str(limit)
        if values:
            q["values"] = "1"
        r = self._json_req("GET", "/keys", None, {}, q, "always")
        keys = [KeyInfo(w["key"], w.get("version", 0), w.get("expiresAt") or 0, w.get("size", 0),
                        w.get("contentType", ""), _wire_bytes(w)) for w in r.get("keys") or []]
        return ListPage(keys, r.get("cursor") or "")

    def iter_keys(self, *, prefix: str = "", limit: int = 0, values: bool = False, cursor: str = "") -> Iterator[KeyInfo]:
        """Every matching key, page after page."""
        while True:
            p = self.list(prefix=prefix, cursor=cursor, limit=limit, values=values)
            yield from p.keys
            if not p.cursor:
                return
            if p.cursor == cursor:
                raise RuntimeError('kv: the server returned the same cursor "%s" twice; stopping so the listing does '
                                   "not loop forever, this is a server bug, report it" % cursor)
            cursor = p.cursor

    def bulk_get(self, keys: List[str]) -> List[Optional[Entry]]:
        """Up to 100 keys in request order, None for a missing key."""
        if not keys:
            return []
        r = self._json("/bulk/get", {"keys": list(keys)}, "always")
        return [Entry(w["key"], _wire_bytes(w) or b"", w.get("version", 0), w.get("expiresAt") or 0,
                      w.get("contentType", "")) if w.get("found") else None for w in r["entries"]]

    def bulk(self, ops: List[Mapping[str, Any]]) -> List[int]:
        """Up to 100 puts and deletes, all or none. Each op is a dict: {"op": "put", "key", "value", "ttl",
        "if_version", "if_absent", "content_type"} or {"op": "delete", "key", "if_version"}. Returns one
        version per op. A failed condition raises KVError with version_mismatch and index. Retried only after
        a 429 or when the request never left."""
        if not ops:
            return []
        wire = []
        for i, op in enumerate(ops):
            m: Dict[str, Any] = {"op": op["op"], "key": op["key"]}
            if op.get("if_version"):
                m["ifVersion"] = op["if_version"]
            if op["op"] == "put":
                if op.get("keep_ttl"):
                    raise ValueError('kv: bulk op %d ("%s"): keep_ttl is not available in a bulk; use put for that key'
                                     % (i, op["key"]))
                if op.get("if_absent") and op.get("if_version"):
                    raise ValueError('kv: bulk op %d ("%s"): if_version and if_absent cannot be combined' % (i, op["key"]))
                v = op.get("value")
                if isinstance(v, str):
                    m["text"], m["contentType"] = v, "text/plain; charset=utf-8"
                elif isinstance(v, (bytes, bytearray, memoryview)):
                    m["data"], m["contentType"] = base64.b64encode(bytes(v)).decode("ascii"), "application/octet-stream"
                else:
                    _encode(v)  # raises a clear error when not JSON
                    m["value"], m["contentType"] = v, "application/json"
                if op.get("content_type"):
                    m["contentType"] = op["content_type"]
                seconds = _ttl(op.get("ttl"))
                if seconds:
                    m["ttl"] = seconds
                if op.get("if_absent"):
                    m["ifAbsent"] = True
            wire.append(m)
        return self._json("/bulk", {"ops": wire}, "unsent")["versions"]

    def incr(self, key: str, delta: int = 1, *, ttl: Optional[float] = None) -> IncrResult:
        """Add delta (may be negative) to a decimal integer value; a missing key starts at 0. KVError 409
        not_a_number or overflow otherwise. Retried only after a 429 or when the request never left, so it never
        counts twice."""
        req: Dict[str, int] = {"delta": int(delta)}
        seconds = _ttl(ttl)
        if seconds:
            req["ttl"] = seconds
        r = self._json("/incr/" + _key_path(key), req, "unsent")
        return IncrResult(r["value"], r["version"])

    def expire(self, key: str, ttl: float) -> WriteResult:
        """Set the expiry to ttl seconds from now (rounded up); 0 removes it. KVError (not_found) when missing."""
        r = self._json("/expire/" + _key_path(key), {"ttl": _ttl(ttl)}, "always")
        return WriteResult(r["version"], r.get("expiresAt") or 0)

    def stats(self) -> Stats:
        r = self._json_req("GET", "", None, {}, None, "always")
        return Stats(r["keys"], r["sizeBytes"], r["version"])

    # -- watch ---------------------------------------------------------------------------------

    def watch(self, *, prefix: str = "", since: int = 0, stop: Optional[threading.Event] = None,
              on_error: Optional[Callable[[BaseException], None]] = None) -> Iterator[Event]:
        """The changes of keys under prefix, as a generator.

        Reconnects by itself after a dropped or silent connection (watch_idle), a 429 or a 5xx, with backoff,
        resuming after the last delivered event (Last-Event-ID). since=0 starts from now (the store version is
        read first, so nothing is missed). Ends when `stop` is set (checked between reads, so within watch_idle),
        when the loop breaks, after a "resync" event (list again, then watch from the version read before the
        list), or by raising KVError: too_old (410) or another 4xx such as 501 no_watch.
        """
        stop = stop or threading.Event()
        report = on_error or (lambda e: None)
        last = since or self.stats().version
        resume, failures, retry_hint = False, 0, 0.0
        while not stop.is_set():
            reason: BaseException
            q = {}
            if prefix:
                q["prefix"] = prefix
            if self.ns:
                q["ns"] = self.ns
            if not resume:
                q["since"] = str(last)
            req = urllib.request.Request(self.url + "/watch?" + urllib.parse.urlencode(q), method="GET")
            req.add_header("Authorization", "Bearer " + self._token)
            req.add_header("Accept", "text/event-stream")
            req.add_header("Cache-Control", "no-cache")
            if resume:
                req.add_header("Last-Event-ID", str(last))
            resp = None
            try:
                try:
                    resp = self._open(req, timeout=self.watch_idle)
                except urllib.error.HTTPError as e:
                    err = self._error(e.code, e.read(), e.headers.get("Retry-After"))
                    if err.status != 429 and (err.status < 500 or err.status == 501):
                        raise _Fatal(err)
                    raise err
                ct = (resp.headers.get("Content-Type") or "").split(";")[0].strip()
                if ct != "text/event-stream":
                    raise _Fatal(ValueError('kv: the watch answer is "%s", not text/event-stream; check that the url '
                                            "points at a Kild key-value store and that no proxy rewrites it" % ct))
                buf, typ, eid, data = "", "", "", []
                ended = False
                while not ended and not stop.is_set():
                    chunk = resp.read1(65536)
                    ended = not chunk
                    buf += chunk.decode("utf-8", "replace") if chunk else ""
                    failures = 0
                    lines = []
                    while True:
                        m = re.search(r"[\r\n]", buf)
                        if not m:
                            break
                        i = m.start()
                        if buf[i] == "\r" and i == len(buf) - 1 and not ended:
                            break  # wait: an LF may follow
                        lines.append(buf[:i])
                        buf = buf[i + (2 if buf[i] == "\r" and buf[i + 1:i + 2] == "\n" else 1):]
                    for line in lines:
                        if line == "":
                            if not data and not typ:
                                continue
                            ev = _parse_event(typ, eid, "\n".join(data))
                            typ, data = "", []
                            if ev.version > 0:
                                last = ev.version
                            yield ev
                            if ev.type == "resync":
                                return
                            continue
                        if line[0] == ":":
                            continue  # heartbeat
                        field, _, value = line.partition(":")
                        if value[:1] == " ":
                            value = value[1:]
                        if field == "event":
                            typ = value
                        elif field == "data":
                            data.append(value)
                        elif field == "id" and "\0" not in value:
                            eid = value
                        elif field == "retry" and value.isdigit():
                            retry_hint = int(value) / 1000.0
                if stop.is_set():
                    return
                reason = ConnectionError("the server ended the stream")
            except _Fatal as f:
                raise f.error from None
            except KVError as e:
                reason = e
            except (socket.timeout, TimeoutError):
                reason = TimeoutError("no data for %.1f s (the server pings every 15 s), so the connection is "
                                      "presumed dead" % self.watch_idle)
            except (urllib.error.URLError, OSError, HTTPException) as e:
                reason = e
            finally:
                if resp is not None:
                    resp.close()
            d = _max(_backoff(self.backoff_base, self.backoff_max, failures), retry_hint)
            if isinstance(reason, KVError) and reason.retry_after > 0:
                d = reason.retry_after
            failures += 1
            report(KVNetworkError("kv: watch reconnecting in %.1f s after version %d: %s" % (d, last, reason)))
            stop.wait(d)
            resume = True

    # -- http ----------------------------------------------------------------------------------

    def _json(self, path: str, body: Any, retry: str) -> Any:
        return self._json_req("POST", path, _json.dumps(body).encode("utf-8"), {"Content-Type": "application/json"},
                              None, retry)

    def _json_req(self, method: str, path: str, body: Optional[bytes], headers: Dict[str, str],
                  query: Optional[Dict[str, str]], retry: str) -> Any:
        _, raw = self._request(method, path, body, headers, query, retry)
        if not raw:
            return {}
        try:
            return _json.loads(raw)
        except ValueError:
            raise ValueError("kv: the answer from %s is not JSON; check that the url points at a Kild key-value store"
                             % (self.url + path))

    def _request(self, method: str, path: str, body: Optional[bytes] = None, headers: Optional[Dict[str, str]] = None,
                 query: Optional[Dict[str, str]] = None, retry: str = "always"):
        """Send with retries. retry="always": 429, 503 and network errors (reads and writes that give the same
        result twice). retry="unsent": 429 and errors before the request left (incr, bulk, conditional writes)."""
        q = dict(query or {})
        if self.ns:
            q["ns"] = self.ns
        url = self.url + path + ("?" + urllib.parse.urlencode(q) if q else "")
        attempt = 0
        while True:
            try:
                return self._once(method, url, body, headers or {})
            except (KVError, KVNetworkError) as e:
                retryable = attempt < self.retries and (
                    (isinstance(e, KVError) and e.status == 429)
                    or (isinstance(e, KVNetworkError) and not e.sent)
                    or (retry == "always" and (isinstance(e, KVNetworkError)
                                               or (isinstance(e, KVError) and e.status == 503))))
                if not retryable:
                    raise
                d = _backoff(self.backoff_base, self.backoff_max, attempt)
                if isinstance(e, KVError) and e.retry_after > 0:
                    d = e.retry_after
                attempt += 1
                time.sleep(d)

    def _once(self, method: str, url: str, body: Optional[bytes], headers: Dict[str, str]):
        req = urllib.request.Request(url, data=body, method=method)
        for k, v in headers.items():
            req.add_header(k, v)
        req.add_header("Authorization", "Bearer " + self._token)
        try:
            with self._open(req, timeout=self.request_timeout) as resp:
                return resp.headers, resp.read()
        except urllib.error.HTTPError as e:
            raise self._error(e.code, e.read(), e.headers.get("Retry-After")) from None
        except (urllib.error.URLError, OSError, HTTPException) as e:
            never = _unsent(e)
            raise KVNetworkError(
                "kv: request to %s failed%s: %s; check that the store url is reachable from here"
                % (url, " before it was sent" if never else "", getattr(e, "reason", e)), sent=not never) from e

    @staticmethod
    def _error(status: int, raw: bytes, retry_after: Optional[str]) -> KVError:
        try:
            p = _json.loads(raw)
            p = p if isinstance(p, dict) else None
        except ValueError:
            p = None
        code = title = detail = ""
        cur, index = 0, -1
        if p:
            code, title, detail = p.get("code", ""), p.get("title", ""), p.get("detail", "")
            cur = p.get("currentVersion") or 0
            index = p["index"] if isinstance(p.get("index"), int) else -1
        else:
            s = raw.decode("utf-8", "replace").strip()
            if s and len(s) < 300:
                detail = s
        ra = 0.0
        if retry_after:
            try:
                ra = _max(0.0, float(retry_after))
            except ValueError:
                try:
                    ra = _max(0.0, parsedate_to_datetime(retry_after).timestamp() - time.time())
                except (TypeError, ValueError):
                    ra = 0.0
        return KVError(status, code, title, detail, ra, cur, index, p)


_max = max


def _parse_event(typ: str, eid: str, data: str) -> Event:
    ev = Event(typ or "message")
    if data:
        try:
            d = _json.loads(data)
        except ValueError as e:
            raise _Fatal(ValueError('kv: a watch event (%s, id "%s") is not valid JSON: %s; this is a server bug, '
                                    "report it" % (ev.type, eid, e)))
        ev.key, ev.ns, ev.version, ev.expires_at = d.get("key", ""), d.get("ns", ""), d.get("version", 0), \
            d.get("expiresAt") or 0
    if not ev.version and eid.isdigit():
        ev.version = int(eid)
    return ev


def _backoff(base: float, max_: float, failures: int) -> float:
    """Exponential with jitter: half to full of min(max, base * 2^failures)."""
    d = min(max_, base * (2 ** failures))
    return d / 2 + random.random() * (d / 2)

"""Client for a Kild queue (queue data API, D207). Standard library only (urllib), Python 3.9+.

    q = Queue.from_env("orders")              # ORDERS_QUEUE_URL + ORDERS_QUEUE_TOKEN
    q.publish({"order": 42}, group="customer-7")

    stop = threading.Event()
    q.consume(lambda m: handle(m.json()), concurrency=4, stop=stop)

Delivery is at least once: handlers must be idempotent. Durations ending in _ms are milliseconds;
request_timeout, pull_grace and retry_after are seconds.
"""
from __future__ import annotations

import base64
import functools
import json as _json
import os
import random
import re
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from email.utils import parsedate_to_datetime
from http.client import HTTPException
from typing import Any, Callable, Dict, List, Mapping, Optional, Union

__all__ = [
    "Queue", "Message", "QueueError", "QueueNetworkError", "PublishResult", "NackResult", "Stats", "env_names",
]

# Defaults (each is a keyword argument of Queue or Queue.consume).
DEFAULT_REQUEST_TIMEOUT = 30.0  # seconds, every request except pull
DEFAULT_PULL_GRACE = 10.0  # seconds added to wait_ms for the HTTP timeout of a pull
_SLOT_POLL = 0.1  # seconds between checks of the stop event while all handler slots are busy

_max = max  # consume() has a parameter named max that shadows the builtin
Body = Union[str, bytes, bytearray, memoryview, Any]


class _Stay(urllib.request.HTTPRedirectHandler):
    """Following a redirect would carry the token to wherever it points."""

    def redirect_request(self, *_: object) -> None:
        return None


@functools.cache
def _opener() -> urllib.request.OpenerDirector:
    return urllib.request.build_opener(_Stay)


class QueueError(Exception):
    """A non-2xx answer (application/problem+json). retry_after is in seconds, 0.0 when absent."""

    def __init__(self, status: int, code: str = "", title: str = "", detail: str = "",
                 retry_after: float = 0.0, body: Any = None):
        self.status, self.code, self.title, self.detail = status, code, title, detail
        self.retry_after, self.body = retry_after, body
        msg = "queue: http %d" % status
        if code:
            msg += " " + code
        if title:
            msg += ": " + title
        if detail:
            msg += ": " + detail
        super().__init__(msg)

    @property
    def stale(self) -> bool:
        """409: stale receipt or lapsed lease, the message went to someone else."""
        return self.status == 409


class QueueNetworkError(Exception):
    """The request never got an answer (DNS, refused, timeout, reset). Retryable."""


@dataclass
class PublishResult:
    id: str
    duplicate: bool


@dataclass
class NackResult:
    dead: bool
    gone: bool


@dataclass
class Stats:
    ready: int
    inflight: int
    dead: int
    delayed: int
    oldest_ready_ms: int


@dataclass
class Message:
    id: str
    receipt: str
    data: bytes  # JSON text for application/json messages, the decoded payload otherwise
    content_type: str = ""
    group: str = ""
    attempts: int = 0
    max_attempts: int = 0
    created_at: int = 0  # unix ms
    visible_until: int = 0  # unix ms
    # set by consume() when the lease is lost; a long handler can poll it to stop early
    lost: threading.Event = field(default_factory=threading.Event, repr=False, compare=False)

    def text(self) -> str:
        return self.data.decode("utf-8")

    def json(self) -> Any:
        try:
            return _json.loads(self.data)
        except ValueError as e:
            raise ValueError('queue: message %s is not valid JSON (content type "%s"): %s'
                             % (self.id, self.content_type, e))


def env_names(name: Optional[str] = None) -> Dict[str, str]:
    """The variables from_env reads, the rule Connect uses (D272, pinned by sdk/envnames.json).

    Every run of characters other than ASCII letters and digits becomes one "_", the rest is upper-cased,
    a trailing "_QUEUE" is dropped, and a prefix that starts with a digit or with KILD gets "Q_" in front.
    "orders" and "orders_queue" give ORDERS_QUEUE_URL and ORDERS_QUEUE_TOKEN; no name gives QUEUE_URL.
    """
    p = re.sub(r"[^A-Za-z0-9]+", "_", name or "").strip("_").upper()
    if p == "QUEUE":
        p = ""
    elif p.endswith("_QUEUE"):
        p = p[:-6]
    if p[:1].isdigit() or p == "KILD" or p.startswith("KILD_"):
        p = "Q_" + p
    p = p + "_" if p else ""
    return {"url": p + "QUEUE_URL", "token": p + "QUEUE_TOKEN"}


def _encode(body: Body):
    if isinstance(body, str):
        return body.encode("utf-8"), "text/plain; charset=utf-8"
    if isinstance(body, (bytes, bytearray, memoryview)):
        return bytes(body), "application/octet-stream"
    try:
        return _json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode("utf-8"), "application/json"
    except (TypeError, ValueError) as e:
        raise ValueError("queue: the message body cannot be encoded as JSON (%s); pass str or bytes to send it as is" % e)


class Queue:
    def __init__(self, url: str, token: str, *, request_timeout: float = DEFAULT_REQUEST_TIMEOUT,
                 pull_grace: float = DEFAULT_PULL_GRACE):
        url = (url or "").strip().rstrip("/")
        if not url:
            raise ValueError("queue: the queue url is empty; pass the value of QUEUE_URL (or <NAME>_QUEUE_URL)")
        if not (token or "").strip():
            raise ValueError("queue: the queue token is empty; pass the value of QUEUE_TOKEN (or <NAME>_QUEUE_TOKEN)")
        self.url, self._token = url, token.strip()
        self.request_timeout, self.pull_grace = request_timeout, pull_grace

    @classmethod
    def from_env(cls, name: Optional[str] = None, env: Optional[Mapping[str, str]] = None, **kwargs: Any) -> "Queue":
        """Build from the variables Kild sets when the canvas connects a service to a queue."""
        env = os.environ if env is None else env
        n = env_names(name)
        for var in (n["url"], n["token"]):
            if not (env.get(var) or "").strip():
                raise ValueError(
                    "queue: the environment variable %s is not set; connect this service to the queue on the "
                    "Kild canvas, then redeploy it so the variable is injected" % var)
        return cls(env[n["url"]], env[n["token"]], **kwargs)

    # -- publish -------------------------------------------------------------------------------

    def publish(self, body: Body, *, content_type: Optional[str] = None, group: Optional[str] = None,
                dedup_id: Optional[str] = None, delay_ms: int = 0, max_attempts: int = 0) -> PublishResult:
        """str is sent as text/plain, bytes as application/octet-stream, anything else as JSON."""
        raw, ct = _encode(body)
        h = {"Content-Type": content_type or ct}
        if group:
            h["Kild-Group"] = group
        if dedup_id:
            h["Kild-Dedup-Id"] = dedup_id
        if delay_ms:
            h["Kild-Delay"] = str(int(delay_ms))
        if max_attempts:
            h["Kild-Max-Attempts"] = str(int(max_attempts))
        r = self._request("POST", "/messages", raw, h, self.request_timeout)
        return PublishResult(r["id"], bool(r.get("duplicate")))

    def publish_batch(self, messages: List[Mapping[str, Any]]) -> List[PublishResult]:
        """All or nothing. Each item is a dict: {"body": ..., "group": ..., "dedup_id": ..., "delay_ms": ...,
        "max_attempts": ..., "content_type": ...}."""
        if not messages:
            return []
        items = []
        for m in messages:
            body = m["body"]
            it: Dict[str, Any] = {}
            if isinstance(body, str):
                it["data"] = base64.b64encode(body.encode("utf-8")).decode("ascii")
                it["contentType"] = "text/plain; charset=utf-8"
            elif isinstance(body, (bytes, bytearray, memoryview)):
                it["data"] = base64.b64encode(bytes(body)).decode("ascii")
                it["contentType"] = "application/octet-stream"
            else:
                it["body"] = body
            for src, dst in (("content_type", "contentType"), ("group", "group"), ("dedup_id", "dedupId"),
                             ("delay_ms", "delayMs"), ("max_attempts", "maxAttempts")):
                if m.get(src):
                    it[dst] = m[src]
            items.append(it)
        r = self._json("POST", "/batch", {"messages": items})
        dup = r.get("duplicate") or []
        return [PublishResult(i, bool(dup[n]) if n < len(dup) else False) for n, i in enumerate(r["ids"])]

    # -- consume primitives --------------------------------------------------------------------

    def pull(self, *, max: int = 0, visibility_ms: int = 0, wait_ms: int = 0) -> List[Message]:
        """Up to `max` messages (1..100, default 1), waiting up to wait_ms (0..20000) for the first."""
        req: Dict[str, int] = {}
        if max:
            req["max"] = max
        if visibility_ms:
            req["visibilityMs"] = visibility_ms
        if wait_ms:
            req["waitMs"] = wait_ms
        r = self._json("POST", "/pull", req, wait_ms / 1000.0 + self.pull_grace)
        out = []
        for w in r["messages"]:
            if "body" in w:
                data = _json.dumps(w["body"], ensure_ascii=False, separators=(",", ":")).encode("utf-8")
            else:
                data = base64.b64decode(w.get("data") or "")
            out.append(Message(w["id"], w["receipt"], data, w.get("contentType", ""), w.get("group", ""),
                               w.get("attempts", 0), w.get("maxAttempts", 0), w.get("createdAt", 0),
                               w.get("visibleUntil", 0)))
        return out

    def ack(self, receipts: Union[str, List[str]]) -> List[str]:
        """Returns "acked", "gone" or "stale" per receipt. Stale is reported here, not raised."""
        lst = [receipts] if isinstance(receipts, str) else list(receipts)
        if not lst:
            return []
        try:
            return self._json("POST", "/ack", {"receipts": lst})["results"]
        except QueueError as e:
            if e.status == 409 and isinstance(e.body, dict) and isinstance(e.body.get("results"), list):
                return e.body["results"]
            raise

    def nack(self, receipt: str, *, delay_ms: Optional[int] = None, error: Optional[str] = None) -> NackResult:
        """Raises QueueError (status 409) on a stale receipt."""
        req: Dict[str, Any] = {"receipt": receipt}
        if delay_ms is not None:
            req["delayMs"] = int(delay_ms)
        if error:
            req["error"] = error
        r = self._json("POST", "/nack", req)
        return NackResult(bool(r.get("dead")), bool(r.get("gone")))

    def extend(self, receipt: str, visibility_ms: int) -> int:
        """Returns the new deadline (unix ms). Raises QueueError (status 409) when the lease ran out or is stale."""
        return self._json("POST", "/extend", {"receipt": receipt, "visibilityMs": int(visibility_ms)})["visibleUntil"]

    def stats(self) -> Stats:
        r = self._request("GET", "", None, {}, self.request_timeout)
        return Stats(r["ready"], r["inflight"], r["dead"], r["delayed"], r["oldestReadyMs"])

    # -- consume loop --------------------------------------------------------------------------

    def consume(self, handler: Callable[[Message], Any], *, concurrency: int = 1, max: int = 10,
                wait_ms: int = 20000, visibility_ms: int = 30000, extend_interval_ms: Optional[float] = None,
                backoff_base_ms: int = 500, backoff_max_ms: int = 30000, poll_interval_ms: int = 1000,
                max_error_length: int = 1000, stop: Optional[threading.Event] = None,
                on_error: Optional[Callable[[BaseException], None]] = None) -> None:
        """Long-poll and run handler(message) with at most `concurrency` threads until `stop` is set.

        The handler's return acks; an exception nacks with its text. The lease is extended every
        extend_interval_ms (default visibility_ms / 2) while the handler runs; message.lost is set if it is lost.
        `stop` is checked between pulls, so a stop takes effect within wait_ms (urllib cannot cancel a request);
        running handlers finish and are acked or nacked first. Raises only when retrying cannot help: 401/403/404
        or another 4xx other than 429.
        """
        stop = stop or threading.Event()
        report = on_error or (lambda e: None)
        concurrency = _max(1, concurrency)
        per_pull = min(_max(1, max), 100)
        interval = (visibility_ms / 2.0 if extend_interval_ms is None else extend_interval_ms) / 1000.0
        sem = threading.Semaphore(concurrency)
        pool = ThreadPoolExecutor(max_workers=concurrency, thread_name_prefix="kild-queue")
        failures = 0
        try:
            while not stop.is_set():
                if not sem.acquire(timeout=_SLOT_POLL):
                    continue
                n = 1
                while n < per_pull and sem.acquire(blocking=False):
                    n += 1
                try:
                    msgs = self.pull(max=n, visibility_ms=visibility_ms, wait_ms=wait_ms)
                except (QueueError, QueueNetworkError) as e:
                    for _ in range(n):
                        sem.release()
                    if isinstance(e, QueueError) and e.status != 429 and e.status < 500:
                        e.args = (str(e) + "; the queue refused the consumer, so retrying will not help: "
                                  "check QUEUE_URL and QUEUE_TOKEN",)
                        raise
                    d = _backoff(backoff_base_ms, backoff_max_ms, failures) / 1000.0
                    if isinstance(e, QueueError) and e.retry_after > 0:
                        d = e.retry_after
                    failures += 1
                    report(QueueNetworkError("queue: pull failed, retrying in %.1f s: %s" % (d, e)))
                    stop.wait(d)
                    continue
                except BaseException:
                    for _ in range(n):
                        sem.release()
                    raise
                failures = 0
                for _ in range(n - len(msgs)):
                    sem.release()
                for m in msgs:
                    pool.submit(self._run_one, handler, m, visibility_ms, interval, max_error_length, report, sem)
                if not msgs and wait_ms <= 0:
                    stop.wait(poll_interval_ms / 1000.0)
        finally:
            pool.shutdown(wait=True)

    def _run_one(self, handler, m: Message, visibility_ms: int, interval: float, max_len: int, report, sem) -> None:
        done = threading.Event()

        def extender() -> None:
            while not done.wait(interval):
                try:
                    self.extend(m.receipt, visibility_ms)
                except QueueError as e:
                    if e.stale:
                        m.lost.set()
                        return
                    report(e)
                except Exception as e:  # network: keep trying until the handler ends
                    report(e)

        t = threading.Thread(target=extender, daemon=True)
        t.start()
        err: Optional[BaseException] = None
        try:
            handler(m)
        except BaseException as e:  # noqa: BLE001 - any failure nacks the message
            err = e
        finally:
            done.set()
            t.join()
            try:
                if m.lost.is_set():
                    report(RuntimeError("queue: message %s: the lease ran out while the handler was running, "
                                        "so it was redelivered; not acking" % m.id))
                elif err is None:
                    if self.ack(m.receipt)[:1] == ["stale"]:
                        report(RuntimeError("queue: message %s: the lease ran out before the ack, so it was redelivered" % m.id))
                else:
                    self.nack(m.receipt, error=(str(err) or type(err).__name__)[:max_len])
            except Exception as e:  # noqa: BLE001
                report(RuntimeError("queue: %s message %s failed (it will be redelivered when its lease ends): %s"
                                    % ("acking" if err is None else "nacking", m.id, e)))
            finally:
                sem.release()

    # -- http ----------------------------------------------------------------------------------

    def _json(self, method: str, path: str, body: Any, timeout: Optional[float] = None) -> Any:
        return self._request(method, path, _json.dumps(body).encode("utf-8"), {"Content-Type": "application/json"},
                             self.request_timeout if timeout is None else timeout)

    def _request(self, method: str, path: str, body: Optional[bytes], headers: Dict[str, str], timeout: float) -> Any:
        req = urllib.request.Request(self.url + path, data=body, method=method)
        for k, v in headers.items():
            req.add_header(k, v)
        req.add_header("Authorization", "Bearer " + self._token)
        req.add_header("Accept", "application/json")
        try:
            with _opener().open(req, timeout=timeout) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as e:
            raise self._error(e.code, e.read(), e.headers.get("Retry-After")) from None
        except (urllib.error.URLError, OSError, HTTPException) as e:
            raise QueueNetworkError(
                "queue: request to %s failed: %s; check that the queue url is reachable from here"
                % (self.url + path, getattr(e, "reason", e))) from e
        if not raw:
            return None
        try:
            return _json.loads(raw)
        except ValueError:
            raise ValueError("queue: the answer from %s is not JSON; check that the url points at a Kild queue"
                             % (self.url + path))

    @staticmethod
    def _error(status: int, raw: bytes, retry_after: Optional[str]) -> QueueError:
        try:
            p = _json.loads(raw)
            p = p if isinstance(p, dict) else None
        except ValueError:
            p = None
        code = title = detail = ""
        if p:
            code, title, detail = p.get("code", ""), p.get("title", ""), p.get("detail", "")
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
        return QueueError(status, code, title, detail, ra, p)


def _backoff(base_ms: float, max_ms: float, failures: int) -> float:
    """Exponential with jitter: half to full of min(max, base * 2^failures)."""
    d = min(max_ms, base_ms * (2 ** failures))
    return d / 2 + random.random() * (d / 2)

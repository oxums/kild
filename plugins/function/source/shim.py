# Kild's Python function shim (f/source). It serves the user's module over
# HTTP on $PORT with the contract of the isolate bootstrap: the module
# defines fetch(request, env, ctx), scheduled(event, env, ctx) and
# queue(batch, env, ctx), plain or async. A request carrying x-kild-trigger
# and the deployment's trigger token calls scheduled() or queue(); any other
# request goes to fetch(). User code imports helpers with `from kild import
# Response`.
import asyncio
import importlib.util
import inspect
import json
import os
import signal
import sys
import threading
import time
import traceback
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.modules.setdefault("kild", sys.modules[__name__])  # `import kild` gets these classes

TOKEN = os.environ.pop("KILD_TRIGGER_TOKEN", "")  # the handlers never see it


class Request:
    def __init__(self, method, url, path, headers, body):
        self.method, self.url, self.path, self.headers, self.body = method, url, path, headers, body

    def text(self):
        return self.body.decode("utf-8", "replace")

    def json(self):
        return json.loads(self.body or b"null")


class Response:
    def __init__(self, body=b"", status=200, headers=None):
        if isinstance(body, str):
            body = body.encode()
        self.body, self.status, self.headers = body or b"", status, dict(headers or {})

    @staticmethod
    def json(data, status=200, headers=None):
        h = {"content-type": "application/json"}
        h.update(headers or {})
        return Response(json.dumps(data), status, h)


def to_response(v):
    if isinstance(v, Response):
        return v
    if v is None:
        return Response(status=204)
    if isinstance(v, (dict, list)):
        return Response.json(v)
    if isinstance(v, bytes):
        return Response(v, headers={"content-type": "application/octet-stream"})
    return Response(str(v), headers={"content-type": "text/plain; charset=utf-8"})


def problem(status, title, detail):
    return Response.json({"title": title, "detail": detail}, status, {"content-type": "application/problem+json"})


class Ctx:
    def wait_until(self, aw):
        if inspect.isawaitable(aw):
            asyncio.run_coroutine_threadsafe(_wrap(aw), LOOP)

    waitUntil = wait_until


async def _wrap(aw):
    try:
        await aw
    except Exception:
        traceback.print_exc()


class Event:
    def __init__(self, cron, scheduled_time):
        self.type, self.cron, self.scheduled_time, self.retry = "scheduled", cron, scheduled_time, True
        self.scheduledTime = scheduled_time

    def no_retry(self):
        self.retry = False

    noRetry = no_retry


class Message:
    def __init__(self, batch, raw):
        self._batch = batch
        self.id = str(raw.get("id"))
        self.body = raw.get("body")
        self.attempts = int(raw.get("attempts") or 1)
        self.timestamp = raw.get("timestamp")

    def ack(self):
        self._batch.retries.discard(self.id)

    def retry(self):
        self._batch.retries.add(self.id)


class Batch:
    def __init__(self, body):
        self.queue = str(body.get("queue") or "")
        self.retries = set()
        self.messages = [Message(self, m) for m in body.get("messages") or []]

    def ack_all(self):
        self.retries.clear()

    def retry_all(self):
        self.retries.update(m.id for m in self.messages)

    ackAll, retryAll = ack_all, retry_all


LOOP = asyncio.new_event_loop()
threading.Thread(target=LOOP.run_forever, daemon=True).start()


def call(fn, *args):
    out = fn(*args)
    if inspect.isawaitable(out):
        out = asyncio.run_coroutine_threadsafe(_await(out), LOOP).result()
    return out


async def _await(aw):
    return await aw


def load(entry):
    sys.path.insert(0, os.path.dirname(entry))
    spec = importlib.util.spec_from_file_location(os.path.splitext(os.path.basename(entry))[0], entry)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


ENTRY = os.environ.get("KILD_ENTRY", "/app/main.py")
USER = load(ENTRY)
ENV = dict(os.environ)


def trigger(kind, req):
    try:
        body = req.json() or {}
    except ValueError:
        body = {}
    ctx = Ctx()
    if kind == "schedule":
        fn = getattr(USER, "scheduled", None)
        if fn is None:
            return problem(501, "No scheduled handler", "This function has a schedule but defines no scheduled(event, env, ctx). Add one, or remove the schedule.")
        ev = Event(str(body.get("cron") or ""), body.get("scheduledTime") or int(time.time() * 1000))
        call(fn, ev, ENV, ctx)
        return Response(status=204, headers={"x-kild-retry": "true" if ev.retry else "false"})
    if kind == "queue":
        fn = getattr(USER, "queue", None)
        if fn is None:
            return problem(501, "No queue handler", "This function consumes a queue but defines no queue(batch, env, ctx). Add one, or remove the queue trigger.")
        batch = Batch(body)
        call(fn, batch, ENV, ctx)
        return Response.json({"retry": sorted(batch.retries)})
    return problem(400, "Unknown trigger", "x-kild-trigger %s is not one of schedule, queue." % kind)


def handle(req):
    try:
        kind = req.headers.get("x-kild-trigger")
        if kind and TOKEN and req.headers.get("x-kild-trigger-token") == TOKEN:
            return trigger(kind, req)
        fn = getattr(USER, "fetch", None)
        if fn is None:
            return problem(501, "No fetch handler", "This function defines no fetch(request, env, ctx), so it cannot answer HTTP. Add one: def fetch(request, env, ctx): return 'hi'.")
        if kind:  # a trigger header without the token is someone else's request
            req.headers.pop("x-kild-trigger", None)
            req.headers.pop("x-kild-trigger-token", None)
        return to_response(call(fn, req, ENV, Ctx()))
    except Exception as e:
        traceback.print_exc()
        return problem(500, "The function threw", "%s: %s. The stack trace is in the function's logs." % (type(e).__name__, e))


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def any(self):
        n = int(self.headers.get("content-length") or 0)
        body = self.rfile.read(n) if n else b""
        headers = {k.lower(): v for k, v in self.headers.items()}
        url = "http://%s%s" % (headers.get("host", "localhost"), self.path)
        res = handle(Request(self.command, url, self.path, headers, body))
        self.send_response(res.status)
        for k, v in res.headers.items():
            if k.lower() != "content-length":
                self.send_header(k, v)
        self.send_header("content-length", str(len(res.body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(res.body)

    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = do_HEAD = do_OPTIONS = any

    def log_message(self, fmt, *args):
        pass  # the router logs requests; stdout stays the function's own output


def main():
    port = int(os.environ.get("PORT", "8080"))
    server = ThreadingHTTPServer(("0.0.0.0", port), Handler)
    server.daemon_threads = True
    stop = lambda *_: threading.Thread(target=server.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print("kild: %s listening on :%d" % (ENTRY, port), flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()

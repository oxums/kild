# Kild's Python function shim (f/source). It serves the user's module over
# HTTP on $PORT with the contract of the isolate bootstrap: the module
# defines fetch(request, env, ctx), scheduled(event, env, ctx) and
# queue(batch, env, ctx), plain or async. A request carrying x-kild-trigger
# and the deployment's trigger token calls scheduled() or queue(); any other
# request goes to fetch(). User code imports helpers with `from kild import
# Response`. A body that is a generator (or an async one) is streamed.
import asyncio
import hmac
import importlib.util
import inspect
import json
import os
import re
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
    """body: str, bytes, or an iterable of them (async too), sent as it comes.
    A header whose value is a list is sent once for each item (set-cookie)."""

    def __init__(self, body=b"", status=200, headers=None):
        if isinstance(body, str):
            body = body.encode()
        self.body, self.status, self.headers = b"" if body is None else body, status, dict(headers or {})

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
    if inspect.isgenerator(v) or inspect.isasyncgen(v):
        return Response(v, headers={"content-type": "text/plain; charset=utf-8"})
    return Response(str(v), headers={"content-type": "text/plain; charset=utf-8"})


def sendable(res):
    """What would break the answer once its status is out, or smuggle in another header, is the handler's error."""
    res.status = int(res.status)
    if not 200 <= res.status <= 999:
        raise ValueError("the status %d is not one of an answer: use 200 to 599" % res.status)
    for k, v in res.headers.items():
        for one in v if isinstance(v, (list, tuple)) else [v]:
            if re.search("[^\t -~\x80-\xff]", "%s: %s" % (k, one)):
                raise ValueError("the header %r has a line break or a character that headers cannot have: encode its value, e.g. with urllib.parse.quote" % k)
    if not isinstance(res.body, (bytes, bytearray, memoryview)) and not hasattr(res.body, "__iter__") and not hasattr(res.body, "__aiter__"):
        raise TypeError("the body is of type %s: use str, bytes, or an iterable of them" % type(res.body).__name__)
    return res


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


def loop():
    while True:  # sys.exit() in a coroutine ends run_forever, and every async call after it would wait forever
        try:
            LOOP.run_forever()
        except BaseException:
            traceback.print_exc()


threading.Thread(target=loop, daemon=True).start()


def call(fn, *args):
    out = fn(*args)
    if inspect.isawaitable(out):
        out = asyncio.run_coroutine_threadsafe(_await(out), LOOP).result()
    return out


async def _await(aw):
    return await aw


def pieces(body):
    """The parts of a streamed body as bytes; closing this closes the function's generator."""
    if hasattr(body, "__aiter__"):
        it = body.__aiter__()
        try:
            while True:
                try:
                    part = asyncio.run_coroutine_threadsafe(_await(it.__anext__()), LOOP).result()
                except StopAsyncIteration:
                    return
                yield part.encode() if isinstance(part, str) else bytes(part)
        finally:
            if hasattr(it, "aclose"):
                asyncio.run_coroutine_threadsafe(_await(it.aclose()), LOOP).result()
    try:
        for part in body:
            yield part.encode() if isinstance(part, str) else bytes(part)
    finally:
        if hasattr(body, "close"):
            body.close()


def load(entry):
    sys.path.insert(0, os.path.dirname(entry))
    spec = importlib.util.spec_from_file_location(os.path.splitext(os.path.basename(entry))[0], entry)
    mod = importlib.util.module_from_spec(spec)
    sys.modules.setdefault(spec.name, mod)  # dataclasses, typing and pickle look it up there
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


def trusted(key):
    return TOKEN != "" and hmac.compare_digest((key or "").encode(), TOKEN.encode())


def handle(req):
    try:
        kind = req.headers.get("x-kild-trigger")
        if kind and trusted(req.headers.get("x-kild-trigger-token")):
            return trigger(kind, req)
        fn = getattr(USER, "fetch", None)
        if fn is None:
            return problem(501, "No fetch handler", "This function defines no fetch(request, env, ctx), so it cannot answer HTTP. Add one: def fetch(request, env, ctx): return 'hi'.")
        # Without the right token this is someone else's request.
        req.headers.pop("x-kild-trigger", None)
        req.headers.pop("x-kild-trigger-token", None)
        return sendable(to_response(call(fn, req, ENV, Ctx())))
    except (Exception, SystemExit) as e:
        traceback.print_exc()
        return problem(500, "The function threw", "%s: %s. The stack trace is in the function's logs." % (type(e).__name__, e))


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    disable_nagle_algorithm = True

    def read_body(self):
        if "chunked" not in (self.headers.get("transfer-encoding") or "").lower():
            n = int(self.headers.get("content-length") or 0)
            body = self.rfile.read(n) if n else b""
            if len(body) < n:
                raise ConnectionError("the client left before its request was whole")
            return body
        parts = []
        while True:
            size = int(self.rfile.readline(1024).split(b";")[0], 16)
            if size == 0:
                while self.rfile.readline(65537).strip():
                    pass  # trailers
                return b"".join(parts)
            part = self.rfile.read(size)
            if len(part) != size or self.rfile.readline(3) != b"\r\n":
                raise ConnectionError("the client left before the request was whole")
            parts.append(part)

    def any(self):
        with CALLS:
            CALLS.running += 1
        try:
            self.answer()
        except ConnectionError:
            self.close_connection = True  # the client left
        finally:
            with CALLS:
                CALLS.running -= 1
                CALLS.notify_all()

    def answer(self):
        try:
            body = self.read_body()
        except ValueError:
            self.close_connection = True
            return self.send_error(400)
        headers = {}
        for k, v in self.headers.items():
            k = k.lower()
            headers[k] = headers[k] + ("; " if k == "cookie" else ", ") + v if k in headers else v
        url = "http://%s%s" % (headers.get("host", "localhost"), self.path)
        res = handle(Request(self.command, url, self.path, headers, body))
        whole = isinstance(res.body, (bytes, bytearray, memoryview))
        self.send_response(res.status)
        for k, v in res.headers.items():
            if k.lower() in ("content-length", "transfer-encoding"):
                continue
            for one in v if isinstance(v, (list, tuple)) else [v]:
                self.send_header(k, one)
        bare = res.status in (204, 304)
        chunked = not whole and not bare and self.request_version != "HTTP/1.0"
        if whole and not bare:
            self.send_header("content-length", str(len(res.body)))
        elif chunked:
            self.send_header("transfer-encoding", "chunked")
        elif not bare:
            self.send_header("connection", "close")  # HTTP/1.0: the end of the connection is the end of the answer
        self.end_headers()
        if whole:
            if self.command != "HEAD" and not bare:
                self.wfile.write(res.body)
            return
        stream = pieces(res.body)
        try:
            if self.command == "HEAD" or bare:
                return
            for part in stream:
                if part:
                    self.wfile.write(b"%x\r\n%s\r\n" % (len(part), part) if chunked else part)
            if chunked:
                self.wfile.write(b"0\r\n\r\n")
        except ConnectionError:
            raise
        except (Exception, SystemExit):
            traceback.print_exc()
            self.close_connection = True  # without the last chunk: the client sees that the answer is not whole
        finally:
            stream.close()

    def __getattr__(self, name):  # http.server calls do_<method>, whatever the method is
        if name.startswith("do_"):
            return self.any
        raise AttributeError(name)

    def log_message(self, fmt, *args):
        pass  # the router logs requests; stdout stays the function's own output


CALLS = threading.Condition()  # running: how many calls are in progress
CALLS.running = 0


class Server(ThreadingHTTPServer):
    daemon_threads = True
    request_queue_size = 128


def main():
    port = int(os.environ.get("PORT", "8080"))
    server = Server(("0.0.0.0", port), Handler)
    stop = lambda *_: threading.Thread(target=server.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    print("kild: %s listening on :%d" % (ENTRY, port), flush=True)
    server.serve_forever()
    server.socket.close()
    with CALLS:
        CALLS.wait_for(lambda: CALLS.running == 0, 10)
    sys.stdout.flush()
    os._exit(0)  # threads of the function's own do not hold it up


if __name__ == "__main__":
    main()

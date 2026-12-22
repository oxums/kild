# The component around a Python function. It runs twice: while the component is
# built, up to the end of this file (what is imported then is in the component,
# as there are no files later), and for each request, in Handler.handle.
#
# The module defines fetch(request, env, ctx), scheduled(event, env, ctx) and
# queue(batch, env, ctx), plain or async, or it answers wasi:http itself with a
# class of its own under @incoming_handler.guest.
import asyncio
import encodings.idna  # noqa: F401  Python loads these when they are first used, too late here
import encodings.latin_1  # noqa: F401
import heapq
import importlib.util
import inspect
import os
import sys
import time
import traceback

import componentize_py_exports
import poll_loop
from componentize_py_types import Ok
from kild import Batch, Event, Request, problem, to_response
from wit.exports.wasi.http_v0_2 import incoming_handler
from wit.imports.wasi.clocks_v0_2 import monotonic_clock
from wit.imports.wasi.http_v0_2 import types as http
from wit.imports.wasi.io_v0_2 import poll

ENTRY = "%ENTRY%"
NO_HANDLER = "kild: no handler"  # python.py looks for it


class Loop(poll_loop.PollLoop):
    """componentize-py's event loop, with timers (asyncio.sleep, timeouts) and asyncio.run."""

    def __init__(self):
        super().__init__()
        self.timers = []

    def time(self):
        return time.monotonic()

    def call_at(self, when, callback, *args, context=None):
        timer = asyncio.TimerHandle(when, callback, args, self, context)
        heapq.heappush(self.timers, timer)
        return timer

    def call_later(self, delay, callback, *args, context=None):
        return self.call_at(self.time() + delay, callback, *args, context=context)

    def call_soon_threadsafe(self, callback, *args, context=None):
        return self.call_soon(callback, *args, context=context)

    def create_task(self, coro, **options):
        return asyncio.Task(coro, loop=self, **options)

    def _timer_handle_cancelled(self, handle):
        pass

    def call_exception_handler(self, context):
        print("asyncio:", context.get("message"), repr(context.get("exception") or ""), file=sys.stderr)

    async def shutdown_asyncgens(self):
        pass

    async def shutdown_default_executor(self, timeout=None):
        pass

    def run_in_executor(self, executor, func, *args):
        raise RuntimeError("WebAssembly has no threads: call the function directly instead of asyncio.to_thread or run_in_executor")

    def run_until_complete(self, future):
        future = asyncio.ensure_future(future, loop=self)
        outer = asyncio.events._get_running_loop()
        asyncio.events._set_running_loop(self)
        self.running = True
        try:
            while not future.done():
                self.turn()
        finally:
            self.running = False
            asyncio.events._set_running_loop(outer)
        return future.result()

    def turn(self):
        while self.timers and (self.timers[0]._cancelled or self.timers[0]._when <= self.time()):
            self.handles.append(heapq.heappop(self.timers))
        handles, self.handles = self.handles, []
        for handle in handles:
            if not handle._cancelled:
                handle._run()
        waiting = []
        for pollable, waker in self.wakers:
            if waker.done():  # its task was cancelled
                pollable.__exit__(None, None, None)
            else:
                waiting.append((pollable, waker))
        self.wakers = waiting
        if self.handles:
            return
        timer = None
        if self.timers:
            left = max(0, self.timers[0]._when - self.time())
            timer = monotonic_clock.subscribe_duration(int(left * 1e9))
        pollables = [p for p, _ in waiting] + ([timer] if timer else [])
        if not pollables:
            if not handles:
                raise RuntimeError("the function waits for something that never comes: nothing it started is still running")
            return
        ready = set(poll.poll(pollables))
        if timer:
            timer.__exit__(None, None, None)
        self.wakers = []
        for i, (pollable, waker) in enumerate(waiting):
            if i in ready:
                pollable.__exit__(None, None, None)
                waker.set_result(None)
            else:
                self.wakers.append((pollable, waker))


asyncio.new_event_loop = asyncio.events.new_event_loop = Loop  # asyncio.run in a function's own code


class Ctx:
    def __init__(self):
        self.tasks = []

    def wait_until(self, aw):
        if inspect.isawaitable(aw):
            self.tasks.append(aw)

    waitUntil = wait_until


def load():
    path = os.path.join("/0", ENTRY)  # /0 is the function's folder
    sys.path.insert(0, os.path.dirname(path))
    name = os.path.splitext(os.path.basename(path))[0]
    if name in sys.modules:
        name = "function_" + name
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


def call(loop, fn, *args):
    out = fn(*args)
    if not inspect.isawaitable(out):
        return out

    async def wait():
        return await out

    return loop.run_until_complete(wait())


def trigger(loop, kind, req, ctx):
    try:
        body = req.json()
    except ValueError:
        body = None
    if not isinstance(body, dict):
        body = {}
    env = dict(os.environ)
    if kind == "schedule":
        fn = getattr(USER, "scheduled", None)
        if fn is None:
            return problem(501, "No scheduled handler", "This function has a schedule but defines no scheduled(event, env, ctx). Add one, or remove the schedule.")
        event = Event(str(body.get("cron") or ""), body.get("scheduledTime") or int(time.time() * 1000))
        call(loop, fn, event, env, ctx)
        res = to_response(None)
        res.headers["x-kild-retry"] = "true" if event.retry else "false"
        return res
    if kind == "queue":
        fn = getattr(USER, "queue", None)
        if fn is None:
            return problem(501, "No queue handler", "This function consumes a queue but defines no queue(batch, env, ctx). Add one, or remove the queue trigger.")
        batch = Batch(body)
        call(loop, fn, batch, env, ctx)
        return to_response({"retry": sorted(batch.retries)})
    return problem(400, "Unknown trigger", "x-kild-trigger %s is not one of schedule, queue." % kind)


def answer(loop, req, ctx):
    try:
        # The runner takes these off every request that is not Kild's own.
        req.headers.pop("x-kild-trigger-token", None)
        kind = req.headers.pop("x-kild-trigger", None)
        if kind:
            return trigger(loop, kind, req, ctx)
        fn = getattr(USER, "fetch", None)
        if fn is None:
            return problem(501, "No fetch handler", "This function defines no fetch(request, env, ctx), so it cannot answer HTTP. Add one: def fetch(request, env, ctx): return 'hi'.")
        return to_response(call(loop, fn, req, dict(os.environ), ctx))
    except (Exception, SystemExit) as e:
        traceback.print_exc()
        return problem(500, "The function threw", "%s: %s. The stack trace is in the function's logs." % (type(e).__name__, e))


async def read(incoming):
    headers = {}
    for name, value in incoming.headers().entries():
        name, value = name.lower(), value.decode("utf-8", "replace")
        headers[name] = headers[name] + ("; " if name == "cookie" else ", ") + value if name in headers else value
    method, scheme = incoming.method(), incoming.scheme()
    method = method.value if isinstance(method, http.Method_Other) else type(method).__name__.removeprefix("Method_").upper()
    host = incoming.authority() or headers.get("host") or "localhost"
    headers.setdefault("host", host)
    path = incoming.path_with_query() or "/"
    url = "%s://%s%s" % ("https" if isinstance(scheme, http.Scheme_Https) else "http", host, path)
    stream, parts = poll_loop.Stream(incoming.consume()), []
    while (part := await stream.next()) is not None:
        parts.append(part)
    return Request(method, url, path, headers, b"".join(parts))


def pieces(loop, body):
    if isinstance(body, (bytes, bytearray, memoryview)):
        yield bytes(body)
        return
    asynchronous = hasattr(body, "__aiter__")
    parts = body.__aiter__() if asynchronous else iter(body)
    try:
        while True:
            try:
                part = call(loop, parts.__anext__) if asynchronous else next(parts)
            except (StopIteration, StopAsyncIteration):
                return
            yield part.encode() if isinstance(part, str) else bytes(part)
    finally:
        if asynchronous and hasattr(parts, "aclose"):
            call(loop, parts.aclose)
        elif hasattr(parts, "close"):
            parts.close()


def send(loop, req, res, out):
    fields = []
    for name, value in res.headers.items():
        if name.lower() not in ("content-length", "transfer-encoding"):
            for one in value if isinstance(value, (list, tuple)) else [value]:
                fields.append((name.lower(), str(one).encode()))
    bare = req.method == "HEAD" or res.status in (204, 304)
    if isinstance(res.body, (bytes, bytearray, memoryview)) and not bare:
        fields.append(("content-length", str(len(res.body)).encode()))
    outgoing = http.OutgoingResponse(http.Fields.from_list(fields))
    outgoing.set_status_code(res.status)
    sink = poll_loop.Sink(outgoing.body())
    http.ResponseOutparam.set(out, Ok(outgoing))
    if not bare:
        for part in pieces(loop, res.body):
            if part:
                call(loop, sink.send, part)
    sink.close()  # not after an error: the client sees that the answer is not whole


class Handler:
    def handle(self, incoming, out):
        loop, ctx = Loop(), Ctx()
        asyncio.set_event_loop(loop)
        try:
            req = call(loop, read, incoming)
            try:
                send(loop, req, answer(loop, req, ctx), out)
            except (Exception, SystemExit):
                traceback.print_exc()
            for aw in ctx.tasks:  # ctx.wait_until: the client has its answer already
                try:
                    call(loop, lambda aw=aw: aw)
                except (Exception, SystemExit):
                    traceback.print_exc()
        finally:
            sys.stdout.flush()
            sys.stderr.flush()


USER = load()
if not componentize_py_exports.EXPORTS:
    if not any(callable(getattr(USER, name, None)) for name in ("fetch", "scheduled", "queue")):
        raise RuntimeError(NO_HANDLER)
    incoming_handler.guest(Handler)

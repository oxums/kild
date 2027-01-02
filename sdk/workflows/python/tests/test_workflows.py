"""What Kild relies on: the recorded conversations, no step twice without need, and the same order every time.

    python -W error -m unittest discover -s sdk/workflows/python/tests
"""
import asyncio
import base64
import concurrent.futures
import dataclasses
import hashlib
import hmac
import io
import itertools
import json
import os
import pathlib
import random
import signal
import sys
import threading
import time
import unittest
import unittest.mock
import warnings
from http.server import BaseHTTPRequestHandler, HTTPServer
from wsgiref.util import setup_testing_defaults
from wsgiref.validate import validator

HERE = pathlib.Path(__file__).resolve()
sys.path.insert(0, str(HERE.parents[1]))

from kild_workflows import PATH, Limit, NoRetryError, Rate, RetryAfterError, StepError, WorkflowError, serve, start, workflow  # noqa: E402

CONVERSATIONS = HERE.parents[2] / "conversations"
KEY = "whsec_" + base64.b64encode(os.urandom(32)).decode()
number = itertools.count(1)


# ---- Kild's side ----

def new_run(**more):
    return {"id": f"run_{next(number)}", "startedAt": "2026-12-28T10:00:00.123456789Z", **more}


def request(**over):
    steps = [{"position": i, **s} for i, s in enumerate(over.pop("steps", []), 1)]
    return json.dumps({
        "protocol": 1, "type": "run", "validMs": 300_000, "workflow": "w", "run": new_run(), "event": {"name": "start", "at": "2026-12-28T10:00:00Z"}, "steps": steps,
        "attempt": 1, "retries": 5, "timeoutMs": 10_000, "patienceMs": 500, "beatMs": 5000, "maxBytes": 1 << 20, **over}).encode()


def sign(body, key=KEY, at=None):
    at = str(int(at or time.time()))
    mac = hmac.new(base64.b64decode(key[6:]), f"msg_1.{at}.".encode() + body, hashlib.sha256)
    return {"webhook-id": "msg_1", "webhook-timestamp": at, "webhook-signature": "v1,AAAA v1," + base64.b64encode(mac.digest()).decode()}


async def asgi(app, body, headers, path=PATH, **scope):
    parts, sent = [body[:10], body[10:]], []

    async def receive():
        return {"type": "http.request", "body": parts.pop(0), "more_body": bool(parts)} if parts else {"type": "http.disconnect"}

    async def send(message):
        sent.append(message)

    await app({"type": "http", "method": "POST", "path": path, "headers": [(k.encode(), v.encode()) for k, v in headers.items()], **scope}, receive, send)
    return sent[0]["status"], b"".join(m.get("body", b"") for m in sent[1:])


def wsgi(app, body, headers, path=PATH):
    status = []
    environ = {"REQUEST_METHOD": "POST", "SCRIPT_NAME": "", "PATH_INFO": path, "QUERY_STRING": "", "CONTENT_LENGTH": str(len(body)), "wsgi.input": io.BytesIO(body), **{"HTTP_" + k.upper().replace("-", "_"): v for k, v in headers.items()}}
    setup_testing_defaults(environ)
    parts = validator(app)(environ, lambda s, h, e=None: status.append(int(s[:3])) or (lambda b: None))
    try:
        return status[0], b"".join(parts)
    finally:
        parts.close()


async def ask(app, headers=sign, **over):
    body = request(**over)
    status, out = await asgi(app, body, headers(body))
    answer = json.loads(out.splitlines()[-1])
    assert status in (202, answer["status"])
    return answer


def done(id_, seq, result=None, kind="run"):
    return {"id": id_, "kind": kind, "state": "done", "seq": seq, "result": result}


def still_open(id_, kind="run"):
    return {"id": id_, "kind": kind, "state": "open"}


def app(fn, **options):
    return serve([workflow("w", **options)(fn)], key=KEY).asgi()


async def until(ok):
    for _ in range(1000):
        if ok():
            return
        await asyncio.sleep(0.005)
    raise AssertionError("it did not happen within 5 seconds")


def same(fn):
    return fn


def plain(fn):
    """The same workflow as a plain `def`: each step is waited for where it is asked for."""
    class Steps:
        def __init__(self, step):
            self.step = step

        def __getattr__(self, name):
            async def call(*args, **options):
                return getattr(self.step, name)(*args, **options)
            return call

    def flow(ctx):
        try:
            fn(dataclasses.replace(ctx, step=Steps(ctx.step))).send(None)
        except StopIteration as e:
            return e.value
        raise AssertionError("it waited for something that is no step")

    return flow


# ---- the workflows of the folder conversations ----

class Error(Exception):
    pass


async def race(ctx):
    order = []

    async def branch(name):
        await ctx.step.run(name, lambda: name)
        order.append(name)
        await ctx.step.run(f"{name}2", lambda: name)

    await asyncio.gather(branch("a"), branch("b"))
    return order


async def changed(ctx):
    await ctx.step.run("one", lambda: 1)
    await ctx.step.sleep("two", "1h")
    return "done"


async def parent(ctx):
    await ctx.step.start("log", "audit", {"what": "order"}, key="order-1")
    total = await ctx.step.call("sum", "add", [1, 2])
    await ctx.step.send("tell", "order.done", {"total": total}, match=7, id="order-1")
    return total


async def rows(ctx):
    return await ctx.step.run("rows", lambda: 12)


async def nightly(ctx):
    return "clean"


async def pay(ctx):
    def charge(step):
        if step.attempt == 2:
            raise RetryAfterError("The bank does not answer", "1m")
        if step.attempt == 1:
            raise Error("The bank does not answer")
        raise NoRetryError("The card has expired")

    try:
        await ctx.step.run("charge", charge)
    except StepError as e:
        why = str(e)
        await ctx.step.run("undo", lambda: f"undone: {why}")
        raise


async def poll(ctx):
    for i in itertools.count(1):
        if await ctx.step.run("check", lambda: "busy" if i < 3 else "ready") == "ready":
            return i
        await ctx.step.sleep("pause", 30)


async def lost_race(ctx):
    first, limit = ctx.step.sleep("first", "50m"), ctx.step.sleep("limit", "1h")

    async def asked():
        await first
        return await ctx.step.wait_for_event("a", "answer")

    a = asyncio.create_task(asked())
    await asyncio.wait({a, limit}, return_when=asyncio.FIRST_COMPLETED)
    if a.done() and a.result():
        return "a"
    return "b" if await ctx.step.wait_for_event("b", "answer", timeout="1d") else "nothing"


async def parallel(ctx):
    stock, price = await asyncio.gather(ctx.step.run("stock", lambda: 3, timeout="1m"), ctx.step.run("price", lambda: 20, retries=0))
    return stock * price


async def signup(ctx):
    user = await ctx.step.run("create-user", lambda: {"id": 7, "name": ctx.event.data["name"]})
    await ctx.step.sleep("wait-a-day", "1d")
    reply = await ctx.step.wait_for_event("reply", "mail.replied", match=user["id"], timeout="3d")
    if reply is None:
        await ctx.step.run("remind", lambda: "sent")
    return {"user": user["id"], "replied": reply and reply.data}


async def order(ctx):
    def give_back(u):
        if u.attempt == 1:
            raise Error("The shop does not answer")
        if u.result["hold"] != "h7" or u.uncertain:
            raise NoRetryError("That is not what was reserved")

    def refund(u):
        if u.result is not None or not u.uncertain or u.error.message != "The card has expired" or hold != "h7":
            raise NoRetryError("The undo was not told enough")

    def charge():
        raise NoRetryError("The card has expired")

    hold = (await ctx.step.run("reserve", lambda: {"hold": "h7"}, undo=give_back))["hold"]
    await ctx.step.run("tell the team", lambda: "told")
    await ctx.step.run("charge", charge, undo=refund)


async def values(ctx):
    async def why(name, value):
        try:
            await ctx.step.run(name, lambda: value)
        except StepError as e:
            return str(e)

    return [await why("nan", float("nan")), await why("big", 2 ** 53 + 1), await ctx.step.run("even", lambda: 2 ** 60)]


SIDE_BY_SIDE = {"branches", "lost-race", "parallel"}  # needs `async def`


def recorded(way):
    return {
        "branches": workflow("race")(way(race)),
        "changed": workflow("changed")(way(changed)),
        "children": workflow("parent")(way(parent)),
        "crash": workflow("import")(way(rows)),
        "describe": workflow("nightly", on=[{"cron": "0 3 * * *", "timezone": "Europe/Berlin"}, {"event": "clean.up"}, {"queue": "rooms"}, {"webhook": "github"}], retries=1, timeout="10m",
                             limit=Limit(at_once=2, total=20, per="event.data.customer"), rate=Rate(100, "1h", per="event.data.plan", when_full="drop"))(way(nightly)),
        "failure": workflow("pay", retries=5)(way(pay)),
        "loop": workflow("poll")(way(poll)),
        "lost-race": workflow("lost-race")(way(lost_race)),
        "parallel": workflow("order")(way(parallel)),
        "signup": workflow("signup", on={"event": "user.created"})(way(signup)),
        "signup-no-reply": workflow("signup", on={"event": "user.created"})(way(signup)),
        "undo": workflow("order")(way(order)),
        "values": workflow("values")(way(values)),
    }


def only(got, want):
    """What of an answer is compared: no stacks, no version, and of an error only what the file has."""
    if isinstance(got, list):
        return [only(x, want[i] if isinstance(want, list) and i < len(want) else None) for i, x in enumerate(got)]
    if not isinstance(got, dict):
        return got
    want = want if isinstance(want, dict) else {}
    return {k: {f: v.get(f) for f in want[k]} if k == "error" and want.get(k) else only(v, want.get(k)) for k, v in got.items() if k not in ("stack", "sdk")}


class Conversations(unittest.IsolatedAsyncioTestCase):
    async def test_all(self):
        files = sorted(CONVERSATIONS.glob("*.json"))
        self.assertGreater(len(files), 10)
        for file, way, server in itertools.product(files, (same, plain), ("asgi", "wsgi")):
            if way is plain and file.stem in SIDE_BY_SIDE:
                continue
            c = json.loads(file.read_text("utf-8"))
            handler = getattr(serve([recorded(way)[file.stem]], key=KEY), server)()
            run = new_run()
            turns = [t for t in c["turns"] if t.get("ask") and t.get("answer")] + [{"ask": {"type": "describe"}, "answer": {"status": 200, "workflows": [c["definition"]]}}]
            for i, turn in enumerate(turns, 1):
                with self.subTest(file=file.stem, way=way.__name__, server=server, turn=i):
                    over = {"workflow": c["definition"]["name"], "event": {"at": "2026-12-28T10:00:00Z", **c["event"]}, "retries": c["definition"].get("retries", 5),
                            "run": new_run() if c.get("kild") is False else run, **turn["ask"]}
                    if "step" in over:
                        over["asked"] = 1000
                    body = request(**over)
                    status, out = await asgi(handler, body, sign(body)) if server == "asgi" else await asyncio.to_thread(wsgi, handler, body, sign(body))
                    self.assertEqual(only(json.loads(out), turn["answer"]), turn["answer"])
                    self.assertEqual(status, turn["answer"]["status"])


# ---- no step twice without need, and none lost ----

class Steps(unittest.IsolatedAsyncioTestCase):
    async def test_running_step_is_not_started_again(self):
        for way in (same, plain):
            with self.subTest(way=way.__name__):
                began = []

                def slow():
                    began.append(1)
                    time.sleep(0.2)
                    return len(began)

                async def fn(ctx):
                    await ctx.step.run("slow", slow)

                handler, run = app(way(fn)), new_run()
                connection = asyncio.create_task(ask(handler, run=run))
                await until(lambda: began)
                connection.cancel()  # what a server does when whoever asked is gone
                again = {"run": run, "type": "step", "step": "slow", "asked": 1000, "steps": [still_open("slow")]}
                for _ in range(2):  # while it runs, and once more because that answer got lost too
                    self.assertEqual((await ask(handler, **again))["steps"], [{"id": "slow", "kind": "run", "state": "done", "result": 1}])
                self.assertEqual(len(began), 1)
                await ask(handler, run=run, steps=[done("slow", 1, 1)])  # Kild has the result, so nothing has to be kept any longer
                self.assertEqual((await ask(handler, **again))["steps"][0]["result"], 2)

    async def test_step_that_was_taken_back_runs_again(self):
        began = []

        async def fn(ctx):
            await ctx.step.run("x", lambda: began.append(1) or len(began))

        handler, run = app(fn), new_run()
        retried = {**run, "retriedAt": "2026-12-28T11:00:00Z"}

        async def x(**over):
            return (await ask(handler, **{"type": "step", "step": "x", "steps": [still_open("x")], **over}))["steps"][0]["result"]

        self.assertEqual((await ask(handler, run=run))["steps"][0]["result"], 1)
        self.assertEqual(await x(run=run, asked=1000), 1)  # the same one, by itself
        self.assertEqual(await x(run=retried, asked=2000), 2)  # Retry took it back
        self.assertEqual(await x(run=retried, asked=2000, attempt=2), 2)  # its answer got lost
        self.assertEqual(await x(run=retried, asked=3000), 3)  # taken back once more
        self.assertEqual((await ask(handler, run={**run, "retriedAt": "2026-12-28T12:00:00Z"}))["steps"][0]["result"], 4)  # and done right away

    async def test_late_end_of_a_thread_is_not_the_result_of_the_next_try(self):
        began, left = [], threading.Event()

        def work(step):
            began.append((step.key, step.last_try))
            if step.attempt == 1:
                step.expired.wait(5)
                left.wait(5)  # it does not stop although its time is over
                return "late"
            left.set()
            time.sleep(0.1)
            return "right"

        async def fn(ctx):
            await ctx.step.run("x", work, retries=1, timeout=0.3 if not began else 5)

        handler, run = app(fn), new_run()
        first = (await ask(handler, run=run))["steps"][0]
        self.assertEqual((first["state"], first["error"]["name"], first.get("final")), ("failed", "TimeoutError", None))
        for _ in range(2):
            self.assertEqual((await ask(handler, run=run, type="step", step="x", asked=1000, attempt=2, steps=[still_open("x")]))["steps"][0]["result"], "right")
        self.assertEqual(began, [(f"{run['id']}/x", False), (f"{run['id']}/x", True)])

    async def test_undo_waits_for_a_step_that_still_runs(self):
        for way in (same, plain):
            with self.subTest(way=way.__name__):
                said = []

                def charge():
                    said.append("charge")
                    time.sleep(0.2)
                    said.append("charged")
                    return {"id": "c1"}

                async def fn(ctx):
                    await ctx.step.run("charge", charge, undo=lambda u: said.append((u.result, u.uncertain)))

                handler, run = app(way(fn)), new_run()
                connection = asyncio.create_task(ask(handler, run=run))
                await until(lambda: said)
                connection.cancel()
                a = await ask(handler, run=run, type="undo", step="charge#undo", asked=2000, undo={"uncertain": True}, steps=[still_open("charge")])
                self.assertEqual(a["steps"], [{"id": "charge#undo", "kind": "undo", "state": "done"}])
                self.assertEqual(said, ["charge", "charged", ({"id": "c1"}, False)])

    async def test_step_that_is_named_while_another_one_is_done(self):
        """Each copy of a failure that Kild reads is one of its tries."""
        async def fn(ctx):
            began = asyncio.Event()

            async def busy():
                began.set()
                await asyncio.sleep(0.1)
                raise Error("The bank does not answer")

            async def other():
                await began.wait()
                await ctx.step.run("other", lambda: 1)

            await asyncio.gather(ctx.step.run("busy", busy), other())

        self.assertEqual([(s["id"], s["state"]) for s in (await ask(app(fn)))["steps"]], [("busy", "failed"), ("other", "new")])

    @unittest.skipIf(sys.version_info < (3, 11), "no TaskGroup")
    async def test_failed_step_in_a_task_group_ends_the_run(self):
        async def fn(ctx):
            async def one(name):
                await ctx.step.run(name, lambda: 1)

            async with asyncio.TaskGroup() as group:
                group.create_task(one("a"))
                group.create_task(one("b"))

        a = await ask(app(fn), steps=[{"id": "a", "kind": "run", "state": "failed", "seq": 1, "error": {"message": "The card has expired"}}, still_open("b")])
        self.assertEqual((a["status"], a["error"].get("step")), (422, "a"))  # the step had its tries, and the run has no more of them


# ---- the same order every time ----

class Order(unittest.IsolatedAsyncioTestCase):
    async def test_new_steps_follow_the_results_whatever_the_timing(self):
        asyncio.get_running_loop().set_debug(False)  # unittest turns it on, and it writes down a stack for every round of the loop
        async def branch(ctx, name):
            await ctx.step.run(name, lambda: name)
            for _ in range(random.randrange(8)):
                await asyncio.sleep(0)
            await ctx.step.send("next", "done", name)  # they all have one name, so their order decides which is next#2

        async def fn(ctx):
            await asyncio.gather(*(branch(ctx, name) for name in "abcd"))

        handler, busy = app(fn), True

        async def others():
            while busy:  # the loop of a server never rests
                await asyncio.sleep(0)

        async def once(order):
            a = await ask(handler, steps=[done(name, order.index(name) + 1, name) for name in "abcd"])
            self.assertEqual([(s["id"], s["data"], s.get("seen")) for s in a["steps"]], list(zip(("next", "next#2", "next#3", "next#4"), order, (1, 2, 3, None))))

        for _ in range(5):
            await asyncio.gather(*map(once, itertools.permutations("abcd")))
        noise = asyncio.create_task(others())
        try:
            await asyncio.gather(*map(once, itertools.permutations("abcd")))
        finally:
            busy = False
            await noise


# ---- who may ask, and what belongs to the app ----

class Requests(unittest.IsolatedAsyncioTestCase):
    async def test_only_kild_may_ask(self):
        ran = []
        handler = app(lambda ctx: ran.append(1))
        other = "whsec_" + base64.b64encode(os.urandom(32)).decode()
        for what, headers in {
            "nothing": lambda b: {},
            "another key": lambda b: sign(b, other),
            "another body": lambda b: sign(b + b" "),
            "another time": lambda b: {**sign(b), "webhook-timestamp": str(int(time.time()) - 1)},
            "no signature": lambda b: {**sign(b), "webhook-signature": "v1 v1, v2,abc %%% \u00e9"},
            "too old": lambda b: sign(b, at=time.time() - 400),
            "too new": lambda b: sign(b, at=time.time() + 400),
        }.items():
            with self.subTest(what):
                self.assertEqual((await ask(handler, headers))["status"], 401)
        with self.subTest("a key without a key"):
            body = request()
            self.assertEqual((await asgi(serve([workflow("w")(lambda ctx: ran.append(1))], key="whsec_").asgi(), body, sign(body, "whsec_")))[0], 401)
        self.assertEqual(ran, [])
        self.assertEqual((await ask(handler))["status"], 200)

    async def test_signed_webhooks_of_others_reach_the_app(self):
        """Standard Webhooks is what Kild itself, OpenAI, Supabase and many more sign with, so the header says nothing about who asks."""
        async def own_asgi(scope, receive, send):
            await send({"type": "http.response.start", "status": 200, "headers": []})
            await send({"type": "http.response.body", "body": b"mine"})

        def own_wsgi(environ, start_response):
            start_response("200 OK", [("content-type", "text/plain")])
            return [b"mine"]

        workflows, body = serve([workflow("w")(lambda ctx: 1)], key=KEY), b'{"type":"response.completed"}'
        signed = sign(body, "whsec_" + base64.b64encode(os.urandom(32)).decode())
        for name, answer in {"asgi": await asgi(workflows.asgi(own_asgi), body, signed, "/hooks/openai"), "wsgi": wsgi(workflows.wsgi(own_wsgi), body, signed, "/hooks/openai")}.items():
            with self.subTest(name):
                self.assertEqual(answer, (200, b"mine"))
        with self.subTest("uvicorn --root-path /shop"):  # it puts that before the path of each request
            body = request()
            self.assertIn(b'"result":1', (await asgi(workflows.asgi(own_asgi), body, sign(body), "/shop" + PATH, root_path="/shop"))[1])


class Threads(unittest.TestCase):
    """WSGI: many threads, and one loop behind them."""

    def ask(self, handler, **over):
        body = request(**over)
        return json.loads(wsgi(handler, body, sign(body))[1].splitlines()[-1])

    def test_many_at_once(self):
        began, lock = {}, threading.Lock()

        def work(step):
            with lock:
                began[step.key] = began.get(step.key, 0) + 1
            time.sleep(0.02)
            return step.key

        handlers = [serve([workflow("w")(fn)], key=KEY).wsgi() for fn in (self.in_the_loop(work), lambda ctx: ctx.step.run("x", work))]

        def one(i):
            handler, run = handlers[i % 2], new_run()
            with concurrent.futures.ThreadPoolExecutor(2) as two:  # Kild did not wait for the first answer
                asked = [two.submit(self.ask, handler, run=run), two.submit(self.ask, handler, run=run, type="step", step="x", asked=1000, steps=[still_open("x")])]
                return [a.result(20)["steps"][0]["result"] == f"{run['id']}/x" for a in asked]

        with concurrent.futures.ThreadPoolExecutor(16) as pool:
            self.assertTrue(all(map(all, pool.map(one, range(120)))))
        self.assertEqual((len(began), set(began.values())), (120, {1}))

    @staticmethod
    def in_the_loop(work):
        async def fn(ctx):
            return await ctx.step.run("x", work)
        return fn

    def test_exit_ends_the_step_and_not_the_loop(self):
        async def leave():
            sys.exit("no config")

        async def step(ctx):
            await ctx.step.run("x", leave)

        handler = serve([workflow("w")(step), workflow("all")(lambda ctx: sys.exit(1)), workflow("fine")(self.in_the_loop(lambda: 1))], key=KEY).wsgi()
        with concurrent.futures.ThreadPoolExecutor(1) as pool:
            def answer(name):
                return pool.submit(self.ask, handler, workflow=name).result(20)
            self.assertEqual(answer("w")["steps"][0]["state"], "failed")
            self.assertEqual(answer("all")["status"], 500)
            self.assertEqual(answer("fine")["steps"][0]["result"], 1)

    @unittest.skipUnless(hasattr(os, "fork"), "no fork here")
    def test_after_a_fork(self):
        """gunicorn --preload has the app before it makes its workers, and the thread of the loop stays behind."""
        handler = serve([workflow("w")(lambda ctx: 1)], key=KEY).wsgi()
        self.assertEqual(self.ask(handler)["result"], 1)
        with warnings.catch_warnings():
            warnings.simplefilter("ignore", DeprecationWarning)  # of a fork beside threads, which this is about
            pid = os.fork()
        if pid == 0:
            signal.alarm(20)  # ends it when nobody answers
            try:
                os._exit(0 if self.ask(handler)["result"] == 1 else 1)
            finally:
                os._exit(2)
        self.assertEqual(os.waitstatus_to_exitcode(os.waitpid(pid, 0)[1]), 0)


class Starts(unittest.TestCase):
    def test_a_redirect_does_not_carry_the_token_away(self):
        """urllib follows one by itself, with every header, to whatever host it names."""
        got = []

        class Answer(BaseHTTPRequestHandler):
            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                self.send_response(302)
                self.send_header("Location", f"http://localhost:{self.server.server_port}/elsewhere")
                self.end_headers()

            def do_GET(self):
                got.append(self.headers["Authorization"])
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"id": "run_1", "created": true}')

            def log_message(self, *args):
                pass

        with HTTPServer(("127.0.0.1", 0), Answer) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            with unittest.mock.patch.dict(os.environ, {"KILD_WORKFLOW_URL": f"http://127.0.0.1:{server.server_port}", "KILD_WORKFLOW_TOKEN": "t"}):
                with self.assertRaises(WorkflowError):  # and no run that never began is taken for one
                    start("signup")
            server.shutdown()
        self.assertEqual(got, [])


if __name__ == "__main__":
    unittest.main()

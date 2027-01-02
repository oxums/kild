# app.ts in Python: the same workflow with the same steps, and it says the same words. With Python's own web server,
# so the workflow runs in the thread that the SDK has for servers that know no async.
import asyncio
import os
import signal
import socketserver
import urllib.request
import uuid
from wsgiref.simple_server import WSGIRequestHandler, WSGIServer, make_server

from kild_workflows import serve, workflow

VERSION, NOTES, REPLICA = os.environ["VERSION"], os.environ["NOTES"], os.environ.get("KILD_REPLICA_ID")


async def say(*words):
    def post():
        with urllib.request.urlopen(NOTES, " ".join(map(str, words)).encode()) as r:
            return r.read().decode()

    return await asyncio.to_thread(post)


@workflow("order")
async def order(ctx):
    n, step = ctx.event.data["n"], ctx.step

    async def given(name, result):
        await say("given", n, name, VERSION, result)

    def work(name, seconds):
        async def do():
            id_ = str(uuid.uuid4())[:8]
            time = await say("ran", n, name, VERSION, id_, REPLICA)
            await asyncio.sleep(seconds)
            await say("ended", n, name, VERSION, id_, REPLICA)
            if name == "charge" and n % 10 == 0 and time == "1":
                raise RuntimeError("the first try of every tenth order fails")
            return id_

        return step.run(name, do)

    await given("reserve", await work("reserve", 0.2))
    charge, mail = await asyncio.gather(work("charge", 0.3), work("mail", 0.1))
    await given("charge", charge)
    await given("mail", mail)
    await step.sleep("rest", 1 + n % 8)
    paid = await step.wait_for_event("paid", "order.paid", match=n, timeout="1h")
    await given("paid", paid and paid.data["n"])
    await given("ship", await work("ship", 0.4))


@workflow("nap")
def nap(ctx):
    ctx.step.sleep("long", "30d")


def shop(environ, start_response):
    start_response("200 OK", [("content-type", "text/plain")])
    return [b"shop"]


class Server(socketserver.ThreadingMixIn, WSGIServer):
    daemon_threads = True
    request_queue_size = 128


class Quiet(WSGIRequestHandler):
    def log_message(self, *args):
        pass


signal.signal(signal.SIGTERM, lambda *_: os._exit(0))
make_server("", int(os.environ["PORT"]), serve([order, nap]).wsgi(shop), Server, Quiet).serve_forever()

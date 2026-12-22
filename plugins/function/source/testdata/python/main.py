# testdata/README.md in Python.
import os
import time
from urllib.parse import urlsplit

from kild import Response


def parts(path):
    yield "one\n"
    time.sleep(0.1 if path == "/cut" else 1)
    if path == "/cut":
        raise RuntimeError("cut here")
    yield "two\n"


async def fetch(request, env, ctx):
    url = urlsplit(request.url)
    print("called", url.path, flush=True)
    if url.path == "/headers":
        return Response("made", 201, {"content-type": "text/plain", "x-one": "1", "set-cookie": ["a=1", "b=2"]})
    if url.path == "/empty":
        return None
    if url.path == "/throw":
        raise RuntimeError("boom")
    if url.path in ("/stream", "/cut"):
        return parts(url.path)
    if url.path == "/slow":
        time.sleep(1)
        return "done"
    return {"method": request.method, "path": url.path, "query": url.query, "body": request.text(), "trigger": request.headers.get("x-kild-trigger"),
            "token": env.get("KILD_TRIGGER_TOKEN") or os.environ.get("KILD_TRIGGER_TOKEN"), "greeting": env.get("GREETING")}


def scheduled(event, env, ctx):
    print("scheduled", event.cron, event.scheduled_time, flush=True)
    if event.cron == "throw":
        raise RuntimeError("boom")
    if event.cron == "no-retry":
        event.no_retry()


def queue(batch, env, ctx):
    for m in batch.messages:
        print("message", m.id, m.attempts, "of", batch.queue, flush=True)
        if (m.body or {}).get("throw"):
            raise RuntimeError("boom")
        m.retry() if (m.body or {}).get("retry") else m.ack()

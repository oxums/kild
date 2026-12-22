# What `from kild import ...` gives a function's code: the same classes as in
# f/source's Python shim, so one file runs in a container and in WebAssembly.
import inspect
import json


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


def problem(status, title, detail):
    return Response.json({"title": title, "detail": detail}, status, {"content-type": "application/problem+json"})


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

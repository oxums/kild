import base64
import json
import os
import sys
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))

from kild_queue import Queue, QueueError, QueueNetworkError, env_names  # noqa: E402


class Fake:
    """A local HTTP server; handler(method, path, headers, body) -> (status, headers, json-able)."""

    def __init__(self, handler):
        self.calls = []
        self.lock = threading.Lock()
        outer = self

        class H(BaseHTTPRequestHandler):
            def _do(self):
                n = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(n) if n else b""
                rec = (self.command, self.path, self.headers, body)
                with outer.lock:
                    outer.calls.append(rec)
                status, hdrs, payload = handler(*rec)
                data = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                for k, v in hdrs.items():
                    self.send_header(k, v)
                self.end_headers()
                self.wfile.write(data)

            do_GET = do_POST = _do

            def log_message(self, *a):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.q = Queue("http://127.0.0.1:%d/v1/data/queues/q1/" % self.server.server_address[1], "kdt_test")

    def close(self):
        self.server.shutdown()
        self.server.server_close()

    def count(self, suffix):
        with self.lock:
            return sum(1 for c in self.calls if c[1].endswith(suffix))

    def find(self, suffix):
        with self.lock:
            return [c for c in self.calls if c[1].endswith(suffix)]


def problem(status, code, hdrs=None):
    return status, hdrs or {}, {"status": status, "code": code, "title": "t " + code, "detail": "d " + code}


def wait_for(cond, timeout=5.0):
    end = time.time() + timeout
    while time.time() < end and not cond():
        time.sleep(0.01)
    assert cond(), "timed out waiting"


class Base(unittest.TestCase):
    def fake(self, handler):
        f = Fake(handler)
        self.addCleanup(f.close)
        return f


class PublishTests(Base):
    def test_single_and_binary_headers(self):
        f = self.fake(lambda m, p, h, b: (201, {}, {"id": "msg_1", "duplicate": h.get("Kild-Dedup-Id") == "d"}))
        res = f.q.publish(b"\x00\x01\xff", group="g", dedup_id="d", delay_ms=1500, max_attempts=3)
        self.assertEqual((res.id, res.duplicate), ("msg_1", True))
        m, path, h, body = f.calls[0]
        self.assertEqual(path, "/v1/data/queues/q1/messages")
        self.assertEqual(h["Authorization"], "Bearer kdt_test")
        self.assertEqual(h["Content-Type"], "application/octet-stream")
        self.assertEqual((h["Kild-Group"], h["Kild-Delay"], h["Kild-Max-Attempts"]), ("g", "1500", "3"))
        self.assertEqual(body, b"\x00\x01\xff")
        f.q.publish({"a": 1})
        _, _, h, body = f.calls[1]
        self.assertEqual((h["Content-Type"], body, h.get("Kild-Group")), ("application/json", b'{"a":1}', None))
        f.q.publish("hi", content_type="text/csv")
        self.assertEqual(f.calls[2][2]["Content-Type"], "text/csv")

    def test_batch(self):
        f = self.fake(lambda m, p, h, b: (201, {}, {"ids": ["a", "b", "c"], "duplicate": [False, True, False]}))
        res = f.q.publish_batch([{"body": {"n": 1}, "group": "g"}, {"body": b"raw", "delay_ms": 1000}, {"body": "hi"}])
        self.assertEqual([r.duplicate for r in res], [False, True, False])
        req = json.loads(f.calls[0][3])["messages"]
        self.assertEqual(req[0], {"body": {"n": 1}, "group": "g"})
        self.assertEqual(req[1], {"data": base64.b64encode(b"raw").decode(), "contentType": "application/octet-stream", "delayMs": 1000})
        self.assertEqual(req[2]["contentType"], "text/plain; charset=utf-8")


class PullAckTests(Base):
    def test_pull_decodes_json_and_base64(self):
        msgs = [
            {"id": "m1", "receipt": "r1", "body": {"x": 1}, "contentType": "application/json", "attempts": 1,
             "maxAttempts": 5, "createdAt": 1000, "visibleUntil": 31000},
            {"id": "m2", "receipt": "r2", "data": base64.b64encode(b"\xff\x00\x01").decode(),
             "contentType": "application/octet-stream", "group": "g"},
        ]
        f = self.fake(lambda m, p, h, b: (200, {}, {"messages": msgs}))
        a, b = f.q.pull(max=2, visibility_ms=30000, wait_ms=5)
        self.assertEqual(a.json(), {"x": 1})
        self.assertEqual((a.receipt, a.visible_until, a.attempts), ("r1", 31000, 1))
        self.assertEqual((b.data, b.group), (b"\xff\x00\x01", "g"))
        self.assertEqual(json.loads(f.calls[0][3]), {"max": 2, "visibilityMs": 30000, "waitMs": 5})

    def test_ack_stale_is_not_raised(self):
        f = self.fake(lambda m, p, h, b: (409, {}, {"status": 409, "code": "stale_receipt", "results": ["acked", "gone", "stale"]}))
        self.assertEqual(f.q.ack(["a", "b", "c"]), ["acked", "gone", "stale"])

    def test_nack_extend_409_raised_with_code(self):
        f = self.fake(lambda m, p, h, b: problem(409, "stale_receipt", {"Retry-After": "2"}))
        with self.assertRaises(QueueError) as cm:
            f.q.nack("r", error="x")
        e = cm.exception
        self.assertEqual((e.status, e.code, e.title, e.detail, e.retry_after, e.stale),
                         (409, "stale_receipt", "t stale_receipt", "d stale_receipt", 2.0, True))
        with self.assertRaises(QueueError) as cm:
            f.q.extend("r", 1000)
        self.assertEqual(cm.exception.code, "stale_receipt")

    def test_nack_extend_stats(self):
        def h(m, p, hd, b):
            if p.endswith("/nack"):
                return 200, {}, {"dead": True, "gone": False}
            if p.endswith("/extend"):
                return 200, {}, {"visibleUntil": 5000}
            return 200, {}, {"ready": 3, "inflight": 2, "dead": 1, "delayed": 4, "oldestReadyMs": 99}
        f = self.fake(h)
        self.assertTrue(f.q.nack("r", delay_ms=3000, error="boom").dead)
        self.assertEqual(json.loads(f.calls[0][3]), {"receipt": "r", "delayMs": 3000, "error": "boom"})
        self.assertEqual(f.q.extend("r", 60000), 5000)
        self.assertEqual(f.q.stats().oldest_ready_ms, 99)
        self.assertEqual((f.calls[2][0], f.calls[2][1]), ("GET", "/v1/data/queues/q1"))

    def test_network_error(self):
        q = Queue("http://127.0.0.1:1/q", "t", request_timeout=2)
        with self.assertRaises(QueueNetworkError):
            q.stats()


class FromEnvTests(unittest.TestCase):
    def test_names_missing_variable(self):
        with self.assertRaisesRegex(ValueError, "ORDERS_QUEUE_URL.*canvas.*redeploy"):
            Queue.from_env("orders", env={})
        with self.assertRaisesRegex(ValueError, "ORDERS_QUEUE_TOKEN"):
            Queue.from_env("orders", env={"ORDERS_QUEUE_URL": "http://x"})
        with self.assertRaisesRegex(ValueError, "QUEUE_URL is not set"):
            Queue.from_env(env={})

    def test_normalises_name(self):
        q = Queue.from_env("my-orders.v2", env={"MY_ORDERS_V2_QUEUE_URL": "http://x/q/", "MY_ORDERS_V2_QUEUE_TOKEN": "kdt_a"})
        self.assertEqual(q.url, "http://x/q")
        self.assertEqual(Queue.from_env(env={"QUEUE_URL": "http://y", "QUEUE_TOKEN": "t"}).url, "http://y")

    def test_shared_rule(self):
        path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "..", "envnames.json")
        with open(path, encoding="utf-8") as f:
            cases = [c for c in json.load(f)["cases"] if c["kind"] == "queue"]
        self.assertTrue(cases)
        for c in cases:
            self.assertEqual(env_names(c["name"]), {"url": c["url"], "token": c["token"]}, c["name"])


class ConsumeTests(Base):
    def consume_fake(self, msgs, first=None):
        state = {"given": False}
        lock = threading.Lock()

        def h(m, p, hd, b):
            if p.endswith("/pull"):
                if first:
                    early = first()
                    if early:
                        return early
                with lock:
                    give, state["given"] = not state["given"], True
                if give:
                    return 200, {}, {"messages": msgs}
                time.sleep(0.02)
                return 200, {}, {"messages": []}
            if p.endswith("/ack"):
                return 200, {}, {"results": ["acked"]}
            return 200, {}, {"dead": False, "gone": False}
        return self.fake(h)

    def run_consume(self, f, handler, **kw):
        stop = threading.Event()
        out = {}

        def target():
            try:
                f.q.consume(handler, stop=stop, **kw)
            except BaseException as e:  # noqa: BLE001
                out["err"] = e
        t = threading.Thread(target=target)
        t.start()
        return stop, t, out

    def test_acks_on_success_and_nacks_on_error(self):
        f = self.consume_fake([
            {"id": "m1", "receipt": "r1", "body": 1, "contentType": "application/json"},
            {"id": "m2", "receipt": "r2", "body": 2, "contentType": "application/json"},
        ])

        def handler(m):
            if m.id == "m2":
                raise RuntimeError("boom")
        stop, t, out = self.run_consume(f, handler, concurrency=2, wait_ms=50)
        wait_for(lambda: f.count("/ack") == 1 and f.count("/nack") == 1)
        stop.set()
        t.join(5)
        self.assertFalse(t.is_alive())
        self.assertNotIn("err", out)
        self.assertEqual(json.loads(f.find("/ack")[0][3]), {"receipts": ["r1"]})
        self.assertEqual(json.loads(f.find("/nack")[0][3]), {"receipt": "r2", "error": "boom"})
        self.assertEqual(json.loads(f.find("/pull")[0][3])["visibilityMs"], 30000)

    def test_honours_retry_after_on_429(self):
        times = []

        def first():
            times.append(time.time())
            return problem(429, "rate_limited", {"Retry-After": "1"}) if len(times) == 1 else None
        f = self.consume_fake([], first)
        errs = []
        stop, t, _ = self.run_consume(f, lambda m: None, wait_ms=10, on_error=errs.append)
        wait_for(lambda: len(times) >= 2)
        stop.set()
        t.join(5)
        self.assertGreaterEqual(times[1] - times[0], 0.95)
        self.assertEqual(len(errs), 1)

    def test_rejected_token_raises(self):
        f = self.fake(lambda m, p, h, b: problem(401, "token_invalid"))
        with self.assertRaises(QueueError) as cm:
            f.q.consume(lambda m: None, wait_ms=0)
        self.assertEqual(cm.exception.code, "token_invalid")
        self.assertIn("retrying will not help", str(cm.exception))

    def test_extends_lease_while_handler_runs(self):
        f = self.consume_fake([{"id": "m1", "receipt": "r1", "body": 1, "contentType": "application/json"}])
        stop, t, _ = self.run_consume(f, lambda m: time.sleep(0.25), wait_ms=20, visibility_ms=100, extend_interval_ms=50)
        wait_for(lambda: f.count("/ack") == 1)
        stop.set()
        t.join(5)
        self.assertGreaterEqual(f.count("/extend"), 2)


if __name__ == "__main__":
    unittest.main()

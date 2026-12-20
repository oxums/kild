import base64
import json
import os
import sys
import threading
import time
import unittest
import urllib.error
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))

from kild_kv import KV, KVError, KVNetworkError, env_names  # noqa: E402

BASE = "/v1/data/kv/s1"
DROP = object()  # close the connection without an answer


class Rec:
    def __init__(self, method, raw, headers, body):
        u = urllib.parse.urlsplit(raw)
        self.method, self.raw_path, self.headers, self.body = method, u.path, headers, body
        self.path = urllib.parse.unquote(u.path)[len(BASE):]
        self.query = u.query
        self.q = dict(urllib.parse.parse_qsl(u.query))


class Fake:
    """A local HTTP/1.0 server; handler(rec, n) -> DROP or (status, headers, body). body is bytes, a callable
    that writes to the socket, or anything JSON-able."""

    def __init__(self, handler, **kw):
        self.calls = []
        self.lock = threading.Lock()
        outer = self

        class H(BaseHTTPRequestHandler):
            def _do(self):
                n = int(self.headers.get("Content-Length") or 0)
                rec = Rec(self.command, self.path, self.headers, self.rfile.read(n) if n else b"")
                with outer.lock:
                    outer.calls.append(rec)
                    count = len(outer.calls)
                res = handler(rec, count)
                if res is DROP:
                    self.close_connection = True
                    self.connection.close()
                    return
                status, hdrs, payload = res
                self.send_response(status)
                if isinstance(payload, (bytes, bytearray)) or callable(payload):
                    hdrs = {"Content-Type": "application/octet-stream", **hdrs}
                else:
                    payload = json.dumps(payload).encode()
                    hdrs = {"Content-Type": "application/json", **hdrs}
                for k, v in hdrs.items():
                    self.send_header(k, v)
                if not callable(payload):
                    self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                if callable(payload):
                    payload(self.wfile)
                else:
                    self.wfile.write(payload)

            do_GET = do_POST = do_PUT = do_DELETE = _do

            def log_message(self, *a):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.server.daemon_threads = True
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        opts = {"backoff_base": 0.001, "backoff_max": 0.002, **kw}
        self.kv = KV("http://127.0.0.1:%d%s/" % (self.server.server_address[1], BASE), "kdt_test", **opts)

    def close(self):
        self.server.shutdown()
        self.server.server_close()


def problem(status, code, extra=None, hdrs=None):
    return status, {"Content-Type": "application/problem+json", **(hdrs or {})}, \
        {"status": status, "code": code, "title": "t " + code, "detail": "d " + code, **(extra or {})}


def sse(text, hold=0.0):
    def write(w):
        w.write(text.encode())
        w.flush()
        time.sleep(hold)
    return 200, {"Content-Type": "text/event-stream"}, write


class Base(unittest.TestCase):
    def fake(self, handler, **kw):
        f = Fake(handler, **kw)
        self.addCleanup(f.close)
        return f


class EnvTests(unittest.TestCase):
    def test_shared_rule(self):
        path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "..", "envnames.json")
        with open(path, encoding="utf-8") as f:
            cases = [c for c in json.load(f)["cases"] if c["kind"] == "kv"]
        self.assertTrue(cases)
        for c in cases:
            self.assertEqual(env_names(c["name"]), {"url": c["url"], "token": c["token"]}, c["name"])

    def test_from_env(self):
        with self.assertRaisesRegex(ValueError, "SESSIONS_KV_URL.*canvas.*redeploy"):
            KV.from_env("sessions", env={})
        with self.assertRaisesRegex(ValueError, "SESSIONS_KV_TOKEN"):
            KV.from_env("sessions", env={"SESSIONS_KV_URL": "http://x"})
        self.assertEqual(KV.from_env("sessions_kv", env={"SESSIONS_KV_URL": "http://x/kv/", "SESSIONS_KV_TOKEN": "t"}).url,
                         "http://x/kv")
        self.assertEqual(KV.from_env(env={"KV_URL": "http://y", "KV_TOKEN": "t"}).url, "http://y")


class KeyTests(Base):
    def test_put_get(self):
        def h(r, n):
            if r.method == "PUT":
                return 200, {}, {"version": 9, "expiresAt": 5000}
            return 200, {"Content-Type": "application/json", "ETag": '"9"', "Kild-Version": "9",
                         "Kild-Expires-At": "5000"}, b'{"n":1}'
        f = self.fake(h)
        res = f.kv.put("k", {"n": 1}, ttl=1.5, if_version=3, keep_ttl=True)
        self.assertEqual((res.version, res.expires_at), (9, 5000))
        p = f.calls[0]
        self.assertEqual((p.path, p.query, p.body), ("/keys/k", "ttl=2", b'{"n":1}'))
        self.assertEqual((p.headers["Authorization"], p.headers["If-Match"], p.headers["Kild-Keep-Ttl"],
                          p.headers["Content-Type"]), ("Bearer kdt_test", '"3"', "1", "application/json"))
        f.kv.put("k", b"\x00\x01", if_absent=True)
        self.assertEqual((f.calls[1].headers["If-None-Match"], f.calls[1].headers["Content-Type"], f.calls[1].query),
                         ("*", "application/octet-stream", ""))
        e = f.kv.get("k")
        self.assertEqual((e.json(), e.version, e.expires_at, e.content_type), ({"n": 1}, 9, 5000, "application/json"))
        with self.assertRaisesRegex(ValueError, "cannot be combined"):
            f.kv.put("k", "x", if_absent=True, if_version=1)
        with self.assertRaisesRegex(ValueError, "negative"):
            f.kv.put("k", "x", ttl=-1)

    def test_not_found(self):
        f = self.fake(lambda r, n: problem(404, "not_found") if n == 1 else (404, {}, b"no such page"))
        self.assertIsNone(f.kv.get("gone"))
        with self.assertRaises(KVError):
            f.kv.get("gone")  # a plain 404 (wrong url) is not a missing key

    def test_key_encoding_round_trip(self):
        """Edge: keys with spaces, %, #, ? and unicode round-trip; "/" stays literal."""
        f = self.fake(lambda r, n: (200, {}, b""))
        keys = ["a b", "100%", "x#y", "q?z=1&b", "\u00fcn\u00ef/c\u00f8d\u00e9 \u2713", "dir/sub key/+plus"]
        for k in keys:
            f.kv.get(k)
        for k, c in zip(keys, f.calls):
            self.assertEqual(c.path, "/keys/" + k)
            self.assertEqual(c.raw_path.count("/"), (BASE + "/keys/" + k).count("/"))
            self.assertEqual(c.query, "")

    def test_version_mismatch_not_retried(self):
        f = self.fake(lambda r, n: problem(412, "version_mismatch", {"currentVersion": 7}))
        with self.assertRaises(KVError) as cm:
            f.kv.put("k", "v", if_version=3)
        e = cm.exception
        self.assertEqual((e.version_mismatch, e.code, e.current_version, e.index), (True, "version_mismatch", 7, -1))
        with self.assertRaises(KVError):
            f.kv.delete("k", if_version=3)
        self.assertEqual(f.calls[1].headers["If-Match"], '"3"')
        self.assertEqual(len(f.calls), 2)

    def test_delete_namespace(self):
        f = self.fake(lambda r, n: (200, {}, {"deleted": True}))
        self.assertTrue(f.kv.namespace("tenant 1").delete("k"))
        self.assertEqual((f.calls[0].method, f.calls[0].q["ns"]), ("DELETE", "tenant 1"))
        self.assertEqual(f.kv.ns, "")

    def test_reads_retry(self):
        def h(r, n):
            if n == 1:
                return problem(429, "rate_limited", hdrs={"Retry-After": "0"})
            if n == 2:
                return problem(503, "store_unavailable")
            if n == 3:
                return DROP
            return 200, {}, b"v"
        f = self.fake(h)
        self.assertEqual(f.kv.get("k").text(), "v")
        self.assertEqual(len(f.calls), 4)


class IncrTests(Base):
    """Edge: incr never counts twice."""

    def test_429_retried_503_and_drop_not(self):
        f = self.fake(lambda r, n: problem(429, "rate_limited") if n == 1 else (200, {}, {"value": 5, "version": 2}))
        r = f.kv.incr("hits", 5, ttl=60)
        self.assertEqual((r.value, r.version, len(f.calls)), (5, 2, 2))
        self.assertEqual(json.loads(f.calls[0].body), {"delta": 5, "ttl": 60})
        g = self.fake(lambda r, n: problem(503, "store_unavailable"))
        with self.assertRaises(KVError):
            g.kv.incr("hits")
        self.assertEqual(len(g.calls), 1)
        d = self.fake(lambda r, n: DROP)
        with self.assertRaises(KVNetworkError) as cm:
            d.kv.incr("hits")
        self.assertTrue(cm.exception.sent)
        self.assertEqual(len(d.calls), 1)

    def test_unsent_is_retried(self):
        kv = KV("http://127.0.0.1:9/kv", "t", backoff_base=0.001, backoff_max=0.002)
        n = []

        def refuse(req, timeout):
            n.append(1)
            raise urllib.error.URLError(ConnectionRefusedError("refused"))
        kv._open = refuse
        with self.assertRaisesRegex(KVNetworkError, "before it was sent") as cm:
            kv.incr("hits")
        self.assertEqual((len(n), cm.exception.sent), (4, False))

    def test_not_a_number(self):
        f = self.fake(lambda r, n: problem(409, "not_a_number"))
        with self.assertRaises(KVError) as cm:
            f.kv.incr("k")
        self.assertEqual((cm.exception.status, cm.exception.code), (409, "not_a_number"))


class ListBulkTests(Base):
    def test_iter_keys(self):
        def h(r, n):
            if r.q.get("cursor") == "c1":
                return 200, {}, {"keys": [{"key": "c", "version": 3, "contentType": "application/octet-stream",
                                           "data": base64.b64encode(b"\xff").decode()}]}
            return 200, {}, {"keys": [
                {"key": "a", "version": 1, "size": 7, "contentType": "application/json", "value": {"n": 1}},
                {"key": "b", "version": 2, "expiresAt": 9000, "contentType": "text/plain", "text": "hi"},
            ], "cursor": "c1"}
        f = self.fake(h)
        got = [(k.key, k.value, k.version, k.expires_at) for k in f.kv.iter_keys(prefix="a%_", limit=2, values=True)]
        self.assertEqual(got, [("a", b'{"n":1}', 1, 0), ("b", b"hi", 2, 9000), ("c", b"\xff", 3, 0)])
        self.assertEqual(f.calls[0].q, {"prefix": "a%_", "limit": "2", "values": "1"})
        self.assertEqual(len(f.calls), 2)

    def test_repeated_cursor_stops(self):
        f = self.fake(lambda r, n: (200, {}, {"keys": [], "cursor": "same"}))
        with self.assertRaisesRegex(RuntimeError, "same cursor"):
            list(f.kv.iter_keys())
        self.assertEqual(len(f.calls), 2)

    def test_bulk_get(self):
        f = self.fake(lambda r, n: (200, {}, {"entries": [
            {"key": "a", "found": True, "version": 4, "contentType": "text/plain", "text": "x"},
            {"key": "b", "found": False}]}))
        es = f.kv.bulk_get(["a", "b"])
        self.assertEqual((es[0].text(), es[0].version, es[1]), ("x", 4, None))
        self.assertEqual((f.calls[0].path, json.loads(f.calls[0].body)), ("/bulk/get", {"keys": ["a", "b"]}))

    def test_bulk(self):
        f = self.fake(lambda r, n: (200, {}, {"versions": [5, 6, 7]}) if n == 1
                      else problem(412, "version_mismatch", {"index": 1, "currentVersion": 4}))
        self.assertEqual(f.kv.bulk([
            {"op": "put", "key": "a", "value": {"n": 1}, "ttl": 10, "if_absent": True},
            {"op": "put", "key": "b", "value": b"\x01", "if_version": 2},
            {"op": "delete", "key": "c"},
        ]), [5, 6, 7])
        self.assertEqual(json.loads(f.calls[0].body)["ops"], [
            {"op": "put", "key": "a", "value": {"n": 1}, "contentType": "application/json", "ttl": 10, "ifAbsent": True},
            {"op": "put", "key": "b", "ifVersion": 2, "data": "AQ==", "contentType": "application/octet-stream"},
            {"op": "delete", "key": "c"},
        ])
        with self.assertRaises(KVError) as cm:
            f.kv.bulk([{"op": "delete", "key": "a", "if_version": 3}, {"op": "delete", "key": "b", "if_version": 3}])
        e = cm.exception
        self.assertEqual((e.version_mismatch, e.index, e.current_version), (True, 1, 4))

    def test_expire_stats(self):
        f = self.fake(lambda r, n: (200, {}, {"keys": 3, "sizeBytes": 40, "version": 12}) if r.path == ""
                      else (200, {}, {"version": 8, "expiresAt": 0}))
        r = f.kv.expire("k", 0)
        self.assertEqual((r.version, r.expires_at, f.calls[0].path, json.loads(f.calls[0].body)), (8, 0, "/expire/k", {"ttl": 0}))
        s = f.kv.stats()
        self.assertEqual((s.keys, s.size_bytes, s.version), (3, 40, 12))


class WatchTests(Base):
    def test_resumes_after_last_delivered(self):
        """Edge: ids, comments and CR/LF parse; a reconnect resumes after the last delivered event."""
        f = self.fake(lambda r, n: sse(
            ': ping\r\n\r\nid: 5\r\nevent: put\r\ndata: {"key":"a","ns":"",\r\ndata: "version":5,"expiresAt":7000}'
            '\r\n\r\nid: 6\nevent: delete\ndata: {"key":"b","version":6}\n') if n == 1 else sse(
            'retry: 1\nid: 6\nevent: delete\ndata: {"key":"b","version":6}\n\nid: 7\revent: resync\rdata: {}\r\r'))
        errs = []
        got = ["%s %s %d %d" % (e.type, e.key, e.version, e.expires_at)
               for e in f.kv.watch(prefix="p/", since=4, on_error=errs.append)]
        self.assertEqual(got, ["put a 5 7000", "delete b 6 0", "resync  7 0"])
        self.assertEqual((f.calls[0].q, f.calls[0].headers.get("Last-Event-ID"), f.calls[0].headers["Accept"]),
                         ({"prefix": "p/", "since": "4"}, None, "text/event-stream"))
        self.assertEqual((f.calls[1].q, f.calls[1].headers["Last-Event-ID"]), ({"prefix": "p/"}, "5"))
        self.assertEqual(len(errs), 1)
        self.assertIn("after version 5", str(errs[0]))

    def test_idle_reconnects(self):
        """Edge: a silent connection is dropped after watch_idle and resumed."""
        f = self.fake(lambda r, n: sse("", hold=1.0) if n == 1 else sse("id: 3\nevent: resync\n\n"), watch_idle=0.2)
        errs = []
        got = [(e.type, e.version) for e in f.kv.watch(since=2, on_error=errs.append)]
        self.assertEqual(got, [("resync", 3)])
        self.assertIn("no data for", str(errs[0]))

    def test_too_old_and_start_version(self):
        f = self.fake(lambda r, n: (200, {}, {"keys": 0, "sizeBytes": 0, "version": 41}) if r.path == ""
                      else problem(410, "too_old"))
        with self.assertRaises(KVError) as cm:
            list(f.kv.namespace("t").watch())
        self.assertTrue(cm.exception.too_old)
        self.assertEqual(f.calls[1].q, {"ns": "t", "since": "41"})

    def test_unavailable_reconnects_no_watch_raises(self):
        f = self.fake(lambda r, n: problem(503, "store_unavailable", hdrs={"Retry-After": "0"}) if n == 1
                      else sse('id: 9\nevent: clear\ndata: {"ns":"","version":9}\n\n', hold=0.5))
        for ev in f.kv.watch(since=1):
            self.assertEqual((ev.type, ev.version), ("clear", 9))
            break
        self.assertEqual(len(f.calls), 2)
        g = self.fake(lambda r, n: problem(501, "no_watch"))
        with self.assertRaises(KVError) as cm:
            list(g.kv.watch(since=1))
        self.assertEqual(cm.exception.code, "no_watch")


if __name__ == "__main__":
    unittest.main()

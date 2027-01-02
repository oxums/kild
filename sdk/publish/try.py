"""Uses each kild package that is installed, against a server that says back what it got (try-pypi.sh)."""

import io
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from importlib.metadata import PackageNotFoundError, version

kept = {}


class Server(BaseHTTPRequestHandler):
    def answer(self, body):
        self.send_response(200 if self.headers["Authorization"] == "Bearer t" else 401)
        self.send_header("Kild-Version", "7")
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def read(self):
        return self.rfile.read(int(self.headers["Content-Length"]))

    def do_PUT(self):
        kept[self.path] = self.read()
        self.answer(b'{"version": 7}')

    def do_POST(self):
        self.read()
        self.answer(b'{"id": "m1"}')

    def do_GET(self):
        self.answer(kept[self.path])

    def log_message(self, *args):
        pass


server = HTTPServer(("127.0.0.1", 0), Server)
threading.Thread(target=server.serve_forever, daemon=True).start()
url = "http://127.0.0.1:%d" % server.server_port


def kv():
    from kild_kv import KV

    store = KV.from_env("a", {"A_KV_URL": url, "A_KV_TOKEN": "t"})
    store.put("user/1", {"name": "Ada"})
    e = store.get("user/1")
    assert (e.json(), e.version) == ({"name": "Ada"}, 7), e


def queue():
    from kild_queue import Queue

    assert Queue.from_env("a", {"A_QUEUE_URL": url, "A_QUEUE_TOKEN": "t"}).publish({"order": 1}).id == "m1"


def workflows():
    from kild_workflows import serve, workflow

    @workflow("signup")
    def signup(ctx):
        pass

    got = []
    app = serve([signup]).wsgi(lambda environ, start: [b"the app"])
    environ = {"REQUEST_METHOD": "POST", "PATH_INFO": "/.kild/workflows", "CONTENT_LENGTH": "2", "wsgi.input": io.BytesIO(b"{}")}
    b"".join(app(environ, lambda status, headers, *_: got.extend([status, dict(headers)])))
    assert got[0][0] == "4" and got[1]["kild-workflows"] == "1", got  # it answers, and refuses what Kild has not signed


def component():
    import kild_component.gen.kild.egress.v1.egress_connect  # noqa: F401

    code = "from kild_component import Component, serve; serve(Component)"
    got = subprocess.run([sys.executable, "-I", "-c", code], stderr=subprocess.PIPE, universal_newlines=True)
    assert "started by kild" in got.stderr, got.stderr


tried = 0
for name, use in {"kild-kv": kv, "kild-queue": queue, "kild-workflows": workflows, "kild-component": component}.items():
    try:
        v = version(name)
    except PackageNotFoundError:
        continue
    use()
    tried += 1
    print("%s %s: works on Python %s" % (name, v, sys.version.split()[0]))
assert tried, "no kild package is installed here"

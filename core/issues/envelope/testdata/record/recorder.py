"""Writes what an SDK sends into files: <name>-<n>.http (request line and headers) and .body (raw bytes).

    python3 recorder.py <port> <folder>

GET /name/<name> says whose requests come next. Answers like Kild does. Nothing leaves this machine.
"""
import http.server, os, sys

port, out = int(sys.argv[1]), sys.argv[2]
state = {"name": "unnamed", "n": 0}
KEEP = {"content-type", "content-encoding", "content-length", "transfer-encoding", "x-sentry-auth", "authorization", "user-agent", "origin"}


class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def cors(self):
        self.send_header("Access-Control-Allow-Origin", "*")
        self.send_header("Access-Control-Allow-Headers", "*")

    def reply(self, body=b"{}"):
        self.send_response(200)
        self.cors()
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_OPTIONS = reply

    def do_GET(self):
        if self.path.startswith("/name/"):
            state.update(name=os.path.basename(self.path), n=0)
        self.reply()

    def do_POST(self):
        if self.headers.get("Transfer-Encoding", "").lower() == "chunked":
            body = b""
            while True:
                size = int(self.rfile.readline().split(b";")[0], 16)
                part = self.rfile.read(size)
                self.rfile.readline()
                if not size:
                    break
                body += part
        else:
            body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        state["n"] += 1
        base = os.path.join(out, "%s-%d" % (state["name"], state["n"]))
        with open(base + ".http", "w", newline="\n") as f:
            f.write("POST %s\n" % self.path)
            for k, v in self.headers.items():
                if k.lower() in KEEP:
                    f.write("%s: %s\n" % (k, v))
        with open(base + ".body", "wb") as f:
            f.write(body)
        self.reply()

    def log_message(self, *a):
        pass


http.server.ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()

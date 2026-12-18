import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { backoff, shellUrl, ShellSession, type ShellOptions, type ShellSnapshot, type SocketLike } from "./protocol";
import { sshVariants } from "./ssh";
import { parseDelays } from "./config";

class FakeSocket implements SocketLike {
  binaryType: BinaryType = "blob";
  readyState = 1;
  sent: (string | number[])[] = [];
  closed = false;
  onopen: SocketLike["onopen"] = null;
  onmessage: SocketLike["onmessage"] = null;
  onclose: SocketLike["onclose"] = null;
  onerror: SocketLike["onerror"] = null;
  constructor(public url: string) {}
  send(d: string | ArrayBufferLike | ArrayBufferView) {
    this.sent.push(typeof d === "string" ? d : Array.from(ArrayBuffer.isView(d) ? new Uint8Array(d.buffer, d.byteOffset, d.byteLength) : new Uint8Array(d)));
  }
  close() {
    this.closed = true;
    this.readyState = 3;
  }
  ctl(m: object) {
    this.onmessage?.({ data: JSON.stringify(m) } as MessageEvent);
  }
  out(text: string) {
    this.onmessage?.({ data: new TextEncoder().encode(text).buffer } as MessageEvent);
  }
  drop(code = 1006) {
    this.readyState = 3;
    this.onclose?.({ code, reason: "" } as CloseEvent);
  }
  controls() {
    return this.sent.filter((x): x is string => typeof x === "string").map((x) => JSON.parse(x) as { type: string });
  }
}

function setup(over: Partial<ShellOptions> = {}) {
  const sockets: FakeSocket[] = [];
  const output: string[] = [];
  const states: ShellSnapshot[] = [];
  let now = 0;
  const s = new ShellSession({
    resourceId: "res_1",
    factory: (url) => {
      const f = new FakeSocket(url);
      sockets.push(f);
      return f;
    },
    cols: 80,
    rows: 24,
    base: "https://kild.example/p/x",
    delays: [100, 200, 400],
    window: 1000,
    ping: 0,
    random: () => 0,
    now: () => now,
    onOutput: (b) => output.push(new TextDecoder().decode(b)),
    onChange: (x) => states.push(x),
    ...over,
  });
  return { s, sockets, output, states, last: () => sockets.at(-1)!, tick: (ms: number) => ((now += ms), vi.advanceTimersByTime(ms)) };
}

beforeEach(() => vi.useFakeTimers());
afterEach(() => vi.useRealTimers());

describe("shellUrl", () => {
  it("builds the wss URL with size, source and the resume cursor", () => {
    expect(shellUrl("https://kild.example/x", "res 1", { cols: 100, rows: 30 })).toBe("wss://kild.example/v1/resources/res%201/shell?cols=100&rows=30&source=web");
    expect(shellUrl("http://localhost:5173/", "r", { cols: 1, rows: 2, replica: 1, session: "tsn_a", offset: 42 })).toBe(
      "ws://localhost:5173/v1/resources/r/shell?cols=1&rows=2&source=web&replica=1&session=tsn_a&offset=42",
    );
  });
});

describe("backoff", () => {
  it("walks the delays, repeats the last and adds at most 20% jitter", () => {
    expect([1, 2, 3, 9].map((n) => backoff([100, 200, 400], n, () => 0))).toEqual([100, 200, 400, 400]);
    expect(backoff([100], 1, () => 1)).toBe(120);
  });
  it("parses the configured list, dropping junk", () => {
    expect(parseDelays("250, x, 500,,-1")).toEqual([250, 500]);
    expect(parseDelays("")).toEqual([1000]);
  });
});

describe("ShellSession", () => {
  it("opens, streams output, counts bytes and sends input as binary", () => {
    const { s, last, output } = setup();
    s.connect();
    expect(s.state.phase).toBe("connecting");
    last().ctl({ type: "session", id: "tsn_1", replica: 0, shell: "/bin/sh", offset: 0 });
    expect(s.state).toMatchObject({ phase: "open", sessionId: "tsn_1", shell: "/bin/sh", replica: 0 });
    last().out("root@x:/app# ");
    expect(output).toEqual(["root@x:/app# "]);
    expect(s.received).toBe(13);
    s.send("ls\r");
    expect(last().sent.at(-1)).toEqual([108, 115, 13]);
  });

  it("sends resize as JSON only when the size changes", () => {
    const { s, last } = setup();
    s.connect();
    last().ctl({ type: "session", id: "tsn_1" });
    const before = last().controls().length;
    s.resize(80, 24);
    s.resize(120, 40);
    expect(last().controls().slice(before)).toEqual([{ type: "resize", cols: 120, rows: 40 }]);
  });

  it("reconnects with the session and offset after a drop, keeping typed input", () => {
    const { s, sockets, last, tick, output } = setup();
    s.connect();
    last().ctl({ type: "session", id: "tsn_1" });
    last().out("hello");
    last().drop();
    expect(s.state).toMatchObject({ phase: "reconnecting", attempt: 1 });
    s.send("x");
    tick(100);
    expect(sockets).toHaveLength(2);
    expect(last().url).toContain("session=tsn_1&offset=5");
    last().ctl({ type: "session", id: "tsn_1", resumed: true, offset: 5 });
    last().out(" world");
    expect(s.state).toMatchObject({ phase: "open", resumed: true, attempt: 0 });
    expect(output.join("")).toBe("hello world");
    expect(last().sent).toContainEqual([120]);
  });

  it("takes the server's offset after a truncated replay and reports it", () => {
    const onTruncated = vi.fn();
    const { s, last } = setup({ onTruncated });
    s.connect();
    last().ctl({ type: "session", id: "tsn_1", offset: 9000, truncated: true });
    last().out("abc");
    expect(onTruncated).toHaveBeenCalledOnce();
    expect(s.received).toBe(9003);
  });

  it("gives up after the reconnect window with a what/why/fix error", () => {
    const { s, last, tick } = setup();
    s.connect();
    last().ctl({ type: "session", id: "tsn_1" });
    for (let i = 0; i < 10 && s.state.phase !== "error"; i++) {
      last().drop();
      tick(400);
    }
    expect(s.state.phase).toBe("error");
    expect(s.state.problem?.code).toBe("reconnect_timeout");
    expect(s.state.problem?.detail).toMatch(/Reconnect/);
  });

  it("explains a socket that closes before any session", () => {
    const { s, last } = setup();
    s.connect();
    last().drop(1006);
    expect(s.state.phase).toBe("error");
    expect(s.state.problem?.detail).toMatch(/Upgrade and Connection/);
  });

  it("shows exit, detached and server errors without reconnecting", () => {
    const a = setup();
    a.s.connect();
    a.last().ctl({ type: "session", id: "tsn_1" });
    a.last().ctl({ type: "exit", code: 130, reason: "exited" });
    a.last().drop(1000);
    expect(a.s.state).toMatchObject({ phase: "ended", exitCode: 130 });
    expect(a.sockets).toHaveLength(1);

    const b = setup();
    b.s.connect();
    b.last().ctl({ type: "session", id: "tsn_1" });
    b.last().ctl({ type: "detached", reason: "Opened elsewhere" });
    b.last().drop(1000);
    expect(b.s.state).toMatchObject({ phase: "detached", reason: "Opened elsewhere" });
    b.s.resume();
    expect(b.last().url).toContain("session=tsn_1");

    const c = setup();
    c.s.connect();
    c.last().ctl({ type: "error", errorCode: "no_shell", title: "No shell in this image", detail: "Add one" });
    c.last().drop(1008);
    expect(c.s.state).toMatchObject({ phase: "error", problem: { code: "no_shell", title: "No shell in this image" } });
  });

  it("starts fresh when a remembered session is gone", () => {
    const { s, sockets, last } = setup({ sessionId: "tsn_old" });
    s.connect();
    expect(last().url).toContain("session=tsn_old");
    last().ctl({ type: "error", errorCode: "session_ended", title: "That session has ended" });
    expect(sockets).toHaveLength(2);
    expect(last().url).not.toContain("session=");
    expect(s.state.phase).toBe("connecting");
  });

  it("end() asks the server to close; dispose() leaves the shell running", () => {
    const { s, last } = setup();
    s.connect();
    last().ctl({ type: "session", id: "tsn_1" });
    s.end();
    expect(last().controls().at(-1)).toEqual({ type: "close" });
    const ws = last();
    s.dispose();
    expect(ws.closed).toBe(true);
    expect(ws.controls().filter((m) => m.type === "close")).toHaveLength(1);
  });

  it("pings while open", () => {
    const { s, last, tick } = setup({ ping: 1000 });
    s.connect();
    last().ctl({ type: "session", id: "tsn_1" });
    tick(2500);
    expect(last().controls().filter((m) => m.type === "ping")).toHaveLength(2);
  });
});

describe("sshVariants", () => {
  it("derives port-forward, scp and sftp from the command", () => {
    expect(sshVariants({ command: "ssh web.prod.shop@kild.example -p 2222", user: "web.prod.shop", port: 2222 })).toEqual({
      ssh: "ssh web.prod.shop@kild.example -p 2222",
      forward: "ssh -N -L 8080:localhost:3000 web.prod.shop@kild.example -p 2222",
      scp: "scp -P 2222 ./file.txt web.prod.shop@kild.example:/app/",
      sftp: "sftp -P 2222 web.prod.shop@kild.example",
      config: "Host kild-web-prod-shop\n  HostName kild.example\n  Port 2222\n  User web.prod.shop",
      alias: "kild-web-prod-shop",
    });
    expect(sshVariants({ command: "ssh a@h", user: "a", port: 22 })?.sftp).toBe("sftp a@h");
    expect(sshVariants({ port: 22 })).toBeNull();
  });
});

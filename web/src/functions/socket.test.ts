import { describe, expect, it } from "vitest";
import type { SocketLike } from "@/shell-tab/protocol";
import { type SocketEntry, type SocketPhase, TestSocket } from "./socket";

/** A bridge socket the test drives by hand. */
function fakeSocket() {
  const sent: unknown[] = [];
  const s: SocketLike & { server(m: unknown): void; drop(code: number): void } = {
    binaryType: "arraybuffer",
    readyState: 0,
    onopen: null,
    onmessage: null,
    onclose: null,
    onerror: null,
    send: (d) => void sent.push(JSON.parse(String(d))),
    close: () => void ((s as { readyState: number }).readyState = 3),
    server: (m) => s.onmessage?.({ data: JSON.stringify(m) } as MessageEvent),
    drop: (code) => {
      (s as { readyState: number }).readyState = 3;
      s.onclose?.({ code, reason: "" } as CloseEvent);
    },
  };
  const open = () => {
    (s as { readyState: number }).readyState = 1;
    s.onopen?.(new Event("open"));
  };
  return { s, sent, open };
}

function session() {
  const f = fakeSocket();
  const rows: SocketEntry[] = [];
  const phases: SocketPhase[] = [];
  const t = new TestSocket({ factory: async () => f.s, onEntry: (e) => rows.push(e), onPhase: (p) => phases.push(p), now: () => 1000 });
  return { ...f, t, rows, phases };
}

const tick = () => new Promise((r) => setTimeout(r, 0));

describe("TestSocket", () => {
  it("opens, sends, receives and closes", async () => {
    const x = session();
    const done = x.t.connect({ path: "/chat", headers: { "X-A": "1" }, protocols: ["chat"] });
    await tick();
    x.open();
    expect(x.sent[0]).toEqual({ type: "open", path: "/chat", headers: { "X-A": "1" }, protocols: ["chat"] });
    x.s.server({ type: "open", protocol: "chat", headers: {} });
    await done;
    expect(x.t.phase).toBe("open");
    expect(x.t.send({ data: "hi", binary: false, size: 2 })).toBe(true);
    x.s.server({ type: "message", data: "AQI=", binary: true, at: 5 });
    const closing = x.t.close(1000, "bye");
    expect(x.sent.at(-1)).toEqual({ type: "close", code: 1000, reason: "bye" });
    x.s.server({ type: "closed", code: 1000, reason: "bye", by: "client" });
    await closing;
    expect(x.rows.map((r) => r.kind)).toEqual(["open", "out", "in", "closed"]);
    expect(x.rows[2]).toMatchObject({ size: 2, at: 5 });
    expect(x.phases).toEqual(["connecting", "open", "closing", "closed"]);
    expect(x.t.send({ data: "late", binary: false, size: 4 })).toBe(false);
  });

  it("explains a refusal and an unreachable bridge", async () => {
    const x = session();
    const done = x.t.connect({ path: "/nope", headers: {}, protocols: [] });
    await tick();
    x.open();
    x.s.server({ type: "refused", status: 404, body: "no", invocation: { error: "The function answered 404" } });
    await done;
    expect(x.rows[0]).toMatchObject({ kind: "refused", status: 404, error: "The function answered 404" });
    expect(x.t.phase).toBe("closed");

    const y = session();
    const d2 = y.t.connect({ path: "/", headers: {}, protocols: [] });
    await tick();
    y.s.drop(1006);
    await d2;
    expect(y.rows[0]).toMatchObject({ kind: "error", title: "Couldn't reach Kild's test socket" });
  });
});

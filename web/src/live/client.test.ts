import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ClientFrame } from "@/gen/kild/live/v1/live_pb";
import { LiveClient } from "./client";
import { decodeClient, encodeServer, jsonBytes, type ServerFrameInit } from "./frames";
import type { LiveSocket } from "./socket";

class FakeSocket implements LiveSocket {
  binaryType = "";
  readyState = 0;
  sent: ClientFrame[] = [];
  closed = false;
  onopen: LiveSocket["onopen"] = null;
  onmessage: LiveSocket["onmessage"] = null;
  onclose: LiveSocket["onclose"] = null;
  onerror: LiveSocket["onerror"] = null;
  send(d: Uint8Array) {
    this.sent.push(decodeClient(d));
  }
  close() {
    this.closed = true;
    this.readyState = 3;
    this.onclose?.({ code: 1000, reason: "" });
  }
  open(heartbeatMs = 0) {
    this.readyState = 1;
    this.onopen?.();
    this.serve({ msg: { case: "hello", value: { serverVersion: "t", connectionId: "c", headSeq: 0n, heartbeatMs } } });
  }
  serve(f: ServerFrameInit) {
    this.onmessage?.({ data: encodeServer(f) });
  }
  drop() {
    this.readyState = 3;
    this.onclose?.({ code: 1006, reason: "" });
  }
  subs() {
    return this.sent.filter((f) => f.msg.case === "subscribe").map((f) => f.msg.value as { topics: string[]; fromSeq: bigint });
  }
}

const ev = (topic: string, seq: number) => ({
  msg: { case: "batch" as const, value: { events: [{ seq: BigInt(seq), topic, kind: "resource.updated", id: "r", payload: { case: "json" as const, value: jsonBytes({}) } }] } },
});

let sockets: FakeSocket[];
let client: LiveClient;
const last = () => sockets[sockets.length - 1]!;

beforeEach(() => {
  vi.useFakeTimers();
  sockets = [];
  client = new LiveClient(
    () => {
      const s = new FakeSocket();
      sockets.push(s);
      return s;
    },
    { random: () => 1 }, // jitter at its maximum: deterministic delays
  );
});

afterEach(() => {
  client.stop();
  vi.useRealTimers();
});

describe("LiveClient", () => {
  it("subscribes after Hello and resumes from the last seq after a drop", async () => {
    client.subscribe(["env.e1", "env.e1.metrics"]);
    client.start();
    expect(client.status).toBe("connecting");
    expect(last().sent).toHaveLength(0);
    last().open();
    expect(client.status).toBe("open");
    expect(last().subs()).toEqual([expect.objectContaining({ topics: ["env.e1", "env.e1.metrics"], fromSeq: 0n })]);

    const seen: number[] = [];
    client.on("env.e1", (e) => seen.push(Number(e.seq)));
    last().serve(ev("env.e1", 5));
    last().serve(ev("env.e1", 9));
    expect(seen).toEqual([5, 9]);
    expect(client.lastSeq("env.e1")).toBe(9);

    last().drop();
    expect(client.status).toBe("reconnecting");
    await vi.advanceTimersByTimeAsync(499);
    expect(sockets).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets).toHaveLength(2);
    last().open();
    // One Subscribe per resume point: logged topic from 9, ephemeral from 0.
    expect(last().subs()).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ topics: ["env.e1"], fromSeq: 9n }),
        expect.objectContaining({ topics: ["env.e1.metrics"], fromSeq: 0n }),
      ]),
    );
  });

  it("gives a topic subscribed live a resume point, so a drop does not lose what happened on it", async () => {
    client.subscribe(["project.p1", "env.e1.metrics"]);
    client.start();
    last().open();
    expect(last().subs()).toEqual([expect.objectContaining({ topics: ["project.p1", "env.e1.metrics"], fromSeq: 0n })]);
    last().serve({ msg: { case: "ack", value: { ref: last().sent[0]!.ref, ok: true, denied: [], headSeq: 40n } } });
    last().drop();
    await vi.advanceTimersByTimeAsync(500);
    last().open();
    expect(last().subs()).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ topics: ["project.p1"], fromSeq: 40n }),
        expect.objectContaining({ topics: ["env.e1.metrics"], fromSeq: 0n }),
      ]),
    );
  });

  it("never resumes a log topic from a log line's seq (the server would answer ahead)", () => {
    client.subscribe("resource.r.logs");
    client.start();
    last().open();
    last().serve({
      msg: { case: "batch", value: { events: [{ seq: 0n, topic: "resource.r.logs", kind: "logs", id: "r", payload: { case: "logs", value: { resourceId: "r", lines: [{ seq: 1_797_000_000_000_000n, text: "x" }] } } }] } },
    });
    last().drop();
    vi.advanceTimersByTime(500);
    last().open();
    expect(last().subs()).toEqual([expect.objectContaining({ topics: ["resource.r.logs"], fromSeq: 0n })]);
  });

  it("backs off exponentially up to the cap and resets on Hello", async () => {
    client.start();
    const delays: number[] = [];
    for (let i = 0; i < 7; i++) {
      const before = sockets.length;
      last().drop();
      let t = 0;
      while (sockets.length === before) {
        await vi.advanceTimersByTimeAsync(100);
        t += 100;
      }
      delays.push(t);
    }
    expect(delays).toEqual([500, 1000, 2000, 4000, 8000, 15000, 15000]);
    last().open();
    last().drop();
    await vi.advanceTimersByTimeAsync(500);
    expect(last().readyState).toBe(0); // a fresh socket after the base delay
  });

  it("ref-counts topics and unsubscribes once the last user leaves", async () => {
    client.start();
    last().open();
    const a = client.subscribe("env.e1");
    const b = client.subscribe("env.e1");
    expect(last().subs()).toHaveLength(1);
    a();
    await Promise.resolve();
    expect(last().sent.some((f) => f.msg.case === "unsubscribe")).toBe(false);
    b();
    await Promise.resolve();
    expect(last().sent.filter((f) => f.msg.case === "unsubscribe")).toHaveLength(1);
  });

  it("forgets a topic's resume point once nobody is subscribed, so coming back does not replay old events", async () => {
    client.start();
    last().open();
    const off = client.subscribe("project.p1");
    last().serve({ msg: { case: "ack", value: { ref: last().sent[0]!.ref, ok: true, denied: [], headSeq: 40n } } });
    last().serve(ev("project.p1", 45));
    off();
    await Promise.resolve();
    client.subscribe("project.p1");
    expect(last().subs().at(-1)).toEqual(expect.objectContaining({ topics: ["project.p1"], fromSeq: 0n }));
  });

  it("records denied topics from the Ack", () => {
    client.start();
    client.subscribe(["env.ok", "env.secret"]);
    last().open();
    const ref = last().sent[0]!.ref;
    last().serve({ msg: { case: "ack", value: { ref, ok: true, denied: ["env.secret"] } } });
    expect([...client.denied]).toEqual(["env.secret"]);
  });

  it("on Resync refetches, then resubscribes from head_seq", async () => {
    const refetch = vi.fn(async () => {});
    client.setResyncHandler(refetch);
    client.subscribe("env.e1", 3);
    client.start();
    last().open();
    expect(last().subs()[0]).toMatchObject({ fromSeq: 3n });
    last().serve({ msg: { case: "resync", value: { topics: ["env.e1"], headSeq: 50n, reason: "gap" } } });
    await vi.advanceTimersByTimeAsync(0);
    expect(refetch).toHaveBeenCalledWith(["env.e1"], 50);
    expect(last().subs().at(-1)).toMatchObject({ topics: ["env.e1"], fromSeq: 50n });
    expect(client.lastSeq("env.e1")).toBe(50);
  });

  it("respects Goodbye retry_after and stops on auth_expired", async () => {
    const expired = vi.fn();
    client.onAuthExpired(expired);
    client.start();
    last().open();
    last().serve({ msg: { case: "goodbye", value: { reason: "shutdown", retryAfterMs: 3000 } } });
    last().drop();
    await vi.advanceTimersByTimeAsync(2999);
    expect(sockets).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets).toHaveLength(2);

    last().open();
    last().serve({ msg: { case: "goodbye", value: { reason: "auth_expired", retryAfterMs: 0 } } });
    last().drop();
    expect(expired).toHaveBeenCalledOnce();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(sockets).toHaveLength(2);
    expect(client.status).toBe("connecting");
    client.retry();
    expect(sockets).toHaveLength(3);
  });

  it("pings at the heartbeat interval and reconnects when the server goes silent", async () => {
    client.start();
    last().open(1000);
    await vi.advanceTimersByTimeAsync(1000);
    expect(last().sent.filter((f) => f.msg.case === "ping")).toHaveLength(1);
    last().serve({ msg: { case: "pong", value: { clientTimeMs: 0n, serverTimeMs: 0n } } });
    // Silence: after 3 missed intervals the socket is dropped and reopened.
    await vi.advanceTimersByTimeAsync(4000);
    expect(sockets[0]!.closed).toBe(true);
    expect(client.status).toBe("reconnecting");
    await vi.advanceTimersByTimeAsync(500);
    expect(sockets).toHaveLength(2);
  });

  it("goes offline without network and reconnects on `online`", async () => {
    client.start();
    last().open();
    const online = vi.spyOn(navigator, "onLine", "get").mockReturnValue(false);
    window.dispatchEvent(new Event("offline"));
    expect(client.status).toBe("offline");
    last().drop();
    await vi.advanceTimersByTimeAsync(20_000);
    expect(sockets).toHaveLength(1);
    online.mockReturnValue(true);
    window.dispatchEvent(new Event("online"));
    expect(sockets).toHaveLength(2);
    online.mockRestore();
  });
});

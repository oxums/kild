import { describe, expect, it } from "vitest";
import { decodeClient, decodeServer, encodeClient, encodeServer, jsonBytes, parseJsonBytes, type ClientFrameInit, type ServerFrameInit } from "./frames";

const event = (payload: NonNullable<Extract<ServerFrameInit["msg"], { case: "batch" }>["value"]["events"]>[number]["payload"]) => ({
  seq: 7n,
  topic: "env.e1",
  kind: "resource.updated",
  id: "r1",
  timeMs: 1700000000000n,
  payload,
});

describe("frames", () => {
  const client: ClientFrameInit[] = [
    { ref: 1, msg: { case: "subscribe", value: { topics: ["env.e1", "env.e1.metrics"], fromSeq: 42n } } },
    { ref: 0, msg: { case: "unsubscribe", value: { topics: ["env.e1"] } } },
    { ref: 0, msg: { case: "ping", value: { clientTimeMs: 123n } } },
  ];
  it.each(client.map((f) => [f.msg!.case, f] as const))("round-trips ClientFrame %s", (_, f) => {
    const back = decodeClient(encodeClient(f));
    expect(back.ref).toBe(f.ref);
    expect(back.msg.case).toBe(f.msg!.case);
    expect(back.msg.value).toMatchObject(f.msg!.value as object);
  });

  const server: [string, ServerFrameInit][] = [
    ["hello", { msg: { case: "hello", value: { serverVersion: "1", connectionId: "c", headSeq: 9n, heartbeatMs: 15000 } } }],
    ["ack", { msg: { case: "ack", value: { ref: 3, ok: false, error: "nope", denied: ["env.x"] } } }],
    ["pong", { msg: { case: "pong", value: { clientTimeMs: 1n, serverTimeMs: 2n } } }],
    ["resync", { msg: { case: "resync", value: { topics: ["env.e1"], headSeq: 100n, reason: "old" } } }],
    ["goodbye", { msg: { case: "goodbye", value: { reason: "auth_expired", retryAfterMs: 500 } } }],
    ["batch/json", { msg: { case: "batch", value: { events: [event({ case: "json", value: jsonBytes({ a: 1 }) })] } } }],
    ["batch/patch", { msg: { case: "batch", value: { events: [event({ case: "patch", value: { patch: jsonBytes({ a: null }) } })] } } }],
    ["batch/metrics", { msg: { case: "batch", value: { events: [event({ case: "metrics", value: { resources: [{ resourceId: "r1", cpu: 0.5, memoryBytes: 1024n, netRxBps: 5n }] } })] } } }],
    ["batch/wires", { msg: { case: "batch", value: { events: [event({ case: "wires", value: { wires: [{ a: "a", b: "b", aToBBps: 1n, bToABps: 2n }] } })] } } }],
    ["batch/logs", { msg: { case: "batch", value: { events: [event({ case: "logs", value: { resourceId: "r1", lines: [{ seq: 1n, timeMs: 2n, stream: "build", text: "#1 hi", deploymentId: "d" }] } })] } } }],
    ["batch/status", { msg: { case: "batch", value: { events: [event({ case: "status", value: { resourceId: "r1", deploymentId: "d", state: "active", message: "" } })] } } }],
  ];
  it.each(server)("round-trips ServerFrame %s", (_, f) => {
    const bytes = encodeServer(f);
    const back = decodeServer(bytes);
    expect(back.msg.case).toBe(f.msg!.case);
    // Re-encoding the decoded frame gives the same bytes (Uint8Array realms differ under jsdom).
    expect(Array.from(encodeServer(back))).toEqual(Array.from(bytes));
    if (back.msg.case === "batch") expect(back.msg.value.events[0]).toMatchObject({ seq: 7n, topic: "env.e1", id: "r1" });
    else expect(back.msg.value).toMatchObject(f.msg!.value as object);
  });

  it("parses JSON payloads", () => {
    expect(parseJsonBytes(jsonBytes({ x: [1, "é"] }))).toEqual({ x: [1, "é"] });
  });
});

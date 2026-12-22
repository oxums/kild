import { describe, expect, it } from "vitest";
import {
  ageShort,
  appendSample,
  attributeText,
  bodyText,
  compact,
  connectVariables,
  consumerCount,
  decodeBody,
  flatten,
  hexDump,
  isDelayed,
  nextCursor,
  perSecond,
  preview,
  queuePrefix,
  span,
  sparkPath,
  toBase64,
  typedName,
  visibleSelection,
} from "./logic";
import type { MessagePage, QueueMessage, QueueSample } from "./types";

const b64 = (s: string) => toBase64(new TextEncoder().encode(s));
const msg = (id: string, o: Partial<QueueMessage> = {}): QueueMessage => ({
  id,
  seq: 1,
  state: "ready",
  contentType: "application/json",
  size: 2,
  attempts: 0,
  maxAttempts: 5,
  visibleAt: "2026-01-01T00:00:00Z",
  createdAt: "2026-01-01T00:00:00Z",
  ...o,
});
const sample = (at: string, ready = 0): QueueSample => ({ at, ready, inflight: 0, dead: 0, delayed: 0, oldestAgeMs: 0, published: 0, acked: 0, failed: 0, sizeBytes: 0 });

describe("connect to queue naming", () => {
  it("upper-cases and joins runs of other characters with one underscore", () => {
    expect(queuePrefix("emails")).toBe("EMAILS");
    expect(queuePrefix("image resize--jobs")).toBe("IMAGE_RESIZE_JOBS");
    expect(queuePrefix("  _orders_ ")).toBe("ORDERS");
  });
  it("drops a trailing queue so the key is not repeated", () => {
    expect(queuePrefix("jobs-queue")).toBe("JOBS");
    expect(queuePrefix("queue")).toBe("");
    expect(connectVariables("queue")).toEqual({ QUEUE_URL: "QUEUE_URL", QUEUE_TOKEN: "QUEUE_TOKEN" });
  });
  it("never makes an invalid or reserved variable name", () => {
    expect(queuePrefix("3d-renders")).toBe("Q_3D_RENDERS");
    expect(queuePrefix("kild")).toBe("Q_KILD");
    expect(queuePrefix("kild events")).toBe("Q_KILD_EVENTS");
    expect(queuePrefix("✉️")).toBe("");
  });
  it("stages the URL and the publish-and-consume token", () => {
    expect(connectVariables("Mail out")).toEqual({ MAIL_OUT_QUEUE_URL: "QUEUE_URL", MAIL_OUT_QUEUE_TOKEN: "QUEUE_TOKEN" });
  });
});

describe("formatting", () => {
  it("compacts counts", () => {
    expect(compact(0)).toBe("0");
    expect(compact(999)).toBe("999");
    expect(compact(1234)).toBe("1.2k");
    expect(compact(45_000)).toBe("45k");
    expect(compact(3_400_000)).toBe("3.4m");
    expect(compact(-1)).toBe("0");
    expect(compact(Number.NaN)).toBe("0");
  });
  it("keeps card ages short", () => {
    expect(ageShort(0)).toBe("0s");
    expect(ageShort(59_999)).toBe("59s");
    expect(ageShort(60_000)).toBe("1m");
    expect(ageShort(3 * 3_600_000)).toBe("3h");
    expect(ageShort(2 * 86_400_000)).toBe("2d");
    expect(ageShort(-5)).toBe("0s");
  });
  it("writes spans for sentences with the two largest units", () => {
    expect(span(7 * 86_400_000)).toBe("7 days");
    expect(span(86_400_000 + 6 * 3_600_000)).toBe("1 day 6 hours");
    expect(span(45 * 60_000)).toBe("45 minutes");
    expect(span(1000)).toBe("1 second");
    expect(span(0)).toBe("0 seconds");
    expect(span(3_600_000 + 1000)).toBe("1 hour");
  });
  it("formats rates", () => {
    expect(perSecond(0)).toBe("0");
    expect(perSecond(0.44)).toBe("0.4/s");
    expect(perSecond(12)).toBe("12/s");
    expect(perSecond(1500)).toBe("1.5k/s");
  });
  it("counts every kind of consumer", () => {
    expect(consumerCount(undefined)).toBe(0);
    expect(consumerCount({ consumers: [{ client: "a", lastPull: "", pulls: 1, waiting: false }], push: [], functions: [{ functionId: "f", name: "f" }] })).toBe(2);
  });
});

describe("message bodies", () => {
  it("pretty-prints JSON", () => {
    expect(decodeBody({ body: { a: 1 } })).toEqual({ kind: "json", text: '{\n  "a": 1\n}' });
    expect(decodeBody({ body: 0 })).toEqual({ kind: "json", text: "0" });
  });
  it("shows UTF-8 text, binary otherwise", () => {
    expect(decodeBody({ data: b64("héllo\nworld") })).toEqual({ kind: "text", text: "héllo\nworld" });
    const bin = decodeBody({ data: toBase64(new Uint8Array([0xff, 0x00, 0x10])) });
    expect(bin.kind).toBe("binary");
    expect(decodeBody({ data: b64("a\u0001b") }).kind).toBe("binary");
    expect(decodeBody({})).toEqual({ kind: "empty" });
  });
  it("copies text as shown and binary as base64", () => {
    expect(bodyText({ body: [1] })).toBe("[\n  1\n]");
    const raw = toBase64(new Uint8Array([0, 1, 2, 255]));
    expect(bodyText({ data: raw })).toBe(raw);
    expect(bodyText({})).toBe("");
  });
  it("dumps hex with offsets and ASCII, capped", () => {
    const bytes = new TextEncoder().encode("ABCDEFGHIJKLMNOPQ");
    const d = hexDump(bytes);
    expect(d.lines).toHaveLength(2);
    expect(d.lines[0]).toBe("00000000  41 42 43 44 45 46 47 48 49 4a 4b 4c 4d 4e 4f 50  ABCDEFGHIJKLMNOP");
    expect(d.lines[1]!.startsWith("00000010  51")).toBe(true);
    expect(hexDump(bytes, 4)).toEqual({ lines: ["00000000  41 42 43 44" + " ".repeat(36) + "  ABCD"], more: 13 });
  });
  it("previews on one line", () => {
    expect(preview(msg("a", { body: { a: [1, 2] } }))).toBe('{"a":[1,2]}');
    expect(preview(msg("a", { body: undefined, data: b64("x\n  y") }))).toBe("x y");
    expect(preview(msg("a", { body: undefined, data: b64("abcdef") }), 4)).toBe("abc…");
    expect(preview(msg("a", { body: undefined }))).toBe("(empty)");
  });
});

describe("attributeText", () => {
  it("reads text, numbers and binary: as text when the bytes are, else as base64", () => {
    expect(attributeText({ type: "String", value: "checkout" })).toBe("checkout");
    expect(attributeText({ type: "Number.int", value: "7" })).toBe("7");
    expect(attributeText({ type: "Binary", data: btoa("hello") })).toBe("hello");
    expect(attributeText({ type: "Binary", data: "3q2+7w==" })).toBe("3q2+7w==");
    expect(attributeText({ type: "String" })).toBe("");
  });
});

describe("paging", () => {
  const p = (ids: string[], next?: number): MessagePage => ({ items: ids.map((id) => msg(id)), next });
  it("flattens pages without repeating a message that moved", () => {
    expect(flatten([p(["a", "b"], 2), p(["b", "c"])]).map((m) => m.id)).toEqual(["a", "b", "c"]);
    expect(flatten(undefined)).toEqual([]);
  });
  it("stops on the last page and on a cursor that does not advance", () => {
    expect(nextCursor(p(["a"], 5))).toBe(5);
    expect(nextCursor(p(["a"]))).toBeUndefined();
    expect(nextCursor(p([], 9))).toBeUndefined();
    expect(nextCursor(p(["b"], 5), p(["a"], 5))).toBeUndefined();
    expect(nextCursor(p(["b"], 8), p(["a"], 5))).toBe(8);
  });
  it("acts only on selected messages still shown", () => {
    expect(visibleSelection(new Set(["a", "gone"]), [msg("a"), msg("b")])).toEqual(["a"]);
  });
});

describe("purge and rotate confirmation", () => {
  it("needs the exact name", () => {
    expect(typedName("orders", "orders")).toBe(true);
    expect(typedName("  orders ", "orders")).toBe(true);
    expect(typedName("Orders", "orders")).toBe(false);
    expect(typedName("order", "orders")).toBe(false);
    expect(typedName("", "")).toBe(false);
  });
});

describe("metrics", () => {
  it("appends in order, drops repeats and caps the history", () => {
    const a = [sample("2026-01-01T00:00:00Z"), sample("2026-01-01T00:00:15Z")];
    expect(appendSample(a, sample("2026-01-01T00:00:15Z", 9), 10)).toBe(a);
    expect(appendSample(a, sample("2026-01-01T00:00:30Z"), 2).map((s) => s.at)).toEqual(["2026-01-01T00:00:15Z", "2026-01-01T00:00:30Z"]);
    expect(appendSample(undefined, sample("2026-01-01T00:00:00Z"), 3)).toHaveLength(1);
  });
  it("draws a path with a fixed number of points", () => {
    const d = sparkPath([5], 4, 30, 10);
    expect(d.split(/[ML]/).filter(Boolean)).toHaveLength(4);
    expect(sparkPath([0, 10], 2, 10, 10)).toBe("M0 9 L10 1");
    expect(sparkPath([], 3, 10, 10).startsWith("M0 ")).toBe(true);
  });
});

describe("delayed messages", () => {
  it("is a ready message not visible yet", () => {
    const at = Date.parse("2026-01-01T00:00:10Z");
    expect(isDelayed({ state: "ready", visibleAt: "2026-01-01T00:00:20Z" }, at)).toBe(true);
    expect(isDelayed({ state: "ready", visibleAt: "2026-01-01T00:00:05Z" }, at)).toBe(false);
    expect(isDelayed({ state: "inflight", visibleAt: "2026-01-01T00:00:20Z" }, at)).toBe(false);
  });
});

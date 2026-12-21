import { describe, expect, it } from "vitest";
import { compare, flatten, matches, parseTarget, prepend, previousOf, rulePath, rulePathError, samplePath, statusLabel, statusTone } from "./logic";
import type { CaptureBody, CaptureDetail, CaptureSummary } from "./types";

const row = (id: string, o: Partial<CaptureSummary> = {}): CaptureSummary => ({
  id,
  at: "2026-12-21T10:00:00Z",
  source: "rule:res_web:/hooks/*",
  method: "POST",
  path: "/hooks/stripe",
  status: 200,
  durationMs: 12,
  requestBytes: 10,
  responseBytes: 2,
  truncated: false,
  incomplete: false,
  streamed: false,
  failed: false,
  loop: false,
  replay: false,
  hops: 0,
  ...o,
});
const body = (text: string): CaptureBody => ({ size: text.length, kept: text.length, truncated: false, decoded: false, kind: "json", text });
const detail = (s: CaptureSummary, text: string, sig: string): CaptureDetail => ({
  ...s,
  query: null,
  requestHeaders: [
    { name: "Stripe-Signature", value: sig },
    { name: "Content-Type", value: "application/json" },
  ],
  request: body(text),
  responseHeaders: null,
  response: body(""),
  replayable: true,
  revealed: false,
});

describe("status", () => {
  it("names Kild's own failures whatever the code", () => {
    expect(statusTone(row("a", { status: 502, failed: true }))).toBe("failed");
    expect(statusTone(row("a", { status: 404 }))).toBe("client");
    expect(statusTone(row("a", { status: 0 }))).toBe("none");
    expect(statusLabel(row("a", { status: 0, incomplete: true }))).toBe("left");
    expect(statusLabel(row("a", { status: 508, loop: true }))).toBe("loop");
  });
});

describe("live rows", () => {
  it("prepends once and keeps the filter", () => {
    const pages = [{ items: [row("b")], dropped: 0 }];
    const once = prepend(pages, row("c"));
    expect(flatten(once).map((r) => r.id)).toEqual(["c", "b"]);
    expect(prepend(once, row("c"))).toBe(once);
    expect(matches(row("d", { status: 500 }), { status: "4xx" })).toBe(false);
    expect(matches(row("d", { status: 502, failed: true }), { status: "failed" })).toBe(true);
    expect(matches(row("d", { path: "/hooks/GitHub" }), { q: "github" })).toBe(true);
  });
  it("finds the previous request to the same path", () => {
    const list = [row("c"), row("b", { path: "/other" }), row("a")];
    expect(previousOf(list, "c")?.id).toBe("a");
    expect(previousOf(list, "a")).toBeUndefined();
  });
});

describe("compare", () => {
  it("shows the changed signature and body lines, pretty-printed", () => {
    const rows = compare(detail(row("a"), '{"id":1,"type":"paid"}', "t=1,v1=x"), detail(row("b"), '{"id":2,"type":"paid"}', "t=2,v1=y"));
    const changed = rows.filter((r) => r.type !== "context").map((r) => `${r.type} ${r.text.trim()}`);
    expect(changed).toEqual(expect.arrayContaining(["removed Stripe-Signature: t=1,v1=x", "added Stripe-Signature: t=2,v1=y", 'removed "id": 1,', 'added "id": 2,']));
    expect(rows.some((r) => r.type === "context" && r.text.includes('"type": "paid"'))).toBe(true);
  });
});

describe("forms", () => {
  it("parses forward targets", () => {
    expect(parseTarget("https://example.com/in")).toEqual({ url: "https://example.com/in" });
    expect(parseTarget("service:api/hooks")).toEqual({ service: "api", path: "/hooks" });
    expect(parseTarget("service:api")).toEqual({ service: "api" });
    expect(parseTarget("ftp://x")).toHaveProperty("error");
    expect(parseTarget("nonsense")).toHaveProperty("error");
  });
  it("checks rule paths like the server", () => {
    expect(rulePathError("/hooks/*")).toBeNull();
    expect(rulePathError("hooks")).toMatch(/Start the path/);
    expect(rulePathError("/a?b=1")).toMatch(/no query/);
    expect(rulePath("rule:res_web:/hooks/*")).toBe("/hooks/*");
    expect(samplePath("/hooks/*")).toBe("/hooks/test");
    expect(samplePath("/hooks/stripe")).toBe("/hooks/stripe");
  });
});

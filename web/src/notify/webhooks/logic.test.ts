import { describe, expect, it } from "vitest";
import {
  checkUrl,
  countdown,
  curlOf,
  draftOf,
  effectiveFormat,
  etagOf,
  formatBadge,
  headerProblem,
  headersOf,
  healthOf,
  inputOf,
  matchType,
  newRow,
  outcomeLabel,
  parseDurations,
  prettyText,
  rateLabel,
  renameRow,
  spanLabel,
  summaryOf,
  tokenize,
  upsertDelivery,
  validateDraft,
  type Pages,
} from "./logic";
import type { Webhook, WebhookDelivery, WebhookDeliverySummary } from "./types";

const hook = (over: Partial<Webhook> = {}): Webhook => ({
  id: "wh_1",
  projectId: "prj_1",
  name: "CI",
  url: "https://ci.example.com/hook",
  events: ["deployment.*"],
  format: "auto",
  effectiveFormat: "standard",
  paused: false,
  recent: [],
  createdAt: "2026-12-01T00:00:00Z",
  updatedAt: "2026-12-10T10:00:00.123456789Z",
  ...over,
});

const sum = (id: string, over: Partial<WebhookDeliverySummary> = {}): WebhookDeliverySummary => ({
  id,
  webhookId: "wh_1",
  projectId: "prj_1",
  eventType: "deployment.live",
  status: "succeeded",
  attempts: 1,
  createdAt: "2026-12-10T10:00:00Z",
  updatedAt: "2026-12-10T10:00:00Z",
  ...over,
});

describe("effectiveFormat (mirror of core/webhooks/format.go)", () => {
  it.each([
    ["https://hooks.slack.com/services/T/B/x", "slack"],
    ["https://hooks.slack-gov.com/services/T/B/x", "slack"],
    ["https://discord.com/api/webhooks/1/abc", "discord"],
    ["https://ptb.discordapp.com/api/webhooks/1/abc", "discord"],
    ["https://discord.com/channels/1", "standard"],
    ["https://evil.com/hooks.slack.com", "standard"],
    ["https://example.com/hook", "standard"],
    ["not a url", "standard"],
  ])("auto %s → %s", (url, want) => expect(effectiveFormat("auto", url)).toBe(want));
  it("an explicit format wins", () => expect(effectiveFormat("discord", "https://hooks.slack.com/x")).toBe("discord"));
  it("badges", () => {
    expect(formatBadge("auto", "slack")).toBe("auto → Slack");
    expect(formatBadge("standard", "standard")).toBe("Standard");
  });
});

describe("checkUrl", () => {
  it("is quiet while empty and fine for https", () => {
    expect(checkUrl("")).toBeNull();
    expect(checkUrl("https://a.example/x")?.level).toBe("ok");
  });
  it("explains http, private addresses, non-URLs and other schemes", () => {
    expect(checkUrl("http://a.example")?.text).toMatch(/webhooks.allow_http/);
    expect(checkUrl("https://10.0.0.4/x")?.text).toMatch(/outbound.allowed_hosts/);
    expect(checkUrl("https://localhost:3000")?.level).toBe("warn");
    expect(checkUrl("example.com")?.level).toBe("error");
    expect(checkUrl("ftp://a.example")?.level).toBe("error");
  });
});

describe("health", () => {
  const r = (ok: boolean, i: number) => ({ deliveryId: `d${i}`, ok, at: `2026-12-10T10:0${i}:00Z` });
  it("idle without deliveries, healthy, degraded under 90%", () => {
    expect(healthOf(hook(), 20)).toMatchObject({ state: "idle", rate: null });
    expect(healthOf(hook({ recent: [r(true, 1), r(true, 2)], successRate: 1 }), 20).state).toBe("healthy");
    expect(healthOf(hook({ recent: [r(true, 1), r(false, 2)], successRate: 0.5 }), 20).state).toBe("degraded");
  });
  it("paused beats failing beats rate", () => {
    expect(healthOf(hook({ failingSince: "x", successRate: 1, recent: [r(true, 1)] }), 20).state).toBe("failing");
    expect(healthOf(hook({ paused: true, failingSince: "x" }), 20).state).toBe("paused");
  });
  it("keeps the newest dots and computes the rate when the server omits it", () => {
    const h = healthOf(hook({ recent: [r(false, 1), r(true, 2), r(true, 3)] }), 2);
    expect(h.dots.map((d) => d.deliveryId)).toEqual(["d2", "d3"]);
    expect(h.rate).toBeCloseTo(2 / 3);
  });
  it("never rounds a failure up to 100%", () => {
    expect(rateLabel(0.996)).toBe("99%");
    expect(rateLabel(1)).toBe("100%");
    expect(rateLabel(null)).toBe("—");
  });
});

describe("deliveries", () => {
  it("countdown", () => {
    const now = Date.parse("2026-12-10T10:00:00Z");
    expect(countdown(undefined, now)).toBeNull();
    expect(countdown("2026-12-10T10:00:00.500Z", now)).toBe("any moment");
    expect(countdown("2026-12-10T10:00:30Z", now)).toBe("in 30s");
    expect(countdown("2026-12-10T10:02:05Z", now)).toBe("in 2m 05s");
    expect(countdown("2026-12-10T13:04:00Z", now)).toBe("in 3h 04m");
  });
  it("outcome", () => {
    expect(outcomeLabel({ attempts: 0, status: "pending" })).toBe("queued");
    expect(outcomeLabel({ attempts: 1, status: "succeeded", statusCode: 200, durationMs: 84 })).toBe("200 · 84ms");
    expect(outcomeLabel({ attempts: 2, status: "retrying", durationMs: 15000 })).toBe("no answer · 15.0s");
  });
  it("matchType is notify.Match", () => {
    expect(matchType("*", "a.b")).toBe(true);
    expect(matchType("deployment.*", "deployment.live")).toBe(true);
    expect(matchType("deployment.*", "deploymentx.live")).toBe(false);
    expect(matchType("deployment.live", "deployment.live")).toBe(true);
  });
  it("summaryOf takes the last attempt", () => {
    const d: WebhookDelivery = {
      ...sum("m1"),
      format: "standard",
      body: {},
      attempts: [
        { n: 1, at: "x", durationMs: 10, url: "u", requestHeaders: {}, ok: false, statusCode: 500, error: "e1" },
        { n: 2, at: "y", durationMs: 20, url: "u", requestHeaders: {}, ok: true, statusCode: 200 },
      ],
    } as WebhookDelivery;
    expect(summaryOf(d)).toMatchObject({ attempts: 2, statusCode: 200, durationMs: 20, error: undefined });
  });
});

describe("upsertDelivery", () => {
  const pages = (...ids: string[]): Pages => ({ pages: [{ items: ids.map((id, i) => sum(id, { createdAt: `2026-12-10T10:0${9 - i}:00Z` })) }], pageParams: [undefined] });
  it("puts new matching ones on top", () => {
    const out = upsertDelivery(pages("a", "b"), sum("n", { createdAt: "2026-12-10T11:00:00Z" }), {});
    expect(out!.pages[0]!.items.map((x) => x.id)).toEqual(["n", "a", "b"]);
  });
  it("ignores ones that don't match the filter or the webhook", () => {
    expect(upsertDelivery(pages("a"), sum("n", { status: "failed" }), { status: "succeeded" })!.pages[0]!.items).toHaveLength(1);
    expect(upsertDelivery(pages("a"), sum("n", { webhookId: "wh_2" }), {}, "wh_1")!.pages[0]!.items).toHaveLength(1);
    expect(upsertDelivery(pages("a"), sum("n", { eventType: "alert.firing" }), { eventType: "deployment.*" })!.pages[0]!.items).toHaveLength(1);
  });
  it("updates in place, and drops a row that stops matching", () => {
    const p = pages("a", "b");
    const upd = upsertDelivery(p, sum("b", { status: "failed", updatedAt: "2026-12-10T12:00:00Z" }), {});
    expect(upd!.pages[0]!.items.map((x) => [x.id, x.status])).toEqual([
      ["a", "succeeded"],
      ["b", "failed"],
    ]);
    const gone = upsertDelivery(p, sum("b", { status: "failed", updatedAt: "2026-12-10T12:00:00Z" }), { status: "succeeded" });
    expect(gone!.pages[0]!.items.map((x) => x.id)).toEqual(["a"]);
  });
  it("never overwrites with an older update", () => {
    const p = { pages: [{ items: [sum("a", { status: "failed", updatedAt: "2026-12-10T12:00:00Z" })] }], pageParams: [undefined] };
    expect(upsertDelivery(p, sum("a", { status: "retrying", updatedAt: "2026-12-10T11:00:00Z" }), {})!.pages[0]!.items[0]!.status).toBe("failed");
  });
  it("leaves unloaded caches alone", () => expect(upsertDelivery(undefined, sum("a"), {})).toBeUndefined());
});

describe("editor", () => {
  it("headers: stored rows may stay empty, new ones need a value", () => {
    const stored = newRow("Authorization", true);
    expect(headerProblem([stored], 20)).toBeNull();
    expect(headersOf([stored])).toEqual({ Authorization: "" });
    expect(headerProblem([newRow("X-Token")], 20)).toMatch(/Give X-Token a value/);
  });
  it("renaming a stored header needs a value again; renaming it back keeps it", () => {
    const r = newRow("Authorization", true);
    expect(renameRow(r, "X-Auth").stored).toBe(false);
    expect(renameRow(renameRow(r, "X-Auth"), "Authorization").stored).toBe(true);
  });
  it("headers: reserved, invalid, duplicate, too many, line breaks", () => {
    const row = (name: string, value = "v") => ({ ...newRow(name), value });
    expect(headerProblem([row("webhook-signature")], 20)).toMatch(/set by Kild/);
    expect(headerProblem([row("Bad Name")], 20)).toMatch(/isn't a valid header name/);
    expect(headerProblem([row("X-A"), row("x-a")], 20)).toMatch(/twice/);
    expect(headerProblem([row("X-A"), row("X-B")], 1)).toMatch(/At most 1/);
    expect(headerProblem([row("X-A", "a\nb")], 20)).toMatch(/line break/);
    expect(headerProblem([row("", "")], 20)).toBeNull();
  });
  it("validates the draft", () => {
    const e = validateDraft({ ...draftOf(), url: "nope" }, 20);
    expect(Object.keys(e).sort()).toEqual(["events", "name", "url"]);
  });
  it("sends only what changed on edit", () => {
    const w = hook({ headerNames: ["Authorization"], environments: ["env_1"] });
    const d = draftOf(w);
    expect(inputOf(d, w)).toEqual({});
    expect(inputOf({ ...d, name: " CI 2 " }, w)).toEqual({ name: "CI 2" });
    expect(inputOf({ ...d, events: ["*"] }, w)).toEqual({ events: ["*"] });
    const withValue = { ...d, headers: [{ ...d.headers[0]!, value: "Bearer x" }] };
    expect(inputOf(withValue, w)).toEqual({ headers: { Authorization: "Bearer x" } });
    expect(inputOf({ ...d, headers: [] }, w)).toEqual({ headers: {} });
  });
  it("sends everything on create", () => {
    expect(inputOf({ ...draftOf(), name: "A", url: "https://x.example", events: ["*"] })).toMatchObject({ name: "A", url: "https://x.example", events: ["*"], format: "auto", headers: {} });
  });
  it("etag is the server's versionTag (unix millis)", () => {
    expect(etagOf({ updatedAt: "2026-12-10T10:00:00.123456789Z" })).toBe(`"t${Date.parse("2026-12-10T10:00:00.123Z")}"`);
    expect(etagOf({ updatedAt: "garbage" })).toBeUndefined();
  });
});

describe("presets", () => {
  it("parses Go durations and skips junk", () => {
    expect(parseDurations("1h, 90m, 1h30m, junk, , 0s, 7d")).toEqual([3_600_000, 5_400_000, 5_400_000]);
  });
  it("labels", () => {
    expect(spanLabel(3_600_000)).toBe("1 hour");
    expect(spanLabel(86_400_000)).toBe("24 hours");
    expect(spanLabel(7 * 86_400_000)).toBe("7 days");
    expect(spanLabel(30 * 60_000)).toBe("30 minutes");
  });
});

describe("curl and bodies", () => {
  it("builds a replayable, shell-safe command", () => {
    const c = curlOf({ body: { msg: "it's" } }, { url: "https://x.example/h", requestHeaders: { "webhook-id": "msg_1", "Content-Length": "9", Authorization: "••••" } });
    expect(c).toContain(`curl -i -X POST 'https://x.example/h'`);
    expect(c).toContain(`-H 'webhook-id: msg_1'`);
    expect(c).not.toContain("Content-Length");
    expect(c).toContain(`--data-raw '{"msg":"it'\\''s"}'`);
  });
  it("pretty-prints JSON responses and leaves the rest", () => {
    expect(prettyText('{"a":1}')).toEqual({ text: '{\n  "a": 1\n}', json: true });
    expect(prettyText("OK")).toEqual({ text: "OK", json: false });
    expect(prettyText("{broken")).toEqual({ text: "{broken", json: false });
    expect(prettyText(undefined)).toEqual({ text: "", json: false });
  });
});

describe("tokenize", () => {
  it("colours keys, strings, numbers, literals and keeps every character", () => {
    const src = '{\n  "a": "x\\"y",\n  "n": -1.5e3,\n  "t": true,\n  "z": null\n}';
    const toks = tokenize(src);
    expect(toks.map((t) => t.v).join("")).toBe(src);
    expect(toks.filter((t) => t.t === "key").map((t) => t.v)).toEqual(['"a"', '"n"', '"t"', '"z"']);
    expect(toks.find((t) => t.t === "str")?.v).toBe('"x\\"y"');
    expect(toks.find((t) => t.t === "num")?.v).toBe("-1.5e3");
    expect(toks.some((t) => t.t === "bool")).toBe(true);
    expect(toks.some((t) => t.t === "null")).toBe(true);
  });
  it("never throws on non-JSON", () => expect(tokenize("<html>").map((t) => t.v).join("")).toBe("<html>"));
});

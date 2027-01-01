import { describe, expect, it } from "vitest";
import {
  curlOf,
  draftOf,
  inputOf,
  newRow,
  renameRow,
  upsertDelivery
} from "./logic";
import type { Webhook, WebhookDeliverySummary } from "./types";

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

describe("upsertDelivery", () => {
  it("never overwrites with an older update", () => {
    const p = { pages: [{ items: [sum("a", { status: "failed", updatedAt: "2026-12-10T12:00:00Z" })] }], pageParams: [undefined] };
    expect(upsertDelivery(p, sum("a", { status: "retrying", updatedAt: "2026-12-10T11:00:00Z" }), {})!.pages[0]!.items[0]!.status).toBe("failed");
  });
});

describe("editor", () => {
  it("renaming a stored header needs a value again; renaming it back keeps it", () => {
    const r = newRow("Authorization", true);
    expect(renameRow(r, "X-Auth").stored).toBe(false);
    expect(renameRow(renameRow(r, "X-Auth"), "Authorization").stored).toBe(true);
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
});

describe("curl and bodies", () => {
  it("builds a replayable, shell-safe command", () => {
    const c = curlOf({ body: { msg: "it's" } }, { url: "https://x.example/h", requestHeaders: { "webhook-id": "msg_1", "Content-Length": "9", Authorization: "••••" } });
    expect(c).toContain(`curl -i -X POST 'https://x.example/h'`);
    expect(c).toContain(`-H 'webhook-id: msg_1'`);
    expect(c).not.toContain("Content-Length");
    expect(c).toContain(`--data-raw '{"msg":"it'\\''s"}'`);
  });
});

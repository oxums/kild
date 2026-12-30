import { QueryClient } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { mockServer, startMock, stopMock } from "@/mock/index";
import { loadResolved } from "@/settings/store";
import { ApiError } from "@/api/api";
import { setWebhooksApi } from "./api";
import { applyWebhookEvent } from "./live";
import { createMockWebhooks } from "./mock";
import { endpointMenu } from "./menus";
import { createWebhook, wk } from "./queries";
import { getHookUi, setHookUi } from "./store";
import type { Webhook } from "./types";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  loadResolved([set("ui.mock.latency_min", 0), set("ui.mock.latency_max", 0), set("ui.mock.component_crash_every", 0)]);
  startMock();
});
afterEach(() => stopMock());

function setup() {
  const server = mockServer()!;
  const events: Event[] = [];
  const publish = server.publish.bind(server);
  vi.spyOn(server, "publish").mockImplementation((...a) => {
    const ev = publish(...a);
    events.push(ev);
    return ev;
  });
  const api = createMockWebhooks(server, { generate: false });
  const projectId = server.state.projects[0]!.id;
  return { server, api, projectId, events };
}

describe("mock webhooks backend", () => {
  it("creates a webhook, returns its secret once and announces it live", async () => {
    const { api, projectId, events } = setup();
    const { webhook, secret } = await api.create(projectId, { name: "Bridge", url: "https://hooks.slack.com/services/T/B/x", events: ["deployment.*"] });
    expect(secret).toMatch(/^whsec_/);
    expect(webhook.effectiveFormat).toBe("slack");
    expect(JSON.stringify(webhook)).not.toContain(secret);
    expect(events.some((e) => e.kind === "webhook.endpoint.updated" && e.topic === `project.${projectId}`)).toBe(true);
  });

  it("refuses bad input with field errors, and delete without the name (428)", async () => {
    const { api, projectId } = setup();
    await expect(api.create(projectId, { name: "", url: "ftp://x", events: [] })).rejects.toMatchObject({ status: 422 });
    const [w] = await api.list(projectId);
    const err = await api.remove(w!.id, "wrong").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(428);
    await api.remove(w!.id, w!.name);
    expect((await api.list(projectId)).some((x) => x.id === w!.id)).toBe(false);
  });

  it("answers 412 to a stale If-Match", async () => {
    const { api, projectId } = setup();
    const [w] = await api.list(projectId);
    await expect(api.update(w!.id, { name: "New" }, `"t1"`)).rejects.toMatchObject({ status: 412 });
  });

  it("tests synchronously and the live events land in the caches", async () => {
    const { api, projectId, events } = setup();
    const qc = new QueryClient();
    const list = await api.list(projectId);
    qc.setQueryData(wk.list(projectId), list);
    qc.setQueryData(wk.deliveries(projectId, "", {}), { pages: [{ items: [] }], pageParams: [undefined] });
    const failing = list.find((w) => w.url.includes("fail"))!;
    const d = await api.test(failing.id);
    expect(d.test).toBe(true);
    expect(d.attempts.at(-1)).toMatchObject({ ok: false, statusCode: 503 });
    expect(d.attempts.at(-1)!.error).toMatch(/503/);
    for (const ev of events) applyWebhookEvent(qc, projectId, ev);
    const log = qc.getQueryData<{ pages: { items: { id: string; status: string }[] }[] }>(wk.deliveries(projectId, "", {}));
    expect(log!.pages[0]!.items.find((x) => x.id === d.id)?.status).toBe("failed");
  });

  it("deleted endpoints leave the cached list live", async () => {
    const { api, projectId, events } = setup();
    const qc = new QueryClient();
    const list = await api.list(projectId);
    qc.setQueryData(wk.list(projectId), list);
    await api.remove(list[0]!.id, list[0]!.name);
    for (const ev of events) applyWebhookEvent(qc, projectId, ev);
    expect(qc.getQueryData<Webhook[]>(wk.list(projectId))!.map((w) => w.id)).not.toContain(list[0]!.id);
  });

  it("pages and filters the log like the server", async () => {
    const { api, projectId } = setup();
    const first = await api.deliveries({ projectId }, { limit: 10 });
    expect(first.items).toHaveLength(10);
    expect(first.next).toBeTruthy();
    const second = await api.deliveries({ projectId }, { limit: 10, after: first.next });
    expect(second.items[0]!.id).not.toBe(first.items[0]!.id);
    const failed = await api.deliveries({ projectId }, { status: "failed", limit: 500 });
    expect(failed.items.every((x) => x.status === "failed")).toBe(true);
    const alerts = await api.deliveries({ projectId }, { eventType: "alert.*", limit: 500 });
    expect(alerts.items.every((x) => x.eventType.startsWith("alert."))).toBe(true);
  });

  it("rotation keeps the previous secret signing", async () => {
    const { api, projectId } = setup();
    const [w] = await api.list(projectId);
    const before = await api.revealSecret(w!.id);
    const { webhook, secret } = await api.rotateSecret(w!.id);
    expect(secret).not.toBe(before.secret);
    expect(webhook.prevSecretUntil).toBeTruthy();
    const after = await api.revealSecret(w!.id);
    expect(after).toMatchObject({ secret, previous: before.secret });
  });

  it("shows no signing secret to somebody who adds a Slack or Discord webhook", async () => {
    const { api, projectId } = setup();
    setWebhooksApi(api);
    const qc = new QueryClient();
    const secrets = (w: Webhook) => endpointMenu(qc, w).filter((e) => e.kind === "item" && /secret/.test(e.label)).length;
    for (const url of ["https://discord.com/api/webhooks/1/a", "https://hooks.slack.com/services/T/B/x"]) {
      const w = await createWebhook(qc, projectId, { name: "Chat", url, events: ["*"] });
      expect(getHookUi().secret).toBeNull();
      expect(secrets(w)).toBe(0);
    }
    const own = await createWebhook(qc, projectId, { name: "Own", url: "https://ci.example.com/hook", events: ["*"] });
    expect(getHookUi().secret?.webhookId).toBe(own.id);
    expect(secrets(own)).toBe(2);
    setHookUi({ secret: null });
    setWebhooksApi(null);
  });
});

import { QueryClient } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { createMockDashboards } from "@/dashboards/mock";
import { dk } from "@/dashboards/queries";
import type { Dashboard } from "@/dashboards/types";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { mockServer, startMock, stopMock } from "@/mock/index";
import { loadResolved } from "@/settings/store";
import { createMockTelemetry } from "@/traces/mock";
import { applyObsEvent } from "./live";
import { blank } from "./logic";
import { createMockMonitors } from "./mock";
import { mk } from "./queries";
import type { Monitor } from "./types";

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
  const projectId = server.state.projects[0]!.id;
  return { server, projectId, events };
}

describe("mock telemetry", () => {
  it("finds traces, opens one and links its logs", async () => {
    const { server, projectId } = setup();
    const t = createMockTelemetry(server, { latency: 0 });
    const list = await t.traces(projectId, { start: Date.now() - 864e5, limit: 20 });
    expect(list.length).toBeGreaterThan(0);
    const errs = await t.traces(projectId, { start: Date.now() - 864e5, errors: true });
    expect(errs.every((x) => x.error)).toBe(true);
    const trace = await t.trace(projectId, list[0]!.traceId);
    expect(trace.spans.length).toBe(list[0]!.spans);
    const logs = await t.logs(projectId, { traceId: list[0]!.traceId });
    expect(logs.items.every((l) => l.traceId === list[0]!.traceId)).toBe(true);
    await expect(t.trace(projectId, "nothex")).rejects.toMatchObject({ status: 400 });
    await expect(t.trace(projectId, "0".repeat(32))).rejects.toMatchObject({ status: 404 });
  });
  it("answers metric queries grouped by a label and refuses ones without a name", async () => {
    const { server, projectId } = setup();
    const t = createMockTelemetry(server, { latency: 0 });
    const s = await t.metrics(projectId, { q: "cpu", groupBy: "service", aggregate: "sum" });
    expect(s.length).toBeGreaterThan(0);
    expect(s.every((x) => x.labels && "service" in x.labels)).toBe(true);
    await expect(t.metrics(projectId, { q: "service=x" })).rejects.toBeInstanceOf(ApiError);
  });
});

describe("mock monitors", () => {
  it("seeds monitors firing first and serves the alerts feed", async () => {
    const { server, projectId } = setup();
    const api = createMockMonitors(server, { latency: 0 });
    const list = await api.list(projectId);
    expect(list[0]!.state?.state).toBe("firing");
    const feed = await api.alerts(projectId, {});
    expect(feed.active.some((m) => m.state?.state === "firing")).toBe(true);
    expect(feed.history.length).toBeGreaterThan(0);
  });
  it("creates, tests, acks, silences and deletes with typed confirmation, announcing changes", async () => {
    const { server, projectId, events } = setup();
    const api = createMockMonitors(server, { latency: 0 });
    const m = await api.create(projectId, { ...blank("logs"), name: "Errors", threshold: 0 });
    expect(events.at(-1)?.kind).toBe("monitor.created");
    const r = await api.test(projectId, { ...blank("uptime"), name: "x", url: "https://down.example" });
    expect(r.breach).toBe(true);
    await expect(api.create(projectId, { ...blank("metric"), name: "bad", query: "service=x" })).rejects.toMatchObject({ status: 422 });
    const firing = (await api.list(projectId)).find((x) => x.state?.state === "firing")!;
    const st = await api.ack(projectId, firing.id, true);
    expect(st.ackBy).toBeTruthy();
    expect(events.at(-1)?.kind).toBe("monitor.state");
    const s2 = await api.silence(projectId, firing.id, { durationSeconds: 3600 });
    expect(Date.parse(s2.silencedUntil!)).toBeGreaterThan(Date.now());
    const h = await api.history(projectId, firing.id, {});
    expect(h.items[0]!.kind).toBe("silence");
    await expect(api.remove(projectId, m.id, "nope")).rejects.toMatchObject({ status: 428 });
    await api.remove(projectId, m.id, "Errors");
    expect(events.at(-1)?.kind).toBe("monitor.deleted");
    const ok = (await api.list(projectId)).find((x) => x.state?.state === "ok")!;
    await expect(api.ack(projectId, ok.id, true)).rejects.toMatchObject({ status: 409 });
  });
});

describe("mock dashboards", () => {
  it("lists built-ins first, refuses writes to them, and keeps custom ones", async () => {
    const { server, projectId, events } = setup();
    const api = createMockDashboards(server, { latency: 0 });
    const list = await api.list(projectId);
    expect(list[0]!.id).toBe("builtin-project");
    expect(list.slice(1).every((d) => d.builtin)).toBe(true);
    await expect(api.update(projectId, "builtin-project", { name: "x", shared: true, panels: [] })).rejects.toMatchObject({ status: 409, code: "builtin" });
    const copy = await api.duplicate(projectId, "builtin-project", { shared: true });
    expect(copy.name).toBe("Project overview copy");
    expect(copy.panels.length).toBe(7);
    expect(events.at(-1)?.kind).toBe("dashboard.created");
    await expect(api.update(projectId, copy.id, { ...copy, panels: [{ ...copy.panels[0]!, x: 10, w: 6 }] })).rejects.toMatchObject({ status: 422 });
    await expect(api.remove(projectId, copy.id, "wrong")).rejects.toMatchObject({ status: 428 });
    await api.remove(projectId, copy.id, copy.name);
    expect((await api.list(projectId)).some((d) => d.id === copy.id)).toBe(false);
  });
});

describe("live events", () => {
  it("patches monitor and dashboard caches", async () => {
    const { server, projectId, events } = setup();
    const qc = new QueryClient();
    const mons = createMockMonitors(server, { latency: 0 });
    qc.setQueryData(mk.list(projectId), await mons.list(projectId));
    const created = await mons.create(projectId, { ...blank("uptime"), name: "Site", url: "https://example.com" });
    expect(applyObsEvent(qc, projectId, events.at(-1)!)).toBe(true);
    expect(qc.getQueryData<Monitor[]>(mk.list(projectId))!.some((m) => m.id === created.id)).toBe(true);
    await mons.remove(projectId, created.id, "Site");
    applyObsEvent(qc, projectId, events.at(-1)!);
    expect(qc.getQueryData<Monitor[]>(mk.list(projectId))!.some((m) => m.id === created.id)).toBe(false);

    const dashes = createMockDashboards(server, { latency: 0 });
    qc.setQueryData(dk.list(projectId), await dashes.list(projectId));
    const d = await dashes.create(projectId, { name: "Mine", shared: true, panels: [] });
    applyObsEvent(qc, projectId, events.at(-1)!);
    expect(qc.getQueryData<Dashboard[]>(dk.list(projectId))!.at(-1)!.id).toBe(d.id);
  });
});

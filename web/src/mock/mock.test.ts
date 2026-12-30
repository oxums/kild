/* oxlint-disable no-underscore-dangle -- window.__kildMock is the documented dev hook */
import { QueryClient } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { LiveClient } from "@/live/client";
import { connectLiveToQueries } from "@/live/sync";
import { getSetting, loadResolved } from "@/settings/store";
import { mockServer, startMock, stopMock } from "./index";

const set = (key: string, value: unknown) => ({ key, value, source: "override" as const, ref: { scope: "user" as const } });

beforeEach(() => {
  sessionStorage.clear();
  vi.useFakeTimers();
  loadResolved([
    set("ui.mock.latency_min", 0),
    set("ui.mock.latency_max", 0),
    set("ui.mock.deploy_failure_rate", 0),
    set("ui.mock.component_crash_every", 0),
    set("ui.live.flush", "100ms"),
  ]);
});

afterEach(() => {
  stopMock();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("mock backend", () => {
  it("sends an image from the machine that built it to the server, and from there to where it runs", async () => {
    // Layer sizes are random: a tiny image comes down in one tick and never says "downloading".
    vi.spyOn(Math, "random").mockReturnValue(0.5);
    startMock();
    const server = mockServer()!;
    server.runsOn = () => "ampere-1"; // as src/nodes/mock.ts says it
    const web = () => server.state.deployments.find((d) => d.id === "dep_web_6")!;
    expect(web()).toMatchObject({ state: "building", builtOn: { name: "forge" } });
    const seen = new Set<string>();
    for (let i = 0; i < 600 && web().state !== "active"; i++) {
      await vi.advanceTimersByTimeAsync(200);
      const p = server.pulls.get("dep_web_6");
      if (p) seen.add(`${p.to} ${p.phase}`);
    }
    expect(web().state).toBe("active");
    expect([...seen]).toEqual(["the server downloading", "the server done", "ampere-1 resolving", "ampere-1 downloading", "ampere-1 extracting", "ampere-1 done"]);
  });

  it("speaks the live protocol: Hello, Ack, metric backfill, then live env events", async () => {
    const { api, socketFactory } = startMock();
    const client = new LiveClient(socketFactory);
    const qc = new QueryClient();
    const off = connectLiveToQueries(client, qc);
    client.start();
    await vi.advanceTimersByTimeAsync(100);
    expect(client.status).toBe("open");

    const p = qc.fetchQuery({ queryKey: qk.env("env_prod"), queryFn: () => api.environmentView("env_prod") });
    await vi.advanceTimersByTimeAsync(10);
    const v0 = await p;
    expect(v0.resources.map((r) => r.name)).toEqual(["Redis", "Web app", "Media", "build-box", "Staging box of the old shop", "runner", "lab"]);

    const metrics: number[] = [];
    client.on("env.env_prod.metrics", () => metrics.push(1));
    client.subscribe(["env.env_prod", "env.env_prod.metrics", "env.nope"], v0.seq);
    await vi.advanceTimersByTimeAsync(50);
    expect([...client.denied]).toEqual(["env.nope"]);
    // one sparkline window of history in one batch
    expect(metrics.length).toBeGreaterThanOrEqual(Math.ceil(getSetting("ui.canvas.sparkline_window") / getSetting("ui.mock.tick")));

    const staged = api.stageUpdate("env_prod", "res_web", { name: "Frontend", variables: { PORT: "8080" } });
    await vi.advanceTimersByTimeAsync(200);
    const cs = await staged;
    expect(cs.changes.map((c) => c.summary)).toEqual(["Rename “Web app” to “Frontend”", "Change PORT on Web app"]);
    const v1 = qc.getQueryData<EnvironmentView>(qk.env("env_prod"))!;
    expect(v1.resources.find((r) => r.id === "res_web")!.name).toBe("Frontend");
    expect(v1.changeset?.changes).toHaveLength(2);
    expect(v1.seq).toBeGreaterThan(v0.seq);

    // Apply & deploy: the new deployment walks to active and the node follows.
    const applied = api.applyChangeset("env_prod", { deploy: true });
    await vi.advanceTimersByTimeAsync(400);
    const { deployments } = await applied;
    expect(deployments).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(20_000);
    const v2 = qc.getQueryData<EnvironmentView>(qk.env("env_prod"))!;
    expect(v2.changeset).toBeNull();
    expect(v2.environment.headRevision).toBe(13);
    expect(v2.resources.find((r) => r.id === "res_web")!.status).toMatchObject({ state: "active", deploymentId: deployments[0]!.id });

    off();
    client.stop();
  });

  it("resumes after a drop and resyncs when the gap is too old", async () => {
    const { api, socketFactory } = startMock();
    const client = new LiveClient(socketFactory, { random: () => 0 });
    const resync = vi.fn();
    client.setResyncHandler(resync);
    client.start();
    client.subscribe("env.env_prod", 1000);
    await vi.advanceTimersByTimeAsync(100);

    window.__kildMock!.drop();
    await vi.advanceTimersByTimeAsync(10);
    expect(client.status).toBe("reconnecting");
    void api.stageUpdate("env_prod", "res_redis", { name: "Cache" }); // happens while disconnected
    await vi.advanceTimersByTimeAsync(200);
    expect(client.status).toBe("open");
    expect(client.lastSeq("env.env_prod")).toBeGreaterThan(1000); // replayed from the log
    expect(resync).not.toHaveBeenCalled();

    window.__kildMock!.resync();
    await vi.advanceTimersByTimeAsync(200);
    expect(resync).toHaveBeenCalledWith(["env.env_prod"], expect.any(Number));
    client.stop();
  });

  it("guards sign-in and setup like the server", async () => {
    const { api } = startMock();
    const go = async <T>(p: Promise<T>) => {
      const r = p.then(
        (v) => ({ ok: true as const, v }),
        (e: unknown) => ({ ok: false as const, e }),
      );
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    expect((await go(api.session())).ok).toBe(true);
    await go(api.signOut());
    expect(await go(api.session())).toEqual({ ok: true, v: null });
    expect((await go(api.projects())).ok).toBe(false);
    expect((await go(api.signIn("ada@example.com", "abc"))).ok).toBe(false);
    expect((await go(api.signIn("ada@example.com", "abcd"))).ok).toBe(true);
    expect((await go(api.setup({ token: "wrong", name: "A", email: "a@b.co", password: "abcd" }))).ok).toBe(false);
  });

  it("derives automatic hostnames, sends draft authors and flags a restart like the server", async () => {
    const { api } = startMock();
    const run = async <T,>(p: Promise<T>) => {
      const r = p.then((v) => v);
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    let v = await run(api.environmentView("env_prod"));
    expect(v.resources.find((r) => r.id === "res_web")).toMatchObject({ hostname: "web-app", hostnameAuto: true });
    expect(v.otherDrafts?.[0]?.author).toMatchObject({ name: "Grace Hopper", initials: "GH" });
    // A rename moves an automatic hostname; a new service with the same name steps aside with -2.
    await run(api.stageUpdate("env_prod", "res_web", { name: "Shop" }));
    await run(api.stageCreate({ environmentId: "env_prod", kind: "service", name: "shop!", icon: { kind: "lucide", value: "Box", color: "#ff6b6b" }, position: { x: 0, y: 0 } }));
    v = await run(api.environmentView("env_prod"));
    expect(v.resources.find((r) => r.id === "res_web")).toMatchObject({ hostname: "shop", internalHost: "shop.internal" });
    expect(v.resources.find((r) => r.name === "shop!")).toMatchObject({ hostname: "shop-2", hostnameAuto: true, icon: { color: "#ff6b6b" } });
    expect(v.changeset?.author?.name).toBe("Ada Lovelace");
    // An explicit hostname, then back to auto with "".
    await run(api.stageUpdate("env_prod", "res_web", { hostname: "storefront" }));
    v = await run(api.environmentView("env_prod"));
    expect(v.resources.find((r) => r.id === "res_web")!.hostnameAuto).toBeUndefined();
    await run(api.stageUpdate("env_prod", "res_web", { hostname: "" }));
    v = await run(api.environmentView("env_prod"));
    expect(v.resources.find((r) => r.id === "res_web")).toMatchObject({ hostname: "shop", hostnameAuto: true });
    // Restart: still "active", flagged.
    await run(api.restart("res_redis"));
    v = await run(api.environmentView("env_prod"));
    expect(v.resources.find((r) => r.id === "res_redis")!.status).toMatchObject({ state: "active", restarting: true, message: "Restarting" });
    await vi.advanceTimersByTimeAsync(3000);
    v = await run(api.environmentView("env_prod"));
    expect(v.resources.find((r) => r.id === "res_redis")!.status?.restarting).toBeUndefined();
  });

  it("applies changes that need nothing at once and restarts for restart-level ones, like the server (D74)", async () => {
    const { api } = startMock();
    const run = async <T,>(p: Promise<T>) => {
      const r = p.then((v) => v);
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    const before = await run(api.environmentView("env_prod"));
    expect(before.instantApply).toBe(true);
    // The icon applies at once (a revision of its own); the CPU limit stays staged as a restart.
    const cs = await run(api.stageUpdate("env_prod", "res_web", { icon: { kind: "lucide", value: "rocket" }, config: { cpuLimit: 1 } }));
    expect(cs.changes.map((c) => [c.path, c.impact])).toEqual([["config.cpuLimit", "restart"]]);
    expect(cs.impact).toBe("restart");
    const v = await run(api.environmentView("env_prod"));
    expect(v.environment.headRevision).toBe(before.environment.headRevision + 1);
    expect(v.resources.find((r) => r.id === "res_web")!.icon).toEqual({ kind: "lucide", value: "rocket" });
    expect(v.changeset?.impact).toBe("restart");
  });

  it("derives wires from variables and traffic, and guards volumes like the server (D42, D46)", async () => {
    const { api } = startMock();
    const run = async <T,>(p: Promise<T>) => {
      const r = p.then((v) => v, (e: unknown) => Promise.reject(e));
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    const fails = async (p: Promise<unknown>) => {
      const r = p.then(() => undefined, (e: { code?: string; title?: string }) => e.code ?? e.title);
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    let v = await run(api.environmentView("env_staging"));
    const wire = (a: string, b: string) => v.wires.find((w) => w.a === a && w.b === b);
    expect(wire("res_api", "res_pg")).toMatchObject({ sources: ["vars"], refs: [{ from: "res_api", key: "DATABASE_URL" }] });
    // The worker reaches the API by its literal address: a traffic-only wire.
    expect(wire("res_api", "res_worker")).toMatchObject({ sources: ["traffic"] });
    expect(v.limits).toEqual({ serviceVolumes: 3, sharedQuota: true });
    // Attached volumes are tabs, not cards; the free one is a card.
    expect(v.resources.some((r) => r.id === "vol_pg")).toBe(false);
    expect(v.resources.find((r) => r.id === "vol_uploads")?.sizeBytes).toBe(5 * 1024 ** 3);

    await run(api.stageUpdate("env_staging", "res_api", { volumes: [{ volume: "vol_uploads", mountPath: "/srv/uploads/" }] }));
    v = await run(api.environmentView("env_staging"));
    expect(v.resources.find((r) => r.id === "res_api")?.volumes).toMatchObject([{ id: "vol_uploads", mountPath: "/srv/uploads" }]);
    expect(v.resources.some((r) => r.id === "vol_uploads")).toBe(false);

    expect(await fails(api.stageUpdate("env_staging", "res_worker", { volumes: [{ volume: "vol_uploads", mountPath: "/data" }] }))).toBe("volume_attached");
    const mk = async (name: string) => (await run(api.stageCreate({ environmentId: "env_staging", kind: "volume", name, icon: { kind: "lucide", value: "hard-drive" }, position: { x: 0, y: 0 } }))).changes.at(-1)!.resourceId;
    const [a, b, c] = [await mk("a"), await mk("b"), await mk("c")];
    expect(await fails(api.stageUpdate("env_staging", "res_worker", { volumes: [{ volume: a, mountPath: "/x" }, { volume: b, mountPath: "/x/" }] }))).toBe("mount_path_taken");
    const four = [a, b, c, "vol_pg"].map((volume, i) => ({ volume, mountPath: `/m${i}` }));
    expect(await fails(api.stageUpdate("env_staging", "res_worker", { volumes: four }))).toBe("volume_limit");
    expect(await fails(api.stageUpdate("env_staging", "vol_uploads", { config: { sizeBytes: 1024 ** 3 } }))).toBe("volume_shrink");

    // Deleting a volume detaches it in the same draft.
    await run(api.stageDelete("env_staging", "vol_uploads"));
    v = await run(api.environmentView("env_staging"));
    expect(v.resources.find((r) => r.id === "res_api")?.volumes).toEqual([]);
  });

  it("refuses deleting a resource others wait for, unless removeDependencies (has_dependents)", async () => {
    const { api } = startMock();
    const run = async <T,>(p: Promise<T>) => {
      const r = p.then((v) => v, (e: unknown) => Promise.reject(e));
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    const fails = async (p: Promise<unknown>) => {
      const r = p.then(() => undefined, (e: { code?: string }) => e.code);
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    await run(api.stageUpdate("env_staging", "res_worker", { dependsOn: [{ service: "res_api", condition: "healthy" }] }));
    expect(await fails(api.stageDelete("env_staging", "res_api"))).toBe("has_dependents");
    await run(api.stageDelete("env_staging", "res_api", { removeDependencies: true }));
    const v = await run(api.environmentView("env_staging"));
    expect(v.resources.find((r) => r.id === "res_worker")?.dependsOn).toEqual([]);
  });

  it("shares a size group's max between volumes and guards it (D48)", async () => {
    const { api } = startMock();
    const run = async <T,>(p: Promise<T>) => {
      const r = p.then((v) => v, (e: unknown) => Promise.reject(e));
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    const fails = async (p: Promise<unknown>) => {
      const r = p.then(() => undefined, (e: { code?: string; title?: string }) => e.code ?? e.title);
      await vi.advanceTimersByTimeAsync(10);
      return r;
    };
    const G = 1024 ** 3;
    // vol_pg (attached to Postgres) uses 1.4 GB.
    await run(api.stageGroup("env_staging", { name: "tiny", maxBytes: G }));
    expect(await fails(api.stageGroup("env_staging", { name: "TINY", maxBytes: G }))).toBe("group_name_taken");
    const tiny = (await run(api.environmentView("env_staging"))).sizeGroups!.find((g) => g.name === "tiny")!;
    expect(await fails(api.stageUpdate("env_staging", "vol_pg", { volumeGroup: tiny.id }))).toBe("group_full");
    await run(api.stageGroup("env_staging", { id: tiny.id, maxBytes: 20 * G }));
    await run(api.stageUpdate("env_staging", "vol_pg", { volumeGroup: tiny.id }));
    let v = await run(api.environmentView("env_staging"));
    const pg = v.resources.flatMap((r) => r.volumes).find((x) => x.id === "vol_pg");
    expect(pg).toMatchObject({ sizeGroup: tiny.id, sizeBytes: 0 });
    expect(v.sizeGroups?.find((g) => g.id === tiny.id)).toMatchObject({ volumes: ["vol_pg"], usedBytes: pg!.usedBytes });
    // Its max can't go below what its volumes use; deleting it while it has volumes needs confirm.
    expect(await fails(api.stageGroup("env_staging", { id: tiny.id, maxBytes: G }))).toBe("group_too_small");
    expect(await fails(api.stageGroup("env_staging", { id: tiny.id, delete: true }))).toBe("group_has_volumes");
    // Leaving with a size: it must hold the data; without one it keeps the group's max.
    expect(await fails(api.stageUpdate("env_staging", "vol_pg", { volumeGroup: "", config: { sizeBytes: 1 } }))).toBe("volume_too_small");
    await run(api.stageUpdate("env_staging", "vol_pg", { volumeGroup: "", config: { sizeBytes: 5 * G } }));
    await run(api.stageGroup("env_staging", { id: tiny.id, delete: true }));
    v = await run(api.environmentView("env_staging"));
    expect(v.sizeGroups).toEqual([]);
    expect(v.resources.flatMap((r) => r.volumes).find((x) => x.id === "vol_pg")).toMatchObject({ sizeBytes: 5 * G });
  });
});

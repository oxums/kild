import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { QueryClient } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { qk } from "@/api/queries";
import type { Deployment, EnvironmentView, Resource } from "@/api/types";
import { EventSchema, type Event } from "@/gen/kild/live/v1/live_pb";
import { loadResolved } from "@/settings/store";
import type { LiveClient } from "./client";
import { jsonBytes } from "./frames";
import { logStore } from "./logs";
import { metricsStore } from "./stores";
import { applyDeploymentEvents, applyEnvEvents, connectLiveToQueries, mergePatch } from "./sync";

type Init = MessageInitShape<typeof EventSchema>;
const ev = (o: Partial<Init> & { kind: string }): Event => create(EventSchema, { topic: "env.e1", id: "", ...o } as Init);
const json = (v: unknown) => ({ case: "json" as const, value: jsonBytes(v) });
const patch = (v: unknown) => ({ case: "patch" as const, value: { patch: jsonBytes(v) } });

const res = (id: string, o: Partial<Resource> = {}): Resource => ({
  id,
  environmentId: "e1",
  kind: "service",
  name: id,
  hostname: id,
  icon: { kind: "emoji", value: "x" },
  internalHost: `${id}.internal`,
  position: { x: 0, y: 0 },
  volumes: [],
  references: [],
  ...o,
});

const view = (): EnvironmentView => ({
  environment: { id: "e1", projectId: "p", name: "production", protected: false, headRevision: 1 },
  resources: [res("a"), res("b", { references: ["a"] })],
  wires: [{ a: "a", b: "b", sources: ["vars"] }],
  changeset: null,
  seq: 10,
});

describe("mergePatch (RFC 7386)", () => {
  it("follows the RFC's examples", () => {
    expect(mergePatch({ a: "b" }, { a: "c" })).toEqual({ a: "c" });
    expect(mergePatch({ a: "b" }, { b: "c" })).toEqual({ a: "b", b: "c" });
    expect(mergePatch({ a: "b" }, { a: null })).toEqual({});
    expect(mergePatch({ a: "b", b: "c" }, { a: null })).toEqual({ b: "c" });
    expect(mergePatch({ a: ["b"] }, { a: "c" })).toEqual({ a: "c" });
    expect(mergePatch({ a: "c" }, { a: ["b"] })).toEqual({ a: ["b"] });
    expect(mergePatch({ a: { b: "c" } }, { a: { b: "d", c: null } })).toEqual({ a: { b: "d" } });
    expect(mergePatch({ a: [{ b: "c" }] }, { a: [1] })).toEqual({ a: [1] });
    expect(mergePatch(["a", "b"], ["c", "d"])).toEqual(["c", "d"]);
    expect(mergePatch({ a: "b" }, ["c"])).toEqual(["c"]);
    expect(mergePatch({ a: "foo" }, null)).toEqual(null);
    expect(mergePatch({ e: null }, { a: 1 })).toEqual({ e: null, a: 1 });
    expect(mergePatch([1, 2], { a: "b", c: null })).toEqual({ a: "b" });
    expect(mergePatch({}, { a: { bb: { ccc: null } } })).toEqual({ a: { bb: {} } });
  });

  it("does not mutate the target", () => {
    const t = { a: { b: 1 } };
    mergePatch(t, { a: { b: 2 } });
    expect(t).toEqual({ a: { b: 1 } });
  });
});

describe("applyEnvEvents", () => {
  it("never shows an attached volume as a node of its own (it is a card on its service)", () => {
    const vol = res("v", { kind: "volume" });
    const mount = { id: "v", name: "v", usedBytes: 0, sizeBytes: 0, mountPath: "/data" };
    // A volume created with its service, events in either order.
    const v1 = applyEnvEvents(view(), [
      ev({ seq: 11n, kind: "resource.created", id: "v", payload: json(vol) }),
      ev({ seq: 12n, kind: "resource.created", id: "db", payload: json(res("db", { volumes: [mount] })) }),
      ev({ seq: 13n, kind: "resource.updated", id: "v", payload: json(vol) }),
    ]);
    expect(v1.resources.map((r) => r.id)).toEqual(["a", "b", "db"]);
    // A stray node from before heals when its service's next update arrives.
    const stray = { ...view(), resources: [...view().resources, vol] };
    const v2 = applyEnvEvents(stray, [ev({ seq: 11n, kind: "resource.updated", id: "a", payload: patch({ volumes: [mount] }) })]);
    expect(v2.resources.map((r) => r.id)).toEqual(["a", "b"]);
  });

  it("creates, patches and deletes resources, keeping untouched ones identical", () => {
    const v0 = view();
    const v = applyEnvEvents(v0, [
      ev({ seq: 11n, kind: "resource.created", id: "c", payload: json(res("c")) }),
      ev({ seq: 12n, kind: "resource.updated", id: "a", payload: patch({ name: "Alpha", position: { x: 5 } }) }),
      ev({ seq: 13n, kind: "resource.deleted", id: "b" }),
    ]);
    expect(v.resources.map((r) => r.id)).toEqual(["a", "c"]);
    expect(v.resources[0]).toMatchObject({ name: "Alpha", position: { x: 5, y: 0 } });
    expect(v.wires).toEqual([]);
    expect(v.seq).toBe(13);
    expect(v0.resources[0]!.name).toBe("a");
  });

  it("attaches the kind's config schema from the view: events don't carry it (D87)", () => {
    const schema = { type: "object", properties: { size: { type: "integer" } } } as const;
    const v0 = { ...view(), configSchemas: { database: schema } };
    const v = applyEnvEvents(v0, [ev({ seq: 11n, kind: "resource.created", id: "db", payload: json(res("db", { kind: "database" })) })]);
    expect(v.resources.find((r) => r.id === "db")?.configSchema).toBe(schema);
  });

  it("skips events already in the snapshot", () => {
    const v0 = view();
    const v = applyEnvEvents(v0, [ev({ seq: 9n, kind: "resource.deleted", id: "a" }), ev({ seq: 10n, kind: "resource.deleted", id: "b" })]);
    expect(v).toBe(v0);
  });

  it("sets status from StatusChange and keeps `since` while the state holds", () => {
    const s = (state: string, msg = "", t = 1000n) =>
      ev({ seq: 0n, kind: "resource.status", timeMs: t, payload: { case: "status", value: { resourceId: "a", deploymentId: "d1", state, message: msg } } });
    let v = applyEnvEvents(view(), [s("building")]);
    expect(v.resources[0]!.status).toMatchObject({ state: "building", deploymentId: "d1", since: new Date(1000).toISOString() });
    v = applyEnvEvents(v, [s("building", "Step 3/6", 5000n)]);
    expect(v.resources[0]!.status).toMatchObject({ message: "Step 3/6", since: new Date(1000).toISOString() });
    v = applyEnvEvents(v, [s("active", "", 9000n)]);
    expect(v.resources[0]!.status).toMatchObject({ state: "active", since: new Date(9000).toISOString() });
    expect(v.seq).toBe(10); // ephemeral status events leave seq alone
  });

  it("copies the explicit failed / restarting flags and drops them when they clear", () => {
    const s = (value: Record<string, unknown>) =>
      ev({ seq: 0n, kind: "resource.status", timeMs: 1000n, payload: { case: "status", value: { resourceId: "a", deploymentId: "d1", state: "active", message: "", ...value } } });
    let v = applyEnvEvents(view(), [s({ lastDeployFailed: true, failedDeploymentId: "d2", message: "Latest deployment failed" })]);
    expect(v.resources[0]!.status).toMatchObject({ state: "active", lastDeployFailed: true, failedDeploymentId: "d2" });
    v = applyEnvEvents(v, [s({ restarting: true, message: "Restarting" })]);
    expect(v.resources[0]!.status).toMatchObject({ restarting: true });
    expect(v.resources[0]!.status?.lastDeployFailed).toBeUndefined();
    v = applyEnvEvents(v, [s({})]);
    expect(v.resources[0]!.status?.restarting).toBeUndefined();
  });

  it("sets the changeset, wires and environment", () => {
    const cs = { id: "cs1", environmentId: "e1", baseRevision: 1, state: "draft", changes: [{ id: "a:/name", resourceId: "a", resourceName: "a", op: "update", path: "name", summary: "Rename" }] };
    let v = applyEnvEvents(view(), [
      ev({ seq: 11n, kind: "changeset.updated", id: "cs1", payload: json(cs) }),
      ev({ seq: 12n, kind: "wires.updated", payload: json([]) }),
      ev({ seq: 13n, kind: "environment.updated", payload: patch({ headRevision: 2 }) }),
    ]);
    expect(v.changeset?.id).toBe("cs1");
    expect(v.wires).toEqual([]);
    expect(v.environment.headRevision).toBe(2);
    v = applyEnvEvents(v, [ev({ seq: 14n, kind: "changeset.updated", id: "cs1", payload: json(null) })]);
    expect(v.changeset).toBeNull();
  });

  it("merges live traffic pairs into the wires (D42)", () => {
    let v = applyEnvEvents(view(), [ev({ seq: 11n, kind: "wires.traffic", payload: json([{ a: "a", b: "c", lastSeen: "t1" }]) })]);
    expect(v.wires).toEqual([
      { a: "a", b: "b", sources: ["vars"], lastSeen: undefined },
      { a: "a", b: "c", sources: ["traffic"], lastSeen: "t1" },
    ]);
    // The pair expired: the traffic-only wire goes, the variable wire stays.
    v = applyEnvEvents(v, [ev({ seq: 12n, kind: "wires.traffic", payload: json([]) })]);
    expect(v.wires.map((w) => `${w.a}-${w.b}`)).toEqual(["a-b"]);
  });

  describe("drafts by author", () => {
    const draft = (id: string, authorId: string, n = 1) => ({
      id,
      environmentId: "e1",
      authorId,
      baseRevision: 1,
      state: "draft",
      changes: Array.from({ length: n }, (_, i) => ({ id: `a:/variables/V${i}`, resourceId: "a", resourceName: "a", op: "update", path: `variables.V${i}`, summary: "x" })),
    });

    it("keeps your draft in changeset and others' in otherDrafts", () => {
      let v = applyEnvEvents(
        view(),
        [
          ev({ seq: 11n, kind: "changeset.updated", id: "cs_me", payload: json(draft("cs_me", "u_me")) }),
          ev({ seq: 12n, kind: "changeset.updated", id: "cs_alex", payload: json(draft("cs_alex", "u_alex", 3)) }),
        ],
        "u_me",
      );
      expect(v.changeset?.id).toBe("cs_me");
      expect(v.otherDrafts?.map((d) => [d.authorId, d.changes.length])).toEqual([["u_alex", 3]]);
      // Alex adds one more, then applies (null body, id = his changeset): yours is untouched.
      v = applyEnvEvents(v, [ev({ seq: 13n, kind: "changeset.updated", id: "cs_alex", payload: json(draft("cs_alex", "u_alex", 4)) })], "u_me");
      expect(v.otherDrafts?.[0]?.changes).toHaveLength(4);
      v = applyEnvEvents(v, [ev({ seq: 14n, kind: "changeset.updated", id: "cs_alex", payload: json(null) })], "u_me");
      expect(v.otherDrafts).toEqual([]);
      expect(v.changeset?.id).toBe("cs_me");
    });

    it("ignores a malformed changeset body (no changes array)", () => {
      const v0 = view();
      const raw = { id: "cs_x", environmentId: "e1", authorId: "u_me", state: "draft", patches: [] };
      const v = applyEnvEvents(v0, [ev({ seq: 0n, kind: "changeset.updated", id: "cs_x", payload: json(raw) })], "u_me");
      expect(v).toBe(v0);
    });

    it("an unknown draft discarded is a no-op", () => {
      const v0 = view();
      expect(applyEnvEvents(v0, [ev({ seq: 0n, kind: "changeset.updated", id: "cs_gone", payload: json(null) })], "u_me")).toBe(v0);
    });
  });
});

describe("applyDeploymentEvents", () => {
  const d = (id: string, state: Deployment["state"]): Deployment => ({
    id,
    environmentId: "e1",
    resourceId: "a",
    revision: 1,
    state,
    attempt: 1,
    createdAt: "",
    updatedAt: "",
    title: id,
  });
  it("prepends new deployments and patches existing ones", () => {
    const list = [d("d1", "active")];
    const out = applyDeploymentEvents(list, [
      ev({ kind: "deployment.created", id: "d2", payload: json(d("d2", "queued")) }),
      ev({ kind: "deployment.updated", id: "d2", payload: patch({ state: "building" }) }),
      ev({ kind: "resource.status", payload: { case: "status", value: { resourceId: "a", deploymentId: "d1", state: "draining", message: "" } } }),
    ]);
    expect(out.map((x) => [x.id, x.state])).toEqual([
      ["d2", "building"],
      ["d1", "draining"],
    ]);
  });
});

describe("connectLiveToQueries", () => {
  let qc: QueryClient;
  let handler: (e: Event) => void;
  const client = {
    on: (_p: string, f: (e: Event) => void) => {
      handler = f;
      return () => {};
    },
    setResyncHandler: () => () => {},
  } as unknown as LiveClient;

  beforeEach(() => {
    vi.useFakeTimers();
    loadResolved([{ key: "ui.live.flush", value: "100ms", source: "override", ref: { scope: "user" } }]);
    qc = new QueryClient();
  });
  afterEach(() => vi.useRealTimers());

  it("batches a burst into one cache write and routes hot data to stores", async () => {
    qc.setQueryData(qk.env("e1"), view());
    const writes = vi.fn();
    qc.getQueryCache().subscribe((e) => e.type === "updated" && writes());
    const off = connectLiveToQueries(client, qc);
    for (let i = 0; i < 20; i++) handler(ev({ seq: BigInt(11 + i), kind: "resource.updated", id: "a", payload: patch({ name: `n${i}` }) }));
    handler(ev({ topic: "env.e1.metrics", kind: "metrics", timeMs: 5000n, payload: { case: "metrics", value: { resources: [{ resourceId: "a", cpu: 0.25, memoryBytes: 10n }] } } }));
    handler(ev({ topic: "resource.a.logs", kind: "logs", payload: { case: "logs", value: { resourceId: "a", lines: [{ seq: 1n, text: "hello", stream: "stdout" }] } } }));
    expect(writes).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(100);
    expect(writes).toHaveBeenCalledOnce();
    const v = qc.getQueryData<EnvironmentView>(qk.env("e1"))!;
    expect(v.resources[0]!.name).toBe("n19");
    expect(v.seq).toBe(30);
    const w = metricsStore.get("a");
    expect(w.cpu[w.latest()]).toBeCloseTo(0.25);
    expect(logStore.buffer("a").last()?.text).toBe("hello");
    off();
  });

  it("applies the rest of a batch after an event without a body", async () => {
    qc.setQueryData(qk.env("e1"), view());
    const off = connectLiveToQueries(client, qc);
    handler(ev({ topic: "instance", kind: "component.index", payload: json(null) }));
    handler(ev({ seq: 11n, kind: "resource.updated", id: "a", payload: patch({ name: "later" }) }));
    await vi.advanceTimersByTimeAsync(100);
    expect(qc.getQueryData<EnvironmentView>(qk.env("e1"))!.resources[0]!.name).toBe("later");
    off();
  });

  it("reads again all it knows of an environment whose events it missed, and nothing of another", async () => {
    let missed: (topics: string[]) => Promise<void> = async () => {};
    const off = connectLiveToQueries({ ...client, setResyncHandler: (f: typeof missed) => ((missed = f), () => {}) } as unknown as LiveClient, qc);
    // A run is kept under its own id, which says nothing of its environment.
    const keys = [["time-travel", "e1"], ["envlife", "history", "e1"], ["time-travel-run", "r1"], ["time-travel", "e2"]];
    for (const k of keys) qc.setQueryData(k, {});
    await missed(["env.e1"]);
    expect(keys.map((k) => qc.getQueryState(k)!.isInvalidated)).toEqual([true, true, true, false]);
    off();
  });

  it("routes drafts by the signed-in user from the session cache", async () => {
    qc.setQueryData(qk.env("e1"), view());
    qc.setQueryData(qk.session, { user: { id: "u_me", email: "", name: "Me", role: "owner" }, setupComplete: true });
    const off = connectLiveToQueries(client, qc);
    const cs = { id: "cs_alex", environmentId: "e1", authorId: "u_alex", baseRevision: 1, state: "draft", changes: [{ id: "a", resourceId: "a", resourceName: "a", op: "delete", path: "", summary: "Delete" }] };
    handler(ev({ seq: 11n, kind: "changeset.updated", id: "cs_alex", payload: json(cs) }));
    await vi.advanceTimersByTimeAsync(100);
    const v = qc.getQueryData<EnvironmentView>(qk.env("e1"))!;
    expect(v.changeset).toBeNull();
    expect(v.otherDrafts?.[0]?.id).toBe("cs_alex");
    off();
  });

  it("holds events until the view loads, then applies the newer ones", async () => {
    const off = connectLiveToQueries(client, qc);
    handler(ev({ seq: 9n, kind: "resource.deleted", id: "a" })); // older than the snapshot: skipped
    handler(ev({ seq: 11n, kind: "resource.deleted", id: "b" }));
    await vi.advanceTimersByTimeAsync(100);
    await qc.fetchQuery({ queryKey: qk.env("e1"), queryFn: async () => view() });
    const v = qc.getQueryData<EnvironmentView>(qk.env("e1"))!;
    expect(v.resources.map((r) => r.id)).toEqual(["a"]);
    expect(v.seq).toBe(11);
    off();
  });

  it("replays events that land during a refetch onto its result, which was read before them", async () => {
    qc.setQueryData(qk.env("e1"), view());
    const off = connectLiveToQueries(client, qc);
    let respond!: (v: EnvironmentView) => void;
    const refetch = qc.fetchQuery({ queryKey: qk.env("e1"), queryFn: () => new Promise<EnvironmentView>((r) => (respond = r)) });
    handler(ev({ seq: 11n, kind: "resource.deleted", id: "b" }));
    await vi.advanceTimersByTimeAsync(100);
    expect(qc.getQueryData<EnvironmentView>(qk.env("e1"))!.resources.map((r) => r.id)).toEqual(["a"]); // shown at once
    respond(view()); // the server's snapshot at seq 10
    await refetch;
    const v = qc.getQueryData<EnvironmentView>(qk.env("e1"))!;
    expect(v.resources.map((r) => r.id)).toEqual(["a"]);
    expect(v.seq).toBe(11);
    off();
  });

  it("refetches the view when your draft changed elsewhere, not on echoes of this tab's edits", async () => {
    const cs = { id: "cs_me", environmentId: "e1", authorId: "u_me", baseRevision: 1, state: "draft", changes: [{ id: "c", resourceId: "c", resourceName: "c", op: "create", path: "", summary: "Add c" }] };
    qc.setQueryData(qk.env("e1"), { ...view(), changeset: cs as never });
    qc.setQueryData(qk.session, { user: { id: "u_me", email: "", name: "Me", role: "owner" }, setupComplete: true });
    const off = connectLiveToQueries(client, qc);
    handler(ev({ seq: 11n, kind: "changeset.updated", id: "cs_me", payload: json(cs) })); // the echo of this tab's edit
    await vi.advanceTimersByTimeAsync(100);
    expect(qc.getQueryState(qk.env("e1"))!.isInvalidated).toBe(false);
    handler(ev({ seq: 12n, kind: "changeset.updated", id: "cs_me", payload: json(null) })); // discarded in another tab
    await vi.advanceTimersByTimeAsync(100);
    expect(qc.getQueryData<EnvironmentView>(qk.env("e1"))!.changeset).toBeNull();
    expect(qc.getQueryState(qk.env("e1"))!.isInvalidated).toBe(true);
    // Someone else applied a revision under your draft: its resource events lack your staged edits.
    qc.setQueryData(qk.env("e1"), { ...view(), seq: 12, changeset: cs as never });
    handler(ev({ seq: 13n, kind: "environment.updated", id: "e1", payload: json({ ...view().environment, headRevision: 2 }) }));
    await vi.advanceTimersByTimeAsync(100);
    expect(qc.getQueryData<EnvironmentView>(qk.env("e1"))!.environment.name).toBe("production");
    expect(qc.getQueryState(qk.env("e1"))!.isInvalidated).toBe(true);
    off();
  });
});

describe("volumes.usage", () => {
  it("patches measured usage into volume cards and service tabs, live (seq 0)", () => {
    const v0: EnvironmentView = {
      ...view(),
      resources: [
        res("svc", { volumes: [{ id: "data", name: "data", usedBytes: 0, usage: "unknown", sizeBytes: 10, mountPath: "/data" }] }),
        res("loose", { kind: "volume", usedBytes: 0, usage: "notDeployed", sizeBytes: 10 }),
        res("other"),
      ],
    };
    const rows = [
      { id: "data", usage: "measured", usedBytes: 7 },
      { id: "loose", usage: "notDeployed", usedBytes: 0 },
    ];
    const v1 = applyEnvEvents(v0, [ev({ seq: 0n, kind: "volumes.usage", id: "e1", payload: json(rows) })]);
    expect(v1.resources[0]!.volumes[0]).toMatchObject({ usedBytes: 7, usage: "measured" });
    expect(v1.resources[1]).toBe(v0.resources[1]); // unchanged: same object, no re-render
    expect(v1.resources[2]).toBe(v0.resources[2]);
    expect(applyEnvEvents(v1, [ev({ seq: 0n, kind: "volumes.usage", id: "e1", payload: json(rows) })])).toBe(v1);
  });
});

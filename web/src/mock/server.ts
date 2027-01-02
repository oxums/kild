// The mock backend's brain: state (persisted in sessionStorage), the event log
// with global seq, topic pub/sub over MockSockets, and the simulations
// (deployment pipeline with build logs, component lifecycle, metrics).
// It is also the reference for what the real server publishes on each topic.
import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { ApiError, type DeploymentSpec } from "@/api/api";
import type {
  ActivityItem,
  Changeset,
  ComponentState,
  Deployment,
  DeploymentState,
  EnvironmentView,
  ImagePull,
  Resource,
  SizeGroup,
  StagedChange,
  Variable,
  TrafficPair,
  WireRef,
} from "@/api/types";
import { EventSchema, type ClientFrame, type Event } from "@/gen/kild/live/v1/live_pb";
import { appliedDomainsOf } from "@/canvas/domains";
import { slugLabel } from "@/lib/dns";
import { changeImpact, maxImpact } from "@/lib/impact";
import { jsonBytes } from "@/live/frames";
import { splitMarker } from "@/logs/markers";
import { getSetting } from "@/settings/store";
import { platformValues, variableRefKeys } from "./catalog";
import { authorOf, schemaOf, seed, seedLogs, type MockState } from "./data";
import { newGen, step, type GenState, type Sample } from "./metrics";
import { bucketSample } from "./bucketMetrics";
import type { MockHub, MockSocket } from "./socket";
import { newPullSim, pullEvent, stepPull } from "./pull";
import { bytes, duration } from "@/lib/format";
import { gpuWait } from "@/gpu/logic";
import { archTitle } from "@/nodes/logic";
import { joinFiles, setMounts, sharedOf, sharedViews, type MockMount } from "./files";

export const STORAGE_KEY = "kild.mock.v3";
type Payload = MessageInitShape<typeof EventSchema>["payload"];
type LogInput = { stream: string; text: string; deploymentId?: string };
interface Tick {
  t: number;
  res: Map<string, Sample>;
}

const INFLIGHT: DeploymentState[] = ["queued", "waiting", "building", "deploying"];
const rand = (a: number, b: number) => a + Math.random() * (b - a);
const pick = <T>(xs: readonly T[]): T => xs[Math.floor(Math.random() * xs.length)]!;
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);
const clone = <T>(v: T): T => (v === undefined ? v : (JSON.parse(JSON.stringify(v)) as T));

/** Demo function traffic: invocations follow the CPU, most of them HTTP requests (the rest schedules and queues). */
function demoCalls(cpu: number) {
  const invocationsPerSec = Math.round(cpu * 40);
  return { invocationsPerSec, requestsPerSec: Math.round(invocationsPerSec * 0.8) };
}

export class MockServer implements MockHub {
  state: MockState;
  /** What each deployment ran (in memory only: a reload forgets them, and their diff says so). */
  readonly snapshots = new Map<string, DeploymentSpec>();
  /** Image pulls of deployments (D83), for GET /v1/deployments/{id}; and images already pulled this session. */
  readonly pulls = new Map<string, ImagePull>();
  /** Which machine builds a service's next image, and which node it runs on (src/nodes/mock.ts, once a page asked for the machines). */
  builder: (resourceId: string) => Deployment["builtOn"] = () => undefined;
  /** Builds on a machine that somebody picked (buildlists/Elsewhere.tsx), by deployment. */
  readonly sent = new Map<string, NonNullable<Deployment["builtOn"]>>();
  runsOn: (resourceId: string) => string | undefined = () => undefined;
  /** A change to a service's public ports applied: its routers follow (src/ports/mock.ts). */
  portsMoved: (resourceId: string) => void = () => {};
  private pulledImages = new Set<string>();
  private conns = new Set<MockSocket>();
  private log: Event[] = [];
  private gens = new Map<string, GenState>();
  private history = new Map<string, Tick[]>(); // per env
  private logTail = new Map<string, { seq: number; timeMs: number; stream: string; text: string; deploymentId: string; marker?: string }[]>();
  private logSeq = new Map<string, number>();
  private timers = new Set<ReturnType<typeof setTimeout>>();
  private persistTimer: ReturnType<typeof setTimeout> | undefined;
  private forceResync = false;
  private started = false;
  private disposed = false;

  constructor() {
    this.state = load();
    const mode = typeof location !== "undefined" ? new URLSearchParams(location.search).get("mockState") : null;
    if (mode === "signedout") this.state.signedIn = false;
    if (mode === "setup") Object.assign(this.state, { signedIn: false, setupComplete: false });
    if (mode === "signedin") Object.assign(this.state, { signedIn: true, setupComplete: true });
    // The owner left before saving the recovery key: the app shows that step first.
    if (mode === "recovery") Object.assign(this.state, { signedIn: true, setupComplete: true, recoveryKeyPending: true });
    // `?mockSetting=ui.feedback.order_wait:20000`: a setting the demo begins with, as often as you like.
    const own = typeof location !== "undefined" ? new URLSearchParams(location.search).getAll("mockSetting") : [];
    for (const [, key, value] of own.map((s) => /^([^:]+):(.+)$/.exec(s) ?? [])) if (key && value) this.state.settings[key] = parsed(value);
    if (mode || own.length) this.persist();
  }

  // ---- lifecycle ----

  start(): void {
    if (this.started) return;
    this.started = true;
    for (const [rid, lines] of Object.entries(seedLogs)) this.pushLogs(rid, lines);
    for (const d of this.state.deployments) if (INFLIGHT.includes(d.state) && d.state !== "waiting") this.drive(d.id);
    this.bootComponents();
    this.tickLoop();
    this.dropLoop();
    this.crashLoop();
  }

  dispose(): void {
    this.persistNow();
    this.disposed = true;
    this.started = false;
    for (const t of this.timers) clearTimeout(t);
    this.timers.clear();
    for (const c of [...this.conns]) c.end(1001, "mock stopped");
  }

  private later(ms: number, f: () => void): void {
    const t = setTimeout(() => {
      this.timers.delete(t);
      if (this.started) f();
    }, ms);
    this.timers.add(t);
  }

  persist(): void {
    clearTimeout(this.persistTimer);
    this.persistTimer = setTimeout(() => this.persistNow(), 200);
  }

  persistNow(): void {
    clearTimeout(this.persistTimer);
    if (this.disposed) return;
    try {
      sessionStorage.setItem(STORAGE_KEY, JSON.stringify(this.state));
    } catch {
      // storage full or unavailable: the mock just forgets on reload
    }
  }

  newId(prefix: string): string {
    return `${prefix}_${(this.state.nextId++).toString(36)}${Math.random().toString(36).slice(2, 5)}`;
  }

  // ---- pub/sub ----

  publish(topic: string, kind: string, id: string, payload: Payload, logged = true): Event {
    const ev = create(EventSchema, {
      seq: logged ? BigInt(++this.state.seq) : 0n,
      topic,
      kind,
      id,
      timeMs: BigInt(Date.now()),
      payload,
    });
    if (logged) {
      this.log.push(ev);
      const cap = getSetting("ui.mock.event_log");
      if (this.log.length > cap) this.log.splice(0, this.log.length - cap);
      this.persist();
    }
    for (const c of this.conns) if (c.subs.has(topic)) c.event(ev);
    return ev;
  }

  private json(topic: string, kind: string, id: string, body: unknown): void {
    this.publish(topic, kind, id, { case: "json", value: jsonBytes(body) });
  }

  private patch(topic: string, kind: string, id: string, patch: unknown): void {
    this.publish(topic, kind, id, { case: "patch", value: { patch: jsonBytes(patch) } });
  }

  watched(topic: string): boolean {
    for (const c of this.conns) if (c.subs.has(topic)) return true;
    return false;
  }

  attach(c: MockSocket): void {
    this.conns.add(c);
    if (!this.state.signedIn) {
      c.frame({ msg: { case: "goodbye", value: { reason: "auth_expired", retryAfterMs: 0 } } });
      setTimeout(() => c.end(4401, "not signed in"), 20);
      return;
    }
    c.frame({
      msg: {
        case: "hello",
        value: { serverVersion: "kild-mock", connectionId: c.id, headSeq: BigInt(this.state.seq), heartbeatMs: getSetting("ui.mock.heartbeat") },
      },
    });
  }

  detach(c: MockSocket): void {
    this.conns.delete(c);
  }

  receive(c: MockSocket, f: ClientFrame): void {
    const m = f.msg;
    if (m.case === "ping") {
      c.frame({ msg: { case: "pong", value: { clientTimeMs: m.value.clientTimeMs, serverTimeMs: BigInt(Date.now()) } } });
      return;
    }
    if (m.case === "unsubscribe") {
      for (const t of m.value.topics) {
        c.subs.delete(t);
        c.backfilled.delete(t);
      }
      return;
    }
    if (m.case !== "subscribe") return;
    const topics = m.value.topics;
    const denied = topics.filter((t) => !this.topicExists(t));
    const ok = topics.filter((t) => !denied.includes(t));
    for (const t of ok) c.subs.add(t);
    const from = Number(m.value.fromSeq);
    if (f.ref) c.frame({ msg: { case: "ack", value: { ref: f.ref, ok: true, denied, headSeq: from ? 0n : BigInt(this.state.seq) } } });

    const logged = ok.filter((t) => !/\.(metrics|wires|logs)$/.test(t));
    if (from > 0 && logged.length) {
      const head = this.state.seq;
      const oldest = this.log.length ? Number(this.log[0]!.seq) : head + 1;
      if (this.forceResync || from < oldest - 1 || from > head) {
        this.forceResync = false;
        for (const t of logged) c.subs.delete(t);
        c.frame({ msg: { case: "resync", value: { topics: logged, headSeq: BigInt(head), reason: "The gap is older than the server keeps" } } });
      } else {
        for (const ev of this.log) if (Number(ev.seq) > from && logged.includes(ev.topic)) c.event(ev);
      }
    }
    for (const t of ok) {
      if (t.endsWith(".metrics") && !c.backfilled.has(t)) {
        c.backfilled.add(t);
        this.backfill(c, t.split(".")[1]!);
      } else if (t.endsWith(".wires")) {
        const env = t.split(".")[1]!;
        const h = this.ensureHistory(env);
        const last = h[h.length - 1];
        if (last) c.event(this.wireEvent(env, last));
      } else if (t.endsWith(".logs")) {
        const rid = t.split(".")[1]!;
        const tail = this.logTail.get(rid) ?? [];
        const lines = from > 0 ? tail.filter((l) => l.seq > from) : tail.slice(-300);
        if (lines.length)
          c.event(create(EventSchema, { topic: t, kind: "logs", id: rid, timeMs: BigInt(Date.now()), payload: { case: "logs", value: { resourceId: rid, lines: lines.map((l) => ({ ...l, seq: BigInt(l.seq), timeMs: BigInt(l.timeMs) })) } } }));
      }
    }
  }

  topicExists(t: string): boolean {
    const p = t.split(".");
    switch (p[0]) {
      case "instance":
      case "audit":
      case "user":
      case "nodes":
        return p.length === 1;
      case "config":
        return true;
      case "workspace":
        return p[1] === this.state.workspaceId;
      case "project":
        return this.state.projects.some((x) => x.id === p[1]);
      case "env":
        return this.state.environments.some((e) => e.id === p[1]) && (p.length === 2 || p[2] === "metrics" || p[2] === "wires");
      case "resource":
        return p[2] === "logs" && this.state.environments.some((e) => this.draftResources(e.id).some((r) => r.id === p[1]));
      case "component":
        return this.state.components.some((c) => c.id === p[1]);
    }
    return false;
  }

  // ---- dev hooks ----

  dropAll(): void {
    for (const c of [...this.conns]) c.end(1006, "mock connection drop");
  }

  goodbye(reason: string, retryAfterMs = 1000): void {
    for (const c of [...this.conns]) {
      c.frame({ msg: { case: "goodbye", value: { reason, retryAfterMs } } });
      setTimeout(() => c.end(1012, reason), 20);
    }
  }

  /** Forgets the event log, then drops: the client's resume becomes a Resync. */
  resync(): void {
    this.log = [];
    this.forceResync = true;
    this.dropAll();
  }

  private dropLoop(): void {
    const every = getSetting("ui.mock.drop_every");
    this.later(every > 0 ? every : 5000, () => {
      if (getSetting("ui.mock.drop_every") > 0) this.dropAll();
      this.dropLoop();
    });
  }

  // ---- environment views ----

  env(envId: string) {
    const e = this.state.environments.find((x) => x.id === envId);
    if (!e) throw new ApiError(404, "Environment not found", `No environment with id ${envId}.`);
    return e;
  }

  /** Head resources with the draft changeset applied (staged deletes stay, marked by the changeset). */
  draftResources(envId: string): Resource[] {
    // appliedDomains come from the head, before the draft goes on top (D75, core/api appliedDomains).
    const list = (this.state.resources[envId] ?? []).map((r): Resource => ({ ...clone(r), appliedDomains: appliedDomainsOf(r.config?.domains) }));
    for (const c of this.state.changesets[envId]?.changes ?? []) {
      if (c.op === "create") {
        if (!list.some((r) => r.id === c.resourceId)) list.push(clone(c.after as Resource));
      } else if (c.op === "update") {
        const r = list.find((x) => x.id === c.resourceId);
        if (r) setPath(r, c.path, c.after);
      }
    }
    deriveHostnames(list);
    joinVolumes(list);
    joinFiles(list, sharedOf(this.state, envId));
    // References are derived only (D42): `${{ Service.VAR }}` in variables, staged edits included.
    const edges = variableRefKeys(list, (rid) => this.draftVariables(rid));
    for (const r of list) r.references = [...new Set(edges.filter((e) => e.from === r.id).map((e) => e.to))].sort();
    return list;
  }

  /** Live traffic pairs of an environment (D42), dropping those older than ui.mock.traffic_ttl. */
  trafficPairs(envId: string, now = Date.now()): TrafficPair[] {
    const cutoff = now - getSetting("ui.mock.traffic_ttl");
    return Object.entries(this.state.traffic?.[envId] ?? {})
      .filter(([, t]) => t >= cutoff)
      .map(([k, t]) => {
        const [a, b] = k.split("|") as [string, string];
        return { a, b, lastSeen: new Date(t).toISOString() };
      })
      .sort((x, y) => (x.a + x.b < y.a + y.b ? -1 : 1));
  }

  view(envId: string): EnvironmentView {
    const environment = this.env(envId);
    const all = this.draftResources(envId);
    const cs = this.state.changesets[envId];
    const attached = new Set(all.flatMap((r) => r.volumes.map((v) => v.id)));
    return {
      environment: clone(environment),
      // An attached volume is a tab under its service, not a card (D46).
      resources: all.filter((r) => !attached.has(r.id)),
      wires: wiresOf(all, variableRefKeys(all, (rid) => this.draftVariables(rid)), this.trafficPairs(envId)),
      changeset: cs?.changes.length ? this.withImpacts(envId, { ...clone(cs), author: authorOf(this.state.user) }) : null,
      instantApply: true,
      otherDrafts: clone(this.state.otherDrafts[envId] ?? []),
      seq: this.state.seq,
      limits: { serviceVolumes: VOLUME_LIMIT, sharedQuota: SHARED_QUOTA },
      sizeGroups: this.sizeGroups(envId, all),
      sharedFiles: sharedViews(all, sharedOf(this.state, envId)),
      configSchemas: Object.fromEntries(all.map((r) => [r.kind, r.configSchema ?? schemaOf(r.kind)])),
    };
  }

  // ---- size groups (D48) ----

  /** The env's size groups with their members and usage, from the draft (`all`, when the caller has it). */
  sizeGroups(envId: string, all = this.draftResources(envId)): SizeGroup[] {
    return (this.state.sizeGroups?.[envId] ?? []).map((g) => {
      const members = all.filter((r) => r.kind === "volume" && r.sizeGroup === g.id);
      return { ...g, volumes: members.map((r) => r.id), usedBytes: members.reduce((n, r) => n + (r.usedBytes ?? 0), 0) };
    });
  }

  private groupList(envId: string) {
    this.env(envId);
    this.state.sizeGroups ??= {};
    return (this.state.sizeGroups[envId] ??= []);
  }

  private checkGroup(envId: string, id: string | undefined, name: string, maxBytes: number) {
    const n = name.trim();
    if (!n) throw new ApiError(422, "Name the group", "A size group needs a name, e.g. media.");
    if (n.length > 63) throw new ApiError(422, "Name too long", "Keep a size group's name to 63 characters.");
    if (this.groupList(envId).some((g) => g.id !== id && g.name.toLowerCase() === n.toLowerCase()))
      throw new ApiError(409, "Name taken", `This environment already has a size group called “${n}”. Pick another name, or join that one.`, "group_name_taken");
    if (!Number.isFinite(maxBytes) || maxBytes <= 0) throw new ApiError(422, "Set a max size", "A size group's max must be above 0, e.g. 50gib.");
    return n;
  }

  createSizeGroup(envId: string, input: { name: string; maxBytes: number }): SizeGroup {
    const name = this.checkGroup(envId, undefined, input.name, input.maxBytes);
    const g = { id: this.newId("grp"), name, maxBytes: Math.round(input.maxBytes) };
    this.groupList(envId).push(g);
    return this.sizeGroups(envId).find((x) => x.id === g.id)!;
  }

  updateSizeGroup(envId: string, id: string, patch: { name?: string; maxBytes?: number }): SizeGroup {
    const g = this.groupList(envId).find((x) => x.id === id);
    if (!g) throw new ApiError(404, "Size group not found", "It was deleted. Reload to see the current groups.");
    const name = this.checkGroup(envId, id, patch.name ?? g.name, patch.maxBytes ?? g.maxBytes);
    const used = this.sizeGroups(envId).find((x) => x.id === id)!.usedBytes;
    if (patch.maxBytes !== undefined && patch.maxBytes < used)
      throw new ApiError(
        422,
        "Below what it uses",
        `${g.name}'s volumes already use ${gib(used)}, so its max can't go below that: writes would fail. Set at least ${gib(used)}, or free space in its volumes first.`,
        "group_too_small",
      );
    Object.assign(g, { name, maxBytes: Math.round(patch.maxBytes ?? g.maxBytes) });
    return this.sizeGroups(envId).find((x) => x.id === id)!;
  }

  /** Deleting a group with volumes is refused: they would have no size. Move them out first (the UI does, after asking). */
  deleteSizeGroup(envId: string, id: string): void {
    const list = this.groupList(envId);
    const g = this.sizeGroups(envId).find((x) => x.id === id);
    if (!g) return;
    if (g.volumes.length)
      throw new ApiError(409, "Group in use", `${g.volumes.length} volume${g.volumes.length === 1 ? " is" : "s are"} still in ${g.name}. Give each a size of its own first.`, "group_has_volumes");
    list.splice(list.indexOf(list.find((x) => x.id === id)!), 1);
  }

  /**
   * The fake traffic producer (like core/api observeFake): running services that
   * reference each other, or name each other's `<host>.internal`, talk. A new pair
   * or one past the TTL announces the live set as `wires.traffic`.
   */
  private observeTraffic(now: number): void {
    const ttl = getSetting("ui.mock.traffic_ttl");
    for (const e of this.state.environments) {
      const head = this.state.resources[e.id] ?? [];
      const list = head.map((r) => clone(r));
      deriveHostnames(list);
      const talks = (r: Resource) => r.kind !== "volume" && r.kind !== "bucket" && this.running(r.id);
      const byId = new Map(list.map((r) => [r.id, r]));
      const pairs = new Set<string>();
      const add = (a: string, b: string) => a !== b && talks(byId.get(a)!) && talks(byId.get(b)!) && pairs.add(a < b ? `${a}|${b}` : `${b}|${a}`);
      for (const x of variableRefKeys(list, (rid) => this.state.variables[rid] ?? [])) add(x.from, x.to);
      for (const r of list)
        for (const v of this.state.variables[r.id] ?? [])
          if (!v.sealed && !v.platform && v.value)
            for (const o of list) if (o.internalHost && v.value.toLowerCase().includes(o.internalHost)) add(r.id, o.id);
      const seen = ((this.state.traffic ??= {})[e.id] ??= {});
      let changed = false;
      for (const k of pairs) {
        if (seen[k] === undefined || seen[k] < now - ttl) changed = true;
        seen[k] = now;
      }
      for (const [k, t] of Object.entries(seen))
        if (t < now - ttl) {
          delete seen[k];
          changed = true;
        }
      if (changed) {
        this.json(`env.${e.id}`, "wires.traffic", e.id, this.trafficPairs(e.id, now));
        this.persist();
      }
    }
  }

  /** Runs a mutation and publishes what changed in the env's view as events. */
  mutateEnv<T>(envId: string, fn: () => T): T {
    const before = this.view(envId);
    const out = fn();
    const after = this.view(envId);
    const topic = `env.${envId}`;
    const prev = new Map(before.resources.map((r) => [r.id, r]));
    const next = new Map(after.resources.map((r) => [r.id, r]));
    for (const [id, r] of next) {
      const old = prev.get(id);
      if (!old) {
        const { configSchema: _, ...wire } = r; // like core/api: the schema comes once per kind with the view (D87)
        this.json(topic, "resource.created", id, wire);
        continue;
      }
      const p: Record<string, unknown> = {};
      for (const k of new Set([...Object.keys(old), ...Object.keys(r)])) {
        if (k === "status") continue; // status flows as StatusChange
        const a = (old as unknown as Record<string, unknown>)[k];
        const b = (r as unknown as Record<string, unknown>)[k];
        if (!same(a, b)) p[k] = b === undefined ? null : b;
      }
      if (Object.keys(p).length) this.patch(topic, "resource.updated", id, p);
    }
    for (const id of prev.keys()) if (!next.has(id)) this.publish(topic, "resource.deleted", id, { case: undefined });
    if (!same(before.wires, after.wires)) this.json(topic, "wires.updated", envId, after.wires);
    if (!same(before.changeset, after.changeset)) this.json(topic, "changeset.updated", after.changeset?.id ?? before.changeset?.id ?? envId, after.changeset); // id = the changeset, like core/api
    if (!same(before.environment, after.environment)) this.patch(topic, "environment.updated", envId, diffPatch(before.environment, after.environment));
    this.persist();
    return out;
  }

  // ---- staging ----

  /** A change's impact against the head resource (D74, like core/api fieldImpact). */
  private impactOf(envId: string, c: Omit<StagedChange, "id">) {
    const head = this.state.resources[envId]?.find((r) => r.id === c.resourceId);
    const r = head && { ...head, hostnameAuto: !head.hostname, configSchema: head.configSchema ?? schemaOf(head.kind) };
    return changeImpact(c, r);
  }

  private withImpacts(envId: string, cs: Changeset): Changeset {
    const changes = cs.changes.map((c) => ({ ...c, impact: this.impactOf(envId, c) }));
    return { ...cs, changes, impact: maxImpact(changes.map((c) => c.impact)) };
  }

  /**
   * Applies a resource's staged changes that need nothing at once, as a revision of their own
   * (core/api stageInstant); the rest stay staged. True when something was applied.
   */
  applyInstant(envId: string, rid: string): boolean {
    const cs = this.state.changesets[envId];
    const head = this.state.resources[envId]?.find((r) => r.id === rid);
    if (!cs || !head) return false;
    const now = cs.changes.filter((c) => c.resourceId === rid && c.op === "update" && this.impactOf(envId, c) === "none");
    if (!now.length) return false;
    for (const c of now) setPath(head, c.path, c.after);
    cs.changes = cs.changes.filter((c) => !now.includes(c));
    const env = this.env(envId);
    env.headRevision++;
    this.recordActivity(envId, {
      kind: "changes.applied",
      text: `Applied ${now.length} change${now.length === 1 ? "" : "s"} that need no restart at once (revision ${env.headRevision})`,
      actorId: this.state.user.name,
      revision: env.headRevision,
      message: `Applied at once: ${now.map((c) => c.summary).join("; ")}`,
    });
    if (now.some((c) => c.path === "config.domains")) setTimeout(() => this.portsMoved(rid), 0); // after the change itself went out
    return true;
  }

  private changeset(envId: string): Changeset {
    let cs = this.state.changesets[envId];
    if (!cs) {
      cs = { id: this.newId("cs"), environmentId: envId, authorId: this.state.user.id, baseRevision: this.env(envId).headRevision, state: "draft", changes: [] };
      this.state.changesets[envId] = cs;
    }
    return cs;
  }

  private tidy(envId: string): Changeset | null {
    const cs = this.state.changesets[envId];
    if (cs && !cs.changes.length) this.state.changesets[envId] = null;
    return clone(this.state.changesets[envId] ?? null);
  }

  stage(envId: string, change: Omit<StagedChange, "id">): void {
    const cs = this.changeset(envId);
    const i = cs.changes.findIndex((c) => c.resourceId === change.resourceId && c.path === change.path && c.op === change.op);
    const unchanged = change.op === "update" && same(change.before, change.after);
    if (i >= 0) {
      if (unchanged) cs.changes.splice(i, 1);
      else cs.changes[i] = { ...cs.changes[i]!, after: change.after, summary: change.summary };
    } else if (!unchanged) cs.changes.push({ id: change.op === "update" ? `${change.resourceId}:${pointerOf(change.path)}` : change.resourceId, ...change });
  }

  stagedCreate(envId: string, rid: string): StagedChange | undefined {
    return this.state.changesets[envId]?.changes.find((c) => c.op === "create" && c.resourceId === rid);
  }

  discard(envId: string, changeId: string): Changeset | null {
    const cs = this.state.changesets[envId];
    if (cs) {
      const c = cs.changes.find((x) => x.id === changeId);
      // Discarding a create also drops the edits staged on that new resource.
      cs.changes = cs.changes.filter((x) => x.id !== changeId && !(c?.op === "create" && x.resourceId === c.resourceId));
    }
    return this.finish(envId);
  }

  discardAll(envId: string): void {
    this.state.changesets[envId] = null;
  }

  finish(envId: string): Changeset | null {
    const cs = this.tidy(envId);
    return cs && this.withImpacts(envId, cs);
  }

  apply(envId: string, message: string | undefined, deploy: boolean): { revision: number; deployments: Deployment[] } {
    const cs = this.state.changesets[envId];
    if (!cs?.changes.length) throw new ApiError(409, "Nothing to apply", "There are no staged changes in this environment.");
    // By impact (D74), against the head before it changes: resources whose changes need nothing start nothing.
    const quiet = new Set(cs.changes.map((c) => c.resourceId).filter((rid) => maxImpact(cs.changes.filter((c) => c.resourceId === rid).map((c) => this.impactOf(envId, c))) === "none"));
    const touched = new Set<string>();
    const deleted: string[] = [];
    const varsChanged = new Set<string>();
    const env = this.env(envId);
    const drafted = new Map(this.draftResources(envId).map((r) => [r.id, r])); // derived hostnames for KILD_PRIVATE_DOMAIN
    this.mutateEnv(envId, () => {
      const head = (this.state.resources[envId] ??= []);
      for (const c of cs.changes) {
        if (c.op === "create") {
          const r = clone(c.after as Resource);
          head.push(r);
          this.state.variables[r.id] ??= platformVars(drafted.get(r.id) ?? r, env, this.state.projects.find((x) => x.id === env.projectId)?.name ?? "");
          touched.add(r.id);
        } else if (c.op === "delete") {
          const i = head.findIndex((r) => r.id === c.resourceId);
          if (i >= 0) head.splice(i, 1);
          deleted.push(c.resourceId);
          // A high-availability group goes with its database (D360); the volume the database had stays.
          const group = i < 0 ? [] : head.filter((r) => r.ha?.of === c.resourceId);
          for (const p of group) {
            if (p.ha!.part === "volume" && !group.some((r) => r.volumes.some((v) => v.id === p.id))) delete p.ha;
            else deleted.push(head.splice(head.indexOf(p), 1)[0]!.id);
          }
        } else if (c.path.startsWith("variables.")) {
          applyVar((this.state.variables[c.resourceId] ??= []), c.path.slice(10), c.after);
          varsChanged.add(c.resourceId);
          touched.add(c.resourceId);
        } else {
          const r = head.find((x) => x.id === c.resourceId);
          if (r) setPath(r, c.path, c.after);
          touched.add(c.resourceId);
        }
      }
      env.headRevision++;
      this.state.changesets[envId] = null;
      for (const rid of deleted) touched.delete(rid);
    });
    for (const rid of deleted)
      for (const d of this.state.deployments)
        if (d.resourceId === rid && !isTerminal(d.state)) this.setDeployment(d, "removed", "Service deleted");
    for (const rid of varsChanged) this.publish(`env.${envId}`, "variables.changed", rid, { case: undefined });
    const title = message?.trim() || summarize(cs.changes);
    this.recordActivity(envId, { kind: "changes.applied", text: `Applied ${cs.changes.length} change${cs.changes.length === 1 ? "" : "s"} (revision ${env.headRevision})`, actorId: this.state.user.name, revision: env.headRevision, message: title });
    const deployments = deploy ? [...touched].filter((rid) => !quiet.has(rid)).map((rid) => this.createDeployment(rid, { title })) : [];
    return { revision: env.headRevision, deployments: clone(deployments) };
  }

  draftVariables(rid: string): Variable[] {
    const vars = clone(this.state.variables[rid] ?? []);
    for (const cs of Object.values(this.state.changesets))
      for (const c of cs?.changes ?? []) if (c.resourceId === rid && c.path.startsWith("variables.")) applyVar(vars, c.path.slice(10), c.after);
    return vars.map((v) => (v.sealed ? { ...v, value: undefined } : v));
  }

  // ---- activity (project.<id> "activity" events) ----

  private activityLog: ActivityItem[] = [];

  private recordActivity(envId: string, item: Omit<ActivityItem, "seq" | "time" | "environmentId">): void {
    const env = this.state.environments.find((e) => e.id === envId);
    if (!env) return;
    const a: ActivityItem = { ...item, seq: Date.now(), time: new Date().toISOString(), environmentId: envId };
    this.activityLog.unshift(a);
    this.json(`project.${env.projectId}`, "activity", String(a.seq), a);
  }

  /** Newest first: what happened live this session, then history derived from the deployments. */
  activity(projectId: string, before = Infinity, limit = 30): ActivityItem[] {
    const envs = new Set(this.state.environments.filter((e) => e.projectId === projectId).map((e) => e.id));
    const live = new Set(this.activityLog.map((a) => a.deploymentId));
    const name = (rid: string) => this.headResource(rid)?.name ?? "a service";
    const derived = this.state.deployments
      .filter((d) => envs.has(d.environmentId) && !live.has(d.id) && d.state !== "skipped")
      .map((d): ActivityItem => {
        const n = name(d.resourceId);
        const [kind, text] =
          d.state === "failed" ? ["deploy.failed", `${n} failed to deploy`]
          : d.state === "crashed" ? ["deploy.crashed", `${n} crashed`]
          : d.state === "cancelled" ? ["deploy.cancelled", `Cancelled the deployment of ${n}`]
          : d.state === "active" || d.state === "removed" || d.state === "sleeping" || d.state === "draining" ? ["deploy.succeeded", d.revision > 0 ? `Deployed ${n} (revision ${d.revision})` : `Deployed ${n}`]
          : ["deploy.started", `Started deploying ${n}`];
        const time = d.finishedAt ?? d.createdAt;
        return { seq: Date.parse(time), kind, text, time, actorId: d.triggeredBy, environmentId: d.environmentId, resourceId: d.resourceId, deploymentId: d.id, revision: d.revision, message: d.message ?? d.title };
      });
    return [...this.activityLog.filter((a) => a.environmentId && envs.has(a.environmentId)), ...derived]
      .filter((a) => a.seq < before)
      .toSorted((a, b) => b.seq - a.seq)
      .slice(0, limit);
  }

  findResource(rid: string): { envId: string; resource: Resource } {
    for (const e of this.state.environments) {
      const r = this.draftResources(e.id).find((x) => x.id === rid);
      if (r) return { envId: e.id, resource: r };
    }
    throw new ApiError(404, "Service not found", `No service with id ${rid}.`);
  }

  headResource(rid: string): Resource | undefined {
    for (const list of Object.values(this.state.resources)) {
      const r = list.find((x) => x.id === rid);
      if (r) return r;
    }
    return undefined;
  }

  // ---- deployments ----

  createDeployment(rid: string, o: { title: string; rollbackOf?: string; skipBuild?: boolean; commitSha?: string }): Deployment {
    const r = this.headResource(rid);
    if (!r) throw new ApiError(409, "Not deployed yet", "Apply the staged changes first.");
    const now = new Date().toISOString();
    const env = this.env(r.environmentId);
    const d: Deployment = {
      id: this.newId("dep"),
      environmentId: r.environmentId,
      resourceId: rid,
      revision: env.headRevision,
      state: "queued",
      attempt: 1,
      triggeredBy: this.state.user.name,
      rollbackOf: o.rollbackOf,
      createdAt: now,
      updatedAt: now,
      title: o.title,
      commitSha: o.commitSha ?? (r.source?.repo ? Math.random().toString(16).slice(2, 9) : undefined),
      repoUrl: r.source?.repo ? `https://${r.source.repo}` : undefined,
      node: "server-1",
      containerBackend: r.kind === "vm" ? "agent:kvm" : "agent:container",
    };
    if (o.skipBuild || !r.source?.repo) d.step = "skip-build";
    // A newer deployment supersedes older ones still in flight.
    for (const old of this.state.deployments)
      if (old.resourceId === rid && INFLIGHT.includes(old.state)) this.setDeployment(old, "skipped", "Superseded by a newer deployment");
    this.state.deployments.unshift(d);
    this.snapshots.set(d.id, {
      name: r.name,
      kind: r.kind,
      hostname: r.hostname,
      source: clone(r.source),
      config: clone(r.config),
      variables: Object.fromEntries((this.state.variables[rid] ?? []).filter((v) => !v.platform).map((v) => [v.name, { value: v.sealed ? undefined : v.value, sealed: !!v.sealed }])),
      bindings: {},
    });
    this.json(`env.${d.environmentId}`, "deployment.created", d.id, d);
    this.updateStatus(rid);
    this.pushLogs(rid, [{ stream: "system", text: `Deployment queued: ${d.title}`, deploymentId: d.id }]);
    this.drive(d.id);
    return d;
  }

  private dep(id: string): Deployment | undefined {
    return this.state.deployments.find((d) => d.id === id);
  }

  setDeployment(d: Deployment, state: DeploymentState, message?: string): void {
    d.state = state;
    d.message = message;
    d.nodeId = state === "failed" || state === "crashed" ? "server" : undefined;
    d.updatedAt = new Date().toISOString();
    if (isTerminal(state) || state === "active") d.finishedAt = d.updatedAt;
    this.json(`env.${d.environmentId}`, "deployment.updated", d.id, d);
    if (d.builtOn?.node) this.json("nodes", "node.changed", d.builtOn.node, { id: d.builtOn.node }); // what it builds
    const n = this.headResource(d.resourceId)?.name ?? "a service";
    const done: Partial<Record<DeploymentState, [string, string]>> = {
      active: ["deploy.succeeded", d.revision > 0 ? `Deployed ${n} (revision ${d.revision})` : `Deployed ${n}`],
      failed: ["deploy.failed", `${n} failed to deploy`],
      crashed: ["deploy.crashed", `${n} crashed`],
      cancelled: ["deploy.cancelled", `Cancelled the deployment of ${n}`],
      paused: ["deploy.paused", `Paused ${n}`],
    };
    const a = done[state];
    if (a) this.recordActivity(d.environmentId, { kind: a[0], text: a[1], actorId: d.triggeredBy, resourceId: d.resourceId, deploymentId: d.id, revision: d.revision, message: message ?? d.title });
    this.updateStatus(d.resourceId);
  }

  /** Walks a deployment through the pipeline from its current state. */
  private drive(id: string): void {
    const d = this.dep(id);
    if (!d) return;
    const at = (state: DeploymentState, ms: number, f: (d: Deployment) => void) =>
      this.later(ms, () => {
        const cur = this.dep(id);
        if (cur && cur.state === state) f(cur);
      });
    switch (d.state) {
      case "queued":
        at("queued", rand(500, 1100), (x) => {
          if (x.step === "skip-build") {
            this.setDeployment(x, "deploying", x.rollbackOf ? "Rolling back" : "Pulling image");
          } else {
            x.buildStartedAt = new Date().toISOString();
            x.builtOn = this.sent.get(x.id) ?? this.builder(x.resourceId);
            this.setDeployment(x, "building");
          }
          this.drive(id);
        });
        return;
      case "building": {
        const started = d.buildStartedAt ? Date.parse(d.buildStartedAt) : Date.now();
        const total = Math.max(3500, (d.id.startsWith("dep_web_6") ? 28_000 : rand(5000, 9000)) - (Date.now() - started));
        const fail = Math.random() < getSetting("ui.mock.deploy_failure_rate");
        const until = fail ? total * rand(0.45, 0.85) : total;
        const r = this.headResource(d.resourceId);
        const script = buildScript(r?.name ?? "app", d.commitSha ?? "latest");
        // An image that another machine built is sent here in the last part of that time.
        const send = fail || !d.builtOn?.node || d.builtOn.node === "server" ? 0 : Math.min(7000, until / 3);
        const built = until - send;
        const n = Math.max(4, Math.floor(built / 380));
        this.buildingOn(d);
        for (let i = 0; i < n; i++)
          at("building", (built * i) / n, (x) => this.pushLogs(x.resourceId, [{ stream: "build", text: script[Math.min(i, script.length - 1)]!, deploymentId: x.id }]));
        for (let i = 0; send && i <= SENDS; i++) at("building", built + (send * i) / (SENDS + 1), (x) => this.sendHere(x, i / SENDS));
        at("building", until, (x) => {
          const secs = Math.round((Date.now() - started) / 1000);
          if (fail) {
            this.pushLogs(x.resourceId, [
              { stream: "build", text: "#8 3.410 error TS2339: Property 'writeText' does not exist on type 'Clipbaord'.", deploymentId: x.id },
              { stream: "build", text: '[kild:red]ERROR: failed to solve: process "/bin/sh -c bun run build" did not complete successfully: exit code: 2', deploymentId: x.id },
            ]);
            x.buildFinishedAt = new Date().toISOString();
            this.setDeployment(x, "failed", `Build crashed in ${secs}s`);
            return;
          }
          x.buildFinishedAt = new Date().toISOString();
          this.pushLogs(x.resourceId, [{ stream: "build", text: `[kild:done]Build succeeded in ${secs}s`, deploymentId: x.id }]);
          this.setDeployment(x, "deploying", "Starting container");
          this.drive(id);
        });
        return;
      }
      case "deploying":
        if (gpuWait(d.state, d.message)) return;
        if (this.landPaused(d)) return;
        if (this.pullImage(d)) return;
        if (this.preDeploy(d)) return;
        at("deploying", rand(900, 1500), (x) =>
          this.pushLogs(x.resourceId, [
            { stream: "system", text: `[kild:step]Starting container on ${x.node ?? "server-1"}`, deploymentId: x.id },
            { stream: "system", text: "[kild:healthcheck:3]Waiting for the health check…", deploymentId: x.id },
          ]),
        );
        at("deploying", rand(1800, 2800), (x) => {
          this.pushLogs(x.resourceId, [{ stream: "system", text: "Health check passed. Switching traffic.", deploymentId: x.id }]);
          for (const old of this.state.deployments)
            if (old !== x && old.resourceId === x.resourceId && (old.state === "active" || old.state === "sleeping")) {
              this.setDeployment(old, "draining", "Draining connections");
              const oid = old.id;
              this.later(1500, () => {
                const o = this.dep(oid);
                if (o?.state === "draining") this.setDeployment(o, "removed");
              });
            }
          this.setDeployment(x, "active");
        });
        return;
    }
  }

  /** The line of a build's log that names its machine (core/buildnodes/words.go). */
  private buildingOn(d: Deployment): void {
    if (!d.builtOn?.node) return;
    const { node, name, architecture = "", emulated } = d.builtOn;
    const set = this.headResource(d.resourceId)?.config?.architecture;
    const as = emulated ? `for ${archTitle(typeof set === "string" && set !== "default" ? set : "amd64")}, emulated` : archTitle(architecture);
    this.pushLogs(d.resourceId, [{ stream: "build", text: `[kild:step]Building on ${node === "server" ? "the server" : name} (${as})`, deploymentId: d.id }]);
  }

  /** A build that cannot go on where it is starts again on another machine. The demo keeps its time. */
  rebuild(id: string, on: Deployment["builtOn"]): void {
    const d = this.dep(id);
    if (!d?.builtOn?.node) return;
    const { node, name } = d.builtOn;
    this.pushLogs(d.resourceId, [{ stream: "build", text: `${name} did not build it. It is being emptied`, deploymentId: id }]);
    d.builtOn = on;
    this.buildingOn(d);
    this.setDeployment(d, on ? "building" : "failed", on ? undefined : "Nothing was built. No machine may build images. To build it, let the server build: kild config set build.nodes.use_server true");
    this.json("nodes", "node.changed", node, { id: node });
  }

  /** How much of an image has come from the machine that built it (core/deploy/build_nodes.go). */
  private sendHere(d: Deployment, share: number): void {
    const from = d.builtOn?.name;
    const sent = 84 * 2 ** 20;
    const saved = share >= 1 ? 212 * 2 ** 20 : 0; // the base image's layers, which the server has from docker.io
    const total = sent + saved;
    const now = Date.now();
    const was = this.pulls.get(d.id);
    const startedAtMs = share ? (was?.startedAtMs ?? now) : now;
    const done = share >= 1;
    const p: ImagePull = {
      deploymentId: d.id,
      resourceId: d.resourceId,
      image: "",
      to: "the server",
      phase: done ? "done" : "downloading",
      doneBytes: Math.round(total * share),
      totalBytes: total,
      savedBytes: saved,
      savedFrom: saved ? "docker.io" : undefined,
      layersUnknown: done ? 0 : 1,
      bytesPerSec: done || now === startedAtMs ? 0 : (total * share * 1000) / (now - startedAtMs),
      etaMs: -1,
      layers: [],
      cached: false,
      startedAtMs,
      finishedAtMs: done ? now : undefined,
    };
    this.pulls.set(d.id, p);
    this.publish(`env.${d.environmentId}`, "deployment.pull", d.id, { case: "pull", value: pullEvent(p) }, false);
    if (!share) this.pushLogs(d.resourceId, [{ stream: "build", text: `[kild:step]Sending the image from ${from} to the server`, deploymentId: d.id }]);
    if (done && d.builtOn) d.builtOn = { ...d.builtOn, sent, saved, savedFrom: "docker.io" };
    if (done) this.pushLogs(d.resourceId, [{ stream: "build", text: `Sent ${bytes(sent, 1)} to the server in ${duration(now - startedAtMs)}, ${bytes(saved, 1)} came from docker.io`, deploymentId: d.id }]);
  }

  /** Like the server: while the service is paused a new deploy builds but doesn't start; it replaces the paused one and stays paused until Resume. */
  private landPaused(d: Deployment): boolean {
    const paused = this.state.deployments.find((o) => o !== d && o.resourceId === d.resourceId && o.state === "paused");
    if (!paused) return false;
    this.setDeployment(paused, "removed", "Replaced by a newer deployment");
    const message = this.headResource(d.resourceId)?.kind === "vm" ? "The machine is off, so it was not started. Start it to use these settings." : "Paused: built but not started, because the service is paused. Resume it to start this deployment.";
    this.pushLogs(d.resourceId, [{ stream: "system", text: message, deploymentId: d.id }]);
    this.setDeployment(d, "paused", message);
    return true;
  }

  /**
   * Like core/deploy/pull.go: a deployment of a registry image pulls it first. Progress goes out
   * as ephemeral deployment.pull events on env.<id> (the pull card, "Pulling 42%" on the canvas),
   * and the deploy log gets one line as it starts and one as it ends. True while it runs.
   */
  private pullImage(d: Deployment): boolean {
    const r = this.headResource(d.resourceId);
    // An image Kild built is in its own registry, and is sent to the node it runs on.
    const to = r?.source?.repo && d.builtOn ? this.runsOn(d.resourceId) : undefined;
    const image = to ? `registry.internal/${r!.name.toLowerCase().replace(/[^a-z0-9]+/g, "-")}:${d.commitSha}` : r?.source?.repo ? undefined : r?.source?.image;
    if (!image || d.rollbackOf || this.pulls.get(d.id)?.image) return false;
    const log = (text: string) => this.pushLogs(d.resourceId, [{ stream: "system", text, deploymentId: d.id }]);
    const sim = newPullSim(d.id, d.resourceId, image, Math.random() < getSetting("ui.mock.deploy_failure_rate"));
    if (to) {
      sim.pull = { ...sim.pull, to };
      sim.bandwidth *= 4;
    }
    const publish = (p: ImagePull) => {
      this.pulls.set(d.id, p);
      this.publish(`env.${d.environmentId}`, "deployment.pull", d.id, { case: "pull", value: pullEvent(p) }, false);
    };
    if (this.pulledImages.has(image)) {
      publish({ ...sim.pull, phase: "done", cached: true, layers: [], finishedAtMs: Date.now() });
      log(`Image ${image} is already on this server: nothing to pull`);
      return false;
    }
    publish(sim.pull);
    log(to ? `Sending the image to ${to}` : `Pulling ${image}`);
    const tick = 400;
    const next = () =>
      this.later(tick, () => {
        const x = this.dep(d.id);
        if (x?.state !== "deploying") return;
        const p = stepPull(sim, tick);
        publish(p);
        if (p.phase === "failed") {
          this.setDeployment(x, "failed", `Could not pull ${image}: ${p.error}`);
        } else if (p.phase === "done") {
          this.pulledImages.add(image);
          const reused = p.layers.filter((l) => l.status === "exists").length;
          const took = duration((p.finishedAtMs ?? Date.now()) - p.startedAtMs);
          const what = p.savedBytes ? `Sent ${bytes(p.totalBytes - p.savedBytes, 1)} to ${to} in ${took}, ${bytes(p.savedBytes, 1)} came from ${p.savedFrom}` : `${to ? `Sent the image to ${to}` : `Pulled ${image}`} (${bytes(p.totalBytes, 1)}) in ${took}`;
          log(`${what}${reused ? `; ${reused} of ${p.layers.length} layers were already ${to ? "there" : "here"}` : ""}`);
          this.setDeployment(x, "deploying", "Starting container");
          this.drive(x.id);
        } else next();
      });
    next();
    return true;
  }

  /** The pull of a wake whose image was pruned; the reason when it fails. Three times as fast as a deploy's. */
  async pullToWake(d: Deployment, image: string, fail: boolean): Promise<string | undefined> {
    const sim = newPullSim(d.id, d.resourceId, image, fail);
    const tick = 400;
    this.pushLogs(d.resourceId, [{ stream: "system", text: `Pulling ${image}`, deploymentId: d.id }]);
    for (;;) {
      const p = stepPull(sim, tick * 3);
      if (p.phase === "failed") Object.assign(p, { reason: "no_space", error: `the disk filled up while pulling ${image}. Free space with \`kild agent images prune\` and retry: no space left on device` });
      this.pulls.set(d.id, p);
      this.publish(`env.${d.environmentId}`, "deployment.pull", d.id, { case: "pull", value: pullEvent(p) }, false);
      if (p.phase === "failed") return p.error;
      if (p.phase === "done") return undefined;
      await new Promise((r) => setTimeout(r, tick));
    }
  }

  /**
   * Like core/deploy/predeploy.go: with a preDeployCommand, a deploying deployment
   * first runs it (step "predeploy"); a command containing "fail" fails the
   * deployment and the old one keeps serving. True while it runs (drive waits).
   */
  private preDeploy(d: Deployment): boolean {
    const cmd = String(this.headResource(d.resourceId)?.config?.preDeployCommand ?? "").trim();
    if (!cmd || d.step === "predeploy" || d.step === "predeployed") return false;
    d.step = "predeploy";
    this.setDeployment(d, "deploying", `Running the pre-deploy command: ${cmd}`);
    this.pushLogs(d.resourceId, [{ stream: "system", text: `Running the pre-deploy command in the new image: ${cmd}`, deploymentId: d.id }]);
    this.later(rand(2000, 3500), () => {
      const x = this.dep(d.id);
      if (x?.state !== "deploying" || x.step !== "predeploy") return;
      if (/fail/i.test(cmd)) {
        this.pushLogs(x.resourceId, [{ stream: "stderr", text: "Error: relation \"users\" already exists", deploymentId: x.id }]);
        this.setDeployment(x, "failed", `The pre-deploy command \`${cmd}\` exited with code 1, so this deployment stopped and the previous one keeps serving. Its output is in the deploy logs; fix the command (Settings › Deploy › Pre-deploy command) or the migration, then redeploy.`);
        return;
      }
      x.step = "predeployed";
      this.pushLogs(x.resourceId, [{ stream: "system", text: "Pre-deploy command finished (exit code 0)", deploymentId: x.id }]);
      this.setDeployment(x, "deploying", "Starting container");
      this.drive(x.id);
    });
    return true;
  }

  /** Status shown on the node: an in-flight deployment, else the live one, else the latest. */
  updateStatus(rid: string, force?: Resource["status"]): void {
    const r = this.headResource(rid);
    if (!r) return;
    const deps = this.state.deployments.filter((d) => d.resourceId === rid);
    const latest = deps[0];
    let next: Resource["status"];
    if (force) next = force;
    else if (latest) {
      const live = deps.find((d) => d.state === "active" || d.state === "sleeping" || d.state === "paused");
      const d = INFLIGHT.includes(latest.state) || !live ? latest : live;
      // Like the server: a failed newest deploy while an older one serves is a flag on the serving one.
      const failed = d === live && (latest.state === "failed" || latest.state === "crashed") ? latest : undefined;
      next = failed
        ? {
            state: d.state,
            deploymentId: d.id,
            message: `Latest deployment failed (${failed.message ?? failed.state}); still serving the previous one`,
            since: d.updatedAt,
            lastDeployFailed: true,
            failedDeploymentId: failed.id,
          }
        : { state: d.state, deploymentId: d.id, message: d.message, since: d.updatedAt };
    }
    if (same({ ...r.status, since: 0 }, { ...next, since: 0 })) return;
    if (next && r.status?.state === next.state && r.status.deploymentId === next.deploymentId) next.since = r.status.since;
    r.status = next;
    if (!next) return;
    this.publish(`env.${r.environmentId}`, "resource.status", rid, {
      case: "status",
      value: {
        resourceId: rid,
        deploymentId: next.deploymentId,
        state: next.state,
        message: next.message ?? "",
        lastDeployFailed: !!next.lastDeployFailed,
        failedDeploymentId: next.failedDeploymentId ?? "",
        restarting: !!next.restarting,
      },
    });
  }

  restart(rid: string): void {
    const r = this.headResource(rid);
    const live = this.state.deployments.find((d) => d.resourceId === rid && (d.state === "active" || d.state === "sleeping"));
    if (!r || !live) throw new ApiError(409, "Nothing to restart", "This service has no running deployment.");
    // Like the server: the serving deployment stays "active", flagged as restarting.
    this.updateStatus(rid, { ...r.status, state: "active", deploymentId: live.id, message: "Restarting", since: r.status?.since ?? new Date().toISOString(), restarting: true });
    this.pushLogs(rid, [{ stream: "system", text: "[kild:step]Restart requested. Stopping container (SIGTERM)…", deploymentId: live.id }]);
    this.later(rand(1400, 2200), () => {
      this.pushLogs(rid, [{ stream: "system", text: "Container started", deploymentId: live.id }]);
      this.updateStatus(rid);
    });
  }

  abort(id: string): void {
    const d = this.dep(id);
    if (!d) throw new ApiError(404, "Deployment not found");
    if (!INFLIGHT.includes(d.state)) throw new ApiError(409, "Already finished", `This deployment is ${d.state}.`);
    this.pushLogs(d.resourceId, [{ stream: "system", text: `Cancelled by ${this.state.user.name}`, deploymentId: d.id }]);
    this.setDeployment(d, "cancelled", `Cancelled by ${this.state.user.name}`);
  }

  // ---- logs ----

  /** The kept lines of a resource, oldest first. */
  logLines(rid: string) {
    return this.logTail.get(rid) ?? [];
  }

  pushLogs(rid: string, lines: LogInput[]): void {
    let seq = this.logSeq.get(rid) ?? 0;
    const now = Date.now();
    // [kild:…] markers come out of the text, as the server does (core/api/logs.go).
    const out = lines.map((l) => ({ seq: ++seq, timeMs: now, stream: l.stream, deploymentId: l.deploymentId ?? "", ...splitMarker(l.text) }));
    this.logSeq.set(rid, seq);
    const tail = this.logTail.get(rid) ?? [];
    tail.push(...out);
    if (tail.length > 1000) tail.splice(0, tail.length - 1000);
    this.logTail.set(rid, tail);
    const topic = `resource.${rid}.logs`;
    if (!this.watched(topic)) return;
    this.publish(
      topic,
      "logs",
      rid,
      { case: "logs", value: { resourceId: rid, lines: out.map((l) => ({ ...l, seq: BigInt(l.seq), timeMs: BigInt(l.timeMs) })) } },
      false,
    );
  }

  // ---- metrics ----

  private running(rid: string): boolean {
    const s = this.headResource(rid)?.status?.state;
    return s === "active" || (s === "deploying" && this.state.deployments.some((d) => d.resourceId === rid && d.state === "active"));
  }

  private building(rid: string): boolean {
    return this.state.deployments.some((d) => d.resourceId === rid && d.state === "building");
  }

  private sampleEnv(envId: string, t: number, dt: number): Tick {
    const res = new Map<string, Sample>();
    for (const r of this.state.resources[envId] ?? []) {
      if (r.kind === "volume") continue; // its disk shows on the service it is attached to
      if (r.kind === "bucket") {
        // Gateway traffic and bytes stored, from what the mock bucket holds (mock/buckets.ts keeps its objects in state.buckets).
        const objs = (this.state as { buckets?: { objects?: Record<string, Record<string, { size: number }>> } }).buckets?.objects?.[r.id];
        res.set(r.id, bucketSample(r, objs ? Object.values(objs).reduce((n, o) => n + o.size, 0) : 0, dt));
        continue;
      }
      let g = this.gens.get(r.id);
      if (!g) this.gens.set(r.id, (g = newGen(r)));
      res.set(r.id, step(g, r, t, dt, this.running(r.id), this.building(r.id)));
    }
    // Running sandboxes ride the same topic (core/api sandboxMetrics), simulated like a service.
    const sbs = (this.state as { sandboxes?: { id: string; name: string; environmentId: string; state: string; memoryBytes: number }[] }).sandboxes ?? [];
    for (const s of sbs) {
      if (s.environmentId !== envId || s.state !== "running") continue;
      const r = { id: s.id, name: s.name, kind: "service", config: { memoryLimit: s.memoryBytes }, volumes: [] } as unknown as Resource;
      let g = this.gens.get(s.id);
      if (!g) this.gens.set(s.id, (g = newGen(r)));
      const k = step(g, r, t, dt, true, false);
      res.set(s.id, { ...k, pids: Math.round(6 + k.cpu * 40), ioRead: k.rx * 0.4, ioWrite: k.tx * 0.15 });
    }
    return { t, res };
  }

  ensureHistory(envId: string): Tick[] {
    let h = this.history.get(envId);
    if (h) return h;
    h = [];
    const tick = getSetting("ui.mock.tick");
    const n = Math.min(3600, Math.ceil(getSetting("ui.canvas.sparkline_window") / tick));
    const now = Date.now();
    for (let i = n; i > 0; i--) h.push(this.sampleEnv(envId, now - i * tick, tick / 1000));
    this.history.set(envId, h);
    return h;
  }

  private metricsEvent(envId: string, k: Tick): Event {
    return create(EventSchema, {
      topic: `env.${envId}.metrics`,
      kind: "metrics",
      id: envId,
      timeMs: BigInt(Math.round(k.t)),
      payload: {
        case: "metrics",
        value: {
          resources: [...k.res].map(([id, s]) => ({
            ...(this.headResource(id)?.kind === "function" ? demoCalls(s.cpu) : this.headResource(id)?.kind === "static" ? { requestsPerSec: demoCalls(s.cpu).requestsPerSec } : {}),
            resourceId: id,
            cpu: s.cpu,
            memoryBytes: BigInt(Math.round(s.mem)),
            memoryLimitBytes: BigInt(Math.round(s.memLimit)),
            swapBytes: BigInt(Math.round(s.swap ?? 0)),
            gpuPercent: s.gpu ?? 0,
            gpuMemoryBytes: BigInt(Math.round(s.gpuMem ?? 0)),
            netRxBps: BigInt(Math.round(s.rx)),
            netTxBps: BigInt(Math.round(s.tx)),
            diskUsedBytes: BigInt(Math.round(s.diskUsed)),
            diskLimitBytes: BigInt(Math.round(s.diskLimit)),
            pids: s.pids ?? 0,
            ioReadBps: BigInt(Math.round(s.ioRead ?? 0)),
            ioWriteBps: BigInt(Math.round(s.ioWrite ?? 0)),
          })),
        },
      },
    });
  }

  private wireEvent(envId: string, k: Tick): Event {
    const resources = this.state.resources[envId] ?? [];
    const wires = wiresOf(resources, variableRefKeys(resources, (rid) => this.state.variables[rid] ?? []), this.trafficPairs(envId)).map((w) => {
      // The referencing side is the client: it sends requests, gets responses.
      const [client, server] = (w.refs?.[0]?.from ?? w.a) === w.a ? [w.a, w.b] : [w.b, w.a];
      const c = k.res.get(client);
      const s = k.res.get(server);
      const req = c && s && c.tx && s.rx ? Math.min(c.tx, s.rx) * 0.35 : 0;
      const resp = c && s && s.tx && c.rx ? Math.min(s.tx, c.rx) * 0.5 : 0;
      const [ab, ba] = client === w.a ? [req, resp] : [resp, req];
      return { a: w.a, b: w.b, aToBBps: BigInt(Math.round(ab)), bToABps: BigInt(Math.round(ba)) };
    });
    return create(EventSchema, { topic: `env.${envId}.wires`, kind: "wires", id: envId, timeMs: BigInt(Math.round(k.t)), payload: { case: "wires", value: { wires } } });
  }

  private backfill(c: MockSocket, envId: string): void {
    const h = this.ensureHistory(envId);
    const n = Math.ceil(getSetting("ui.canvas.sparkline_window") / getSetting("ui.mock.tick"));
    for (const k of h.slice(-n)) c.event(this.metricsEvent(envId, k));
  }

  private tickLoop(): void {
    const tick = getSetting("ui.mock.tick");
    this.later(tick, () => {
      const now = Date.now();
      this.observeTraffic(now);
      for (const [envId, h] of this.history) {
        const k = this.sampleEnv(envId, now, tick / 1000);
        h.push(k);
        if (h.length > 3600) h.splice(0, h.length - 3600);
        const mt = `env.${envId}.metrics`;
        const wt = `env.${envId}.wires`;
        if (this.watched(mt)) {
          const ev = this.metricsEvent(envId, k);
          for (const c of this.conns) if (c.subs.has(mt)) c.event(ev);
        }
        if (this.watched(wt)) {
          const ev = this.wireEvent(envId, k);
          for (const c of this.conns) if (c.subs.has(wt)) c.event(ev);
        }
      }
      for (const e of this.state.environments) {
        if (!this.history.has(e.id) && (this.watched(`env.${e.id}.metrics`) || this.watched(`env.${e.id}.wires`))) this.ensureHistory(e.id);
        for (const r of this.state.resources[e.id] ?? []) {
          if (!this.running(r.id) || !this.watched(`resource.${r.id}.logs`)) continue;
          if (Math.random() < tick / getSetting("ui.mock.log_every")) this.pushLogs(r.id, [runtimeLine(r)]);
        }
      }
      this.tickLoop();
    });
  }

  /** Series for the Metrics tab over `range` ("5m", "1h", "24h", "7d"…). */
  metrics(rid: string, range: string): { t: number[]; cpu: number[]; mem: number[]; swap?: number[]; gpu?: number[]; gpuMemory?: number[]; rx: number[]; tx: number[]; invocations?: number[]; invocationErrors?: number[]; requests?: number[]; requestErrors?: number[]; previewRequests?: number[]; previewRequestErrors?: number[] } {
    const { envId, resource } = this.findResource(rid);
    const span = parseRange(range);
    const h = this.ensureHistory(envId);
    const now = Date.now();
    const out = { t: [] as number[], cpu: [] as number[], mem: [] as number[], swap: [] as number[], gpu: [] as number[], gpuMemory: [] as number[], rx: [] as number[], tx: [] as number[] };
    const add = (t: number, s: Sample | undefined) => {
      if (!s) return;
      out.t.push(t);
      out.cpu.push(s.cpu);
      out.mem.push(s.mem);
      out.swap.push(s.swap ?? 0);
      out.gpu.push(s.gpu ?? 0);
      out.gpuMemory.push(s.gpuMem ?? 0);
      out.rx.push(s.rx);
      out.tx.push(s.tx);
    };
    const first = h[0]?.t ?? now;
    if (now - span < first) {
      // Older than the live history: synthesise ~360 coarser points with the same model.
      const g = newGen(resource);
      const points = 360;
      const dt = (first - (now - span)) / points;
      for (let i = 0; i < points; i++) {
        const t = now - span + i * dt;
        add(t, step(g, resource, t, Math.min(dt / 1000, 30), this.running(rid), false));
      }
    }
    for (const k of h) if (k.t >= now - span) add(k.t, k.res.get(rid));
    if (resource.kind === "static") {
      // Demo static traffic (D307, counted by kild static-serve): requests follow the CPU model, a 5xx now and then.
      const requests = out.cpu.map((c) => demoCalls(c).requestsPerSec);
      // and a reviewer opening a deployment preview now and then (D310), counted apart
      const previewRequests = out.t.map((_, i) => (i % 40 < 6 ? 2 + (i % 3) : 0));
      return { ...out, requests, requestErrors: requests.map((n, i) => (i % 23 === 0 ? Math.min(n, 1) : 0)), previewRequests, previewRequestErrors: previewRequests.map(() => 0) };
    }
    if (resource.kind !== "function") return out;
    // Demo invocations: a steady trickle that follows the CPU, a failure now and then.
    const invocations = out.cpu.map((c) => demoCalls(c).invocationsPerSec);
    return { ...out, invocations, invocationErrors: invocations.map((n, i) => (i % 17 === 0 ? Math.min(n, 1) : 0)), requests: out.cpu.map((c) => demoCalls(c).requestsPerSec) };
  }

  // ---- components ----

  setComponentState(id: string, to: ComponentState, message?: string): void {
    const c = this.state.components.find((x) => x.id === id);
    if (!c || c.state === to) return;
    // A boot sequence still running when the instance was disabled must not revive it.
    if (!c.enabled && to !== "draining" && to !== "stopped") return;
    const transition = { from: c.state, to, at: new Date().toISOString(), message };
    c.state = to;
    c.stateMessage = message;
    c.updatedAt = transition.at;
    if (to === "backoff") c.restarts++;
    const list = (this.state.transitions[id] ??= []);
    list.unshift(transition);
    if (list.length > 50) list.length = 50;
    const body = { instance: c, transition };
    this.json(`component.${id}`, "component.state", id, body);
    this.json("instance", "component.state", id, body);
  }

  private sequence(id: string, steps: [ComponentState, number, string?][]): void {
    let t = 0;
    for (const [s, ms, msg] of steps) {
      t += ms;
      this.later(t, () => this.setComponentState(id, s, msg));
    }
  }

  private bootComponents(): void {
    this.state.components.forEach((c, i) => {
      if (c.state === "serving" || !c.enabled) return;
      this.boot(c.id, 300 + i * 220);
    });
  }

  private boot(id: string, delay = 0): void {
    this.sequence(id, [
      ["starting", delay, "Process started"],
      ["handshake", 350, "Protocol v1, socket ready"],
      ["negotiating", 250, "Contracts agreed"],
      ["configuring", 250],
      ["healthy", 500, "Configured"],
      ["serving", 450],
    ]);
  }

  /** Disable drains then stops and keeps it stopped; enable starts it again. */
  setEnabled(id: string, enabled: boolean): void {
    const c = this.state.components.find((x) => x.id === id);
    if (!c) throw new ApiError(404, "Component not found");
    if (c.enabled === enabled) return;
    c.enabled = enabled;
    if (enabled) this.boot(id);
    else {
      this.setComponentState(id, "draining", "Finishing in-flight calls");
      this.sequence(id, [["stopped", 600, "Disabled"]]);
    }
    this.persist();
  }

  /** Drain, stop and start again with a fresh backoff. */
  restartComponent(id: string): void {
    const c = this.state.components.find((x) => x.id === id);
    if (!c) throw new ApiError(404, "Component not found");
    if (!c.enabled) throw new ApiError(409, "Component disabled", "Enable it to start it.");
    this.setComponentState(id, "draining", "Restarting");
    this.later(400, () => c.enabled && this.boot(id));
  }

  crash(id?: string): void {
    const serving = this.state.components.filter((c) => c.state === "serving");
    const c = id ? this.state.components.find((x) => x.id === id) : serving.length ? pick(serving) : undefined;
    if (!c || !c.enabled) return;
    const reason = pick(["Process exited: signal: killed", "Health check failed 3 times", "panic: runtime error: index out of range"]);
    c.lastError = reason;
    c.nextRetryAt = new Date(Date.now() + 5000).toISOString();
    this.setComponentState(c.id, "backoff", reason);
    this.later(5000, () => c.enabled && this.boot(c.id));
  }

  private crashLoop(): void {
    const every = getSetting("ui.mock.component_crash_every");
    // Exponential inter-arrival times: crashes as a Poisson process.
    this.later(every > 0 ? -Math.log(1 - Math.random()) * every : 10_000, () => {
      if (getSetting("ui.mock.component_crash_every") > 0) this.crash();
      this.crashLoop();
    });
  }

  reconfigure(id: string): void {
    this.setComponentState(id, "reconfiguring", "Applying new configuration");
    this.sequence(id, [
      ["healthy", 900, "Configured"],
      ["serving", 400],
    ]);
  }
}

// ---- helpers ----

/** JSON, or the text itself. */
function parsed(text: string): unknown {
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

function load(): MockState {
  try {
    const raw = typeof sessionStorage !== "undefined" ? sessionStorage.getItem(STORAGE_KEY) : null;
    if (raw) {
      const s = JSON.parse(raw) as MockState;
      if (s.version === 3) {
        // Schemas follow the code, not the saved session (they change while developing).
        for (const list of Object.values(s.resources)) for (const r of list) r.configSchema = schemaOf(r.kind);
        return s;
      }
    }
  } catch {
    // corrupt: start over
  }
  return seed();
}

function isTerminal(s: DeploymentState): boolean {
  return s === "removed" || s === "failed" || s === "crashed" || s === "skipped" || s === "cancelled";
}

export function setPath(r: Resource, path: string, value: unknown): void {
  // A service's file mounts (D24) are stored under fileMounts; the view joins them into `files`.
  if (path === "files") return setMounts(r, value as MockMount[] | undefined);
  if (path.startsWith("config.")) {
    const k = path.slice(7);
    const cfg = { ...r.config };
    if (value === undefined || value === null) delete cfg[k];
    else cfg[k] = value;
    r.config = cfg;
  } else if (path.startsWith("bindings.")) {
    const b = { ...r.bindings };
    if (value === undefined || value === null || value === "") delete b[path.slice(9)];
    else b[path.slice(9)] = String(value);
    r.bindings = Object.keys(b).length ? b : undefined;
  } else if (path === "hostname") {
    r.hostname = String(value);
    r.internalHost = `${r.hostname}.internal`;
  } else if (path === "name" || path === "icon" || path === "volumes" || path === "position" || path === "source" || path === "url" || path === "dependsOn") {
    (r as unknown as Record<string, unknown>)[path] = value;
  }
}

/**
 * Like the server: an empty stored hostname is automatic, the name's slug with
 * -2, -3… on a clash, in creation (list) order; explicit hostnames are taken first.
 */
export function deriveHostnames(list: Resource[]): void {
  const used = new Set(list.map((r) => r.hostname).filter(Boolean));
  for (const r of list) {
    if (r.hostname) {
      delete r.hostnameAuto;
      continue;
    }
    const base = slugLabel(r.name);
    let h = base;
    for (let i = 2; used.has(h); i++) h = `${base}-${i}`;
    used.add(h);
    Object.assign(r, { hostname: h, hostnameAuto: true, internalHost: `${h}.internal` });
  }
}

/** A change row's JSON Pointer inside the resource, like core/api's change ids (`<resourceId>:<pointer>`). */
export function pointerOf(path: string): string {
  const [root, ...rest] = path.split(".");
  const sub = rest.join(".").replace(/~/g, "~0").replace(/\//g, "~1");
  if (root === "variables") return `/variables/${sub}`;
  if (root === "config") return `/spec/config/${sub}`;
  if (root === "source") return `/spec/${root}`;
  return `/${root}`;
}

function applyVar(vars: Variable[], name: string, value: unknown): void {
  const i = vars.findIndex((v) => v.name === name);
  const sealed = !!value && typeof value === "object" && !!(value as { sealed?: unknown }).sealed;
  const text = sealed ? String((value as { value?: unknown }).value) : String(value);
  if (value === null || value === undefined) {
    if (i >= 0) vars.splice(i, 1);
  } else if (i >= 0) vars[i] = { ...vars[i]!, value: text, sealed };
  else vars.push({ name, value: text, sealed, scope: "both" });
}

/** Wires from variable references and observed traffic (D42), like core/api wireViews. */
export function wiresOf(resources: Resource[], refs: { from: string; to: string; key: string }[], traffic: TrafficPair[]): WireRef[] {
  const ids = new Set(resources.map((r) => r.id));
  const byPair = new Map<string, WireRef>();
  const get = (x: string, y: string) => {
    const [a, b] = x < y ? [x, y] : [y, x];
    let w = byPair.get(`${a}|${b}`);
    if (!w) byPair.set(`${a}|${b}`, (w = { a, b, sources: [] }));
    return w;
  };
  for (const e of refs) {
    if (!ids.has(e.to) || e.to === e.from) continue;
    const w = get(e.from, e.to);
    if (!w.sources.length) w.sources.push("vars");
    (w.refs ??= []).push({ from: e.from, key: e.key });
  }
  for (const t of traffic) {
    if (t.a === t.b || !ids.has(t.a) || !ids.has(t.b)) continue;
    const w = get(t.a, t.b);
    if (!w.sources.includes("traffic")) w.sources.push("traffic");
    if (!w.lastSeen || t.lastSeen > w.lastSeen) w.lastSeen = t.lastSeen;
  }
  return [...byPair.values()].sort((x, y) => (x.a + x.b < y.a + y.b ? -1 : 1));
}

/** limits.service.volumes at its default (the mock reads no instance config). */
export const VOLUME_LIMIT = 3;

/** Whether the mock's volume driver enforces size groups (D48); the real one may only track usage. */
export const SHARED_QUOTA = true;

const gib = (n: number) => `${+(n / 2 ** 30).toFixed(2)} GiB`;

/** A volume's size group id from its config, if any. */
export const volumeGroup = (r: Resource) => (typeof r.config?.sizeGroup === "string" && r.config.sizeGroup ? r.config.sizeGroup : undefined);

/** A volume's size: its config, else what it was made with; 0 in a size group (the group's max is its limit). */
export const volumeSize = (r: Resource) => (volumeGroup(r) ? 0 : typeof r.config?.sizeBytes === "number" ? r.config.sizeBytes : (r.sizeBytes ?? 0));

/** Attached volumes show their volume's current name, size and usage (the service only stores id + mount path). */
function joinVolumes(list: Resource[]): void {
  const vols = new Map(list.filter((r) => r.kind === "volume").map((r) => [r.id, r]));
  for (const r of list) {
    if (r.kind === "volume") {
      r.sizeBytes = volumeSize(r);
      const g = volumeGroup(r);
      if (g) r.sizeGroup = g;
      else delete r.sizeGroup;
    }
    r.volumes = (r.volumes ?? []).flatMap((v) => {
      const x = vols.get(v.id);
      if (!x) return [];
      const g = volumeGroup(x);
      return [{ id: v.id, mountPath: v.mountPath, name: x.name, usedBytes: x.usedBytes ?? 0, sizeBytes: volumeSize(x), ...(g ? { sizeGroup: g } : {}) }];
    });
  }
}

function diffPatch(a: object, b: object): Record<string, unknown> {
  const p: Record<string, unknown> = {};
  const A = a as Record<string, unknown>;
  const B = b as Record<string, unknown>;
  for (const k of new Set([...Object.keys(A), ...Object.keys(B)])) if (!same(A[k], B[k])) p[k] = B[k] === undefined ? null : B[k];
  return p;
}

export function platformVars(r: Resource, env: { id: string; name: string; projectId: string }, projectName: string): Variable[] {
  const vars = platformValues(r, env.name, projectName, env.id, env.projectId);
  if (r.volumes[0]) vars.KILD_VOLUME_MOUNT_PATH = r.volumes[0].mountPath;
  return Object.entries(vars).map(([name, value]) => ({ name, value, sealed: false, platform: true, scope: "both" }));
}

function summarize(changes: StagedChange[]): string {
  if (changes.length === 1) return changes[0]!.summary;
  const names = [...new Set(changes.map((c) => c.resourceName))];
  return `Update ${names.slice(0, 2).join(" and ")}${names.length > 2 ? ` and ${names.length - 2} more` : ""}`;
}

function parseRange(range: string): number {
  const m = /^(\d+)\s*(s|m|h|d)$/.exec(range.trim());
  if (!m) return 60 * 60_000;
  return Number(m[1]) * { s: 1000, m: 60_000, h: 3_600_000, d: 86_400_000 }[m[2] as "s" | "m" | "h" | "d"];
}

/** How often the demo says how much of an image was sent. */
const SENDS = 14;

function buildScript(name: string, sha: string): string[] {
  const slug = name.toLowerCase().replace(/[^a-z0-9]+/g, "-");
  return [
    '#0 building with "kild" instance using docker driver',
    "#1 [internal] load build definition from Dockerfile",
    "#1 transferring dockerfile: 612B done",
    "#2 [internal] load metadata for docker.io/oven/bun:1.4-alpine",
    "#3 [internal] load .dockerignore",
    "#4 [1/6] FROM docker.io/oven/bun:1.4-alpine@sha256:3c5e…9b1d",
    "#4 CACHED",
    "#5 [2/6] WORKDIR /app",
    "#6 [3/6] COPY package.json bun.lock ./",
    "#7 [4/6] RUN bun install --frozen-lockfile",
    "#7 0.412 bun install v1.4.0",
    "#7 2.913 + 312 packages installed [2.48s]",
    "#8 [5/6] COPY . .",
    "#9 [6/6] RUN bun run build",
    "#9 1.204 vite v8.4.2 building for production...",
    "#9 3.880 ✓ 1832 modules transformed.",
    "#9 5.120 dist/index.html                   0.61 kB │ gzip:  0.38 kB",
    "#9 5.121 dist/assets/index-Bq3x.css       41.20 kB │ gzip:  8.02 kB",
    "#9 5.122 dist/assets/index-D9a1.js       312.44 kB │ gzip: 98.17 kB",
    "#9 5.130 ✓ built in 4.01s",
    "#10 exporting to image",
    "#10 exporting layers 0.9s done",
    `#10 naming to registry.internal/${slug}:${sha} done`,
  ].map((l) => (/^#\d+ \[\d+\/\d+\]/.test(l) ? `[kild:step]${l}` : l)); // BuildKit's step headers, as core/deploy marks them
}

function runtimeLine(r: Resource): LogInput {
  const n = r.name.toLowerCase();
  if (n.includes("redis"))
    return { stream: "stdout", text: pick(["* 10 changes in 300 seconds. Saving...", "* Background saving started by pid 42", "* DB saved on disk", "* Background saving terminated with success"]) };
  if (r.kind === "database")
    return { stream: "stderr", text: pick(["LOG:  checkpoint starting: time", `LOG:  checkpoint complete: wrote ${Math.floor(rand(8, 120))} buffers`, "LOG:  automatic vacuum of table \"app.public.sessions\""]) };
  if (n.includes("worker")) return { stream: "stdout", text: `job ${Math.floor(rand(1000, 9999))} done in ${Math.floor(rand(40, 900))}ms` };
  if (Math.random() < 0.06) return { stream: "stderr", text: `warn: slow query on /api/search took ${Math.floor(rand(800, 2400))}ms` };
  const path = pick(["/", "/api/session", "/api/items?page=2", "/assets/index-D9a1.js", "/api/checkout", "/health"]);
  const method = path === "/api/checkout" ? "POST" : "GET";
  const status = Math.random() < 0.03 ? 500 : method === "POST" ? 201 : Math.random() < 0.1 ? 304 : 200;
  return { stream: "stdout", text: `${method} ${path} ${status} ${Math.floor(rand(2, status === 500 ? 900 : 120))}ms` };
}

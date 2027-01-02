// Live events → caches. Env events patch the qk.env EnvironmentView in place
// (setQueryData, so a status flip re-renders one node, not a refetch); rarer or
// shapeless changes invalidate (TkDodo, "Using WebSockets with React Query",
// https://tkdodo.eu/blog/using-web-sockets-with-react-query). Hot data goes to
// the stores outside React. Everything is applied once per ui.live.flush tick,
// so a burst of events is one render.
//
// Event kinds per topic (the contract with the server; src/mock/server.ts is
// the reference implementation):
//   env.<id>          resource.created|updated (json Resource or merge patch), resource.deleted,
//                     resource.status (StatusChange), environment.updated (json/patch),
//                     changeset.updated (json Changeset|null, id = changeset; sent for EVERY
//                     author's draft: yours lands in view.changeset, others' in view.otherDrafts),
//                     wires.updated (json WireRef[]: the whole list, after a revision),
//                     routes.status (json {resourceId, errors: RouteError[], ports: RoutePort[]}: what its router can't serve, D78, and its TCP/UDP ports' states, D93),
//                     wires.traffic (json TrafficPair[]: the env's live traffic pairs; D42),
//                     volumes.usage (json VolumeUsageRow[]: every known volume's measured usage, after it changed),
//                     deployment.created|updated (json Deployment or patch), variables.changed (id = resource)
//   env.<id>.metrics  MetricsSample        env.<id>.wires  WireTraffic
//   resource.<id>.logs LogLines
//   component.<id> / instance   component.state|created|updated (json { instance, transition }), component.deleted
//   config.<scope>[.<id>]       config.changed (json ResolvedSetting)
//   workspace.<id> / project.<id>  anything → projects list is refetched
import type { InfiniteData, QueryClient } from "@tanstack/react-query";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type {
  ActivityItem,
  Changeset,
  ComponentInstance,
  ComponentTransition,
  Deployment,
  EnvironmentView,
  Resource,
  RouteError,
  RoutePort,
  Session,
  TrafficPair,
  VolumeUsageState,
  WireRef,
} from "@/api/types";
import { applyTraffic } from "@/canvas/wireset";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { getSetting, hearResolved, loadResolved } from "@/settings/store";
import type { ResolvedSetting } from "@/settings/types";
import type { PortSwitch } from "@/ports/api";
import { withSwitch } from "@/ports/logic";
import { metricsStore, wireStore } from "./stores";
import type { LiveClient } from "./client";
import { parseJsonBytes } from "./frames";
import { logStore, type LogEntry } from "./logs";
import { fromPullEvent, pullStore } from "./pull";

// ---- RFC 7386 JSON merge patch ----

const isObj = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);

/** RFC 7386: objects merge recursively, null deletes, anything else replaces. */
export function mergePatch<T>(target: T, patch: unknown): T {
  if (!isObj(patch)) return patch as T;
  const out: Record<string, unknown> = isObj(target) ? { ...target } : {};
  for (const [k, v] of Object.entries(patch)) {
    if (v === null) delete out[k];
    else out[k] = mergePatch(out[k], v);
  }
  return out as T;
}

/** The event's JSON body: the object itself, or `patch` merged over `current`. */
function body<T>(ev: Event, current: T | undefined): T | undefined {
  if (ev.payload.case === "json") return parseJsonBytes<T>(ev.payload.value);
  if (ev.payload.case === "patch") return current === undefined ? undefined : mergePatch(current, parseJsonBytes(ev.payload.value.patch));
  return undefined;
}

// ---- reducers (pure, unit-tested) ----

function upsert<T extends { id: string }>(list: T[], item: T, prepend = false): T[] {
  const i = list.findIndex((x) => x.id === item.id);
  if (i < 0) return prepend ? [item, ...list] : [...list, item];
  const next = list.slice();
  next[i] = item;
  return next;
}

/** An attached volume shows on its service (D46), never as a node of its own: drops such nodes, keeping the list's identity when there are none. */
export function withoutAttachedVolumes(list: Resource[]): Resource[] {
  const mounted = new Set(list.flatMap((r) => (r.volumes ?? []).map((v) => v.id)));
  return list.some((r) => r.kind === "volume" && mounted.has(r.id)) ? list.filter((r) => !(r.kind === "volume" && mounted.has(r.id))) : list;
}

function setStatus(view: EnvironmentView, ev: Event): EnvironmentView {
  if (ev.payload.case !== "status") return view;
  const s = ev.payload.value;
  const id = s.resourceId || ev.id;
  const r = view.resources.find((x) => x.id === id);
  if (!r) return view;
  const same = r.status?.state === s.state && r.status.deploymentId === s.deploymentId;
  const status: Resource["status"] = {
    state: s.state as NonNullable<Resource["status"]>["state"],
    deploymentId: s.deploymentId,
    message: s.message || undefined,
    since: same && r.status ? r.status.since : new Date(Number(ev.timeMs) || Date.now()).toISOString(),
    ...(s.lastDeployFailed && { lastDeployFailed: true, failedDeploymentId: s.failedDeploymentId || undefined }),
    ...(s.restarting && { restarting: true }),
    ...(s.blockedBy && { blockedBy: s.blockedBy }),
  };
  return { ...view, resources: upsert(view.resources, { ...r, status }) };
}

/**
 * A draft changed. The env topic carries every author's draft, so yours (by
 * id, or authorId = me) replaces view.changeset and the rest go to
 * view.otherDrafts. A null body (discarded or applied) removes it by id.
 */
function applyDraft(view: EnvironmentView, ev: Event, me: string | undefined): EnvironmentView {
  const others = view.otherDrafts ?? [];
  const isMine = view.changeset?.id === ev.id;
  const cs = body<Changeset | null>(ev, (isMine ? view.changeset : others.find((d) => d.id === ev.id)) ?? undefined);
  // The server sends only the API's ChangesetView here; ignore anything malformed rather than corrupt the view.
  if (cs && !Array.isArray(cs.changes)) return view;
  const live = cs && cs.state === "draft" && cs.changes.length ? cs : null;
  if (isMine || (cs && (!cs.authorId || !me || cs.authorId === me))) return { ...view, changeset: live };
  if (!live && !others.some((d) => d.id === ev.id)) return view;
  const rest = others.filter((d) => d.id !== ev.id);
  return { ...view, otherDrafts: live ? [...rest, live] : rest };
}

function applyOne(view: EnvironmentView, ev: Event, me: string | undefined): EnvironmentView {
  if (ev.payload.case === "status") return setStatus(view, ev);
  switch (ev.kind) {
    case "resource.created":
    case "resource.updated": {
      const cur = view.resources.find((r) => r.id === ev.id);
      const next = body<Resource>(ev, cur);
      // Events don't carry the schema (D87): attach the kind's from the view.
      return next ? { ...view, resources: withoutAttachedVolumes(upsert(view.resources, { ...next, configSchema: next.configSchema ?? view.configSchemas?.[next.kind] })) } : view;
    }
    case "resource.deleted":
      return {
        ...view,
        resources: view.resources.filter((r) => r.id !== ev.id),
        wires: view.wires.filter((w) => w.a !== ev.id && w.b !== ev.id),
      };
    case "environment.updated": {
      const env = body(ev, view.environment);
      return env ? { ...view, environment: env } : view;
    }
    case "changeset.updated":
      return applyDraft(view, ev, me);
    case "routes.status": {
      // What the router can't serve of a resource (D78) and its TCP/UDP ports' states (D93); empty lists clear them.
      const b = body<{ resourceId: string; errors: RouteError[]; ports?: RoutePort[] }>(ev, undefined);
      const r = b && view.resources.find((x) => x.id === (b.resourceId || ev.id));
      if (!b || !r) return view;
      return {
        ...view,
        resources: upsert(view.resources, { ...r, routeErrors: b.errors?.length ? b.errors : undefined, routePorts: b.ports === undefined ? r.routePorts : b.ports.length ? b.ports : undefined }),
      };
    }
    case "port.switch.updated": {
      const sw = body<PortSwitch>(ev, undefined);
      return sw ? withSwitch(view, sw) : view;
    }
    case "wires.updated": {
      const wires = body<WireRef[]>(ev, view.wires);
      return wires ? { ...view, wires } : view;
    }
    case "wires.traffic": {
      const pairs = body<TrafficPair[]>(ev, undefined);
      return Array.isArray(pairs) ? { ...view, wires: applyTraffic(view.wires, pairs) } : view;
    }
    case "volumes.usage": {
      const rows = body<VolumeUsageRow[]>(ev, undefined);
      return Array.isArray(rows) ? applyVolumeUsage(view, rows) : view;
    }
  }
  return view;
}

/** One volume of a volumes.usage event: what the volume driver measured. */
export interface VolumeUsageRow {
  id: string;
  usage: VolumeUsageState;
  usedBytes: number;
}

/** Patches measured usage into volume cards and service tabs; untouched resources keep their identity (no re-render). */
export function applyVolumeUsage(view: EnvironmentView, rows: readonly VolumeUsageRow[]): EnvironmentView {
  const by = new Map(rows.map((r) => [r.id, r]));
  const same = (v: { usedBytes?: number; usage?: VolumeUsageState }, u: VolumeUsageRow) => v.usedBytes === u.usedBytes && v.usage === u.usage;
  let changed = false;
  const resources = view.resources.map((r) => {
    let next = r;
    const own = r.kind === "volume" ? by.get(r.id) : undefined;
    if (own && !same(r, own)) next = { ...next, usedBytes: own.usedBytes, usage: own.usage };
    if (r.volumes.some((v) => by.has(v.id) && !same(v, by.get(v.id)!)))
      next = { ...next, volumes: r.volumes.map((v) => (by.has(v.id) ? { ...v, usedBytes: by.get(v.id)!.usedBytes, usage: by.get(v.id)!.usage } : v)) };
    if (next !== r) changed = true;
    return next;
  });
  return changed ? { ...view, resources } : view;
}

/**
 * Applies env-topic events to a view. Events already in the snapshot (seq ≤ view.seq) are skipped.
 * `me` is the signed-in user's id: drafts by others go to view.otherDrafts.
 */
export function applyEnvEvents(view: EnvironmentView, events: readonly Event[], me?: string): EnvironmentView {
  let v = view;
  for (const ev of events) {
    const seq = Number(ev.seq);
    if (seq && seq <= v.seq) continue;
    v = applyOne(v, ev, me);
    if (seq > v.seq) v = { ...v, seq };
  }
  return v;
}

/** Applies deployment events (and status changes) to one resource's list, newest first. */
export function applyDeploymentEvents(list: Deployment[], events: readonly Event[]): Deployment[] {
  let out = list;
  for (const ev of events) {
    if (ev.payload.case === "status") {
      const s = ev.payload.value;
      const d = out.find((x) => x.id === s.deploymentId);
      if (d && (d.state !== s.state || (s.message && d.message !== s.message)))
        out = upsert(out, { ...d, state: s.state as Deployment["state"], message: s.message || d.message });
      continue;
    }
    if (ev.kind !== "deployment.created" && ev.kind !== "deployment.updated") continue;
    const cur = out.find((x) => x.id === ev.id);
    const next = body<Deployment>(ev, cur);
    if (next) out = upsert(out, next, true);
  }
  return out;
}

// ---- wiring ----

const draftKey = (cs: Changeset | null | undefined) => JSON.stringify(cs?.changes ?? []);

const envIdOf = (topic: string) => topic.slice(4).split(".")[0]!;

/**
 * Connects the client to the query cache and stores. Returns a disposer.
 * Also installs the Resync handler (refetch, then the client resubscribes).
 */
export function connectLiveToQueries(client: LiveClient, qc: QueryClient): () => void {
  let queue: Event[] = [];
  let scheduled = false;
  // Env events that arrived before the view loaded, or while it was being refetched (that
  // response was read before them and would overwrite them), applied once the fetch lands.
  const pending = new Map<string, Event[]>();

  const flush = () => metricsStore.batch(flushNow);

  const flushNow = () => {
    scheduled = false;
    const events = queue;
    queue = [];
    const env = new Map<string, Event[]>();
    const deploys: Event[] = [];
    const logs = new Map<string, LogEntry[]>();
    const vars = new Set<string>();
    let projects = false;
    for (const ev of events) {
      const t = ev.topic;
      const p = ev.payload;
      if (p.case === "metrics") {
        metricsStore.push(
          Number(ev.timeMs),
          p.value.resources.map((r) => ({
            resourceId: r.resourceId,
            cpu: r.cpu,
            memoryBytes: Number(r.memoryBytes),
            memoryLimitBytes: Number(r.memoryLimitBytes),
            swapBytes: Number(r.swapBytes),
            gpuPercent: r.gpuPercent,
            gpuMemoryBytes: Number(r.gpuMemoryBytes),
            netRxBps: Number(r.netRxBps),
            netTxBps: Number(r.netTxBps),
            diskUsedBytes: Number(r.diskUsedBytes),
            diskLimitBytes: Number(r.diskLimitBytes),
            pids: r.pids,
            ioReadBps: Number(r.ioReadBps),
            ioWriteBps: Number(r.ioWriteBps),
            requestsPerSec: r.requestsPerSec,
            invocationsPerSec: r.invocationsPerSec,
          })),
        );
      } else if (p.case === "wires") {
        wireStore.push(
          Number(ev.timeMs),
          p.value.wires.map((w) => ({ a: w.a, b: w.b, aToBBps: Number(w.aToBBps), bToABps: Number(w.bToABps) })),
        );
      } else if (p.case === "logs") {
        const id = p.value.resourceId || t.split(".")[1]!;
        const list = logs.get(id) ?? [];
        for (const l of p.value.lines)
          list.push({ seq: Number(l.seq), timeMs: Number(l.timeMs), stream: l.stream, text: l.text, deploymentId: l.deploymentId, traceId: l.traceId || undefined, spanId: l.spanId || undefined, marker: l.marker || undefined });
        logs.set(id, list);
      } else if (p.case === "pull") {
        pullStore.put(fromPullEvent(p.value)); // ephemeral, not part of the env view
      } else if (t.startsWith("env.")) {
        const id = envIdOf(t);
        let list = env.get(id);
        if (!list) env.set(id, (list = []));
        list.push(ev);
        if (ev.kind.startsWith("deployment.") || p.case === "status") deploys.push(ev);
        if (ev.kind === "variables.changed") vars.add(ev.id);
      } else if (ev.kind.startsWith("component.") && ev.kind !== "component.log") {
        applyComponent(qc, ev);
      } else if (ev.kind === "config.changed" && p.case === "json") {
        hearResolved(parseJsonBytes<ResolvedSetting>(p.value));
      } else if (ev.kind === "activity" && p.case === "json") {
        const item = parseJsonBytes<ActivityItem>(p.value);
        qc.setQueryData<InfiniteData<ActivityItem[]>>(qk.activity(t.split(".")[1]!), (cur) =>
          cur && !cur.pages.some((pg) => pg.some((x) => x.seq === item.seq)) ? { ...cur, pages: [[item, ...(cur.pages[0] ?? [])], ...cur.pages.slice(1)] } : cur,
        );
      } else if (t.startsWith("workspace.") || t.startsWith("project.")) {
        projects = true;
      }
    }
    for (const [id, evs] of env) applyEnv(id, evs);
    if (deploys.length) applyDeploys(deploys);
    for (const id of vars) void qc.invalidateQueries({ queryKey: qk.variables(id) });
    for (const [id, lines] of logs) logStore.append(id, lines);
    if (projects) void qc.invalidateQueries({ queryKey: qk.projects });
  };

  const me = () => qc.getQueryData<Session | null>(qk.session)?.user.id;

  const applyEnv = (envId: string, evs: Event[]) => {
    const key = qk.env(envId);
    const view = qc.getQueryData<EnvironmentView>(key);
    if (view) {
      const next = applyEnvEvents(view, evs, me());
      if (next !== view) qc.setQueryData(key, next);
      // Your draft is merged into view.resources, so when it changed elsewhere (another tab,
      // the CLI, a sync), or the head moved under it (those events carry the head's resources,
      // without your staged edits), refetch them. Echoes of this tab's edits match.
      const headMoved = next.environment.headRevision !== view.environment.headRevision;
      // A created resource of a kind the view has no schema for (D87): the refetched view brings it.
      const newKind = view.configSchemas && evs.some((e) => e.kind === "resource.created") && next.resources.some((r) => !r.configSchema);
      if (newKind || draftKey(next.changeset) !== draftKey(view.changeset) || (headMoved && next.changeset)) void qc.invalidateQueries({ queryKey: key });
      if (qc.getQueryState(key)?.fetchStatus !== "fetching") return;
    }
    const held = pending.get(envId) ?? [];
    held.push(...evs);
    if (held.length > getSetting("ui.live.pending_max")) {
      // Too much to replay: drop it and take a fresh snapshot instead.
      pending.delete(envId);
      void qc.invalidateQueries({ queryKey: qk.env(envId) });
      return;
    }
    pending.set(envId, held);
  };

  const applyDeploys = (evs: Event[]) => {
    for (const [key, list] of qc.getQueriesData<Deployment[]>({ queryKey: ["deployments"] })) {
      if (!list) continue;
      const rid = key[1];
      const mine = evs.filter((ev) => {
        if (ev.payload.case === "status") return (ev.payload.value.resourceId || ev.id) === rid;
        if (ev.payload.case === "json") return parseJsonBytes<Deployment>(ev.payload.value).resourceId === rid;
        return list.some((d) => d.id === ev.id); // patch: only lists that hold it
      });
      if (!mine.length) continue;
      const next = applyDeploymentEvents(list, mine);
      if (next !== list) qc.setQueryData(key, next);
    }
  };

  // Once a view is there and no fetch is in flight (a write during a fetch is not the end of it),
  // replay what was held; events the snapshot already has are skipped by seq.
  const unsubCache = qc.getQueryCache().subscribe((e) => {
    if (e.type !== "updated") return;
    const key = e.query.queryKey;
    if (key[0] !== "env" || typeof key[1] !== "string") return;
    const held = pending.get(key[1]);
    const view = e.query.state.data as EnvironmentView | undefined;
    if (!held || !view || e.query.state.fetchStatus !== "idle") return;
    pending.delete(key[1]);
    const next = applyEnvEvents(view, held, me());
    if (next !== view) qc.setQueryData(key, next);
  });

  const offEvents = client.on("", (ev) => {
    queue.push(ev);
    if (scheduled) return;
    scheduled = true;
    const mode = getSetting("ui.live.flush");
    const hidden = typeof document !== "undefined" && document.visibilityState === "hidden";
    if (mode === "frame" && !hidden && typeof requestAnimationFrame === "function") requestAnimationFrame(flush);
    else setTimeout(flush, mode === "100ms" ? 100 : mode === "250ms" || hidden ? 250 : 16);
  });

  const offResync = client.setResyncHandler(async (topics) => {
    const jobs: Promise<unknown>[] = [];
    for (const t of topics) {
      if (t.startsWith("env.") && t.split(".").length === 2) {
        const id = envIdOf(t);
        pending.delete(id);
        jobs.push(qc.refetchQueries({ queryKey: qk.env(id), exact: true }));
        jobs.push(qc.invalidateQueries({ queryKey: ["deployments"] }));
        // What else was asked about it: history, lifetime, sleep, time travel, whose runs have a name of their own.
        jobs.push(qc.invalidateQueries({ predicate: (q) => q.queryKey[0] === "time-travel-run" || (q.queryKey[0] !== "env" && q.queryKey.includes(id)) }));
      } else if (t === "instance" || t.startsWith("component.")) {
        jobs.push(qc.invalidateQueries({ queryKey: qk.components }), qc.invalidateQueries({ queryKey: ["component"] }));
      } else if (t.startsWith("config.")) {
        jobs.push(api.settings().then((s) => loadResolved(s.values)));
      } else if (t.startsWith("workspace.") || t.startsWith("project.")) {
        jobs.push(qc.invalidateQueries({ queryKey: qk.projects }));
      }
    }
    await Promise.all(jobs);
  });

  return () => {
    offEvents();
    offResync();
    unsubCache();
    queue = [];
    pending.clear();
  };
}

function applyComponent(qc: QueryClient, ev: Event) {
  if (ev.kind === "component.deleted") {
    qc.setQueryData<ComponentInstance[]>(qk.components, (list) => list?.filter((c) => c.id !== ev.id));
    void qc.invalidateQueries({ queryKey: qk.component(ev.id) });
    return;
  }
  if (ev.payload.case !== "json") return;
  // component.index is about the index, not an instance, and its payload is null when the list changed.
  const msg = parseJsonBytes<{ instance?: ComponentInstance; transition?: ComponentTransition } | null>(ev.payload.value);
  if (!msg?.instance) return;
  const instance = msg.instance;
  // Only state changes are lifecycle transitions; created/updated carry a placeholder one.
  const transition = ev.kind === "component.state" ? msg.transition : undefined;
  qc.setQueryData<ComponentInstance[]>(qk.components, (list) => (list ? upsert(list, instance) : list));
  qc.setQueryData<{ instance: ComponentInstance; transitions: ComponentTransition[] }>(qk.component(instance.id), (cur) =>
    cur ? { instance, transitions: transition ? [transition, ...cur.transitions] : cur.transitions } : cur,
  );
}

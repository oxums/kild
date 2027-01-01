// BuildKit's layers in the browser (?mock=1), faithful to web/src/cache/layers/types.ts:
// a chain of layers per service of the mock that builds from a repository,
// with older versions, build folders, previews and layers several share.
// Clean-ups, pins and rules change the state in memory, and a clean-up
// tells how far it is on the instance topic, like the server.
//
// sessionStorage["kild.mock.layers"] picks another state: empty, outside
// (somebody else's BuildKit), stopped, building, many (20,000 layers),
// member (no rights) or error.
import { ApiError } from "@/api/api";
import type { LayersApi } from "@/cache/layers/api";
import { H } from "@/cache/layers/logic";
import { cache } from "@/cache/api";
import type { Kind, Layer, LayerCleanup, LayerGroup, LayerPreview, LayerRulesView, LayerSelection, LayerService, Rule, RulesChange, ServiceCache, Stays, StepRow, StepsView } from "@/cache/layers/types";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "./index";

const MB = 2 ** 20;
const GIB = 2 ** 30;
const CACHE = "server:shared";
const TOP = 240; // cache.layers.map_layers
const CONFIRM = "delete everything";
const iso = (t: number) => new Date(t).toISOString();
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const fail = (status: number, what: string, detail: string, code?: string) => new ApiError(status, what, detail, code);
function rnd(s: string) {
  let h = 2166136261;
  for (const c of s) h = Math.imul(h ^ c.charCodeAt(0), 16777619);
  return ((h >>> 0) % 10_000) / 10_000;
}

/** A layer, and the one it stands on. */
type World = Omit<Layer, "mayDelete" | "mayKeep"> & { on?: string; ms: number };
/** [kind, what a rule calls it, MB, ms, how often a build makes it anew 0..1] */
type Line = [Kind, string, number, number, number];

const NEXT: Line[] = [
  ["base", "FROM node:24-slim", 226, 4100, 0],
  ["system", "apt-get install -y python3 make g++", 318, 21_400, 0.02],
  ["app", "COPY package.json bun.lock ./", 0.4, 90, 0.2],
  ["deps", "bun install --frozen-lockfile", 742, 38_200, 0.2],
  ["app", "COPY . .", 41, 420, 0.95],
  ["app", "bun run build", 288, 64_800, 0.95],
  ["folder", "/app/.next/cache", 913, 0, 0],
  ["folder", "/root/.bun/install/cache", 1240, 0, 0],
];
const BUN: Line[] = [
  ["base", "FROM oven/bun:1.3-slim", 164, 3200, 0],
  ["system", "apt-get install -y ffmpeg ca-certificates", 402, 26_300, 0.02],
  ["app", "COPY . .", 18, 300, 0.95],
  ["deps", "bun install --production", 356, 17_900, 0.95],
  ["app", "bun build src/index.ts --target bun", 12, 2300, 0.95],
  ["folder", "/root/.bun/install/cache", 688, 0, 0],
];

const label = (kind: Kind, step: string) => (kind === "folder" ? step.split("/").filter(Boolean).slice(-2).join("/") : step.replace(/^FROM /, ""));

/** Services with a cache of their own (D481): since when, and whether it was cleared. */
const owned = new Map<string, NonNullable<ServiceCache["own"]>>();
export const mockOwnCache = (id: string, cleared: boolean) => void owned.set(id, { since: new Date().toISOString(), cleared, built: false });

let instance: LayersApi | null = null;
export const mockLayers = () => (instance ??= createMockLayers());

export function createMockLayers(): LayersApi {
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  const mode = sessionStorage.getItem("kild.mock.layers") ?? "";
  const member = mode === "member";
  const born = Date.now();

  const place = (r: { id: string; name: string; environmentId: string }) => {
    const env = server.state.environments.find((e) => e.id === r.environmentId)!;
    return { projectId: env.projectId, project: server.state.projects.find((p) => p.id === env.projectId)!.name, serviceId: r.id, service: r.name, environmentId: r.environmentId };
  };
  type Place = ReturnType<typeof place> & { repo: string };
  const builds: Place[] = server.state.environments
    .flatMap((e) => server.state.resources[e.id] ?? [])
    .filter((r) => r.kind === "service" && r.source?.repo)
    .map((r) => ({ ...place(r), repo: r.source!.repo! }));
  const recipe = (s: Place) => (/web/i.test(s.service) ? NEXT : BUN);
  const lastBuild = (s: Place) => born - (0.4 + rnd(`${s.serviceId}last`) * 40) * H;

  let world: World[] = mode === "empty" ? [] : makeWorld();
  let run: LayerCleanup | undefined = { running: false, rules: true, layers: 14, done: 14, deleted: 14, freedBytes: 2.1 * GIB, endedAt: iso(born - 5 * H) };
  let serverRules: Omit<RulesChange, "projectId" | "confirm"> = { rules: [{ id: "previews", previews: true, hours: 336 }, { id: "folders", kind: "folder", hours: 336, maxBytes: 20 * GIB, perProject: true }], limits: { deps: 10 * GIB }, maxAgeMs: 60 * 24 * H, maxBytes: 0, imagesMaxBytes: 0 };
  const projectRules: Record<string, Rule[]> = {};
  const projectAge: Record<string, number> = {};
  const plans = new Map<string, { picks: string[]; confirm: boolean }>();

  function makeWorld(): World[] {
    const out = new Map<string, World>();
    for (const s of builds) {
      const user = (at: number, preview = false) => ({ projectId: s.projectId, project: s.project, serviceId: s.serviceId, service: s.service, environmentId: preview ? `${s.environmentId}_pr42` : s.environmentId, deploymentId: preview ? undefined : `dep_${s.serviceId.slice(4)}_1`, ...(preview ? { preview } : {}), usedAt: iso(at) });
      // Old versions first, the running one last, so that shared layers end with their newest use.
      for (let v = 6; v >= 0; v--) {
        const at = lastBuild(s) - (v ? (v ** 1.9 * 38 + rnd(`${s.serviceId}${v}`) * 30) * H : 0);
        let on: string | undefined;
        let fresh = false;
        for (const [kind, step, mb, ms, often] of recipe(s)) {
          fresh ||= often > 0.5;
          const old = kind === "folder" ? 0 : fresh ? v : often > 0.1 ? Math.floor(v / 3) : 0;
          // The same base and packages are one layer for every service; the same repository shares the rest.
          const scope = kind === "base" || kind === "system" ? "" : kind === "folder" ? step : `${s.repo}/${old}`;
          const id = `${Math.floor(rnd(`${step}${scope}`) * 1e8).toString(36)}${Math.floor(rnd(`${scope}${step}x`) * 1e8).toString(36)}`;
          const had = out.get(id);
          const u = user(at);
          if (had) {
            had.users = [u, ...had.users.filter((x) => x.serviceId !== s.serviceId || x.preview)];
            if (u.usedAt > had.usedAt) had.usedAt = u.usedAt;
          } else
            out.set(id, { cache: CACHE, id, kind, label: label(kind, step), step, command: kind === "folder" ? `--mount=type=cache,target=${step}` : step, bytes: Math.round(mb * MB * (0.85 + rnd(id) * 0.3)), createdAt: iso(at - 2 * H), usedAt: u.usedAt, users: v === 2 && fresh ? [user(at, true)] : [u], ms, ...(on && kind !== "folder" ? { on } : {}) });
          if (kind !== "folder") on = id;
        }
      }
      const src = `src${s.serviceId}`;
      out.set(src, { cache: CACHE, id: src, kind: "source", label: "Build context", step: "local source for context", command: "local source for context", bytes: Math.round((20 + rnd(src) * 60) * MB), createdAt: iso(lastBuild(s)), usedAt: iso(lastBuild(s)), users: [user(lastBuild(s))], ms: 0 });
    }
    const all = [...out.values()];
    if (mode === "many")
      for (let i = 0; all.length < 20_000; i++) {
        const like = all[i % 60]!;
        const { on: _on, ...rest } = like;
        all.push({ ...rest, id: `m${i}`, bytes: Math.round(like.bytes * rnd(`b${i}`) ** 40), usedAt: iso(born - rnd(`u${i}`) ** 2 * 60 * 24 * H) });
      }
    if (mode === "building") for (const l of all.slice(0, 5)) l.busy = true;
    return all;
  }

  // ---------------------------------------------------------------- rules

  const fits = (r: Rule, l: World) =>
    (!r.kind || r.kind === l.kind) && (!r.step || r.step === l.step) && l.users.some((u) => (!r.project || r.project === u.projectId) && (!r.service || r.service === u.serviceId) && (!r.previews || u.preview));
  /** Writes never, pinned and goesAt into every layer, as the server's view has them. */
  function judge(own = projectRules, base = serverRules): Map<string, Rule | undefined> {
    const rules = [...Object.entries(own).flatMap(([project, rs]) => rs.map((r) => ({ ...r, project }))), ...(base.rules ?? [])];
    const by = new Map<string, Rule | undefined>();
    const pinned = new Map<string, World>();
    for (const l of world) for (const r of rules) if (r.never && r.step && fits(r, l) && !((pinned.get(r.id)?.createdAt ?? "") > l.createdAt)) pinned.set(r.id, l);
    for (const l of world) {
      const r = rules.find((x) => fits(x, l) && !(x.never && x.step && pinned.get(x.id) !== l));
      by.set(l.id, r);
      const keep = r ? (r.hours ?? 0) * H : (base.maxAgeMs ?? 0);
      l.never = r?.never || undefined;
      l.pinned = (r?.never && !!r.step) || undefined;
      l.pin = l.pinned && r!.project && r!.service ? { projectId: r!.project, serviceId: r!.service } : undefined;
      l.goesAt = !l.never && keep ? iso(Date.parse(l.usedAt) + keep) : undefined;
    }
    // A layer goes with the one it stands on, unless a rule keeps it.
    const ids = new Map(world.map((l) => [l.id, l]));
    for (const l of world) for (let p = l.on ? ids.get(l.on) : undefined; p && !l.never; p = p.on ? ids.get(p.on) : undefined) if (p.goesAt && l.goesAt && p.goesAt < l.goesAt) l.goesAt = p.goesAt;
    return by;
  }
  const ignores = (l: World, u: Layer["users"][number]) => !["base", "source"].includes(l.kind) && (owned.get(u.serviceId)?.since ?? "") > u.usedAt;
  const seen = (l: World): Layer => {
    const { on: _on, ms: _ms, ...rest } = l;
    rest.users = rest.users.map((u) => (ignores(l, u) ? { ...u, ignored: true } : u));
    const v: Layer = { ...rest, mayDelete: !member, mayKeep: !member && !!(l.pinned ? l.pin : l.users[0]?.serviceId) };
    return clone(member ? { ...v, users: v.users.filter((u) => u.projectId === builds[0]?.projectId), others: v.users.some((u) => u.projectId !== builds[0]?.projectId) || undefined } : v);
  };
  const above = (l: World): World[] => world.filter((x) => x.on === l.id).flatMap((x) => [x, ...above(x)]);
  const groupOf = (l: World, project?: string): string => {
    const mine = member ? l.users.filter((u) => u.projectId === builds[0]?.projectId) : l.users;
    if (!mine.length) return "other";
    const ids = new Set(mine.map((u) => (project ? u.serviceId : u.projectId)));
    return ids.size > 1 || mine.length < l.users.length ? "shared" : [...ids][0]!;
  };
  const inside = (project?: string) => world.filter((l) => !project || l.users.some((u) => u.projectId === project));
  const sum = (ls: Pick<Layer, "bytes">[]) => ls.reduce((n, l) => n + l.bytes, 0);

  /** Whether no layer stays but those a pin or a build holds. */
  const nothingLeft = (gone: Set<World>) => gone.size > 0 && world.every((l) => gone.has(l) || l.never || l.busy);

  /** What stands on a layer that stays keeps it. */
  function plan(sel: LayerSelection): { go: World[]; stays: Stays[]; all: boolean } {
    judge();
    const now = Date.now();
    const asked = new Set<World>();
    const shared = new Set<World>();
    const picked = new Set(sel.layers?.map((l) => l.id));
    for (const l of inside(sel.projectId)) {
      if (picked.size) {
        if (picked.has(l.id)) for (const x of [l, ...above(l)]) asked.add(x);
        continue;
      }
      if (sel.serviceId && !l.users.some((u) => u.serviceId === sel.serviceId)) continue;
      const h = sel.kinds?.[l.kind] ?? sel.unusedHours ?? -1;
      if (h >= 0 && now - Date.parse(l.usedAt) >= h * H) {
        asked.add(l);
        if (l.users.some((u) => (sel.serviceId ? u.serviceId !== sel.serviceId : sel.projectId && u.projectId !== sel.projectId))) shared.add(l);
      }
    }
    const why = new Map<World, Stays["why"]>();
    for (const l of asked) {
      const w = mode === "outside" ? "outside" : l.busy ? "busy" : l.never ? "rule" : shared.has(l) ? "shared" : member ? "rights" : undefined;
      if (w) why.set(l, w);
    }
    const byId = new Map(world.map((l) => [l.id, l]));
    for (const l of world) if (!asked.has(l) || why.has(l)) for (let p = l.on ? byId.get(l.on) : undefined; p; p = p.on ? byId.get(p.on) : undefined) if (asked.has(p) && !why.has(p)) why.set(p, "below");
    const stays: Stays[] = [];
    for (const [l, w] of why) {
      const s = stays.find((x) => x.why === w);
      if (s) [s.layers, s.bytes] = [s.layers + 1, s.bytes + l.bytes];
      else stays.push({ why: w, layers: 1, bytes: l.bytes, label: l.label });
    }
    const go = [...asked].filter((l) => !why.has(l));
    return { go, stays, all: nothingLeft(new Set(go)) };
  }
  const tell = (cleanup: LayerCleanup) => server.publish("instance", "cache.changed", "layers", { case: "json", value: jsonBytes({ building: mode === "building", cleanup }) }, false);
  async function remove(ids: string[], rules: boolean) {
    const gone = world.filter((l) => ids.includes(l.id));
    const now: LayerCleanup = { running: true, rules, layers: gone.length, done: 0, deleted: 0, freedBytes: 0 };
    run = now;
    tell(now);
    for (let i = 0; i < gone.length; i += Math.max(1, Math.ceil(gone.length / 8))) {
      await sleep(110);
      const part = gone.slice(i, i + Math.ceil(gone.length / 8));
      now.done += part.length;
      now.deleted += part.length;
      now.freedBytes += sum(part);
      tell(now);
    }
    world = world.filter((l) => !ids.includes(l.id));
    run = { ...now, running: false, endedAt: iso(Date.now()) };
    tell(run);
    return { deleted: gone.length, freedBytes: sum(gone), kept: ids.length - gone.length };
  }
  const preview = (go: World[], stays: Stays[], total: World[], all: boolean): LayerPreview => {
    const slow = new Map<string, LayerPreview["slower"][number]>();
    for (const l of go)
      for (const u of l.users) {
        const s = builds.find((b) => b.serviceId === u.serviceId);
        if (!s || u.preview || !l.ms || Date.parse(u.usedAt) < lastBuild(s)) continue; // an older one's layer is of no use to the next build
        const x = slow.get(u.serviceId) ?? { projectId: u.projectId, project: u.project, serviceId: u.serviceId, service: u.service, ms: 0 };
        slow.set(u.serviceId, { ...x, ms: x.ms + l.ms });
      }
    const token = go.length ? `clean_${Math.random().toString(36).slice(2)}` : undefined;
    if (token) plans.set(token, { picks: go.map((l) => l.id), confirm: all });
    return { token, until: iso(Date.now() + 15 * 60_000), layers: go.length, bytes: sum(go), total: total.length, leftBytes: sum(total) - sum(go), items: [...go].sort((a, b) => b.bytes - a.bytes).slice(0, 50).map(seen), stays, slower: [...slow.values()].filter((x) => x.ms >= 1000).sort((a, b) => b.ms - a.ms).slice(0, 5), ...(all ? { confirm: CONFIRM } : {}) };
  };
  const rulesOf = (projectId?: string): LayerRulesView => ({ rules: clone(projectId ? (projectRules[projectId] ?? []) : (serverRules.rules ?? [])), limits: projectId ? {} : { ...serverRules.limits }, maxAgeMs: projectAge[projectId ?? ""] ?? serverRules.maxAgeMs ?? 0, maxAgeOwn: !projectId || projectId in projectAge, maxBytes: projectId ? 0 : (serverRules.maxBytes ?? 0), imagesMaxBytes: serverRules.imagesMaxBytes ?? 0, builderBytes: 60 * GIB, savedMaxBytes: 20 * GIB, editable: !member, nextSweep: iso(born + 6 * H) });
  const effect = (c: RulesChange) => {
    const own = c.projectId && c.rules ? { ...projectRules, [c.projectId]: c.rules } : projectRules;
    judge(own, c.projectId ? serverRules : { ...serverRules, ...c });
    const gone = new Set(world.filter((l) => !l.busy && l.goesAt && Date.parse(l.goesAt) <= Date.now()));
    for (const [kind, limit] of Object.entries((!c.projectId && c.limits) || serverRules.limits || {})) {
      const left = world.filter((l) => l.kind === kind && !gone.has(l)).sort((a, b) => a.usedAt.localeCompare(b.usedAt));
      for (let n = sum(left); limit && n > limit && left.length; ) {
        const l = left.shift()!;
        if (l.never || l.busy) continue;
        gone.add(l);
        n -= l.bytes;
      }
    }
    // What stands on one that goes goes too, and one under a layer that is held stays.
    const ids = new Map(world.map((l) => [l.id, l]));
    const down = (l: World) => {
      const out: World[] = [];
      for (let p = l.on ? ids.get(l.on) : undefined; p; p = p.on ? ids.get(p.on) : undefined) out.push(p);
      return out;
    };
    const held = new Set(world.filter((l) => l.never || l.busy).flatMap((l) => [l, ...down(l)]));
    const out = world.filter((l) => !held.has(l) && (gone.has(l) || down(l).some((p) => gone.has(p) && !held.has(p))));
    judge(); // the saved rules again
    return out;
  };

  /** The unused images over the limit, those pulled longest ago first, as the server picks them. */
  async function imagesOver(limit = serverRules.imagesMaxBytes ?? 0) {
    if (!limit) return [];
    const v = await cache.images();
    const out = [];
    let left = v.totalBytes;
    for (const im of [...v.images].sort((a, b) => (a.createdAt ?? "").localeCompare(b.createdAt ?? ""))) {
      if (left <= limit) break;
      if (im.inUse || im.neededBy?.length) continue;
      out.push(im);
      left -= im.sizeBytes;
    }
    return out;
  }

  async function wait(ms: number) {
    await sleep(ms);
    if (mode === "error") throw fail(503, "Couldn't read the layers", "The builder did not answer within 2m (cache.layers.timeout). Look at its logs in Settings › Components, then try again.", "component_unavailable");
  }

  return {
    async map(project) {
      await wait(220);
      judge();
      const ls = inside(project);
      const top = new Set([...ls].sort((a, b) => b.bytes - a.bytes).slice(0, TOP));
      const by = new Map<string, World[]>();
      for (const l of ls) {
        const id = groupOf(l, project);
        const xs = by.get(id);
        if (xs) xs.push(l);
        else by.set(id, [l]);
      }
      const groups = [...by].map(([id, xs]): LayerGroup => {
        const days = new Map<number, { usedAt: string; bytes: number; layers: number }>();
        for (const l of xs) {
          if (top.has(l) && id !== "other") continue;
          const d = Math.floor((born - Date.parse(l.usedAt)) / (24 * H));
          const x = days.get(d) ?? { usedAt: l.usedAt, bytes: 0, layers: 0 };
          days.set(d, { usedAt: x.usedAt > l.usedAt ? x.usedAt : l.usedAt, bytes: x.bytes + l.bytes, layers: x.layers + 1 });
        }
        const u = xs[0]!.users.find((x) => (project ? x.serviceId : x.projectId) === id);
        return { id, mayDelete: !member && id !== "shared" && id !== "other", name: id === "shared" ? (project ? "Shared between services" : "Shared") : id === "other" ? "Projects you can't see" : project ? u!.service : u!.project, bytes: sum(xs), layers: xs.length, top: id === "other" ? [] : xs.filter((l) => top.has(l)).sort((a, b) => b.bytes - a.bytes).map(seen), rest: [...days.values()] };
      });
      const last = (id: string) => (id === "other" ? 2 : id === "shared" ? 1 : 0);
      groups.sort((a, b) => last(a.id) - last(b.id) || b.bytes - a.bytes);
      const kinds = (["base", "system", "deps", "folder", "app", "source"] as const).map((kind) => ({ kind, bytes: sum(ls.filter((l) => l.kind === kind)), layers: ls.filter((l) => l.kind === kind).length })).filter((k) => k.layers);
      return clone({
        admin: !member,
        bytes: sum(ls),
        layers: ls.length,
        limitBytes: serverRules.maxBytes || 60 * GIB,
        groups,
        kinds,
        caches: mode === "empty" ? [] : [{ id: CACHE, machine: "server", name: "", bytes: sum(world), layers: world.length, limitBytes: serverRules.maxBytes || 60 * GIB, running: mode !== "stopped", outside: mode === "outside", busy: mode === "building", readAt: iso(mode === "stopped" ? born - 3 * H : Date.now()) }],
        cleanup: run,
        nextSweep: iso(born + 6 * H),
      });
    },
    async list(i) {
      await wait(160);
      judge();
      const q = i.q?.toLowerCase();
      const now = Date.now();
      const all = inside(i.projectId).filter((l) => (!i.serviceId || l.users.some((u) => u.serviceId === i.serviceId)) && (!i.kind || l.kind === i.kind) && (!q || `${l.label} ${l.command} ${l.users.map((u) => u.service).join(" ")}`.toLowerCase().includes(q)) && (!i.unusedHours || now - Date.parse(l.usedAt) >= i.unusedHours * H));
      const shown = all.filter((l) => groupOf(l) !== "other").sort((a, b) => (i.sort === "used" ? a.usedAt.localeCompare(b.usedAt) : b.bytes - a.bytes));
      const at = i.offset ?? 0;
      return { items: shown.slice(at, at + 100).map(seen), total: shown.length, bytes: sum(shown), next: at + 100 < shown.length ? at + 100 : undefined, hidden: all.length - shown.length || undefined };
    },
    async layer(_, id) {
      await wait(120);
      const by = judge();
      const l = world.find((x) => x.id === id);
      if (!l) throw fail(404, "This layer is gone", "It was deleted, or a newer build replaced it. Reload the page.", "layer_gone");
      const up = above(l);
      const below: Layer[] = [];
      for (let p = world.find((x) => x.id === l.on); p; p = world.find((x) => x.id === p!.on)) below.push(seen(p));
      const r = by.get(id);
      return {
        layer: seen(l),
        above: up.length,
        aboveBytes: sum(up),
        below,
        builds: 20,
        reused: l.kind === "folder" ? 20 : Math.round(20 * (1 - (recipe(builds[0]!).find((x) => x[1] === l.step)?.[4] ?? 0.4))),
        savesMs: l.ms,
        share: l.bytes / Math.max(1, sum(world)),
        rule: mode === "outside" ? "Its BuildKit's own rules decide" : !r ? "Everything else" : r.never ? (r.step ? "Pinned" : "Never deleted") : r.hours ? `Kept for ${r.hours / 24} days after the last use` : "Kept until the space is needed",
        ruleAt: r?.project,
        mayDelete: !member && mode !== "outside" && !l.never && !l.busy,
        whyNot: mode === "outside" ? "This BuildKit is not Kild's (buildkitAddress). Delete it where that runs: buildctl prune." : member ? "You need the Deploy right on every project that uses it. Ask an owner of the project." : l.busy ? "A build uses it right now. Try again when it has ended." : l.never ? "A rule keeps it for good. Unpin it, or change the rule, first." : undefined,
      };
    },
    async services() {
      await wait(160);
      if (mode === "empty") return [];
      return builds.map((s): LayerService => ({ projectId: s.projectId, project: s.project, serviceId: s.serviceId, service: s.service, bytes: sum(world.filter((l) => l.users.some((u) => u.serviceId === s.serviceId))), ignoredBytes: sum(world.filter((l) => l.users.some((u) => u.serviceId === s.serviceId && ignores(l, u)))) || undefined, builds: 24, reused: s.repo.includes("web") ? 0.62 : 0.41, lastBuildAt: iso(lastBuild(s)), mayDelete: !member })).sort((a, b) => b.bytes - a.bytes);
    },
    async steps(i) {
      await wait(180);
      judge();
      const s = builds.find((b) => b.serviceId === i.serviceId);
      if (!s) throw fail(404, "Service not found", "It may have been deleted. Refresh the page.");
      const n = Math.min(24, i.builds);
      const lines = recipe(s);
      // Where each build stopped reusing: at the source nearly always, sometimes earlier, never for a rebuild of the same commit.
      const from = Array.from({ length: n }, (_, b) => {
        const x = rnd(`${s.serviceId}/${b}`);
        const src = lines.findIndex(([, step]) => step === "COPY . .");
        const lock = lines.findIndex(([, step]) => step.startsWith("COPY package.json"));
        return b < n - 1 && x > 0.88 ? 99 : lock > 0 && x < 0.18 ? lock : b === 0 ? 0 : src;
      });
      const cell = (b: number, row: number) => (row >= from[b]! ? "ran" : "reused");
      const own = (step: string) => (projectRules[s.projectId] ?? []).find((r) => r.service === s.serviceId && r.step === step);
      const steps = lines.map(([kind, step, , ms], row): StepRow => {
        const l = world.filter((x) => x.step === step && x.users.some((u) => u.serviceId === s.serviceId)).sort((a, b) => b.usedAt.localeCompare(a.usedAt))[0];
        const r = own(step);
        return { kind, step, label: label(kind, step), command: kind === "folder" ? `--mount=type=cache,target=${step}` : step, bytes: l?.bytes ?? 0, layer: l && { cache: l.cache, id: l.id }, ignored: l?.users.some((u) => u.serviceId === s.serviceId && ignores(l, u)) || undefined, tookMs: ms, cells: kind === "folder" ? [] : from.map((_, b) => cell(b, row)), keep: r ? (r.never ? "always" : "hours") : "default", hours: r?.hours, defaultHours: kind === "folder" ? 336 : 1440 };
      });
      const row = from[n - 1]!;
      const saved = steps.reduce((t, r) => t + r.cells.filter((c) => c === "reused").length * r.tookMs, 0);
      const cells = steps.flatMap((r) => r.cells);
      const locks = steps[row]?.step.startsWith("COPY package.json");
      const files = locks ? ["package.json", "bun.lock"] : ["src/app/page.tsx", "src/app/layout.tsx", "src/lib/session.ts", "README.md"];
      return {
        projectId: s.projectId,
        project: s.project,
        serviceId: s.serviceId,
        service: s.service,
        architecture: i.architecture || "amd64",
        architectures: ["amd64"],
        environmentId: s.environmentId,
        environments: [{ id: s.environmentId, name: server.state.environments.find((e) => e.id === s.environmentId)!.name }],
        builds: from.map((f, b) => ({ deploymentId: `dep_${s.serviceId.slice(4)}_${n - b}`, environmentId: s.environmentId, commit: Math.floor(rnd(`${s.serviceId}c${b}`) * 0xfffffff).toString(16).padStart(7, "0"), branch: "main", startedAt: iso(lastBuild(s) - (n - 1 - b) * 9 * H), durationMs: 4000 + lines.filter(([k], r) => k !== "folder" && r >= f).reduce((n, x) => n + x[3], 0) })),
        steps,
        bytes: sum(world.filter((l) => l.users.some((u) => u.serviceId === s.serviceId))),
        reused: cells.filter((c) => c === "reused").length / Math.max(1, cells.length),
        savedMs: saved,
        broke: steps[row] && { why: "files", row, files, total: locks ? 2 : 7, commit: "4c1f0aa", extraMs: lines.filter(([k], r) => k !== "folder" && r >= row).reduce((n, x) => n + x[3], 0) },
        tip: recipe(s) === BUN ? `${steps[3]!.cells.filter((c) => c === "ran").length} of ${n} builds ran "bun install --production" again, because all files are copied before it. Copy the lock file first, install, then copy the rest.` : undefined,
        mayKeep: !member,
        mayDelete: !member,
      } satisfies StepsView;
    },
    async preview(sel) {
      await wait(140);
      const { go, stays, all } = plan(sel);
      return preview(go, stays, inside(sel.projectId), all);
    },
    async cleanup(token, confirm) {
      await wait(60);
      const p = plans.get(token);
      if (!p) throw fail(410, "This preview is too old", "Make a new one and start from that. How long one is good for is cache.layers.preview_ttl.", "preview_gone");
      if (p.confirm && confirm?.trim() !== CONFIRM) throw fail(422, "This deletes every layer", `The next build of every service starts from nothing. Type "${CONFIRM}" to go on.`, "confirm_mismatch");
      if (run?.running) throw fail(409, "A clean-up is already running", "Wait until it has ended, then look at the preview again.", "cleanup_running");
      plans.delete(token);
      return remove(p.picks, false);
    },
    async rules(projectId) {
      await wait(140);
      return rulesOf(projectId);
    },
    async previewRules(c) {
      await wait(140);
      const gone = effect(c);
      const images = c.projectId ? [] : await imagesOver(c.imagesMaxBytes);
      return { images: images.length, imageBytes: images.reduce((n, x) => n + x.sizeBytes, 0), layers: gone.length, bytes: sum(gone), items: gone.sort((a, b) => b.bytes - a.bytes).slice(0, 20).map(seen), ...(nothingLeft(new Set(gone)) ? { confirm: CONFIRM } : {}) };
    },
    async saveRules(c) {
      await wait(200);
      if (member) throw fail(403, "You may not change these rules", "Only an administrator of this server can. Ask one to do it.", "forbidden");
      const gone = effect(c).map((l) => l.id);
      if (c.projectId) {
        if (c.rules) projectRules[c.projectId] = clone(c.rules);
        if (c.maxAgeMs !== undefined) projectAge[c.projectId] = c.maxAgeMs;
      } else serverRules = { ...serverRules, ...clone(Object.fromEntries((["rules", "limits", "maxAgeMs", "maxBytes", "imagesMaxBytes"] as const).filter((k) => c[k] !== undefined).map((k) => [k, c[k]]))) };
      if (gone.length) setTimeout(() => void remove(gone, true), 900);
      if (!c.projectId) for (const im of await imagesOver()) await cache.removeImage(im.ref, im.namespace);
      return rulesOf(c.projectId);
    },
    async keep(i) {
      await wait(120);
      if (member) throw fail(403, "You may not change what is kept", "You need the Manage right on this project. Ask its owner.", "forbidden");
      const rest = (projectRules[i.projectId] ?? []).filter((r) => r.service !== i.serviceId || r.step !== i.step);
      const rule: Rule = { id: `keep-${i.serviceId}-${i.step}`, service: i.serviceId, step: i.step, ...(i.keep === "always" ? { never: true } : { hours: i.hours }) };
      projectRules[i.projectId] = i.keep === "default" ? rest : [rule, ...rest];
    },
    async service(id) {
      await wait(120);
      const r = server.headResource(id);
      const mine = world.filter((l) => l.users.some((u) => u.serviceId === id && !ignores(l, u)));
      return { on: r?.config?.buildCache !== "off", setBy: ["on", "off"].includes(String(r?.config?.buildCache)) ? "service" : "setting", default: true, own: owned.get(id), noBuild: r?.source?.image && !r.source.repo ? "This service runs an image, so nothing is built" : undefined, bytes: sum(mine), mayDeploy: !member };
    },
    async previewClear(id) {
      await wait(200);
      const s = builds.find((b) => b.serviceId === id);
      const { go, stays } = plan({ serviceId: id, unusedHours: 0 });
      const p = preview(go, stays, world, false);
      const token = p.token ?? `clean_${Math.random().toString(36).slice(2)}`;
      plans.set(token, { picks: go.map((l) => l.id), confirm: false });
      return { layers: { ...p, token }, savedBytes: s ? 386 * MB : 0, savedEntries: s ? 2 : 0, machines: s ? ["builder-1"] : [], problems: [] };
    },
    async clear(id, token) {
      const p = plans.get(token);
      if (!p) throw fail(410, "This preview is too old", "Make a new one and start from that. How long one is good for is cache.layers.preview_ttl.", "preview_gone");
      plans.delete(token);
      const f = await remove(p.picks, false);
      mockOwnCache(id, true);
      return { layers: f.deleted, freedBytes: f.freedBytes + 386 * MB, problems: [] };
    },
    async share(id) {
      await wait(120);
      owned.delete(id);
    },
  };
}

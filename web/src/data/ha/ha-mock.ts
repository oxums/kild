// The in-browser backend of high availability (?mock=1), faithful to core/pgha
// over the machines of @/nodes/mock: a conversion ticks through its steps, its
// members, voters and addresses become resources, and every change is said
// with database.ha.updated.
//
// Some time after a group is ready its primary's machine goes silent, once.
// With three machines another member takes over by itself; with the two there
// are at first nobody does until someone presses Promote. An image with
// "postgis" lacks an extension, one with "-broken" does not start and is undone.
import { ApiError } from "@/api/api";
import type { ID, Resource } from "@/api/types";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import type { Node } from "@/nodes/api";
import { mockNodes } from "@/nodes/mock";
import { bestOf, follows, levelWith, size, type HaApi, type HaInput, type HaLevel, type HaMember, type HaOp, type HaPlan, type HaState } from "./ha-logic";

const MB = 2 ** 20;
const DAY = 24 * 3_600_000;
const WINDOW = 7 * DAY; // pgha.revert.window
const MAX_LAG = MB; // pgha.max_lag_on_failover
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const iso = (ms = Date.now()) => new Date(ms).toISOString();

let instance: HaApi | null = null;
export function mockHa(): HaApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockHa(server, () => mockNodes().machines()));
}

type Kind = HaOp["kind"];
const OPS: Record<Kind, { title: string; steps: string[] }> = {
  convert: { title: "Making it highly available", steps: ["backup", "check", "voters", "stop", "start", "copy"] },
  arrange: { title: "Arranging the group again", steps: ["voters", "stop", "start", "copy"] },
  switchover: { title: "Switching over", steps: ["voters", "stop", "start", "copy"] },
  promote: { title: "Promoting", steps: ["voters", "stop", "start", "copy"] },
  restore: { title: "Starting from the restored data", steps: ["voters", "stop", "start", "copy"] },
  revert: { title: "Going back to a single Postgres", steps: ["stop", "clean", "single"] },
  delete: { title: "Deleting the group", steps: ["gone"] },
};
const STEPS: Record<string, [title: string, during?: string]> = {
  backup: ["Back up", "1.4 GiB, on the way to the backup destination"],
  check: ["Check"],
  voters: ["Start voters"],
  stop: ["Stop cleanly", "Writes stop now"],
  start: ["Start the primary"],
  copy: ["Copy to the replicas", "1.4 GiB to copy"],
  move: ["Switch over"],
  clean: ["Tidy up"],
  single: ["Start alone"],
  gone: ["Delete what is left"],
};

interface Group {
  ready: boolean;
  level: HaLevel;
  sync: boolean;
  /** Counts the arrangements: every one has new voters. */
  gen: number;
  members: HaMember[];
  voters: { id: ID; name: string; node: ID; nodeName: string }[];
  /** "": nobody. */
  primary: ID;
  /** The machine that went silent. */
  gone?: ID;
  /** Its one failover was played. */
  played: boolean;
  failover: HaState["failover"];
  op: HaOp | null;
  last: HaOp | null;
  until: number;
}

export function createMockHa(server: MockServer, machines: () => Node[], opts: { latency?: number; step?: number; quiet?: number } = {}): HaApi {
  const latency = opts.latency ?? 160;
  const step = opts.step ?? 2200;
  const quiet = opts.quiet ?? 25_000;
  const groups: Record<ID, Group> = {};
  const no = (status: number, code: string, what: string, why: string, fix: string) => new ApiError(status, what, `${why} Fix: ${fix}`, code);

  // The server last: a machine that goes silent in this story is not the one that answers.
  const usable = () => machines().filter((n) => n.usable && n.role !== "builds").sort((a, b) => Number(a.server) - Number(b.server));
  const where = (id: ID) => machines().find((n) => n.id === id);
  const label = (id: ID) => where(id)?.name ?? "a removed machine";
  /** The name on the network: the head has none for one that follows the resource's name. */
  const hostOf = (id: ID) => server.findResource(id).resource.hostname;

  /** Which machines get what, the primary's first. */
  function layout(have: ID[], replicas: number) {
    const ids = [...new Set([...have.filter((id) => where(id)?.usable), ...usable().map((n) => n.id)])];
    const level = levelWith(ids.length);
    if (level !== "process" && replicas >= ids.length)
      throw no(409, "not_enough_machines", `${replicas + 1} copies need ${replicas + 1} machines`, `${ids.length} can take one now, and two copies on one machine would be lost together.`, `Choose ${ids.length - 1} or fewer, or add a machine: kild nodes add.`);
    return { level, members: level === "process" ? Array.from({ length: replicas + 1 }, () => ids[0]!) : ids.slice(0, replicas + 1), voters: level === "automatic" ? ids.slice(0, 3) : ids.slice(0, 1) };
  }

  const member = (id: ID, name: string, node: ID, volume: ID, as: Partial<HaMember> = {}): HaMember => ({ id, name, node, nodeName: label(node), nodeGone: false, region: where(node)?.region, role: "replica", state: "creating replica", lagBytes: null, sync: false, timeline: 1, volume, waits: false, ...as });

  /** What a page of before left behind: the resources are kept over a reload, this record is not. */
  function group(id: ID): Group | undefined {
    const db = server.headResource(id);
    if (groups[id] && !groups[id].op && groups[id].ready && !db?.ha) delete groups[id]; // deleted
    if (groups[id] || !db?.ha) return groups[id];
    const parts = (server.state.resources[db.environmentId] ?? []).filter((r) => r.ha?.of === id);
    const copies = parts.filter((r) => r.ha!.part === "member");
    const at = usable();
    return (groups[id] = {
      ready: true,
      level: levelWith(at.length),
      sync: false,
      gen: 1,
      members: [db, ...copies].map((r, i) => member(r.id, `${hostOf(id)}-${i + 1}`, at[i % at.length]!.id, r.volumes[0]?.id ?? "", { state: i ? "streaming" : "running", lagBytes: i ? 0 : null })),
      voters: parts.filter((r) => r.ha!.part === "voter").map((r, i) => ({ id: r.id, name: r.hostname, node: at[i % at.length]!.id, nodeName: at[i % at.length]!.name })),
      primary: id,
      played: true,
      failover: null,
      op: null,
      last: null,
      until: Date.now() + WINDOW,
    });
  }

  function health(g: Group): Pick<HaState, "health" | "headline" | "detail"> {
    if (g.op) return g.op.undoing ? { health: "moving", headline: "Going back to what was", detail: "A step did not work." } : { health: "moving", headline: g.op.title, detail: "" };
    if (!g.primary) {
      if (g.level !== "manual") return { health: "moving", headline: "Failing over", detail: "The members choose a new primary. That takes up to 30s after the old one went silent." };
      return { health: "down", headline: "No primary: writes fail", detail: `${g.members.find((m) => m.node === g.gone)?.name} does not answer. If it stays away, promote the other member.` };
    }
    const waiting = g.members.filter((m) => m.id !== g.primary && !follows(m)).map((m) => m.name);
    if (waiting.length === g.members.length - 1) return { health: "unprotected", headline: "Works, but nothing can take over", detail: `No replica has the data: ${waiting.join(", ")}.` };
    if (waiting.length) return { health: "degraded", headline: "Works, with less protection", detail: `Not ready to take over: ${waiting.join(", ")}.` };
    return { health: "ok", headline: "Healthy", detail: g.level === "automatic" ? "Fails over by itself." : g.level === "manual" ? (where(g.members.find((m) => m.id === g.primary)?.node ?? "")?.server ? "The primary is on Kild's own machine: if that dies, nobody can press Promote. Switch over to cover both." : "When the primary's machine dies, you press Promote.") : "Survives a crashed process, not a dead machine." };
  }

  function view(id: ID): HaState {
    const g = group(id);
    const n = usable().length;
    const most = Math.max(1, n - 1);
    const base = { enabled: true, group: !!g, op: g?.op ?? null, last: g?.last ?? null, failsafe: false, watchdog: false, maxLagBytes: MAX_LAG, at: iso() };
    if (!g?.ready)
      return clone({
        ...base,
        group: !!g?.op,
        offer: {
          level: levelWith(n),
          machines: n,
          replicas: 1,
          most,
          synchronous: false,
          why:
            n >= 3
              ? `${n} machines: it fails over by itself.`
              : n === 2
                ? "2 machines: when one dies, you press Promote. With a third, which may hold nothing but a vote, it fails over by itself."
                : "1 machine: it survives a crashed process, not a dead machine. Add machines first: kild nodes add.",
        },
        level: "",
        health: g?.op ? "moving" : "",
        headline: g?.op?.title,
        detail: g?.op ? "The database serves as before until it restarts once." : undefined,
        synchronous: false,
        members: [],
        voters: [],
        needed: 0,
        failover: null,
        revert: null,
        certificates: null,
      });
    const host = hostOf(id);
    const best = levelWith(n);
    const better = g.level !== best && (best === "automatic" || g.level === "process");
    return clone({
      ...base,
      ...health(g),
      offer: null,
      level: g.level,
      primary: g.primary || undefined,
      writeAddress: `${host}.internal:5432`,
      readAddress: `${host}-ro.internal:5432`,
      synchronous: g.sync,
      // Like the server: the primary first.
      members: g.members.map((m) => ({ ...m, nodeGone: m.node === g.gone, role: m.id === g.primary ? ("primary" as const) : ("replica" as const), sync: g.sync && m.id !== g.primary && follows(m) })).sort((a, b) => Number(b.id === g.primary) - Number(a.id === g.primary)),
      voters: g.voters.map((v) => ({ ...v, ok: v.node !== g.gone })),
      needed: Math.floor(g.voters.length / 2) + 1,
      failover: g.failover,
      revert: { allowed: !g.op && Date.now() < g.until, until: iso(g.until), volumes: [...g.members, ...g.voters].filter((p) => p.id !== (g.primary || g.members[0]!.id)).map((p) => p.name) },
      improve: better ? (best === "automatic" ? "There are three machines now: arranged again, it fails over by itself." : "There is a second machine now: arranged again, it survives the loss of one.") : undefined,
      certificates: { until: iso(Date.now() + 300 * DAY) },
    });
  }

  function changed(id: ID) {
    const db = server.headResource(id);
    if (db) server.publish(`env.${db.environmentId}`, "database.ha.updated", id, { case: "json", value: jsonBytes(view(id)) }, false);
  }

  // ---------------------------------------------------------------- the parts as resources

  function add(db: Resource, part: NonNullable<Resource["ha"]>["part"], name: string, hostname: string, at: number, volume?: ID): ID {
    const id = server.newId("res");
    const row = (more: Partial<Resource>): Resource => ({ id, environmentId: db.environmentId, kind: "service", name, hostname, icon: db.icon, internalHost: hostname && `${hostname}.internal`, position: { x: db.position.x + 340 * (1 + (at % 3)), y: db.position.y + 190 * Math.floor(at / 3) }, volumes: [], references: [], config: part === "member" ? clone(db.config ?? {}) : {}, ha: { of: db.id, part }, ...more });
    const list = server.state.resources[db.environmentId]!;
    const had = db.volumes[0];
    const sizeBytes = server.findResource(db.id).resource.volumes[0]?.sizeBytes ?? 0;
    if (volume) list.push(row({ id: volume, kind: "volume", name: `${name} data`, hostname: "", internalHost: "", icon: { kind: "lucide", value: "hard-drive" }, config: { sizeBytes }, usedBytes: part === "voter" ? 24 * MB : had?.usedBytes, sizeBytes, ha: { of: db.id, part: "volume" } }));
    list.push(row({ kind: part === "member" ? "database" : "service", source: { image: part === "member" ? db.source?.image : part === "voter" ? "quay.io/coreos/etcd:v3.6" : "haproxy:3.2" }, volumes: volume ? [{ id: volume, name: `${name} data`, mountPath: part === "voter" ? "/data" : (had?.mountPath ?? "/var/lib/postgresql/data"), usedBytes: 0, sizeBytes }] : [] }));
    server.state.variables[id] = [];
    return id;
  }
  function drop(envId: ID, gone: (r: Resource) => boolean) {
    const list = server.state.resources[envId]!;
    for (const r of list.filter(gone)) {
      list.splice(list.indexOf(r), 1);
      for (const d of server.state.deployments) if (d.resourceId === r.id && d.state === "active") server.setDeployment(d, "removed", "Its group does not need it any more");
    }
  }

  /** Makes a layout real: members that stay keep their data, the voters are new. */
  function seat(id: ID, g: Group, l: ReturnType<typeof layout>, first: ID) {
    const db = server.headResource(id)!;
    const host = hostOf(id);
    const fresh: ID[] = [];
    server.mutateEnv(db.environmentId, () => {
      const list = server.state.resources[db.environmentId]!;
      if (!db.ha) {
        db.ha = { of: id, part: "database" };
        const vol = list.find((r) => r.id === db.volumes[0]?.id);
        if (vol) vol.ha = { of: id, part: "volume" };
        fresh.push(add(db, "proxy", `${db.name} address`, `${host}-address`, 7), add(db, "reader", `${db.name} read-only address`, `${host}-ro`, 8));
      }
      const had = [...g.members].sort((a, b) => Number(b.id === first) - Number(a.id === first));
      const names = new Set(had.map((m) => m.name));
      g.members = l.members.map((node, i) => {
        if (had[i]) return Object.assign(had[i], { node, nodeName: label(node) });
        let n = 1;
        while (names.has(`${host}-${n}`)) n++;
        names.add(`${host}-${n}`);
        const volume = server.newId("vol");
        const made = add(db, "member", `${db.name} ${n}`, `${host}-${n}`, n, volume);
        fresh.push(made);
        return member(made, `${host}-${n}`, node, volume);
      });
      const keep = new Set([id, ...g.members.flatMap((m) => [m.id, m.volume])]);
      drop(db.environmentId, (r) => r.ha?.of === id && !keep.has(r.id) && !["proxy", "reader"].includes(r.ha.part) && r.id !== db.volumes[0]?.id);
      g.gen++;
      g.voters = l.voters.map((node, i) => {
        const name = `${host}-g${g.gen}-voter-${i + 1}`;
        const made = add(db, "voter", `${db.name} voter ${i + 1}`, name, 3 + i, server.newId("vol"));
        fresh.push(made);
        return { id: made, name, node, nodeName: label(node) };
      });
      g.level = l.level;
    });
    for (const r of fresh) server.createDeployment(r, { title: "Part of a high-availability group" });
  }

  /** Runs an operation through its steps, with what each of them does. False: it did not work, and all is as before. */
  async function drive(id: ID, g: Group, kind: Kind, to: string | undefined, does: Record<string, () => void>, steps = OPS[kind].steps): Promise<boolean> {
    const op: HaOp = { kind, title: OPS[kind].title, to, steps: steps.map((name) => ({ name, title: STEPS[name]![0], state: "pending" as const })), startedAt: iso(), doneAt: null, undoing: false, error: null };
    g.op = op;
    changed(id);
    for (const s of op.steps) {
      Object.assign(s, { state: "running", message: STEPS[s.name]![1] });
      does[s.name]?.();
      changed(id);
      await sleep(step);
      if (kind === "convert" && s.name === "start" && server.headResource(id)?.source?.image?.includes("-broken")) {
        Object.assign(s, { state: "failed", message: undefined });
        Object.assign(op, { undoing: true, error: { code: "not_started", what: "The primary did not start", why: "It ended with code 1: FATAL: could not load library.", fix: "Look at its log, then try again. The database runs as it did before." } });
        changed(id);
        await sleep(step);
        Object.assign(op, { undoing: false, doneAt: iso() });
        Object.assign(g, { op: null, last: op });
        changed(id);
        return false;
      }
      Object.assign(s, { state: "done", message: undefined });
    }
    op.doneAt = iso();
    Object.assign(g, { op: null, last: op });
    changed(id);
    return true;
  }

  const lead = (g: Group, to: ID) => {
    g.primary = to;
    for (const m of g.members) if (m.node !== g.gone) Object.assign(m, { state: m.id === to ? "running" : "streaming", lagBytes: m.id === to ? null : 0, timeline: (m.timeline ?? 0) + 1 });
  };
  const stop = (g: Group) => {
    g.primary = "";
    for (const m of g.members) if (m.node !== g.gone) Object.assign(m, { state: "stopped", lagBytes: null });
  };

  /** The one time its primary's machine goes silent, some time after all is well. */
  async function story(id: ID, g: Group) {
    if (g.played || g.level === "process") return;
    g.played = true;
    await sleep(quiet);
    const old = g.members.find((m) => m.id === g.primary);
    if (groups[id] !== g || g.op || !old) return;
    g.gone = old.node;
    Object.assign(old, { state: "silent", lagBytes: null });
    for (const m of g.members) if (m !== old) m.lagBytes = g.level === "manual" ? 12 * MB : 0;
    g.primary = "";
    changed(id);
    if (g.level === "manual") return; // until someone presses Promote
    await sleep(step * 2);
    const to = bestOf(view(id));
    if (groups[id] !== g || g.op || !to) return;
    lead(g, to.id);
    g.failover = { at: iso(), from: old.name, to: to.name };
    changed(id);
    await back(id, g);
  }
  /** The machine that went silent answers again, and its member follows. */
  async function back(id: ID, g: Group) {
    await sleep(quiet);
    if (groups[id] !== g || g.op || !g.primary || !g.gone) return;
    delete g.gone;
    lead(g, g.primary);
    changed(id);
  }

  // ---------------------------------------------------------------- what is asked for

  function plan(id: ID, input: HaInput): HaPlan {
    const g = group(id);
    const db = server.findResource(id).resource;
    const from = g?.ready ? g.primary : usable()[0]?.id;
    if (!from) throw no(409, "no_primary", "The group has no primary now", "A new arrangement starts from the primary's data, and nobody is one at the moment.", `Wait until the group has chosen one, or promote a member: kild db ha ${db.name} --promote.`);
    const have = g?.ready ? [...g.members].sort((a, b) => Number(b.id === from) - Number(a.id === from)).map((m) => m.node) : [from];
    const l = layout(have, input.replicas || (g?.ready ? g.members.length - 1 : 1));
    const parts = (ids: ID[]) => ids.map((node) => ({ node, nodeName: label(node), region: where(node)?.region }));
    const image = db.source?.image ?? "";
    const lacks = !g?.ready && image.includes("postgis");
    const nodes = (xs: { node: ID }[]) => xs.map((x) => x.node).sort().join();
    return {
      level: l.level,
      members: parts(l.members),
      voters: parts(l.voters),
      findings: lacks ? [{ code: "extensions_missing", what: "The group's image lacks postgis", why: "The database uses that, and a member without it does not start or can't answer.", fix: "Build the group's image on yours and use that: docker build --build-arg BASE=postgis/postgis:17-3.5 -t <registry>/postgres-ha:17 https://github.com/oxums/kild.git#master:images/postgres-ha, then docker push <registry>/postgres-ha:17, then kild config set pgha.image <registry>/postgres-ha:{major}.", blocks: true }] : [],
      image: "cr.hf.co/lu2000luk/kild-postgres-ha:17",
      sizeBytes: db.volumes[0]?.usedBytes ?? 0,
      restarts: !g?.ready || g.level !== l.level || nodes(g.members) !== [...l.members].sort().join() || nodes(g.voters) !== [...l.voters].sort().join(),
    };
  }

  function confirmed(id: ID, input: HaInput, what: string) {
    const name = server.headResource(id)?.name ?? "";
    if (input.confirm?.trim() !== name) throw no(428, "confirm_mismatch", "Type the database's name to confirm", what, `Send confirm: "${name}" (CLI: --yes after reading the prompt).`);
  }

  function ready(id: ID): Group {
    const g = group(id);
    const name = server.findResource(id).resource.name;
    if (g?.op) throw no(409, "ha_busy", `${name} is being changed already`, `It is at "${g.op.steps.find((s) => s.state === "running")?.name}" of "${g.op.kind}".`, "Wait until that is over, then try again.");
    if (!g?.ready) throw no(409, "not_a_group", `${name} is a single Postgres`, "There is no other member that could take over.", `Make it highly available first: kild db ha ${name} --convert.`);
    return g;
  }

  function target(id: ID, g: Group, to: string | undefined): HaMember {
    const best = to ?? bestOf(view(id))?.id;
    const m = g.members.find((x) => x.id === best || x.name === best);
    if (!m) throw no(409, to ? "no_such_member" : "no_candidate", to ? `${to} is not a member` : "No other member answers", to ? `Its members are ${g.members.map((x) => x.name).join(", ")}.` : "A member has to run and have the data before it can take over.", "Look at the members and their logs, then try again.");
    if (m.id === g.primary) throw no(409, "is_primary", `${m.name} is the primary already`, "There is nothing to switch.", "Choose another member, or leave it out.");
    return m;
  }

  function convert(id: ID, input: HaInput) {
    const g = group(id);
    const name = server.findResource(id).resource.name;
    if (g?.op) ready(id);
    const p = plan(id, input);
    const bad = p.findings.find((f) => f.blocks);
    if (bad) throw no(422, bad.code, bad.what, bad.why, bad.fix);
    const l = { level: p.level as HaLevel, members: p.members.map((x) => x.node), voters: p.voters.map((x) => x.node) };
    const sync = input.synchronous ?? g?.sync ?? false;
    if (g?.ready) {
      const from = g.primary;
      if (!p.restarts) {
        if (sync === g.sync) throw no(409, "nothing_to_change", `${name} is arranged like that already`, "Its members, voters and image are what they would be.", "Add a machine (kild nodes add), or change the number of replicas or pgha.image first.");
        confirmed(id, input, sync ? "Every write waits until a replica has it too. A failover loses nothing that was acknowledged." : "Writes no longer wait for a replica. A failover can lose what the replica did not have yet.");
        g.sync = sync;
        return changed(id);
      }
      confirmed(id, input, `Every member of ${name} restarts once with new voters. Writes stop for about ten seconds.`);
      g.played = false;
      return void drive(id, g, "arrange", g.members.find((m) => m.id === from)?.name, { voters: () => ((g.sync = sync), seat(id, g, l, from)), stop: () => stop(g), start: () => lead(g, from) }).then(() => story(id, g));
    }
    confirmed(id, input, `${name} is backed up, then restarts once as the primary of a group. Writes stop for about ten seconds.`);
    const first = member(id, `${hostOf(id)}-1`, l.members[0]!, server.headResource(id)?.volumes[0]?.id ?? "", { state: "stopped" });
    const now: Group = { ready: false, level: l.level, sync, gen: 0, members: [first], voters: [], primary: "", played: false, failover: null, op: null, last: null, until: Date.now() + WINDOW };
    groups[id] = now;
    void drive(id, now, "convert", first.name, {
      copy: () => {
        seat(id, now, l, id);
        Object.assign(now, { ready: true, primary: id });
        first.state = "running";
      },
    }).then((ok) => {
      if (!ok || groups[id] !== now) return;
      lead(now, id);
      changed(id);
      return story(id, now);
    });
  }

  /** Hands the lead to another member: by the group itself, or with new voters next to it where one voter is all there is. */
  function move(id: ID, g: Group, kind: "switchover" | "promote", to: HaMember) {
    const done = () => {
      if (g.gone) void back(id, g);
      else void story(id, g);
    };
    if (g.level !== "manual") return void drive(id, g, kind, to.name, { move: () => stop(g) }, ["move"]).then(() => (lead(g, to.id), changed(id), done()));
    const l = { level: g.level, members: [to.node, ...g.members.filter((m) => m !== to).map((m) => m.node)], voters: [to.node] };
    void drive(id, g, kind, to.name, { voters: () => seat(id, g, l, to.id), stop: () => stop(g), start: () => lead(g, to.id) }).then(done);
  }

  return {
    async state(id) {
      await sleep(latency);
      return view(server.findResource(id).resource.ha?.of ?? id);
    },
    async act(id, input) {
      await sleep(latency);
      const { resource: r } = server.findResource(id);
      if (r.ha && r.ha.part !== "database") throw no(409, "part_of_group", `${r.name} is a part of a group`, "It is changed as a whole.", `Use the database: kild db ha ${server.headResource(r.ha.of)?.name}.`);
      switch (input.action) {
        case "plan":
          return { plan: clone(plan(id, input)), state: view(id) };
        case "convert":
          convert(id, input);
          break;
        case "switchover": {
          const g = ready(id);
          if (!g.primary) throw no(409, "no_primary", "The group has no primary now", "A switchover hands over from one to the other, and nobody is the primary at the moment.", `Wait until the group has chosen one, or promote a member: kild db ha ${r.name} --promote.`);
          const to = target(id, g, input.to);
          if (!follows(to)) throw no(409, "not_caught_up", `${to.name} does not follow the primary`, "It would have to copy or catch up first, and the switchover would wait for that.", "Wait until it is streaming, or choose another member.");
          confirmed(id, input, `${to.name} becomes the primary. Open connections end, and writes stop for a few seconds.`);
          move(id, g, "switchover", to);
          break;
        }
        case "promote": {
          const g = ready(id);
          const primary = g.members.find((m) => m.id === g.primary);
          if (primary) throw no(409, "primary_answers", `${primary.name} is the primary and answers`, "Promoting another one next to it could make two, and what one of them takes would be lost.", `Use Switch over: kild db ha ${r.name} --switchover. It loses nothing.`);
          const to = target(id, g, input.to);
          if (to.node === g.gone) throw no(409, "member_silent", `${to.name} does not answer`, "Only a member that runs can become the primary.", "Bring its machine back, or choose another member.");
          if (g.gone && g.level === "manual" && !input.machineIsOff)
            throw no(409, "still_on", `Is ${label(g.gone)} really off?`, `Kild can't reach it. If it runs on behind a broken line, ${g.members.find((m) => m.node === g.gone)?.name} goes on taking writes from what is on that machine, and those would be lost.`, `Switch the machine off or cut its power, then confirm that: kild db ha ${r.name} --promote --machine-is-off.`);
          confirmed(id, input, `${to.name} becomes the primary. ${to.lagBytes === null ? `What the old primary took and ${to.name} did not get is lost.` : `When it was last measured, ${to.name} lacked ${size(to.lagBytes)} of the log. That, and what was written since, is lost.`}`);
          move(id, g, "promote", to);
          break;
        }
        case "revert": {
          const g = ready(id);
          const p = g.members.find((m) => m.id === g.primary);
          if (!p) throw no(409, "no_primary", "The group has no primary now", "The single Postgres starts from the primary's data, and nobody is one at the moment.", `Wait until the group has chosen one, or promote a member: kild db ha ${r.name} --promote.`);
          if (Date.now() > g.until) throw no(409, "revert_over", "The time to go back is over", `It ended on ${new Date(g.until).toLocaleDateString()} (pgha.revert.window).`, "To go back all the same: kild config set pgha.revert.window 0, then try again. The data stays what the primary has.");
          confirmed(id, input, `${r.name} stops for about ten seconds and starts alone with the data of ${p.name}. The other members, the voters and their volumes are deleted.`);
          void drive(id, g, "revert", undefined, { stop: () => stop(g) }).then(() => {
            const db = server.headResource(id);
            if (!db || groups[id] !== g) return;
            server.mutateEnv(db.environmentId, () => {
              const vol = server.headResource(db.volumes[0]?.id ?? "");
              if (vol) delete vol.ha;
              delete db.ha;
              drop(db.environmentId, (x) => x.ha?.of === id);
            });
            delete groups[id];
            changed(id);
          });
          break;
        }
      }
      return { plan: null, state: view(id) };
    },
  };
}

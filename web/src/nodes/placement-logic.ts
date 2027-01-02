// Pure helpers of placement (D356): the regions and nodes a service asks for,
// what a card's dots say, why a replica waits and what would help, and what
// moving a volume does, takes and ended with.
import { forGpu, WAITS_FOR_GPU } from "@/gpu/logic";
import { duration } from "@/lib/format";
import type { Need } from "@/needs/api";
import { SERVER } from "./api";
import { clock } from "./logic";
import type { Look, Move, MovePlan, PlacementOptions, ReplicaPlace, VolumePlace } from "./placement-api";

const names = (list: readonly string[]) => (list.length < 2 ? (list[0] ?? "") : `${list.slice(0, -1).join(", ")} and ${list.at(-1)}`);
const plural = (n: number, one: string) => `${n} ${n === 1 ? one : `${one}s`}`;
/** The server's own machine is called "server" everywhere here, like in the project file. */
export const nodeName = (n: { id?: string; node?: string; name: string }) => ((n.id ?? n.node) === SERVER ? "server" : n.name);

// ---------------------------------------------------------------- what a service asks for

/** config.placement. The server replaces it as a whole. */
export interface PlacementValue {
  regions?: Record<string, number>;
  nodes?: string[];
  spread?: "spread" | "pack" | "";
  /** What a node needs to have, whatever the place (D514). */
  required?: Need[];
}
export type Mode = "anywhere" | "regions" | "nodes";

export const asPlacement = (v: unknown): PlacementValue => (v && typeof v === "object" && !Array.isArray(v) ? (v as PlacementValue) : {});

/** Replicas over all regions; undefined while no region is chosen, and the replicas field counts. */
export function regionSum(v: unknown): number | undefined {
  const counts = Object.values(asPlacement(v).regions ?? {});
  return counts.length ? counts.reduce((a, n) => a + n, 0) : undefined;
}

export const modeOf = (v: PlacementValue): Mode => (regionSum(v) !== undefined ? "regions" : v.nodes?.length ? "nodes" : "anywhere");

/** What is saved: nothing at zero and nothing empty, so "Anywhere" leaves no trace in the project file. */
export function clean(v: PlacementValue): PlacementValue | undefined {
  const regions = Object.fromEntries(Object.entries(v.regions ?? {}).filter(([, n]) => n > 0));
  const out: PlacementValue = {
    ...(Object.keys(regions).length > 0 && { regions }),
    ...(v.nodes?.length && { nodes: v.nodes }),
    ...(v.spread && { spread: v.spread }),
    ...(v.required?.length && { required: v.required }),
  };
  return Object.keys(out).length ? out : undefined;
}

/** What a service's settings become when it runs on one machine only: as many replicas as its regions counted. */
export function onlyOn(v: unknown, node: string): { placement: PlacementValue; replicas?: number } {
  const was = asPlacement(v);
  const sum = regionSum(was);
  return { placement: clean({ nodes: [node], spread: was.spread, required: was.required })!, ...(sum !== undefined && { replicas: sum }) };
}

/** "2 in eu-west and 1 in us-east" */
export const regionsText = (v: PlacementValue) =>
  names(
    Object.entries(v.regions ?? {})
      .filter(([, n]) => n > 0)
      .map(([r, n]) => `${n} in ${r}`),
  );

/** The replicas there are, spread over the regions that take work: choosing regions changes no count by itself. */
export function seedRegions(replicas: number, o: PlacementOptions): Record<string, number> {
  const usable = o.regions.filter((r) => r.usable > 0);
  const into = usable.length ? usable : o.regions;
  const out: Record<string, number> = {};
  for (let i = 0; i < Math.max(1, replicas); i++) {
    const r = into[i % into.length];
    if (r) out[r.name] = (out[r.name] ?? 0) + 1;
  }
  return out;
}

export interface RegionRow {
  name: string;
  count: number;
  /** "2 nodes" */
  nodes: string;
  /** It is in the config, and no node is in it. */
  gone: boolean;
  problem?: string;
}

/** Every region a node is in, then the ones only the config still names. */
export function regionRows(v: PlacementValue, o: PlacementOptions): RegionRow[] {
  const known = o.regions.map((r): RegionRow => ({
    name: r.name,
    count: v.regions?.[r.name] ?? 0,
    nodes: plural(r.nodes, "node"),
    gone: false,
    problem: r.usable ? undefined : r.nodes === 1 ? "Its node takes nothing new now" : "None of its nodes takes anything new now",
  }));
  const gone = Object.entries(v.regions ?? {})
    .filter(([name]) => !o.regions.some((r) => r.name === name))
    .map(([name, count]): RegionRow => ({ name, count, nodes: "no node", gone: true, problem: "No node is in this region" }));
  return [...known, ...gone];
}

/** What one region's stepper can go to: all of them together have 1 to max. */
export function stepLimits(v: PlacementValue, region: string, max: number): { min: number; max: number } {
  const others = (regionSum(v) ?? 0) - (v.regions?.[region] ?? 0);
  return { min: others > 0 ? 0 : 1, max: Math.max(0, max - others) };
}

export interface NodeRow {
  id: string;
  name: string;
  on: boolean;
  detail: string;
  gone: boolean;
  problem?: string;
}

/** Every machine, then names in the config that are none. */
export function nodeRows(v: PlacementValue, o: PlacementOptions): NodeRow[] {
  const listed = v.nodes ?? [];
  const known = o.nodes.map((n): NodeRow => ({
    id: n.id,
    name: nodeName(n),
    on: listed.includes(n.id) || listed.includes(n.name),
    detail: [n.region, n.arch, n.id === SERVER && "Kild's own machine"].filter(Boolean).join(" · "),
    gone: false,
    problem: n.usable ? undefined : (n.reason ?? "It takes nothing new now"),
  }));
  const gone = listed.filter((x) => !o.nodes.some((n) => n.id === x || n.name === x)).map((x): NodeRow => ({ id: x, name: x, on: true, detail: "", gone: true, problem: "There is no node with this name" }));
  return [...known, ...gone];
}

/** Adds by id, so renaming a node keeps the choice; removes it however it was written. */
export function toggleNode(v: PlacementValue, row: Pick<NodeRow, "id" | "name">, on: boolean): PlacementValue {
  const rest = (v.nodes ?? []).filter((x) => x !== row.id && x !== row.name);
  return { ...v, nodes: on ? [...rest, row.id] : rest };
}

// ---------------------------------------------------------------- where replicas are

/** A card shows its dots only when they say something: several machines, or a replica that is not where it should be. */
export function cardDots(replicas: readonly ReplicaPlace[]): Pick<ReplicaPlace, "replica" | "state">[] {
  const on = new Set(replicas.flatMap((r) => r.node ?? []));
  if (on.size < 2 && replicas.every((r) => r.state === "placed")) return [];
  return [...replicas].sort((a, b) => a.replica - b.replica).map(({ replica, state }) => ({ replica, state }));
}

/** The name of the machine a replica is on, "" while it waits for one. */
export const replicaPlace = (r: Pick<ReplicaPlace, "node" | "nodeName">) => (r.node === SERVER ? "server" : (r.nodeName ?? r.node ?? ""));
const at = replicaPlace;

/** "2 on ampere-1; 1 on server; 1 waiting for a node", for the dots' tooltip. */
export function dotsText(replicas: readonly ReplicaPlace[]): string {
  const count = new Map<string, number>();
  const add = (k: string) => count.set(k, (count.get(k) ?? 0) + 1);
  for (const r of replicas) add(r.state === "placed" ? `on ${at(r)}` : r.state === "waiting" ? `waiting for a ${forGpu(r.reason) ? "GPU" : "node"}` : `on ${at(r)}, which does not answer`);
  return [...count].map(([what, n]) => `${n} ${what}`).join("; ");
}

/** Names of the machines, each once: "server and ampere-1". */
export const nodesText = (replicas: readonly ReplicaPlace[]) => names([...new Set(replicas.map(at).filter(Boolean))]);

export interface CardNote {
  kind: "moving" | "waits";
  label: string;
  tip: string;
  /** What to say in place of "Running", which a move has ended for a moment. */
  status?: string;
  /** No replica has a machine yet. */
  held?: boolean;
}
/** What a card says about the machine of its data, or of all its replicas. Undefined almost always. */
export function cardNote(volumes: readonly VolumePlace[], replicas: readonly ReplicaPlace[] = []): CardNote | undefined {
  const moving = volumes.find((v) => v.move);
  if (moving?.move) return { ...(moving.move.stoppedAt && !moving.move.servingAt && { status: "Stopped" }),  kind: "moving", label: `Moving to ${moving.move.toName}`, tip: `${moving.move.message}. Right-click, Show the move, to follow it.` };
  const lost = volumes.filter((v) => v.state === "unreachable");
  const first = lost[0];
  if (first) return { kind: "waits", label: "Waiting", tip: `${first.nodeName} does not answer, and ${names(lost.filter((v) => v.node === first.node).map((v) => v.name))} is on it. Open it for what to do.` };
  if (replicas.length > 0 && replicas.every((r) => r.state === "unreachable")) return { kind: "waits", label: "Waiting", tip: `${dotsText(replicas)}. Open it for what happens next.` };
  if (replicas.length > 0 && replicas.every((r) => r.state === "waiting") && forGpu(replicas[0]!.reason)) return { kind: "waits", held: true, label: WAITS_FOR_GPU, tip: replicas[0]!.looked.length > 1 ? firstSentence(replicas[0]!.reason) : replicas[0]!.reason };
  return undefined;
}

/** Minutes and seconds until then, "" once it is over. */
export function countdown(iso: string | undefined, now: number): string {
  const s = iso ? Math.ceil((Date.parse(iso) - now) / 1000) : 0;
  if (s <= 0) return "";
  const two = (n: number) => String(n).padStart(2, "0");
  const h = Math.floor(s / 3600);
  return h ? `${h}:${two(Math.floor(s / 60) % 60)}:${two(s % 60)}` : `${Math.floor(s / 60)}:${two(s % 60)}`;
}

/** The server's reason for a waiting replica names every machine after its first sentence; those are listed apart. */
export const firstSentence = (s: string) => /^.*?\.(?=\s|$)/.exec(s)?.[0] ?? s;

const HELP: [RegExp, string][] = [
  // The words of core/gpu Short.Brief, for a service with a GPU (D381).
  [/needed, and it has \d+ of \d+ free/, "Stop a service that has one, or choose another GPU under Resources, GPUs per replica"],
  [/choose the maker or the model/, "Choose whose GPU it needs under Resources, GPUs per replica"],
  [/needed, and it (?:only has|has (?!\d+ of |cards of |no GPU))/, "Choose a GPU that a machine has under Resources, GPUs per replica"],
  [/not enough memory/i, "Free memory on a node, or give the service a lower memory limit"],
  [/^no \S+ image/i, "Build it for that architecture too, under Resources, Architecture"],
  [/belongs in/i, "Add a node in that region, or choose another region under Where it runs"],
  [/limited to/i, "Allow more nodes under Where it runs"],
  // The words of core/nodes stateWord and core/deploy placeRequest.
  [/closed for new work|is draining/i, "Allow new work on a node again"],
  [/kept off the server/i, "Turn on Run services on the server (placement.use_server) in Settings"],
  [/not ready/i, "Open the node that is not ready on Settings, Nodes: it says what is missing"],
  [/waiting for an update/i, "Update the node that waits for it, on Settings, Nodes"],
  [/does not answer|not reached|unreachable|not connected|connection just ended/i, "Bring the silent node back"],
];
/** What would let a waiting replica start, from why each machine was left out. */
export function helps(looked: readonly Look[]): string[] {
  const out = HELP.filter(([re]) => looked.some((l) => re.test(l.reason))).map(([, help]) => help);
  return out.length ? out : ["Add a node, or wait until one can take it"];
}

/** What a silent machine did to a service: what went elsewhere, what follows, and what waits for it. */
export function lostSummary(replicas: readonly ReplicaPlace[], volumes: readonly VolumePlace[], now: number) {
  const gone = replicas.filter((r) => r.state === "unreachable");
  const lost = volumes.filter((v) => v.state === "unreachable");
  const node = lost[0]?.nodeName ?? (gone[0] && at(gone[0]));
  if (!node) return undefined;
  const elsewhere = replicas.filter((r) => r.state === "placed" && r.movedFrom === node);
  const soon = gone.filter((r) => r.replacedAt).sort((a, b) => a.replacedAt!.localeCompare(b.replacedAt!));
  const lines: string[] = [];
  if (elsewhere.length) lines.push(`${plural(elsewhere.length, "replica")} that ran there ${elsewhere.length === 1 ? "runs" : "run"} on ${nodesText(elsewhere)} now.`);
  if (lost.length) lines.push(`${names(lost.map((v) => v.name))} ${lost.length === 1 ? "is" : "are"} there, so nothing is started elsewhere by itself: it would start without its data.`);
  return { node, since: lost[0]?.since ?? gone[0]?.goneSince, lines, soon: soon.length, soonAt: soon[0]?.replacedAt, left: soon.length ? countdown(soon[0]!.replacedAt, now) : "", data: lost.length > 0 };
}

// ---------------------------------------------------------------- moving a volume

export const isLive = (m: Pick<Move, "state">) => m.state !== "done" && m.state !== "failed";
/** Once it runs on the other machine there is nothing to cancel: it can be moved back. */
export const canCancel = (m: Move) => isLive(m) && !m.cancelled && m.state !== "opening" && m.state !== "undoing";

/** Rounded up, never exact: a number that turns out wrong costs more trust than a round one (NN/g). */
export function about(seconds: number): string {
  if (seconds < 5) return "a few seconds";
  if (seconds < 60) return `about ${Math.ceil(seconds / 5) * 5} s`;
  if (seconds < 3600) return `about ${Math.ceil(seconds / 60)} min`;
  return `about ${Math.ceil(seconds / 1800) / 2} h`;
}
export const days = (seconds: number) => (seconds >= 172_800 ? `${Math.round(seconds / 86_400)} days` : seconds >= 86_400 ? "a day" : about(seconds).replace("about ", ""));

export const volumeNames = (m: { volumes: readonly { name: string }[] }) => names(m.volumes.map((v) => v.name));
/** What the person thinks of as moving: the service, or the volume on its own. */
export const moving = (m: { service?: string; volumes: readonly { name: string }[] }) => m.service || volumeNames(m);

/** How long it takes, said before anything is done. */
export function moveTime(p: MovePlan): string {
  const copy = p.shared ? "Nothing is copied, because every node reaches its storage." : p.running ? `Copying takes ${about(p.copySeconds)} while ${moving(p)} keeps running.` : `Copying takes ${about(p.copySeconds)}.`;
  return p.running ? `${copy} ${p.shared ? moving(p) : "Then it"} is stopped for ${about(p.downSeconds)}.` : `${copy} Nothing runs with it now, so nothing is stopped.`;
}

export type MoveView = "progress" | "ended" | "lost" | "cannot" | "pick";
export const moveView = (p: MovePlan, ended: Move | null | undefined): MoveView => (p.move ? "progress" : ended ? "ended" : p.lost ? "lost" : p.cannotCopy && !p.shared ? "cannot" : "pick");

export interface TargetRow {
  node: string;
  name: string;
  detail: string;
  /** Why it cannot take it. */
  why?: string;
  keptAt?: string;
  /** Its copy may be newer than the volume: only a person deletes it, and nothing is copied over it. */
  keptForGood?: boolean;
}
/** Machines that can take it first, then the others with their reason; where it is now is not a choice. */
export function targetRows(p: MovePlan, o: PlacementOptions | undefined): TargetRow[] {
  const rows = p.targets
    .filter((t) => t.node !== p.from)
    .map((t): TargetRow => {
      const n = o?.nodes.find((x) => x.id === t.node);
      return { node: t.node, name: nodeName(t), detail: [n?.region, n?.arch].filter(Boolean).join(" · "), why: t.fits ? undefined : (t.why ?? "It cannot take it now"), keptAt: t.kept?.at, keptForGood: !!t.kept && !(Date.parse(t.kept.until) > 0) };
    });
  return [...rows.filter((r) => !r.why), ...rows.filter((r) => r.why)];
}
/** Preselected, so the shortest way is one click: the asked-for one when it fits, else the first that does. */
export const firstTarget = (rows: readonly TargetRow[], asked?: string) => (rows.find((r) => r.node === asked && !r.why) ?? rows.find((r) => !r.why))?.node;

export interface MoveStep {
  id: "copy" | "stop" | "start" | "traffic" | "undo";
  title: string;
  state: "waiting" | "running" | "done" | "failed";
  detail: string;
}
const AT: Record<string, MoveStep["id"]> = { copying: "copy", stopping: "stop", finishing: "stop", switching: "stop", starting: "start", opening: "traffic" };

export const sent = (m: Move) => m.volumes.reduce((a, v) => a + v.sent, 0);
export const total = (m: Pick<Move, "volumes">) => m.volumes.reduce((a, v) => a + v.bytes, 0);
/** Of the copy, 0 to 1. It never says it is done while it copies: the size was measured before. Stopped halfway, it stays where it was. */
export const copied = (m: Move) => (m.state !== "copying" && (m.state !== "undoing" || m.stoppedAt) ? 1 : total(m) ? Math.min(0.99, sent(m) / total(m)) : 0);

/** The steps of a move, always all of them, so nothing moves while they tick. */
export function moveSteps(m: Move, now: number): MoveStep[] {
  const copies = m.data === "copy" && !m.shared;
  const stopped = m.stoppedAt ? `Stopped for ${duration(Date.parse(m.servingAt ?? m.finishedAt ?? new Date(now).toISOString()) - Date.parse(m.stoppedAt))}` : "";
  const all: Omit<MoveStep, "state">[] = [
    ...(copies ? [{ id: "copy" as const, title: m.serviceId ? "Copy while it runs" : "Copy", detail: "" }] : []), // how much is above the steps
    { id: "stop", title: copies ? (m.serviceId ? `Stop on ${m.fromName}, copy what changed` : "Copy what changed") : `Stop on ${m.fromName}`, detail: m.stoppedAt ? stopped : "" },
    ...(m.serviceId ? [{ id: "start" as const, title: `Start on ${m.toName}`, detail: "" }, { id: "traffic" as const, title: "Switch traffic", detail: "" }] : []),
  ];
  if (m.state === "undoing" || m.state === "failed") {
    const upTo = m.stoppedAt ? all.filter((s) => s.id === "copy" || s.id === "stop") : all.slice(0, 1);
    return [
      ...upTo.map((s, i): MoveStep => ({ ...s, state: i === upTo.length - 1 ? "failed" : "done" })),
      { id: "undo", title: m.stoppedAt ? `Start on ${m.fromName} again` : `Leave it on ${m.fromName}`, state: m.state === "failed" ? "done" : "running", detail: "" },
    ];
  }
  const cur = m.state === "done" ? all.length : all.findIndex((s) => s.id === AT[m.state]);
  return all.map((s, i): MoveStep => ({ ...s, state: i < cur ? "done" : i === cur ? "running" : "waiting", detail: i <= cur ? s.detail : "" }));
}

export interface MoveEnd {
  ok: boolean;
  title: string;
  text: string;
}
export function moveEnd(m: Move, now: number): MoveEnd {
  if (m.state === "failed") return { ok: false, title: m.cancelled ? "The move was cancelled" : "Nothing was moved", text: `${m.error && !m.cancelled ? `${m.error.replace(/[.\s]*$/, "")}. ` : ""}${moving(m)} is on ${m.fromName} as before, with its data.` };
  const down = m.stoppedAt && m.servingAt ? Date.parse(m.servingAt) - Date.parse(m.stoppedAt) : undefined;
  return { ok: true, title: `${moving(m)} is on ${m.toName}`, text: [down !== undefined && `It was stopped for ${duration(down)}.`, m.finishedAt && `Done at ${clock(m.finishedAt, now)}.`].filter(Boolean).join(" ") };
}

/** A move whose last event was missed (the connection dropped): where the volume is now says how it ended. */
export const guessEnd = (last: Move, p: MovePlan): Move => ({ ...last, state: p.from === last.to ? "done" : "failed", finishedAt: undefined, servingAt: undefined, error: undefined });

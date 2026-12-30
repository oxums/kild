// Pure helpers of the Network section (D353): where machines, lines and labels
// go in the picture, what a path is called and says, and how many paths become
// a list one can read.
import type { CheckStatus } from "@/screens/doctor-logic";
import { SERVER, type MeshMember, type MeshMove, type MeshOverview, type MeshPath, type Node } from "./api";
import { WAYS } from "./logic";

export type PathState = MeshPath["state"];

// ---------------------------------------------------------------- the picture

/** x is a share of the width, y is in pixels: the picture grows sideways only. */
export interface Spot {
  x: number;
  y: number;
}
export const TILE = { w: 152, h: 44 };
export const LABEL = { w: 64, h: 24 };
/** Narrower than this the picture scrolls sideways; the page is never wider than MAX_W. */
export const MIN_W = 760;
export const MAX_W = 880;

export interface Picture {
  h: number;
  /** The server's place first. */
  at: Spot[];
  /** How far along its line the label of machines a and b sits (a before b). */
  label(a: number, b: number): number;
}

const TOP = TILE.h / 2 + 6;
/** With four machines the server is in the middle, where it has a line to each. */
const FIXED: Record<number, Spot[]> = {
  2: [{ x: 0.2, y: TOP }, { x: 0.8, y: TOP }],
  3: [{ x: 0.5, y: TOP }, { x: 0.17, y: 184 }, { x: 0.83, y: 184 }],
  4: [{ x: 0.5, y: 118 }, { x: 0.115, y: TOP }, { x: 0.885, y: TOP }, { x: 0.5, y: 240 }],
};
/** From five on a ring with the server on top: its height, and how square it is (1 is round). Found by trying, so that labels stay apart: the tests hold them to it. */
const RING: Record<number, { ry: number; k: number }> = { 5: { ry: 130, k: 1 }, 6: { ry: 130, k: 1 }, 7: { ry: 220, k: 0.8 } };

function spots(n: number): Spot[] {
  if (FIXED[n]) return FIXED[n];
  const { ry, k } = RING[n] ?? { ry: 260, k: 0.9 };
  const bend = (v: number) => Math.sign(v) * Math.abs(v) ** k;
  return Array.from({ length: n }, (_, i) => {
    const turn = (i / n) * 2 * Math.PI;
    return { x: 0.5 + 0.385 * bend(Math.sin(turn)), y: Math.round(TOP + ry * (1 - bend(Math.cos(turn)))) };
  });
}

const heightOf = (at: readonly Spot[]) => Math.max(...at.map((s) => s.y)) + TOP;
/** Known before anything else is, from the number of machines alone. */
export const pictureHeight = (n: number) => heightOf(spots(n));

type Box = [x: number, y: number, w: number, h: number];
export const overlap = (a: Box, b: Box, gap = 0) => Math.abs(a[0] - b[0]) * 2 < a[2] + b[2] + gap * 2 && Math.abs(a[1] - b[1]) * 2 < a[3] + b[3] + gap * 2;
export const between = (a: Spot, b: Spot, t: number): Spot => ({ x: a.x + (b.x - a.x) * t, y: a.y + (b.y - a.y) * t });
export const boxAt = (s: Spot, width: number, of: { w: number; h: number } = { w: 0, h: 0 }): Box => [s.x * width, s.y, of.w, of.h];
/** Places along a line, from its middle outwards. */
const TRY = Array.from({ length: 27 }, (_, i) => 0.5 + (i % 2 ? -1 : 1) * Math.ceil(i / 2) * 0.025);
const ALONG = Array.from({ length: 51 }, (_, i) => i / 50);

/**
 * Where n machines go. A label sits in the middle of its line, or at the nearest
 * place where it covers no machine, no other label and, if there is one, no other line.
 */
export function picture(n: number): Picture {
  const at = spots(n);
  const pairs = at.flatMap((_, a) => at.slice(a + 1).map((_s, i) => [a, a + 1 + i] as const));
  const widths = [MIN_W, MAX_W];
  const taken: Spot[] = [];
  const label = new Map<string, number>();
  for (const [a, b] of pairs) {
    const place = (t: number) => between(at[a]!, at[b]!, t);
    const clear = (s: Spot, others: readonly Spot[], of?: { w: number; h: number }) => widths.every((w) => others.every((o) => !overlap(boxAt(s, w, LABEL), boxAt(o, w, of), 2)));
    const free = TRY.filter((t) => clear(place(t), at, TILE) && clear(place(t), taken, LABEL));
    const t = free.find((x) => pairs.every(([c, d]) => (c === a && d === b) || clear(place(x), ALONG.map((q) => between(at[c]!, at[d]!, q))))) ?? free[0] ?? 0.5;
    taken.push(place(t));
    label.set(`${a} ${b}`, t);
  }
  return { h: heightOf(at), at, label: (a, b) => label.get(`${a} ${b}`) ?? 0.5 };
}

// ---------------------------------------------------------------- one path

/** What a path is called: "Direct", or "Over HTTP" for packets that go over the node's own connection. */
export const pathTitle = (p: Pick<MeshPath, "state" | "via">) => (p.state === "carried" ? `Over ${WAYS[p.via ?? "tcp"].title}` : p.state.charAt(0).toUpperCase() + p.state.slice(1));
/** The same inside a sentence. */
const pathWord = (p: Pick<MeshPath, "state" | "via">) => (p.state === "carried" ? pathTitle(p).replace("O", "o") : p.state);

/** "<1 ms", "12 ms", "1.2 s". Empty: not measured. */
export function latencyText(ms: number | undefined): string {
  if (ms === undefined) return "";
  if (ms < 1) return "<1 ms";
  return Math.round(ms) < 1000 ? `${Math.round(ms)} ms` : `${(ms / 1000).toFixed(1)} s`;
}
const spoken = (ms: number) => (ms < 1 ? "under a millisecond" : Math.round(ms) < 1000 ? `${Math.round(ms)} ${Math.round(ms) === 1 ? "millisecond" : "milliseconds"}` : `${(ms / 1000).toFixed(1)} seconds`);

/** A machine inside a sentence; the server has no name of its own. */
export const who = (id: string, name: string) => (id === SERVER ? "the server" : name);
/** The same at the start of one, and in lists. */
export const titleOf = (id: string, name: string) => (id === SERVER ? "Server" : name);
export const pairText = (p: MeshPath) => `${who(p.a, p.aName)} and ${who(p.b, p.bName)}`;
export const pairTitle = (p: MeshPath) => `${titleOf(p.a, p.aName)} and ${who(p.b, p.bName)}`;
/** At the start of a sentence. */
export const pairStart = (p: MeshPath) => (p.a === SERVER ? `The server and ${p.bName}` : pairText(p));

/** What a path's label says to a screen reader: "Server to rack-1: relayed, 38 milliseconds". */
export const pathLabel = (p: MeshPath) => `${titleOf(p.a, p.aName)} to ${who(p.b, p.bName)}: ${pathWord(p)}${p.latencyMs === undefined ? "" : `, ${spoken(p.latencyMs)}`}`;

/** What the state means for what runs there. The server's reason comes after it. */
export function pathMeaning(p: MeshPath): string {
  switch (p.state) {
    case "direct":
      return "They talk to each other directly.";
    case "carried":
      return "What they send goes over the node's own connection to the server. It works, only slower, and nothing in between can read it.";
    case "relayed":
      return "What they send goes through the server. It works, only slower, and the server could read it.";
    case "down":
      return "They cannot talk: what runs on one cannot reach the other.";
    case "starting":
      return "They are looking for a way to each other. This takes a few seconds.";
    case "unknown":
      return "Kild cannot tell how they talk right now.";
  }
}

/** Why a path cannot be sent through the server, or cannot not be. */
export function cannotRelay(p: MeshPath, relay: MeshOverview["relay"]): string | false {
  if (p.a === SERVER) return "The server is the relay";
  if (relay === "never") return "mesh.relay is never: nothing goes through the server";
  if (relay === "always") return "mesh.relay is always: everything goes through the server";
  return false;
}

/** Both machines' addresses, one per line, as they are copied. */
export function addressesText(p: MeshPath, members: readonly MeshMember[]): string {
  const of = [p.a, p.b].flatMap((id) => members.find((m) => m.id === id) ?? []);
  return of.map((m) => [`${titleOf(m.id, m.name)}:`, ...m.endpoints, m.address].filter(Boolean).join(" ")).join("\n");
}

// ---------------------------------------------------------------- all of them

const inState = (o: MeshOverview, s: PathState) => o.paths.filter((p) => p.state === s); // those that are not direct are always listed
export const troubled = (o: MeshOverview) => o.members.filter((m) => m.problem);

export interface Headline {
  status: CheckStatus;
  text: string;
  /** The one path it is about. */
  path?: MeshPath;
}

/** The whole network in one sentence: the worst first. */
export function headline(o: MeshOverview): Headline {
  if (!o.enabled) return { status: "skip", text: "The network between nodes is off, so every machine is on its own. Turn on mesh.enabled." };
  if (o.problem) return { status: "warn", text: "Kild could not bring this network up to date." };
  if (!o.on) return { status: "skip", text: "The network between the machines is starting." };
  const alone = troubled(o);
  if (alone.length) return { status: "warn", text: alone.length === 1 ? `${alone[0]!.id === SERVER ? "The server" : alone[0]!.name} takes no part in it.` : `${alone.length} machines take no part in it.` };
  const down = inState(o, "down");
  if (down.length === 1) return { status: "fail", text: `${pairStart(down[0]!)} cannot talk.`, path: down[0] };
  if (down.length) return { status: "fail", text: `${down.length} of ${o.total} paths are down.` };
  const starting = inState(o, "starting");
  if (starting.length === 1) return { status: "skip", text: `${pairStart(starting[0]!)} are looking for a way to each other.` };
  if (starting.length) return { status: "skip", text: `${starting.length} of ${o.total} paths are starting.` };
  const unknown = inState(o, "unknown");
  if (unknown.length) {
    const away = o.members.filter((m) => !m.connected);
    const paths = unknown.length === 1 ? "its path is" : "its paths are";
    if (away.length === 1) return { status: "skip", text: `${away[0]!.name} is not connected, so ${paths} unknown.` };
    return { status: "skip", text: away.length ? `${away.length} machines are not connected, so their paths are unknown.` : `${unknown.length} of ${o.total} paths are unknown.` };
  }
  const relayed = inState(o, "relayed").length;
  const carried = inState(o, "carried").length;
  const own = carried === 1 ? "a node's own connection" : "the nodes' own connections";
  if (o.relay === "always" && relayed) return { status: "ok", text: "All paths work. Between nodes they go through the server." };
  if (relayed && carried) return { status: "ok", text: `All ${o.total} paths work, ${relayed} through the server and ${carried} over ${own}.` };
  if (relayed || carried) {
    const way = carried ? `over ${own}` : "through the server";
    return { status: "ok", text: o.total === 1 ? `The path works, ${way}.` : `All ${o.total} paths work, ${relayed || carried} of them ${way}.` };
  }
  return { status: "ok", text: o.total === 1 && o.paths[0] ? `${pairStart(o.paths[0])} talk directly.` : `All ${o.total} paths are direct.` };
}

export interface Exception {
  state: Exclude<PathState, "direct">;
  /** The machine they have in common; none for a path of its own. */
  hub?: { id: string; name: string };
  paths: MeshPath[];
}

/**
 * The paths that are not direct, the worst first, those of one machine as one:
 * a machine behind a strict router is one line, not one for each other machine.
 */
export function exceptions(o: Pick<MeshOverview, "paths" | "relay">): Exception[] {
  const out: Exception[] = [];
  for (const state of ["down", "starting", "unknown", "relayed", "carried"] as const) {
    if (state === "relayed" && o.relay === "always") continue; // the rule, no exception
    let rest = o.paths.filter((p) => p.state === state);
    while (rest.length) {
      const count = new Map<string, { id: string; name: string; n: number }>();
      for (const p of rest)
        for (const [id, name] of [[p.a, p.aName], [p.b, p.bName]] as const) {
          const c = count.get(id) ?? { id, name, n: 0 };
          c.n++;
          count.set(id, c);
        }
      const hub = [...count.values()].reduce((a, b) => (b.n > a.n ? b : a));
      if (hub.n < 2) {
        out.push(...rest.map((p) => ({ state, paths: [p] })));
        break;
      }
      const of = (p: MeshPath) => p.a === hub.id || p.b === hub.id;
      out.push({ state, hub: { id: hub.id, name: hub.name }, paths: rest.filter(of) });
      rest = rest.filter((p) => !of(p));
    }
  }
  return out;
}

const GROUP: Record<Exception["state"], (n: number) => string> = {
  down: (n) => `cannot talk to ${n} machines`,
  relayed: (n) => `talks to ${n} machines through the server`,
  carried: (n) => `talks to ${n} machines over their own connections`, // only the server has such paths
  starting: (n) => `looks for a way to ${n} machines`,
  unknown: (n) => `has ${n} unknown paths`,
};
export const exceptionText = (x: Exception) => GROUP[x.state](x.paths.length);

export const envCount = (moves: readonly MeshMove[]) => new Set(moves.map((m) => m.environmentId)).size;
export const movesText = (moves: readonly MeshMove[]) => {
  const n = envCount(moves);
  return n === 1 ? "1 environment moves with its next deployment" : `${n} environments move with their next deployment`;
};

/** What to say aloud when paths changed their state: never for latency, and never a list. Empty: nothing did. */
export function changesText(was: MeshOverview, now: MeshOverview): string {
  if (!was.on || !now.on) return was.on === now.on ? "" : headline(now).text;
  const members = new Set(was.members.map((m) => m.id));
  const before = new Map(was.paths.map((p) => [p.id, p.state]));
  const after = new Set(now.paths.map((p) => p.id));
  // Not listed means direct, when both machines were there.
  const changed = now.paths.filter((p) => members.has(p.a) && members.has(p.b) && p.state !== (before.get(p.id) ?? "direct"));
  const fixed = now.listed ? [] : was.paths.filter((p) => p.state !== "direct" && !after.has(p.id) && now.members.some((m) => m.id === p.a) && now.members.some((m) => m.id === p.b));
  const n = changed.length + fixed.length;
  if (!n) return "";
  if (n > 2) return `${n} paths changed. ${headline(now).text}`;
  return [...changed, ...fixed.map((p) => ({ ...p, state: "direct" as const }))].map((p) => `${pairStart(p)}: ${pathWord(p)}.`).join(" ");
}

/** The lines there are to draw, each from the machine that comes first. A path to a machine that is not in the list yet has none. */
export const lines = (nodes: readonly Node[], paths: readonly MeshPath[]) => {
  const place = new Map(nodes.map((n, i) => [n.id, i]));
  return paths.flatMap((p) => {
    const [a, b] = [place.get(p.a), place.get(p.b)];
    return a === undefined || b === undefined ? [] : [{ p, a: Math.min(a, b), b: Math.max(a, b) }];
  });
};

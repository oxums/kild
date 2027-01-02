// Pure helpers of "run on one server, open the port on another": which servers
// to offer, in what order and with what words, and the change to the settings.
import type { EnvironmentView, PublicDomain, Resource, RoutePort } from "@/api/types";
import { latencyText } from "@/nodes/mesh-logic";
import { firstSentence } from "@/nodes/placement-logic";
import type { PortServer, PortServers, PortSwitch, Proto, SuggestedPort } from "./api";

/** The server Kild itself runs on: where a port opens without `via`. */
export const SERVER = "server";

/** The settings with one public port open on a server; undefined when they do not have the port. */
export function openedOn(domains: unknown, kind: Proto, port: number, to: string): PublicDomain[] | undefined {
  const list = Array.isArray(domains) ? (domains as PublicDomain[]) : [];
  if (!list.some((d) => d.kind === kind && d.publicPort === port)) return undefined;
  return list.map((d) => {
    if (d.kind !== kind || d.publicPort !== port) return d;
    const { via: _, ...rest } = d;
    return to === SERVER ? rest : { ...rest, via: to };
  });
}

export const viaOf = (domains: unknown, kind: Proto, port: number) => (Array.isArray(domains) ? (domains as PublicDomain[]) : []).find((d) => d.kind === kind && d.publicPort === port)?.via ?? SERVER;

/** What the networking list needs to know of the service around it. */
export interface PortContext {
  /** It is on its way to another server for one of its ports. */
  moving?: PortSwitch;
  /** It has volumes, whose data goes along with it. */
  data: boolean;
  /** Changes to its public ports wait for a deploy. */
  staged: boolean;
  /** Makes it run on one server only, in the form; undefined: that cannot be set for it. */
  runOn?(server: string): void;
  /** A port was opened on another server past the form: what is typed there and not saved keeps that. */
  opened?(kind: Proto, port: number, server: string): void;
}

/** A server in one of the two lists. */
export interface Choice {
  s: PortServer;
  /** Why it cannot be picked, with the fix. */
  why?: string;
}
export interface Choices {
  /** Where the port could open while the service stays: the first is the one to offer. */
  proxy: Choice[];
  /** Where the service could run as well. */
  run: Choice[];
  /** Switch is the better one: UDP would go over a node's own connection, which is slow. */
  runFirst: boolean;
}

/** "What is so. How to change it: the command", as the server says it. */
export const whyNot = (s: Pick<PortServer, "reason" | "fix" | "command" | "on">) => {
  const fix = [s.fix, s.command].filter(Boolean).join(": ");
  return [s.reason, fix && fix + (s.command && s.on ? ` (on ${s.on})` : "")].filter(Boolean).join(". ");
};

/**
 * What to offer. The server sorted them, so those that can be picked come first.
 * stuck: nobody gets to the port where it opens now, so that server is no choice.
 */
export function choicesOf({ items }: PortServers, kind: Proto, stuck: boolean): Choices {
  const first = (list: Choice[]) => [...list.filter((c) => !c.why), ...list.filter((c) => c.why)];
  const off = (s: PortServer) => (s.usable ? undefined : whyNot(s) || "Nobody gets to it from outside");
  const proxy = first(items.filter((s) => !s.current).map((s) => ({ s, why: off(s) })));
  const run = first(items.filter((s) => !s.runsHere && !(stuck && s.current)).map((s) => ({ s, why: off(s) ?? (s.cannotRun || undefined) })));
  const best = proxy[0];
  return { proxy, run, runFirst: kind === "udp" && !!best && !best.why && !best.s.runsHere && !best.s.direct && !!run[0] && !run[0].why };
}

/** Whether there is anything to press. */
export const usable = (list: readonly Choice[]) => !!list[0] && !list[0].why;

/** A line under "Proxy through X": what it costs. */
export function proxyNote(s: PortServer, kind: Proto): string {
  if (s.state === "not_checked") return "Nobody could try it from outside";
  if (s.runsHere) return "It runs there already";
  if (kind === "udp" && !s.direct) return "Slow for UDP: there is no direct way";
  return s.delayMs ? `It keeps running where it is, +${latencyText(s.delayMs)}` : "It keeps running where it is";
}

/** A server in a menu: its name, and what tells it from the others. */
export const serverLabel = (s: PortServer) => [s.name, s.region, s.state === "not_checked" ? "not tried" : s.usable && s.delayMs && !s.runsHere ? `+${latencyText(s.delayMs)}` : undefined].filter(Boolean).join(" · ");

/** For a card: which of its ports open on another server. */
export const portsElsewhere = (ports: readonly RoutePort[] | undefined) =>
  ports?.flatMap((p) => (p.via ? `${portWords(p.kind, p.port)} opens on ${p.viaName ?? "another server"}` : [])).join(". ") || undefined;

/** How a switch failed, short: where things are now, and the first sentence of why. */
export function shortEnd(message: string): string {
  const now = firstSentence(message);
  return `${now} ${firstSentence(message.slice(now.length).trim())}`.trim();
}

/** "UDP port 16871". */
export const portWords = (kind: Proto, port: number) => `${kind.toUpperCase()} port ${port}`;

/** The environment with what a switch says of itself: at the service while it is on its way. */
export function withSwitch(v: EnvironmentView, sw: PortSwitch): EnvironmentView {
  const portSwitch = sw.state === "moving" ? sw : undefined;
  return { ...v, resources: v.resources.map((r): Resource => (r.id === sw.resourceId ? { ...r, portSwitch } : r)) };
}

const FROM: Record<SuggestedPort["from"][number], { word: string; says: (at: string) => string }> = {
  listening: { word: "", says: (at) => `Something listens on ${at} now` },
  image: { word: "image", says: (at) => `Its image exposes ${at}` },
  variable: { word: "PORT", says: () => "Its PORT variable says so" },
  template: { word: "template", says: (at) => `Its template uses ${at}` },
  known: { word: "usual", says: (at) => `${at} is usual for it` },
};
/** Where a suggested port comes from, in one word; none when something listens there. */
export const portWord = (p: SuggestedPort) => (p.from[0] ? FROM[p.from[0]].word : "") || undefined;
/** The same in a sentence. */
export const portSays = (p: SuggestedPort) =>
  p.loopback ? `Listens on 127.0.0.1 only, so nothing outside reaches it. Start it on 0.0.0.0:${p.port}` : [p.from[0] && FROM[p.from[0]].says(`${p.protocol.toUpperCase()} ${p.port}`), p.published.includes("web") && "It has a domain already"].filter(Boolean).join(". ");

// Pure helpers of the Nodes page (D350): what a state is called and what it
// means, the join checklist with its fixes, what a drain or a removal does to
// the work on a machine, and what a machine can be asked to do now.
import type { InsightDim } from "@/insight/api";
import { bytes } from "@/lib/format";
import type { StateTone } from "@/ui/status";
import { SERVER, type Blocked, type Emulator, type JoinToken, type Listener, type Node, type NodeOption, type NodesCheck, type NodesStep, type NodesUsage, type NodeState, type Role, type Via, type Work } from "./api";

const WORD: Record<NodeState, string> = {
  ready: "Ready",
  joining: "Joining",
  unreachable: "Unreachable",
  draining: "Draining",
  drained: "Drained",
  cordoned: "No new work",
  needs_update: "Needs update",
  not_ready: "Not ready",
};

const TONE: Record<NodeState, StateTone> = {
  ready: "live",
  joining: "building",
  unreachable: "crashed",
  draining: "restarting",
  drained: "old",
  cordoned: "queued",
  needs_update: "restarting",
  not_ready: "restarting",
};

/** "14:02" today, "3 Dec 14:02" once that is over a day away. Local time. */
export function clock(iso: string | undefined, now: number): string {
  if (!iso) return "an unknown time";
  const d = new Date(iso);
  const time = d.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" });
  return Math.abs(now - d.getTime()) < 24 * 3_600_000 ? time : `${d.getDate()} ${d.toLocaleDateString("en-GB", { month: "short" })} ${time}`;
}

/** Server texts start in lower case and end without a full stop. */
export const sentence = (s: string) => {
  const t = s.charAt(0).toUpperCase() + s.slice(1);
  return /[.!?]$/.test(t) ? t : `${t}.`;
};

/** A server text that ends in a command for a shell, in two: what to copy stands on its own. */
export const commandIn = (s: string): [text: string, command?: string] => {
  const m = /^(.+): ((?:sudo|curl|kild nodes) .+)$/s.exec(s);
  return m ? [`${m[1]}:`, m[2]] : [s];
};

const running = (n: Node) => n.work.filter((w) => w.running);

/** gVisor, which sandboxes and dev boxes on a node run in, does not exist for riscv64. */
export const runsSandboxes = (n: Pick<Node, "arch">) => n.arch !== "riscv64";

// ---------------------------------------------------------------- what a machine is for

/** What it can be for, with a line on what that means. server: the same for Kild's own machine, where Kild itself always stays. */
export const ROLES: readonly { role: Role; title: string; text: string; server: string }[] = [
  { role: "services_and_builds", title: "Services and builds", text: "Runs services, and builds with what they leave free", server: "Runs services and builds images" },
  { role: "services", title: "Services only", text: "Runs services and never builds", server: "Runs services. Other machines build the images" },
  { role: "builds", title: "Builds only", text: "Builds images for the others and runs nothing else", server: "Builds images. New services start on other machines" },
];
export const ONLY_BUILDS = "It only builds images";
export const builds = (n: Pick<Node, "role">) => n.role === "builds" || n.role === "services_and_builds";
export const onlyBuilds = (n: Pick<Node, "role">) => n.role === "builds";
export const runsServices = (n: Pick<Node, "role">) => n.role === "services" || n.role === "services_and_builds";
export const isBuild = (w: Pick<Work, "kind">) => w.kind === "build";

/** A machine that only builds is in no network with the others, unless something from before still runs there (core/api meshMachines). */
export const inNetwork = (n: Node) => n.server || !onlyBuilds(n) || n.work.some((w) => !isBuild(w));

/** What is looked at on a machine. Whether it can build counts where it should. */
export const checksOf = (n: Node): NodesCheck[] => (n.builds && builds(n) && !n.server ? [...n.checks, n.builds] : n.checks);
/** What somebody has to do something about. A machine that is still looking whether it can build has no fix. */
export const failedChecks = (n: Node) => checksOf(n).filter((c) => !c.ok && (c.step !== "builds" || !!c.fix));

/**
 * The machines that could build and take that from the server, which does it all
 * now; none once one of them builds, or while nothing is built on the server.
 */
export const couldBuild = (nodes: readonly Node[]): Node[] => {
  const joined = nodes.filter((n) => !n.server);
  return joined.some(builds) || !nodes.some((n) => n.server && builds(n)) ? [] : joined.filter((n) => n.builds?.ok && !n.stale && !n.needsUpdate);
};

/** What a drain does with what is still there: a build cannot be paused. */
export const rest = (n: Node) => (n.work.some((w) => w.running && isBuild(w)) && running(n).every(isBuild) ? "Stop" : "Pause");
/** What it means for the work there that the agent starts again. */
export const restarts = (n: Node) =>
  [!onlyBuilds(n) && "What runs there keeps running while its agent restarts.", running(n).some(isBuild) && "What it builds now starts again on another machine."].filter(Boolean).join(" ") || "Its agent restarts.";

/** What a machine that is ready does. */
function ready(n: Node): string {
  if (n.server) {
    if (n.role === "none") return "New services and builds go to other machines.";
    return n.role === "builds" ? "Builds images. New services start on other machines." : `Services, databases and crons run here.${n.role === "services" ? " Other machines build the images." : ""}`;
  }
  if (onlyBuilds(n)) return "Builds images for the other machines.";
  const last = builds(n) ? ["builds"] : [];
  const all = [...(runsSandboxes(n) ? ["services", "sandboxes", "dev boxes"] : ["services", "databases", "crons"]), ...last];
  return `Takes ${all.slice(0, -1).join(", ")} and ${all.at(-1)}.`;
}

/** A machine's state: always a word beside the dot (WCAG 1.4.1), then what it means for the work there. */
export function describe(n: Node, now: number): { word: string; tone: StateTone; detail: string } {
  if (n.updating) return { word: "Updating", tone: "building", detail: restarts(n) };
  const tone = TONE[n.state];
  const word = WORD[n.state];
  // The server's words once it goes over: they say how soon. What the server closed itself comes first: nothing else helps.
  const why = n.closed ? sentence(n.closed) : n.blocked && `${WAYS[n.blocked.via].title} does not get through: ${n.blocked.reason}.`;
  const blocked = n.blocked?.switches ? sentence(n.detail ?? "") : why && (n.state === "joining" ? why : `${why} What runs there keeps running.`);
  switch (n.state) {
    case "unreachable": {
      const lost = running(n).some((w) => !isBuild(w)) ? "What runs there may still run. Kild cannot see it until it answers." : running(n).length ? "What it was building starts on another machine if it stays away." : "Nothing was running there.";
      return { word: `Unreachable since ${clock(n.lastSeen, now)}`, tone, detail: blocked ? blocked : lost };
    }
    case "draining": {
      const left = running(n).length;
      const detail = n.drain?.asks ? `Still in use. ${rest(n)} the rest now, or cancel the drain.` : `Waits for what is in use, until ${clock(n.drain?.asksAt, now)}.`;
      return { word: left ? `Draining, ${left} left` : "Draining", tone, detail };
    }
    case "drained":
      return { word, tone, detail: "Nothing runs there. The machine can be switched off." };
    case "cordoned":
      return { word, tone, detail: "What runs there stays." };
    case "ready":
      if (n.stale) return { word: "Reconnecting", tone: "building", detail: "Its connection dropped a moment ago. What runs there keeps running." };
      return { word, tone, detail: ready(n) };
    case "joining":
      return { word, tone, detail: blocked || "It has its certificate and connects next." };
    default:
      return { word, tone, detail: n.detail ?? "" };
  }
}

/** "eu-west · arm64 · Debian 13 · Kild 1.9.0", without what is not known. */
export const facts = (n: Node) => [n.region, n.labels?.join(", "), n.arch, n.os, n.version && `Kild ${n.version}`].filter(Boolean).join(" · ");

const PLURAL: Record<string, string> = { sandbox: "sandboxes", "dev box": "dev boxes" };
/** A service whose data is on the machine, or a volume nothing runs with: neither starts elsewhere without being moved (core/api nodeWork). */
const BOUND = "service with a volume";
const hasData = (w: Work) => w.kind === BOUND || w.kind === "volume";
const isService = (w: Work) => w.kind === "service" || w.kind === BOUND;
export const countOf = (kind: string, n: number) => `${n} ${n === 1 ? kind : (PLURAL[kind] ?? `${kind}s`)}`;

/** What is on a machine by kind, in the order the server lists the kinds. A service is one, with a volume or without. */
export function byKind(work: readonly Work[]): { kind: string; items: Work[] }[] {
  const out = new Map<string, Work[]>();
  for (const w of work) {
    const kind = w.kind === BOUND ? "service" : w.kind;
    out.set(kind, [...(out.get(kind) ?? []), w]);
  }
  return [...out].map(([kind, items]) => ({ kind, items }));
}

const dim = (used: number, capacity: number): InsightDim => {
  const pct = capacity > 0 ? (used / capacity) * 100 : 0;
  return { known: capacity > 0, used, usedPct: pct, free: capacity - used, capacity, committed: used, committedPct: pct, limits: 0, limitsPct: 0, reserved: 0, reservedPct: 0, unlimited: 0 };
};
export const memoryDim = (total: number, free: number) => dim(total - free, total);
/** A heartbeat's numbers for the capacity planner's bars. Nodes report use only, no limits. */
export function dims(u: NodesUsage | undefined): Record<"cpu" | "memory" | "disk", InsightDim> {
  return {
    cpu: dim(u?.load ?? 0, u?.cpuCores ?? 0),
    memory: memoryDim(u?.memoryTotal ?? 0, u?.memoryAvailable ?? 0),
    disk: dim((u?.diskTotal ?? 0) - (u?.diskFree ?? 0), u?.diskTotal ?? 0),
  };
}
export const dimText = (kind: "cpu" | "memory" | "disk", d: InsightDim) =>
  !d.known ? "not known yet" : kind === "cpu" ? `load ${d.used.toFixed(2)} of ${countOf("core", d.capacity)}` : `${bytes(d.used)} of ${bytes(d.capacity)}`;

// ---------------------------------------------------------------- the ways a machine connects

export const WAYS: Record<Via, { title: string; text: string }> = {
  tcp: { title: "TCP", text: "Faster, best for moving built images" },
  http: { title: "HTTP", text: "Slower, works without an open port" },
  tailscale: { title: "Tailscale", text: "No port to open. Both machines are on your tailnet" },
};

/** The ways there are. Tailscale is one while this server is on a tailnet, or a node still uses it (D463). */
export const viasOf = (ways: Listener["ways"] | undefined): Via[] => ["tcp", "http", ...(ways?.some((w) => w.via === "tailscale") ? ["tailscale" as const] : [])];

/** TCP needs an address of this server first, and only a person knows which one that machine reaches. */
export const asksAddress = (l: Listener, n?: Node) => !n?.direct && l.ways.some((w) => w.via === "tcp" && w.asks && !w.servers.length);

// ---------------------------------------------------------------- joining

/** What is wrong and its fix: a command, or a rule for the tailnet's access controls. */
export type Fix = Pick<NodesCheck, "name" | "detail" | "fix" | "command"> & Pick<Blocked, "rule">;

export interface ChecklistRow {
  id: NodesStep["id"];
  title: string;
  state: NodesStep["state"];
  /** Why a failed step failed, each with its fix. */
  problems: Fix[];
  /** It failed because TCP or Tailscale does not get through: HTTP would. */
  http?: true;
}

/** The command that shows an agent's own words, for a machine nobody can ask. */
export const AGENT_LOG = "sudo journalctl -u kild-agent -n 50";

/** only: a step of machines that only build (true), or of all others (false). */
const STEPS: { id: NodesStep["id"]; title: string; doing: string; failed: string; only?: boolean }[] = [
  { id: "command", title: "Command run", doing: "Waiting for the command to run", failed: "The command did not run" },
  { id: "certificate", title: "Certificate issued", doing: "Issuing its certificate", failed: "No certificate" },
  { id: "connected", title: "Connected", doing: "Connecting", failed: "It stopped answering" },
  { id: "containerd", title: "containerd found", doing: "Looking for containerd", failed: "containerd is missing", only: false },
  { id: "network", title: "Network found", doing: "Checking its network", failed: "Its network is not ready", only: false },
  { id: "builds", title: "Can build images", doing: "Looking whether it can build", failed: "It cannot build yet", only: true },
  { id: "ready", title: "Ready", doing: "Starting a test sandbox", failed: "Not ready yet" },
];
const OWN_STEP: readonly string[] = ["containerd", "network", "builds"];

/**
 * The rows of the live checklist: always all of them, so nothing moves while they
 * tick. A machine that only builds needs less, and has five instead of six. over:
 * the command ended before a machine ran it. blocked: a machine ran it, and does
 * not get through. role: what a machine that has not joined yet will be for.
 */
export function checklist(n: Node | undefined, over = false, blocked = n?.blocked, role: Node["role"] = "services"): ChecklistRow[] {
  if (blocked?.switches && !blocked.waits) blocked = undefined; // it stopped, so the command has to run there again
  const only = onlyBuilds(n ?? { role });
  const bad = [...(n?.checks ?? []), ...(only && n?.builds ? [n.builds] : [])].filter((c) => !c.ok);
  const rows = STEPS.filter((s) => (s.only ?? only) === only).map(({ id, title, doing, failed }, i): ChecklistRow => {
    let state = n ? (n.steps.find((s) => s.id === id)?.state ?? "waiting") : i ? "waiting" : blocked ? "done" : over ? "failed" : "running";
    let words = { now: id === "ready" && n && (only || !runsSandboxes(n)) ? "Getting it ready" : doing, not: failed };
    let problems: ChecklistRow["problems"] = bad.filter((c) => (OWN_STEP.includes(c.step) ? c.step : "ready") === id);
    if (n?.state === "unreachable" && id === "connected") {
      state = "failed";
      problems = [n.closed ? { name: "", fix: sentence(n.closed) } : { name: "", fix: "It joined and then went silent. Check that the machine is on and online, then read its agent's log on it.", command: AGENT_LOG }];
    }
    if (blocked && id === (n ? "connected" : "certificate")) {
      state = blocked.switches ? "running" : "failed";
      words = { now: n ? "Trying what you picked" : "Going over to HTTP", not: `${WAYS[blocked.via].title} does not get through` };
      const open = blocked.command ? "Open the port on this server" : blocked.rule ? "Add this to the grants in your tailnet's access controls" : blocked.via === "tailscale" ? "Put that right" : "Open the way for TCP";
      problems = [{ name: "", detail: sentence(blocked.reason), fix: `${open}, or use HTTP instead.${blocked.waits ? "" : " Then run the command there again."}`, command: blocked.command, rule: blocked.rule }];
    }
    const http = blocked && state === "failed" && id === (n ? "connected" : "certificate") && { http: true as const };
    if (state !== "failed") problems = [];
    return { id, title: state === "failed" ? words.not : state === "running" ? words.now : title, state, problems, ...http };
  });
  // The last step fails whenever an earlier one did: only say so when it has a reason of its own.
  const last = rows.at(-1)!;
  if (last.state === "failed" && !last.problems.length) {
    if (rows.slice(0, -1).some((r) => r.state === "failed")) Object.assign(last, { state: "waiting", title: "Ready" });
    else last.problems = [{ name: "", fix: n?.detail ?? "Run the checks again." }];
  }
  return rows;
}

/** The checklist in one sentence, for the sheet's only live region. */
export function progressText(n: Node | undefined, blocked?: Blocked): string {
  const rows = checklist(n, false, blocked ?? n?.blocked);
  if (!n) return `${rows.find((r) => r.state !== "done")!.title}.`;
  if (rows.every((r) => r.state === "done")) return `${n.name} is ready.`;
  const failed = rows.filter((r) => r.state === "failed").length;
  if (failed) return `${n.name} joined and needs ${failed === 1 ? "a fix" : `${failed} fixes`} before it takes work.`;
  return `${n.name} joined. ${rows.find((r) => r.state === "running")?.title ?? "Checking it"}.`;
}

/**
 * Whether a join command ran out. `got` is when the browser received it: one
 * that was over on arrival was not, the browser's clock is wrong.
 */
export const expired = (t: Pick<JoinToken, "expiresAt" | "nodeId">, got: number, now: number) => {
  const end = Date.parse(t.expiresAt);
  return !t.nodeId && now >= end && got < end;
};

/** As long as a key of Tailscale's. */
export const KEY = `tskey-auth-${"0".repeat(50)}`;
/**
 * The command that adds a machine, as joinCommands in core/api makes it: one for
 * TCP or Tailscale also names the dashboard's address, where the machine says that
 * it is blocked. only: it only builds, so the installer asks for nothing else. Without a
 * token it is a text just as long, which keeps its place until the command is there.
 * key: signs the machine in to the tailnet.
 */
export const joinCommand = (ways: Listener["ways"], via: Via, serverVersion: string, replace: boolean, only = false, token = "0".repeat(161), key = "") =>
  `curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | ${key && `KILD_TAILSCALE_KEY=${key} `}KILD_JOIN_TOKEN=${token} sh -s -- --node${version(serverVersion) ? ` --version ${serverVersion}` : ""}${wayArgs(ways, via, replace, only)}`;
export const wayArgs = (ways: Listener["ways"], via: Via, replace: boolean, only = false) =>
  ` --via ${via}${[...new Set<Via>([via, "http"])]
    .flatMap((v) => ways.find((w) => w.via === v)?.servers ?? [])
    .map((s) => ` --server '${s}'`)
    .join("")}${only ? " --only-builds" : ""}${replace ? " --replace" : ""}`;

// ---------------------------------------------------------------- dangerous actions

export interface Plan {
  title: string;
  lead: string;
  /** Work by name under what happens to it. */
  groups: { label: string; work: Work[] }[];
  note: string;
  confirmLabel: string;
  /** The name has to be typed. */
  typed: boolean;
}

/** What a drain does. force: also to what is in use. */
export function drainPlan(n: Node, force: boolean): Plan {
  const run = running(n);
  const making = run.filter(isBuild);
  const boxes = run.filter((w) => !isService(w) && !isBuild(w));
  const services = run.some(isService);
  const groups = [
    { label: "Started on other nodes, without a gap", work: run.filter((w) => w.kind === "service") },
    { label: force ? "Moved with their data now, and stopped for the end of the copy" : "Their data is here, and waited for", work: run.filter((w) => w.kind === BOUND) },
    { label: "Paused now", work: boxes.filter((w) => !w.inUse) },
    { label: force ? "In use, and paused now too" : "In use, and waited for", work: boxes.filter((w) => w.inUse) },
    { label: force ? "Stopped now, and built on another machine" : "Built there now, and waited for", work: making },
  ].filter((g) => g.work.length);
  const stop = services ? "Move and pause" : rest(n);
  return {
    title: force ? `${stop} the rest on ${n.name} now?` : `Move work away from ${n.name}?`,
    lead: !run.length
      ? `${n.name} gets no new work. Nothing runs there now.`
      : services
        ? `${n.name} gets no new work, and what runs there goes elsewhere or is paused.`
        : `${n.name} gets no new work${boxes.length ? ", and what runs there is paused" : ""}.`,
    groups,
    note:
      "Nothing is deleted." +
      (boxes.length || (!services && !making.length) ? " What is paused stays on that machine with its memory and files." : "") +
      (!force && run.some((w) => w.kind === BOUND) ? " A service with a volume is moved with it when you say so: now from its volume's page, or later from here." : "") +
      (!force && run.some((w) => w.inUse) ? " What is in use gets until cluster.drain.timeout to finish; then this page asks you." : ""),
    confirmLabel: force ? `${stop} now` : "Move work away",
    typed: false,
  };
}

export interface RemovePlan extends Plan {
  /** What the request says, so it does what the confirmation said. */
  work: "delete" | "leave";
}

/**
 * Why a machine cannot be removed now, or false. One that only reconnects cannot
 * be asked to delete its work, and calling that work lost would be wrong seconds
 * later. One that never connected has no such second try, so it stays removable.
 */
export const cannotRemove = (n: Node): string | false =>
  n.stale && n.state !== "unreachable" && n.state !== "joining" ? "Its connection just ended. Wait a few seconds: it either comes back or counts as unreachable" : false;

/** Why its work cannot be deleted along with it: data is never deleted that way (core/api dataStays). Removing it without stopping its work stays possible. */
export function dataStays(n: Node): string | false {
  const at = n.stale ? [] : n.work.filter(hasData).map((w) => w.name);
  const named = at.slice(0, 3).join(", ") + (at.length > 3 ? ` and ${at.length - 3} more` : "");
  return at.length > 0 && `The data of ${named} is on it. Move ${at.length === 1 ? "it" : "them"} to another node first, or use Move work away`;
}

/**
 * What a removal does. A machine Kild is not connected to cannot be asked: its
 * work is lost here, not deleted there. leave: the same for a connected one that
 * is broken or not trusted any more.
 */
export function removePlan(n: Node, now: number, leave = false): RemovePlan {
  const base = { title: `Remove ${n.name}?`, confirmLabel: "Remove node" };
  // A build leaves nothing there and starts again elsewhere, so nobody has to think twice about it.
  const making = { label: "Built on another machine", work: n.work.filter(isBuild) };
  const others = n.work.filter((w) => !isBuild(w));
  if (n.stale || leave) {
    const services = others.some(isService);
    const here =
      onlyBuilds(n) && !others.length
        ? "Here its certificate stops working."
        : `Here its sandboxes are marked lost, its dev boxes can be rebuilt elsewhere, ${services ? "its services start on other nodes (not those with a volume: they wait for you), " : ""}and its certificate stops working.`;
    const silent = n.state === "joining" ? `${n.name} never connected` : `Kild has not reached ${n.name} since ${clock(n.lastSeen, now)}`;
    return {
      ...(n.stale ? base : { title: `Remove ${n.name} without stopping its work?`, confirmLabel: "Remove without stopping" }),
      lead: n.stale ? `${silent}, so nothing on it is stopped. ${here}` : `Nothing on ${n.name} is stopped, and Kild cannot reach it there afterwards. ${here}`,
      groups: [
        { label: n.stale ? "May keep running on that machine" : "Keeps running on that machine", work: others.filter((w) => w.running) },
        { label: "Stays on that machine's disk", work: others.filter((w) => !w.running) },
        making,
      ].filter((g) => g.work.length),
      note:
        (n.stale ? "If the machine may come back, wait for it instead: a removed node has to join again." : "For a machine that is broken, or that you do not trust any more. Otherwise use Remove, which deletes its work first.") +
        " After removing it, clean it up on the machine with sudo kild agent leave.",
      typed: true,
      work: "leave",
    };
  }
  return {
    ...base,
    lead: !others.length
      ? `${making.work.length ? "What it builds now starts again elsewhere" : "Nothing is on it"}. ${n.name} leaves this Kild, and its certificate stops working.`
      : others.some(isService)
        ? `Its services start on other nodes, everything else on it is deleted for good, then ${n.name} leaves this Kild.`
        : `Everything on it is deleted for good, then ${n.name} leaves this Kild.`,
    groups: [
      { label: "Started on other nodes first", work: others.filter(isService) },
      { label: "Deleted", work: others.filter((w) => !isService(w)) },
      making,
    ].filter((g) => g.work.length),
    note: `The machine itself is not wiped${n.via === "tailscale" ? ", and stays on your tailnet" : ""}. To use it again, add it with a new command.`,
    typed: others.length > 0,
    work: "delete",
  };
}

// ---------------------------------------------------------------- what can be asked now

const version = (v: string | undefined) => /^v?(\d+)\.(\d+)\.(\d+)/.exec(v ?? "")?.slice(1).map(Number);

/** Why a machine cannot be updated now, or false. */
export function cannotUpdate(n: Node, all: readonly Node[], server: string): string | false {
  if (n.server) return "It is the server: update Kild itself in Settings, Updates";
  if (n.updating) return "It is updating now";
  if (n.stale) return "Kild cannot reach it";
  const sv = version(server);
  const nv = version(n.version);
  if (!sv) return "The server runs a development build, and nodes update to released versions";
  if (nv) {
    const diff = sv.map((x, i) => x - nv[i]!).find((d) => d !== 0) ?? 0;
    if (diff === 0) return `It already runs ${server}`;
    if (diff < 0) return "It is newer than the server: update the server first";
  }
  const other = all.find((o) => o !== n && o.updating);
  return other ? `${other.name} is updating: nodes update one at a time` : false;
}

/** Every region a machine is in, by name. */
export const regionsOf = (nodes: readonly { region?: string }[]) => [...new Set(nodes.flatMap((n) => n.region || []))].sort();
/** Labels some machine has. */
export const labelsOf = (nodes: readonly { labels?: string[] }[]) => [...new Set(nodes.flatMap((n) => n.labels ?? []))].sort();
/** Why a label is not allowed, or "" (core/nodematch Labels). */
export const labelProblem = (label: string) => (/^[a-z0-9]([a-z0-9._-]{0,38}[a-z0-9])?$/.test(label) ? "" : "Lower case letters, digits, dots, dashes and underscores, at most 40, such as ssd.");
/** Why a region's name is not allowed, or "" (core/nodes CheckRegion). Empty: none. */
export const regionProblem = (region: string) => (region && !NAME.test(region) ? "Lower case letters, digits and dashes, at most 40, such as eu-west." : "");

// ---------------------------------------------------------------- images of other processors

export const ARCHS = ["amd64", "arm64", "riscv64"] as const;
const TITLES: Record<string, string> = { amd64: "x86-64", arm64: "ARM64" };
/** As the server says it (archTitle in core/api). */
export const archTitle = (a: string) => TITLES[a] ?? a;
export const NOT_OURS = "Installed on the machine, not by Kild. Kild uses it and never removes it";
/** What there is to say beside an emulator that works. */
export const emulationLine = (x: Emulator) => (x.state === "on" ? [x.version && `QEMU ${x.version}`, x.services.length > 0 && countOf("service", x.services.length)].filter(Boolean).join(", ") : "");

export const away = (n: Node): string | false => (n.stale ? "Kild cannot reach it" : false);

const NAME = /^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$/;
/** Why a name is not allowed, or "" (core/nodes checkName; the server decides). */
export function nameProblem(name: string): string {
  if (!NAME.test(name)) return "Lower case letters, digits and dashes, at most 40, starting and ending with a letter or digit.";
  if (name === "mesh" || name === "emulation") return "Kild uses that word in its own addresses. Pick another name.";
  return name === "server" ? "That is the server's own machine." : "";
}

// ---------------------------------------------------------------- pickers

/** The same machines with only the server's usable, for work that needs its network. */
export const serverOnly = (nodes: readonly NodeOption[] | undefined, reason: string) => nodes?.map((n) => (n.id === SERVER ? n : { ...n, usable: false, reason }));

export interface PickerItem {
  value: string;
  label: string;
  description: string;
  disabled?: boolean;
}

/**
 * Machines for a Select: Auto when it applies, then the usable ones, then the
 * others, disabled with the reason. Empty while the server is the only machine:
 * it sends no nodes then, and nothing new may appear. `shown` is what the picker
 * stands at: a setting may name a machine that is gone.
 */
export function pickerItems(nodes: readonly NodeOption[] | undefined, auto: boolean, shown = "auto"): PickerItem[] {
  if (!nodes?.length) return [];
  const rest = nodes.map((n): PickerItem => ({
    value: n.id,
    label: n.name,
    description: n.usable ? [n.region, n.arch, n.id === SERVER ? "Kild's own machine" : "Ready"].filter(Boolean).join(" · ") : (n.reason ?? "It takes no new work now"),
    disabled: !n.usable,
  }));
  if (shown !== "auto" && !nodes.some((n) => n.id === shown)) rest.push({ value: shown, label: shown, description: "sandbox.node names it, and no node is called that", disabled: true });
  return [...(auto ? [{ value: "auto", label: "Auto", description: "The ready machine with the most free memory" }] : []), ...rest.filter((i) => !i.disabled), ...rest.filter((i) => i.disabled)];
}

/**
 * What the picker shows and what the request says. `setting` is sandbox.node,
 * `base` what applies when it names no machine. Nothing is sent while the
 * setting decides: the server then also follows sandbox.backend. A machine that
 * takes nothing now stays shown with its reason, and the server refuses it:
 * swapping in auto here would go around what an admin set.
 */
export function pickNode(nodes: readonly NodeOption[] | undefined, setting: string | undefined, base: "auto" | "server", asked?: string): { value: string; send?: string } {
  if (!nodes?.length) return { value: base };
  if (asked && (asked === "auto" ? base === "auto" : nodes.some((n) => n.id === asked))) return { value: asked, send: asked };
  const named = setting?.trim();
  if (!named || named === "auto") return { value: base };
  return { value: nodes.find((n) => n.id === named || n.name === named)?.id ?? named };
}

/** An address visitors from the internet cannot reach: the server never puts it in DNS records by itself. */
export const isPrivate = (address: string) => /^(10\.|127\.|169\.254\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.|::1$|fe[89ab]|f[cd])/i.test(address);

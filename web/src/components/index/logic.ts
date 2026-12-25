// The component index without its screens: how a permission is worded, what a
// card's button does, which cards a filter shows, what an index has to say
// about itself. The words are the CLI's (cmd/kild/cli_components_index.go).
//
// Permissions are declared by the publisher, not enforced: nothing here says
// that a component "cannot" do something, only that it does not ask for it.
// Only one in WebAssembly is held to its list (../sandbox.ts).
import { kindLabel } from "@/screens/component-state";
import { editDistance } from "@/templates/hub/logic";
import type { ComponentPermission, IndexItem, IndexList, IndexOperation, IndexRevocation, IndexSource, IndexVersionView } from "./api";

// ---------------------------------------------------------------- words

const list = new Intl.ListFormat("en-GB");
/** "80 and 443", "a, b and c". */
export const joined = (xs: readonly string[]) => list.format(xs);
export const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;
/** "DNS providers" stays, "Egress" becomes "egress": for the middle of a sentence. */
const inSentence = (s: string) => (/^[A-Z][A-Z]/.test(s) ? s : s.charAt(0).toLowerCase() + s.slice(1));
/** Ends with a full stop: server texts sometimes do not. */
export const sentence = (s: string) => {
  const t = s.trim();
  return t && t.charAt(0).toUpperCase() + t.slice(1) + (/[.!?…]$/.test(t) ? "" : ".");
};

/** "just now", "5 minutes ago", "2 hours ago", "3 days ago". */
export function since(iso: string, now: number): string {
  const min = Math.floor(Math.max(0, now - Date.parse(iso)) / 60_000);
  if (min < 1) return "just now";
  if (min < 60) return `${plural(min, "minute")} ago`;
  if (min < 24 * 60) return `${plural(Math.floor(min / 60), "hour")} ago`;
  return `${plural(Math.floor(min / 1440), "day")} ago`;
}

/** "8 Dec", with the year when it is another one. */
export function day(iso: string, now: number): string {
  const d = new Date(iso);
  return new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short", ...(d.getFullYear() !== new Date(now).getFullYear() && { year: "numeric" }) }).format(d).replace("Sept", "Sep");
}

function unitOf(total: number) {
  const [div, unit] = total >= 2 ** 30 ? [2 ** 30, "GB"] : total >= 2 ** 20 ? [2 ** 20, "MB"] : [1024, "KB"];
  const n = (b: number) => {
    const v = b / (div as number);
    return String(v < 10 ? +v.toFixed(1) : Math.round(v));
  };
  return { n, unit };
}
/** "9.4 MB"; empty when it is not known. */
export function size(b: number | undefined): string {
  if (!b) return "";
  const { n, unit } = unitOf(b);
  return `${n(b)} ${unit}`;
}
/** "12 of 40 MB". */
export function sizeOf(done: number, total: number): string {
  const { n, unit } = unitOf(total);
  return `${n(done)} of ${n(total)} ${unit}`;
}

/** Only https links from an index are ever opened, whatever the server let through. */
export const safeUrl = (u: string | undefined) => (u && /^https:\/\/[^\s]+$/i.test(u) && URL.canParse(u) ? u : undefined);
/** Where a link leads, to show instead of words the index chose. A host in another script reads xn--…, so it cannot pass for one it is not. */
export function urlText(u: string): string {
  const { host, pathname } = new URL(u);
  return host + pathname.replace(/\/$/, "");
}

/** What a table of ours says about a name from an index. "constructor" is a member of every object, and one such name must not take the page down. */
export const own = <T,>(table: Readonly<Record<string, T>>, name: string): T | undefined => (Object.hasOwn(table, name) ? table[name] : undefined);

export const prefixOf = (id: string) => id.split("/")[0]!;
/** A kind we have no name for reads as the index writes it: the label of the id's prefix would call it something it is not. */
export const kindName = (i: Pick<IndexItem, "kind" | "id">) => own(kindLabel, i.kind) ?? (i.kind || own(kindLabel, prefixOf(i.id)) || prefixOf(i.id));
export const installCommand = (id: string) => `kild components install ${id}`;

/** Which of two versions is newer: 1.0.0-rc.1 comes before 1.0.0. */
export function compareVersions(a: string, b: string): number {
  const cut = (v: string) => [v.split("-", 1)[0]!, v.includes("-") ? v.slice(v.indexOf("-") + 1) : ""] as const;
  const [x, xPre] = cut(a);
  const [y, yPre] = cut(b);
  return x.localeCompare(y, "en", { numeric: true }) || Number(!xPre) - Number(!yPre) || xPre.localeCompare(yPre, "en", { numeric: true });
}

// ---------------------------------------------------------------- permissions

export interface PermissionLine {
  name: string;
  /** What it does, after "This component will be able to:". */
  title: string;
  /** What exactly, as its publisher says it: "It names: /etc/nginx". Nothing holds it to that. */
  only?: string;
  /** What a mistake costs. */
  note?: string;
  /** Shown in the warning tint: root, files, programs, network, and one this Kild does not know. */
  risky: boolean;
  why?: string;
}

const CALM = new Set(["secrets", "devices", "listen", "internet"]);

/** The server's word for an update from WebAssembly to a program (core/component/index, LeavesSandbox). */
export const LEAVES_SANDBOX = "unsandboxed";

export function permissionLine(p: ComponentPermission): PermissionLine {
  const values = p.values ?? [];
  const only = values.length ? `It names: ${values.join(", ")}` : undefined;
  const line = (title: string, more: Partial<PermissionLine> = {}): PermissionLine => ({ name: p.name, title, risky: !CALM.has(p.name), why: p.why || undefined, ...more });
  switch (p.name) {
    case LEAVES_SANDBOX:
      return line("Leave the sandbox", { note: "Your version is WebAssembly, and Kild holds it to its list of permissions. This one is a program with the rights of the Kild server, and nothing holds it to its list." });
    case "root":
      return line("Control this whole server", { only });
    case "files":
      return line(p.write ? "Read and change files outside its own folder" : "Read files outside its own folder", { only: only ?? "Anywhere on this server" });
    case "programs":
      return line("Run other programs on this server", { only: only ?? "Any program" });
    case "network":
      return line("Change this server's network and firewall", { only, note: "A mistake here can cut off your sites or your own access." });
    case "secrets":
      return line("See the secrets of resources that use it", { only });
    case "devices":
      return line("Use hardware directly", { only });
    case "listen":
      return line(values.length ? `Accept connections on ${values.length === 1 ? "port" : "ports"} ${joined(values)}` : "Accept connections");
    case "internet":
      return line("Connect to the internet", { only });
  }
  return line(`${p.name} (this Kild does not know what that is)`, { only });
}

/** The permissions people look for first, and only the ones it really does not list. Empty: nothing to say, also with root, which is all of them. */
export function absence(ps: readonly ComponentPermission[]): string {
  if (!ps.length || ps.some((p) => p.name === "root")) return "";
  const words = { root: "root", secrets: "secrets", network: "firewall changes" };
  const missing = Object.entries(words).filter(([name]) => !ps.some((p) => p.name === name)).map(([, w]) => w);
  return missing.length ? `It does not ask for: ${missing.join(", ")}.` : "";
}

/**
 * What a version asks for beyond the installed one, and what stays the same.
 * The server lists only the added values of a permission, so the rest of its
 * values belong to the unchanged part.
 */
export function splitPermissions(v: Pick<IndexVersionView, "permissions" | "newPermissions">): { fresh: ComponentPermission[]; same: ComponentPermission[] } {
  const same: ComponentPermission[] = [];
  for (const p of v.permissions) {
    const n = v.newPermissions.find((x) => x.name === p.name && !!x.write === !!p.write && (x.why ?? "") === (p.why ?? "") && (x.values ?? []).every((y) => p.values?.includes(y)));
    if (!n) same.push(p);
    else {
      const rest = (p.values ?? []).filter((y) => !n.values?.includes(y));
      if (n.values?.length && rest.length) same.push({ ...p, values: rest });
    }
  }
  return { fresh: v.newPermissions, same };
}

// ---------------------------------------------------------------- operations

export const running = (op: IndexOperation | undefined): op is IndexOperation & { finishedAt?: undefined } => !!op && !op.finishedAt;

const PHASES: IndexOperation["phase"][] = ["download", "check", "install", "restart", "rollback", "done", "failed", "canceled"];
/**
 * The later of two reports about one component. The answer of an install
 * request can arrive after the first events of what it started, and must not
 * take the progress back.
 */
export function laterOperation(a: IndexOperation | undefined, b: IndexOperation): IndexOperation {
  if (!a || a.startedAt !== b.startedAt) return !a || Date.parse(b.startedAt) >= Date.parse(a.startedAt) ? b : a;
  const [x, y] = [PHASES.indexOf(a.phase), PHASES.indexOf(b.phase)];
  return x > y || (x === y && a.done > b.done) ? a : b;
}

/** What an installation does now, or how it ended. Announced to screen readers when it changes, so without numbers. */
export function phaseText(op: IndexOperation, name: string): string {
  switch (op.phase) {
    case "download":
      return `Downloading ${name} ${op.version}`;
    case "check":
      return `Checking the signature of ${name}`;
    case "install":
      return `Putting ${name} in place`;
    case "restart":
      return op.from ? `Restarting ${name}` : `Starting ${name}`;
    case "rollback":
      return op.from ? `Going back to ${name} ${op.from}` : `Taking ${name} out again`;
    case "done":
      return op.from ? `${name} is now ${op.version}` : `${name} ${op.version} is installed`;
    case "failed":
      return op.from ? `${name} was not updated` : `${name} was not installed`;
    case "canceled":
      return `The download of ${name} was cancelled`;
  }
}

// ---------------------------------------------------------------- the button

export type ButtonState =
  | { kind: "install" | "setup" | "open" }
  | { kind: "waiting" }
  | { kind: "downloading"; progress: number; tip: string }
  | { kind: "working"; tip: string }
  | { kind: "update"; tip: string }
  | { kind: "reinstall"; tip: string }
  | { kind: "retry"; tip: string }
  | { kind: "blocked"; label: string; tip: string };

/** Installed from this index, so the button is about what is here. */
export const isMine = (i: IndexItem) => !!i.installed && i.installed.index === i.index;
/** It asks for something the installed version did not. */
export const asksMore = (i: IndexItem) => i.update && !!i.latest?.newPermissions.length;

export function buttonState(i: IndexItem, waiting = false): ButtonState {
  const op = i.operation;
  if (running(op)) {
    if (op.phase === "download") return op.total > 0 ? { kind: "downloading", progress: Math.min(1, op.done / op.total), tip: `${sizeOf(op.done, op.total)}. Click to cancel.` } : { kind: "waiting" };
    return { kind: "working", tip: `${phaseText(op, i.name)}…` };
  }
  if (waiting) return { kind: "waiting" };
  const mine = isMine(i);
  const can = !!i.latest && !i.latest.blocked;
  const failed = op?.phase === "failed" && can && op.version === i.latest?.version && (!mine || i.update);
  if (failed) return { kind: "retry", tip: op.error || "It did not work, and Kild does not know why. The server's log has more." };
  if (mine) {
    const at = i.installed!;
    if (at.error && can) return { kind: "reinstall", tip: at.error };
    if (i.update) return { kind: "update", tip: `${at.version} to ${i.latest!.version}. See what changed first.` };
    if (at.instances > 0) return { kind: "open" };
    return at.revoked ? { kind: "blocked", label: "Set up", tip: `${at.version} was withdrawn, so do not set it up. Uninstall it, or look for another component.` } : { kind: "setup" };
  }
  if (can) return { kind: "install" };
  return { kind: "blocked", label: i.builtin ? "Built in" : "Install", tip: i.latest?.blocked ?? "Its index lists no version of it, so there is nothing to install." };
}

export type Tone = "muted" | "warning" | "danger" | "accent";

/** The line at the bottom left of a card. Its place is always reserved, so an empty one is fine. */
export function statusOf(i: IndexItem): { text: string; tone: Tone } {
  const at = isMine(i) ? i.installed : undefined;
  const op = i.operation;
  if (running(op)) return { text: `${{ download: "Downloading", check: "Checking", install: "Installing", restart: op.from ? "Restarting" : "Starting", rollback: "Going back" }[op.phase as "download"] ?? "Working"}…`, tone: "muted" };
  if (at?.revoked) return { text: `${at.version} was withdrawn`, tone: "danger" };
  if (buttonState(i).kind === "retry") return { text: op?.from ? "Update did not work" : "Did not install", tone: "danger" };
  if (at?.error) return { text: "Installed, not loaded", tone: "danger" };
  if (asksMore(i)) return { text: "Update, asks for more", tone: "warning" };
  if (i.update) return { text: `${at!.version} to ${i.latest!.version}`, tone: "warning" };
  if (i.gone) return { text: `${at?.version ?? ""} installed, no longer listed`.trim(), tone: "muted" };
  if (at) return { text: at.pinned ? `Pinned to ${at.version}` : `${at.version} installed`, tone: "muted" };
  if (i.builtin) return { text: "", tone: "muted" };
  if (i.latest?.blockedTag) return { text: i.latest.blockedTag, tone: "muted" };
  if (i.notKild) return { text: `Not from Kild: ${i.index}`, tone: "warning" };
  if (i.lookalike) return { text: `Looks like ${i.lookalike}`, tone: "warning" };
  // Always said when it is not Kild's: a name and a publisher are only what that index says they are.
  if (!i.official || i.alsoIn.length) return { text: `From ${i.official ? "Kild's index" : i.index}`, tone: "muted" };
  return { text: "", tone: "muted" };
}

// ---------------------------------------------------------------- updates

/** What "Update all" takes, and what a person has to look at first. Pinned ones are left alone: that is what the pin says. */
export function updatePlan(items: readonly IndexItem[]): { now: IndexItem[]; review: IndexItem[]; pinned: IndexItem[] } {
  const plan = { now: [] as IndexItem[], review: [] as IndexItem[], pinned: [] as IndexItem[] };
  for (const i of items) {
    if (!i.update || running(i.operation)) continue;
    if (i.installed?.pinned) plan.pinned.push(i);
    else if (asksMore(i) || i.keyChanged) plan.review.push(i);
    else plan.now.push(i);
  }
  return plan;
}

// ---------------------------------------------------------------- filters

export type View = "all" | "installed" | "updates";
export interface Filter {
  q: string;
  view: View;
  kind?: string;
  trust?: string;
}
export const TRUST = { official: "Official", verified: "Verified", community: "Community" } as const;
const trustLabel = (t: string) => own<string>(TRUST, t) ?? t;

const words = (q: string) => q.toLowerCase().split(/\s+/).filter(Boolean);
const textOf = (i: IndexItem) => [i.id, i.name, i.summary, i.publisher, i.kind, kindName(i), i.replaces ?? "", ...i.tags].join(" ").toLowerCase();

function shows(i: IndexItem, f: Filter): boolean {
  if (f.view === "installed" && !isMine(i)) return false;
  if (f.view === "updates" && !i.update) return false;
  if (f.kind && i.kind !== f.kind) return false;
  if (f.trust && i.tier !== f.trust) return false;
  const text = textOf(i);
  return words(f.q).every((w) => text.includes(w));
}

/** Names that start with the search first, then names that have it, then the rest; the server's order inside each. */
export function filterItems(items: readonly IndexItem[], f: Filter): IndexItem[] {
  const hits = items.filter((i) => shows(i, f));
  const q = f.q.trim().toLowerCase();
  if (!q) return hits;
  const rank = (i: IndexItem) => {
    const at = i.name.toLowerCase().indexOf(q);
    return at === 0 || i.id.toLowerCase() === q ? 0 : at > 0 || i.id.includes(q) ? 1 : 2;
  };
  return hits.toSorted((a, b) => rank(a) - rank(b));
}

export const isFiltered = (f: Filter) => !!f.q.trim() || f.view !== "all" || !!f.kind || !!f.trust;

export interface Choice {
  value: string;
  label: string;
  count: number;
}
/** Every kind there is, with how many the other filters leave. */
export function kindChoices(items: readonly IndexItem[], f: Filter): Choice[] {
  const by = new Map<string, Choice>();
  for (const i of items) {
    const c = by.get(i.kind) ?? { value: i.kind, label: kindName(i), count: 0 };
    if (shows(i, { ...f, kind: undefined })) c.count++;
    by.set(i.kind, c);
  }
  return [...by.values()].toSorted((a, b) => a.label.localeCompare(b.label));
}
export const trustChoices = (items: readonly IndexItem[], f: Filter): Choice[] =>
  Object.entries(TRUST).map(([value, label]) => ({ value, label, count: items.filter((i) => i.tier === value && shows(i, { ...f, trust: undefined })).length }));

export function groupByKind(items: readonly IndexItem[]): { kind: string; label: string; items: IndexItem[] }[] {
  const by = new Map<string, { kind: string; label: string; items: IndexItem[] }>();
  for (const i of items) {
    const g = by.get(i.kind);
    if (g) g.items.push(i);
    else by.set(i.kind, { kind: i.kind, label: kindName(i), items: [i] });
  }
  return [...by.values()].toSorted((a, b) => a.label.localeCompare(b.label));
}

/** The name or tag somebody who typed q most likely meant: at most one typo in three letters. */
export function didYouMean(items: readonly IndexItem[], q: string): string | undefined {
  const want = q.trim().toLowerCase();
  if (want.length < 3) return undefined;
  let best: { text: string; d: number } | undefined;
  for (const i of items)
    for (const text of [i.name, i.id.split("/")[1] ?? "", ...i.tags]) {
      const d = editDistance(want, text.toLowerCase());
      if (d > 0 && d <= Math.max(1, Math.floor(want.length / 3)) && (!best || d < best.d)) best = { text, d };
    }
  return best?.text;
}

export interface Nothing {
  title: string;
  body?: string;
  /** What to search for instead. */
  meant?: string;
  /** The filter that hides what would match, and the filter without it. */
  loosen?: { label: string; to: Filter };
}

/** Why a filter shows nothing, and the one step that shows something. */
export function nothing(items: readonly IndexItem[], f: Filter, checked: string): Nothing {
  const count = (g: Filter) => items.filter((i) => shows(i, g)).length;
  const q = f.q.trim();
  const one = items.find((i) => i.kind === f.kind);
  const kind = f.kind ? inSentence(one ? kindName(one) : f.kind) : "";
  if (!q && !f.kind && !f.trust) {
    if (f.view === "updates") return { title: "Everything is up to date", body: checked || undefined };
    return { title: "Nothing installed from the index yet", body: "What you install from here shows up with its updates. Package files you added by hand are on the Components page.", loosen: { label: "Show all", to: { ...f, view: "all" } } };
  }
  const without: [string, Filter][] = [
    ...(f.trust ? [["Trust", { ...f, trust: undefined }] as [string, Filter]] : []),
    ...(f.kind ? [["Kind", { ...f, kind: undefined }] as [string, Filter]] : []),
    ...(f.view !== "all" ? [[f.view === "installed" ? "Installed" : "Updates", { ...f, view: "all" as View }] as [string, Filter]] : []),
  ];
  const hidden = without.find(([, g]) => count(g) > 0);
  const what = [f.trust && inSentence(trustLabel(f.trust)), kind || "components"].filter(Boolean).join(" ");
  const title = q ? `No ${what} match “${q}”` : `No ${what}${f.view === "installed" ? " installed" : f.view === "updates" ? " with an update" : ""}`;
  if (hidden) {
    const n = count(hidden[1]);
    return { title, body: `${n} ${n === 1 ? "matches" : "match"} without the ${hidden[0]} filter.`, loosen: { label: `Clear the ${hidden[0]} filter`, to: hidden[1] } };
  }
  return { title, body: q ? "The search looks at names, ids, publishers, kinds and tags." : undefined, meant: q ? didYouMean(items, q) : undefined };
}

// ---------------------------------------------------------------- sources

export interface SourceLine {
  tone: "quiet" | "info" | "warning" | "danger";
  title: string;
  /** Absent: the title says it all. */
  text?: string;
  retry?: boolean;
  /** A package file works when the index does not. */
  file?: boolean;
}

export const sourceName = (s: IndexSource) => (s.official ? "Kild's index" : s.name || s.location);

const FIX = "Check this server's internet connection and the address in component.index.urls, then try again.";

/** What one index has to say. The most serious first: a refused list may be tampering, a frozen one may hide warnings. */
export function sourceLine(s: IndexSource, now: number): SourceLine {
  const name = sourceName(s);
  const age = s.checkedAt ? since(s.checkedAt, now) : "";
  const error = s.error ? sentence(s.error) : "";
  if (s.state === "notReady") return { tone: "quiet", title: "Kild's own index · not published yet" };
  if (s.refused)
    return {
      tone: "danger",
      title: `The new list of ${name} was refused`,
      text: `${error} ${s.state === "empty" ? "Kild has no other list of it, so it shows none." : `Kild kept the list from ${age || "before"}.`} If you did not change the index, someone may be tampering with it.`.trim(),
      retry: true,
    };
  if (s.state === "empty")
    return {
      tone: s.error ? "warning" : "info",
      title: `${name}: no list yet`,
      text: s.error ? `${error} ${FIX} A package file works without the index.` : "It was not read yet. Kild does that on its own, or now with Check now.",
      retry: true,
      file: !!s.error,
    };
  if (s.state === "frozen")
    return {
      tone: "warning",
      title: `${name}: this list has not been renewed since ${s.created ? day(s.created, now) : "it was made"}`,
      text: `It is past its expiry date${s.expires ? ` (${day(s.expires, now)})` : ""}. New versions and safety warnings may be missing. If this server's clock is right, the index or a mirror is stuck. Check component.index.urls.${error ? ` The last check failed too: ${error}` : ""}`,
      retry: true,
    };
  if (s.error)
    return {
      tone: "warning",
      title: `${name}: showing the list from ${age || "before"}`,
      text: `${error} ${FIX} Until then, installing needs a package file.`,
      retry: true,
      file: true,
    };
  const facts = [name, plural(s.components, "component"), age && `checked ${age}`];
  if (s.state === "expired") facts.push("its list is due to be renewed");
  return { tone: "quiet", title: facts.filter(Boolean).join(" · ") };
}

/** What an empty page says: why there is nothing, and what gives something. Troubles have their own lines above it. */
export function emptyText(l: Pick<IndexList, "sources" | "error">): { title: string; body: string } {
  const add = "Add an index, your own or somebody else's (its address and its public key), or install a package file (.kpkg).";
  if (l.error || l.sources.some((s) => s.error || s.state === "frozen")) return { title: "Nothing to browse yet", body: "What is wrong with the index, and what to do, is above. You can also add another index, or install a package file (.kpkg)." };
  if (!l.sources.length) return { title: "No index is set up", body: `component.index.urls is empty, so there is no list to read. ${add}` };
  if (l.sources.some((s) => s.state === "empty")) return { title: "Nothing to browse yet", body: "Kild has not read the index yet. It does so on its own, or now with Check now." };
  if (l.sources.every((s) => s.state === "notReady")) return { title: "Kild's own index is not published yet", body: `So there is no list to browse for now. ${add}` };
  return { title: "The index lists no components yet", body: `It was read and it is fine, only empty. ${add}` };
}

/** "Checked 2 hours ago." for all indexes together: as old as the oldest of them. */
export function checkedText(sources: readonly IndexSource[], now: number): string {
  const at = sources.flatMap((s) => (s.checkedAt ? [s.checkedAt] : [])).toSorted()[0];
  return at ? `Checked ${since(at, now)}.` : "";
}

// ---------------------------------------------------------------- withdrawn versions

export interface RevokedText {
  title: string;
  body: string;
  malware: boolean;
  /** The way out: the version to install, and what the button says. */
  way?: { version: string; label: string; update: boolean };
}

/** alive: its instances that run now. */
export function revokedText(i: IndexItem, rev: IndexRevocation, alive: number, now: number): RevokedText {
  const at = i.installed!;
  const malware = rev.type === "malware";
  const parts: string[] = [];
  if (malware) parts.push(alive ? "This version contains malicious code. Stop it now, then change every secret it could see." : "This version contains malicious code. Do not start it again, and change every secret it could see.");
  parts.push(`Reason: ${sentence(rev.reason)}`);
  if (alive) parts.push(malware ? "It is still running." : "It is still running, because stopping it could take your sites down.");
  let way: RevokedText["way"];
  if (i.update) {
    const v = i.latest!.version;
    const fixes = !!rev.fixed && compareVersions(v, rev.fixed) >= 0;
    parts.push(`Update to ${v}${fixes ? ", which fixes this" : ""}.`);
    way = { version: v, label: "Update", update: true };
  } else if (rev.fixed) {
    parts.push(`${rev.fixed} fixes this, but it cannot be installed here${i.latest?.blocked ? `: ${sentence(i.latest.blocked)}` : " yet: check the index again."}`);
  } else {
    const back = malware || at.previousRevoked ? undefined : at.previous;
    parts.push(`No fixed version exists yet. ${back ? `Go back to ${back} or switch to another component.` : "Switch to another component."}`);
    if (back) way = { version: back, label: `Go back to ${back}`, update: false };
  }
  return { title: `${i.name} ${at.version} was withdrawn on ${day(rev.date, now)}`, body: parts.join(" "), malware, way };
}

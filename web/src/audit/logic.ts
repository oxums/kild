// Pure logic of the audit log screen: the URL filter, the API query it maps
// to, action families and their colours, client-side matching (for the live
// "new entries" pill and the mock), stable JSON for the before/after diff and
// where a target lives in the app. React-free: unit-tested in logic.test.ts.
import type { AuditEntry } from "@/gen/api/types.gen";
import { getSetting } from "@/settings/store";

export type { AuditEntry };

/** The screen's tunables (ui.audit.* settings), read when used. */
export const AUDIT_UI = {
  /** Row height in px; fixed, so the virtual list never shifts. */
  get rowHeight() { return getSetting("ui.audit.row_height"); },
  /** Entries per page (limit=). */
  get pageSize() { return getSetting("ui.audit.page_size"); },
  /** ms before a typed filter (action, text) goes into the URL and the query. */
  get typeDebounce() { return getSetting("ui.audit.type_debounce"); },
  /** Rows from the end at which the next page loads. */
  get prefetchRows() { return getSetting("ui.audit.prefetch_rows"); },
  /** Relative times refresh this often (ms). */
  get tick() { return getSetting("ui.audit.tick"); },
};

export const RANGES = ["1h", "24h", "7d", "30d", "90d"] as const;
export type RangePreset = (typeof RANGES)[number];
const RANGE_MS: Record<RangePreset, number> = { "1h": 3_600_000, "24h": 86_400_000, "7d": 7 * 86_400_000, "30d": 30 * 86_400_000, "90d": 90 * 86_400_000 };

/** Who did it, in words that follow "Only". main: also with a token made in such a session (D388). */
export const KINDS = { user: "signed in here", token: "with an access token", main: "through the main instance", system: "Kild itself" } as const;
export type ActorKind = keyof typeof KINDS;
const kindOf = (v: unknown) => (typeof v === "string" && Object.hasOwn(KINDS, v) ? (v as ActorKind) : undefined);

/** The filter as it lives in the URL (/audit?actor=…&action=member.*&range=7d). Names match the API's query parameters. */
export interface AuditFilter {
  actor?: string;
  actorKind?: ActorKind;
  action?: string;
  targetKind?: string;
  target?: string;
  workspaceId?: string;
  projectId?: string;
  /** A relative window; ignored when since/until are set. */
  range?: RangePreset;
  /** RFC 3339. */
  since?: string;
  until?: string;
  q?: string;
}

/** Search params of /audit: the filter plus the open entry. */
export interface AuditSearch extends AuditFilter {
  entry?: string;
  /** Run the integrity check on open (palette action). */
  verify?: true;
}

const FILTER_KEYS = ["actor", "actorKind", "action", "targetKind", "target", "workspaceId", "projectId", "range", "since", "until", "q"] as const;

const str = (v: unknown, max = 200) => (typeof v === "string" && v.trim() !== "" ? v.trim().slice(0, max) : undefined);
const iso = (v: unknown) => {
  const s = str(v);
  return s && !Number.isNaN(Date.parse(s)) ? new Date(s).toISOString() : undefined;
};

/** Validates raw search params (the router's validateSearch). Unknown or malformed values are dropped, never thrown. */
export function parseSearch(s: Record<string, unknown>): AuditSearch {
  const out: AuditSearch = {
    actor: str(s.actor),
    actorKind: kindOf(s.actorKind),
    action: str(s.action),
    targetKind: str(s.targetKind),
    target: str(s.target),
    workspaceId: str(s.workspaceId),
    projectId: str(s.projectId),
    range: RANGES.includes(s.range as RangePreset) ? (s.range as RangePreset) : undefined,
    since: iso(s.since),
    until: iso(s.until),
    q: str(s.q),
    entry: str(s.entry),
    verify: s.verify === true || s.verify === "1" || s.verify === 1 ? true : undefined,
  };
  for (const k of Object.keys(out) as (keyof AuditSearch)[]) if (out[k] === undefined) delete out[k];
  return out;
}

/** Only the filter part of the search (no entry / verify). */
export function filterOf(s: AuditSearch): AuditFilter {
  const f: AuditFilter = {};
  for (const k of FILTER_KEYS) if (s[k] !== undefined) (f as Record<string, unknown>)[k] = s[k];
  return f;
}

export const isFiltered = (f: AuditFilter) => FILTER_KEYS.some((k) => f[k] !== undefined);

/** The time window the filter means right now. */
export function windowOf(f: AuditFilter, now = Date.now()): { since?: string; until?: string } {
  if (f.since || f.until) return { since: f.since, until: f.until };
  if (f.range) return { since: new Date(now - RANGE_MS[f.range]).toISOString() };
  return {};
}

/** "member." and "member" both mean every member.* action; an exact action stays as typed. */
export function normaliseAction(a: string): string {
  const t = a.trim();
  if (t.endsWith("*")) return t;
  if (t.endsWith(".")) return `${t}*`;
  return t;
}

/** Query parameters for GET /v1/audit and /v1/audit/export (relative ranges resolve against now). */
export function apiParams(f: AuditFilter, now = Date.now()): URLSearchParams {
  const p = new URLSearchParams();
  const set = (k: string, v?: string) => v && p.set(k, v);
  set("actor", f.actor);
  set("actorKind", f.actorKind);
  set("action", f.action && normaliseAction(f.action));
  set("targetKind", f.targetKind);
  set("target", f.target);
  set("workspaceId", f.workspaceId);
  set("projectId", f.projectId);
  const w = windowOf(f, now);
  set("since", w.since);
  set("until", w.until);
  set("q", f.q);
  return p;
}

export type ExportFormat = "csv" | "jsonl";

/** A download link for the export: same filters, cookie auth, plain navigation. */
export function exportUrl(f: AuditFilter, format: ExportFormat, now = Date.now()): string {
  const p = apiParams(f, now);
  p.set("format", format);
  return `/v1/audit/export?${p}`;
}

// ---------------------------------------------------------------- actions

/** Known families (the first segment of an action), offered as prefixes while typing. Order: most looked-for first. */
export const FAMILIES = ["member", "invite", "user", "auth", "sso", "token", "component", "deploy", "backup", "backup_destination", "volume", "instance", "audit", "setting", "webhook", "notify", "workspace", "project"] as const;

export type FamilyTone = "accent" | "live" | "warning" | "danger" | "building" | "queued" | "staged" | "neutral";

const FAMILY_TONE: Record<string, FamilyTone> = {
  member: "accent",
  invite: "accent",
  workspace: "accent",
  user: "staged",
  auth: "live",
  sso: "live",
  token: "live",
  component: "building",
  deploy: "building",
  project: "building",
  backup: "queued",
  backup_destination: "queued",
  volume: "queued",
  instance: "warning",
  setting: "warning",
  audit: "neutral",
};

export const familyOf = (action: string) => action.split(".")[0] ?? action;

/** Destructive verbs read red whatever the family, so a deletion stands out while scanning. */
const DANGER = /\.(deleted|removed|revoked|delete|break_glass|disabled|only_disabled)$|\.restore/;

export function actionTone(action: string): FamilyTone {
  if (DANGER.test(action) || action === "auth.break_glass") return "danger";
  return FAMILY_TONE[familyOf(action)] ?? "neutral";
}

/** Suggestions for the action field: family prefixes, then known actions that start with what is typed. */
export function actionSuggestions(typed: string, seen: readonly string[] = []): string[] {
  const t = typed.trim().toLowerCase();
  const prefixes = FAMILIES.map((f) => `${f}.*`);
  const exact = [...new Set(seen)].sort();
  const all = [...prefixes, ...exact];
  return t ? all.filter((s) => s.startsWith(t.replace(/\*$/, "")) && s !== t) : prefixes;
}

/** "member.role_changed" → "role changed", for the pill's second half. */
export const verbOf = (action: string) => action.slice(familyOf(action).length + 1).replace(/[._]/g, " ");

// ---------------------------------------------------------------- matching

/** Whether e matches f (the server's rules, minus the free-text column set). Used for live entries and the mock. */
export function matches(e: AuditEntry, f: AuditFilter, now = Date.now()): boolean {
  if (f.actor && e.actorId !== f.actor) return false;
  if (f.actorKind && e.actorKind !== f.actorKind) return false;
  if (f.action) {
    const a = normaliseAction(f.action);
    if (a.endsWith("*") ? !e.action.startsWith(a.slice(0, -1)) : e.action !== a) return false;
  }
  if (f.targetKind && e.targetKind !== f.targetKind) return false;
  if (f.target && e.targetId !== f.target) return false;
  if (f.workspaceId && e.workspaceId !== f.workspaceId) return false;
  if (f.projectId && e.projectId !== f.projectId) return false;
  const w = windowOf(f, now);
  const t = Date.parse(e.time);
  if (w.since && t < Date.parse(w.since)) return false;
  if (w.until && t > Date.parse(w.until)) return false;
  if (f.q) {
    const q = f.q.toLowerCase();
    if (![e.action, e.targetName, e.actorName, e.ip].some((v) => v?.toLowerCase().includes(q))) return false;
  }
  return true;
}

// ---------------------------------------------------------------- values

/** Pretty JSON with sorted keys, so a diff shows what changed and not how keys were ordered. Absent → null. */
export function prettyJson(v: unknown): string | null {
  if (v === undefined || v === null) return null;
  const sort = (x: unknown): unknown =>
    Array.isArray(x) ? x.map(sort) : x && typeof x === "object" ? Object.fromEntries(Object.keys(x).sort().map((k) => [k, sort((x as Record<string, unknown>)[k])])) : x;
  return JSON.stringify(sort(v), null, 2);
}

/** Top-level keys whose value differs between before and after (added, removed or changed). */
export function changedKeys(before: unknown, after: unknown): string[] {
  const obj = (v: unknown) => (v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : {});
  const a = obj(before);
  const b = obj(after);
  return [...new Set([...Object.keys(a), ...Object.keys(b)])].filter((k) => prettyJson(a[k]) !== prettyJson(b[k])).sort();
}

// ---------------------------------------------------------------- targets

export type TargetLink = { to: "/components/$id"; params: { id: string } } | { to: "/settings/backups" } | { to: "/tokens" } | { to: "/settings"; search: { section: string } };

/** Where a target can be opened in the app; undefined when it has no page (or no longer exists by kind). */
export function targetLink(e: Pick<AuditEntry, "targetKind" | "targetId">): TargetLink | undefined {
  switch (e.targetKind) {
    case "component":
      return e.targetId ? { to: "/components/$id", params: { id: e.targetId } } : undefined;
    case "backup":
    case "backup_destination":
    case "restore":
    case "instance_export":
      return { to: "/settings/backups" };
    case "token":
      return { to: "/tokens" };
    case "audit":
      return { to: "/settings", search: { section: "audit.retention" } };
  }
  return undefined;
}

// ---------------------------------------------------------------- time

export const fullTime = (t: string) =>
  new Date(t).toLocaleString(undefined, { year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit", timeZoneName: "short" });

/** "14:03:21" today, "Dec 3 14:03" this year, else "2025-12-03". */
export function shortTime(t: string, now = Date.now()): string {
  const d = new Date(t);
  const n = new Date(now);
  const pad = (x: number) => String(x).padStart(2, "0");
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  if (d.toDateString() === n.toDateString()) return `${hm}:${pad(d.getSeconds())}`;
  if (d.getFullYear() === n.getFullYear()) return `${d.toLocaleString(undefined, { month: "short" })} ${d.getDate()} ${hm}`;
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

/** ms → "365 days", "6 hours", "forever" (0). */
export function humanDuration(ms: number): string {
  if (!ms) return "forever";
  const units: [number, string][] = [
    [86_400_000, "day"],
    [3_600_000, "hour"],
    [60_000, "minute"],
  ];
  for (const [u, name] of units) if (ms >= u && ms % u === 0) return `${ms / u} ${name}${ms / u === 1 ? "" : "s"}`;
  return `${Math.round(ms / 1000)} seconds`;
}

/** Whether the window reaches further back than retention keeps (so missing entries were pruned, not absent). */
export function beyondRetention(f: AuditFilter, retentionMs: number, now = Date.now()): boolean {
  if (!retentionMs) return false;
  const since = windowOf(f, now).since;
  return !since || Date.parse(since) < now - retentionMs;
}

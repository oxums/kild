// Pure backup logic, unit-tested in logic.test.ts: what a backup is of, day
// groups for the timeline, retention in words, schedules in a time zone, the
// restore wizard's state machine and the target checks.
import type { EnvironmentView, Resource } from "@/api/types";
import { ApiError } from "@/api/api";
import { whole } from "@/data/ha/parts";
import { describeCron, nextRuns, parseCron, type Cron } from "@/forms/cron";
import type { Backup, BackupState, Problem, Restore, RestoreInput, RestoreState, Retention, StepState } from "./types";

// ---------------------------------------------------------------- subject

export interface Subject {
  envId: string;
  /** The resource the backups are of. */
  resourceId: string;
  name: string;
  kind: Resource["kind"];
  engine?: string;
  /** Opened from this volume: a database's data volume is backed up through its database (a file copy of a live database is corrupt). */
  viaVolume?: { id: string; name: string };
}

const ENGINES: [RegExp, string][] = [
  [/postgres|postgis|timescale|pgvector/i, "postgres"],
  [/mariadb/i, "mariadb"],
  [/mysql|percona/i, "mysql"],
  [/dragonfly/i, "dragonfly"],
  [/redis|valkey|keydb/i, "redis"],
  // The names match the server's backup engines (core/backup/detect.go).
  [/mongo/i, "mongo"],
  [/couchdb/i, "couchdb"],
  [/qdrant/i, "qdrant"],
  [/scylla/i, "scylla"],
  [/clickhouse/i, "clickhouse"],
];

/** The database engine a resource runs, from its image or its logo. */
export function engineOf(r: Pick<Resource, "source" | "icon"> | undefined): string | undefined {
  const hay = `${r?.source?.image ?? ""} ${r?.icon?.kind === "svgl" ? r.icon.value : ""}`;
  return ENGINES.find(([re]) => re.test(hay))?.[1];
}

/**
 * What "Backups" means for a canvas id: a database (or a service) is backed up
 * itself; a volume attached to a database goes through the database; any
 * other volume is backed up as files.
 */
export function subjectOf(view: EnvironmentView | undefined, id: string): Subject | undefined {
  if (!view) return undefined;
  const envId = view.environment.id;
  const own = view.resources.find((r) => r.id === id);
  if (own) return { envId, resourceId: own.id, name: own.name, kind: own.kind, engine: engineOf(own) };
  for (const r of view.resources) {
    const v = r.volumes.find((x) => x.id === id);
    if (!v) continue;
    if (r.kind === "database") return { envId, resourceId: r.id, name: r.name, kind: r.kind, engine: engineOf(r), viaVolume: { id: v.id, name: v.name } };
    return { envId, resourceId: v.id, name: v.name, kind: "volume" };
  }
  return undefined;
}

/** Why a resource can't be backed up, or false. */
export function cannotBackUp(s: Pick<Subject, "kind"> | undefined): string | false {
  if (!s) return "Select a database, service or volume first";
  if (s.kind === "function" || s.kind === "cron" || s.kind === "sandbox") return `A ${s.kind} keeps no data of its own; back up the database or volume it writes to`;
  return false;
}

/** Resources of an environment that can have backups: databases, volumes, buckets, machines, and services with volumes. */
export function backupable(view: EnvironmentView | undefined): Resource[] {
  return whole(view?.resources ?? []).filter((r) => r.kind === "database" || r.kind === "volume" || r.kind === "bucket" || r.kind === "vm" || (r.kind === "service" && r.volumes.length > 0));
}

// ---------------------------------------------------------------- states

export type Tone = "live" | "building" | "queued" | "crashed" | "old";

export const backupTone: Record<BackupState, Tone> = { queued: "queued", running: "building", succeeded: "live", failed: "crashed" };
export const restoreTone: Record<RestoreState, Tone> = {
  preparing: "building",
  restoring: "building",
  verifying: "building",
  ready: "live",
  swapped: "old",
  failed: "crashed",
  aborted: "old",
  done: "old",
};
export const toneText: Record<Tone, string> = { live: "text-live", building: "text-building", queued: "text-queued", crashed: "text-crashed", old: "text-old" };
export const toneBg: Record<Tone, string> = { live: "bg-live", building: "bg-building", queued: "bg-queued", crashed: "bg-crashed", old: "bg-old" };

/** A restore test that hasn't finished (queued or running). */
export const testRunning = (t: Backup["restoreTest"] | undefined) => t?.state === "queued" || t?.state === "running";
export const inFlight = (b: Pick<Backup, "state">) => b.state === "queued" || b.state === "running";
export const restoreActive = (r: Pick<Restore, "state">) => r.state === "preparing" || r.state === "restoring" || r.state === "verifying";
/** Started and not finished either way: shows as a badge and can be resumed or aborted. */
export const restoreOpen = (r: Pick<Restore, "state">) => restoreActive(r) || r.state === "ready";

export const TRIGGER_LABEL: Record<Backup["trigger"], string> = { schedule: "Scheduled", manual: "Manual", pre_restore: "Before restore", export: "Export" };
export const METHOD_LABEL: Record<string, string> = { auto: "Automatic", dump: "Logical dump", archive: "File archive", snapshot: "Snapshot", base: "Base backup", machine: "Whole disk", none: "Nothing to back up" };

// ---------------------------------------------------------------- timeline

export interface DayGroup {
  key: string;
  label: string;
  items: Backup[];
}

const dayKey = (d: Date) => `${d.getFullYear()}-${d.getMonth()}-${d.getDate()}`;
const dayFmt = new Intl.DateTimeFormat(undefined, { weekday: "short", day: "numeric", month: "short" });
const dayFmtYear = new Intl.DateTimeFormat(undefined, { day: "numeric", month: "short", year: "numeric" });

/** Newest first, grouped by local day: "Today", "Yesterday", "Mon 9 Dec", "3 Mar 2025". */
export function groupByDay(items: readonly Backup[], now = Date.now()): DayGroup[] {
  const today = new Date(now);
  const yesterday = new Date(now - 86_400_000);
  const out: DayGroup[] = [];
  for (const b of items) {
    const d = new Date(b.createdAt);
    const key = dayKey(d);
    let g = out.at(-1);
    if (g?.key !== key) {
      const label =
        key === dayKey(today) ? "Today" : key === dayKey(yesterday) ? "Yesterday" : d.getFullYear() === today.getFullYear() ? dayFmt.format(d) : dayFmtYear.format(d);
      g = { key, label, items: [] };
      out.push(g);
    }
    g.items.push(b);
  }
  return out;
}

/** Tier chips, biggest first, without "last" (implied by being recent). */
export function tierChips(tiers: readonly string[]): string[] {
  const order = ["monthly", "weekly", "daily", "hourly"];
  return order.filter((t) => tiers.includes(t));
}

// ---------------------------------------------------------------- retention

const and = (l: string[]) => (l.length < 2 ? (l[0] ?? "") : `${l.slice(0, -1).join(", ")} and ${l.at(-1)}`);

/** "Keeps the last 7, 24 hourly, 7 daily, 4 weekly and 6 monthly backups", or "Keeps every backup". */
export function retentionSummary(r: Retention): string {
  const parts: string[] = [];
  if (r.keepLast) parts.push(`the last ${r.keepLast}`);
  for (const k of ["hourly", "daily", "weekly", "monthly"] as const) if (r[k]) parts.push(`${r[k]} ${k}`);
  if (!parts.length) return "Keeps every backup until you delete it";
  return `Keeps ${and(parts)} ${parts.length === 1 && r.keepLast === 1 ? "backup" : "backups"}; pinned ones are always kept`;
}

/** How far back the retention reaches, roughly: "about 6 months". */
export function retentionReach(r: Retention): string {
  const days = Math.max(r.monthly * 30, r.weekly * 7, r.daily, r.hourly / 24);
  if (!days) return r.keepLast ? `the last ${r.keepLast}` : "forever";
  if (days >= 60) return `about ${Math.round(days / 30)} months`;
  if (days >= 14) return `about ${Math.round(days / 7)} weeks`;
  if (days >= 2) return `about ${Math.round(days)} days`;
  return `about ${Math.max(1, Math.round(days * 24))} hours`;
}

// ---------------------------------------------------------------- schedules in a time zone

/** Wall-clock fields of an instant in a zone. */
function wall(t: number, tz: string): { y: number; mo: number; d: number; h: number; mi: number } {
  const parts = Object.fromEntries(
    new Intl.DateTimeFormat("en-US", { timeZone: tz, hourCycle: "h23", year: "numeric", month: "numeric", day: "numeric", hour: "numeric", minute: "numeric" })
      .formatToParts(new Date(t))
      .map((p) => [p.type, Number(p.value)]),
  ) as Record<string, number>;
  return { y: parts.year!, mo: parts.month!, d: parts.day!, h: parts.hour! % 24, mi: parts.minute! };
}

/** Offset of a zone at an instant, ms (wall − UTC). */
function offset(t: number, tz: string): number {
  const w = wall(t, tz);
  return Date.UTC(w.y, w.mo - 1, w.d, w.h, w.mi) - Math.floor(t / 60_000) * 60_000;
}

/** A valid IANA zone name, or UTC. */
export function zoneOr(tz: string | undefined): string {
  try {
    if (tz) Intl.DateTimeFormat("en-US", { timeZone: tz }); // throws RangeError for an unknown zone
    return tz || "UTC";
  } catch {
    return "UTC";
  }
}

/**
 * The next runs of a cron read in `tz` (cron fields are that zone's wall
 * clock). Steps on a fake-UTC wall clock with forms/cron, then maps each wall
 * time back to an instant. Wall times skipped by a DST jump run an hour late,
 * like cronie.
 */
export function nextRunsIn(c: Cron, from: Date, count: number, tz: string): Date[] {
  const z = zoneOr(tz);
  if (z === "UTC") return nextRuns(c, from, count);
  const fake = new Date(from.getTime() + offset(from.getTime(), z));
  return nextRuns(c, fake, count).map((w) => {
    const guess = w.getTime() - offset(w.getTime(), z);
    return new Date(w.getTime() - offset(guess, z));
  });
}

/** "Every day at 03:00 Europe/Rome", or the parse error. */
export function explainSchedule(expr: string, tz: string): { ok: true; text: string; cron: Cron } | { ok: false; text: string } {
  const c = parseCron(expr);
  if ("error" in c) return { ok: false, text: c.error };
  return { ok: true, text: describeCron(c).replace(/ UTC\b/, zoneOr(tz) === "UTC" ? " UTC" : ` ${zoneOr(tz)}`), cron: c };
}

/** "in 5m", "in 3h 20m", "in 2d". */
export function until(ms: number): string {
  const m = Math.max(0, Math.round(ms / 60_000));
  if (m < 1) return "in under a minute";
  if (m < 60) return `in ${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `in ${h}h${m % 60 ? ` ${m % 60}m` : ""}`;
  return `in ${Math.round(h / 24)}d`;
}

// ---------------------------------------------------------------- errors

/**
 * Any error as what / why / fix: a run's own problem (store.BackupError), an
 * export's (dr.Error: why, fix and command optional), an ApiError, or anything
 * thrown. Backup problems reach the API as title = what, detail = "why Fix: fix"
 * (core/backup Problem.Problem); other details are split before their first
 * imperative sentence. What was sent is wrong (422) without a fix of its own:
 * sending it again would not help, so none is made up.
 */
export function problemOf(err: unknown): Problem {
  if (err && typeof err === "object" && !(err instanceof Error) && "what" in err && "code" in err) {
    const e = err as { code: string; what: string; why?: string; fix?: string; command?: string };
    return { code: e.code, what: e.what, why: e.why ?? "", fix: [e.fix, e.command && `\`${e.command}\``].filter(Boolean).join(" ") };
  }
  if (err instanceof ApiError) {
    const detail = err.detail ?? "";
    // "forbidden: you may not deploy this resource" (core/authz).
    if (err.code === "forbidden") {
      const why = detail.replace(/^forbidden: /, "").replace(/\.?$/, ".");
      return { code: err.code, what: err.message, why: why.length > 1 ? why.charAt(0).toUpperCase() + why.slice(1) : "Your role doesn't allow it.", fix: "Ask an owner or admin for a role that may, or to do it for you." };
    }
    const cut = detail.indexOf(" Fix: ");
    const [why, ...fix] = cut >= 0 ? [detail.slice(0, cut), detail.slice(cut + 6)] : detail.split(/(?<=\.)\s+(?=(?:Run|Set|Use|Check|Free|Install|Try|Open|Pick|Add|Start|Repeat|Wait|Unpin|Load|Enter|Raise|Delete|Point)\b)/);
    return { code: err.code ?? String(err.status), what: err.message, why: why || "The server refused the request.", fix: fix.join(" ") || (err.status === 0 ? "Check that the server is running and reachable." : err.status === 422 ? "" : "Try again; if it keeps failing, check `kild logs` on the server.") };
  }
  return { code: "unknown", what: "Something went wrong", why: err instanceof Error ? err.message : String(err), fix: "Try again; if it keeps failing, check `kild logs` on the server." };
}

// ---------------------------------------------------------------- restore

/** The fallback steps (from the state) when a restore carries none; the server always sends its own. */
export const RESTORE_STEPS = ["preparing", "restoring", "verifying", "ready"] as const;
/** core/backup restoreSteps, plus the state names the fallback uses. */
export const STEP_LABEL: Record<string, string> = {
  check: "Check the backup and target",
  pre_restore_backup: "Back up current data",
  volume: "Create a new volume",
  workload: "Start a throwaway workload",
  restore: "Restore data",
  verify: "Verify",
  cleanup: "Clean up",
  replay: "Go back to the moment",
  keep: "Keep the copy running",
  preparing: "Prepare",
  restoring: "Restore data",
  verifying: "Verify",
  ready: "Ready to swap",
};

/** What two steps do when a restore goes to a moment: the log is replayed, and the copy stays up to look at. */
const MOMENT_STEP: Record<string, string> = { restore: "replay", cleanup: "keep" };

/** The steps to draw: the server's, or the standard four from the state. */
export function stepsOf(r: Pick<Restore, "steps" | "state" | "targetTime">): { name: string; state: StepState; message?: string; startedAt?: string | null; finishedAt?: string | null }[] {
  if (r.steps?.length) return r.targetTime ? r.steps.map((s) => ({ ...s, name: MOMENT_STEP[s.name] ?? s.name })) : r.steps;
  const at = RESTORE_STEPS.indexOf(r.state as (typeof RESTORE_STEPS)[number]);
  return RESTORE_STEPS.map((name, i) => ({
    name,
    state: r.state === "swapped" || (at >= 0 && i < at) || (r.state === "ready" && i === at) ? "done" : i === at ? "running" : r.state === "failed" && i === 0 ? "failed" : "pending",
  }));
}

/** 0..1 through the steps: done ones count fully, a running one half. */
export function restoreProgress(r: Pick<Restore, "steps" | "state">): number {
  const s = stepsOf(r);
  if (!s.length) return 0;
  const n = s.reduce((a, x) => a + (x.state === "done" || x.state === "skipped" ? 1 : x.state === "running" ? 0.5 : 0), 0);
  return n / s.length;
}

/** Whether a backup can go into a target resource, and if not, why and what to do. */
export function targetMismatch(b: Pick<Backup, "method" | "engine" | "resourceName">, target: Pick<Resource, "kind" | "name" | "source" | "icon"> | undefined): string | null {
  if (!target) return "Pick a resource to restore into.";
  // A machine's backup makes a second machine beside the target; nothing else can take it.
  if ((b.method as string) === "machine" || target.kind === "vm")
    return (b.method as string) === "machine" && target.kind === "vm" ? null : target.kind === "vm" ? `This is a backup of ${b.resourceName}, which is no machine. Copy the files into ${target.name} over SSH, or restore it into what it came from.` : `This is a machine's whole disk. It restores beside a virtual machine, and ${target.name} is a ${target.kind}.`;
  if (b.method === "base") {
    const e = engineOf(target);
    if (target.kind !== "database" || (e && e !== "postgres")) return `The archive holds ${b.resourceName}'s Postgres data, and ${target.name} ${target.kind === "database" ? `runs ${e}` : `is a ${target.kind}`}. Restore into a Postgres database, or add one from the template gallery first.`;
    return null;
  }
  if (b.method === "dump") {
    if (target.kind !== "database") return `${b.resourceName}'s backup is a ${b.engine || "database"} dump; it restores into a database, and ${target.name} is a ${target.kind}.`;
    const e = engineOf(target);
    const want = b.engine?.toLowerCase();
    if (e && want && e !== want && !(e === "mariadb" && want === "mysql") && !(e === "mysql" && want === "mariadb"))
      return `The backup is a ${b.engine} dump and ${target.name} runs ${e}. Restore into a ${b.engine} database, or add one from the template gallery first.`;
    return null;
  }
  if (target.kind === "database") return `This is a file backup of ${b.resourceName}; restore it into a volume, not a running database.`;
  return null;
}

export type WizardStep = "backup" | "target" | "progress";

/** A moment to restore to (point-in-time recovery). */
export interface Moment {
  /** RFC 3339 with an offset. */
  targetTime: string;
  /** The archive, when it must be a certain one; else the newest that holds the moment. */
  chainId?: string;
}

/** POST /v1/restores: from a backup, or to a moment, for which the server picks the base backup. */
export function restoreInput(from: { backupId?: string; moment?: Moment }, source: Pick<Subject, "envId" | "resourceId">, targetEnvironmentId: string, targetResourceId: string): RestoreInput {
  const target = { targetEnvironmentId, targetResourceId };
  return from.moment ? { ...from.moment, sourceEnvironmentId: source.envId, sourceResourceId: source.resourceId, ...target } : { backupId: from.backupId, ...target };
}

export interface WizardState {
  step: WizardStep;
  /** Restore from this backup, or to this moment. */
  backupId?: string;
  moment?: Moment;
  targetEnvId?: string;
  targetResourceId?: string;
  restoreId?: string;
}

export type WizardAction =
  | { type: "pickBackup"; id: string }
  | { type: "pickMoment"; moment: Moment }
  | { type: "pickTarget"; envId: string; resourceId?: string }
  | { type: "pickResource"; id: string }
  | { type: "back" }
  | { type: "started"; restoreId: string }
  | { type: "reset" };

/** The restore wizard: pick a backup → pick where → watch it stage. Started restores never go back. */
export function wizard(s: WizardState, a: WizardAction): WizardState {
  switch (a.type) {
    case "pickBackup":
      return s.restoreId ? s : { ...s, backupId: a.id, moment: undefined, step: "target" };
    case "pickMoment":
      return s.restoreId ? s : { ...s, moment: a.moment, backupId: undefined, step: "target" };
    case "pickTarget":
      return s.restoreId ? s : { ...s, targetEnvId: a.envId, targetResourceId: a.resourceId };
    case "pickResource":
      return s.restoreId ? s : { ...s, targetResourceId: a.id };
    case "back":
      return s.restoreId || s.step === "backup" ? s : { ...s, step: "backup" };
    case "started":
      return { ...s, restoreId: a.restoreId, step: "progress" };
    case "reset":
      return { step: "backup" };
  }
}

/** The same resource in another environment: same name, else same kind and engine. */
export function counterpart(src: Pick<Resource, "name" | "kind" | "source" | "icon">, view: EnvironmentView | undefined): Resource | undefined {
  const list = view?.resources ?? [];
  return list.find((r) => r.name === src.name && r.kind === src.kind) ?? list.find((r) => r.kind === src.kind && engineOf(r) === engineOf(src));
}

export const isStale = (lastGood: string | undefined | null, staleMs: number, now = Date.now()) => !lastGood || now - Date.parse(lastGood) > staleMs;

// The guided Postgres major version upgrade (D364): its REST seam and the pure
// logic behind the screens. The server's side is core/api/ops_pg_upgrade.go and
// core/pgupgrade; what is decided there (phase, noHarm, canRevert) is only put
// into words here.
//
// The words follow what others learned: RDS blue/green gives a switchover a
// time limit and undoes everything past it, Render and Heroku take the time on
// a copy as the estimate, Railway and PlanetScale keep a way back open for a
// while and say what it loses.
import { getDatabaseUpgrade, upgradeDatabase } from "@/gen/api/sdk.gen";
import type * as Gen from "@/gen/api/types.gen";
import { o, backendOf } from "@/traces/http";
import { tagOf } from "./image-switch";

// ---------------------------------------------------------------- types
// The generated ones, with null where Go's pointers may be nil: the document does not say that.

export type UpgradePhase = Gen.UpgradeState["phase"];
export type UpgradeMethod = Gen.UpgradePlan["method"];
export type Finding = Gen.UpgradeFinding;
export type Compared = Gen.UpgradeCompared;
export type UpgradeStep = Gen.RestoreStep;
export type UpgradeRun = Omit<Gen.UpgradeRun, "compared" | "error"> & { compared: Compared | null; error: Gen.BackupError | null };
/** What going back would lose. known false: nobody can tell, so never show rows then. */
export type Written = Gen.UpgradeWritten;
export type UpgradeState = Omit<Gen.UpgradeState, "rehearsal" | "run" | "revert" | "writes"> & { rehearsal: UpgradeRun | null; run: UpgradeRun | null; revert: UpgradeRun | null; writes: Written | null };
export type UpgradePlan = Gen.UpgradePlan;
export type UpgradeInput = Omit<Gen.UpgradeActInBody, "method"> & { method?: UpgradeMethod };

export interface UpgradeApi {
  /** writes: also ask the running database what going back would lose. */
  state(id: string, writes?: boolean): Promise<UpgradeState>;
  act(id: string, input: UpgradeInput): Promise<{ plan: UpgradePlan | null; state: UpgradeState }>;
  /** A run's log, followed until the run ends or signal aborts. */
  logs(runId: string, onText: (chunk: string) => void, signal: AbortSignal): Promise<void>;
}

const live: UpgradeApi = {
  state: async (id, writes) => (await getDatabaseUpgrade({ ...o, path: { id }, query: { writes: writes || undefined } })).data,
  act: async (id, body) => (await upgradeDatabase({ ...o, path: { id }, body })).data,
  async logs(id, onText, signal) {
    const { data } = await o.client.get<{ 200: ReadableStream<Uint8Array> | null }, unknown, true>({ ...o, url: "/v1/restores/{id}/logs", path: { id }, query: { follow: true }, parseAs: "stream", signal });
    const reader = data?.getReader();
    const text = new TextDecoder();
    for (;;) {
      const next = await reader?.read();
      if (!next || next.done) return;
      onText(text.decode(next.value, { stream: true }));
    }
  },
};

const b = backendOf<UpgradeApi>(live, () => import("./upgrade-mock").then((m) => m.mockUpgrade()));
/** Use this, never `live` or the mock directly. */
export const upgradeApi = b.api;
/** Tests: replace the backend. */
export const setUpgradeApi = b.setOverride;

// ---------------------------------------------------------------- versions

// shortcut: the newest major Kild offers by itself; the server does not list them. Raise it with each release (postgresql.org/support/versioning), or take the list from the API once it has one.
const NEWEST = 19;

// "pg17" names the major wherever it stands ("2.19.0-pg17", "latest-pg17"); else the tag starts with it.
const TAG = [/(?<![a-z])pg(\d{1,2})(?:\.\d+)*(?=[.-]|$)/, /^(\d{1,2})(?:\.\d+)*(?=[.-]|$)/];
const majorIn = (tag: string) => TAG.map((re) => re.exec(tag)).find((m) => m);

/** The Postgres major in an image's tag ("16.9-alpine" → 16), 0 when it does not say. */
export const pgMajor = (image: string): number => Number(majorIn(tagOf(image))?.[1] ?? 0);

/** The same image in another major: "postgres:16.9-alpine" → "postgres:18-alpine". */
export function imageAt(image: string, major: number): string {
  const ref = image.trim().split("@")[0] ?? "";
  const tag = tagOf(ref);
  const m = majorIn(tag);
  const repo = tag ? ref.slice(0, -tag.length - 1) : ref;
  const next = m ? tag.replace(m[0], m[0].startsWith("pg") ? `pg${major}` : String(major)) : String(major);
  // Not every PostGIS version is built for every Postgres: this one is, for 14 to 19.
  return `${repo}:${repo.endsWith("/postgis") ? next.replace(/-3\.\d+/, "-3.7") : next}`;
}

/** Majors newer than the running one, oldest first. listed: ui.add.versions.postgres, which people can extend. */
export function newerMajors(major: number, listed: string): number[] {
  if (!major) return [];
  const top = Math.max(NEWEST, ...listed.split(",").map((v) => Number.parseInt(v, 10) || 0));
  return Array.from({ length: Math.max(0, top - major) }, (_, i) => major + 1 + i);
}

/** Whether an image picked for a Postgres database is a newer major: then upgrading the data comes first. An unknown running version counts: the server knows it. */
export const upgradeComesFirst = (postgres: boolean, running: string, picked: string): boolean => postgres && pgMajor(picked) > pgMajor(running);

/** Images a finding names as having the missing extensions ("vector is in pgvector/pgvector:pg18; …"). */
export function imagesIn(f: Finding): string[] {
  if (f.code !== "extensions_missing") return [];
  return [...new Set([...(f.fix ?? "").matchAll(/ is in ([^\s;]+?)\.?(?=[;\s]|$)/g)].map((m) => m[1]!))];
}

/** What stands in the way first, then warnings, then what is good to know. */
export const byLevel = (fs: Finding[]): Finding[] => [...fs].sort((x, y) => LEVELS.indexOf(x.level) - LEVELS.indexOf(y.level));
const LEVELS: Finding["level"][] = ["block", "warn", "info"];

// ---------------------------------------------------------------- words

const plural = (n: number, one: string, many = `${one}s`) => `${n.toLocaleString("en")} ${n === 1 ? one : many}`;

/** 38_000 → "38 s", 200_000 → "3 min 20 s", 3_900_000 → "1 h 5 min". */
export function span(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 ? `${m} min ${s % 60} s` : `${m} min`;
  return m % 60 ? `${Math.floor(m / 60)} h ${m % 60} min` : `${m / 60} h`;
}

const inWords = (ms: number) => {
  const m = Math.max(1, Math.round(ms / 60_000));
  return m < 60 ? plural(m, "minute") : m < 24 * 60 ? plural(Math.round(m / 60), "hour") : plural(Math.round(m / (24 * 60)), "day");
};
/** "just now", "12 minutes ago", "3 days ago". */
export const agoWords = (iso: string, now: number) => (now - Date.parse(iso) < 30_000 ? "just now" : `${inWords(now - Date.parse(iso))} ago`);
/** "7 days", "5 hours": how long something is still kept. */
export const leftWords = (iso: string, now: number) => inWords(Date.parse(iso) - now);

/** "40 to 60 s", "50 s to 1 min 15 s". */
export function rangeWords(lo: number, hi: number): string {
  if (Math.round(hi / 1000) <= Math.round(lo / 1000)) return span(lo);
  return hi < 60_000 ? `${Math.round(lo / 1000)} to ${span(hi)}` : `${span(lo)} to ${span(hi)}`;
}

/** "Measured on the copy, 12 minutes ago. Expect 40 to 60 s." */
export const estimateText = (r: UpgradeRun, now: number) => `Measured on the copy, ${agoWords(r.endedAt ?? r.startedAt, now)}. Expect ${rangeWords(r.estimateMs, r.estimateMaxMs)}.`;

export const methodName: Record<UpgradeMethod, string> = { dump: "dump and restore", pg_upgrade: "pg_upgrade" };

export const fromName = (r: UpgradeRun) => (r.fromMajor ? String(r.fromMajor) : r.fromImage);
export const toName = (r: UpgradeRun) => (r.toMajor ? String(r.toMajor) : r.toImage);

/** Everything a comparison looked at, in one or two sentences. */
export function comparedText(c: Compared): string {
  const what = `${plural(c.tables, "table")}, ${plural(c.rows, "row")}, ${plural(c.sequences, "sequence")} and ${plural(c.extensions, "extension")} in ${plural(c.databases, "database")}`;
  if (c.differences.length) return `Compared ${what}. ${plural(c.differences.length, "thing is", "things are")} not the same.`;
  const counted = c.tables - c.hashed;
  return `Compared ${what}. All the same. ${counted <= 0 ? "Every table was compared row by row." : `${plural(c.hashed, "table was", "tables were")} compared row by row, in ${counted === 1 ? "the other one" : `the other ${counted.toLocaleString("en")}`} the rows were counted.`}`;
}

/** What going back would lose. null and unknown are the same here: nobody can tell. */
export function lossText(w: Written | null | undefined, upgradedTo: string): string {
  if (!w?.known) return `Kild can't tell how much was written since the upgrade to ${upgradedTo}. Assume that something was, and that it would be missing.`;
  if (w.rows === 0) return `Nothing was written since the upgrade to ${upgradedTo}, so nothing is lost.`;
  return `${plural(w.rows, "changed row")} since the upgrade to ${upgradedTo} would be missing.`;
}
export const losesData = (w: Written | null | undefined) => !w?.known || w.rows > 0;

// ---------------------------------------------------------------- phase to view

/** What the sheet shows. More than the server's phases: what the newest run ended as, and what the person asked to see. */
export type Stage = "off" | "unsupported" | "plan" | "rehearsing" | "rehearsed" | "stale" | "running" | "undoing" | "switching" | "upgraded" | "reverting" | "back" | "failed" | "stopped";

export function newestRun(s: UpgradeState): UpgradeRun | null {
  return [s.run, s.revert, s.rehearsal].filter((r) => r !== null).sort((x, y) => Date.parse(y.startedAt) - Date.parse(x.startedAt))[0] ?? null;
}

const BUSY: UpgradePhase[] = ["rehearsing", "running", "switching", "reverting"];
export const isBusy = (s: UpgradeState | undefined): boolean => !!s && BUSY.includes(s.phase);

/** planning: the person is choosing a version. enabled: the setting pgupgrade.enabled. */
export function stageOf(s: UpgradeState, planning = false, enabled = true): Stage {
  const n = newestRun(s);
  if (isBusy(s)) return n?.undoing ? "undoing" : (s.phase as Stage);
  if (!planning) {
    // What happened is told even where no new upgrade can start: a database that did not come back is "not running" too.
    if (s.phase === "failed" || s.phase === "upgraded") return s.phase;
    if (s.phase === "idle" && n?.state === "stopped") return "stopped";
    if (s.phase === "idle" && n?.mode === "revert" && n.state === "done") return "back";
  }
  if (!enabled) return "off";
  if (!s.supported) return "unsupported";
  return !planning && (s.phase === "rehearsed" || s.phase === "stale") ? s.phase : "plan";
}

export const canGoBack = (s: UpgradeState | undefined): boolean => !!s?.run?.canRevert && !isBusy(s);

/** The run that keeps the other version's volume, when that can be given up now. */
export const keeperOf = (s: UpgradeState | undefined): UpgradeRun | null => (s && !isBusy(s) ? ([s.revert, s.run].find((r) => r?.keptUntil && r.state !== "running") ?? null) : null);
/** Which version runs after r, and whose data is kept beside it. */
export const sidesOf = (r: UpgradeRun) => (r.state === "done" ? { runs: toName(r), kept: fromName(r) } : { runs: fromName(r), kept: toName(r) });

export const STEP_NAMES: Record<string, string> = { check: "Check", copy: "Copy", upgrade: "Upgrade", compare: "Compare", save: "Save the newer data", switch: "Switch" };
const HINTS: Record<string, string> = {
  check: "Extensions, settings, disk space",
  copy: "Next to the running database",
  upgrade: "On the copy, never on your data",
  compare: "Every table, sequence and extension",
  switch: "For real only, after you confirm",
};

/** The rows of the sheet. All five of an upgrade from the start, so nothing moves when it runs for real. */
export function stepsOf(r: UpgradeRun | null): UpgradeStep[] {
  const steps = r?.steps ?? [];
  const names = r?.mode === "revert" ? steps.map((s) => s.name) : ["check", "copy", "upgrade", "compare", "switch"];
  return names.map((name) => {
    const s = steps.find((x) => x.name === name) ?? { name, state: "pending" as const, startedAt: null, finishedAt: null, message: "" };
    return s.message || s.state !== "pending" || r?.mode === "revert" || (r?.mode === "run" && name === "switch") ? s : { ...s, message: HINTS[name] ?? "" };
  });
}

/** "Step 2 of 4, Copy": the running step, skipped ones not counted. "" when none runs. */
export function stepText(r: UpgradeRun | null): string {
  const steps = r?.steps.filter((s) => s.state !== "skipped") ?? [];
  const i = steps.findIndex((s) => s.state === "running");
  return i < 0 ? "" : `Step ${i + 1} of ${steps.length}, ${STEP_NAMES[steps[i]!.name] ?? steps[i]!.name}`;
}

export interface WritesClock {
  text: string;
  /** How far the estimate has run, 0 to 1. null: past it or without one, and nobody knows how much is left. */
  part: number | null;
}

/** How long writes have been stopped, honestly: against the estimate, then past it, with when Kild gives up by itself. null while the database takes writes. */
export function writesClock(s: UpgradeState, r: UpgradeRun, now: number): WritesClock | null {
  if (!r.writesStoppedAt || r.writesResumedAt) return null;
  const ms = Math.max(0, now - Date.parse(r.writesStoppedAt));
  if (r.undoing || !r.estimateMs) return { text: `Writes are stopped. ${span(ms)} so far.`, part: null };
  if (ms <= r.estimateMs) return { text: `Writes are stopped. ${span(ms)} of about ${span(r.estimateMs)}.`, part: ms / r.estimateMs };
  if (ms <= r.estimateMaxMs) return { text: `Writes are stopped. ${span(ms)}, expected at most ${span(r.estimateMaxMs)}.`, part: null };
  const old = fromName(r);
  const end = s.phase === "switching" ? `If ${toName(r)} does not start, ${old} comes back by itself.` : s.stopLimitMs ? `At ${span(s.stopLimitMs)} Kild gives up by itself and starts ${old} again.` : `You can stop it, then ${old} starts again.`;
  return { text: `Writes are stopped. ${span(ms)}, longer than on the copy. ${end}`, part: null };
}

const stoppedFor = (r: UpgradeRun) => (r.writesStoppedAt && r.writesResumedAt ? `Writes stopped for ${span(Date.parse(r.writesResumedAt) - Date.parse(r.writesStoppedAt))}.` : "");
const keptText = (r: UpgradeRun, now: number) => (r.keptUntil && Date.parse(r.keptUntil) > now ? `${sidesOf(r).kept} is kept for ${leftWords(r.keptUntil, now)} more.` : "");
const words = (...parts: (string | false | null | undefined)[]) => parts.filter(Boolean).join(" ");

/** The headline of a stage and the sentence under it. Never seconds that tick: those are writesClock's. */
export function stageText(stage: Stage, s: UpgradeState, now: number): { title: string; sub: string } {
  const n = newestRun(s);
  const from = n ? fromName(n) : String(s.major || "");
  const to = n ? toName(n) : "";
  switch (stage) {
    case "off":
      return { title: "Guided upgrades are turned off", sub: "Turn on pgupgrade.enabled to move this database to a newer version with its data." };
    case "unsupported":
      return { title: "This database can't be upgraded now", sub: s.reason ?? "" };
    case "plan":
      return { title: "Rehearsed on a copy first", sub: "The database keeps running. Nothing changes until you confirm." };
    case "rehearsing":
      return { title: `Rehearsing the upgrade to ${to}`, sub: "The database keeps running. You can close this, the rehearsal goes on." };
    case "rehearsed":
      return { title: `Writes will stop for about ${span(n?.estimateMs ?? 0)}`, sub: n ? estimateText(n, now) : "" };
    case "stale":
      return { title: "Rehearse again first", sub: n ? `The rehearsal is from ${agoWords(n.endedAt ?? n.startedAt, now)}, and the database may have changed since. Its ${span(n.estimateMs)} may be wrong by now.` : "" };
    case "running":
      return { title: `Upgrading to ${to}`, sub: n?.writesStoppedAt ? `You can close this, the upgrade goes on. Until the switch, ${from} and its data stay as they are.` : "The database still takes writes. You can close this, the upgrade goes on." };
    case "switching":
      return { title: `Switching to ${to}`, sub: `The new version is starting, so this can't be stopped any more. If it does not start, ${from} comes back by itself.` };
    case "undoing":
      return { title: `Starting ${from} again`, sub: words(n?.error && `${n.error.what}.`, "What ran before is being put back. This goes on by itself.") };
    case "upgraded":
      return s.run ? { title: `Upgraded to ${toName(s.run)}, ${agoWords(s.run.endedAt ?? s.run.startedAt, now)}`, sub: words(stoppedFor(s.run), keptText(s.run, now)) } : { title: "Upgraded", sub: "" };
    case "reverting":
      return { title: `Going back to ${to}`, sub: "You can close this, it goes on." };
    case "back":
      return { title: `Back on ${to}`, sub: words(`The data is what it was before the upgrade to ${from}.`, n && stoppedFor(n), n && keptText(n, now)) };
    case "failed":
      if (n?.noHarm) return { title: `Still on ${from}. No data changed.`, sub: n.mode === "revert" ? "Going back did not work, and what ran before runs." : n.mode === "run" ? words("The upgrade did not work, and what ran before runs again.", stoppedFor(n)) : "The rehearsal did not work. The database never noticed." };
      return { title: "The database may not be running", sub: `${n?.mode === "revert" ? "Going back" : "The upgrade"} failed, and what ran before could not be started again.` };
    case "stopped":
      return n?.mode === "rehearsal" ? { title: "Rehearsal stopped", sub: `Still on ${from}. No data changed.` } : { title: n?.mode === "revert" ? "Stopped going back" : "Upgrade stopped", sub: n?.noHarm ? words(`Still on ${from}. No data changed.`, stoppedFor(n)) : "What ran before could not be started again." };
  }
}

export interface UpgradeCardView {
  title: string;
  sub: string;
  tone: "idle" | "busy" | "ready" | "done" | "bad";
  /** The card's button opens the sheet, unless goBack. */
  action: string;
  goBack?: boolean;
}

/** The card at the top of the Image section. null: nothing to say (the newest version runs, or the feature is off). */
export function cardOf(s: UpgradeState, newer: number[], now: number, enabled = true): UpgradeCardView | null {
  const stage = stageOf(s, false, enabled);
  const n = newestRun(s);
  const top = newer.at(-1);
  const t = stageText(stage, s, now);
  switch (stage) {
    case "rehearsing":
    case "running":
    case "switching":
    case "undoing":
    case "reverting":
      return { title: t.title, sub: words(n?.writesStoppedAt && !n.writesResumedAt && "Writes are stopped.", n && stepText(n) && `${stepText(n)}.`), tone: "busy", action: "Show" };
    case "rehearsed":
      return { title: `Ready to upgrade to ${n ? toName(n) : ""}`, sub: `${t.title}.`, tone: "ready", action: "Continue…" };
    case "failed":
      return { title: `${n?.mode === "rehearsal" ? "The rehearsal of" : n?.mode === "revert" ? "Going back to" : "The upgrade to"} ${n ? toName(n) : ""} failed`, sub: t.title, tone: "bad", action: "Show" };
    case "upgraded":
      return { title: t.title, sub: s.run ? keptText(s.run, now) : "", tone: "done", action: "Go back…", goBack: true };
    default: {
      // A volume that is still kept is worth a line: it holds disk space.
      const keeps = keeperOf(s);
      if (stage === "back" && keeps) return { title: t.title, sub: keptText(keeps, now), tone: "done", action: "Upgrade…" };
      if (stage === "off" || !top) return null;
      return { title: `Postgres ${top} is available`, sub: "Moves your data along, rehearsed on a copy first.", tone: "idle", action: "Upgrade…" };
    }
  }
}

/** What the menu and the palette offer first in this phase. */
export function actionTitle(s: UpgradeState | undefined, enabled = true): string {
  if (!s) return "Upgrade Postgres…";
  switch (stageOf(s, false, enabled)) {
    case "rehearsing":
      return "Show the rehearsal";
    case "running":
    case "switching":
    case "undoing":
      return "Show the upgrade";
    case "reverting":
      return "Show going back";
    case "rehearsed":
      return `Upgrade to ${toName(newestRun(s)!)}…`;
    case "failed":
      return "Show what failed…";
    default:
      return "Upgrade Postgres…";
  }
}

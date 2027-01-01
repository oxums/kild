// Pure parts of the automations page: the sentence an automation reads as,
// money, dots, what a form sends. No React here.
//
// A row is a sentence whose blue parts edit in place (Linear's filters are
// formulas read as a sentence, each part clickable). Triggers are worded as
// moments, not states, and joined with an explicit "or": people misread both
// otherwise (Huang and Cakmak, UbiComp 2015).
import { ApiError } from "@/api/api";
import { zoneOr } from "@/backups/logic";
import { explainCron } from "@/forms/cron";
import { eventGroups } from "@/notify/logic";
import { formatUsd } from "@/settings/ai/spend";
import { errText } from "@/traces/http";
import type { Automation, AutomationInput, AutomationOptions, AutomationRun, AutomationStart, AutomationTrigger, RunState, WebhookEventType } from "./api";

/** What the words need: the events' titles and the environments' names. */
export interface Ctx {
  events: WebhookEventType[];
  envs: { id: string; name: string }[];
}

/**
 * An error in plain sentences. The server's own come as "Not valid" with
 * "invalid: it cannot be turned on yet. …": the words before say nothing more.
 * One about a stale version speaks of headers, which nobody here can send.
 */
export function why(e: unknown): string {
  if (e instanceof ApiError && e.status === 412) return "Someone changed it since you opened it, so nothing of yours was saved. Open it again to see their version, then repeat your change.";
  const said = e instanceof ApiError ? /^(?:invalid|conflict|not found|forbidden): (.+)$/s.exec(e.detail ?? "")?.[1] : undefined;
  if (!said) return errText(e);
  const text = said.charAt(0).toUpperCase() + said.slice(1);
  const full = /[.!?)]$/.test(text) ? text : `${text}.`;
  return said.startsWith("you may not ") ? `${full} Ask an owner of the project to give you the editor role.` : full;
}

// ---------------------------------------------------------------- triggers

/** A trigger in a form: key stays while it is edited, also before the server gave it an id. */
export type DraftTrigger = AutomationTrigger & { key: string };

let keys = 0;
const nextKey = () => `new-${++keys}`;
export const draftTrigger = (t: AutomationTrigger): DraftTrigger => ({ ...t, key: t.id ?? nextKey() });

/** A new trigger of a type, ready to be filled in. A schedule starts in the person's own time zone. */
export function newTrigger(type: AutomationTrigger["type"]): DraftTrigger {
  if (type === "schedule") return draftTrigger({ type, schedule: "0 9 * * 1", timezone: localZone() });
  return draftTrigger(type === "event" ? { type, events: [] } : { type });
}

const localZone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";

/** Starts for errors, so it matters who reported them (D384). */
export const ofErrors = (t: AutomationTrigger) => !!t.events?.some((e) => e === "*" || e.startsWith("issue."));

/** Only what belongs to its type, with its id: what the server is sent. */
function sentTrigger(t: AutomationTrigger): AutomationTrigger {
  const id = t.id ? { id: t.id } : {};
  if (t.type === "event") return { ...id, type: t.type, events: t.events ?? [], environments: t.environments ?? [], ...(t.sdkErrors && ofErrors(t) && { sdkErrors: true }) };
  if (t.type === "schedule") return { ...id, type: t.type, schedule: (t.schedule ?? "").trim(), timezone: (t.timezone ?? "").trim() };
  return { ...id, type: t.type };
}

/** What keeps a trigger from being saved, or "". */
export function triggerProblem(t: AutomationTrigger): string {
  if (t.type === "event" && !t.events?.length) return "Choose at least one event.";
  if (t.type === "schedule") {
    // @every 6h is not five fields, but the server takes it.
    const s = (t.schedule ?? "").trim();
    const e = explainCron(s);
    if (!e.ok && !/^@every \S+$/.test(s)) return `${e.text}.`;
    const tz = t.timezone?.trim();
    if (tz && zoneOr(tz) !== tz) return `${tz} is no time zone. Use a name such as Europe/Rome, or leave it empty for UTC.`;
  }
  return "";
}

// ---------------------------------------------------------------- the sentence

/** Events people start automations on, as a moment: the words before the blue part, then the part. */
const HAPPENS: Record<string, [string, string]> = {
  "deployment.failed": ["a ", "deployment fails"],
  "deployment.crashed": ["a ", "service crashes"],
  "deployment.live": ["a ", "deployment goes live"],
  "deployment.cancelled": ["a ", "deployment is cancelled"],
  "sleep.asleep.auto": ["a ", "service goes to sleep by itself"],
  "sleep.asleep.manual": ["a ", "service is put to sleep by hand"],
  "sleep.awake.auto": ["a ", "service wakes up by itself"],
  "sleep.awake.manual": ["a ", "sleeping service is started by hand"],
  "alert.firing": ["an ", "alert fires"],
  "alert.resolved": ["an ", "alert is resolved"],
  "issue.new": ["a ", "new error appears"],
  "issue.regressed": ["a ", "resolved error comes back"],
  "issue.spiking": ["an ", "error is suddenly frequent"],
  "scan.findings.new": ["a ", "scan finds a new vulnerability"],
  "backup.failed": ["a ", "scheduled backup fails"],
  "restore_test.failed": ["a ", "restore test fails"],
  "preview.created": ["a ", "preview is created"],
  "environment.created": ["an ", "environment is created"],
  "environment.schedule_failed": ["a ", "sleep schedule fails"],
  "changeset.applied": ["", "changes are applied"],
  "release.aborted": ["a ", "release is aborted"],
  "certificate.expiring": ["a ", "certificate is about to expire"],
  "memory.over_limit": ["a ", "service goes over its memory limit"],
};
/** More are counted, so a sentence stays one. */
const NAMED = 3;

/** One piece of a sentence: plain words, or a part that can be changed. */
export type Part = "event" | "env" | "schedule" | "incoming" | "action" | "repo";
export type Seg = string | { part: Part; text: string; /** Index of the trigger it belongs to. */ trigger?: number; /** Nothing is chosen yet. */ empty?: boolean };

function eventWords(names: readonly string[], ctx: Ctx): [string, string] {
  const groups = eventGroups(ctx.events);
  const each = names.map((n): [string, string] => {
    const g = n.endsWith(".*") && (groups.find((x) => x.pattern === n)?.group ?? n);
    if (g) return ["", `anything happens in ${g}`];
    return HAPPENS[n] ?? ["", `“${ctx.events.find((e) => e.name === n)?.title ?? n}” happens`];
  });
  const shown = each.slice(0, NAMED);
  const more = each.length - shown.length;
  return [shown[0]![0], [shown[0]![1], ...shown.slice(1).map((w) => w.join(""))].join(" or ") + (more ? ` or ${more} more ${more === 1 ? "event" : "events"}` : "")];
}

function envWords(ids: readonly string[] | null | undefined, ctx: Ctx): string {
  if (!ids?.length) return "any environment";
  if (ids.length > NAMED) return `${ids.length} environments`;
  return ids.map((id) => ctx.envs.find((e) => e.id === id)?.name ?? "a deleted environment").join(" or ");
}

/** "Every Monday at 09:00, Europe/Rome"; the schedule itself when it cannot be read. */
export function scheduleWords(t: Pick<AutomationTrigger, "schedule" | "timezone">): string {
  const s = (t.schedule ?? "").trim();
  const zone = t.timezone?.trim() || "UTC";
  const e = explainCron(s);
  if (!e.ok) return `On the schedule ${s || "(empty)"}, ${zone}`;
  const text = e.text.replace(/ UTC\b/, "");
  // "Every 15 minutes" is the same in every zone.
  return e.cron.fields.slice(1).every((f) => f === "*") ? text : `${text}, ${zone}`;
}

const lower = (s: string) => s.charAt(0).toLowerCase() + s.slice(1);

/** One trigger, without the "when" before it: a schedule has none. */
function triggerSegs(t: AutomationTrigger, trigger: number, ctx: Ctx): Seg[] {
  if (t.type === "schedule") return [{ part: "schedule", trigger, text: lower(scheduleWords(t)), empty: !t.schedule?.trim() }];
  if (t.type === "incoming") return ["something ", { part: "incoming", trigger, text: "calls its address" }];
  if (!t.events?.length) return [{ part: "event", trigger, text: "something happens", empty: true }, " in ", { part: "env", trigger, text: envWords(t.environments, ctx) }];
  const [lead, text] = eventWords(t.events, ctx);
  return [...(lead ? [lead] : []), { part: "event", trigger, text: t.sdkErrors && ofErrors(t) ? `${text} (from SDKs too)` : text }, " in ", { part: "env", trigger, text: envWords(t.environments, ctx) }];
}

/** "When a [deployment fails] in [production] or [every Monday at 09:00, UTC]" */
export function whenSegs(triggers: readonly AutomationTrigger[], ctx: Ctx, first = 0): Seg[] {
  const out: Seg[] = [];
  triggers.forEach((t, i) => {
    if (i) out.push(" or ");
    if (t.type !== "schedule" && (!i || triggers[i - 1]!.type === "schedule")) out.push("when ");
    out.push(...triggerSegs(t, first + i, ctx));
  });
  if (!out.length) out.push("when something starts it");
  return capital(out);
}

function capital(segs: Seg[]): Seg[] {
  const [head, ...rest] = segs as [Seg, ...Seg[]];
  const up = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);
  return [typeof head === "string" ? up(head) : { ...head, text: up(head.text) }, ...rest];
}

/** The name as the end of a sentence; "GitHub triage" and "CI fixes" keep their capitals. */
const actionWords = (name: string) => (/^\p{Lu}(\P{Lu}|$)/u.test(name) && !/^\S*\p{Ll}\p{Lu}/u.test(name) ? lower(name) : name);

/** The whole automation: "When a [deployment fails] in [production], [fix a failed deployment] in [acme/web]". */
export function sentence(a: { name: string; triggers: readonly AutomationTrigger[]; repository: string }, ctx: Ctx): Seg[] {
  const name = a.name.trim();
  return [
    ...whenSegs(a.triggers, ctx),
    ", ",
    { part: "action", text: name ? actionWords(name) : "do something", empty: !name },
    " in ",
    { part: "repo", text: a.repository.trim() || "a repository", empty: !a.repository.trim() },
  ];
}
export const plain = (segs: readonly Seg[]) => segs.map((s) => (typeof s === "string" ? s : s.text)).join("");
export const sentenceOf = (a: Automation, ctx: Ctx) => sentence({ name: a.name, triggers: a.triggers, repository: a.workspace.repository }, ctx);

// ---------------------------------------------------------------- a row

const SKIPS: [keyof Omit<Automation["skipped"], "last">, string][] = [
  ["busy", "while one ran and one waited"],
  ["hourly", "over the hourly limit"],
  ["budget", "over the month's budget"],
  ["own", "from its own pull request"],
  ["depth", "too deep in a chain of automations"],
  ["late", "while Kild was off"],
];

/** "3 skipped over the hourly limit", "5 skipped: 3 while one ran and one waited, 2 over the month's budget"; "" for none. */
export function skippedLine(s: Automation["skipped"]): string {
  const said = SKIPS.flatMap(([k, reason]) => (s[k] ? [{ n: s[k], reason }] : []));
  if (said.length < 2) return said[0] ? `${said[0].n} skipped ${said[0].reason}` : "";
  return `${said.reduce((n, x) => n + x.n, 0)} skipped: ${said.map((x) => `${x.n} ${x.reason}`).join(", ")}`;
}

interface Status {
  text: string;
  tone: "off" | "warn" | "calm";
}

/** A run's state as it is shown: one that waits for an answer about a host says so. */
export type Shown = RunState | "asks";
export const shown = (r: { state: RunState; asks?: boolean }): Shown => (r.asks && r.state === "running" ? "asks" : r.state);

/** Runs whose change waits for a person. They are not the active one: the next run starts meanwhile. */
export const heldRuns = (a: Automation) => a.recent.filter((d) => d.state === "held").length;

/** The one line under a sentence: what waits for a person, then why it is off, what did not run, or what goes on. */
export function statusLine(a: Automation): Status {
  const rest = ownStatus(a);
  const held = heldRuns(a);
  if (a.recent.some((d) => shown(d) === "asks")) return { text: held ? `A run needs your OK, and ${held === 1 ? "a change waits" : `${held} changes wait`} for you.` : "A run needs your OK.", tone: "warn" };
  if (!held) return rest;
  const waits = held === 1 ? "A change waits for you." : `${held} changes wait for you.`;
  return { text: rest.text === "On." ? waits : `${waits} ${rest.text}`, tone: "warn" };
}

function ownStatus(a: Automation): Status {
  if (!a.enabled) return a.paused?.by === "kild" ? { text: `Paused by Kild: ${a.paused.reason}`, tone: "warn" } : { text: a.paused?.reason ? `Off. ${a.paused.reason}` : "Off. Try it, then turn it on.", tone: "off" };
  const skipped = skippedLine(a.skipped);
  if (skipped) return { text: skipped, tone: "warn" };
  if (a.activeRun) return { text: a.waitingRun ? "Running, and one more waits." : "Running.", tone: "calm" };
  return { text: a.recent.length ? "On." : "On. It has not run yet.", tone: "calm" };
}

/** This month's cost against the budget. A month that is over counts nothing (UTC, as the server does). */
export function spent(a: Pick<Automation, "month" | "budgetUsd">, now = Date.now()): { label: string; fill: number } {
  const used = a.month.month === new Date(now).toISOString().slice(0, 7) ? a.month.costMicros : 0;
  const budget = a.budgetUsd * 1e6;
  return { label: `${formatUsd(used)} of ${formatUsd(budget)}`, fill: budget > 0 ? Math.min(1, used / budget) : 0 };
}

// ---------------------------------------------------------------- runs

export const RUN_LABEL: Record<Shown, string> = {
  waiting: "Waits for the run before it",
  running: "Running",
  asks: "Needs your OK",
  held: "Waits for you",
  done: "Pull request open",
  nothing: "Nothing to change",
  failed: "Failed",
  cancelled: "Cancelled",
  skipped: "Skipped",
};
/** Nothing moves on from here. */
export const over = (s: RunState) => s !== "waiting" && s !== "running" && s !== "held";

/** What started a run, in one line. The title comes from outside: it is only ever shown as text. */
export function causeWords(r: AutomationRun): string {
  const c = r.cause;
  if (c.type === "schedule") return "On schedule";
  if (c.type === "incoming") return c.title || "A request to its address";
  if (c.type === "manual") return c.event ? `By hand, on: ${c.title || c.event}` : "By hand, without an event";
  return c.title || c.event || "An event";
}

/** Where a cause's link goes: a page of this Kild, a web page, or nowhere (anything else is not followed). */
export function linkKind(link: string | undefined): "app" | "web" | undefined {
  if (!link) return undefined;
  if (/^\/(?![/\\])/.test(link)) return "app";
  return /^https?:\/\//i.test(link) ? "web" : undefined;
}

export const runMs = (r: AutomationRun, now: number) => (r.startedAt ? (r.finishedAt ? Date.parse(r.finishedAt) : now) - Date.parse(r.startedAt) : undefined);

// ---------------------------------------------------------------- names

const NAME_MAX = 72; // AutomationInput.name

/** "Fix it" → "Fix it copy" → "Fix it copy 2", the first that is free and fits. */
export function copyName(name: string, taken: readonly string[]): string {
  const base = name.replace(/ copy( \d+)?$/, "");
  for (let i = 1; ; i++) {
    const end = i === 1 ? " copy" : ` copy ${i}`;
    const next = base.slice(0, NAME_MAX - end.length).trimEnd() + end;
    if (!taken.includes(next)) return next;
  }
}

// ---------------------------------------------------------------- forms

/** An automation as a form holds it. */
export interface Draft {
  name: string;
  environmentId: string;
  triggers: DraftTrigger[];
  prompt: string;
  repository: string;
  baseBranch: string;
  source: string;
  image: string;
  setup: string;
  budget: string;
}

export const draftOf = (a: Automation): Draft => ({
  name: a.name,
  environmentId: a.environmentId,
  triggers: a.triggers.map(draftTrigger),
  prompt: a.prompt,
  repository: a.workspace.repository,
  baseBranch: a.workspace.baseBranch ?? "",
  source: a.workspace.source ?? "",
  image: a.workspace.image ?? "",
  setup: a.workspace.setup ?? "",
  budget: String(a.budgetUsd),
});

/** A new one: empty, or filled in from a starting point. A starting point's schedule runs in the person's own zone. */
export function newDraft(start: AutomationStart | undefined, opts: Pick<AutomationOptions, "budgetUsd">, environmentId: string, repository: string, taken: readonly string[] = []): Draft {
  const name = start?.name ?? "";
  return {
    name: name && taken.includes(name) ? copyName(name, taken) : name,
    environmentId,
    triggers: (start?.triggers ?? []).map((t) => draftTrigger(t.type === "schedule" && !t.timezone ? { ...t, timezone: localZone() } : t)),
    prompt: start?.prompt ?? "",
    repository,
    baseBranch: "",
    source: "",
    image: "",
    setup: "",
    budget: String(opts.budgetUsd),
  };
}

/** What follows owner/name in the address of a page on GitHub and its kind. */
const PAGE = /^(tree|blob|commits?|pulls?|issues|src|raw|actions|releases|tags|branches|compare|wiki|settings|security|projects|discussions)$/;

/**
 * The repository's path from what people paste. A GitLab project may sit in
 * subgroups, so its path stays whole, up to the /-/ before its pages; GitHub
 * and its kind have owner/name, and then pages. Without a scheme only the
 * well-known hosts are taken for one: my.group/sub/app is a path.
 */
export function repoPath(s: string): string {
  const text = s.trim().replace(/[?#].*$/, "");
  const url =
    /^[a-z+]+:\/\/(?:[^/]*@)?([^/:]+)(?::\d+)?\/(.*)$/i.exec(text) ??
    /^[^/@]+@([^/:]+):(.*)$/.exec(text) ??
    /^((?:www\.)?(?:github\.com|gitlab\.com|bitbucket\.org|codeberg\.org))\/(.*)$/i.exec(text);
  const host = url?.[1] ?? "";
  const parts = (url?.[2] ?? text).split("/-/")[0]!.split("/").filter(Boolean);
  const pages = /github|bitbucket|codeberg/i.test(host) || (!!host && !/gitlab/i.test(host) && PAGE.test(parts[2] ?? ""));
  return (pages ? parts.slice(0, 2) : parts).join("/").replace(/\.git$/, "");
}

export const inputOf = (d: Draft) => ({
  name: d.name.trim().replace(/\s+/g, " "),
  environmentId: d.environmentId,
  triggers: d.triggers.map(sentTrigger),
  prompt: d.prompt.trim(),
  workspace: {
    repository: repoPath(d.repository),
    baseBranch: d.baseBranch.trim(),
    source: d.source.trim(),
    image: d.image.trim(),
    setup: d.setup.trim(),
  },
  budgetUsd: Number(d.budget),
});

/** Only what differs from the automation: any change of what it does makes it run as whoever sends it. */
export function patchOf(a: Automation, d: Draft): AutomationInput {
  const was = inputOf(draftOf(a));
  const now = inputOf(d);
  return Object.fromEntries((Object.keys(now) as (keyof typeof now)[]).filter((k) => JSON.stringify(now[k]) !== JSON.stringify(was[k])).map((k) => [k, now[k]])) as AutomationInput;
}
/** The patch that takes p back. */
export function undoOf(a: Automation, p: AutomationInput): AutomationInput {
  const was = inputOf(draftOf(a));
  return Object.fromEntries(Object.keys(p).map((k) => [k, was[k as keyof typeof was]])) as AutomationInput;
}
/** The automation as it looks once p is saved. A trigger that stays keeps its address, which is never sent. */
export const patched = (a: Automation, p: AutomationInput): Automation => ({
  ...a,
  ...(p as Partial<Automation>),
  ...(p.triggers && { triggers: p.triggers.map((t) => ({ ...t, path: a.triggers.find((x) => x.id && x.id === t.id)?.path })) }),
  ...(p.enabled === false && a.enabled && { paused: { by: "user" as const, reason: "Turned off by hand.", at: new Date().toISOString() } }),
});

export type DraftErrors = Partial<Record<"name" | "triggers" | "prompt" | "repository" | "budget", string>>;

/** What must be right before it is sent, each beside its field. taken: the other automations' names. */
export function draftErrors(d: Draft, taken: readonly string[]): DraftErrors {
  const v = inputOf(d);
  const e: DraftErrors = {};
  if (!v.name) e.name = "Give it a name, for example Fix a failed deployment.";
  else if ([...v.name].length > NAME_MAX) e.name = `Keep it within ${NAME_MAX} characters: it is the title of the pull requests.`;
  else if (taken.includes(v.name)) e.name = "This project already has an automation with this name.";
  const bad = d.triggers.map(triggerProblem).find(Boolean);
  if (!d.triggers.length) e.triggers = "Add what starts it: an event, a schedule or an incoming request.";
  else if (bad) e.triggers = bad;
  if (!v.prompt) e.prompt = "Say what to do, as you would tell a colleague.";
  if (!/^[\w.-]+(\/[\w.-]+)+$/.test(v.workspace.repository)) e.repository = "Give the repository as owner/name, for example acme/web (a URL works too).";
  if (!(v.budgetUsd > 0) || v.budgetUsd > 1e6) e.budget = "Give a budget above 0, in US dollars.";
  return e;
}

/** The events chosen as patterns the server takes: it refuses "*", so every event is every group. */
export const withoutStar = (patterns: string[], all: WebhookEventType[]) =>
  patterns.includes("*") ? eventGroups(all).flatMap((g) => (g.pattern ? [g.pattern] : g.events.map((e) => e.name))) : patterns;

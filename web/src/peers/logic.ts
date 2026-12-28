// Pure logic of the Instances page: what a card says for every way an instance
// can answer or not, the bar of the last day, links into another instance, and
// updating one after the other.
import type { ApiError } from "@/api/api";
import type { StateTone } from "@/ui/status";
import type { DoctorSummary, InstanceAlert, InstanceAlerts, InstanceHit, InstanceInfo, Peer, PeerLeft, PeerView } from "./api";

/** What one round of questions to an instance came to. */
export type Asked =
  | { state: "ok"; info: InstanceInfo; alerts?: InstanceAlerts; alertsProblem?: string; ms: number }
  | { state: "sign_in" }
  /** It no longer takes your access. Nobody asks again until you sign in. */
  | { state: "signed_out" }
  /** You came in through the main instance, and your access there is kept back until your password for this one was entered. */
  | { state: "locked" }
  /** It answers this server, and this browser may not ask it. */
  | { state: "blocked"; why: string; again?: boolean }
  | { state: "changed" | "old" | "down"; why: string };

// ---------------------------------------------------------------- what it answered

/** Another instance's answer is only JSON: a text that is not one, or a list that is none, must not reach React. */
const str = (v: unknown) => (typeof v === "string" ? v : "");
const num = (v: unknown) => (typeof v === "number" && Number.isFinite(v) ? v : 0);
const obj = (v: unknown) => (v && typeof v === "object" ? (v as Record<string, unknown>) : undefined);
const rows = (v: unknown) => (Array.isArray(v) ? v.flatMap<Record<string, unknown>>((x) => obj(x) ?? []) : undefined);

export const NOT_UNDERSTOOD = "Its answer is not one this page understands. Update the older of the two: sudo kild update";

export function readInfo(v: unknown): InstanceInfo | undefined {
  const x = obj(v);
  if (!x || !str(x.id) || !str(x.version)) return undefined;
  const u = obj(x.update);
  return {
    id: str(x.id), name: str(x.name), version: str(x.version), architecture: str(x.architecture), admin: x.admin === true, mayUpdate: x.mayUpdate === true,
    ...(u && { update: { available: u.available === true, ready: u.ready === true, latest: str(u.latest) || undefined } }),
  };
}
export function readAlerts(v: unknown): InstanceAlerts | undefined {
  const x = obj(v);
  const items = rows(x?.items);
  if (!x || !items) return undefined;
  const ok = items.filter((a) => str(a.id) && str(a.name) && !Number.isNaN(Date.parse(str(a.since))));
  return {
    total: num(x.total), projects: num(x.projects), services: num(x.services),
    items: ok.map((a) => ({
      id: str(a.id), name: str(a.name), state: a.state === "resolving" ? "resolving" : "firing", since: str(a.since), message: str(a.message), acknowledged: a.acknowledged === true, silenced: a.silenced === true,
      projectId: str(a.projectId), projectName: str(a.projectName), environmentId: str(a.environmentId) || undefined, environmentName: str(a.environmentName),
    })),
  };
}
export const readHits = (v: unknown): InstanceHit[] =>
  (rows(obj(v)?.items) ?? [])
    .filter((h) => str(h.id) && str(h.name))
    .map((h) => ({ kind: str(h.kind), id: str(h.id), name: str(h.name), projectId: str(h.projectId), projectName: str(h.projectName), environmentId: str(h.environmentId) || undefined, environmentName: str(h.environmentName) }));
export const readDoctor = (v: unknown): DoctorSummary => ({
  checks: (rows(obj(v)?.checks) ?? []).map((c, i) => ({ id: str(c.id) || String(i), title: str(c.title), status: str(c.status), value: str(c.value), detail: str(c.detail), fix: str(c.fix) })),
});

/** Its update status. The error's words and the versions are drawn, so they are texts or nothing. */
export function readStatus(v: unknown): Status {
  const x = obj(v);
  if (!x || !str(x.current)) throw new Error(NOT_UNDERSTOOD);
  const latest = str(obj(x.latest)?.version);
  const run = obj(x.run);
  const error = obj(run?.error);
  return {
    current: str(x.current), available: x.available === true, ...(latest && { latest: { version: latest } }),
    ...(run && { run: { id: str(run.id) || undefined, phase: str(run.phase), ...(error && { error: { what: str(error.what), why: str(error.why) || undefined } }) } }),
  };
}
/** An error in words, whoever made it up. */
export function wordsOf(e: unknown): string {
  const x = obj(e);
  return [str(x?.message), str(x?.detail)].filter(Boolean).join(". ") || "It gave no reason";
}

/** Who gave an address access, each once: a renewed access and the one before it both work for a while. */
export const namesOf = (o: { people: { userId: string; name: string }[] }) => [...new Map(o.people.map((p) => [p.userId, p.name])).values()].join(", ");

export interface CardText {
  tone: StateTone;
  word: string;
  detail: string;
}

export const time = (iso: string, now: number) => {
  const d = new Date(iso);
  const today = new Date(now).toDateString() === d.toDateString();
  return d.toLocaleString(undefined, today ? { hour: "2-digit", minute: "2-digit" } : { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });
};

/** While its turn in a run lasts: it restarts, so what it answers or not says nothing. */
export const UPDATING: CardText = { tone: "building", word: "Updating", detail: "It restarts for a few seconds. What runs on it keeps running." };

const plural = (n: number, one: string) => `${n} ${n === 1 ? one : one.endsWith("y") ? `${one.slice(0, -1)}ies` : `${one}s`}`;

/** The dot, its word and a line that says why, for each state of a card. `asked` undefined: still on the way. */
export function describe(v: PeerView, asked: Asked | undefined, now: number): CardText {
  const p = v.peer;
  const silent = p.state.known && !p.state.up;
  switch (asked?.state) {
    case undefined:
      return { tone: "queued", word: "Asking…", detail: "" };
    case "ok": {
      const n = asked.alerts?.total ?? 0;
      if (n) return { tone: "crashed", word: plural(n, "alert"), detail: asked.alerts!.items[0]?.name ?? "" };
      if (asked.alertsProblem) return { tone: "live", word: "Running", detail: asked.alertsProblem };
      return { tone: "live", word: "Running", detail: "Nothing is wrong that you may see there." };
    }
    case "sign_in":
      return silent
        ? { tone: "crashed", word: `No answer since ${time(p.state.since!, now)}`, detail: p.state.problem ?? "" }
        : { tone: "old", word: "Not signed in", detail: "Everybody signs in there themselves and sees what they may see there." };
    case "signed_out":
      return Date.parse(v.access.expiresAt ?? "") > now
        ? { tone: "crashed", word: "Signed out", detail: "Your access ended before its time. If nobody revoked it there, somebody else may have used it: look at its API tokens and its audit log." }
        : { tone: "queued", word: "Signed out", detail: "It no longer takes your access: it ran out, or somebody revoked it there." };
    case "locked":
      return { tone: "queued", word: "Locked", detail: "You came in through the main instance. Your access there opens with your password for this one." };
    case "blocked":
      return { tone: "queued", word: "This browser may not ask it", detail: asked.why };
    case "changed":
      return { tone: "crashed", word: "Another Kild answers there", detail: asked.why };
    case "old":
      return { tone: "queued", word: "Too old for this page", detail: asked.why };
    case "down":
      return { tone: "crashed", word: silent ? `No answer since ${time(p.state.since!, now)}` : "No answer", detail: asked.why };
  }
}

export const isStatus = (e: unknown, status: number) => (e as ApiError | undefined)?.status === status;

/** Why the browser gets no answer though this server does, with the fix. Browsers tell the page nothing. */
export function whyBlocked(v: PeerView, here: { origin: string; secure: boolean }): { why: string; again?: boolean } {
  if (v.access.origin && v.access.origin !== here.origin)
    return { why: `You signed in there from ${v.access.origin}, and it answers browsers only from that address. Sign in again from here.`, again: true };
  if (here.secure && v.peer.url.startsWith("http://")) return { why: "This page is https and that instance is not, and browsers refuse to mix the two. Serve that one at an https address too (there: Settings › Networking › Publishing) and add that address." };
  return { why: "This server reaches it, but your browser does not: allow access to your local network when the browser asks, or join the VPN it is in." };
}

/** What stays behind over there after a removal. */
export const leftText = (left: PeerLeft[]) =>
  `${left.length === 1 ? "One access" : `${left.length} accesses`} could not be revoked over there: ${left[0]!.why} Each person revokes theirs by hand at ${left[0]!.url}`;

// ---------------------------------------------------------------- the last day

export interface Segment {
  from: number;
  to: number;
  /** undefined: nobody was watching. */
  up?: boolean;
}
export const DAY = 24 * 3600_000;

/** The last 24 hours from when it went and came back, oldest first, without holes. */
export function segments(p: Pick<Peer, "history">, now: number): Segment[] {
  const start = now - DAY;
  const out: Segment[] = [];
  let at = start;
  let up: boolean | undefined;
  for (const c of p.history) {
    const t = Math.min(now, Date.parse(c.at));
    if (t > at) {
      out.push({ from: at, to: t, up });
      at = t;
    }
    up = c.up;
  }
  if (at < now) out.push({ from: at, to: now, up });
  return out;
}

/** "Up for the whole watched time", or how long it was silent. */
export function dayText(segs: Segment[]): string {
  const down = segs.filter((s) => s.up === false);
  const ms = down.reduce((n, s) => n + s.to - s.from, 0);
  if (!segs.some((s) => s.up !== undefined)) return "Not watched yet";
  if (!down.length) return "It always answered this server";
  const min = Math.max(1, Math.round(ms / 60_000));
  return `Silent ${down.length === 1 ? "once" : `${down.length} times`}, ${min < 90 ? `${min} min` : `${Math.round(min / 60)} h`} in all, seen from this server`;
}

// ---------------------------------------------------------------- links

const ID = /^[a-z]+_[A-Za-z0-9]+$/;
/** A page on another instance. Its address is the one that was added, never one it answered; its ids must look like ids. */
function pageOf(url: string, parts: (string | undefined)[], build: (ids: string[]) => string): string {
  const ids = parts.filter((p): p is string => !!p);
  return ids.every((i) => ID.test(i)) ? url + build(ids) : url;
}
export const alertLink = (url: string, a: Pick<InstanceAlert, "id" | "projectId">) => pageOf(url, [a.projectId, a.id], ([p, m]) => `/p/${p}/monitors?monitor=${m}`);
export const hitLink = (url: string, h: Pick<InstanceHit, "kind" | "id" | "projectId" | "environmentId">) =>
  h.kind === "project" || !h.environmentId ? pageOf(url, [h.projectId], ([p]) => `/p/${p}`) : pageOf(url, [h.projectId, h.environmentId, h.id], ([p, e, r]) => `/p/${p}/e/${e}?sel=${r}`);

export interface PlacedAlert extends InstanceAlert {
  instance: string;
  link: string;
}
/** Everything that is wrong anywhere, newest first. */
export function allAlerts(from: { name: string; url: string; alerts?: InstanceAlerts }[]): PlacedAlert[] {
  return from
    .flatMap((f) => (f.alerts?.items ?? []).map((a) => ({ ...a, instance: f.name, link: alertLink(f.url, a) })))
    .sort((a, b) => Date.parse(b.since) - Date.parse(a.since));
}

// ---------------------------------------------------------------- updates

export type StepState = "waiting" | "updating" | "done" | "current" | "failed" | "skipped";
export interface UpdateStep {
  id: string;
  name: string;
  state: StepState;
  from?: string;
  to?: string;
  problem?: string;
}
export interface Status {
  current: string;
  available: boolean;
  latest?: { version: string };
  run?: { id?: string; phase: string; error?: { what: string; why?: string } };
}
export interface UpdateTarget {
  id: string;
  name: string;
  /** Looks for a newer release first. */
  check(): Promise<Status>;
  status(): Promise<Status>;
  apply(version: string): Promise<unknown>;
  /** Its turn is over, however it went. */
  after?(): void;
}

/**
 * Updates one after the other, in the order given (the page puts this instance last). The next
 * starts only when the last runs the new version and answers; the first that does not stops it all.
 */
export async function updateEach(targets: UpdateTarget[], o: { wait: number; every: number; onStep(steps: UpdateStep[]): void; /** Why it may not go on, asked before every step. */ stop?: () => string | undefined; sleep?: (ms: number) => Promise<void>; now?: () => number }): Promise<UpdateStep[]> {
  const sleep = o.sleep ?? ((ms: number) => new Promise<void>((r) => setTimeout(r, ms)));
  const now = o.now ?? Date.now;
  let steps: UpdateStep[] = targets.map((t) => ({ id: t.id, name: t.name, state: "waiting" }));
  const set = (i: number, s: Partial<UpdateStep>) => {
    steps = steps.map((x, k) => (k === i ? { ...x, ...s } : x));
    o.onStep(steps);
    if (s.state && s.state !== "updating") targets[i]!.after?.();
  };
  for (const [i, t] of targets.entries()) {
    set(i, { state: "updating" });
    let problem = o.stop?.() ?? "";
    try {
      if (problem) throw new Error(problem);
      const before = await t.check();
      const to = before.latest?.version;
      if (!before.available || !to) {
        set(i, { state: "current", from: before.current, to: before.current });
        continue;
      }
      set(i, { from: before.current, to });
      // One that runs there already, started by somebody else or from a tab since closed, is waited for like an own one.
      await t.apply(to).catch((e: unknown) => {
        if ((e as { code?: string }).code !== "update_running") throw e;
      });
      const old = before.run?.phase === "running" ? undefined : before.run?.id;
      const end = now() + o.wait;
      let last = "It did not answer.";
      let done = false;
      while (!done && !problem && now() < end) {
        await sleep(o.every);
        if ((problem = o.stop?.() ?? "")) break;
        try {
          const s = await t.status();
          last = `It still runs ${s.current}.`;
          if (!s.run || s.run.phase === "running") continue;
          if (s.current === to) done = true;
          else if (s.run.id && s.run.id === old) continue; // the run before this one
          else if (s.run.phase === "failed" || s.run.phase === "rolled_back") problem = `${s.run.error ? `${[s.run.error.what, s.run.error.why].filter(Boolean).join(": ")}. ` : ""}It runs ${s.current}.`;
        } catch (e) {
          last = wordsOf(e); // it restarts
        }
      }
      if (!done && !problem) problem = `It did not come back with ${to} in time (peers.update.health_timeout). ${last}`;
    } catch (e) {
      problem = wordsOf(e);
    }
    if (problem) {
      set(i, { state: "failed", problem });
      steps = steps.map((x, k) => (k > i ? { ...x, state: "skipped" } : x));
      o.onStep(steps);
      return steps;
    }
    set(i, { state: "done" });
  }
  return steps;
}

/** How it ended, in a sentence, with what to run where it stopped. */
export function updateSummary(steps: UpdateStep[]): { title: string; detail: string; command?: string } {
  const names = (s: StepState) => steps.filter((x) => x.state === s).map((x) => x.name);
  const bad = steps.find((x) => x.state === "failed");
  const done = names("done");
  const updated = done.length ? `Updated: ${done.join(", ")}.` : "Nothing was updated.";
  if (bad) {
    const left = names("skipped");
    return { title: `Stopped at ${bad.name}`, detail: `${bad.problem} ${updated}${left.length ? ` Not started: ${left.join(", ")}.` : ""} On that server see what happened, then start again:`, command: "sudo kild update status" };
  }
  return { title: done.length ? "Everything is up to date" : "Everything was up to date already", detail: updated };
}

/** Whose turn it is, for the order shown before it starts: this instance last. */
export const updatable = (info: InstanceInfo | undefined) => !!info?.update?.available && info.mayUpdate;

/** The Instances page's access, in the words of the approval page. */
export const CONSENT = [
  { scope: "instance:read", label: "See its state", hint: "Version, name, host checks, whether an update is out." },
  { scope: "project:read", label: "See names and alerts", hint: "Projects, services and open alerts you may see here. No logs, variables or data." },
  { scope: "instance:update", label: "Install updates here", hint: "Start an update from there. Rolling back stays here." },
] as const;

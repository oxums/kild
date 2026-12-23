// High availability of a Postgres database (D360): its REST seam and the pure
// logic behind the Availability section, its dialogs and menus. What is decided
// on the server (core/pgha: level, health, headline, what may run) is only put
// into words here.
import { ApiError } from "@/api/api";
import { problemOf } from "@/backups/logic";
import type { Problem } from "@/backups/types";
import { changeDatabaseHa, getDatabaseHa } from "@/gen/api/sdk.gen";
import type * as Gen from "@/gen/api/types.gen";
import { bytes } from "@/lib/format";
import { backendOf, o } from "@/traces/http";
import type { StateTone } from "@/ui/status";
import type { HaView } from "../store";
import { agoWords } from "../upgrade-logic";

// ---------------------------------------------------------------- types
// The generated ones, with null where Go's pointers may be nil: the document does not say that.

export type HaMember = Gen.HaMemberView;
export type HaOp = Omit<Gen.HaOpView, "error"> & { error: Gen.BackupError | null };
export type HaPlan = Gen.HaPlan;
export type HaLevel = HaPlan["level"];
export type HaInput = Gen.HaActInBody;
export type HaState = Omit<Gen.HaState, "offer" | "failover" | "op" | "last" | "revert" | "certificates"> & {
  offer: Gen.HaOffer | null;
  failover: Gen.HaFailoverView | null;
  op: HaOp | null;
  last: HaOp | null;
  revert: Gen.HaRevertView | null;
  certificates: Gen.HaCertView | null;
};

export interface HaApi {
  /** id: the database, or any part of its group. */
  state(id: string): Promise<HaState>;
  act(id: string, input: HaInput): Promise<{ plan: HaPlan | null; state: HaState | null }>;
}

const live: HaApi = {
  state: async (id) => (await getDatabaseHa({ ...o, path: { id } })).data,
  act: async (id, body) => (await changeDatabaseHa({ ...o, path: { id }, body })).data,
};
const b = backendOf<HaApi>(live, () => import("./ha-mock").then((m) => m.mockHa()));
/** Use this, never `live` or the mock directly. */
export const haApi = b.api;
/** Tests: replace the backend. */
export const setHaApi = b.setOverride;

// ---------------------------------------------------------------- levels

/** What can happen when a machine dies, best first. */
export const LEVELS: { level: HaLevel; label: string; needs: string }[] = [
  { level: "automatic", label: "Fails over by itself", needs: "Three machines or more" },
  { level: "manual", label: "You press Promote", needs: "Two machines" },
  { level: "process", label: "Survives a crashed process, not a dead machine", needs: "One machine" },
];
export const levelWith = (machines: number): HaLevel => (machines >= 3 ? "automatic" : machines === 2 ? "manual" : "process");

// ---------------------------------------------------------------- words

/** 0 → "0 B", 2 ** 20 → "1 MB", 1.5 * 2 ** 20 → "1.5 MB". */
export const size = (n: number) => bytes(n).replace(/(?:\.0)?([a-z]+)$/, (_, unit: string) => ` ${unit.toUpperCase()}`);

export const list = (xs: string[]) => (xs.length < 2 ? (xs[0] ?? "") : `${xs.slice(0, -1).join(", ")} and ${xs.at(-1)}`);

/** How far a copy is behind. "" for the primary, which is behind nobody. */
export const lagText = (m: HaMember): string => (m.role === "primary" ? "" : m.lagBytes === null ? "lag unknown" : `${size(m.lagBytes)} behind`);

const STATES: Record<string, string> = {
  streaming: "Follows the primary",
  "in archive recovery": "Catches up from the archive",
  "creating replica": "Copies the data",
  running: "Runs, but does not follow yet",
  starting: "Starts",
  restarting: "Restarts",
  stopping: "Stops",
  stopped: "Stopped",
  silent: "Does not answer",
  stuck: "Gets nothing from the primary",
  "stays out": "Stays out: it led on its own",
  waits: "Waits for another copy to finish",
  crashed: "Crashed",
  "start failed": "Did not start",
  "restart failed": "Did not start again",
};
/** Nobody is the primary: a copy that runs has nobody to follow, and nothing is wrong with it. */
const waits = (m: HaMember, s?: HaState) => !!s && !s.primary && !s.op && m.state === "running" && m.role === "replica";
export function stateText(m: HaMember, s?: HaState): string {
  if (m.nodeGone) return "Its machine does not answer";
  if (waits(m, s)) return "Runs, and waits for a primary";
  if (m.role === "primary" && m.state === "running") return "Takes the writes";
  return STATES[m.state] ?? m.state.charAt(0).toUpperCase() + m.state.slice(1);
}

/** Whether a copy has the data and keeps up, as core/pgha follows() sees it: only then can one switch over to it. */
export const follows = (m: HaMember) => !m.nodeGone && (m.state === "streaming" || (m.state === "in archive recovery" && m.lagBytes !== null));

export function memberTone(m: HaMember, s?: HaState): StateTone {
  if (m.nodeGone || m.state === "silent" || /crashed|failed|stuck|stays out/.test(m.state)) return "crashed";
  if (follows(m) || (m.role === "primary" && m.state === "running")) return "live";
  return m.state === "stopped" ? "old" : waits(m, s) ? "paused" : "building";
}

export const healthTone: Record<NonNullable<HaState["health"]>, StateTone> = { ok: "live", degraded: "paused", unprotected: "paused", moving: "building", down: "crashed", unknown: "old", "": "old" };

/** Everything is as it should be, or nobody knows better. */
export const isWell = (s: HaState | undefined) => !s || ["ok", "unknown", ""].includes(s.health ?? "");

/** The detail in two: how the group is, and what the server says about single members, which may be long and name a command. */
export function detailOf(s: HaState): [string, string] {
  const d = s.detail ?? "";
  const at = Math.min(...s.members.map((m) => d.indexOf(`. ${m.name} `)).filter((i) => i >= 0));
  return Number.isFinite(at) ? [d.slice(0, at + 1), d.slice(at + 2)] : [d, ""];
}

/** By their number, never by their role: a row stays where it is when the primary changes. The server puts the primary first. */
export const inOrder = (ms: HaMember[]): HaMember[] => [...ms].sort((a, c) => a.name.localeCompare(c.name, "en", { numeric: true }));

export const primaryOf = (s: HaState | undefined): HaMember | undefined => s?.members.find((m) => m.id === s.primary);

/** The member the server would take: it follows, commits wait for it, and it lacks the least. */
export function bestOf(s: HaState): HaMember | undefined {
  const lag = (m: HaMember) => m.lagBytes ?? Infinity;
  return inOrder(s.members)
    .filter((m) => m.role === "replica" && follows(m))
    .sort((a, c) => Number(c.sync) - Number(a.sync) || (lag(a) === lag(c) ? 0 : lag(a) - lag(c)))[0];
}

/** What promoting m loses, as far as anyone can tell. */
export function lossText(m: HaMember | undefined): string {
  if (!m) return "What the old primary took and the new one did not get is lost.";
  if (m.lagBytes === null) return `Nobody knows how much ${m.name} lacks. What the old primary took and ${m.name} did not get is lost.`;
  return `When it was last measured, ${m.name} lacked ${size(m.lagBytes)} of the log. That, and what was written since, is lost.`;
}

export const failoverText = (f: NonNullable<HaState["failover"]>, now: number) => `${f.to} took over ${agoWords(f.at, now)}`;

const day = (iso: string) => new Date(iso).toLocaleDateString("en-GB", { day: "numeric", month: "long" });
export function revertText(s: HaState, now: number): string {
  const until = s.revert?.until;
  if (!until) return "You can go back to a single Postgres at any time";
  return Date.parse(until) > now ? `Go back to a single Postgres until ${day(until)}` : "The time to go back to a single Postgres is over";
}

/** "Copy to the replicas, step 6 of 8". "" when nothing runs. */
export function opText(op: HaOp | null): string {
  if (!op || op.doneAt) return "";
  const i = op.steps.findIndex((x) => x.state === "running");
  return i < 0 ? "" : `${op.steps[i]!.title}, step ${i + 1} of ${op.steps.length}`;
}

export interface Choice {
  title: string;
  text: string;
}
/** The two ways a write can be confirmed, and what each means at this level. maxLag: null where nobody said it. */
export function choices(level: HaLevel, maxLag: number | null): { keep: Choice; wait: Choice } {
  const most = maxLag === null ? "up to the limit in pgha.max_lag_on_failover" : `up to ${size(maxLag)}`;
  return {
    keep: {
      title: "Keep going",
      text:
        level === "automatic"
          ? `Another machine takes over by itself. The last moments can be lost: ${most}, plus what was written since the last look.`
          : level === "manual"
            ? "You press Promote, and Kild says how much is lost. That is what the second machine did not get yet, often the last moments."
            : "With one machine nothing takes over when it dies. A copy only helps when the process crashes, and the last moments can be lost then.",
    },
    wait: {
      title: "Lose nothing",
      text: `Every write waits for ${level === "process" ? "the second copy" : "a second machine"}, so each takes a little longer. While there is none, writes go on without it (or stop, with pgha.synchronous.strict), and nothing takes over until one has caught up.`,
    },
  };
}

// ---------------------------------------------------------------- what is offered, and why not

const running = (op: HaOp) => `Wait until this is over: ${op.title}`;
const LOOKING = "Kild asks the database now, try again in a moment";
const SINGLE = "It is a single Postgres: make it highly available first";
const NOBODY = "There is no primary now";

/** The wizard: for a single Postgres and, as "Arrange again", for a group. */
export function cannotArrange(s: HaState | undefined): string | false {
  if (!s) return LOOKING;
  if (s.op) return running(s.op);
  if (s.group) return s.primary ? false : `${NOBODY}, and the group starts again from its data`;
  return s.enabled ? false : "Turned off by the setting pgha.enabled";
}
export function cannotSwitch(s: HaState | undefined): string | false {
  if (!s) return LOOKING;
  if (s.op) return running(s.op);
  if (!s.group) return SINGLE;
  if (!s.primary) return `${NOBODY}: promote a member instead`;
  return s.members.some((m) => m.id !== s.primary && follows(m)) ? false : "No other member follows the primary yet";
}
/** Why one member can't take over in a planned way. */
export function cannotSwitchTo(s: HaState | undefined, m: HaMember | undefined): string | false {
  if (!m) return "It is not a member any more";
  if (s && s.primary === m.id && !s.op) return "It is the primary already";
  return cannotSwitch(s) || (follows(m) ? false : `${stateText(m)}: it would have to catch up first`);
}
export function cannotPromote(s: HaState | undefined): string | false {
  if (!s) return LOOKING;
  if (s.op) return running(s.op);
  if (!s.group) return SINGLE;
  if (s.primary) return "The primary answers: switch over instead, that loses nothing";
  if (s.health === "unknown") return LOOKING;
  return s.health === "moving" ? "The members choose a new primary now, wait a moment" : false;
}
export function cannotRevert(s: HaState | undefined): string | false {
  if (!s) return LOOKING;
  if (s.op) return running(s.op);
  if (!s.group || !s.revert) return "It is a single Postgres already";
  if (!s.revert.allowed) return "The time to go back is over (pgha.revert.window)";
  return s.primary ? false : `${NOBODY}, and the single Postgres starts from its data`;
}

/** The one button of a group: what to do about who the primary is. */
export const mainAction = (s: HaState): "promote" | "switchover" => (cannotPromote(s) ? "switchover" : "promote");

/** What "Try again" does after an operation that failed. */
export const retryOf = (op: HaOp): HaView | "revert" | null =>
  op.kind === "convert" || op.kind === "arrange" ? "wizard" : op.kind === "switchover" || op.kind === "promote" || op.kind === "revert" ? op.kind : null;

// ---------------------------------------------------------------- asking before acting

/** What the server says to an action that was sent without the name: it changes nothing, and tells what it would do. */
export type Answer = { kind: "ready"; says: string; name?: string } | { kind: "still_on"; machine: string; many: boolean; problem: Problem } | { kind: "primary_answers"; problem: Problem } | { kind: "no"; problem: Problem };

export function answerOf(err: unknown, s?: HaState): Answer {
  const problem = problemOf(err);
  const code = err instanceof ApiError ? err.code : undefined;
  // It names the database as it runs now: a rename that is only staged is not that.
  if (code === "confirm_mismatch") return { kind: "ready", says: problem.why, name: /Send confirm: "(.+?)" \(/.exec(problem.fix)?.[1] };
  if (code === "still_on") return { kind: "still_on", many: problem.what.startsWith("Are "), machine: /^(?:Is|Are) (.+) really off\?$/.exec(problem.what)?.[1] ?? s?.members.find((m) => m.nodeGone)?.nodeName ?? "the old machine", problem };
  if (code === "primary_answers") return { kind: "primary_answers", problem };
  return { kind: "no", problem };
}

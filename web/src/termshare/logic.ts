// Pure parts of shared terminals (D402): the link and the command made of it,
// reading a link's token, the times and numbers a person types, and what a
// row says about a guest.
import { durationWords, parseDurations } from "@/access/logic";
import type { TerminalGuestView, TerminalShareView } from "./api";

export const TOKEN = /^kild_tsh_[A-Za-z0-9_-]{10,180}$/;

/** The token of a link's #fragment, else null. */
export function tokenOf(hash: string): string | null {
  let t = hash.replace(/^#/, "").trim();
  try {
    t = decodeURIComponent(t);
  } catch {
    // a stray %: the pattern below refuses it
  }
  return TOKEN.test(t) ? t : null;
}

/** The one link, for browsers and for kild join. The token stays after the #, which browsers send to nobody. */
export const linkOf = (path: string, origin = location.origin) => origin + path;
export const commandOf = (link: string) => `kild join ${link}`;

/** Why a link lets nobody in right now, by the server's code. */
const BLOCKED: Record<string, string> = {
  shell_off: "Shells are off here (terminal.enabled).",
  share_off: "Sharing terminals is off here (terminal.share.enabled).",
  everyone_off: "Links for everyone are off here (terminal.share.everyone).",
  maker_lost_access: "Who made it can no longer open a shell there.",
  token_ended: "The API token it was made with has ended.",
  service_gone: "The service was removed.",
};
export const blockedWhy = (code: string) => `It lets nobody in right now. ${BLOCKED[code] ?? code}`;

export const installCommands = {
  unix: "curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh -s -- --cli",
  windows: "irm https://cdn.lu2000luk.com/kild/install.ps1 | iex",
};

/** "90", "90m", "2h", "1h30m", "1.5 h", "2 days" → seconds; a bare number is minutes. NaN: not a time. */
export function parseTime(text: string): number {
  const t = text.trim().toLowerCase().replace(/,/g, ".");
  if (/^\d+$/.test(t)) return Number(t) * 60;
  const unit = { m: 60, h: 3600, d: 86_400 } as const;
  let sum = 0;
  const rest = t.replace(/(\d+(?:\.\d+)?)\s*(m|mins?|minutes?|h|hrs?|hours?|d|days?)(?![a-z])/g, (_, n: string, u: string) => {
    sum += Number(n) * unit[u[0] as keyof typeof unit];
    return "";
  });
  return rest.trim() || !t ? NaN : Math.round(sum);
}

/** Seconds the way they are typed: "90m", "2h", "1d". */
export function timeText(seconds: number): string {
  if (seconds % 86_400 === 0) return `${seconds / 86_400}d`;
  if (seconds % 3600 === 0) return `${seconds / 3600}h`;
  return `${Math.round(seconds / 60)}m`;
}

/** Why a typed time can't be used; null when it can. */
export function timeError(seconds: number, max: number, setting: string): string | null {
  if (!Number.isFinite(seconds)) return "Type a time like 45m, 2h or 1d.";
  if (seconds < 60) return "At least one minute.";
  if (seconds > max) return `At most ${durationWords(max)} (${setting}).`;
  return null;
}

export function usesError(uses: number, max: number): string | null {
  if (!Number.isInteger(uses) || uses < 1) return "A whole number, 1 or more.";
  return uses > max ? `At most ${max} (terminal.share.max_uses).` : null;
}

/** A choice of a preset row. */
export interface Choice {
  label: string;
  value: number;
}

/** "1,3,10" as choices, without repeats and without more than max. */
export function usesChoices(text: string, max: number): Choice[] {
  const n = [...new Set(text.split(",").map((x) => Number(x.trim())))].filter((x) => Number.isInteger(x) && x > 0 && x <= max);
  return n.map((value) => ({ label: String(value), value }));
}

/** "15m,1h,1d" as choices, without what is longer than max seconds. */
export const timeChoices = (text: string, fallback: string, max: number): Choice[] =>
  parseDurations(text, fallback)
    .filter((s) => s <= max)
    .map((value) => ({ label: timeText(value), value }));

export const uses = (n: number) => (n === 1 ? "1 use" : `${n} uses`);

/** A browser and system in words: "Chrome on macOS". Good enough to recognise a person, not to trust. */
export function clientOf(g: Pick<TerminalGuestView, "client" | "userAgent">): string {
  if (g.client === "cli") return "kild CLI";
  const ua = g.userAgent ?? "";
  const pick = (list: [RegExp, string][]) => list.find(([re]) => re.test(ua))?.[1];
  const app = pick([[/Edg/, "Edge"], [/OPR\//, "Opera"], [/Firefox|FxiOS/, "Firefox"], [/Chrome|CriOS/, "Chrome"], [/Safari/, "Safari"]]);
  const os = pick([[/iPhone|iPad/, "iOS"], [/Android/, "Android"], [/Windows/, "Windows"], [/Mac OS X/, "macOS"], [/Linux/, "Linux"]]);
  return [app ?? "Browser", os].filter(Boolean).join(" on ");
}

/** What a guest is doing, in a word, with the tone of its dot. */
export function guestState(g: TerminalGuestView): { word: string; tone: "live" | "away" | "idle" } {
  if (!g.connected) return { word: "Reconnecting", tone: "away" };
  return g.idleSince ? { word: "Idle", tone: "idle" } : { word: "Active", tone: "live" };
}

/** The sessions of a share, and what is left of it. */
export const sessionsOf = (shareId: string, all: TerminalGuestView[]) => all.filter((g) => g.shareId === shareId && !g.endedAt);

export const audienceWord = (a: TerminalShareView["audience"]) => (a === "everyone" ? "Everyone with the link" : "Workspace members");

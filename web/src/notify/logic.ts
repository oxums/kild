// Pure logic for the notifications UI: day grouping, event patterns (the
// picker's "group.*" collapse), summaries and validation. No React here.
import type { Channel, ChannelInput, ChannelType, EventType, InboxItem, Severity } from "./types";

export const SEVERITIES: Severity[] = ["info", "warning", "critical"];
const rank: Record<Severity, number> = { info: 0, warning: 1, critical: 2 };
export const atLeast = (s: Severity, min: Severity) => rank[s] >= rank[min];

/** The badge text: the server caps the count, anything over 99 reads "99+". */
export const unreadLabel = (n: number) => (n > 99 ? "99+" : String(n));

export const isExternal = (link: string) => /^[a-z][a-z0-9+.-]*:\/\//i.test(link);

// ---------------------------------------------------------------- days

const DAY = 86_400_000;
const startOfDay = (t: number) => {
  const d = new Date(t);
  d.setHours(0, 0, 0, 0);
  return d.getTime();
};

/** "Today", "Yesterday", a weekday within the last week, else "Mon, Dec 2" (with the year when it isn't this one). */
export function dayLabel(iso: string, now = Date.now()): string {
  const t = Date.parse(iso);
  const days = Math.round((startOfDay(now) - startOfDay(t)) / DAY);
  if (days <= 0) return "Today";
  if (days === 1) return "Yesterday";
  const d = new Date(t);
  if (days < 7) return d.toLocaleDateString(undefined, { weekday: "long" });
  const sameYear = d.getFullYear() === new Date(now).getFullYear();
  return d.toLocaleDateString(undefined, { weekday: "short", month: "short", day: "numeric", year: sameYear ? undefined : "numeric" });
}

export interface DayGroup<T> {
  /** Local date key, stable across renders. */
  key: string;
  label: string;
  items: T[];
}

/** Groups newest-first items by local day, keeping their order. */
export function groupByDay<T extends { createdAt: string }>(items: T[], now = Date.now()): DayGroup<T>[] {
  const out: DayGroup<T>[] = [];
  for (const it of items) {
    const key = new Date(startOfDay(Date.parse(it.createdAt))).toISOString();
    const last = out.at(-1);
    if (last?.key === key) last.items.push(it);
    else out.push({ key, label: dayLabel(it.createdAt, now), items: [it] });
  }
  return out;
}

/** "14:05" for today's items, the date for older ones (the group header already says which day). */
export const clock = (iso: string) => new Date(iso).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });

// ---------------------------------------------------------------- event patterns

/** Does a subscription pattern ("*", "alert.*", "deployment.failed") cover an event name? */
export function matches(pattern: string, name: string): boolean {
  if (pattern === "*") return true;
  if (pattern.endsWith(".*")) return name.startsWith(pattern.slice(0, -1));
  return pattern === name;
}

export const covered = (patterns: string[], name: string) => patterns.some((p) => matches(p, name));

export interface EventGroup {
  group: string;
  events: EventType[];
  /** "alert.*" when every event of the group (and no other) starts with "alert."; null when the names are mixed. */
  pattern: string | null;
}

export function eventGroups(all: EventType[]): EventGroup[] {
  const by = new Map<string, EventType[]>();
  for (const e of all) by.set(e.group, [...(by.get(e.group) ?? []), e]);
  return [...by].map(([group, events]) => {
    const prefixes = new Set(events.map((e) => e.name.split(".")[0]!));
    const prefix = prefixes.size === 1 && events.every((e) => e.name.includes(".")) ? [...prefixes][0]! : null;
    const clash = prefix && all.some((e) => e.group !== group && e.name.startsWith(`${prefix}.`));
    return { group, events, pattern: prefix && !clash ? `${prefix}.*` : null };
  });
}

/**
 * The shortest pattern list for a set of chosen event names: every event → ["*"],
 * every event of a prefixed group → "group.*", else the names. Patterns that
 * match nothing in the catalogue (events it doesn't list yet) are kept.
 */
export function normalize(names: Set<string>, all: EventType[], extras: string[] = []): string[] {
  if (all.length && all.every((e) => names.has(e.name))) return ["*"];
  const out: string[] = [];
  for (const g of eventGroups(all)) {
    const chosen = g.events.filter((e) => names.has(e.name));
    if (g.pattern && chosen.length === g.events.length) out.push(g.pattern);
    else out.push(...chosen.map((e) => e.name));
  }
  return [...out, ...extras.filter((p) => !out.includes(p))];
}

/** Patterns in `patterns` that cover no catalogue event: kept as they are. */
const unknownPatterns = (patterns: string[], all: EventType[]) => patterns.filter((p) => p !== "*" && !all.some((e) => matches(p, e.name)));
const namesOf = (patterns: string[], all: EventType[]) => new Set(all.filter((e) => covered(patterns, e.name)).map((e) => e.name));

export function toggleEvent(patterns: string[], name: string, all: EventType[]): string[] {
  const names = namesOf(patterns, all);
  if (names.has(name)) names.delete(name);
  else names.add(name);
  return normalize(names, all, unknownPatterns(patterns, all));
}

export function toggleGroup(patterns: string[], group: EventGroup, all: EventType[]): string[] {
  const names = namesOf(patterns, all);
  const on = group.events.every((e) => names.has(e.name));
  for (const e of group.events) {
    if (on) names.delete(e.name);
    else names.add(e.name);
  }
  return normalize(names, all, unknownPatterns(patterns, all));
}

export function toggleAll(patterns: string[], all: EventType[]): string[] {
  return patterns.includes("*") || (all.length > 0 && all.every((e) => covered(patterns, e.name))) ? [] : ["*"];
}

export type Coverage = "all" | "some" | "none";
export function coverage(patterns: string[], events: EventType[]): Coverage {
  const n = events.filter((e) => covered(patterns, e.name)).length;
  return n === 0 ? "none" : n === events.length ? "all" : "some";
}

// ---------------------------------------------------------------- summaries

/** "Alerts, deployment.failed · warning+" */
export function eventSummary(patterns: string[], minSeverity: Severity, all: EventType[], max = 3): string {
  const groups = eventGroups(all);
  const names = patterns.map((p) => {
    if (p === "*") return "Everything";
    const g = groups.find((x) => x.pattern === p);
    return g ? g.group : p;
  });
  let text = names.length === 0 ? "Nothing" : names.length > max ? `${names.slice(0, max).join(", ")} +${names.length - max} more` : names.join(", ");
  if (minSeverity === "warning") text += " · warning+";
  if (minSeverity === "critical") text += " · critical only";
  return text;
}

/** Where a channel delivers, in a few words. */
export function targetSummary(c: Pick<Channel, "type" | "scope" | "emails" | "url" | "chatChannel" | "chatChannelName">): string {
  switch (c.type) {
    case "chat":
      return c.chatChannelName ? `#${c.chatChannelName.replace(/^#/, "")}` : (c.chatChannel ?? "No channel");
    case "email":
      if (c.emails?.length) return c.emails.length > 2 ? `${c.emails.slice(0, 2).join(", ")} +${c.emails.length - 2}` : c.emails.join(", ");
      return c.scope === "user" ? "Your email address" : "No addresses yet";
    case "inapp":
      return c.scope === "user" ? "Your inbox" : "The inbox of everyone in the project";
    default:
      return c.url ? c.url.replace(/^https?:\/\//, "") : "No URL";
  }
}

export type Health = "off" | "idle" | "ok" | "failing";

/** Off when disabled; failing after a failed delivery that no success followed; idle before the first delivery. */
export function healthOf(c: Pick<Channel, "enabled" | "failures" | "lastSuccessAt" | "lastErrorAt">): Health {
  if (!c.enabled) return "off";
  const ok = c.lastSuccessAt ? Date.parse(c.lastSuccessAt) : 0;
  const bad = c.lastErrorAt ? Date.parse(c.lastErrorAt) : 0;
  if (c.failures > 0 || bad > ok) return "failing";
  return ok ? "ok" : "idle";
}

// ---------------------------------------------------------------- validation

export const TYPE_LABEL: Record<ChannelType, string> = { email: "Email", slack: "Slack", discord: "Discord", webhook: "Webhook", inapp: "In-app", chat: "Chat" };

export const URL_HINT: Partial<Record<ChannelType, { placeholder: string; hint: string }>> = {
  slack: { placeholder: "https://hooks.slack.com/services/T000/B000/XXXX", hint: "Slack › Apps › Incoming Webhooks › Add New Webhook to Workspace, then copy the URL." },
  discord: { placeholder: "https://discord.com/api/webhooks/123/abc", hint: "Discord › Server Settings › Integrations › Webhooks › New Webhook › Copy Webhook URL." },
  webhook: { placeholder: "https://example.com/hooks/kild", hint: "Kild POSTs signed JSON (Standard Webhooks) to this URL." },
};

const EMAIL = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
export const validEmail = (s: string) => EMAIL.test(s);

/** The URL problem for a type, or null. `keep` (editing a saved channel): an empty URL keeps the stored one. */
export function urlProblem(type: ChannelType, url: string, keep: boolean): string | null {
  const u = url.trim();
  if (!u) return keep ? null : "Paste the webhook URL.";
  let parsed: URL;
  try {
    parsed = new URL(u);
  } catch {
    return "That isn't a URL. It starts with https://";
  }
  if (type === "slack" && !(parsed.protocol === "https:" && parsed.hostname === "hooks.slack.com")) return "Slack webhook URLs start with https://hooks.slack.com/services/";
  if (type === "discord" && !(parsed.protocol === "https:" && /^(?:ptb\.|canary\.)?discord(?:app)?\.com$/.test(parsed.hostname) && parsed.pathname.startsWith("/api/webhooks/")))
    return "Discord webhook URLs start with https://discord.com/api/webhooks/";
  if (type === "webhook" && parsed.protocol !== "https:" && parsed.protocol !== "http:") return "Use an http:// or https:// URL.";
  return null;
}

/** Client-side checks before the server's; keys match ChannelInput fields. */
export function validateChannel(input: ChannelInput, opts: { scope: "user" | "project"; editing: boolean }): Record<string, string> {
  const e: Record<string, string> = {};
  if (!input.name.trim()) e.name = "Give the channel a name, e.g. “On-call Slack”.";
  if (input.type === "email") {
    const bad = (input.emails ?? []).find((x) => !validEmail(x));
    if (bad) e.emails = `“${bad}” isn't an email address.`;
    else if (opts.scope === "project" && !input.emails?.length) e.emails = "Add at least one address.";
  }
  if (input.type === "slack" || input.type === "discord" || input.type === "webhook") {
    const p = urlProblem(input.type, input.url ?? "", opts.editing);
    if (p) e.url = p;
  }
  if (!input.events?.length) e.events = "Pick at least one event.";
  return e;
}

/** The browser's IANA time zone, for quiet hours. */
export const browserTimezone = () => Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";

/** A copy of a channel as editor input, e.g. for Duplicate. URLs are masked, so a duplicate needs it again. */
export function inputOf(c: Channel, copy = false): ChannelInput {
  return {
    name: copy ? `${c.name} copy` : c.name,
    type: c.type,
    enabled: c.enabled,
    emails: c.emails ?? [],
    url: "",
    events: c.events,
    minSeverity: c.minSeverity,
    projectIds: c.projectIds ?? [],
    environmentIds: c.environmentIds ?? [],
  };
}

/** Items newest first, as the server orders them. */
export const newestFirst = (a: InboxItem, b: InboxItem) => Date.parse(b.createdAt) - Date.parse(a.createdAt);

/** The ids between two ids (inclusive) in list order: Shift-click and Shift+j/k selection. */
export function rangeIds(ids: string[], a: string, b: string): string[] {
  const i = ids.indexOf(a);
  const j = ids.indexOf(b);
  if (i < 0 || j < 0) return [b];
  return ids.slice(Math.min(i, j), Math.max(i, j) + 1);
}

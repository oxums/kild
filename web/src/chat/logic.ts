// Pure logic of the chat UI (D209): platform words, the guided setup's steps,
// channel id checks, subscription list edits and what a link error means.
import { ApiError } from "@/api/api";
import type { ChatIdentity, ChatInstance, ChatSubscription } from "./api";

export type Severity = "info" | "warning" | "critical";

const LABEL: Record<string, string> = { discord: "Discord", slack: "Slack", fake: "Fake chat" };
export const platformLabel = (p: string) => LABEL[p] ?? (p ? p.charAt(0).toUpperCase() + p.slice(1) : "Chat");
/** "chat/discord" → "discord". */
export const platformOf = (component: string) => component.replace(/^chat\//, "");
/** Where a team lives, in the platform's own word. */
export const teamWord = (p: string) => (p === "slack" ? "workspace" : "server");

/** A chat command as people type it there; both platforms' while we don't know which. `prefix` comes from the server, as an admin may change it. */
export function chatCommand(name: string, prefix?: string): string {
  return prefix ? `\`${prefix}${name}\`` : `\`/${name}\` (Discord) or \`/kild-${name}\` (Slack)`;
}

// ---------------------------------------------------------------- setup

export type StepState = "done" | "todo" | "blocked";
export interface SetupStep {
  id: "app" | "url" | "scopes" | "install" | "link";
  title: string;
  body: string;
  /** A value to copy, shown in a field with a copy button. */
  copy?: { label: string; value: string };
  /** Opens the platform's own page. */
  href?: string;
  state: StepState;
  /** Why it can't be done yet. */
  blocked?: string;
}

const PORTAL: Record<string, string> = { discord: "https://discord.com/developers/applications", slack: "https://api.slack.com/apps" };

/**
 * The steps from nothing to a bot that answers, in order. `tested`: a Test of
 * the credentials passed this visit (the API keeps no such state).
 */
export function setupSteps(i: ChatInstance, tested: boolean): SetupStep[] {
  const p = i.platform || platformOf(i.component);
  const answering = i.running && !i.error;
  const credsDone: StepState = tested ? "done" : "todo";
  const where = i.interactionsSetting || "the platform's interactions setting";
  const command = (name: string) => chatCommand(name, i.commandPrefix || (p === "slack" ? "/kild-" : "/"));
  const url: SetupStep = i.interactionsUrl
    ? { id: "url", title: "Paste the interactions URL", body: `In ${where}.`, copy: { label: "Interactions URL", value: i.interactionsUrl }, state: i.needsPublicUrl ? "blocked" : tested ? "done" : "todo", blocked: i.needsPublicUrl ? "Discord and Slack can't reach this address yet." : undefined }
    : { id: "url", title: "Paste the interactions URL", body: `In ${where}.`, state: "blocked", blocked: "There is no URL until server.public_url is set." };
  const scopes: SetupStep = { id: "scopes", title: p === "slack" ? "Add the bot scopes" : "Give the bot its permissions", body: i.scopes ? "Exactly these, nothing more:" : "As the component's documentation lists.", copy: i.scopes ? { label: "Scopes", value: i.scopes } : undefined, state: credsDone };
  const link: SetupStep = { id: "link", title: "Everyone links their account", body: `Each person runs ${command("link")} once; commands then act as their Kild user, with their permissions.`, state: answering && tested ? "done" : "todo" };
  if (p === "discord")
    return [
      { id: "app", title: "Create a Discord application", body: "New Application, then copy its Application ID and Public key, and under Bot, Reset Token for the Bot token. Paste all three in this component's settings.", href: PORTAL.discord, state: credsDone },
      url,
      scopes,
      { id: "install", title: "Invite the bot to your server", body: `OAuth2 › URL Generator with those scopes and permissions, open the URL and pick the server. Then press Test here: it registers ${command("status")}, ${command("deploy")} and the other commands. Restart Discord if they don't show.`, state: credsDone },
      link,
    ];
  if (p === "slack") {
    const setUp: SetupStep[] =
      i.appManifest && i.interactionsUrl
        ? // It holds the scopes too, so they are no step of their own.
          [{ ...url, title: "Paste the app manifest", body: `In your app › App Manifest, replace everything with this and save. It has ${command("status")}, ${command("deploy")} and the other commands with their descriptions, the interactions URL and the scopes. Keep your own app name if you like.`, copy: { label: "App manifest", value: i.appManifest } }]
        : [url, scopes];
    return [
      { id: "app", title: "Create a Slack app", body: "Create New App › From scratch. Copy the Signing secret (Basic Information) and, after installing, the Bot User OAuth Token (xoxb-…) into this component's settings.", href: PORTAL.slack, state: credsDone },
      ...setUp,
      { id: "install", title: "Install the app to your workspace", body: "OAuth & Permissions › Install to Workspace, then `/invite` the bot in each channel it should post in.", state: credsDone },
      link,
    ];
  }
  return [{ id: "app", title: "Nothing to create", body: "The fake platform is for tests and demos: it signs requests with its own secret.", state: "done" }, url, link];
}

/** How many steps are done, for the "2 of 5" chip. */
export const stepsDone = (s: SetupStep[]) => s.filter((x) => x.state === "done").length;

// ---------------------------------------------------------------- channels

export function channelHint(platform: string): { placeholder: string; hint: string } {
  if (platform === "discord") return { placeholder: "1234567890123456789", hint: "Turn on Developer Mode (User Settings › Advanced), then right-click the channel › Copy Channel ID." };
  if (platform === "slack") return { placeholder: "C0123ABCDEF", hint: "Open the channel's name › About: the Channel ID (C…) is at the bottom. Then /invite the bot there." };
  return { placeholder: "general", hint: "Any name: the fake platform keeps messages in memory." };
}

/** What is wrong with a channel id for the platform, or null. */
export function channelProblem(platform: string, channel: string): string | null {
  const c = channel.trim();
  if (!c) return "Paste the channel's id.";
  if (c.startsWith("#")) return "Use the channel's id, not its name: the name goes in Channel name.";
  if (platform === "discord" && !/^\d{15,22}$/.test(c)) return "Discord channel ids are 17 to 20 digits, e.g. 1234567890123456789.";
  if (platform === "slack" && !/^[CGD][A-Z0-9]{6,}$/.test(c)) return "Slack channel ids start with C (or G for old private channels), e.g. C0123ABCDEF.";
  return null;
}

/** A row's identity before and after saving: its id, or instance and channel while new. */
export const subKey = (s: Pick<ChatSubscription, "id" | "instance" | "channel">) => s.id || `${s.instance}|${s.channel.trim()}`;

/** "#deploys", or the bare id when there's no name. */
export const subTitle = (s: Pick<ChatSubscription, "channel" | "channelName">) => (s.channelName?.trim() ? `#${s.channelName.trim().replace(/^#/, "")}` : s.channel);

export const blankSub = (instance = ""): ChatSubscription => ({ instance, channel: "", channelName: "", events: ["*"], minSeverity: "warning", environmentIds: [], deployments: true, enabled: true });

/** Client checks before the server's; keys are the field names. `others`: the rest of the list. */
export function validateSub(s: ChatSubscription, platform: string, others: ChatSubscription[]): Record<string, string> {
  const e: Record<string, string> = {};
  if (!s.instance) e.instance = "Pick the bot that posts here.";
  const ch = channelProblem(platform, s.channel);
  if (ch) e.channel = ch;
  else if (others.some((o) => o.instance === s.instance && o.channel.trim() === s.channel.trim())) e.channel = "This bot already posts in that channel: edit that row instead.";
  if (!s.events?.length) e.events = "Pick at least one event.";
  return e;
}

/** What PUT gets: trimmed, without the fields only the server sets. */
export function cleanSub(s: ChatSubscription): ChatSubscription {
  const { broken: _b, lastError: _l, ...rest } = s;
  return { ...rest, channel: s.channel.trim(), channelName: s.channelName?.trim().replace(/^#/, "") || undefined, environmentIds: s.environmentIds ?? [] };
}

/** The list with `key`'s row replaced by `next` (null removes it; an unknown key appends). */
export function withSub(list: ChatSubscription[], key: string | null, next: ChatSubscription | null): ChatSubscription[] {
  const i = key == null ? -1 : list.findIndex((s) => subKey(s) === key);
  if (i < 0) return next ? [...list, next] : list;
  return next ? list.map((s, j) => (j === i ? next : s)) : list.filter((_, j) => j !== i);
}

export type SubHealth = "off" | "broken" | "failing" | "ok";
export function subHealth(s: Pick<ChatSubscription, "enabled" | "broken" | "lastError">): SubHealth {
  if (!s.enabled) return "off";
  if (s.broken) return "broken";
  return s.lastError ? "failing" : "ok";
}

// ---------------------------------------------------------------- links

export type LinkErrorKind = "gone" | "taken" | "session" | "off" | "signin" | "other";

/** What a failed link view or confirm means for the page. */
export function linkErrorKind(err: unknown): LinkErrorKind {
  if (!(err instanceof ApiError)) return "other";
  if (err.code === "link_gone" || (err.status === 404 && !err.code)) return "gone";
  if (err.code === "already_linked" || err.status === 409) return "taken";
  if (err.code === "session_required") return "session";
  if (err.code === "feature_off" || err.code === "unavailable") return "off";
  if (err.status === 401) return "signin";
  return "other";
}

/** Newest first. */
export const newestLinks = (l: ChatIdentity[]) => [...l].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));

/** The subtle line under the instances; null when nothing was refused. */
export function refusedText(n: number): string | null {
  if (!n) return null;
  return `${n} interaction ${n === 1 ? "request" : "requests"} refused since the server started (a bad signature, or a timestamp outside chat.signature.window: check this server's clock).`;
}

/** mm:ss until `iso`, "0:00" once past. For the link page's countdown. */
export function clock(iso: string, now: number): string {
  const s = Math.max(0, Math.ceil((Date.parse(iso) - now) / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

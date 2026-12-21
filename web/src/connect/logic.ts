// Pure helpers for the kild connect section: relative times, "is live",
// traffic, the command to copy and which devices a settings change cuts off.
import { ago, bytes } from "@/lib/format";
import type { ConnectInfo, ConnectMode, ConnectModes, ConnectPeerView } from "./types";

/** connect.heartbeat.interval's server default (core/connect/settings.go), used until the setting's value is loaded. */
export const HEARTBEAT_DEFAULT_MS = 30_000;
/** A device counts as live while its last heartbeat is within this many intervals (one missed beat is fine). */
export const LIVE_BEATS = 2;
/** How often relative times re-render. Their finest unit is a minute, and the live window is 2 heartbeats, so a few seconds is plenty. */
export const TICK_MS = 5_000;

export const SETTING_ENABLED = "connect.environment.enabled";
export const SETTING_MODES = "connect.environment.modes";
export const SETTING_HEARTBEAT = "connect.heartbeat.interval";
/** The settings this section edits in place (the Settings screen hides their plain rows). */
export const CONNECT_KEYS: readonly string[] = [SETTING_ENABLED, SETTING_MODES];

/** The modes in the order the card and the CLI offer them. */
export const MODE_ORDER: readonly ConnectMode[] = ["ports", "http", "tunnel"];

/** The modes a connect.environment.modes value allows. */
export function modeSet(modes: ConnectModes): ConnectMode[] {
  if (modes === "all") return [...MODE_ORDER];
  const parts = (modes === "both" ? "ports+tunnel" : modes).split("+");
  return MODE_ORDER.filter((m) => parts.includes(m));
}

export const allows = (modes: ConnectModes, mode: ConnectMode) => modeSet(modes).includes(mode);

/** The setting's value for a set of modes (the server's enum: ports+tunnel is "both", all three "all"); undefined for none. */
export function toModes(set: readonly ConnectMode[]): ConnectModes | undefined {
  const on = MODE_ORDER.filter((m) => set.includes(m));
  if (on.length === 3) return "all";
  if (on.length === 0) return undefined;
  const v = on.join("+");
  if (v === "ports+tunnel") return "both";
  if (v === "http+tunnel") return "tunnel+http";
  return v as ConnectModes;
}

/** Whether a device's last heartbeat is recent enough to call it live. */
export function isLive(lastSeenAt: string | undefined, now: number, heartbeatMs = HEARTBEAT_DEFAULT_MS): boolean {
  if (!lastSeenAt) return false;
  const t = Date.parse(lastSeenAt);
  return Number.isFinite(t) && now - t <= LIVE_BEATS * heartbeatMs;
}

/** "Live", "5m ago", or "Not yet" before its first heartbeat. */
export function seenLabel(lastSeenAt: string | undefined, now: number, heartbeatMs = HEARTBEAT_DEFAULT_MS): string {
  if (!lastSeenAt) return "Not yet";
  return isLive(lastSeenAt, now, heartbeatMs) ? "Live" : ago(lastSeenAt, now);
}

/** Time left, to the minute so it never ticks every second: "in <1m", "in 5m", "in 3h", "in 2d", or "Expired". */
export function until(iso: string, now: number): string {
  const s = (Date.parse(iso) - now) / 1000;
  if (!Number.isFinite(s) || s <= 0) return "Expired";
  if (s < 60) return "in <1m";
  if (s < 3600) return `in ${Math.round(s / 60)}m`;
  if (s < 86400) return `in ${Math.round(s / 3600)}h`;
  return `in ${Math.round(s / 86400)}d`;
}

/** Traffic as the environment sees it: in (from the device) and out (back to it). */
export function traffic(d: Pick<ConnectPeerView, "rxBytes" | "txBytes">): { in: string; out: string } {
  return { in: bytes(d.rxBytes ?? 0), out: bytes(d.txBytes ?? 0) };
}

/** Who a device belongs to, for rows and confirmations. */
export const ownerOf = (d: Pick<ConnectPeerView, "mine" | "userName" | "userId">) => (d.mine ? "You" : d.userName || d.userId);

/** The command to copy; without ports mode it asks for the first mode allowed (the server answers mode_off otherwise). */
export function commandFor(info: Pick<ConnectInfo, "command" | "modes">, mode?: ConnectMode): string {
  const m = mode ?? (allows(info.modes, "ports") ? undefined : modeSet(info.modes)[0]);
  return m ? `${info.command} --mode ${m}` : info.command;
}

/** The devices a change to the switch or the modes would disconnect. */
export function cutOff(devices: readonly ConnectPeerView[], enabled: boolean, modes: ConnectModes): ConnectPeerView[] {
  return devices.filter((d) => !enabled || !allows(modes, d.mode));
}

/** "Ana's laptop and 2 more": names in confirmations without a wall of text. */
export function deviceList(devices: readonly Pick<ConnectPeerView, "device">[], max = 2): string {
  const names = devices.slice(0, max).map((d) => d.device);
  const rest = devices.length - names.length;
  if (rest > 0) return `${names.join(", ")} and ${rest} more`;
  if (names.length < 2) return names.join("");
  return `${names.slice(0, -1).join(", ")} and ${names.at(-1)}`;
}

import type { EnvironmentView, PublicDomain } from "@/api/types";
import type { TcpAddressView, TcpClientDownload } from "@/gen/api/types.gen";
import { ago, bytes } from "@/lib/format";

export type Platform = Pick<TcpClientDownload, "os" | "arch">;

interface Nav {
  userAgent?: string;
  platform?: string;
  maxTouchPoints?: number;
  userAgentData?: { platform?: string; getHighEntropyValues?(hints: string[]): Promise<{ architecture?: string }> };
}

/** What this browser most likely runs on, without asking it; null on phones and tablets, which have no kild-tcp. */
export function guessPlatform(nav: Nav = navigator): Platform | null {
  const ua = nav.userAgent ?? "";
  const s = `${nav.userAgentData?.platform ?? ""} ${nav.platform ?? ""} ${ua}`.toLowerCase();
  const mac = s.includes("mac");
  // An iPad says it is a Mac; no Mac has a touch screen.
  if (/android|iphone|ipad|ipod/.test(s) || (mac && (nav.maxTouchPoints ?? 0) > 1)) return null;
  // Every browser on Apple silicon claims Intel, and most Macs in use are Apple silicon.
  if (mac) return { os: "darwin", arch: "arm64" };
  const arch = /aarch64|arm64|armv8/.test(s) ? "arm64" : "amd64";
  if (s.includes("win")) return { os: "windows", arch };
  if (/linux|x11|cros/.test(s)) return { os: "linux", arch };
  return null;
}

/** guessPlatform, with the real architecture where the browser tells it (Chromium). */
export async function detectPlatform(nav: Nav = navigator): Promise<Platform | null> {
  const p = guessPlatform(nav);
  const hints = await nav.userAgentData?.getHighEntropyValues?.(["architecture"]).catch(() => undefined);
  const arch = hints?.architecture === "arm" ? "arm64" : hints?.architecture === "x86" ? "amd64" : undefined;
  return p && arch ? { ...p, arch } : p;
}

export function platformLabel({ os, arch }: Platform): string {
  if (os === "darwin") return `macOS (${arch === "arm64" ? "Apple silicon" : "Intel"})`;
  return `${os === "windows" ? "Windows" : "Linux"} (${arch === "arm64" ? "ARM64" : "x64"})`;
}

/** A public port: TCP and UDP ones may have the same number. */
export const portId = (kind: string, publicPort: number) => `${kind}:${publicPort}`;

const publicPorts = (domains: unknown): string[] =>
  Array.isArray(domains) ? (domains as PublicDomain[]).flatMap((d) => ((d.kind === "tcp" || d.kind === "udp") && d.publicPort ? [portId(d.kind, d.publicPort)] : [])) : [];

/** The public TCP and UDP ports (portId) of a resource's applied settings, without your staged edits (the view shows those merged in). */
export function appliedPorts(v: Pick<EnvironmentView, "resources" | "changeset">, resourceId: string): string[] | undefined {
  const r = v.resources.find((x) => x.id === resourceId);
  if (!r) return undefined;
  const mine = v.changeset?.changes.filter((c) => c.resourceId === resourceId) ?? [];
  if (mine.some((c) => c.op === "create")) return [];
  const all = mine.find((c) => c.path === "config");
  if (all) return publicPorts((all.before as { domains?: unknown } | null | undefined)?.domains);
  const own = mine.find((c) => c.path === "config.domains");
  return publicPorts(own ? own.before : r.config?.domains);
}

/** Why this port can't get an address yet, or false. An unknown state (applied undefined) is left to the server. */
export function portBlocked({ kind, publicPort }: Pick<PublicDomain, "kind" | "publicPort">, applied: string[] | undefined, saved: boolean): string | false {
  if (!saved) return "Save and deploy the service first";
  if (!publicPort) return "Save and deploy this port first: Kild gives it its public port then";
  if (applied && !applied.includes(portId(kind, publicPort))) return "This port is only staged: deploy the change first";
  return false;
}

export const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

/** The address without its scheme, for rows. */
export const shortUrl = (a: Pick<TcpAddressView, "url">) => a.url.replace(/^https?:\/\//, "");

/** A row's second line: who is on it now, else when it was last used. */
export function usageLine(a: TcpAddressView, now = Date.now()): string {
  const total = a.bytesIn + a.bytesOut;
  return [
    a.disabled ? "Off" : a.open ? `${a.open} connected` : null,
    a.open && !a.disabled ? null : a.lastUsedAt ? `used ${ago(a.lastUsedAt, now)}${a.lastUsedBy ? ` by ${a.lastUsedBy}` : ""}` : "never used",
    total ? bytes(total) : null,
    a.dropped ? `${a.dropped.toLocaleString()} dropped` : null,
  ]
    .filter(Boolean)
    .join(" · ")
    .replace(/^\w/, (c) => c.toUpperCase());
}

/** What a revoke does to the people connected now. */
export const revokeText = (a: TcpAddressView) =>
  `${a.open ? `${plural(a.open, "open connection")} ${a.open === 1 ? "closes" : "close"} at once` : "Nobody is connected right now"}, and kild-tcp can't use ${shortUrl(a)} again. This can't be undone, but you can make a new address.`;

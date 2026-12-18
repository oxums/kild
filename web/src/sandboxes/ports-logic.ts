// Pure helpers of a sandbox's Ports tab (D119): port states from the
// sandbox's (as core/sandbox refreshPorts), the links and commands a port
// gives, the add form's checks and the "listening → Expose" suggestions.
import type { StateTone } from "@/ui/status";
import type { ListeningPort, Sandbox, SandboxPort } from "./api";

export type PortState = SandboxPort["state"];

/** The header and query a private port reads its access token from (core/sandbox ports.go). */
export const TOKEN_HEADER = "X-Kild-Access-Token";
export const TOKEN_QUERY = "kild_token";

export const portLabel: Record<PortState, string> = { provisioning: "Opening", ready: "Live", paused: "Paused", error: "Problem" };

export function portTone(s: PortState): StateTone {
  switch (s) {
    case "ready":
      return "live";
    case "provisioning":
      return "building";
    case "paused":
      return "queued";
    default:
      return "crashed";
  }
}

/** A port's state and message from its sandbox's state and its last router error (mirrors core/sandbox refreshPorts). */
export function portState(sandbox: Sandbox["state"], error?: string): { state: PortState; message: string } {
  switch (sandbox) {
    case "running":
      return error ? { state: "error", message: error } : { state: "ready", message: "" };
    case "creating":
    case "resuming":
      return { state: "provisioning", message: "It opens as soon as the sandbox runs." };
    case "paused":
    case "pausing":
      return { state: "paused", message: "The sandbox is paused: the URL shows an Offline page and answers again once you resume it." };
  }
  return { state: "error", message: `The sandbox is ${sandbox}, so nothing answers here. Delete it, create another and expose the port again.` };
}

/** The link a browser opens: a private port's carries the token once, which sets a cookie for that host. */
export const openUrl = (p: Pick<SandboxPort, "url" | "public">, token?: string) => (p.public || !token ? p.url : `${p.url}/?${TOKEN_QUERY}=${encodeURIComponent(token)}`);

/** A curl line that reaches the port from code. */
export const curlFor = (p: Pick<SandboxPort, "url" | "public">, token?: string) => (p.public || !token ? `curl ${p.url}` : `curl -H "${TOKEN_HEADER}: ${token}" ${p.url}`);

/** The add form's port: a whole number 1–65535, else why not. */
export function parsePort(v: string): { port?: number; error?: string } {
  const t = v.trim();
  if (!t) return {};
  if (!/^\d+$/.test(t)) return { error: "A port is a number, like 3000." };
  const n = Number(t);
  if (n < 1 || n > 65535) return { error: "Ports go from 1 to 65535." };
  return { port: n };
}

/** The add form's custom domain: lowercased, without scheme, path or trailing dot; else why not. */
export function parseDomain(v: string): { domain?: string; error?: string } {
  const t = v.trim().toLowerCase().replace(/\.$/, "");
  if (!t) return {};
  if (/^[a-z]+:\/\//.test(t) || t.includes("/")) return { error: "Only the name, like app.example.com: no https:// or path." };
  if (!/^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$/.test(t)) return { error: "Not a domain name: use letters, digits, dashes and dots, like app.example.com." };
  return { domain: t };
}

export type Suggestion = { port: number; loopback: boolean };

/** Ports something listens on that are not exposed yet, lowest first. */
export const suggestions = (listening: ListeningPort[] | undefined, ports: SandboxPort[]): Suggestion[] =>
  (listening ?? []).filter((l) => !ports.some((p) => p.port === l.port)).map((l) => ({ port: l.port, loopback: l.loopback }));

/** What a ready port's listener looks like inside: nothing yet, loopback only (unreachable), or fine. */
export function listenHint(port: number, listening: ListeningPort[] | undefined): string | undefined {
  if (!listening) return undefined;
  const l = listening.find((x) => x.port === port);
  if (!l) return `Nothing listens on ${port} yet: start your app on 0.0.0.0:${port}. Until then the URL answers 502.`;
  if (l.loopback) return `It listens on 127.0.0.1 only, which the router cannot reach. Start it on 0.0.0.0:${port} (e.g. --host 0.0.0.0).`;
  return undefined;
}

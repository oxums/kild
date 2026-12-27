// What the registry login screens work out by themselves; the server decides.
import type { Preset, RegistryLoginView } from "./api";

const DOCKER_HUB = new Set(["docker.io", "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com", "hub.docker.com"]);

/** The host of an address somebody typed or pasted: "https://ghcr.io/v2/" is ghcr.io. */
export function hostOf(address: string): string {
  const host = address.trim().toLowerCase().replace(/^[a-z]+:\/\//, "").split("/")[0]!;
  return DOCKER_HUB.has(host) ? "docker.io" : host;
}

/** Whether a link or a person means a registry (ghcr.io, localhost:5000) and not an image (nginx:1.27, acme/api). */
export const isHost = (v: string) => /^(localhost|[^/:]*\.[^/:]*)(:\d+)?$/.test(v.trim());

/** The registry an image is pulled from: Docker Hub when it names none. */
export const imageHost = (image: string) => (/^(localhost|[^/]*[.:][^/]*)\//.test(image.trim()) ? hostOf(image) : "docker.io");

/**
 * What a pull failed on: the service's own image, or the base image a build
 * names in its message, or at least the registry it asked. null: none of
 * them, like a package registry (npm, PyPI) that wants its own login.
 */
export function failedImage(message: string, own?: string): { host: string; image?: string } | null {
  const named = own ?? /(?:for|from|to|of|reference|pull(?:ing)?|image) "?((?:localhost|[\w-]+(?:\.[\w-]+)+)(?::\d+)?\/[^\s":]+(?::[\w.-]+)?)/i.exec(message)?.[1]?.replace(/[.,;]+$/, "");
  if (named) return { host: imageHost(named), image: named };
  const asked = /https?:\/\/([^/\s"]+)\/v2\//.exec(message)?.[1]; // only container registries answer there
  if (asked) return { host: asked.endsWith("docker.io") ? "docker.io" : hostOf(asked) };
  return /docker|toomanyrequests|rate limit/i.test(message) && !/https?:\/\/(?!\S*docker)/.test(message) ? { host: "docker.io" } : null;
}

/** The preset of a host; the last one is any other registry. */
export function presetOf(presets: readonly Preset[], host: string): Preset | undefined {
  const h = host.toLowerCase();
  return presets.find((p) => (p.host ? p.host === h : p.id === "google" ? h.endsWith(".pkg.dev") : p.id === "aws" ? /\.amazonaws\.com(\.cn)?$/.test(h) : p.id === "azure" ? h.endsWith(".azurecr.io") : false)) ?? presets.at(-1);
}

/** SVGL slugs of the presets' brands; the rest get a plain icon. */
export const BRANDS: Record<string, string> = { github: "github", dockerhub: "docker", gitlab: "gitlab", huggingface: "hugging_face", google: "google-cloud", aws: "aws", azure: "azure" };

/** The registries in a pasted Docker config.json; null when the text is none. */
export function dockerConfigHosts(token: string): string[] | null {
  if (!token.trimStart().startsWith("{")) return null;
  try {
    const c = JSON.parse(token) as { auths?: Record<string, unknown>; credHelpers?: unknown; credsStore?: unknown };
    if (!c.auths && !c.credHelpers && !c.credsStore) return null;
    return [...new Set(Object.keys(c.auths ?? {}).map(hostOf))];
  } catch {
    return null;
  }
}

export const listed = (names: readonly string[]) => (names.length < 2 ? (names[0] ?? "") : `${names.slice(0, -1).join(", ")} and ${names.at(-1)}`);

export const loginName = (l: Pick<RegistryLoginView, "host" | "path">) => (l.path ? `${l.host}/${l.path}` : l.host);

/** Whom a connected account signs in as, and whether it still does. */
export const connectedAs = (l: Pick<RegistryLoginView, "ended" | "username">) => `${l.ended ? "No longer connected" : "Connected"} as ${l.username || "a GitHub account"}`;

/** What removing a login does to those who use it. */
export function removal(l: RegistryLoginView): string {
  const n = l.uses.length;
  const who = l.uses.slice(0, 5).map((u) => `${u.name} (${u.projectName}, ${u.environmentName})`);
  if (n > 5) who.push(`${n - 5} more`);
  return n
    ? `${listed(who)} ${n === 1 ? "uses" : "use"} it. What runs goes on running, but a new deployment or a move to another machine cannot pull the image until there is another login.`
    : "No service uses it now. Builds, sandboxes and functions may: their next private image from there is refused.";
}

export type Tone = "ok" | "bad" | "warn" | "none";
/** How a login is doing, in one or two words, and what is wrong when something is. */
export function health(l: Pick<RegistryLoginView, "ended" | "check">): { tone: Tone; text: string; why?: string } {
  if (l.ended) return { tone: "bad", text: "Sign-in ended", why: l.ended.replace(/\.?$/, ".") };
  const c = l.check;
  if (!c) return { tone: "none", text: "Not checked" };
  if (c.ok) return { tone: "ok", text: "Works" };
  const why = `${c.title}. ${c.message}`;
  if (c.code === "rate_limited" || c.code === "unreachable") return { tone: "warn", text: "No answer", why };
  return { tone: "bad", text: { wrong_token: "Refused", missing_scope: "Permission missing", ended: "Sign-in ended" }[c.code as string] ?? "Refused", why };
}

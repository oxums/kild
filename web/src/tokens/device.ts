// Pure logic of the `kild link` approval page (/cli/authorize) and the Linked
// CLIs group: user-code entry (RFC 8628 6.1: letters from a vowel-free set, eight
// unless auth.cli.user_code_length says otherwise, any case, dash optional; twelve digits when another Kild's Instances page
// asks), the network hint, OS labels, and the scope and lifetime choices an
// approver may narrow to.
import { shortDuration, type Choice } from "./logic";
import type { DeviceRequest, Token } from "./types";

/** RFC 8628 6.1's base-20 set: no vowels (no words), no look-alike digits. */
export const CODE_ALPHABET = "BCDFGHJKLMNPQRSTVWXZ";
const DIGITS = "0123456789";

/** A code for another Kild's page: its first character already tells. */
export const isPeerCode = (code: string) => /^\d/.test(code);
/** What auth.cli.user_code_length allows; the server says which it is (`GET /v1/setup`). */
const [MIN_LETTERS, MAX_LETTERS, LETTERS] = [6, 12, 8];
export const codeLength = (code: string, letters = LETTERS) => (isPeerCode(code) ? 12 : letters);

/** Typed or pasted text → the code's letters (uppercased, separators dropped) and any characters the set doesn't have. */
export function cleanCode(raw: string, length = LETTERS): { letters: string; rejected: string } {
  let letters = "";
  let rejected = "";
  for (const ch of raw.toUpperCase()) {
    if ((!letters ? CODE_ALPHABET + DIGITS : isPeerCode(letters) ? DIGITS : CODE_ALPHABET).includes(ch)) {
      if (letters.length < codeLength(letters, length)) letters += ch;
    } else if (!/[\s\-_.]/.test(ch) && !rejected.includes(ch)) rejected += ch;
  }
  return { letters, rejected };
}

/** "WDJBM" → "WDJB-M" and "4829150" → "482915-0": the dash appears as soon as the letter behind it does, where the server puts it. */
export function formatCode(letters: string, length = LETTERS): string {
  const half = Math.ceil(codeLength(letters, length) / 2);
  return letters.length > half ? `${letters.slice(0, half)}-${letters.slice(half)}` : letters;
}

/** A ?code= value as a full display code, or null when it can't be one, of any length a server may be set to. */
export function codeFromParam(v: unknown): string | null {
  if (typeof v !== "string") return null;
  const { letters, rejected } = cleanCode(v, MAX_LETTERS + 1);
  const n = letters.length;
  const whole = isPeerCode(letters) ? n === codeLength(letters) : n >= MIN_LETTERS && n <= MAX_LETTERS;
  return whole && !rejected ? formatCode(letters, n) : null;
}

/** Why the typed code can't be used yet, for the hint under the field; null when it's complete. rejected: what the last edit dropped. */
export function codeProblem(raw: string, rejected = cleanCode(raw).rejected, length = LETTERS): string | null {
  const { letters } = cleanCode(raw, length);
  const peer = isPeerCode(letters);
  if (rejected) return `${peer ? "Codes that begin with a digit" : "Codes"} never contain ${[...rejected].join(" ")}. They use only ${peer ? "digits" : CODE_ALPHABET}.`;
  const more = codeLength(letters, length) - letters.length;
  return more ? `${more} more ${peer ? "digit" : "letter"}${more === 1 ? "" : "s"}` : null;
}

// ---------------------------------------------------------------- who is asking

export type NetworkTone = "ok" | "warn";

/** How the requesting address relates to the browser's, in words. */
export function networkHint(n: DeviceRequest["network"]): { tone: NetworkTone; text: string } {
  switch (n) {
    case "same_address":
      return { tone: "ok", text: "Same address as you" };
    case "same_network":
      return { tone: "ok", text: "Same network as you" };
    default:
      return { tone: "warn", text: "A different network than yours: only approve if you started this yourself" };
  }
}

const OS: Record<string, string> = { windows: "Windows", darwin: "macOS", linux: "Linux", freebsd: "FreeBSD", openbsd: "OpenBSD", netbsd: "NetBSD", android: "Android" };
const ARCH: Record<string, string> = { amd64: "x86-64", arm64: "ARM64", "386": "x86", arm: "ARM", riscv64: "RISC-V", ppc64le: "POWER", s390x: "s390x" };

/** GOOS and GOARCH in words: "macOS · Apple silicon", "Linux · x86-64". */
export function osLabel(os: string, arch: string): string {
  const name = OS[os.toLowerCase()] ?? (os || "Unknown system");
  const a = os === "darwin" && arch === "arm64" ? "Apple silicon" : (ARCH[arch.toLowerCase()] ?? arch);
  return a ? `${name} · ${a}` : name;
}

/** "kild CLI 0.4.2 on LAPTOP-7": a linked CLI's one-line description. */
export function deviceLine(d: Pick<NonNullable<Token["device"]>, "client" | "version" | "hostname">): string {
  return [d.client || "kild CLI", d.version, d.hostname ? `on ${d.hostname}` : ""].filter(Boolean).join(" ");
}

export const isCliToken = (t: Pick<Token, "source">) => t.source === "cli";

// ---------------------------------------------------------------- what it may do

export type ScopeChoice = "full" | "deploy" | "read" | "requested";

export const SCOPE_CHOICES: Record<Exclude<ScopeChoice, "requested">, { label: string; scopes: string[]; hint: string }> = {
  full: { label: "Everything", scopes: [], hint: "Everything you may do, as you. The CLI can deploy, change settings and delete." },
  deploy: { label: "Deploy", scopes: ["deploy", "read"], hint: "Read, plus deploy, redeploy, restart and roll back. No settings or deletes." },
  read: { label: "Read only", scopes: ["read"], hint: "See projects, services, logs and metrics. Change nothing." },
};

const everything = (s: readonly string[]) => !s.length || s.includes("*");

/** Whether `candidate` asks for no more than `requested` (approvers may only narrow). */
export function withinScopes(candidate: readonly string[], requested: readonly string[]): boolean {
  if (everything(requested)) return true;
  if (everything(candidate)) return false;
  return candidate.every((s) => requested.includes(s));
}

/** Which choice the request's scopes are; "requested" when they match no preset. */
export function choiceOf(scopes: readonly string[]): ScopeChoice {
  if (everything(scopes)) return "full";
  const set = [...scopes].sort().join();
  for (const id of ["deploy", "read"] as const) if ([...SCOPE_CHOICES[id].scopes].sort().join() === set) return id;
  return "requested";
}

/** The scope choices for a request: wider-than-requested ones disabled with the reason. */
export function scopeChoices(requested: readonly string[]): { id: ScopeChoice; label: string; scopes: string[]; disabled?: string }[] {
  const out: { id: ScopeChoice; label: string; scopes: string[]; disabled?: string }[] = [];
  const own = choiceOf(requested);
  for (const id of ["full", "deploy", "read"] as const) {
    const c = SCOPE_CHOICES[id];
    out.push({ id, label: c.label, scopes: c.scopes, disabled: withinScopes(c.scopes, requested) ? undefined : "More than the CLI asked for. Run kild link again with wider scopes to ask for more." });
  }
  if (own === "requested") out.splice(1, 0, { id: "requested", label: "As asked", scopes: [...requested] });
  return out;
}

// ---------------------------------------------------------------- how long

/** Lifetimes an approver may pick: the presets shorter than the request, then the request itself (capped at the maximum). */
export function lifetimeChoices(presets: number[], requestedMs: number, maxMs: number): Choice[] {
  const top = maxMs > 0 ? Math.min(requestedMs || maxMs, maxMs) : requestedMs;
  const list = [...new Set([...presets.filter((p) => p > 0 && p < top), top])].filter((ms) => ms > 0).sort((a, b) => a - b);
  return list.map((ms) => ({ ms, label: shortDuration(ms) }));
}

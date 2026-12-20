// The one naming rule for the variables "Connect to queue" and "Connect to
// key-value" stage, and that the SDKs' fromEnv read (D272). The same rule is
// in sdk/queue and sdk/kv (Go, TypeScript, Python); every copy is tested
// against sdk/envnames.json, so they cannot drift apart again.

export type EnvKind = "queue" | "kv";

const words: Record<EnvKind, { word: string; short: string }> = {
  queue: { word: "QUEUE", short: "Q" },
  kv: { word: "KV", short: "KV" },
};

/**
 * The variable prefix for a resource name: every run of characters other
 * than ASCII letters and digits as one "_", upper-cased, a trailing "_QUEUE" (or "_KV") dropped so
 * "jobs-queue" gives JOBS_QUEUE_URL, not JOBS_QUEUE_QUEUE_URL. A prefix that
 * would start with a digit or with KILD (reserved for Kild's own variables)
 * gets "Q_" (or "KV_") in front.
 */
export function envPrefix(name: string, kind: EnvKind): string {
  const { word, short } = words[kind];
  // ASCII only, so every language agrees (JavaScript upper-cases "ß" to "SS", Go keeps it).
  let p = name
    .replace(/[^A-Za-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "")
    .toUpperCase();
  if (p === word) p = "";
  else if (p.endsWith(`_${word}`)) p = p.slice(0, -(word.length + 1));
  if (/^\d/.test(p) || p === "KILD" || p.startsWith("KILD_")) p = `${short}_${p}`;
  return p;
}

/** The URL and token variable names for a resource name. */
export function envNames(name: string, kind: EnvKind): { url: string; token: string } {
  const p = envPrefix(name, kind);
  const { word } = words[kind];
  const n = (k: string) => (p ? `${p}_${word}_${k}` : `${word}_${k}`);
  return { url: n("URL"), token: n("TOKEN") };
}

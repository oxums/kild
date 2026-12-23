// Human-friendly numbers for setting rows: tokens as 16k / 1.5M, bytes as
// 48 KB / 1.5 MB. The exact value shows on hover and while editing; typing
// accepts the same suffixes back ("16k", "1.5m", "48kb").

export type HumanUnit = "tokens" | "B";

/** The setting units that read better abbreviated. */
export function humanUnit(unit: string | undefined): HumanUnit | undefined {
  return unit === "bytes" ? "B" : unit === "tokens" || unit === "B" ? unit : undefined;
}

const trim = (v: number) => (v >= 100 || Number.isInteger(v) ? String(Math.round(v)) : String(+v.toFixed(v < 10 ? 2 : 1)));

/** 16384 tokens → "16.4k"; 49152 B → "48 KB". */
export function formatHuman(n: number, unit: HumanUnit): string {
  if (!Number.isFinite(n)) return "";
  if (unit === "tokens") {
    if (Math.abs(n) < 1000) return String(n);
    if (Math.abs(n) < 1e6) return `${trim(n / 1e3)}k`;
    if (Math.abs(n) < 1e9) return `${trim(n / 1e6)}M`;
    return `${trim(n / 1e9)}B`;
  }
  const steps = ["B", "KB", "MB", "GB", "TB", "PB"];
  let i = 0;
  let v = n;
  while (Math.abs(v) >= 1024 && i < steps.length - 1) {
    v /= 1024;
    i++;
  }
  return `${trim(v)} ${steps[i]}`;
}

const TOKEN_SUFFIX: Record<string, number> = { "": 1, k: 1e3, m: 1e6, b: 1e9, g: 1e9 };
const BYTE_SUFFIX: Record<string, number> = { "": 1, b: 1, k: 1024, kb: 1024, kib: 1024, m: 1024 ** 2, mb: 1024 ** 2, mib: 1024 ** 2, g: 1024 ** 3, gb: 1024 ** 3, gib: 1024 ** 3, t: 1024 ** 4, tb: 1024 ** 4, tib: 1024 ** 4, p: 1024 ** 5, pb: 1024 ** 5, pib: 1024 ** 5 };

/** "16k" → 16000 tokens, "48kb" → 49152 bytes; undefined when it isn't a number. */
export function parseHuman(text: string, unit: HumanUnit): number | undefined {
  const m = /^\s*([\d][\d.,_\s]*)\s*([a-z]*)\s*$/i.exec(text.replace(/\s*tok(en)?s?\s*$/i, ""));
  if (!m) return undefined;
  const n = Number(m[1]!.replace(/[,_\s]/g, ""));
  const mult = (unit === "tokens" ? TOKEN_SUFFIX : BYTE_SUFFIX)[m[2]!.toLowerCase()];
  if (!Number.isFinite(n) || mult === undefined) return undefined;
  return Math.round(n * mult);
}

/** The exact value with separators, for tooltips: "49,152 B". */
export function exactHuman(n: number, unit: HumanUnit): string {
  return `${n.toLocaleString("en-US")} ${unit === "B" ? "bytes" : "tokens"}`;
}

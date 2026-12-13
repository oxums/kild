// Machine text formats used across the UI: "228mb", "5mb/s", "45s".
const UNITS = ["b", "kb", "mb", "gb", "tb"] as const;

/** 228_000_000 → "228mb". Lowercase, no space, like the design. */
export function bytes(n: number, digits = 0): string {
  if (!Number.isFinite(n) || n <= 0) return "0b";
  const i = Math.min(UNITS.length - 1, Math.floor(Math.log(n) / Math.log(1000)));
  const v = n / 1000 ** i;
  return `${v >= 100 || i === 0 ? Math.round(v) : v.toFixed(v < 10 ? Math.max(digits, 1) : digits)}${UNITS[i]}`;
}

/** Bytes per second → "5mb/s". */
export function rate(bps: number): string {
  return `${bytes(bps)}/s`;
}

/** Milliseconds → "45s", "2m 05s", "1h 02m". */
export function duration(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, "0")}s`;
  return `${Math.floor(m / 60)}h ${String(m % 60).padStart(2, "0")}m`;
}

/** Relative time: "just now", "5m ago", "3h ago", "2d ago". */
export function ago(iso: string | number, now = Date.now()): string {
  const t = typeof iso === "number" ? iso : Date.parse(iso);
  const s = Math.round((now - t) / 1000);
  if (s < 30) return "just now";
  if (s < 3600) return `${Math.max(1, Math.round(s / 60))}m ago`;
  if (s < 86400) return `${Math.round(s / 3600)}h ago`;
  return `${Math.round(s / 86400)}d ago`;
}

export function cores(c: number): string {
  return c < 1 ? `${Math.round(c * 1000)}m` : `${c.toFixed(2)}`;
}

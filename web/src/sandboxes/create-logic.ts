// What the New sandbox dialog offers and sends (D455).
import type { SelectItem } from "@/ui/select";

// Multiplied, not shifted: `<<` is 32-bit in JS, so 2 << 30 is negative and 4 << 30 is 0.
const MiB = 2 ** 20;
export const MEMORY = [512, 1024, 2048, 4096, 8192].map((m) => m * MiB);
export const CPU = [0.5, 1, 2, 4];
export const memLabel = (m: number) => (m < 1024 * MiB ? `${Math.round(m / MiB)} MiB` : `${+(m / (1024 * MiB)).toFixed(1)} GiB`);
export const cpuLabel = (c: number) => `${c} vCPU`;

/** The sizes in order. The one that applies anyway stands among them with its mark and the value "0": the request then names none. */
export function sizeItems(sizes: readonly number[], base: number | undefined, mark: string, label: (n: number) => string, blocked: (n: number) => string | undefined): SelectItem<string>[] {
  const own: SelectItem<string> = { value: "0", label: base ? label(base) : "Default", badge: base ? mark : undefined };
  const rest = sizes.filter((n) => n !== base).map((n) => ({ n, it: { value: String(n), label: label(n), disabled: !!blocked(n), hint: blocked(n) } }));
  const at = base ? rest.filter((r) => r.n < base).length : 0;
  return [...rest.slice(0, at).map((r) => r.it), own, ...rest.slice(at).map((r) => r.it)];
}

/** The minutes typed, as seconds for the request; undefined when they are not a time. */
export function timeoutSeconds(minutes: string): number | undefined {
  const s = Math.round(Number(minutes.replace(",", ".")) * 60);
  return Number.isFinite(s) && s > 0 ? s : undefined;
}

export type AtTimeout = "default" | "delete" | "snapshot";
/** What happens at its timeout, in the words of the closed "More options" line. */
export const atTimeoutWords = (a: AtTimeout, action: "pause" | "delete" = "pause") => (a === "snapshot" ? "saved and deleted" : a === "delete" || action === "delete" ? "deleted" : "paused");

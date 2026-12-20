// Pure helpers for the Updates card (tested in logic.test.ts).
import type { Run, Step, UpdateStatus } from "./types";

/** The steps the stepper shows, in order, with their labels. */
export const STEPS: { step: Step; label: string }[] = [
  { step: "download", label: "Download" },
  { step: "verify", label: "Verify" },
  { step: "stage", label: "Stage" },
  { step: "backup", label: "Back up" },
  { step: "swap", label: "Swap" },
  { step: "server", label: "Server" },
  { step: "agent", label: "Agent" },
];

/** Index of the run's step in STEPS (preflight counts as the first, done/rollback as past the end). */
export function stepIndex(step: Step): number {
  if (step === "preflight") return 0;
  if (step === "done") return STEPS.length;
  const i = STEPS.findIndex((s) => s.step === step);
  return i < 0 ? STEPS.length : i;
}

export type View = "running" | "available" | "uptodate" | "failed" | "unknown";

/** What the card leads with. A finished run's error shows until a newer check or run replaces it. */
export function viewOf(s: UpdateStatus | undefined, dismissed?: string): View {
  if (!s) return "unknown";
  if (s.pending || (s.run?.phase === "running" && !s.stale)) return "running";
  if (s.run && s.run.phase !== "done" && s.run.phase !== "running" && s.run.id !== dismissed) return "failed";
  if (s.available) return "available";
  if (s.checkedAt) return "uptodate";
  return "unknown";
}

/** Download progress as 0..1, or undefined when unknown. */
export function progressOf(r: Run | undefined): number | undefined {
  const p = r?.progress;
  if (!p?.total) return undefined;
  return Math.min(1, Math.max(0, p.done / p.total));
}

/** Pulls the first shell command out of a fix text ("… : sudo kild update rollback"), for the copy button. */
export function commandOf(fix: string | undefined): string | undefined {
  if (!fix) return undefined;
  const m = fix.match(/\b((?:sudo |sh |curl |journalctl |systemctl |rc-service )[^;()]*?)(?:\s*$|;|\s+\(|\.\s|\))/);
  return m?.[1]?.trim().replace(/[.,]$/, "");
}

/** The first n non-empty lines of Markdown release notes, headings stripped of #. */
export function notesPreview(md: string | undefined, n: number): { lines: string[]; more: boolean } {
  const all = (md ?? "")
    .split("\n")
    .map((l) => l.replace(/^#+\s*/, "").trimEnd())
    .filter((l) => l.trim() !== "");
  return { lines: all.slice(0, n), more: all.length > n };
}

/** A version as shown: "0.1.3+abc1234" reads "0.1.3"; the build digest is in the menu. */
export const bareVersion = (v: string | undefined) => v?.split("+")[0] ?? "";
/** The build digest (commit) after "+", if any. */
export const digestOf = (v: string | undefined) => v?.split("+")[1] || undefined;

/** The version a rollback goes back to: the `from` of the newest finished update. */
export function previousVersion(s: UpdateStatus | undefined): string | undefined {
  const last = s?.history.find((h) => h.action === "update" && h.phase === "done");
  return last && last.to === bareVersion(s?.current) ? bareVersion(last.from) : undefined;
}

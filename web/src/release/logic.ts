// Pure checks behind the release field, the same rules as core/deploy
// ValidateRelease (the server still decides; this only answers sooner).
import type { ReleaseStep } from "./api";

export interface StepLimits {
  maxSteps: number;
  minStepMs: number;
}

/** One problem per step index, written for people; empty when the steps are fine. */
export function stepProblems(steps: ReleaseStep[], lim: StepLimits): Record<number, string> {
  const out: Record<number, string> = {};
  let prev = 0;
  steps.forEach((s, i) => {
    const w = s.weight;
    if (!(w >= 0.1 && w <= 100)) out[i] = "Use 0.1 to 100%";
    else if (Math.round(w * 10) !== w * 10) out[i] = "At most one decimal";
    else if (w < prev) out[i] = `Below the step before (${prev}%): a canary only moves up`;
    else if (!s.approval && !(s.duration && s.duration > 0)) out[i] = "Set how long, or wait for approval";
    else if (!s.approval && s.duration! * 1000 < lim.minStepMs) out[i] = `At least ${Math.ceil(lim.minStepMs / 1000)}s (release.step.min_duration)`;
    else if (!s.approval && s.duration! > 30 * 86400) out[i] = "At most 30 days; wait for approval instead";
    if (w >= 0.1) prev = Math.max(prev, w);
  });
  return out;
}

/** The step to add after the last one: halfway to 100%, for 10 minutes. */
export function nextStep(steps: ReleaseStep[]): ReleaseStep {
  const last = steps.at(-1)?.weight ?? 0;
  return { weight: last >= 100 ? 100 : Math.min(100, Math.round((last + (100 - last) / 2) * 10) / 10 || 5), duration: 600 };
}

/** A preset is on when the steps match it exactly. */
export const sameSteps = (a: ReleaseStep[], b: ReleaseStep[]) =>
  a.length === b.length && a.every((s, i) => s.weight === b[i]!.weight && !!s.approval === !!b[i]!.approval && (s.approval || s.duration === b[i]!.duration));

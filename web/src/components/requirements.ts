// What a component needs from its host (D114), as pure functions the panel and
// its tests share: ordering, the recipe shown, labels, and reading the install
// stream (NDJSON, like the sandbox exec stream).
import type { HostFacts, RecipeChoice, RequirementReport, RequirementStatus } from "@/gen/api/types.gen";

export type { HostFacts, RecipeChoice, RequirementReport, RequirementStatus };

/** How an install run ended: the last NDJSON line. */
export interface InstallEnd {
  exitCode: number;
  timedOut?: boolean;
  truncated?: boolean;
  /** The requirement checked again after the run. */
  status?: RequirementStatus;
}
export type InstallLine = { stdout: string } | { stderr: string } | InstallEnd | { error: { title?: string; detail?: string; code?: string } };

/** Missing required ones first, then missing optional ones, then the met ones; declaration order within each. */
export function sortRequirements(list: readonly RequirementStatus[]): RequirementStatus[] {
  const rank = (s: RequirementStatus) => (s.met ? 2 : s.optional ? 1 : 0);
  return list.map((s, i) => [s, i] as const).sort((a, b) => rank(a[0]) - rank(b[0]) || a[1] - b[1]).map(([s]) => s);
}

/** The recipe to show: the one picked in the switcher while it is still listed, else the server's choice for this host, else the first. */
export function shownRecipe(st: RequirementStatus, picked?: string): RecipeChoice | undefined {
  const list = st.recipes ?? [];
  return list.find((r) => r.id === picked) ?? list.find((r) => r.id === st.recipe) ?? list[0];
}

/** The switcher's order: recipes that fit this host first (the server's order), then the rest. */
export function switcherRecipes(st: RequirementStatus): RecipeChoice[] {
  const list = st.recipes ?? [];
  return [...list.filter((r) => r.applies), ...list.filter((r) => !r.applies)];
}

/** Where the programs go, for the panel's heading. */
export function hostLabel(rep: Pick<RequirementReport, "host" | "facts">): string {
  const os = rep.facts?.osName || (rep.facts ? `${rep.facts.goos}/${rep.facts.arch}` : "");
  const where = rep.host === "agent" ? "the kild agent's host (root)" : "the server";
  return os ? `${where} · ${os}` : where;
}

/** A short badge for a catalog row: "" when nothing required is missing. */
export function missingLabel(rep: RequirementReport | null | undefined): string {
  const miss = (rep?.requirements ?? []).filter((s) => !s.met && !s.optional);
  if (!miss.length) return "";
  return needsLabel(miss);
}

/** "Needs KVM", "Needs 2 programs": what has no binary, such as a device, is no program. */
export function needsLabel(missing: RequirementStatus[]): string {
  if (missing.length === 1) return `Needs ${missing[0]!.name}`;
  return `Needs ${missing.length} ${missing.every((s) => s.binaries?.length) ? "programs" : "things"}`;
}

/** Complete NDJSON lines parsed; `rest` is the unfinished tail to prepend to the next chunk. */
export function splitNdjson(buf: string): { lines: InstallLine[]; rest: string } {
  const parts = buf.split("\n");
  const rest = parts.pop() ?? "";
  const lines: InstallLine[] = [];
  for (const p of parts) if (p.trim()) lines.push(JSON.parse(p) as InstallLine);
  return { lines, rest };
}

export const isEnd = (l: InstallLine): l is InstallEnd => "exitCode" in l;

/** One sentence for how a run ended, with what to do next. */
export function endText(end: InstallEnd, name: string): { ok: boolean; text: string } {
  if (end.status?.met) return { ok: true, text: `${name} is installed${end.status.path ? ` at ${end.status.path}` : ""}.` };
  if (end.timedOut) return { ok: false, text: `The command ran out of time (setting component.requirements.install_timeout) and was stopped. Raise the timeout or run it in a terminal on the server.` };
  if (end.exitCode !== 0) return { ok: false, text: `The command failed (exit code ${end.exitCode}). Its output above says why; fix that, or pick another recipe.` };
  return { ok: false, text: `The command finished, but ${name} still isn't found: ${end.status?.problem ?? "it is not on PATH"}. Kild looks again on Check again.` };
}

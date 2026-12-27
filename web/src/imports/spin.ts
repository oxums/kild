// Importing a Spin application (core/api/ops_imports_spin.go, D367): the types and the logic of its dialog.
// The types are by hand, as those of the other imports: only what the dialog reads.
import { bootMode } from "@/app/boot";
import type { ImportReport } from "./api";
import { call } from "./http";

export type SpinGroup = "becomes" | "needs" | "lost";

export interface SpinRow {
  /** component/api, kv/default, database/postgres, variable/api_key, lost/1 */
  key: string;
  group: SpinGroup;
  kind: "function" | "kv" | "database" | "variable" | "other";
  title: string;
  detail?: string;
  action: "create" | "update" | "unchanged" | "skip" | "none";
  resourceId?: string;
  reason?: string;
  fix?: string;
  notes: string[];
  optional: boolean;
  check?: { state: "runs" | "missing" | "unread" | "login"; text: string; missing: { name: string; label: string; cause?: string; fix?: string }[] };
  value?: { variable: string; secret: boolean; required: boolean; filled: boolean; default?: string };
  line?: number;
}

export interface SpinPreview {
  app: string;
  version: number;
  commit?: string;
  planHash: string;
  rows: SpinRow[];
  notes: string[];
  applied: boolean;
  report: ImportReport;
}

export interface SpinSource {
  by: "repository" | "manifest";
  url: string;
  branch: string;
  path: string;
  manifest: string;
}

export const emptySource: SpinSource = { by: "repository", url: "", branch: "", path: "", manifest: "" };

/** A reason of the server as a sentence; one that starts with a file, a host or an interface keeps its first letter. */
export const sentence = (s: string) => (/^[^ ]*[./:@]/.test(s) ? s : s.charAt(0).toUpperCase() + s.slice(1));

export const canRead = (s: SpinSource) => (s.by === "repository" ? s.url : s.manifest).trim() !== "";

/** The request. skip undefined: what the last import left out. Empty values are not sent, so they never empty a variable. */
export function spinBody(envId: string, s: SpinSource, values: Record<string, string>, skip?: string[]) {
  return {
    environmentId: envId,
    ...(s.by === "repository"
      ? { repository: { url: s.url.trim(), branch: s.branch.trim() || undefined, path: s.path.trim() || undefined } }
      : { manifest: s.manifest }),
    values: Object.fromEntries(Object.entries(values).filter(([, v]) => v !== "")),
    skip,
  };
}

/** The values that belong to p: one typed for another application would be refused. */
export const valuesFor = (p: SpinPreview, values: Record<string, string>) => {
  const known = new Set(p.rows.flatMap((r) => (r.value ? [r.value.variable] : [])));
  return Object.fromEntries(Object.entries(values).filter(([k]) => known.has(k)));
};

export const skipped = (p: SpinPreview) => p.rows.filter((r) => r.action === "skip").map((r) => r.key);

export const toggled = (skip: string[], key: string) => (skip.includes(key) ? skip.filter((k) => k !== key) : [...skip, key]);

/** The variables that still have to be filled in before the import. */
export const missing = (p: SpinPreview, values: Record<string, string>) =>
  p.rows.flatMap((r) => (r.value?.required && !r.value.filled && !values[r.value.variable] ? [r.value.variable] : []));

/** What pressing the button does, in words; "" when it would do nothing. */
export function summary(p: SpinPreview, values: Record<string, string>) {
  const count = (a: SpinRow["action"]) => p.rows.filter((r) => r.action === a).length;
  const typed = p.rows.filter((r) => r.value && values[r.value.variable] && r.action === "unchanged").length;
  const parts = [
    [count("create"), "new"],
    [count("update") + typed, "updated"],
  ].filter(([n]) => n);
  return p.rows.some((r) => r.kind === "function" && r.group === "becomes" && r.action !== "skip") ? parts.map(([n, w]) => `${n} ${w}`).join(", ") : "";
}

export const GROUPS: { id: SpinGroup; title: string }[] = [
  { id: "becomes", title: "Becomes" },
  { id: "needs", title: "Needs a value" },
  { id: "lost", title: "Has no counterpart" },
];

/** The rows of a group; variables the file has a default for go under their own line, so they do not bury the rest. */
export function rowsOf(p: SpinPreview, group: SpinGroup) {
  const rows = p.rows.filter((r) => r.group === group);
  const quiet = (r: SpinRow) => group === "becomes" && r.kind === "variable";
  return { rows: rows.filter((r) => !quiet(r)), variables: rows.filter(quiet) };
}

const live = {
  preview: (body: ReturnType<typeof spinBody>) => call<SpinPreview>("/v1/imports/spin", { method: "POST", json: body }),
  apply: (body: ReturnType<typeof spinBody>, planHash: string) => call<SpinPreview>("/v1/imports/spin", { method: "POST", json: { ...body, apply: true, planHash } }),
};
const backend = () => (bootMode() === "mock" ? import("./mock").then((m) => m.mockSpin) : Promise.resolve(live));

export const spinApi: typeof live = {
  preview: async (body) => (await backend()).preview(body),
  apply: async (body, planHash) => (await backend()).apply(body, planHash),
};

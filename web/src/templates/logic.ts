// Pure logic behind the template UI, tested in logic.test.ts: gallery search
// and categories, input defaults and validation, turning a server plan into
// the Add picker's plan lines, the .env import preview, connect naming, and
// which staged changes an Undo discards.
import type { CatalogResource, Changeset, Icon, StagedChange } from "@/api/types";
import { parseDotenv } from "@/panel/dotenv";
import type { PlanResource, TemplateInput, TemplatePlan, TemplateView } from "./types";

// ---------------------------------------------------------------- gallery

/** "a, b , c" → ["a", "b", "c"]. */
export const csv = (s: string) =>
  s
    .split(",")
    .map((x) => x.trim())
    .filter(Boolean);

/** Category chips: the configured order first, then any others alphabetically. */
export function categoryOrder(list: TemplateView[], configured: string[]): string[] {
  const present = new Set(list.map((t) => t.category).filter((c): c is string => !!c));
  const first = configured.filter((c) => present.has(c));
  return [...first, ...[...present].filter((c) => !first.includes(c)).sort()];
}

/** Like GET /v1/templates?q=&category=: every word must appear in the id, title, description or tags. */
export function filterGallery(list: TemplateView[], q: string, category: string): TemplateView[] {
  const words = q.toLowerCase().split(/\s+/).filter(Boolean);
  return list.filter((t) => {
    if (category && t.category !== category) return false;
    const hay = `${t.id} ${t.title} ${t.description ?? ""} ${(t.tags ?? []).join(" ")}`.toLowerCase();
    return words.every((w) => hay.includes(w));
  });
}

export const templateIcon = (t: { icon?: Icon }): Icon => (t.icon?.kind ? t.icon : { kind: "lucide", value: "layout-template" });

/** "1 service", "3 services" (volumes aren't services). */
export function serviceCount(t: TemplateView): string {
  const n = t.services.filter((s) => s.kind !== "volume").length;
  return `${n} service${n === 1 ? "" : "s"}`;
}

// ---------------------------------------------------------------- inputs

/** An input's value when nothing was typed: its default, else its first option. */
export const inputDefault = (i: TemplateInput) => i.default || i.options?.[0] || "";

/** The input a quick add shows as "Version": VERSION, else the first one with options. */
export const versionInput = (t: TemplateView | undefined) => t?.inputs.find((i) => i.name === "VERSION") ?? t?.inputs.find((i) => i.options?.length);

/** Why each input can't be used, by name; empty when the form is good. Mirrors core/templates Render's checks. */
export function validateInputs(t: TemplateView, values: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const i of t.inputs) {
    const v = (values[i.name] ?? inputDefault(i)).trim();
    const label = i.title || i.name;
    if (i.required && !v) out[i.name] = `${label} is required`;
    // Options from a setting (versions) are suggestions; written options are a closed list.
    else if (v && i.options?.length && !i.setting && !i.options.includes(v)) out[i.name] = `${label} must be one of ${i.options.join(", ")}`;
  }
  return out;
}

/** Only the values that differ from the defaults (the server fills the rest), so previews cache well. */
export function changedValues(t: TemplateView, values: Record<string, string>): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const i of t.inputs) {
    const v = values[i.name];
    if (v !== undefined && v !== inputDefault(i)) out[i.name] = v;
  }
  return Object.keys(out).length ? out : undefined;
}

// ---------------------------------------------------------------- plans

/** One row of the picker's "Will be staged" card (the shape of canvas/add/plan's StageItem). */
export interface PickerItem {
  name: string;
  kind: PlanResource["kind"];
  icon: Icon;
  source?: { image?: string };
  dependsOn?: string[];
}

const SECRET_FN = /\$\{\{\s*secret\((\d*)/;

const gib = (n: number) => {
  const g = n / 2 ** 30;
  return g >= 1 ? `${+g.toFixed(2)} GiB` : `${Math.round(g * 1024)} MiB`;
};

const list = (xs: string[]) => (xs.length <= 1 ? (xs[0] ?? "") : `${xs.slice(0, -1).join(", ")} and ${xs.at(-1)}`);

/**
 * A server plan as the picker shows it: one row per service (volumes are tabs,
 * so they become lines), then what Kild generates and keeps, then the notes.
 */
export function pickerPlan(plan: TemplatePlan, connect?: { target: string; names: string[] }): { items: PickerItem[]; lines: string[] } {
  const byKey = new Map(plan.resources.map((r) => [r.key, r]));
  const services = plan.resources.filter((r) => r.kind !== "volume");
  const items = services.map(
    (r): PickerItem => ({
      name: r.name,
      kind: r.kind,
      icon: r.icon?.kind ? r.icon : { kind: "lucide", value: r.kind === "database" ? "database" : "box" },
      ...(r.image ? { source: { image: r.image } } : {}),
      ...(r.dependsOn?.length ? { dependsOn: r.dependsOn.map((k) => byKey.get(k)?.name ?? k) } : {}),
    }),
  );
  const lines: string[] = [];
  const generated = services.flatMap((r) =>
    Object.entries(r.variables ?? {})
      .filter(([, v]) => SECRET_FN.test(v))
      .map(([k]) => k),
  );
  if (generated.length) lines.push(`Generates ${list([...new Set(generated)])} when staged, never shown in the preview`);
  for (const r of services)
    for (const m of r.mounts ?? []) {
      const v = byKey.get(m.volume);
      const size = typeof v?.config?.sizeBytes === "number" ? ` (${gib(v.config.sizeBytes)})` : "";
      lines.push(`${r.name} keeps its data on ${v?.name ?? m.volume}${size} at ${m.path}`);
    }
  if (connect?.names.length) lines.push(`${connect.target} gets ${list(connect.names)}, which draws its wire`);
  lines.push(...plan.notes);
  return { items, lines };
}

/** The plan's services for placement: `place()` lays them out by dependency (keys as names). */
export const placementItems = (plan: TemplatePlan) =>
  plan.resources.filter((r) => r.kind !== "volume").map((r) => ({ name: r.key, kind: r.kind, icon: templateIcon(r), dependsOn: r.dependsOn ?? [] }));

// ---------------------------------------------------------------- connect

/**
 * The variable a database offers a connected service, like core/api
 * connectKeys: DATABASE_URL first, then another private *_URL it exports or sets.
 */
export function connectKey(r: Pick<CatalogResource, "keys"> | undefined): string | undefined {
  const urls = (r?.keys ?? []).filter((k) => (k.kind === "export" || k.kind === "user") && /_URL$/.test(k.name) && !/PUBLIC|EXTERNAL/.test(k.name)).map((k) => k.name);
  return urls.includes("DATABASE_URL") ? "DATABASE_URL" : urls.sort()[0];
}

/** A best guess before the catalog loads, from the database's image or icon. */
export function guessConnectKey(r: { source?: { image?: string }; icon?: Icon }): string {
  const s = `${r.source?.image ?? ""} ${r.icon?.value ?? ""}`.toLowerCase();
  if (/redis|valkey/.test(s)) return "REDIS_URL";
  if (/mongo/.test(s)) return "MONGO_URL";
  return "DATABASE_URL";
}

/** NAME_LIKE_THIS of a resource name ("orders db" → ORDERS_DB). */
export const identOf = (name: string) =>
  name
    .toUpperCase()
    .replace(/[^A-Z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "");

/**
 * The name the server gives the variable on the target (core/api connectVars):
 * the key, or DB_NAME_KEY when the target already uses the key for something else.
 */
export function connectName(dbName: string, key: string, targetVars: Record<string, string | undefined>): string {
  const cur = targetVars[key];
  if (cur === undefined || cur.includes(`\${{ ${dbName}.`)) return key;
  return `${identOf(dbName)}_${key}`;
}

// ---------------------------------------------------------------- undo

/**
 * The staged changes an Undo discards: those in `after` that `before` didn't
 * have, edits first and creates last (discarding a create drops its edits).
 */
export function newChanges(before: Changeset | null | undefined, after: Changeset | null | undefined): StagedChange[] {
  const had = new Set((before?.changes ?? []).map((c) => c.id));
  const fresh = (after?.changes ?? []).filter((c) => !had.has(c.id));
  return [...fresh.filter((c) => c.op !== "create"), ...fresh.filter((c) => c.op === "create")];
}

// ---------------------------------------------------------------- .env import

/** True when a variable name looks like a secret: a part of it is one of `words`, or ends in a long one (MYSQLPASSWORD, not BYPASS). */
export function looksSecret(name: string, words: string[]): boolean {
  const parts = name.toUpperCase().split(/[^A-Z0-9]+/).filter(Boolean);
  const ws = words.map((w) => w.toUpperCase());
  return parts.some((p) => ws.some((w) => p === w || (w.length >= 6 && p.endsWith(w))));
}

export type EnvRowState = "add" | "update" | "skip";

export interface EnvRow {
  name: string;
  value: string;
  state: EnvRowState;
  /** Exists already (shared or on the service). */
  exists: boolean;
  /** Looks secret: starts sealed. */
  secret: boolean;
}

export interface EnvPreview {
  rows: EnvRow[];
  errors: { line: number; message: string }[];
  counts: Record<EnvRowState, number>;
}

/** What importing `text` would do, row by row (the server parses it again, the same way). */
export function envPreview(text: string, existing: Iterable<string>, overwrite: boolean, secretWords: string[]): EnvPreview {
  const { vars, errors } = parseDotenv(text);
  const have = new Set(existing);
  const counts: Record<EnvRowState, number> = { add: 0, update: 0, skip: 0 };
  const rows = Object.entries(vars).map(([name, value]): EnvRow => {
    const exists = have.has(name);
    const state: EnvRowState = !exists ? "add" : overwrite ? "update" : "skip";
    counts[state]++;
    return { name, value, state, exists, secret: looksSecret(name, secretWords) };
  });
  return { rows, errors, counts };
}

/** env_file names a Compose file reads (so the picker can ask for them). */
export function envFileRefs(yaml: string): string[] {
  const out = new Set<string>();
  const lines = yaml.split(/\r?\n/);
  for (let i = 0; i < lines.length; i++) {
    const m = /^(\s*)env_file:\s*(.*)$/.exec(lines[i]!);
    if (!m) continue;
    const rest = m[2]!.replace(/\s+#.*$/, "").trim();
    const add = (s: string) => {
      const v = s.trim().replace(/^["']|["']$/g, "");
      if (v) out.add(v);
    };
    if (rest.startsWith("[")) rest.slice(1, -1).split(",").forEach(add);
    else if (rest) add(rest);
    else
      for (let j = i + 1; j < lines.length; j++) {
        const item = /^\s*-\s*(?:path:\s*)?(.+)$/.exec(lines[j]!);
        const path = /^\s+path:\s*(.+)$/.exec(lines[j]!);
        if (item) add(item[1]!);
        else if (path) add(path[1]!);
        else if (lines[j]!.trim() && !/^\s+required:/.test(lines[j]!)) break;
      }
  }
  return [...out];
}

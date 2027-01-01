// Mentions (D453): "@label" in a message to the assistant, and beside the text which thing that is, with its ids. Two
// things may share a name and names change, so the text alone would not do (Slack's <@U123>, Notion's mention objects).
// Here is what has no screen: where the mentions of a text are, adding one, and where a thing is shown. Tested in
// mentions.test.ts.
import type { Icon } from "@/api/types";
import type { Mention } from "@/gen/api/types.gen";

export type { Mention };
/** Its own icon; the generated type is looser than the app's. */
export const iconOf = (m: Mention) => m.icon as Icon | undefined;
export type MentionKind = Mention["kind"];

/** Longest label in the text; the whole name travels beside it. */
const LABEL_MAX = 60;

const oneLine = (s: string) => s.replace(/\s+/g, " ").trim();
const clip = (s: string, n: number) => (s.length > n ? s.slice(0, n - 1).trimEnd() + "…" : s);
const baseLabel = (m: Mention) => clip(oneLine(m.name || m.id || m.kind), LABEL_MAX);

/** What makes two mentions the same thing. A chart or a query without an id is its query. */
export const mentionKey = (m: Mention) =>
  JSON.stringify([m.kind, m.id ?? "", m.kind === "variable" || m.kind === "file" || m.kind === "workflow" ? [m.environmentId, m.resourceId ?? ""] : "", m.id ? "" : [m.query ?? "", m.range ?? "", m.environmentId ?? "", ...(m.query ? [] : [m.resourceId, m.name])]]);

export interface Part {
  text: string;
  start: number;
  mention?: Mention;
}

/** The text in pieces, "@label" of a known mention being one of its own. Of two labels that fit the longer one counts. */
export function partsOf(text: string, mentions: readonly Mention[]): Part[] {
  const known = mentions.filter((m) => m.label).toSorted((a, b) => b.label!.length - a.label!.length);
  const out: Part[] = [];
  let from = 0;
  const plain = (to: number) => to > from && out.push({ text: text.slice(from, to), start: from });
  for (let i = text.indexOf("@"); known.length && i >= 0; i = text.indexOf("@", i + 1)) {
    if (i > 0 && /[\p{L}\p{N}_]/u.test(text[i - 1]!)) continue; // an e-mail address
    const m = known.find((k) => text.startsWith(k.label!, i + 1) && !/^[\p{L}\p{N}_-]/u.test(text.slice(i + 1 + k.label!.length)));
    if (!m) continue;
    plain(i);
    from = i + 1 + m.label!.length;
    out.push({ text: text.slice(i, from), start: i, mention: m });
    i = from - 1;
  }
  plain(text.length);
  return out;
}

/** The mentions still in the text, each once, in the order of the text: these go with the message. */
export const liveMentions = (text: string, mentions: readonly Mention[]) => [...new Set(partsOf(text, mentions).flatMap((p) => p.mention ?? []))];

/** Where a message is written: what is somewhere else says so in its label. */
export interface Here {
  projectId?: string;
  environmentId?: string;
}

/** What stands before a name: nothing here, "production: " in another environment, "shop/production: " in another project. */
export function placeOf(m: Mention, here: Here): string {
  if (m.kind === "project") return "";
  const env = m.kind === "environment" ? undefined : m.environment;
  const at = m.projectId !== here.projectId ? [m.project, env] : m.environmentId !== here.environmentId ? [env] : [];
  const names = at.flatMap((n) => (n ? [clip(oneLine(n), 24)] : []));
  return names.length ? `${names.join("/")}: ` : "";
}

/** m with a label no other thing of the message has: "PORT", then "PORT (api)", then "PORT 2". */
export function labelled(m: Mention, others: readonly Mention[], here: Here): Mention {
  const base = placeOf(m, here) + baseLabel(m);
  const taken = new Set(others.map((o) => o.label));
  const label = [base, ...(m.resource ? [`${base} (${clip(oneLine(m.resource), 30)})`] : [])].find((l) => !taken.has(l)) ?? Array.from({ length: others.length + 1 }, (_, i) => `${base} ${i + 2}`).find((l) => !taken.has(l))!;
  return { ...m, label, name: clip(oneLine(m.name ?? ""), 200) };
}

/** The text with the labels its mentions have from here: "@api" is "@production: api" once another environment is open. */
export function relabel(text: string, mentions: readonly Mention[], here: Here): { text: string; mentions: Mention[] } {
  const now = new Map<Mention, Mention>();
  const parts = partsOf(text, mentions);
  for (const { mention: m } of parts) if (m && !now.has(m)) now.set(m, labelled(m, [...now.values()], here));
  return { text: parts.map((p) => (p.mention ? `@${now.get(p.mention)!.label}` : p.text)).join(""), mentions: [...now.values()] };
}

/** Puts "@label " where the text is replaced from start to end, after a space where one is needed. */
export function insertMentionOf(text: string, mentions: readonly Mention[], m: Mention, here: Here, start = text.length, end = start): { text: string; mentions: Mention[]; caret: number } {
  const live = liveMentions(text, mentions);
  const known = live.find((x) => mentionKey(x) === mentionKey(m));
  const now = known ?? labelled(m, live, here);
  const before = text.slice(0, start);
  const after = text.slice(end);
  const ins = `${before && !/\s$/.test(before) ? " " : ""}@${now.label}${/^\s/.test(after) ? "" : " "}`;
  return { text: before + ins + after, mentions: known ? live : [...live, now], caret: before.length + ins.length + (/^\s/.test(after) ? 1 : 0) };
}

/** Adds things at the end of the text. One that is there already is not added again. */
export function appendMentions(text: string, mentions: readonly Mention[], add: readonly Mention[], here: Here): { text: string; mentions: Mention[] } {
  let now = relabel(text, mentions, here);
  for (const m of add) if (!now.mentions.some((x) => mentionKey(x) === mentionKey(m))) now = insertMentionOf(now.text, now.mentions, m, here);
  return { text: now.text, mentions: now.mentions };
}

/** What a sent message shows: its label, with the new name when the thing was renamed since. */
export function shownName(m: Mention): string {
  const label = m.label ?? "";
  if (m.gone || !m.name) return label || m.name || m.kind;
  const now = baseLabel(m);
  const at = label.indexOf(now);
  if (at >= 0 && (at === 0 || label.slice(0, at).endsWith(": ")) && /^( \(.*\)| \d+)?$/.test(label.slice(at + now.length))) return label;
  const place = [placeOf(m, {}), placeOf(m, { projectId: m.projectId })].find((p) => p && label.startsWith(p));
  return (place ?? "") + now;
}

export const kindName: Record<MentionKind, string> = {
  service: "Service",
  volume: "Volume",
  environment: "Environment",
  variable: "Variable",
  file: "Function file",
  project: "Project",
  metric: "Metric",
  query: "Query",
  dashboard: "Dashboard",
  trace: "Trace",
  error: "Error",
  monitor: "Monitor",
  workflow: "Workflow",
};

/** The headings of the @ menu, in its order: first what the browser knows, so what the server finds later comes below. */
export const kindGroups: Record<MentionKind, string> = {
  service: "Services",
  volume: "Volumes",
  environment: "Environments",
  project: "Projects",
  variable: "Variables",
  file: "Function files",
  metric: "Metrics",
  dashboard: "Dashboards",
  query: "Saved queries",
  error: "Errors",
  monitor: "Monitors",
  workflow: "Workflows",
  trace: "Traces",
};
export const kindOrder = Object.keys(kindGroups) as MentionKind[];

/** Where a thing is shown, or undefined when it is gone or has no page. envOf: an environment of a project. */
export function mentionHref(m: Mention, envOf: (projectId: string) => string | undefined): string | undefined {
  const project = m.projectId;
  if (m.gone || !project) return undefined;
  const env = m.environmentId || envOf(project);
  const e = encodeURIComponent;
  const canvas = env && `/p/${e(project)}/e/${e(env)}`;
  const at = (path: string, q: Record<string, string | undefined>) => {
    const s = Object.entries(q).flatMap(([k, v]) => (v ? [`${k}=${e(v)}`] : [])).join("&");
    return `/p/${e(project)}/${path}${s ? `?${s}` : ""}`;
  };
  switch (m.kind) {
    case "project":
    case "environment":
      return canvas;
    case "service":
    case "volume":
      return canvas && `${canvas}?sel=${e(m.id ?? "")}`;
    case "variable":
      return canvas && (m.resourceId ? `${canvas}?sel=${e(m.resourceId)}&tab=variables` : canvas);
    case "file":
      return canvas && `${canvas}?sel=${e(m.resourceId ?? "")}&tab=code`;
    case "metric":
      if (m.id) return at(`dashboards/${e(m.id.split("/")[0]!)}`, { env: m.environmentId });
      return env && at(`e/${e(env)}/metrics`, { q: m.query, range: m.range });
    case "query":
      return env && at(`e/${e(env)}/metrics`, { q: m.query, range: m.range });
    case "dashboard":
      return at(`dashboards/${e(m.id ?? "")}`, { env: m.environmentId });
    case "trace":
      return at(`traces/${e(m.id ?? "")}`, {});
    case "error":
      return at("errors", { issue: m.id });
    case "monitor":
      return at("monitors", { monitor: m.id, env: m.environmentId });
    case "workflow": // a run has no service beside it
      return at("workflows", m.resourceId ? { env: m.environmentId, service: m.resourceId, workflow: m.id } : { run: m.id });
  }
}

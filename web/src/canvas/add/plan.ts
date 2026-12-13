// The Add picker's logic, kept free of React so it is tested on its own:
// what pasted text means (infer), and what each form would stage (confirm).
import type { Icon, Resource } from "@/api/types";
import { detect, guessIcon, joinImage, parseCompose, parseDockerRun, registryLabel, splitImage, type Detected } from "../detect";
import { engines, templates, type AddTypeId, type EngineId } from "./catalog";

/** One resource the plan stages. */
export interface StageItem {
  name: string;
  kind: Resource["kind"];
  icon: Icon;
  source?: Resource["source"];
  variables?: Record<string, string>;
  /** Names of other items in the same plan it depends on (laid out to their right; wires come from variables). */
  dependsOn?: string[];
  /** Initial config (a volume's size). */
  config?: Record<string, unknown>;
  /** A volume: the service to attach it to once staged. */
  attachTo?: string;
}

export interface Plan {
  items: StageItem[];
  /** What Kild inferred and will do, one line each. */
  lines: string[];
  /** Why nothing can be staged yet. */
  error?: string;
}

/** Every form's values; each type reads the ones it needs. "" means "use the inferred value". */
export interface Draft {
  name: string;
  repo: string;
  branch: string;
  image: string;
  tag: string;
  engine: EngineId;
  version: string;
  /** Compose YAML or a docker run command. */
  text: string;
  template: string;
  /** Compose services left out of the import. */
  skip: string[];
  /** A volume's size in bytes; 0 = the default. */
  size: number;
  /** A volume: the service to attach it to; "" = on its own. */
  attachTo: string;
}

export const emptyDraft = (): Draft => ({ name: "", repo: "", branch: "", image: "", tag: "", engine: "postgres", version: "", text: "", template: templates[0]!.id, skip: [], size: 0, attachTo: "" });

export interface PlanDefaults {
  branch: string;
  tag: string;
  /** Default version of an engine (the first one offered). */
  version(e: EngineId): string;
  maxCompose: number;
  /** Bytes of a new volume. */
  volumeSize?: number;
  /** A service's name, and why it can't take another volume (or false). */
  service?(id: string): { name: string; cannot: string | false } | undefined;
}

const short = (url: string) => url.replace(/^https?:\/\//, "").replace(/\.git$/, "");

function repoPlan(type: "repo" | "git", d: Draft, o: PlanDefaults): Plan {
  const raw = d.repo.trim();
  if (!raw) return { items: [], lines: [], error: type === "repo" ? "Paste a GitHub URL or type owner/name." : "Paste a Git URL (https or ssh)." };
  // "acme/shop" means GitHub in the GitHub form.
  const found = detect(type === "repo" && /^[\w.-]+\/[\w.-]+$/.test(raw) ? `github.com/${raw}` : raw);
  let repo: string;
  let name: string;
  let branch = d.branch.trim();
  if (found.kind === "repo") {
    repo = found.repo;
    name = found.name;
    branch ||= found.branch ?? "";
  } else if (type === "git" && /^(?:https?|ssh|git):\/\/\S+\/\S+$/.test(raw)) {
    repo = raw.replace(/\/$/, "");
    name = repo.split("/").pop()!.replace(/\.git$/, "");
  } else return { items: [], lines: [], error: type === "repo" ? "That isn't a GitHub repository URL." : "That isn't a Git URL." };
  branch ||= o.branch;
  const n = d.name.trim() || name;
  const lines = [`Builds ${short(repo)} from the ${branch} branch`, "Builder picked on the first build: the repo's Dockerfile, or Railpack"];
  if (type === "git" || !repo.includes("github.com")) lines.push("Public repositories only for now: GitLab and Gitea connections arrive in P3");
  return { items: [{ name: n, kind: "service", icon: guessIcon(`${n} ${repo}`), source: { repo, branch } }], lines };
}

function imagePlan(d: Draft, o: PlanDefaults): Plan {
  if (!d.image.trim()) return { items: [], lines: [], error: "Type an image, like redis or ghcr.io/acme/api." };
  const s = splitImage(d.image);
  const tag = d.tag.trim() || s.tag || o.tag;
  const image = joinImage(s.registry, s.path, tag) + (s.digest ? `@${s.digest}` : "");
  if (detect(image).kind !== "image") return { items: [], lines: [], error: "That isn't a valid image reference." };
  const n = d.name.trim() || s.path.split("/").pop()!;
  return {
    items: [{ name: n, kind: "service", icon: guessIcon(`${n} ${image}`), source: { image } }],
    lines: [`Pulls ${image} from ${registryLabel(s.registry)}`, "Runs the image's own command; change it in Settings after adding"],
  };
}

function databasePlan(d: Draft, o: PlanDefaults): Plan {
  const e = engines.find((x) => x.id === d.engine) ?? engines[0]!;
  const version = d.version.trim() || o.version(e.id);
  const image = `${e.image}:${version}`;
  return {
    items: [{ name: d.name.trim() || e.id, kind: "database", icon: e.icon, source: { image } }],
    lines: [`Runs ${e.label} ${version} (${image})`, "Memory, connections and backups are in its Settings after adding"],
  };
}

const iconFor = (name: string, image = "") => guessIcon(`${name} ${image}`);

function composePlan(text: string, d: Draft, o: PlanDefaults): Plan {
  const t = text.trim();
  if (!t) return { items: [], lines: [], error: "Paste Compose YAML or a docker run command." };
  if (/^docker\s/.test(t)) {
    const run = parseDockerRun(t);
    if (!run) return { items: [], lines: [], error: "No image found in that docker run command." };
    const name = d.name.trim() || run.name || splitImage(run.image).path.split("/").pop()!;
    const vars = Object.keys(run.env).length;
    const lines = [`Pulls ${run.image} from ${registryLabel(splitImage(run.image).registry)}`];
    if (vars) lines.push(`Carries over ${vars} variable${vars === 1 ? "" : "s"}`);
    if (run.command) lines.push(`Command “${run.command}”: set it as the start command in Settings`);
    if (run.ignored.length) lines.push(`Not carried over yet: ${run.ignored.join(", ")}`);
    return { items: [{ name, kind: "service", icon: iconFor(name, run.image), source: { image: run.image }, variables: vars ? run.env : undefined }], lines };
  }
  const c = parseCompose(t);
  if (c.error && !c.services.length) return { items: [], lines: [], error: c.error };
  const chosen = c.services.filter((s) => !d.skip.includes(s.name));
  if (!chosen.length) return { items: [], lines: [], error: "Pick at least one service." };
  if (chosen.length > o.maxCompose) return { items: [], lines: [], error: `That's ${chosen.length} services; one import adds at most ${o.maxCompose}.` };
  const names = new Set(chosen.map((s) => s.name));
  const items: StageItem[] = chosen.map((s) => {
    const db = s.image ? engines.find((e) => splitImage(s.image!).path.replace(/^library\//, "") === e.image) : undefined;
    return {
      name: s.name,
      kind: db ? "database" : "service",
      icon: db?.icon ?? iconFor(s.name, s.image),
      source: s.image ? { image: s.image } : undefined,
      variables: Object.keys(s.env).length ? s.env : undefined,
      dependsOn: s.dependsOn.filter((x) => names.has(x)),
    };
  });
  const lines: string[] = [];
  const wires = items.reduce((n, i) => n + (i.dependsOn?.length ?? 0), 0);
  if (wires) lines.push(`${wires} connection${wires === 1 ? "" : "s"} from depends_on`);
  for (const s of chosen) if (!s.image) lines.push(`${s.name} builds from ${s.build ?? "source"}: give it a repository after adding`);
  const ignored = [...new Set(chosen.flatMap((s) => s.ignored))];
  if (ignored.length) lines.push(`Not carried over yet: ${ignored.join(", ")} (full Compose import arrives in P2)`);
  if (c.error) lines.push(c.error);
  return { items, lines };
}

function volumePlan(d: Draft, o: PlanDefaults): Plan {
  const size = d.size || o.volumeSize || 5e9;
  const to = d.attachTo ? o.service?.(d.attachTo) : undefined;
  if (d.attachTo && !to) return { items: [], lines: [], error: "That service is gone." };
  if (to?.cannot) return { items: [], lines: [], error: `${to.name} can't take another volume: ${to.cannot.toLowerCase()}.` };
  const slug = to ? `${to.name.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "")}-data` : "volume";
  const name = d.name.trim() || slug;
  const gb = size / 2 ** 30;
  const lines = [`${gb >= 1 ? +gb.toFixed(2) : +(gb * 1024).toFixed(0)} ${gb >= 1 ? "GiB" : "MiB"} of persistent disk, grows later (never shrinks)`];
  lines.push(to ? `Attached to ${to.name}, mounted at the first free default path` : "On the canvas on its own: drop it onto a service to attach it");
  return { items: [{ name, kind: "volume", icon: { kind: "lucide", value: "hard-drive" }, config: { sizeBytes: size }, attachTo: d.attachTo || undefined }], lines };
}

/** What adding this type with these values would stage. */
export function plan(type: AddTypeId, d: Draft, o: PlanDefaults): Plan {
  const p = ((): Plan => {
    switch (type) {
      case "repo":
      case "git":
        return repoPlan(type, d, o);
      case "image":
        return imagePlan(d, o);
      case "database":
        return databasePlan(d, o);
      case "compose":
        return composePlan(d.text, d, o);
      case "template": {
        const t = templates.find((x) => x.id === d.template) ?? templates[0]!;
        return composePlan(t.compose, { ...d, skip: [] }, o);
      }
      case "volume":
        return volumePlan(d, o);
      case "empty":
        return { items: [{ name: d.name.trim() || "service", kind: "service", icon: { kind: "lucide", value: "box" } }], lines: ["No source yet: add a repository or an image in Settings"] };
      default:
        return { items: [], lines: [], error: "Not available yet." };
    }
  })();
  return p;
}

/** Where pasted or typed text leads, prefilled ("infer, then confirm"). */
export function fromDetected(d: Detected, raw: string): { type: AddTypeId; patch: Partial<Draft>; label: string } | null {
  switch (d.kind) {
    case "repo": {
      const github = d.host === "github.com";
      return { type: github ? "repo" : "git", patch: { repo: d.repo, branch: d.branch ?? "" }, label: `${github ? "GitHub" : "Git"} repository ${short(d.repo)}${d.branch ? ` · ${d.branch}` : ""}` };
    }
    case "image": {
      const s = splitImage(d.image);
      const engine = !s.registry && !s.digest ? engines.find((e) => s.path.replace(/^library\//, "") === e.image) : undefined;
      if (engine) return { type: "database", patch: { engine: engine.id, version: s.tag }, label: `${engine.label}${s.tag ? ` ${s.tag}` : ""} database` };
      return { type: "image", patch: { image: joinImage(s.registry, s.path, "") + (s.digest ? `@${s.digest}` : ""), tag: s.tag }, label: `Image ${d.image}` };
    }
    case "docker-run":
      return { type: "compose", patch: { text: raw.trim(), skip: [] }, label: `docker run ${d.image}` };
    case "compose": {
      const n = parseCompose(raw).services.length;
      return { type: "compose", patch: { text: raw.trim(), skip: [] }, label: `Compose file · ${n} service${n === 1 ? "" : "s"}` };
    }
    default:
      return null;
  }
}

/**
 * Typed text that is clearly a source, not a search: URLs, image refs with a
 * registry, tag or path, docker run and Compose. "redis" alone stays a search.
 */
export function strong(d: Detected, raw: string): boolean {
  if (d.kind === "image") return /[:/@]/.test(raw.trim());
  return d.kind === "repo" || d.kind === "docker-run" || d.kind === "compose";
}

/**
 * Ranks a list row for the typed words: every word must start a word of the
 * label (best) or a keyword, or at least appear inside one. No loose fuzzy
 * matches, so "redis" finds Redis first and nothing that merely contains r…e…d…i…s.
 */
export function score(search: string, label: string, keywords: string[] = []): number {
  const split = (s: string) => s.toLowerCase().split(/[\s/:._-]+/).filter(Boolean);
  const l = split(label);
  const k = keywords.flatMap(split);
  const q = split(search);
  if (!q.length) return 1;
  return Math.min(...q.map((w) => (l.some((x) => x.startsWith(w)) ? 1 : k.some((x) => x.startsWith(w)) ? 0.7 : [...l, ...k].some((x) => x.includes(w)) ? 0.3 : 0)));
}

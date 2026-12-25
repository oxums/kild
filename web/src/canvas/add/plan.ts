// The Add picker's logic, kept free of React so it is tested on its own:
// what pasted text means (infer), and what each form would stage (confirm).
import type { Icon, Resource } from "@/api/types";
import type { SvglList } from "@/panel/icons";
import type { Folder } from "@/panel/upload";
import { cleanMountPath, mountPathError } from "../attach";
import { detect, guessIcon, joinImage, parseCompose, parseDockerRun, registryLabel, splitImage, type Detected } from "../detect";
import { engines, type AddTypeId } from "./catalog";
import { sourceErrors } from "@/functions/logic";
import { bytes } from "@/lib/format";
import { staticPlan, type StaticDraft } from "@/static/plan";
import { vmPlan, type VMDraft } from "@/vm/plan";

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
  /** A volume: where that service mounts it. */
  mountPath?: string;
  /** A volume: the size group to join (an existing one's id). */
  group?: string;
  /** A volume: the size group to make first; it joins it. */
  newGroup?: { name: string; maxBytes: number };
}

export interface Plan {
  items: StageItem[];
  /** What Kild inferred and will do, one line each. */
  lines: string[];
  /** Why nothing can be staged yet. */
  error?: string;
  /** The server is still working out the plan (template previews): the card shows what it has, dimmed. */
  loading?: boolean;
}

/** Every form's values; each type reads the ones it needs. "" means "use the inferred value". */
export interface Draft {
  name: string;
  repo: string;
  branch: string;
  /** The picked repository's default branch (the repo picker), used when Branch is empty. */
  repoBranch: string;
  /** The folder to build in a monorepo; "" = the repository root. */
  rootDir: string;
  image: string;
  tag: string;
  /** Database: the quick-add template's id (postgres, redis…). */
  engine: string;
  /** Database: its version input; "" = the template's default. */
  version: string;
  /** Compose YAML or a docker run command. */
  text: string;
  /** Template: the gallery template picked; "" = browsing the gallery. */
  template: string;
  /** Template: input values by name (missing ones take their defaults). */
  values: Record<string, string>;
  /** Database: the service that gets its connection variables; "" = none, undefined = the selected service. */
  connectTo?: string;
  /** Compose: files by name for interpolation and env_file (".env" and the others it reads). */
  envFiles: Record<string, string>;
  /** Compose services left out of the import. */
  skip: string[];
  /** A volume's size in bytes; 0 = the default. */
  size: number;
  /** A volume: the service to attach it to; "" = on its own. */
  attachTo: string;
  /** A volume: where that service mounts it; "" = the first free default path. */
  mountPath: string;
  /** A volume: a size of its own, or a share of a size group (D48). */
  sizeMode: "own" | "group";
  /** A size group's id, or "new". */
  group: string;
  groupName: string;
  /** A new group's max in bytes; 0 = the default. */
  groupMax: number;
  /** A size typed that doesn't parse or is out of range (the field shows it; the plan refuses). */
  sizeProblem: string;
  /** The folder picked or dropped for the Folder type (uploaded after the deploy that creates the service). */
  folder?: Folder;
  /** A function: its runner and starter (web/src/functions/AddFunctionForm); the image is `image`. */
  fn?: {
    runner: string;
    label: string;
    preset?: string;
    public: boolean;
    needsImage: boolean;
    /** Set where the runner takes one compiled component (f/wasm): what the function starts with. */
    component?: "starter" | "upload" | "oci";
    /** upload: the picked .wasm file, and why it can't be used. */
    file?: File;
    fileError?: string;
    /** oci: the component's reference. */
    ref?: string;
  };
  /** A static site: repository or folder, and its build (web/src/static/plan.ts). */
  static?: StaticDraft;
  /** A virtual machine: its system, size and who may sign in (web/src/vm/plan.ts). */
  vm?: VMDraft;
}

export const emptyDraft = (): Draft => ({
  name: "",
  repo: "",
  branch: "",
  repoBranch: "",
  rootDir: "",
  image: "",
  tag: "",
  engine: "postgres",
  version: "",
  text: "",
  template: "",
  values: {},
  envFiles: {},
  skip: [],
  size: 0,
  attachTo: "",
  mountPath: "",
  sizeMode: "own",
  group: "",
  groupName: "",
  groupMax: 0,
  sizeProblem: "",
});

export interface PlanDefaults {
  branch: string;
  tag: string;
  /** Default version of an engine (the first one offered). */
  version(e: string): string;
  maxCompose: number;
  /** Bytes of a new volume. */
  volumeSize?: number;
  /** A service's name, why it can't take another volume (or false), its mount paths and the first free default one. */
  service?(id: string): { name: string; cannot: string | false; mounts?: string[]; freePath?: string } | undefined;
  /** A size group of the environment (D48). */
  group?(id: string): { name: string; maxBytes: number; usedBytes: number; volumes: number } | undefined;
  /** Bytes of a new size group. */
  groupMax?: number;
  /** Size group names in the environment. */
  groupNames?: string[];
  /** Names in the environment (services and volumes), so a default name doesn't clash. */
  names?: string[];
  /** The SVGL logo list icons are guessed against (null while it loads; omitted: the loaded one). */
  svgl?: SvglList | null;
}

const short = (url: string) => url.replace(/^https?:\/\//, "").replace(/\.git$/, "");

/** "/apps/web/" → "apps/web" (the repository root is ""); an error for paths that leave the repository. */
export function cleanRootDir(raw: string): { dir: string; error?: string } {
  const dir = raw.trim().replace(/\\/g, "/").replace(/\/{2,}/g, "/").replace(/^\.?\/+|\/+$/g, "");
  const parts = dir.split("/");
  if (parts.includes("..")) return { dir, error: "The root directory must be inside the repository: remove the .. from it." };
  return { dir: parts.filter((x) => x && x !== ".").join("/") };
}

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
  branch ||= d.repoBranch.trim() || o.branch;
  const root = cleanRootDir(d.rootDir);
  if (root.error) return { items: [], lines: [], error: root.error };
  const n = d.name.trim() || name;
  // No branch: the repository's default (its HEAD), resolved by the source at each build.
  const lines = [branch ? `Builds ${short(repo)} from the ${branch} branch` : `Builds ${short(repo)} from its default branch`, "Builder picked on the first build: the repo's Dockerfile, or Railpack"];
  if (root.dir) lines.splice(1, 0, `Builds from /${root.dir}`);
  if (type === "git" || !repo.includes("github.com")) lines.push("Public repositories only for now: GitLab and Gitea connections arrive in P3");
  const item: StageItem = { name: n, kind: "service", icon: guessIcon(`${n} ${repo}`, o.svgl), source: { repo, branch } };
  if (root.dir) item.config = { rootDirectory: root.dir };
  return { items: [item], lines };
}

function imagePlan(d: Draft, o: PlanDefaults): Plan {
  if (!d.image.trim()) return { items: [], lines: [], error: "Type an image, like redis or ghcr.io/acme/api." };
  const s = splitImage(d.image);
  const tag = d.tag.trim() || s.tag || o.tag;
  const image = joinImage(s.registry, s.path, tag) + (s.digest ? `@${s.digest}` : "");
  if (detect(image).kind !== "image") return { items: [], lines: [], error: "That isn't a valid image reference." };
  const n = d.name.trim() || s.path.split("/").pop()!;
  return {
    items: [{ name: n, kind: "service", icon: guessIcon(`${n} ${image}`, o.svgl), source: { image } }],
    lines: [`Pulls ${image} from ${registryLabel(s.registry)}`, "Runs the image's own command; change it in Settings after adding"],
  };
}

/** Top-level files that say what a folder is, most specific first (they pick the icon). */
const MARKERS: [RegExp, string][] = [
  [/^next\.config\./, "next"],
  [/^bun\.lockb?$/, "bun"],
  [/^deno\.jsonc?$/, "deno"],
  [/^Cargo\.toml$/, "rust"],
  [/^go\.mod$/, "go"],
  [/^(pyproject\.toml|requirements\.txt)$/, "python"],
  [/^Gemfile$/, "ruby"],
  [/^composer\.json$/, "php"],
  [/^package\.json$/, "node"],
];

function folderPlan(d: Draft, o: PlanDefaults): Plan {
  const f = d.folder;
  if (!f) return { items: [], lines: [], error: "Choose or drop a folder." };
  const top = new Set(f.files.filter((x) => !x.path.includes("/")).map((x) => x.path));
  const marker = MARKERS.find(([re]) => [...top].some((n) => re.test(n)))?.[1] ?? "";
  const n = d.name.trim() || f.name;
  const lines = [`Uploads ${f.name} when you deploy, leaving out what .gitignore and .kildignore do`];
  lines.push(top.has("Dockerfile") ? "Builds with the folder's Dockerfile" : "Builder picked on the first build: Railpack reads the folder");
  return { items: [{ name: n, kind: "service", icon: guessIcon(marker ? `${marker} ${n}` : n, o.svgl) }], lines };
}

const iconFor = (name: string, image: string | undefined, o: PlanDefaults) => guessIcon(`${name} ${image ?? ""}`, o.svgl);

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
    return { items: [{ name, kind: "service", icon: iconFor(name, run.image, o), source: { image: run.image }, variables: vars ? run.env : undefined }], lines };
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
      icon: db?.icon ?? iconFor(s.name, s.image, o),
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
  if (d.sizeProblem) return { items: [], lines: [], error: d.sizeProblem };
  const slug = to ? `${to.name.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "")}-data` : "volume";
  const name = d.name.trim() || freeName(slug, o.names ?? []);
  const lines: string[] = [];
  const item: StageItem = { name, kind: "volume", icon: { kind: "lucide", value: "hard-drive" } };
  if (d.sizeMode === "group") {
    if (d.group === "new") {
      const g = d.groupName.trim();
      if (!g) return { items: [], lines: [], error: "Name the new size group, e.g. media." };
      if (o.groupNames?.some((n) => n.toLowerCase() === g.toLowerCase())) return { items: [], lines: [], error: `There's already a size group called “${g}”: pick it in the list, or name this one differently.` };
      const max = d.groupMax || o.groupMax || 50 * 2 ** 30;
      item.newGroup = { name: g, maxBytes: max };
      lines.push(`A new size group “${g}” of ${gib(max)}; this volume and any that join it share that`);
    } else {
      const g = d.group ? o.group?.(d.group) : undefined;
      if (!g) return { items: [], lines: [], error: "Pick a size group, or make a new one." };
      item.group = d.group;
      lines.push(
        g.volumes
          ? `Shares ${g.name}'s ${gib(g.maxBytes)} with ${g.volumes === 1 ? "1 other volume" : `${g.volumes} other volumes`} (${gib(g.usedBytes)} used)`
          : `The first volume in ${g.name}: up to ${gib(g.maxBytes)}, shared with any that join later`,
      );
    }
  } else {
    item.config = { sizeBytes: size };
    lines.push(`${gib(size)} of persistent disk, grows later (never shrinks)`);
  }
  if (to) {
    const path = cleanMountPath(d.mountPath || to.freePath || "/data");
    const bad = mountPathError(path, to.mounts ?? [], to.name);
    if (bad) return { items: [], lines: [], error: `${bad}.` };
    item.attachTo = d.attachTo;
    item.mountPath = path;
    lines.push(`Attached to ${to.name}, mounted at ${path}`);
  } else lines.push("On the canvas on its own: drop it onto a service to attach it");
  return { items: [item], lines };
}

/** `base`, else base-2, base-3… not in `taken` (case-insensitive). */
export function freeName(base: string, taken: readonly string[]) {
  const t = new Set(taken.map((n) => n.toLowerCase()));
  if (!t.has(base)) return base;
  for (let i = 2; ; i++) if (!t.has(`${base}-${i}`)) return `${base}-${i}`;
}

/** 5 GiB, 1.5 GiB, 512 MiB. */
const gib = (n: number) => {
  const g = n / 2 ** 30;
  return g >= 1 ? `${+g.toFixed(2)} GiB` : `${+(g * 1024).toFixed(0)} MiB`;
};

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
        // The server renders the quick-add template (canvas/add uses templates/picker).
        return { items: [], lines: [], error: "Pick a database.", loading: true };
      case "compose":
        return composePlan(d.text, d, o);
      case "template":
        return { items: [], lines: [], error: "Pick a template from the gallery." };
      case "volume":
        return volumePlan(d, o);
      case "folder":
        return folderPlan(d, o);
      case "empty":
        return { items: [{ name: d.name.trim() || "service", kind: "service", icon: { kind: "lucide", value: "box" } }], lines: ["No source yet: add a repository or an image in Settings"] };
      case "vm":
        return vmPlan(d, o);
      case "static":
        return staticPlan(d, o);
      case "function":
        return functionPlan(d);
      default:
        return { items: [], lines: [], error: "Not available yet." };
    }
  })();
  return p;
}

/** A function is created and deployed at once (POST /v1/environments/{id}/functions), not staged. */
function functionPlan(d: Draft): Plan {
  const f = d.fn;
  if (!f?.runner) return { items: [], lines: [], error: "Pick a runner. None listed? Set one up in Settings › Components (f/deno is the default; f/wasm runs WebAssembly)." };
  if (f.needsImage && !d.image.trim()) return { items: [], lines: [], error: "Write the image to run, e.g. ghcr.io/you/hello:1 (it serves HTTP on $PORT)." };
  const error = f.component === "upload" ? (f.fileError ? `${f.file?.name ?? "The file"} can't run here: pick another one.` : f.file ? undefined : "Pick the .wasm component to run, or begin with the starter.") : f.component === "oci" ? sourceErrors({ kind: "oci", ref: f.ref }).ref : undefined;
  if (error) return { items: [], lines: [], error };
  const start =
    f.component === "upload"
      ? `Uploads ${f.file!.name} (${bytes(f.file!.size, 1)}) and runs it`
      : f.component === "oci"
        ? `Pulls ${f.ref!.trim()} at every deploy and runs it`
        : f.component
          ? "Starts from a ready-made component that answers JSON"
          : f.needsImage
            ? `Runs ${d.image.trim()} on ${f.label}`
            : `Starts from a ${f.preset ? `${f.preset} ` : ""}starter that answers HTTP, a schedule and a queue`;
  const lines = [start, `Created and deployed at once on ${f.label}; ${f.component ? "replace the component" : "edit it"} in its Code tab`];
  if (f.public) lines.push("Anyone can call it at /fn/<id>/");
  return { items: [{ name: d.name.trim() || "function", kind: "function", icon: { kind: "lucide", value: "square-function" } }], lines };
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

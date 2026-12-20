// The Add picker's "Static site" plan (canvas/add/plan.ts calls it): from a
// repository, with the build Kild detected (editable), or from a folder that
// uploads right after the deploy that creates the site. Pure, tested.
import type { Icon } from "@/api/types";
import { detect, guessIcon } from "@/canvas/detect";
import type { Draft, Plan, PlanDefaults } from "@/canvas/add/plan";
import { bytes } from "@/lib/format";
import type { Detected } from "./api";
import { filesLabel, suggestRoot } from "./logic";

export interface StaticDraft {
  mode: "repo" | "folder";
  /** undefined: the detected value; "" on purpose: none (build command, install command). */
  buildCommand?: string;
  outputDirectory?: string;
  installCommand?: string;
  /** The last detection for this repository, so the plan follows it. */
  detected?: Detected;
}

export const staticDraftOf = (d: Draft): StaticDraft => d.static ?? { mode: "repo" };

/** The values the site is created with: what was typed, else what was detected. */
export function buildOf(s: StaticDraft) {
  return {
    buildCommand: (s.buildCommand ?? s.detected?.buildCommand ?? "").trim(),
    outputDirectory: (s.outputDirectory ?? s.detected?.outputDirectory ?? "dist").trim(),
    installCommand: (s.installCommand ?? s.detected?.installCommand ?? "").trim(),
  };
}

/** A folder inside the repository ("." for its root), or why not. */
export function dirError(name: string, v: string): string | undefined {
  const p = v.trim().replace(/\\/g, "/");
  if (/["'`$*?[\]{};&|<>]/.test(p)) return `${name} has a character a folder name can't have here: write it like dist or apps/web/dist.`;
  if (p.split("/").includes("..")) return `${name} must be inside the repository: remove the .. from it.`;
  return undefined;
}

const short = (url: string) => url.replace(/^https?:\/\//, "").replace(/\.git$/, "");
const generated = [{ kind: "generated" }];
const globe: Icon = { kind: "lucide", value: "globe" };

export function staticPlan(d: Draft, o: PlanDefaults): Plan {
  const s = staticDraftOf(d);
  return s.mode === "folder" ? folderPlan(d) : repoPlan(d, s, o);
}

function repoPlan(d: Draft, s: StaticDraft, o: PlanDefaults): Plan {
  const raw = d.repo.trim();
  if (!raw) return { items: [], lines: [], error: "Paste a repository URL or type owner/name, or switch to Folder." };
  const found = detect(/^[\w.-]+\/[\w.-]+$/.test(raw) ? `github.com/${raw}` : raw);
  if (found.kind !== "repo") return { items: [], lines: [], error: "That isn't a repository URL: paste one like github.com/acme/site." };
  const branch = d.branch.trim() || found.branch || d.repoBranch.trim() || o.branch;
  const root = d.rootDir.trim().replace(/\\/g, "/").replace(/^\.?\/+|\/+$/g, "");
  const b = buildOf(s);
  const bad = dirError("The root directory", root) ?? dirError("The output directory", b.outputDirectory);
  if (bad) return { items: [], lines: [], error: bad };
  if (/[\r\n]/.test(b.buildCommand + b.installCommand)) return { items: [], lines: [], error: "Write the build on one line: join steps with &&, or put them in a package.json script." };
  const name = d.name.trim() || found.name;
  // Empty is the server's default, dist (static.Config.Output); "." is the root.
  const out = b.outputDirectory || "dist";
  const config: Record<string, unknown> = { outputDirectory: out, domains: generated };
  if (b.buildCommand) config.buildCommand = b.buildCommand;
  if (b.installCommand) config.installCommand = b.installCommand;
  if (root) config.rootDirectory = root;
  const from = branch ? `the ${branch} branch` : "its default branch";
  const lines = [
    b.buildCommand ? `Builds ${short(found.repo)} from ${from} with ${b.buildCommand}` : `No build: serves the repository's files from ${from} as they are`,
    `Serves ${out === "." ? (root ? `${root}/` : "the repository's root") : `${root ? `${root}/` : ""}${out}/`} with a generated address; pushes deploy it again`,
  ];
  const fw = s.detected?.framework;
  const icon = fw ? guessIcon(`${fw} ${name}`, o.svgl) : globe;
  return { items: [{ name, kind: "static", icon: icon.kind === "lucide" && icon.value === "box" ? globe : icon, source: { repo: found.repo, branch }, config }], lines };
}

function folderPlan(d: Draft): Plan {
  const f = d.folder;
  if (!f) return { items: [], lines: [], error: "Choose or drop the folder your build writes (dist, build, out)." };
  if (!f.files.length) return { items: [], lines: [], error: `${f.name} has no files to serve. Pick the folder with index.html in it.` };
  const paths = f.files.map((x) => x.path);
  const sub = suggestRoot(paths);
  const size = f.files.reduce((n, x) => n + x.file.size, 0);
  const lines = [`Uploads ${f.name} (${filesLabel(f.files.length)}, ${bytes(size, 1)}) right after you deploy; only files the server lacks are sent`];
  if (sub) lines.push(`Serves its ${sub} folder: that is where the index.html is`);
  else if (!paths.includes("index.html")) lines.push(`${f.name} has no index.html at its top, so its address shows the not-found page until you add one (or a _redirects rule)`);
  lines.push("Gets a generated address; drop a new folder on its Deployments tab to update it");
  return { items: [{ name: d.name.trim() || f.name, kind: "static", icon: globe, config: { domains: generated } }], lines };
}

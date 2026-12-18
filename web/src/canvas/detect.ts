// Recognises what the user pasted into the Add box (deploy from anything):
// a Git repository, a container image, a `docker run` command or Compose YAML.
// Also the small parsers behind the Add forms: image references, docker run and Compose.
import type { Icon, Resource } from "@/api/types";
import { svglList, type SvglList } from "@/panel/icons";

export type Detected =
  | { kind: "repo"; repo: string; branch?: string; name: string; host: string }
  | { kind: "image"; image: string; name: string }
  | { kind: "docker-run"; image: string; name: string; run: DockerRun }
  | { kind: "compose" }
  | { kind: "unknown" }
  | { kind: "empty" };

const repoRe = /^(?:https?:\/\/)?(?:www\.)?(github\.com|gitlab\.com|bitbucket\.org|codeberg\.org)[/:]([\w.-]+)\/([\w.-]+?)(?:\.git)?(?:\/tree\/([\w./-]+))?\/?$/i;
const sshRe = /^git@([\w.-]+):([\w.-]+)\/([\w.-]+?)(?:\.git)?$/i;
// Any other host: a URL ending in .git (Gitea, Forgejo, self-hosted GitLab, cgit…). Groups may nest (gitlab.com/a/b/c.git).
const gitUrlRe = /^(?:https?|ssh|git):\/\/(?:[\w.-]+@)?([\w.-]+(?::\d+)?)\/((?:[\w.-]+\/)*?)([\w.-]+?)\.git\/?$/i;
// [registry/]name[:tag][@digest]
const imageRe = /^(?:[a-z0-9.-]+(?::\d+)?\/)?[a-z0-9]+(?:[._-][a-z0-9]+)*(?:\/[a-z0-9]+(?:[._-][a-z0-9]+)*)*(?::[\w][\w.-]{0,127})?(?:@sha256:[a-f0-9]{64})?$/;

function imageName(image: string) {
  const last = image.split("@")[0]!.split("/").pop()!;
  return last.split(":")[0]!;
}

export function detect(raw: string): Detected {
  const s = raw.trim();
  if (!s) return { kind: "empty" };
  if (/^\s*(version:|services:)/m.test(s) && s.includes("\n")) return { kind: "compose" };
  if (/^docker\s+(container\s+)?run\b/.test(s)) {
    const run = parseDockerRun(s);
    return run ? { kind: "docker-run", image: run.image, name: run.name ?? imageName(run.image), run } : { kind: "unknown" };
  }
  let m = repoRe.exec(s);
  if (m) return { kind: "repo", host: m[1]!.toLowerCase(), repo: `https://${m[1]!.toLowerCase()}/${m[2]}/${m[3]}`, branch: m[4], name: m[3]! };
  m = sshRe.exec(s);
  if (m) return { kind: "repo", host: m[1]!.toLowerCase(), repo: `https://${m[1]!.toLowerCase()}/${m[2]}/${m[3]}`, name: m[3]! };
  m = gitUrlRe.exec(s);
  if (m) return { kind: "repo", host: m[1]!.toLowerCase(), repo: s.replace(/\/$/, ""), name: m[3]! };
  // "owner/name" without a host reads as a Docker Hub image; paste the full URL for a repository.
  if (imageRe.test(s)) return { kind: "image", image: s, name: imageName(s) };
  return { kind: "unknown" };
}

const REGISTRY_WORDS = new Set(["docker", "github", "gitlab", "ghcr", "quay", "library", "registry", "latest", "com", "www"]);

/** A starting icon from the image or repository name (Redis, Postgres, Next.js…). */
export function guessIcon(text: string, list: SvglList | null = svglList()): Icon {
  const t = text.toLowerCase();
  // SVGL slugs or their aliases (checked against the pack in panel/icons.test.ts).
  const known: [RegExp, string][] = [
    [/redis|valkey|keydb/, "redis"],
    [/postgres|pg(?:vector)?\b|timescale/, "postgresql"],
    [/mysql/, "mysql"],
    [/mariadb/, "mariadb"],
    [/mongo/, "mongodb"],
    [/couchdb/, "couchdb"],
    [/dragonfly/, "dragonfly"],
    [/scylla/, "scylladb"],
    [/qdrant/, "qdrant"],
    [/\bnext(?:js)?\b/, "nextjs"],
    [/nginx/, "nginx"],
    [/\bnode\b|express/, "nodejs"],
    [/python|django|flask|fastapi/, "python"],
    [/\bgo\b|golang/, "golang"],
    [/\brust\b/, "rust"],
    [/\bbun\b|oven\/bun/, "bun"],
    [/deno/, "deno"],
  ];
  for (const [re, v] of known) if (re.test(t)) return { kind: "svgl", value: v };
  // Any other SVGL logo whose slug or title is a word of the name ("ghcr.io/supabase/studio" → supabase).
  if (list) {
    // Last word first (the image's own name before its registry); registry words never count.
    const parts = t.split(/[^a-z0-9]+/).filter((w) => w.length > 2 && !REGISTRY_WORDS.has(w)).reverse();
    const slug = parts.find((w) => list.bySlug.has(w));
    const hit = slug ? list.bySlug.get(slug) : list.logos.find((l) => parts.includes(l.title.toLowerCase().replace(/[^a-z0-9]/g, "")));
    if (hit) return { kind: "svgl", value: hit.slug };
  }
  return { kind: "lucide", value: "box" };
}

export function sourceOf(d: Detected): Resource["source"] | undefined {
  if (d.kind === "repo") return { repo: d.repo, branch: d.branch };
  if (d.kind === "image" || d.kind === "docker-run") return { image: d.image };
  return undefined;
}

// ---- image references ----

/** `[registry/]path[:tag][@digest]`; registry is "" for Docker Hub. */
export function splitImage(ref: string): { registry: string; path: string; tag: string; digest: string } {
  const [rest, digest = ""] = ref.trim().split("@") as [string, string?];
  const slash = rest.indexOf("/");
  const first = slash < 0 ? "" : rest.slice(0, slash);
  // The first part is a registry only when it looks like a host (has a dot or port, or is localhost), like Docker does.
  const registry = /[.:]/.test(first) || first === "localhost" ? first : "";
  const named = registry ? rest.slice(slash + 1) : rest;
  const colon = named.lastIndexOf(":");
  return colon < 0 ? { registry, path: named, tag: "", digest } : { registry, path: named.slice(0, colon), tag: named.slice(colon + 1), digest };
}

export function joinImage(registry: string, path: string, tag: string): string {
  const r = registry.trim().replace(/^https?:\/\//, "").replace(/\/+$/, "");
  return `${r && r !== "docker.io" ? `${r}/` : ""}${path.trim()}${tag.trim() ? `:${tag.trim()}` : ""}`;
}

export function registryLabel(registry: string): string {
  const r = registry.toLowerCase();
  if (!r || r === "docker.io" || r === "index.docker.io" || r === "registry-1.docker.io") return "Docker Hub";
  if (r === "ghcr.io") return "GitHub Container Registry";
  if (r === "quay.io") return "Quay";
  if (r === "registry.gitlab.com") return "GitLab Container Registry";
  if (r.endsWith(".pkg.dev") || r === "gcr.io" || r.endsWith(".gcr.io")) return "Google Artifact Registry";
  if (r.includes(".ecr.")) return "Amazon ECR";
  return r;
}

// ---- docker run ----

export interface DockerRun {
  image: string;
  name?: string;
  env: Record<string, string>;
  /** Flags Kild doesn't carry over (ports, mounts…), as typed. */
  ignored: string[];
  /** The command after the image. */
  command: string;
}

/** Shell-like words: quotes and backslash-newline continuations, no expansion. */
function words(s: string): string[] {
  const flat = s.replace(/\\\r?\n/g, " ");
  return [...flat.matchAll(/(?:"(?:\\.|[^"\\])*"|'[^']*'|\\.|[^\s"'\\])+/g)].map((m) =>
    m[0].replace(/"((?:\\.|[^"\\])*)"|'([^']*)'|\\(.)/g, (_, d?: string, q?: string, e?: string) => (d !== undefined ? d.replace(/\\(.)/g, "$1") : (q ?? e ?? ""))),
  );
}

const runValueFlags = new Set(["-p", "-e", "-v", "--name", "--env", "--publish", "--volume", "-w", "--workdir", "--network", "--net", "--restart", "-u", "--user", "--entrypoint", "-l", "--label", "--env-file", "-m", "--memory", "--cpus", "-h", "--hostname", "--mount", "--platform", "--add-host", "--dns", "--device", "--log-driver", "--log-opt", "--health-cmd", "--ulimit", "--shm-size", "--pull", "--cap-add", "--cap-drop", "--expose", "--gpus"]);
const runKeptFlags = new Set(["-d", "--detach", "--rm", "-i", "-t", "-it", "-ti", "--interactive", "--tty", "--init"]);

export function parseDockerRun(cmd: string): DockerRun | null {
  const w = words(cmd.trim());
  let i = w[1] === "container" ? 3 : 2;
  if (w[0] !== "docker" || w[i - 1] !== "run") return null;
  const r: DockerRun = { image: "", env: {}, ignored: [], command: "" };
  for (; i < w.length; i++) {
    const tok = w[i]!;
    if (!tok.startsWith("-")) {
      r.image = tok;
      r.command = w.slice(i + 1).join(" ");
      return r;
    }
    const eq = tok.indexOf("=");
    const flag = tok.startsWith("--") && eq > 0 ? tok.slice(0, eq) : tok;
    const inline = tok.startsWith("--") && eq > 0 ? tok.slice(eq + 1) : undefined;
    const value = runValueFlags.has(flag) ? (inline ?? w[++i] ?? "") : inline;
    if (flag === "--name") r.name = value;
    else if (flag === "-e" || flag === "--env") {
      const k = value!.split("=")[0]!;
      // `-e KEY` alone passes the caller's value through; there is none here.
      if (k && value!.includes("=")) r.env[k] = value!.slice(k.length + 1);
      else if (k) r.ignored.push(`${flag} ${value}`);
    } else if (!runKeptFlags.has(flag)) r.ignored.push(value !== undefined && inline === undefined ? `${flag} ${value}` : tok);
  }
  return r.image ? r : null;
}

// ---- Compose ----

export interface ComposeService {
  name: string;
  image?: string;
  /** Has a build section (a context path or block). */
  build?: string;
  env: Record<string, string>;
  dependsOn: string[];
  /** Keys Kild doesn't carry over yet (ports, volumes…). */
  ignored: string[];
}

const unquote = (v: string) => v.trim().replace(/^(["'])(.*)\1$/, "$2");
const indentOf = (l: string) => l.length - l.trimStart().length;
const flowList = (v: string) =>
  v
    .replace(/^\[|\]$/g, "")
    .split(",")
    .map(unquote)
    .filter(Boolean);

/**
 * Reads the services of a Compose file: image, build, environment and depends_on.
 * shortcut: line-based reader for block-style Compose (no anchors, merge keys or
 * multi-line strings); swap in a YAML parser with the full Compose import (P2, catalogue 14).
 */
export function parseCompose(text: string): { services: ComposeService[]; error?: string } {
  const lines = text
    .replace(/\t/g, "  ")
    .split(/\r?\n/)
    .map((l) => l.replace(/\s+#.*$/, "").replace(/^\s*#.*$/, ""))
    .filter((l) => l.trim() && l.trim() !== "---");
  const top = lines.findIndex((l) => /^services:\s*$/.test(l));
  if (top < 0) return { services: [], error: "No services: section found." };
  const services: ComposeService[] = [];
  let svcIndent = -1;
  let propIndent = -1;
  let cur: ComposeService | null = null;
  let block: "env" | "deps" | "skip" | null = null;
  let blockIndent = -1;
  for (const line of lines.slice(top + 1)) {
    const ind = indentOf(line);
    const t = line.trim();
    if (ind === 0) break; // the next top-level key (volumes:, networks:…)
    if (svcIndent < 0) svcIndent = ind;
    if (ind === svcIndent) {
      const m = /^([\w.-]+):\s*$/.exec(t);
      if (!m) return { services, error: `Couldn't read “${t}”.` };
      cur = { name: m[1]!, env: {}, dependsOn: [], ignored: [] };
      services.push(cur);
      propIndent = -1;
      block = null;
      continue;
    }
    if (!cur || ind < svcIndent) continue;
    if (propIndent < 0) propIndent = ind;
    if (ind === propIndent) {
      const m = /^([\w.-]+):\s*(.*)$/.exec(t);
      if (!m) continue;
      const [, key, raw] = m as unknown as [string, string, string];
      const v = raw.trim();
      block = null;
      if (key === "image") cur.image = unquote(v);
      else if (key === "build") cur.build = v ? unquote(v) : ".";
      else if (key === "environment") {
        if (v.startsWith("[")) for (const e of flowList(v)) addEnv(cur, e);
        else block = "env";
      } else if (key === "depends_on") {
        if (v.startsWith("[")) cur.dependsOn.push(...flowList(v));
        else block = "deps";
      } else if (key !== "container_name" && key !== "restart") {
        cur.ignored.push(key);
        block = "skip";
      }
      if (key === "build" && !v) block = "skip";
      blockIndent = -1;
      continue;
    }
    // Deeper lines belong to the open block.
    if (blockIndent < 0) blockIndent = ind;
    if (block === "env") {
      if (t.startsWith("- ")) addEnv(cur, unquote(t.slice(2)));
      else {
        const m = /^([\w.-]+):\s*(.*)$/.exec(t);
        if (m) cur.env[m[1]!] = unquote(m[2]!);
      }
    } else if (block === "deps" && ind === blockIndent) {
      // Short form "- db", or the long form's keys "db:".
      const name = t.startsWith("- ") ? unquote(t.slice(2)) : /^([\w.-]+):/.exec(t)?.[1];
      if (name) cur.dependsOn.push(name);
    }
  }
  if (!services.length) return { services, error: "The services: section is empty." };
  const names = new Set(services.map((s) => s.name));
  for (const s of services) s.dependsOn = [...new Set(s.dependsOn)].filter((d) => names.has(d) && d !== s.name);
  return { services };
}

function addEnv(s: ComposeService, e: string) {
  const i = e.indexOf("=");
  if (i > 0) s.env[e.slice(0, i)] = e.slice(i + 1);
}

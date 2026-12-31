// Pure helpers for the cache screens (tested in logic.test.ts).
import { stateLabel } from "@/ui/status";
import type { CacheProjectUsage, ImagePruneProgress, MirrorStats, NodeImage, ToolCacheToken, ToolCacheView, ToolSetup, UpdateState, UpdateStatus } from "./types";

export type HitTone = "good" | "fair" | "poor" | "none";

/** Green at or above `good` percent, amber below, red under a third of it; "none" with no builds. */
export function hitTone(rate: number, builds: number, good: number): HitTone {
  if (!builds) return "none";
  const pct = rate * 100;
  return pct >= good ? "good" : pct >= good / 3 ? "fair" : "poor";
}

export const hitColor: Record<HitTone, string> = { good: "bg-live", fair: "bg-warning", poor: "bg-crashed", none: "bg-old" };

/** Who holds an image: ["In use", " by sandbox scratch"], ["Kept", " for api (sleeping)"], ["Unused", ""]. */
export function imageUse(im: NodeImage): [word: "In use" | "Kept" | "Unused", who: string] {
  const boxes = im.sandboxes ?? [];
  const by = boxes.length ? ` by ${boxes.length === 1 ? "sandbox" : "sandboxes"} ${boxes.map((x) => x.name || x.id).join(", ")}` : "";
  const needed = im.neededBy ?? [];
  const who = needed.length ? ` for ${needed.map((x) => `${x.name} (${stateLabel(x.state).replace(/…$/, "").toLowerCase()})`).join(", ")}` : "";
  return [im.inUse ? "In use" : needed.length ? "Kept" : "Unused", who + by];
}

/** A running prune's whole percent: by bytes, by images when no size is known. Holds 99 until it is done (a bar that sits at 100% looks stuck). */
export function prunePct(p: Pick<ImagePruneProgress, "done" | "total" | "doneBytes" | "totalBytes">): number {
  const f = p.totalBytes > 0 ? p.doneBytes / p.totalBytes : p.total > 0 ? p.done / p.total : 0;
  return Math.max(0, Math.min(99, Math.floor(f * 100)));
}

/** Share of mirror requests answered without fetching content upstream. */
export function mirrorHitRate(s: MirrorStats): number {
  const served = s.hits + s.revalidations + s.stale;
  const total = served + s.misses;
  return total ? served / total : 0;
}

/** sha256:abcdef… → abcdef12 (the 12-character form `docker images` shows). */
export const shortDigest = (d?: string) => (d ? d.replace(/^sha256:/, "").slice(0, 12) : "");

export const UPDATE_LABEL: Record<Exclude<UpdateStatus, "">, string> = {
  "up-to-date": "Up to date",
  available: "Update available",
  staged: "Staged",
  deploying: "Deploying",
  soaking: "Watching",
  "rolled-back": "Rolled back",
  failed: "Failed",
  skipped: "Skipped",
  error: "Check failed",
};

export type Tone = "live" | "building" | "crashed" | "idle" | "accent";
export const toneBg: Record<Tone, string> = { live: "bg-live", building: "bg-building", crashed: "bg-crashed", idle: "bg-old", accent: "bg-accent" };
export function updateTone(s: UpdateStatus): Tone {
  switch (s) {
    case "available":
    case "staged":
      return "accent";
    case "deploying":
    case "soaking":
      return "building";
    case "rolled-back":
    case "failed":
    case "error":
      return "crashed";
    case "up-to-date":
      return "live";
    default:
      return "idle";
  }
}

/** Following a deploy: the screen polls while true. */
export const updateBusy = (u: Pick<UpdateState, "status">) => u.status === "deploying" || u.status === "soaking";

/** Why Apply is unavailable, or false. */
export function cannotApply(u: UpdateState): string | false {
  if (updateBusy(u)) return "An update is already rolling out";
  if (!u.latest) return "Not checked yet: check for an update first";
  if (u.latest === u.current) return "Already running the newest image";
  return false;
}

/** Projects with the largest first; a project's services the same way. */
export function sortUsage(ps: CacheProjectUsage[]): CacheProjectUsage[] {
  return [...ps].sort((a, b) => b.bytes - a.bytes || a.name.localeCompare(b.name)).map((p) => ({ ...p, services: [...(p.services ?? [])].sort((a, b) => b.bytes - a.bytes || a.name.localeCompare(b.name)) }));
}

/** Percent of the project's cap used (0 when uncapped), clamped 0..100. */
export const capPct = (p: Pick<CacheProjectUsage, "bytes" | "maxBytes">) => (p.maxBytes > 0 ? Math.min(100, (p.bytes / p.maxBytes) * 100) : 0);

// ---- tool caches ----

export type ToolShell = "sh" | "fish" | "powershell" | "cmd";

/** The shell a person on this machine most likely uses (Windows: PowerShell). */
export function defaultShell(platform: string = typeof navigator === "undefined" ? "" : navigator.platform): ToolShell {
  return /^win/i.test(platform) ? "powershell" : "sh";
}

/** One variable for a shell, quoted the way `kild cache env` quotes it. */
export function shellLine(shell: ToolShell, k: string, v: string): string {
  switch (shell) {
    case "powershell":
      return `$env:${k} = '${v.replaceAll("'", "''")}'`;
    case "fish":
      return `set -gx ${k} '${v.replaceAll("'", "\\'")}'`;
    case "cmd":
      return `set "${k}=${v}"`;
    default:
      return `export ${k}='${v.replaceAll("'", "'\\''")}'`;
  }
}

/** A setup as `kild cache env <tool>` prints it: a comment, the variables (sorted), then each file. */
export function renderSetup(st: ToolSetup, tok: Pick<ToolCacheToken, "read" | "write" | "expiresAt">, shell: ToolShell, projectId: string): string {
  const c = shell === "cmd" ? "REM" : "#";
  const until = new Date(tok.expiresAt).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
  const out = [`${c} ${st.name} cache of project ${projectId}: reads ${(tok.read ?? []).join(" then ")}, writes ${tok.write || "nothing"}, until ${until}`];
  const vars = st.vars ?? {};
  const keys = Object.keys(vars).sort();
  for (const k of keys) out.push(shellLine(shell, k, vars[k]!));
  const files = st.files ?? [];
  for (const f of files) {
    out.push(keys.length || files.length > 1 ? `${c} --- ${f.path} ---` : `${c} goes in ${f.path}`);
    out.push(f.content.replace(/\n$/, ""));
  }
  return `${out.join("\n")}\n`;
}

/** Lookups (hits + misses) and the hit tooltip of a tool's cache. */
export function toolHits(t: Pick<ToolCacheView, "hits" | "misses" | "savesTime" | "savedMs" | "name">): { lookups: number; title: string } {
  const lookups = t.hits + t.misses;
  if (!lookups) return { lookups, title: `${t.name} has not asked the cache yet` };
  const saved = t.savesTime && t.savedMs ? `, saving about ${Math.round(t.savedMs / 60_000)} min of task time` : "";
  return { lookups, title: `${t.hits} of ${lookups} lookups came from the cache${saved}` };
}

/** The tools a project uses, and the others, each in the server's order so that nothing jumps about. */
export function splitTools<T extends Pick<ToolCacheView, "bytes" | "hits" | "misses" | "lastUsedMs">>(tools: T[]): { used: T[]; rest: T[] } {
  const uses = (t: T) => !!(t.bytes || t.hits || t.misses || t.lastUsedMs);
  return { used: tools.filter(uses), rest: tools.filter((t) => !uses(t)) };
}

/** `kild cache run npm -- npm ci` for one project, wherever it runs. */
export const runCommand = (command: string, projectId: string) => command.replace(" -- ", ` --project ${projectId} -- `);

/** Whether the quota turned an upload away recently (`withinMs`). */
export const quotaRecent = (t: Pick<ToolCacheView, "quotaHitAt">, now: number, withinMs: number) => !!t.quotaHitAt && now - t.quotaHitAt < withinMs;

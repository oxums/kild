// The repo picker's logic, free of React so it is tested on its own: what the
// typed text means, order, filter, keyboard moves and labels.
import type { GitHubApp, GitHubRepo } from "./types";

/**
 * What the Repository field's text means for the picker: a GitHub URL selects
 * that repository and shows the whole list; owner/name filters and selects an
 * exact match; anything else just filters.
 */
export function pickerQuery(text: string): { filter: string; selected?: string } {
  const t = text.trim();
  const url = /^(?:https?:\/\/)?(?:www\.)?github\.com[/:]([\w.-]+)\/([\w.-]+?)(?:\.git)?(?:\/tree\/[\w./-]+)?\/?$/i.exec(t);
  if (url) return { filter: "", selected: `${url[1]}/${url[2]}`.toLowerCase() };
  if (/^[\w.-]+\/[\w.-]+$/.test(t)) return { filter: t, selected: t.toLowerCase() };
  return { filter: t };
}

/** Yours first (when asked), then most recently pushed, then by name. */
export function sortRepos(repos: readonly GitHubRepo[], yoursFirst: boolean): GitHubRepo[] {
  return [...repos].sort(
    (a, b) => (yoursFirst ? Number(b.yours) - Number(a.yours) : 0) || (Date.parse(b.pushedAt) || 0) - (Date.parse(a.pushedAt) || 0) || a.fullName.localeCompare(b.fullName),
  );
}

/**
 * Every typed word must appear in owner/name or the description. An exact
 * name ranks first, then rows whose name starts with a word, then owner/name matches, then
 * description-only ones; the given order breaks ties.
 */
export function filterRepos(repos: readonly GitHubRepo[], filter: string): GitHubRepo[] {
  const words = filter.toLowerCase().split(/\s+/).filter(Boolean);
  if (!words.length) return [...repos];
  const scored: { r: GitHubRepo; s: number; i: number }[] = [];
  repos.forEach((r, i) => {
    const name = r.name.toLowerCase();
    const full = r.fullName.toLowerCase();
    const desc = r.description.toLowerCase();
    // A name typed in full ranks first ("shop" puts acme/shop above shop-go).
    let s = words.length === 1 && (name === words[0] || full === words[0]) ? 4 : 3;
    for (const w of words) {
      if (name.startsWith(w) || full.startsWith(w)) continue;
      if (full.includes(w)) s = Math.min(s, 2);
      else if (desc.includes(w)) s = Math.min(s, 1);
      else return;
    }
    scored.push({ r, s, i });
  });
  return scored.sort((a, b) => b.s - a.s || a.i - b.i).map((x) => x.r);
}

/** The next active row for a key, or undefined when the key isn't a list key. -1 means none. */
export function moveActive(key: string, active: number, count: number, page: number): number | undefined {
  if (!count) return key === "ArrowDown" || key === "ArrowUp" ? -1 : undefined;
  switch (key) {
    case "ArrowDown":
      return active < 0 ? 0 : (active + 1) % count;
    case "ArrowUp":
      return active < 0 ? count - 1 : (active - 1 + count) % count;
    case "PageDown":
      return Math.min(count - 1, Math.max(0, active) + page);
    case "PageUp":
      return Math.max(0, active - page);
    case "Home":
      return 0;
    case "End":
      return count - 1;
    default:
      return undefined;
  }
}

/** The text the Repository field gets for a picked repository. */
export function repoRef(r: GitHubRepo): string {
  const host = r.webUrl ? r.webUrl.replace(/^https?:\/\//, "").split("/")[0] : "github.com";
  return `${host}/${r.fullName}`;
}

/** "just now", "5m ago", "3h ago", "2d ago", "4mo ago", "2y ago". */
export function since(iso: string, now = Date.now()): string {
  const t = Date.parse(iso);
  if (!Number.isFinite(t)) return "";
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.round(s / 60)}m ago`;
  if (s < 86400) return `${Math.round(s / 3600)}h ago`;
  const d = Math.round(s / 86400);
  if (d < 45) return `${d}d ago`;
  if (d < 365) return `${Math.round(d / 30.4)}mo ago`;
  return `${Math.round(d / 365)}y ago`;
}

/** Scroll offset that shows row `i` (height `h`) inside a viewport of `view` px scrolled to `top`; unchanged when it is already in view. */
export function scrollFor(i: number, h: number, top: number, view: number): number {
  const y = i * h;
  if (y < top) return y;
  if (y + h > top + view) return y + h - view;
  return top;
}

/** "152 repositories in 2 accounts", for the picker and the app card. */
export function reposLabel(apps: readonly GitHubApp[]): string {
  const repos = apps.reduce((n, a) => n + a.repoCount, 0);
  const accounts = apps.reduce((n, a) => n + a.installations.length, 0);
  return `${repos} ${repos === 1 ? "repository" : "repositories"}${accounts > 1 ? ` in ${accounts} accounts` : ""}`;
}

/** Why the picker can't list repositories, as a state to render. */
export type PickerState = "loading" | "error" | "not-shared" | "no-app" | "no-install" | "ready";

export function pickerState(s: { canUse: boolean; apps: readonly GitHubApp[] } | undefined, loading: boolean, error: boolean): PickerState {
  if (error) return "error";
  if (!s) return loading ? "loading" : "error";
  if (!s.apps.length) return "no-app";
  if (!s.canUse) return "not-shared";
  if (!s.apps.some((a) => a.installations.length)) return "no-install";
  return "ready";
}

// The tree's pure side, tested on its own (model.test.ts): turning the
// children loaded so far into the ordered path list @pierre/trees renders,
// with a hard filter (hidden files), a text match that keeps the ancestors of
// what matches (VS Code's explorer filter), and the caller's sort; plus the
// Lucide → SVG sprite conversion for the tree's icons.

/** One row. `path` is relative to the tree's root, "/"-separated; folders end in "/" (trees' canonical form). */
export interface TreeItem<T> {
  path: string;
  name: string;
  isDir: boolean;
  data: T;
}

export interface ProjectOptions<T> {
  /** Hard filter, e.g. hide dot files. Excluded items and everything under them are gone. */
  include?: (item: TreeItem<T>) => boolean;
  /** Text match. A matching folder keeps its loaded contents; a folder with a matching descendant stays as its ancestor. */
  match?: (item: TreeItem<T>) => boolean;
  /** Sibling order. */
  compare?: (a: TreeItem<T>, b: TreeItem<T>) => number;
}

export interface Projection<T> {
  /** Every visible path, parents before children, siblings in order. */
  paths: string[];
  /** Visible folders whose children haven't been loaded. */
  unloaded: string[];
  /** The visible items in `paths` order. */
  items: TreeItem<T>[];
}

/** `children`: "" for the root, then one entry per loaded folder path ("a/", "a/b/"). */
export function project<T>(children: ReadonlyMap<string, readonly TreeItem<T>[]>, o: ProjectOptions<T> = {}): Projection<T> {
  const out: Projection<T> = { paths: [], unloaded: [], items: [] };
  const walk = (dir: string, matched: boolean): TreeItem<T>[] => {
    const kids = (children.get(dir) ?? []).filter((k) => !o.include || o.include(k));
    const sorted = o.compare ? [...kids].sort(o.compare) : kids;
    const shown: TreeItem<T>[] = [];
    for (const k of sorted) {
      const self = matched || !o.match || o.match(k);
      if (!k.isDir) {
        if (self) shown.push(k);
        continue;
      }
      const loaded = children.has(k.path);
      const sub = loaded ? walk(k.path, self) : [];
      if (!self && !sub.length) continue;
      shown.push(k, ...sub);
      if (!loaded) out.unloaded.push(k.path);
    }
    return shown;
  };
  out.items = walk("", false);
  out.paths = out.items.map((i) => i.path);
  return out;
}

/** The folder a path sits in: "a/b/c.txt" → "a/b/", "a/" → "", "x" → "". */
export function dirOf(path: string): string {
  const t = path.endsWith("/") ? path.slice(0, -1) : path;
  const i = t.lastIndexOf("/");
  return i < 0 ? "" : t.slice(0, i + 1);
}

/** The direct child of `dir` that `path` is in or is: ("a/b/c/", "a/") → "a/b/". */
export function childUnder(path: string, dir: string): string {
  const rest = path.slice(dir.length);
  const i = rest.indexOf("/");
  return i < 0 || i === rest.length - 1 ? path : dir + rest.slice(0, i + 1);
}

/** Folders that are `dir` or inside it (for dropping a reloaded folder's stale subtrees). */
export const within = (path: string, dir: string) => dir === "" || path === dir || path.startsWith(dir);

// ---- icons ----

export type IconNode = readonly (readonly [string, Record<string, string | number>])[];

const esc = (v: string | number) => String(v).replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;");

/** One Lucide icon as an SVG <symbol> (stroke drawn in currentColor, like the components). */
export function symbolOf(id: string, node: IconNode, strokeWidth = 1.8): string {
  const body = node.map(([tag, attrs]) => `<${tag} ${Object.entries(attrs).filter(([k]) => k !== "key").map(([k, v]) => `${k}="${esc(v)}"`).join(" ")}/>`).join("");
  return `<symbol id="${id}" viewBox="0 0 24 24"><g fill="none" stroke="currentColor" stroke-width="${strokeWidth}" stroke-linecap="round" stroke-linejoin="round">${body}</g></symbol>`;
}

export const spriteOf = (symbols: Iterable<string>) => `<svg xmlns="http://www.w3.org/2000/svg" style="display:none">${[...symbols].join("")}</svg>`;

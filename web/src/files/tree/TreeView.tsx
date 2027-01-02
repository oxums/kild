// The tree itself (see FileTree.tsx for what it does); loaded lazily so
// @pierre/trees stays out of every chunk but the browsers'.
import { compareFileTreeEntries, type FileTreeSortEntry } from "@pierre/trees";
import { FileTree as Tree, useFileTree } from "@pierre/trees/react";
import { File as FileIcon, type LucideIcon } from "lucide-react";
import { useEffect, useImperativeHandle, useLayoutEffect, useRef, useState, type CSSProperties, type KeyboardEvent, type MouseEvent } from "react";
import { oldData, passing } from "@/app/old-data";
import { cn } from "@/lib/cn";
import { useReduce } from "@/lib/motion";
import { openContextMenu } from "@/ui/context-menu";
import { childUnder, dirOf, project, spriteOf, symbolOf, within, type IconNode, type TreeItem } from "./model";
import { TreeSkeleton, type FileTreeProps } from "./FileTree";

// ---- icons: Lucide components → sprite symbols ----

const symbolIds = new Map<LucideIcon, string>();
const symbols = new Map<string, string>();
/** shortcut: reads the icon's node from a lucide-react component's render output; if Lucide changes that, icons fall back to the plain file glyph. */
function iconNode(Icon: LucideIcon): IconNode {
  try {
    const el = (Icon as unknown as { render(p: object, r: null): { props: { icon?: { node?: IconNode }; iconNode?: IconNode } } }).render({}, null);
    return el.props.icon?.node ?? el.props.iconNode ?? [];
  } catch {
    return [];
  }
}
function symbolFor(Icon: LucideIcon): string {
  let id = symbolIds.get(Icon);
  if (!id) {
    id = `k-ic-${symbolIds.size}`;
    symbolIds.set(Icon, id);
    symbols.set(id, symbolOf(id, iconNode(Icon)));
  }
  return id;
}

const CSS = `
button[data-type='item'] { border-radius: 6px; transition: background-color 120ms ease-out; }
button[data-type='item']:active { scale: 0.995; }
[data-k-in] { animation: k-tree-in 340ms cubic-bezier(0.34, 1.45, 0.64, 1) both; }
@keyframes k-tree-in { from { opacity: 0; transform: translateY(-5px) scale(0.985); } }
@media (prefers-reduced-motion: reduce) { [data-k-in] { animation: none; } }
`;

const theme = {
  "--trees-bg-override": "transparent",
  "--trees-fg-override": "var(--color-fg-muted)",
  "--trees-fg-muted-override": "var(--color-fg-subtle)",
  "--trees-accent-override": "var(--color-accent)",
  "--trees-selected-bg-override": "var(--color-surface-3)",
  "--trees-selected-fg-override": "var(--color-fg)",
  "--trees-bg-muted-override": "color-mix(in oklab, white 3%, transparent)",
  "--trees-border-color-override": "var(--color-line)",
  "--trees-focus-ring-color-override": "color-mix(in oklab, var(--color-accent) 60%, transparent)",
  "--trees-font-family-override": "inherit",
  "--trees-font-size-override": "13px",
  "--trees-scrollbar-thumb-override": "color-mix(in oklab, white 14%, transparent)",
} as CSSProperties;

const defaultCompare = <T,>(a: TreeItem<T>, b: TreeItem<T>) => (a.isDir !== b.isDir ? (a.isDir ? -1 : 1) : a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" }));

/** The innermost element of a (shadow-crossing) event that carries a tree row path. */
function rowPathOf(e: Event): string | null {
  for (const n of e.composedPath()) if (n instanceof HTMLElement && n.dataset.itemPath) return n.dataset.itemPath;
  return null;
}
const inInput = (e: Event) => e.composedPath().some((n) => n instanceof HTMLInputElement || n instanceof HTMLTextAreaElement);

export function TreeView<T>(props: FileTreeProps<T>) {
  "use no memo";
  const p = useRef(props);
  const reduce = useReduce();
  const reducing = useRef(reduce);
  // Latest props for the tree's callbacks, which useFileTree keeps from the first render.
  useLayoutEffect(() => {
    p.current = props;
    reducing.current = reduce;
  });
  const rowH = props.rowHeight ?? 30;
  const children = useRef(new Map<string, TreeItem<T>[]>());
  const byPath = useRef(new Map<string, TreeItem<T>>());
  const order = useRef(new Map<string, number>());
  const visible = useRef<TreeItem<T>[]>([]);
  const opened = useRef(new Map<string, number>());
  const inflight = useRef(new Map<string, AbortController>());
  const loads = useRef(new Map<string, { since: number }>()); // the last one of each folder that worked
  const [attempt, setAttempt] = useState(0);
  const [root, setRoot] = useState<{ state: "loading" } | { state: "ready"; empty: boolean } | { state: "error"; error: unknown }>({ state: "loading" });

  const { model } = useFileTree({
    paths: [],
    itemHeight: rowH,
    stickyFolders: true,
    sort: (a: FileTreeSortEntry, b: FileTreeSortEntry) => {
      const x = order.current.get(a.path);
      const y = order.current.get(b.path);
      return x !== undefined && y !== undefined ? x - y : compareFileTreeEntries(a, b);
    },
    icons: { set: "none" },
    labels: { folderLoading: "Loading…", folderLoadError: "Couldn't load: collapse and open it to retry" },
    unsafeCSS: CSS,
    renderRowDecoration: ({ row }) => {
      const it = byPath.current.get(row.path);
      const d = it && p.current.decorate?.(it);
      return d ? { text: d.text, title: d.title, parts: d.parts } : null;
    },
    getRowAttributes: (row) => {
      const now = Date.now();
      const fresh = row.ancestorPaths.some((a) => now - (opened.current.get(a) ?? 0) < 600) || p.current.isFresh?.(row.path);
      return fresh && !reducing.current ? { "data-k-in": "" } : undefined;
    },
    onExpandedChange: (path, expanded) => {
      if (!expanded) return;
      opened.current.set(path, Date.now());
      if (!children.current.has(path) && !inflight.current.has(path)) void loadDir(path, true);
    },
    onSelectionChange: (paths) => p.current.onSelectionChange?.(paths.flatMap((x) => byPath.current.get(x) ?? [])),
    renaming: {
      canRename: (it) => {
        const item = byPath.current.get(it.isFolder ? `${it.path}/` : it.path) ?? byPath.current.get(it.path);
        return !!p.current.rename && !!item && (p.current.rename.can?.(item) ?? true);
      },
      onRename: (ev) => {
        const from = ev.isFolder ? `${ev.sourcePath}/` : ev.sourcePath;
        const item = byPath.current.get(from);
        const name = ev.destinationPath.split("/").pop() ?? "";
        if (!item || !p.current.rename) return;
        void p.current.rename.commit(item, name).then((err) => {
          if (err) p.current.onRenameError?.(err);
          void reloadDir(dirOf(from));
        });
      },
      onError: (m) => p.current.onRenameError?.(m),
    },
  });

  /** Re-projects what's loaded into the tree, keeping expansion, selection and focus. */
  function apply() {
    const pr = project(children.current, { include: p.current.include, match: p.current.match, compare: p.current.compare ?? defaultCompare });
    const sel = model.getSelectedPaths();
    const focus = model.getFocusedPath();
    const expanded = model.getExpandedPaths();
    order.current = new Map(pr.paths.map((x, i) => [x, i]));
    byPath.current = new Map([...children.current.values()].flat().map((i) => [i.path, i]));
    const shown = new Set(pr.paths);
    model.resetPaths(pr.paths, { unloadedDirectories: pr.unloaded, initialExpandedPaths: expanded.filter((x) => shown.has(x)) });
    for (const s of sel) if (shown.has(s)) model.getItem(s)?.select();
    if (focus && shown.has(focus)) model.focusPath(focus);
    const byIcon: Record<string, string> = {};
    for (const it of pr.items) {
      const I = !it.isDir ? p.current.icon?.(it) : undefined;
      if (I) byIcon[it.path] = symbolFor(I);
    }
    model.setIcons({ set: "none", spriteSheet: spriteOf(symbols.values()), remap: { file: symbolFor(FileIcon) }, byPath: byIcon });
    visible.current = pr.items;
    p.current.onVisibleChange?.(pr.items);
    if (children.current.has("")) setRoot({ state: "ready", empty: !pr.items.length });
  }

  function forget(dir: string) {
    children.current.delete(dir);
    oldData.fresh(loads.current.get(dir) ?? {});
    loads.current.delete(dir);
  }

  async function loadDir(dir: string, showLoading = false): Promise<void> {
    inflight.current.get(dir)?.abort();
    const ctrl = new AbortController();
    inflight.current.set(dir, ctrl);
    const handle = showLoading && dir ? model.beginChildLoad(dir) : null;
    try {
      const items = await p.current.load(dir, ctrl.signal);
      if (ctrl.signal.aborted) return;
      // A reloaded folder's stale subfolders go; the ones still there keep their loaded children.
      const keep = new Set(items.filter((i) => i.isDir).map((i) => i.path));
      for (const k of [...children.current.keys()]) if (k !== dir && within(k, dir) && !keep.has(childUnder(k, dir))) forget(k);
      children.current.set(dir, items);
      oldData.fresh(loads.current.get(dir) ?? {});
      loads.current.set(dir, { since: Date.now() });
      apply();
    } catch (e) {
      if (ctrl.signal.aborted) return;
      // A reload that fails keeps what is there, and the page says from when it is.
      const last = loads.current.get(dir);
      if (last && passing(e)) return oldData.keep(last, { ...last, error: e }, async () => void (inflight.current.has(dir) || (await loadDir(dir))));
      if (dir === "") {
        for (const k of [...children.current.keys()]) forget(k);
        setRoot({ state: "error", error: e });
      } else if (last) {
        // Not ours to see any more, or gone: it closes, and says why when it is opened again.
        for (const k of [...children.current.keys()]) if (within(k, dir)) forget(k);
        const it = model.getItem(dir);
        if (it && "collapse" in it) it.collapse();
        apply();
      } else handle?.fail(e instanceof Error ? e.message : String(e));
    } finally {
      if (inflight.current.get(dir) === ctrl) inflight.current.delete(dir);
    }
  }

  async function reloadDir(dir?: string) {
    const dirs = dir === undefined ? [...children.current.keys()] : [dir];
    await Promise.all(dirs.map((d) => loadDir(d)));
  }

  // The root loads on mount; the caller remounts (key) to point the tree elsewhere.
  useEffect(() => {
    const live = inflight.current;
    const kept = loads.current;
    // oxlint-disable-next-line react/exhaustive-effect-dependencies -- loadDir reads refs; `attempt` is the trigger
    void loadDir("");
    return () => {
      live.forEach((c) => c.abort());
      kept.forEach(oldData.fresh);
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- on mount, and again on retry
  }, [attempt]);

  // Sort, filters, decorations or icons changed: re-project.
  useEffect(() => {
    // oxlint-disable-next-line react/exhaustive-effect-dependencies -- apply reads refs; `view` is the trigger
    if (children.current.has("")) apply();
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- `view` is the caller's change signal
  }, [props.view]);

  const selectedItems = () => {
    const s = new Set(model.getSelectedPaths());
    return visible.current.filter((i) => s.has(i.path));
  };

  useImperativeHandle(props.handleRef, () => ({
    reload: reloadDir,
    selected: () => selectedItems().map((i) => i.path),
    focused: () => model.getFocusedPath(),
    select(paths) {
      for (const s of model.getSelectedPaths()) model.getItem(s)?.deselect();
      for (const x of paths) model.getItem(x)?.select();
      if (paths[0]) model.focusPath(paths[0]);
    },
    reveal: (path) => model.scrollToPath(path, { focus: true, offset: "nearest" }),
    startRename: (path) => void model.startRenaming(path),
    focus: () => {
      const f = model.getFocusedPath() ?? visible.current[0]?.path;
      if (f) model.getItem(f)?.focus();
    },
  }));

  const retryRoot = () => {
    setRoot({ state: "loading" });
    setAttempt((n) => n + 1);
  };

  const onContextMenu = (e: MouseEvent) => {
    const path = rowPathOf(e.nativeEvent);
    const item = path ? byPath.current.get(path) : undefined;
    if (!item) {
      const entries = p.current.paneMenu?.();
      if (entries?.length) openContextMenu(e, entries);
      return;
    }
    // Right-click selects the row unless it's part of the selection (Finder).
    if (!model.getSelectedPaths().includes(item.path)) {
      for (const s of model.getSelectedPaths()) model.getItem(s)?.deselect();
      model.getItem(item.path)?.select();
    }
    model.focusPath(item.path);
    const entries = p.current.rowMenu?.(item, selectedItems());
    if (entries?.length) openContextMenu(e, entries);
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (inInput(e.nativeEvent) || !p.current.onKeyDown) return;
    const f = model.getFocusedPath();
    p.current.onKeyDown(e, f ? (byPath.current.get(f) ?? null) : null, selectedItems());
  };

  const onDoubleClick = (e: MouseEvent) => {
    const path = rowPathOf(e.nativeEvent);
    const item = path ? byPath.current.get(path) : undefined;
    if (item && (!item.isDir || p.current.openFolders)) p.current.onOpen?.(item);
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the tree inside is the interactive element (a treegrid in a shadow root); this only listens to what bubbles out of it
    <div className={cn("relative min-h-0", props.className)} style={props.style} onContextMenu={onContextMenu} onKeyDown={onKeyDown} onDoubleClick={onDoubleClick}>
      <Tree model={model} aria-label={props["aria-label"]} style={{ ...theme, height: "100%", display: "block" }} />
      {root.state === "loading" && <TreeSkeleton rowHeight={rowH} />}
      {root.state === "error" && <div className="absolute inset-0 grid place-items-center bg-surface">{props.renderError?.(root.error, retryRoot) ?? null}</div>}
      {root.state === "ready" && root.empty && props.empty && <div className="pointer-events-none absolute inset-0 grid place-items-center [&>*]:pointer-events-auto">{props.empty}</div>}
    </div>
  );
}

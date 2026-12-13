// A thin, generic wrapper over @pierre/trees (https://trees.software): a
// virtualised, keyboard-driven file tree whose folders load their children on
// demand through `load`. Shared by the service/volume file browser and the
// bucket object browser, so it knows nothing about either API.
//
// What it adds over the raw tree:
// - lazy children through one loader callback (the root loads on mount);
//   caller sort (`compare`), hard filter (`include`, e.g. hidden files) and a
//   text `match` that keeps ancestors, re-applied when `view` changes;
// - Kild's look: Lucide icons drawn into the tree's sprite, theme tokens
//   mapped onto the tree's CSS variables, fixed row height;
// - our context menus (rows and empty space) instead of the tree's own;
// - inline rename (F2, or handle.startRename) committed through `rename`;
// - rows of a folder you just opened, and paths the caller marks fresh,
//   spring in once (a slight overshoot); reduced motion turns that off;
// - skeleton rows while the root loads, and an `empty` slot, both overlaid at
//   fixed row height, so nothing shifts.
// Keyboard: the tree's own (arrows, Home/End, ←/→ fold, Shift+arrows extend,
// ⌘A, type-ahead, F2), plus whatever `onKeyDown` handles (Enter, Delete…).
// The implementation (./TreeView.tsx, with @pierre/trees) loads on first use.
import type { LucideIcon } from "lucide-react";
import { lazy, Suspense, type CSSProperties, type KeyboardEvent, type ReactNode, type Ref } from "react";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import type { TreeItem } from "./model";

export type { TreeItem } from "./model";

/** Text after the name: plain, or coloured parts (badges, size, age). */
export interface TreeDecoration {
  text: string;
  title?: string;
  parts?: { text: string; color?: string }[];
}

export interface TreeHandle {
  /** Fetches folders again ("" is the root); with no argument, every loaded folder. */
  reload(dir?: string): Promise<void>;
  /** Paths selected, in visible order. */
  selected(): string[];
  focused(): string | null;
  select(paths: string[]): void;
  reveal(path: string): void;
  startRename(path: string): void;
  focus(): void;
}

export interface FileTreeProps<T> {
  /** Direct children of `dir` ("" for the root, else a folder path ending in "/"). Paths it returns are full (relative to the root). */
  load(dir: string, signal: AbortSignal): Promise<TreeItem<T>[]>;
  /** Sibling order. Default: folders first, natural names. */
  compare?(a: TreeItem<T>, b: TreeItem<T>): number;
  /** Hard filter (e.g. hide dot files). */
  include?(item: TreeItem<T>): boolean;
  /** Text filter; ancestors of matches stay. */
  match?(item: TreeItem<T>): boolean;
  /** Change it (any value) to re-apply compare / include / match / decorate / icon. */
  view?: unknown;
  /** Text after the name: size, age, badges. */
  decorate?(item: TreeItem<T>): TreeDecoration | null;
  /** A Lucide icon for a file (folders keep the disclosure chevron). */
  icon?(item: TreeItem<T>): LucideIcon | undefined;
  /** Right-click (or Shift+F10 / the Menu key) on a row; `selected` already includes it. */
  rowMenu?(item: TreeItem<T>, selected: TreeItem<T>[]): MenuEntry[];
  /** Right-click on empty space. */
  paneMenu?(): MenuEntry[];
  /** Double-click (files, and folders when `openFolders`). Enter/Space are up to onKeyDown. */
  onOpen?(item: TreeItem<T>): void;
  /** Double-click on a folder calls onOpen instead of only toggling it. */
  openFolders?: boolean;
  onSelectionChange?(items: TreeItem<T>[]): void;
  /** The visible items after every change, in order (for counts, previews, keyboard actions). */
  onVisibleChange?(items: TreeItem<T>[]): void;
  /** Keys the tree doesn't handle itself; ignored while renaming. */
  onKeyDown?(e: KeyboardEvent, focused: TreeItem<T> | null, selected: TreeItem<T>[]): void;
  /** Inline rename. `can` returns false or a reason to refuse; `commit` resolves to an error message, or undefined on success. */
  rename?: { can?(item: TreeItem<T>): boolean; commit(item: TreeItem<T>, newName: string): Promise<string | undefined> };
  onRenameError?(message: string): void;
  /** The root failed to load. */
  renderError?(error: unknown, retry: () => void): ReactNode;
  /** Shown when the root has nothing visible. */
  empty?: ReactNode;
  /** Rows that should spring in once (just uploaded or created). */
  isFresh?(path: string): boolean;
  rowHeight?: number;
  className?: string;
  style?: CSSProperties;
  "aria-label"?: string;
  handleRef?: Ref<TreeHandle>;
}

const TreeView = lazy(() => import("./TreeView").then((m) => ({ default: m.TreeView })));

/** Placeholder rows at the tree's row height: the root's first load, and while the tree's code loads. */
export function TreeSkeleton({ rowHeight }: { rowHeight: number }) {
  return (
    <div aria-busy aria-label="Loading" className="absolute inset-0 flex flex-col bg-surface px-2">
      {Array.from({ length: 9 }, (_, i) => (
        <div key={i} className="flex items-center gap-2 px-1.5" style={{ height: rowHeight }}>
          <Skeleton className="size-4 rounded-xs" />
          <Skeleton className={i % 3 ? "h-3 w-32" : "h-3 w-48"} />
          <Skeleton className="ml-auto h-3 w-20" />
        </div>
      ))}
    </div>
  );
}

export function FileTree<T>(props: FileTreeProps<T>) {
  return (
    <Suspense
      fallback={
        <div className={`relative min-h-0 ${props.className ?? ""}`} style={props.style}>
          <TreeSkeleton rowHeight={props.rowHeight ?? 30} />
        </div>
      }
    >
      <TreeView {...(props as FileTreeProps<unknown>)} />
    </Suspense>
  );
}

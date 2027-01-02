// The mounted canvas publishes its imperative API here, because actions
// (palette, shortcuts, context menus) run outside React. Also holds the two
// tiny canvas-wide stores nodes subscribe to by id: inline rename and the
// in-memory copy buffer.
import { useSyncExternalStore } from "react";
import type { AddTypeId } from "./add/catalog";
import type { Draft } from "./add/plan";

/** "any" opens the type list; a type opens its form. */
export type AddMode = "any" | AddTypeId;

export interface CanvasApi {
  envId: string;
  zoomIn(): void;
  zoomOut(): void;
  /** Fit the given nodes (all when omitted). */
  fit(ids?: string[]): void;
  /** Zoom to 100 % around the centre. */
  resetZoom(): void;
  selectAll(): void;
  select(ids: string[]): void;
  autoLayout(): void;
  /** Move the selected services by (dx, dy) flow pixels. */
  nudge(dx: number, dy: number): void;
  /** Move focus and selection to the nearest service in a direction. */
  focusDir(dir: "left" | "right" | "up" | "down"): void;
  openResource(id: string, tab?: string): void;
  /** Flow coordinates of the visible centre, for placing new services. */
  center(): { x: number; y: number };
  /** Opens the Add picker; `prefill` seeds the form ("Attach volume…" picks the service). */
  openAdd(mode?: AddMode, prefill?: Partial<Draft>): void;
  openReview(): void;
  /** Springs cards to places and saves them; hidden ones are only saved. No undo step. */
  moveCards(to: Record<string, { x: number; y: number }>): void;
  /** A card's size, also while it is hidden in a closed group. */
  size(id: string): { w: number; h: number };
  /** Every card (services, notes) that is seen, with its rect on the canvas, for groups (D152). */
  cards(): { id: string; rect: { x: number; y: number; w: number; h: number } }[];
}

let current: CanvasApi | null = null;
const listeners = new Set<() => void>();

export const canvasHandle = {
  get: () => current,
  set(api: CanvasApi | null) {
    current = api;
    listeners.forEach((f) => f());
  },
};

// ---- inline rename: one id at a time; each node only re-renders when it is (or stops being) the one ----

let renaming: string | null = null;
const renameListeners = new Set<() => void>();

export function startRename(id: string | null) {
  renaming = id;
  renameListeners.forEach((f) => f());
}

export function useIsRenaming(id: string): boolean {
  return useSyncExternalStore(
    (f) => {
      renameListeners.add(f);
      return () => renameListeners.delete(f);
    },
    () => renaming === id,
  );
}

// ---- copy buffer for Copy / Paste of services within the app ----

let copied: string[] = [];

export function setCopied(ids: string[]) {
  copied = [...ids];
}

export function getCopied(): string[] {
  return copied;
}


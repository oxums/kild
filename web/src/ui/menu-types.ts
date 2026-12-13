import type { ComponentType } from "react";

/** A Lucide icon, or anything drawn the same way (panel/Twemoji emojiIcon). */
type RowIcon = ComponentType<{ size?: number; strokeWidth?: number }>;

/** One row of a context menu or dropdown. Shared by every surface. */
export type MenuEntry =
  | {
      kind: "item";
      id?: string;
      label: string;
      icon?: RowIcon;
      /** Shown right-aligned, e.g. ["mod", "c"]. */
      shortcut?: string[];
      /** A reason string disables the row and shows the reason (never hide unavailable actions). */
      disabled?: string | false;
      danger?: boolean;
      checked?: boolean;
      onSelect: () => void;
    }
  | { kind: "separator" }
  | { kind: "label"; label: string }
  | { kind: "submenu"; label: string; icon?: RowIcon; disabled?: string | false; items: MenuEntry[] };

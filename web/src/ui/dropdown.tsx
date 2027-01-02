// Dropdown menu: the same compact MenuList as context menus, anchored to a
// trigger. Press-drag-release selects (macOS); ArrowDown/Up/Enter/Space open
// it from the keyboard with the first (or last) row focused.
import { AnimatePresence } from "motion/react";
import type { ReactElement } from "react";
import { createPortal } from "react-dom";
import { MenuPopup, useMenuTrigger } from "./context-menu";
import type { MenuEntry } from "./menu-types";

export function DropdownMenu({
  trigger,
  entries,
  align = "start",
  side = "bottom",
}: {
  trigger: ReactElement;
  /** A function is asked as the menu opens. Pass one when the entries read what React does not see (actionItem): a render would keep its first answer. */
  entries: MenuEntry[] | (() => MenuEntry[]);
  align?: "start" | "center" | "end";
  side?: "top" | "bottom" | "left" | "right";
}) {
  const { el, open, close, triggerRef } = useMenuTrigger(trigger, side, align, typeof entries === "function" ? entries : undefined);
  return (
    <>
      {el}
      {createPortal(
        <AnimatePresence>
          {open && (
            <MenuPopup
              key={open.id}
              anchor={open.anchor}
              entries={typeof entries === "function" ? (open.entries ?? []) : entries}
              keyboard={open.keyboard}
              focusLast={open.last}
              onClose={close}
              ignoreRef={triggerRef}
            />
          )}
        </AnimatePresence>,
        document.body,
      )}
    </>
  );
}

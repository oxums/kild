// The menu system: one global context-menu host plus MenuList, the compact
// menu renderer shared with DropdownMenu.
//
// Behaviour follows macOS menus and the WAI-ARIA menu pattern:
// - our menu replaces the browser's, text fields included (Cut / Copy / Paste / Select all);
//   Shift+right-click is the escape hatch to the browser menu (ui.menu.native_escape), the
//   same gesture Firefox reserves for it (dom.event.contextmenu.shift_suppresses_event);
// - opens at the pointer, flips and shifts to stay on screen, scales out of the click point;
// - arrows, Home/End, type-to-select, Enter/Space, Esc, Tab, ArrowRight/Left for submenus;
// - submenus stay open while the pointer crosses sibling rows towards them (safe triangle, ./safe-triangle.ts);
// - press-drag-release selects (macOS), the chosen row blinks once (ui.menu.flash);
// - disabled rows stay focusable and show their reason in a bubble beside the menu.
import { Check, ChevronRight, ClipboardPaste, Copy, Scissors, TextSelect } from "lucide-react";
import { AnimatePresence, motion, useIsPresent } from "motion/react";
import { useRender } from "@base-ui/react/use-render";
import {
  useEffect,
  useId,
  useLayoutEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type KeyboardEvent as ReactKeyboardEvent,
  type MouseEvent as ReactMouseEvent,
  type PointerEvent as ReactPointerEvent,
  type ReactElement,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { isMac, Kbd } from "./kbd";
import type { MenuEntry } from "./menu-types";
import { place, type Align, type Anchor, type Side } from "./placement";
import { inSafeZone, type Pt } from "./safe-triangle";
import { toast } from "./toast";
import "./ui.css";

type Item = Extract<MenuEntry, { kind: "item" }>;
type Sub = Extract<MenuEntry, { kind: "submenu" }>;
type Navigable = Item | Sub;

const navigable = (e: MenuEntry): e is Navigable => e.kind === "item" || e.kind === "submenu";
const MENU_ATTR = "data-k-menu";

// ---------------------------------------------------------------- global host state

interface HostState {
  id: number;
  entries: MenuEntry[];
  /** Builds the entries again (refreshContextMenu), when they were given as a function. */
  build?: () => MenuEntry[];
  anchor: Anchor;
  keyboard: boolean;
  restore: HTMLElement | null;
}
let host: HostState | null = null;
let seq = 0;
const hostListeners = new Set<() => void>();
const claimed = new WeakSet<object>();
const emit = () => hostListeners.forEach((f) => f());

export function closeContextMenu() {
  if (!host) return;
  const restore = host.restore;
  host = null;
  emit();
  restoreFocus(restore);
}

/**
 * What had the keyboard on the page itself last: a menu that opens while a dialog goes cannot return to a button of that dialog,
 * and a button that is off for a moment (it saves) loses the keyboard without a word. A click on nothing ends it.
 */
let onPage: HTMLElement | null = null;
if (typeof document !== "undefined") {
  document.addEventListener("focusin", (e) => {
    if (e.target instanceof HTMLElement && !e.target.closest(`[data-modal], [${MENU_ATTR}]`)) onPage = e.target;
  });
  document.addEventListener("focusout", (e) => {
    if (e.target === onPage && !e.relatedTarget && document.hasFocus() && !document.querySelector(`[data-modal], [${MENU_ATTR}]`)) onPage = null;
  });
}

/** Where the keyboard goes back to: `el`, or when its place is gone the dialog that is still open, never the page behind it. */
export function focusHome(el: Element | null): HTMLElement | null {
  const going = "[data-closed], [data-ending-style]";
  if (el instanceof HTMLElement && el.isConnected && el !== document.body && !el.closest(going)) return el;
  const home = [...document.querySelectorAll<HTMLElement>(`[data-modal]:not(${going})`)].at(-1) ?? onPage;
  return home?.isConnected ? home : null;
}

export function restoreFocus(from: Element | null) {
  const a = document.activeElement;
  const el = focusHome(from);
  if (el && (!a || a === document.body || a.closest(`[${MENU_ATTR}]`))) el.focus({ preventScroll: true });
}

type OpenEvent = {
  clientX: number;
  clientY: number;
  /** With button 2 (a real right-click, not Shift+F10): hand over to the browser menu. */
  shiftKey?: boolean;
  button?: number;
  preventDefault?(): void;
  stopPropagation?(): void;
  nativeEvent?: Event;
  target?: EventTarget | null;
  currentTarget?: EventTarget | null;
};

/**
 * Opens the global context menu at the event's position. Call it from an
 * onContextMenu handler; the innermost surface wins (outer handlers for the
 * same event are ignored), so nested surfaces just work.
 */
export function openContextMenu(e: OpenEvent, entries: MenuEntry[] | (() => MenuEntry[])) {
  if (wantsNative(e)) return closeContextMenu();
  e.preventDefault?.();
  // React bubbles events through portals: a right-click inside a select's or dialog's popup
  // would open the menu of whatever surface rendered it. Only the surface's own DOM counts.
  if (e.currentTarget instanceof Element && e.target instanceof Node && !e.currentTarget.contains(e.target)) return;
  const native = e.nativeEvent ?? (typeof Event !== "undefined" && e instanceof Event ? e : undefined);
  if (native) {
    if (claimed.has(native)) return;
    claimed.add(native);
  }
  let { clientX: x, clientY: y } = e;
  // Keyboard-invoked (Shift+F10 / Menu key): no pointer position, anchor to the element.
  const keyboard = x === 0 && y === 0;
  if (keyboard) {
    const el = (e.currentTarget ?? e.target) as Element | null;
    const r = el?.getBoundingClientRect?.();
    if (r) {
      x = r.left + Math.min(16, r.width / 2);
      y = r.top + Math.min(r.height, 28);
    }
  }
  const restore = host?.restore ?? (document.activeElement as HTMLElement | null);
  const get = typeof entries === "function" ? entries : undefined;
  // A text field has its own actions wherever it lies; those of the surface around it come after them.
  const field = textTarget(e.target ?? null);
  const text = field && field !== e.currentTarget ? textEntries(field) : undefined;
  const full = (list: MenuEntry[]): MenuEntry[] => (!text ? withSelectionCopy(list, native) : list.length ? [...text, { kind: "separator" }, ...list] : text);
  const build = get && (() => full(get()));
  host = { id: ++seq, entries: build ? build() : full(entries as MenuEntry[]), build, anchor: { kind: "point", x, y }, keyboard, restore };
  emit();
}

/**
 * Rebuilds the open menu in place (same popup, same open submenu) once data it
 * showed as loading arrives. Only menus opened with a builder function refresh.
 */
export function refreshContextMenu() {
  if (!host?.build) return;
  host = { ...host, entries: host.build() };
  emit();
}

/** Shift+right-click shows the browser menu. Shift+F10 also sets shiftKey, but reports button 0. */
function wantsNative(e: OpenEvent) {
  return !!e.shiftKey && e.button === 2 && getSetting("ui.menu.native_escape");
}

/** `onContextMenu={useContextMenu(() => entries)}`; entries are built lazily at open time. */
export function useContextMenu(get: () => MenuEntry[]) {
  return (e: ReactMouseEvent) => openContextMenu(e, get);
}

// ---------------------------------------------------------------- text fields

type TextEl = HTMLInputElement | HTMLTextAreaElement | HTMLElement;
const textTypes = new Set(["text", "search", "url", "email", "password", "tel", "number", ""]);
let clipboardRead: PermissionState | "unsupported" | "unknown" = "unknown";

function textTarget(t: EventTarget | null): TextEl | null {
  if (!(t instanceof Element)) return null;
  const el = t.closest<HTMLElement>("input, textarea, [contenteditable]");
  if (!el) return null;
  if (el instanceof HTMLInputElement) return textTypes.has(el.type) ? el : null;
  if (el instanceof HTMLTextAreaElement) return el;
  return el.isContentEditable ? el : null;
}

function isField(el: TextEl): el is HTMLInputElement | HTMLTextAreaElement {
  return el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement;
}

function insertText(el: TextEl, text: string, s: number | null, e: number | null) {
  if (document.execCommand("insertText", false, text)) return;
  if (isField(el) && s != null && e != null) {
    el.setRangeText(text, s, e, "end");
    el.dispatchEvent(new Event("input", { bubbles: true }));
  }
}

function textEntries(el: TextEl): MenuEntry[] {
  const field = isField(el);
  let s: number | null = null;
  let end: number | null = null;
  let range: Range | null = null;
  let selected = "";
  if (field) {
    try {
      s = el.selectionStart;
      end = el.selectionEnd;
    } catch {
      /* number/email inputs have no selection API */
    }
    selected = s != null && end != null ? el.value.slice(s, end) : "";
  } else {
    const sel = window.getSelection();
    if (sel && sel.rangeCount && el.contains(sel.anchorNode)) {
      range = sel.getRangeAt(0).cloneRange();
      selected = sel.toString();
    }
  }
  const readOnly = field ? el.readOnly || el.disabled : false;
  const password = el instanceof HTMLInputElement && el.type === "password";
  const restore = () => {
    el.focus({ preventScroll: true });
    if (field && s != null && end != null) el.setSelectionRange(s, end);
    else if (range) {
      const sel = window.getSelection();
      sel?.removeAllRanges();
      sel?.addRange(range);
    }
  };
  const noSel = !selected ? "Nothing selected" : password ? "Passwords can't be copied" : false;
  const pasteBlocked = !navigator.clipboard?.readText
    ? "Clipboard needs a secure (HTTPS) page; use the paste shortcut"
    : clipboardRead === "denied"
      ? "Clipboard access is blocked for this site; use the paste shortcut"
      : false;
  return [
    {
      kind: "item",
      label: "Cut",
      icon: Scissors,
      shortcut: ["mod", "x"],
      disabled: readOnly ? "Read-only field" : noSel,
      onSelect: () => {
        restore();
        if (!document.execCommand("cut")) void navigator.clipboard?.writeText(selected).then(() => insertText(el, "", s, end));
      },
    },
    {
      kind: "item",
      label: "Copy",
      icon: Copy,
      shortcut: ["mod", "c"],
      disabled: noSel,
      onSelect: () => {
        restore();
        if (!document.execCommand("copy")) void navigator.clipboard?.writeText(selected);
      },
    },
    {
      kind: "item",
      label: "Paste",
      icon: ClipboardPaste,
      shortcut: ["mod", "v"],
      disabled: readOnly ? "Read-only field" : pasteBlocked,
      onSelect: () => {
        navigator.clipboard.readText().then(
          (t) => {
            restore();
            insertText(el, t, s, end);
          },
          () => {
            restore();
            toast({ tone: "danger", title: "Couldn't read the clipboard", description: "Allow clipboard access for this site, or use the paste shortcut." });
          },
        );
      },
    },
    { kind: "separator" },
    {
      kind: "item",
      label: "Select all",
      icon: TextSelect,
      shortcut: ["mod", "a"],
      onSelect: () => {
        el.focus({ preventScroll: true });
        if (field) el.select();
        else document.execCommand("selectAll");
      },
    },
  ];
}

/** When text is selected on the page and the menu opens on it, offer Copy first. */
function withSelectionCopy(entries: MenuEntry[], ev: Event | undefined): MenuEntry[] {
  if (!ev || textTarget(ev.target)) return entries;
  const sel = window.getSelection();
  const text = sel?.toString() ?? "";
  if (!text.trim() || !(ev.target instanceof Node) || !sel?.containsNode(ev.target, true)) return entries;
  const copy: MenuEntry = { kind: "item", label: "Copy", icon: Copy, shortcut: ["mod", "c"], onSelect: () => void navigator.clipboard?.writeText(text) };
  return entries.length ? [copy, { kind: "separator" }, ...entries] : [copy];
}

function onDocumentContextMenu(e: MouseEvent) {
  if (wantsNative(e)) return closeContextMenu();
  e.preventDefault(); // otherwise never the browser menu
  if (claimed.has(e)) return;
  if (textTarget(e.target)) return openContextMenu(e, []); // its own actions are added there
  const withCopy = withSelectionCopy([], e);
  if (withCopy.length) return openContextMenu(e, withCopy);
  closeContextMenu();
}

// ---------------------------------------------------------------- host component

const nativeHint = (
  <div aria-hidden className="mx-1 mt-1 shrink-0 border-t border-line px-1 pt-1 pb-0.5 text-[10px] leading-3 text-fg-subtle">
    {isMac ? "⇧" : "Shift+"}right-click for the browser menu
  </div>
);

export function ContextMenuHost() {
  const s = useSyncExternalStore(
    (f) => {
      hostListeners.add(f);
      return () => hostListeners.delete(f);
    },
    () => host,
    () => null,
  );
  useEffect(() => {
    document.addEventListener("contextmenu", onDocumentContextMenu);
    let status: PermissionStatus | undefined;
    navigator.permissions
      ?.query({ name: "clipboard-read" as PermissionName })
      .then((p) => {
        status = p;
        clipboardRead = p.state;
        p.onchange = () => (clipboardRead = p.state);
      })
      .catch(() => (clipboardRead = "unsupported"));
    return () => {
      document.removeEventListener("contextmenu", onDocumentContextMenu);
      if (status) status.onchange = null;
    };
  }, []);
  const hintOn = useSetting("ui.menu.native_hint");
  const escapeOn = useSetting("ui.menu.native_escape");
  const hint = hintOn && escapeOn;
  return createPortal(
    <AnimatePresence>
      {s && (
        <MenuPopup
          key={s.id}
          anchor={s.anchor}
          entries={s.entries}
          keyboard={s.keyboard}
          onClose={closeContextMenu}
          footer={hint && !s.keyboard ? nativeHint : undefined}
        />
      )}
    </AnimatePresence>,
    document.body,
  );
}

// ---------------------------------------------------------------- popup shell

/**
 * A positioned, animated menu panel. `anchor` must be stable for the popup's
 * lifetime (give a new menu a new key). Root popups own dismissal.
 */
export function MenuPopup({
  anchor,
  entries,
  onClose,
  keyboard,
  ignoreRef,
  level = 0,
  onExitLeft,
  onPointerEnter,
  elRef,
  focusLast,
  footer,
}: {
  anchor: Anchor;
  entries: MenuEntry[];
  onClose: () => void;
  /** Opened from the keyboard: focus and highlight the first row. */
  keyboard?: boolean;
  /** Pressing this element doesn't count as "outside" (the dropdown trigger). */
  ignoreRef?: { current: Element | null };
  level?: number;
  onExitLeft?: () => void;
  onPointerEnter?: () => void;
  /** Receives the popup element (submenu geometry for the safe triangle). */
  elRef?: { current: HTMLDivElement | null };
  focusLast?: boolean;
  /** Quiet line under the entries (the host's Shift+right-click hint). */
  footer?: ReactNode;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const speed = useSetting("ui.motion.speed");
  const open = useIsPresent();

  // Measure, then place before paint: flip/shift into the viewport, origin at the anchor.
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    if (elRef) elRef.current = el;
    const p = place(el.offsetWidth, el.offsetHeight, anchor, window.innerWidth, window.innerHeight);
    el.style.left = `${p.x}px`;
    el.style.top = `${p.y}px`;
    el.style.maxHeight = `${p.maxHeight}px`;
    el.style.transformOrigin = `${p.originX}px ${p.originY}px`;
    el.style.visibility = "visible";
    return () => {
      if (elRef?.current === el) elRef.current = null;
    };
  }, [anchor, elRef]);

  // Dismissal: outside press, window blur or resize, somebody scrolling outside the menus. Root only. Not the
  // scroll event: a log that follows its end or a list that brings a row into view fires it too, and closed every menu.
  useEffect(() => {
    if (level > 0) return;
    const outside = (t: EventTarget | null) =>
      !(t instanceof Element && (t.closest(`[${MENU_ATTR}]`) || ignoreRef?.current?.contains(t)));
    const down = (e: PointerEvent) => outside(e.target) && onClose();
    const scroll = (e: Event) => outside(e.target) && onClose();
    const passive = { capture: true, passive: true };
    const close = () => onClose();
    document.addEventListener("pointerdown", down, true);
    for (const t of ["wheel", "touchmove"]) document.addEventListener(t, scroll, passive);
    window.addEventListener("blur", close);
    window.addEventListener("resize", close);
    return () => {
      document.removeEventListener("pointerdown", down, true);
      for (const t of ["wheel", "touchmove"]) document.removeEventListener(t, scroll, passive);
      window.removeEventListener("blur", close);
      window.removeEventListener("resize", close);
    };
  }, [level, onClose, ignoreRef]);

  return (
    <motion.div
      ref={ref}
      {...{ [MENU_ATTR]: "" }}
      initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.94 }}
      data-closed={open ? undefined : ""} // as Base UI's popups say it: nobody is in it any more while it fades out
      animate={{ opacity: 1, scale: 1, transition: spring }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 / speed, ease: "easeOut" } }}
      onPointerEnter={onPointerEnter}
      onContextMenu={(e) => {
        e.preventDefault();
        claimed.add(e.nativeEvent);
      }}
      style={{ position: "fixed", left: 0, top: 0, visibility: "hidden", zIndex: 60 + level }}
      className="flex max-w-80 min-w-44 flex-col overflow-y-auto overscroll-contain rounded-md border border-line bg-overlay p-1 text-fg shadow-pop backdrop-blur-xl backdrop-saturate-150 select-none"
    >
      <MenuList
        entries={entries}
        onClose={onClose}
        keyboard={keyboard}
        focusLast={focusLast}
        level={level}
        onExitLeft={onExitLeft}
        containerRef={ref}
      />
      {footer}
    </motion.div>
  );
}

// ---------------------------------------------------------------- the list

interface OpenSub {
  index: number;
  keyboard: boolean;
  anchor: Anchor;
}

export function MenuList({
  entries,
  onClose,
  keyboard,
  focusLast,
  level = 0,
  onExitLeft,
  containerRef,
  className,
}: {
  entries: MenuEntry[];
  onClose: () => void;
  /** Highlight the first (or last, with focusLast) row and take focus: opened from the keyboard. */
  keyboard?: boolean;
  focusLast?: boolean;
  level?: number;
  /** ArrowLeft in a submenu: the parent closes it and takes focus back. */
  onExitLeft?: () => void;
  /** The scrolling popup element, for the reason bubble's placement. */
  containerRef?: { current: HTMLElement | null };
  className?: string;
}) {
  const density = useSetting("ui.menu.density");
  const uid = useId();
  const listRef = useRef<HTMLDivElement>(null);
  const rowsRef = useRef<(HTMLDivElement | null)[]>([]);
  const nav = entries.map((e, i) => (navigable(e) ? i : -1)).filter((i) => i >= 0);
  const [active, setActive] = useState(keyboard ? ((focusLast ? nav.at(-1) : nav[0]) ?? -1) : -1);
  const [sub, setSub] = useState<OpenSub | null>(null);
  const [flash, setFlash] = useState(-1);
  const subElRef = useRef<HTMLDivElement | null>(null);
  const exitRef = useRef<Pt | null>(null);
  const timersRef = useRef<{ open?: ReturnType<typeof setTimeout>; safe?: ReturnType<typeof setTimeout>; typed?: ReturnType<typeof setTimeout> }>({});
  const queryRef = useRef("");
  const movedRef = useRef(false);
  const doneRef = useRef(false);
  const open = useIsPresent(); // while it fades out, another menu may be open and have the keyboard
  const hasIcons = entries.some((e) => (navigable(e) && e.icon) || (e.kind === "item" && e.checked !== undefined));
  const rowH = density === "comfortable" ? "h-[30px]" : "h-[26px]";

  useEffect(() => {
    listRef.current?.focus({ preventScroll: true });
    const t = timersRef.current;
    return () => {
      clearTimeout(t.open);
      clearTimeout(t.safe);
      clearTimeout(t.typed);
    };
  }, []);

  useEffect(() => {
    if (active >= 0) rowsRef.current[active]?.scrollIntoView({ block: "nearest" });
  }, [active]);

  const clearTimers = () => {
    clearTimeout(timersRef.current.open);
    clearTimeout(timersRef.current.safe);
    timersRef.current.open = undefined;
  };

  useEffect(() => {
    if (!open) clearTimers(); // the one of the safe triangle would start the other again
  }, [open]);

  const openSub = (i: number, kb: boolean) => {
    clearTimers();
    if (!open) return;
    const r = rowsRef.current[i]?.getBoundingClientRect();
    if (!r) return;
    setActive(i);
    setSub({ index: i, keyboard: kb, anchor: { kind: "rect", rect: r, side: "right", align: "start", gap: 2, alignOffset: -5 } });
  };

  const hover = (i: number) => {
    clearTimers();
    setActive(i);
    const e = entries[i];
    if (e?.kind === "submenu" && !e.disabled) {
      if (sub?.index !== i) timersRef.current.open = setTimeout(() => openSub(i, false), getSetting("ui.menu.submenu_delay"));
    } else if (sub) setSub(null);
  };

  const onRowMove = (i: number, ev: ReactPointerEvent) => {
    movedRef.current = true;
    if (sub && sub.index !== i && getSetting("ui.menu.safe_triangle") && exitRef.current && subElRef.current) {
      const p = { x: ev.clientX, y: ev.clientY };
      if (inSafeZone(exitRef.current, p, subElRef.current.getBoundingClientRect())) {
        // Heading for the submenu: keep it. If the pointer rests here instead, this row wins.
        clearTimeout(timersRef.current.safe);
        timersRef.current.safe = setTimeout(() => hover(i), getSetting("ui.menu.safe_timeout"));
        return;
      }
    }
    const e = entries[i];
    if (i !== active || (e?.kind === "submenu" && sub?.index !== i && !timersRef.current.open)) hover(i);
  };

  const select = (i: number) => {
    const e = entries[i];
    if (!e || doneRef.current || !open) return;
    if (e.kind === "submenu") {
      if (!e.disabled) openSub(i, true);
      return;
    }
    if (e.kind !== "item" || e.disabled) return;
    doneRef.current = true;
    const run = () => {
      onClose();
      e.onSelect();
    };
    if (getSetting("ui.menu.flash")) {
      setFlash(i);
      setTimeout(run, 140 / getSetting("ui.motion.speed"));
    } else run();
  };

  const go = (next: number | undefined) => {
    if (next === undefined) return;
    clearTimers();
    setActive(next);
    if (sub && sub.index !== next) setSub(null);
  };

  const move = (dir: 1 | -1) => {
    if (!nav.length) return;
    const k = nav.indexOf(active);
    go(k < 0 ? (dir === 1 ? nav[0] : nav.at(-1)) : nav[(k + dir + nav.length) % nav.length]);
  };

  const typeahead = (ch: string) => {
    const t = timersRef.current;
    clearTimeout(t.typed);
    const c = ch.toLowerCase();
    queryRef.current = queryRef.current === c ? c : queryRef.current + c;
    t.typed = setTimeout(() => (queryRef.current = ""), getSetting("ui.menu.typeahead"));
    const q = queryRef.current;
    const start = Math.max(0, nav.indexOf(active) + (q.length === 1 ? 1 : 0));
    const order = [...nav.slice(start), ...nav.slice(0, start)];
    go(order.find((i) => (entries[i] as Navigable).label.toLowerCase().startsWith(q)));
  };

  const onKey = (e: ReactKeyboardEvent) => {
    if (e.target !== listRef.current) return; // a submenu handles its own keys
    const cur = entries[active];
    switch (e.key) {
      case "ArrowDown":
        move(1);
        break;
      case "ArrowUp":
        move(-1);
        break;
      case "Home":
      case "PageUp":
        go(nav[0]);
        break;
      case "End":
      case "PageDown":
        go(nav.at(-1));
        break;
      case "ArrowRight":
        if (cur?.kind === "submenu" && !cur.disabled) openSub(active, true);
        break;
      case "ArrowLeft":
        if (level > 0) onExitLeft?.();
        break;
      case "Enter":
      case " ":
        if (active >= 0) select(active);
        break;
      case "Escape":
      case "Tab":
        onClose();
        break;
      default:
        if (e.key.length !== 1) return;
        if (!e.ctrlKey && !e.metaKey && !e.altKey) {
          typeahead(e.key);
          break;
        }
        onClose(); // a shortcut: the keyboard is back first, so that a dialog it opens knows where to return it
        return;
    }
    e.preventDefault();
    e.stopPropagation();
  };

  const activeEntry = entries[active];
  const reason = activeEntry && navigable(activeEntry) && activeEntry.disabled ? activeEntry.disabled : null;
  const rowId = (i: number) => `${uid}-r${i}`;

  return (
    <div
      ref={listRef}
      role="menu"
      tabIndex={-1}
      aria-activedescendant={active >= 0 ? rowId(active) : undefined}
      onKeyDown={onKey}
      onPointerLeave={() => {
        clearTimeout(timersRef.current.safe);
        if (!sub) setActive(-1);
      }}
      className={cn("k-no-ring flex flex-col outline-none", className)}
    >
      {entries.map((e, i) => {
        if (e.kind === "separator") return <hr key={i} className="mx-2 my-1 h-px shrink-0 border-0 bg-line" />;
        if (e.kind === "label")
          return (
            <div key={i} role="presentation" className="truncate px-2 pt-1.5 pb-0.5 text-2xs font-medium text-fg-subtle">
              {e.label}
            </div>
          );
        const on = i === active;
        const disabled = !!e.disabled;
        const Icon = e.icon;
        const checked = e.kind === "item" ? e.checked : undefined;
        const danger = e.kind === "item" && e.danger;
        return (
          // Keyboard is handled on the role=menu container (aria-activedescendant pattern).
          // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions
          <div
            key={e.kind === "item" && e.id ? e.id : `${i}-${e.label}`}
            id={rowId(i)}
            ref={(el) => {
              rowsRef.current[i] = el;
            }}
            role={checked !== undefined ? "menuitemcheckbox" : "menuitem"}
            aria-checked={checked}
            aria-disabled={disabled || undefined}
            aria-haspopup={e.kind === "submenu" ? "menu" : undefined}
            aria-expanded={e.kind === "submenu" ? sub?.index === i : undefined}
            aria-describedby={on && reason ? `${uid}-reason` : undefined}
            data-highlighted={on || undefined}
            data-danger={danger || undefined}
            onPointerMove={(ev) => ev.pointerType !== "touch" && onRowMove(i, ev)}
            onPointerLeave={(ev) => {
              if (e.kind === "submenu") exitRef.current = { x: ev.clientX, y: ev.clientY };
            }}
            onPointerUp={(ev) => {
              // press-drag-release selection (mouse); plain clicks go through onClick
              if (ev.pointerType === "mouse" && movedRef.current && ev.button === 0) select(i);
            }}
            onClick={() => select(i)}
            className={cn(
              "relative flex shrink-0 cursor-default items-center gap-2 rounded-sm px-2 text-[13px] leading-none outline-none",
              rowH,
              "transition-colors duration-[calc(60ms*var(--k-dur,1))]",
              disabled ? "text-fg-faint" : danger ? "text-danger" : "text-fg",
              on && !disabled && (danger ? "bg-danger/15" : "bg-tint/[0.08]"),
              on && disabled && "bg-tint/[0.03]",
              flash === i && "k-menu-flash",
            )}
          >
            {hasIcons && (
              <span className={cn("grid size-4 shrink-0 place-items-center", !disabled && !danger && !on && "text-fg-muted")}>
                {checked ? <Check size={14} strokeWidth={2.2} /> : Icon ? <Icon size={14} strokeWidth={1.8} /> : null}
              </span>
            )}
            <span className="min-w-0 flex-1 truncate py-1">{e.label}</span>
            {e.kind === "item" && e.shortcut && <Kbd keys={e.shortcut} className={cn("ml-4", disabled && "opacity-50")} />}
            {e.kind === "submenu" && <ChevronRight aria-hidden size={14} className="-mr-1 ml-3 shrink-0 text-fg-subtle" />}
          </div>
        );
      })}
      {nav.length === 0 && <div className="px-2 py-1.5 text-[13px] text-fg-subtle">No actions</div>}
      {sub &&
        entries[sub.index]?.kind === "submenu" &&
        createPortal(
          <MenuPopup
            key={sub.index}
            anchor={sub.anchor}
            entries={(entries[sub.index] as Sub).items}
            keyboard={sub.keyboard}
            level={level + 1}
            onClose={onClose}
            elRef={subElRef}
            onExitLeft={() => {
              setSub(null);
              listRef.current?.focus({ preventScroll: true });
            }}
            onPointerEnter={() => {
              clearTimeout(timersRef.current.safe);
              setActive(sub.index);
            }}
          />,
          document.body,
        )}
      {reason && <ReasonBubble key={`${active}-${reason}`} id={`${uid}-reason`} reason={reason} rowsRef={rowsRef} index={active} containerRef={containerRef ?? listRef} />}
    </div>
  );
}

/** Why a highlighted row is disabled, in a small bubble beside the menu. Compact, and reachable by keyboard. */
function ReasonBubble({
  id,
  reason,
  rowsRef,
  index,
  containerRef,
}: {
  id: string;
  reason: string;
  rowsRef: { current: (HTMLElement | null)[] };
  index: number;
  containerRef: { current: HTMLElement | null };
}) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    const row = rowsRef.current[index];
    const box = containerRef.current;
    if (!el || !row || !box) return;
    const r = row.getBoundingClientRect();
    const m = box.getBoundingClientRect();
    const right = m.right + 6 + el.offsetWidth <= window.innerWidth - 8;
    el.style.top = `${r.top + r.height / 2}px`;
    el.style.left = right ? `${m.right + 6}px` : `${m.left - 6 - el.offsetWidth}px`;
    el.style.transformOrigin = right ? "left center" : "right center";
    el.style.visibility = "visible";
  }, [index, rowsRef, containerRef]);
  return createPortal(
    <div
      ref={ref}
      id={id}
      role="tooltip"
      {...{ [MENU_ATTR]: "" }}
      style={{ position: "fixed", left: 0, top: 0, visibility: "hidden", zIndex: 80 }}
      className="k-reason pointer-events-none max-w-60 -translate-y-1/2 rounded-sm bg-surface-3 px-2 py-1 text-xs leading-4 text-fg-muted shadow-pop"
    >
      {reason}
    </div>,
    document.body,
  );
}

// ---------------------------------------------------------------- trigger wiring (used by ./dropdown.tsx)

export interface TriggerOpen {
  /** Each opening is a menu of its own: one that still fades out has run its choice and takes no keys. */
  id: number;
  keyboard: boolean;
  last: boolean;
  anchor: Anchor;
  /** What `get` answered. */
  entries?: MenuEntry[];
}

/**
 * Wires a trigger element to a popup menu: mouse press opens it (and
 * press-drag-release selects), Enter/Space/ArrowDown/ArrowUp open it focused.
 * `get` is asked for the entries as it opens.
 */
export function useMenuTrigger(trigger: ReactElement, side: Side, align: Align, get?: () => MenuEntry[]) {
  const [open, setOpen] = useState<TriggerOpen | null>(null);
  const triggerRef = useRef<HTMLElement | null>(null);
  const show = (keyboard: boolean, last = false) => {
    const r = triggerRef.current?.getBoundingClientRect();
    if (r) setOpen({ id: ++seq, keyboard, last, entries: get?.(), anchor: { kind: "rect", rect: r, side, align, gap: 4 } });
  };
  const close = () => {
    setOpen(null);
    restoreFocus(triggerRef.current);
  };
  // useRender merges our props and ref with the trigger's own (handlers are chained).
  const el = useRender({
    render: trigger,
    ref: triggerRef,
    props: {
      "aria-haspopup": "menu",
      "aria-expanded": !!open,
      onPointerDown: (e: ReactPointerEvent<HTMLElement>) => {
        if (e.pointerType !== "mouse" || e.button !== 0 || e.defaultPrevented) return;
        e.preventDefault(); // the menu takes focus; avoid a focus flash on the trigger
        if (open) close();
        else show(false);
      },
      onClick: (e: ReactMouseEvent<HTMLElement>) => {
        const type = (e.nativeEvent as PointerEvent).pointerType;
        if (e.detail === 0 || type === "touch" || type === "pen") {
          if (open) close();
          else show(e.detail === 0);
        }
      },
      onKeyDown: (e: ReactKeyboardEvent<HTMLElement>) => {
        if (e.key === "ArrowDown" || e.key === "ArrowUp") {
          e.preventDefault();
          show(true, e.key === "ArrowUp");
        }
      },
    },
  });
  return { el, open, close, triggerRef };
}

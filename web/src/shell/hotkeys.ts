// Keyboard engine for every registered Action. Chords: modifiers + one key
// (["mod","k"], ["shift","r"], ["?"]). Sequences: two plain keys pressed in
// turn (["g","c"]), like Linear and GitHub. Single-key shortcuts are skipped
// while typing and when ui.shortcuts.enabled is off. Actions read a.shortcut on
// every keydown, so getter shortcuts bound to settings (lib/binding.ts) apply live.
import { actionCtx, allActions, type Action } from "@/actions/registry";
import { getSetting } from "@/settings/store";

const MODS = new Set(["mod", "ctrl", "alt", "shift", "meta"]);
export const isMac = typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);

export type Shortcut = string[];

export function isSequence(s: Shortcut): boolean {
  return s.length === 2 && !MODS.has(s[0]!) && !MODS.has(s[1]!);
}

function keyName(e: KeyboardEvent): string {
  const k = e.key;
  if (k === " ") return "space";
  if (k.length === 1) return k.toLowerCase();
  return k.toLowerCase(); // "escape", "backspace", "arrowup", "enter"…
}

/** Does a keydown match a chord? `?` and other shifted symbols match on e.key alone. */
export function matchesChord(e: KeyboardEvent, chord: Shortcut): boolean {
  const mods = chord.filter((k) => MODS.has(k));
  const key = chord.find((k) => !MODS.has(k));
  if (!key) return false;
  const want = {
    mod: mods.includes("mod"),
    ctrl: mods.includes("ctrl"),
    alt: mods.includes("alt"),
    shift: mods.includes("shift"),
    meta: mods.includes("meta"),
  };
  const ctrlWanted = want.ctrl || (!isMac && want.mod);
  const metaWanted = want.meta || (isMac && want.mod);
  if (e.ctrlKey !== ctrlWanted || e.metaKey !== metaWanted) return false;
  if (want.alt !== e.altKey) return false;
  const symbol = key.length === 1 && !/[a-z0-9]/.test(key);
  if (!symbol && want.shift !== e.shiftKey) return false;
  const k = keyName(e);
  if (k === key) return true;
  // Shift+digit reports "!" etc.; compare the physical key too.
  return e.code === `Digit${key}` || e.code === `Key${key.toUpperCase()}`;
}

function typingIn(t: EventTarget | null): boolean {
  const el = t as HTMLElement | null;
  if (!el) return false;
  return el.isContentEditable || el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.tagName === "SELECT";
}

/** Enter and Space press the button or link that has focus; no shortcut takes that away. */
function presses(e: KeyboardEvent): boolean {
  return (e.key === "Enter" || e.key === " ") && !!(e.target as Element | null)?.closest?.("button, a[href], summary");
}

function plain(s: Shortcut) {
  return !s.some((k) => k === "mod" || k === "ctrl" || k === "alt" || k === "meta");
}

let pending: { first: string; at: number } | null = null;
let current: KeyboardEvent | null = null;

/**
 * True while a shortcut fired from a text field is being checked: an action can
 * return a disabled reason so the key falls through to the field (⌘Z → text undo).
 * False outside keydown (palette, menus), where the focused field is incidental.
 */
export function typingNow(): boolean {
  return !!current && typingIn(current.target);
}

function run(a: Action, e: KeyboardEvent) {
  const c = actionCtx();
  if (a.disabled?.(c)) return false;
  e.preventDefault();
  void a.run(c);
  return true;
}

export function handleKeydown(e: KeyboardEvent) {
  if (e.defaultPrevented || e.isComposing) return;
  current = e;
  try {
    dispatch(e);
  } finally {
    current = null;
  }
}

function dispatch(e: KeyboardEvent) {
  const typing = typingIn(e.target);
  const singles = getSetting("ui.shortcuts.enabled");
  const list = allActions().filter((a) => a.shortcut);

  if (pending && Date.now() - pending.at < getSetting("ui.shortcuts.sequence_window") && !typing) {
    const first = pending.first;
    pending = null;
    for (const a of list) {
      const s = a.shortcut!;
      if (isSequence(s) && s[0] === first && keyName(e) === s[1] && run(a, e)) return;
    }
  }
  for (const a of list) {
    const s = a.shortcut!;
    if (isSequence(s)) continue;
    if (plain(s) && (typing || !singles || presses(e))) continue;
    if (matchesChord(e, s) && run(a, e)) return;
  }
  if (!typing && singles && !e.metaKey && !e.ctrlKey && !e.altKey) {
    const k = keyName(e);
    if (list.some((a) => isSequence(a.shortcut!) && a.shortcut![0] === k)) pending = { first: k, at: Date.now() };
  }
}

export function startHotkeys() {
  window.addEventListener("keydown", handleKeydown);
  return () => window.removeEventListener("keydown", handleKeydown);
}

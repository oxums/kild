// Keyboard engine for every registered Action. Chords: modifiers + one key
// (["mod","k"], ["shift","r"], ["?"]). Sequences: two plain keys pressed in
// turn (["g","c"]), like Linear and GitHub. Double taps: one modifier pressed
// twice (["alt","alt"]), like JetBrains' Shift Shift. Single-key shortcuts and
// double taps are off while ui.shortcuts.enabled is off. Actions' shortcuts are
// read on every keydown, so those bound to settings (lib/binding.ts) apply live.
//
// Which key is meant (D456): a letter is the one printed on the key, because
// that is what the sheet shows; the place on the board answers only where the
// key gives no Latin letter (Cyrillic, Greek, Option on macOS). A digit goes by
// its place, as AZERTY needs Shift for it.
import { actionCtx, allActions, shortcutsOf, type Action } from "@/actions/registry";
import { getSetting } from "@/settings/store";

const MODS = new Set(["mod", "ctrl", "alt", "shift", "meta"]);
export const isMac = typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);

export type Shortcut = string[];

export function isSequence(s: Shortcut): boolean {
  return s.length === 2 && !MODS.has(s[0]!) && !MODS.has(s[1]!);
}

/** One modifier, pressed twice: ["alt", "alt"]. */
export function isDoubleTap(s: Shortcut): boolean {
  return s.length === 2 && s[0] === s[1] && MODS.has(s[0]!);
}

function keyName(e: KeyboardEvent): string {
  const k = e.key;
  if (k === " ") return "space";
  if (k.length === 1) return k.toLowerCase();
  return k.toLowerCase(); // "escape", "backspace", "arrowup", "enter"…
}

/** AltGr types characters (@, €, [): it is never a shortcut. Windows reports it as Ctrl+Alt too; Firefox on macOS says it of Option, which is no AltGr. */
const altGr = (e: KeyboardEvent) => !isMac && e.getModifierState("AltGraph");

// Where a layout has no such key without AltGr (or Option types another character), Alt with it goes by its place.
const PLACES: Record<string, string> = { "[": "BracketLeft", "]": "BracketRight" };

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
  if ((want.alt || ctrlWanted) && altGr(e)) return false;
  const symbol = key.length === 1 && !/[a-z0-9]/.test(key);
  if (!symbol && want.shift !== e.shiftKey) return false;
  const k = keyName(e);
  if (/^[0-9]$/.test(key)) return e.code === `Digit${key}` || (k === key && !(want.alt && e.code.startsWith("Numpad"))); // Alt and the number pad type characters on Windows
  if (k === key) return true;
  if (/^[a-z]$/.test(key)) return !/^[a-z]$/.test(k) && e.code === `Key${key.toUpperCase()}`;
  return want.alt && want.shift === e.shiftKey && e.code !== "" && e.code === PLACES[key];
}

/** Whether keys pressed there write text. */
export function typingIn(t: EventTarget | null): boolean {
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
  if (e.repeat && a.toggle) return true; // held down, it would open and close in turn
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

/** Alt alone with a key: what a terminal, a code editor or a dialog keeps for itself, and on macOS what types a letter. */
const altOnly = (s: Shortcut) => s.includes("alt") && plain(s.filter((k) => k !== "alt"));
const keepsKeys = (t: EventTarget | null) => !!(t as Element | null)?.closest?.("[data-keeps-keys], .cm-editor");
/** While a dialog is open the page behind it is out of reach: only the palette, the list of shortcuts and undo answer. */
const besideModal = (a: Action) => a.group === "View" || a.group === "Edit";
const modalOpen = () => !!document.querySelector("[data-modal]:not([data-closed]):not([data-ending-style])");

function dispatch(e: KeyboardEvent) {
  const typing = typingIn(e.target);
  const singles = getSetting("ui.shortcuts.enabled");
  const modal = modalOpen();
  const list = allActions().flatMap((a) => (modal && !besideModal(a) ? [] : shortcutsOf(a).map((s) => ({ a, s }))));

  if (pending && Date.now() - pending.at < getSetting("ui.shortcuts.sequence_window") && !typing) {
    const first = pending.first;
    pending = null;
    for (const { a, s } of list) if (isSequence(s) && s[0] === first && keyName(e) === s[1] && run(a, e)) return;
  }
  const noAlt = e.altKey && (keepsKeys(e.target) || (isMac && typing) || modal);
  for (const { a, s } of list) {
    if (isSequence(s)) continue;
    if (plain(s) && (typing || !singles || presses(e))) continue;
    if (noAlt && altOnly(s)) continue;
    if (matchesChord(e, s) && run(a, e)) {
      if (altOnly(s)) altUsed = true;
      return;
    }
  }
  if (!typing && singles && !e.metaKey && !e.ctrlKey && !e.altKey) {
    const k = keyName(e);
    if (list.some(({ s }) => isSequence(s) && s[0] === k)) pending = { first: k, at: Date.now() };
  }
}

// ---- double taps ----

const TAPS: Record<string, string> = { Alt: "alt", Control: "ctrl", Shift: "shift", Meta: "meta" };
/** A modifier's clean taps: pressed and let go with nothing else in between. at: when the first one went down. */
let tap: { key: string; at: number; down: boolean; second: boolean } | null = null;
/** An Alt chord just ran: letting go of Alt must not open the browser's menu. */
let altUsed = false;

const tapsOf = (key: string) => {
  const is = (k: string) => k === key || (k === "mod" && key === (isMac ? "meta" : "ctrl"));
  return allActions().filter((a) => shortcutsOf(a).some((s) => isDoubleTap(s) && is(s[0]!)));
};
const tapsAllowed = (t: EventTarget | null) => getSetting("ui.shortcuts.enabled") && !keepsKeys(t) && !modalOpen();

/** Firefox and Chrome move the focus to their menu when Alt is pressed alone (Windows, Linux). */
const keepMenuShut = (e: KeyboardEvent) => {
  if (!isMac && e.key === "Alt" && (altUsed || (tapsAllowed(e.target) && tapsOf("alt").length))) e.preventDefault();
};

function tapDown(e: KeyboardEvent) {
  const key = TAPS[e.key];
  const alone = [e.altKey, e.ctrlKey, e.shiftKey, e.metaKey].filter(Boolean).length <= 1;
  if (!key || e.repeat || !alone || altGr(e)) return void (tap = null);
  const now = Date.now();
  const second = tap?.key === key && !tap.down && now - tap.at <= getSetting("ui.shortcuts.double_tap_window");
  tap = { key, at: now, down: true, second };
  if (key === "alt") altUsed = false;
  keepMenuShut(e);
}

function tapUp(e: KeyboardEvent) {
  keepMenuShut(e);
  if (e.key === "Alt") altUsed = false;
  if (!tap || TAPS[e.key] !== tap.key) return void (tap = null);
  if (!tap.second) return void (tap.down = false);
  const { key, at } = tap;
  tap = null;
  if (!tapsAllowed(e.target) || Date.now() - at > getSetting("ui.shortcuts.double_tap_window")) return; // held, not tapped
  for (const a of tapsOf(key)) if (run(a, e)) return;
}

const noTap = () => void (tap = null);

export function startHotkeys() {
  noTap();
  const off = new AbortController();
  const on = (target: EventTarget, type: string, f: (e: never) => void, capture = true) => target.addEventListener(type, f as EventListener, { capture, passive: type === "wheel", signal: off.signal });
  on(window, "keydown", handleKeydown, false);
  // Before anything on the page: a key that a menu or a field keeps still ends a tap.
  on(window, "keydown", tapDown);
  on(window, "keyup", tapUp);
  for (const type of ["pointerdown", "wheel", "blur"]) on(window, type, noTap);
  return () => off.abort();
}

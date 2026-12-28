// The screen page without React: sizes, the keys a browser keeps for itself,
// what a phone's keyboard typed, and why a screen went away. Tested in
// logic.test.ts.
import type { ViewerEnd } from "./viewer";

export interface Size {
  width: number;
  height: number;
}

/** How large a pixel of the machine is drawn. Fitted, the whole screen is in the window; zoom is a pinch on top of that. */
export function scaleOf(screen: Size, room: Size, fit: boolean, zoom: number): number {
  if (!screen.width || !screen.height || !room.width || !room.height) return 1;
  return (fit ? Math.min(room.width / screen.width, room.height / screen.height) : 1) * zoom;
}

/** The screen to ask the machine for: the window's size, but not a phone's. */
export const wantedSize = (room: Size, least: Size): Size => ({ width: Math.max(Math.round(room.width), least.width), height: Math.max(Math.round(room.height), least.height) });

export interface KeyCombo {
  label: string;
  codes: string[];
}
/** The ones that a browser or the system around it keeps for itself. */
export const COMBOS: KeyCombo[] = [
  { label: "Ctrl + Alt + Del", codes: ["ControlLeft", "AltLeft", "Delete"] },
  { label: "Alt + Tab", codes: ["AltLeft", "Tab"] },
  { label: "Alt + F4", codes: ["AltLeft", "F4"] },
  { label: "Windows key", codes: ["MetaLeft"] },
  { label: "Ctrl + W", codes: ["ControlLeft", "KeyW"] },
  { label: "Ctrl + T", codes: ["ControlLeft", "KeyT"] },
  { label: "Ctrl + N", codes: ["ControlLeft", "KeyN"] },
  { label: "Print Screen", codes: ["PrintScreen"] },
];
/** What a phone's keyboard has no key for. */
export const SINGLE: KeyCombo[] = [
  { label: "Esc", codes: ["Escape"] },
  { label: "Tab", codes: ["Tab"] },
  { label: "↑", codes: ["ArrowUp"] },
  { label: "↓", codes: ["ArrowDown"] },
  { label: "←", codes: ["ArrowLeft"] },
  { label: "→", codes: ["ArrowRight"] },
  { label: "Ctrl + C", codes: ["ControlLeft", "KeyC"] },
  { label: "Ctrl + D", codes: ["ControlLeft", "KeyD"] },
];
export const FUNCTION_KEYS = Array.from({ length: 12 }, (_, i): KeyCombo => ({ label: `F${i + 1}`, codes: [`F${i + 1}`] }));
/** Linux' text consoles; the graphical one is among them. */
export const CONSOLES = Array.from({ length: 7 }, (_, i): KeyCombo => ({ label: `Ctrl + Alt + F${i + 1}`, codes: ["ControlLeft", "AltLeft", `F${i + 1}`] }));

/** Characters that no key of a US keyboard makes: they cannot be typed for you. */
export const untypeable = (text: string): string[] => [...new Set(text.replace(/[\t\r\n -~]/g, ""))];

/** Milliseconds typing takes, about: a key is held for 12 ms, some with Shift around them, and followed by `delay`. */
export const typingTime = (text: string, delay: number) => text.length * (delay + 18);

/** In front of a phone keyboard's field: something for its backspace to delete. */
export const PAD = " ".repeat(16);
/** What happened in a field that went from `was` to `is`: a phone reports no keys, only the text after them. */
export function typedInto(was: string, is: string): { back: number; text: string } {
  let same = 0;
  while (same < was.length && same < is.length && was[same] === is[same]) same++;
  return { back: was.length - same, text: is.slice(same) };
}

export interface Problem {
  title: string;
  text: string;
}
export type Gone = { kind: "again" } | { kind: "moved"; by?: string } | { kind: "failed"; problem: Problem };

/** What to do when a screen's connection ended (the reasons of core/vmdisplay). */
export function goneOf(e: ViewerEnd): Gone {
  const failed = (title: string, text: string): Gone => ({ kind: "failed", problem: { title, text } });
  if (e.why === "too_large")
    return failed(
      "This screen is too large",
      `The machine asked for ${e.width ? `a picture of ${e.width} × ${e.height}` : "more picture memory"} than this page gives it, so it was disconnected before it could slow your browser down. Set a smaller resolution in the machine, or raise ui.vm_display.max_pixels.`,
    );
  const reason = e.reason ?? "";
  if (reason === "taken_over" || reason.startsWith("taken_over:")) return { kind: "moved", by: reason.slice("taken_over:".length) || undefined };
  if (reason === "no_access") return failed("You can't use this screen any more", "Your access to this environment changed, or your sign-in ended. The machine runs on. Ask an admin of the project for the editor role, or sign in again.");
  if (reason === "terminal_off") return failed("The screen is switched off here", "Somebody switched the terminal and the screen of machines off in this environment (terminal.enabled). The machine runs on. An admin can switch them on again.");
  if (reason === "time_up") return failed("Your time at this screen is up", "One session lasts as long as terminal.max_duration says. The machine runs on: connect again to go on.");
  if (reason === "bad_channel") return failed("The screen can't be shown", "The machine's screen speaks in a way this page does not know. Reload the page; if that does not help, use the console.");
  return { kind: "again" };
}

/** Connected again and again, and nothing was ever shown. */
export const noPicture = (e: ViewerEnd): Problem =>
  e.reason === "no_answer"
    ? { title: "The screen does not answer", text: "The machine hangs up before it shows anything. Its console may still work. If this never worked on this server, its QEMU lacks SPICE: sudo apt-get install -y qemu-system-modules-spice && sudo systemctl restart incus, then restart the machine." }
    : { title: "No picture arrives", text: "The server connects, but nothing of the screen gets through. Most often a proxy before Kild lets no WebSockets pass: let it pass Upgrade on /v1/." };

/** The pause before the nth try in a row, in ms. */
export const pause = (first: number, attempt: number) => Math.min(first * 2 ** Math.max(0, attempt - 1), Math.max(first, 15_000));

/** build-box-2026-12-28-141503.png */
export const pictureName = (machine: string, at: Date) => {
  const two = (n: number) => String(n).padStart(2, "0");
  const slug = machine.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "") || "screen";
  return `${slug}-${at.getFullYear()}-${two(at.getMonth() + 1)}-${two(at.getDate())}-${two(at.getHours())}${two(at.getMinutes())}${two(at.getSeconds())}.png`;
};

/** What Kild opens; the server refuses every other channel too (core/vmdisplay). */
const CHANNELS = new Set([2 /* display */, 3 /* inputs */, 4 /* cursor */]);
/** The list of channels without those Kild does not open. */
export function wanted(list: ArrayBuffer): ArrayBuffer {
  const from = new DataView(list);
  const n = Math.min(from.getUint32(0, true), (list.byteLength - 4) >> 1);
  const keep: number[] = [];
  for (let i = 0; i < n; i++) {
    const type = from.getUint8(4 + 2 * i);
    const id = from.getUint8(5 + 2 * i);
    if (CHANNELS.has(type) && id === 0 && !keep.includes(type)) keep.push(type);
  }
  const out = new DataView(new ArrayBuffer(4 + 2 * keep.length));
  out.setUint32(0, keep.length, true);
  keep.forEach((type, i) => out.setUint8(4 + 2 * i, type));
  return out.buffer;
}

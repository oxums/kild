// The shortcuts with Alt (D456): chords on every kind of keyboard, the double
// tap, and who keeps Alt for themselves.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { registerActions, shortcutsOf } from "@/actions/registry";
import { putResolved } from "@/settings/store";
import { handleKeydown, isDoubleTap, isSequence, matchesChord, startHotkeys } from "./hotkeys";

const ran: string[] = [];
const putSettings = (v: Record<string, unknown>) => Object.entries(v).forEach(([key, value]) => putResolved({ key, value, chain: [] } as never));
registerActions([
  { id: "t.assistant", title: "Assistant", group: "Test", shortcut: ["mod", "j"], also: ["ui.shortcuts.assistant"], run: () => void ran.push("assistant") },
  { id: "t.canvas", title: "Canvas", group: "Test", shortcut: ["g", "c"], also: ["ui.shortcuts.canvas"], run: () => void ran.push("canvas") },
  { id: "t.bell", title: "Bell", group: "Test", shortcut: ["alt", "n"], toggle: true, run: () => void ran.push("bell") },
  { id: "t.sheet", title: "Shortcuts", group: "View", shortcut: ["mod", "k"], run: () => void ran.push("palette") },
  { id: "t.nextEnv", title: "Next", group: "Test", shortcut: ["alt", "]"], also: ["ui.shortcuts.next_environment"], run: () => void ran.push("env") },
]);

const ev = (init: KeyboardEventInit) => new KeyboardEvent("keydown", { cancelable: true, bubbles: true, ...init });
const alt = (key: string, code: string, more: KeyboardEventInit = {}) => ev({ key, code, altKey: true, ...more });

let stop: () => void;
let on: HTMLElement;
const add = (html: string) => {
  document.body.innerHTML = html;
  on = document.body.querySelector<HTMLElement>("[data-here]") ?? document.body;
};
const send = (type: "keydown" | "keyup", init: KeyboardEventInit) => {
  const e = new KeyboardEvent(type, { bubbles: true, cancelable: true, ...init });
  on.dispatchEvent(e);
  return e;
};
const down = (key = "Alt", more: KeyboardEventInit = {}) => send("keydown", { key, code: "AltLeft", altKey: true, ...more });
const up = (key = "Alt") => send("keyup", { key, code: "AltLeft" });
const wait = (ms: number) => void vi.advanceTimersByTime(ms);
const tap = () => (down(), wait(40), up(), wait(60));

beforeEach(() => {
  vi.useFakeTimers();
  ran.length = 0;
  add("");
  stop = startHotkeys();
});
afterEach(() => {
  stop();
  putSettings({ "ui.shortcuts.enabled": true });
  vi.useRealTimers();
});

describe("chords with Alt", () => {
  it("go by the letter on the key", () => {
    expect(matchesChord(alt("a", "KeyQ"), ["alt", "a"])).toBe(true); // AZERTY
    expect(matchesChord(alt("q", "KeyA"), ["alt", "a"])).toBe(false);
    expect(matchesChord(alt("d", "KeyH"), ["alt", "d"])).toBe(true); // Dvorak
    expect(matchesChord(alt("e", "KeyD"), ["alt", "d"])).toBe(false);
  });
  it("go by its place where the key has no Latin letter", () => {
    expect(matchesChord(alt("т", "KeyN"), ["alt", "n"])).toBe(true); // Russian
    expect(matchesChord(alt("Dead", "KeyN"), ["alt", "n"])).toBe(true); // Option+N on macOS
  });
  it("take a digit by its place, and leave the number pad to Windows' character codes", () => {
    expect(matchesChord(alt("&", "Digit1"), ["alt", "1"])).toBe(true); // AZERTY without Shift
    expect(matchesChord(alt("1", "Numpad1"), ["alt", "1"])).toBe(false);
  });
  it("find [ and ] where a layout needs AltGr for them", () => {
    expect(matchesChord(alt("+", "BracketRight"), ["alt", "]"])).toBe(true); // German
    expect(matchesChord(alt("x", "KeyX"), ["alt", "]"])).toBe(false);
  });
  it("are never AltGr, which types characters", () => {
    const windows = ev({ key: "ń", code: "KeyN", ctrlKey: true, altKey: true, modifierAltGraph: true });
    const linux = ev({ key: "ń", code: "KeyN", altKey: true, modifierAltGraph: true });
    expect(matchesChord(windows, ["alt", "n"])).toBe(false);
    expect(matchesChord(windows, ["mod", "alt", "n"])).toBe(false);
    expect(matchesChord(linux, ["alt", "n"])).toBe(false);
  });
  it("run beside the shortcut the action had", () => {
    down();
    expect(send("keydown", { key: "1", code: "Digit1", altKey: true }).defaultPrevented).toBe(true);
    up();
    send("keydown", { key: "g" });
    send("keydown", { key: "c" });
    expect(ran).toEqual(["canvas", "canvas"]);
  });
  it("keep the browser's address bar and menu shut", () => {
    down();
    expect(send("keydown", { key: "d", code: "KeyD", altKey: true }).defaultPrevented).toBe(true); // Alt+D
    expect(up().defaultPrevented).toBe(true);
    expect(ran).toEqual(["env"]);
  });
  it("work in a text field, which types nothing with Alt off macOS", () => {
    add("<input data-here>");
    send("keydown", { key: "1", code: "Digit1", altKey: true });
    expect(ran).toEqual(["canvas"]);
  });
  it.each([
    ["a terminal", "<div data-keeps-keys><textarea data-here></textarea></div>"],
    ["the code editor", "<div class=cm-editor><div data-here></div></div>"],
    ["an open dialog", "<div data-modal><input data-here></div>"],
  ])("are left alone in %s, and so is the double tap", (_, html) => {
    add(html);
    expect(send("keydown", { key: "1", code: "Digit1", altKey: true }).defaultPrevented).toBe(false);
    tap();
    expect(down().defaultPrevented).toBe(false);
    up();
    expect(ran).toEqual([]);
  });
  it("wait no longer once the dialog is closing", () => {
    add("<div data-modal data-ending-style></div>");
    send("keydown", { key: "1", code: "Digit1", altKey: true });
    expect(ran).toEqual(["canvas"]);
  });
});

describe("Alt pressed twice", () => {
  it("is its own kind of shortcut", () => {
    expect(isDoubleTap(["alt", "alt"])).toBe(true);
    expect(isSequence(["alt", "alt"])).toBe(false);
    expect(isDoubleTap(["g", "g"])).toBe(false);
    expect(matchesChord(ev({ key: "Alt", altKey: true }), ["alt", "alt"])).toBe(false);
    expect(shortcutsOf({ id: "x", title: "x", group: "x", also: ["ui.shortcuts.assistant"], run: () => {} })).toEqual([["alt", "alt"]]);
  });
  it("runs on the second release, with the browser's menu shut", () => {
    expect(down().defaultPrevented).toBe(true);
    expect(up().defaultPrevented).toBe(true);
    wait(100);
    down();
    expect(ran).toEqual([]);
    up();
    expect(ran).toEqual(["assistant"]);
    tap(); // a third one starts over
    expect(ran).toEqual(["assistant"]);
  });
  it("works in a text field", () => {
    add("<textarea data-here></textarea>");
    tap();
    tap();
    expect(ran).toEqual(["assistant"]);
  });
  it("has ui.shortcuts.double_tap_window for the second press", () => {
    tap();
    wait(301); // 401 ms after the first
    tap();
    expect(ran).toEqual([]);
    putSettings({ "ui.shortcuts.double_tap_window": 800 });
    wait(2000);
    tap();
    wait(500);
    tap();
    putSettings({ "ui.shortcuts.double_tap_window": 400 });
    expect(ran).toEqual(["assistant"]);
  });
  it.each<[string, () => void]>([
    ["another key between", () => (tap(), send("keydown", { key: "x", code: "KeyX" }), send("keyup", { key: "x" }), tap())],
    ["a chord first", () => (down(), send("keydown", { key: "Shift", altKey: true, shiftKey: true }), up("Shift"), up(), tap())],
    ["the mouse between", () => (down(), on.dispatchEvent(new Event("pointerdown", { bubbles: true })), up(), tap())],
    ["the wheel between", () => (tap(), on.dispatchEvent(new Event("wheel", { bubbles: true })), tap())],
    ["a key held down", () => (down(), down("Alt", { repeat: true }), down("Alt", { repeat: true }), up(), tap())],
    ["another window between (Alt+Tab and back)", () => (down(), window.dispatchEvent(new Event("blur")), wait(50), up(), tap())],
    ["AltGr", () => (down("AltGraph"), up("AltGraph"), down("AltGraph"), up("AltGraph"))],
    ["two different modifiers", () => (tap(), down("Control", { altKey: false, ctrlKey: true }), up("Control"))],
  ])("is not %s", (_, act) => {
    act();
    expect(ran).toEqual([]);
  });
  it("sees a key that a field kept for itself", () => {
    add("<input data-here>");
    on.addEventListener("keydown", (e) => e.key === "x" && e.stopPropagation());
    down();
    send("keydown", { key: "x", altKey: true });
    up();
    tap();
    expect(ran).toEqual([]);
  });
  it("is off with the single keys (ui.shortcuts.enabled), the chords are not", () => {
    putSettings({ "ui.shortcuts.enabled": false });
    expect(down().defaultPrevented).toBe(false); // the browser's menu opens as ever
    up();
    tap();
    expect(ran).toEqual([]);
    send("keydown", { key: "1", code: "Digit1", altKey: true });
    expect(ran).toEqual(["canvas"]);
  });
});

describe("what the review of D456 found", () => {
  it("opens or closes once while the key is held", () => {
    handleKeydown(alt("n", "KeyN"));
    handleKeydown(alt("n", "KeyN", { repeat: true }));
    handleKeydown(alt("n", "KeyN", { repeat: true }));
    expect(ran).toEqual(["bell"]);
  });
  it("does nothing behind an open dialog, but the palette opens", () => {
    add('<div data-modal><button data-here>Create</button></div>');
    send("keydown", { key: "g", code: "KeyG" });
    send("keydown", { key: "c", code: "KeyC" });
    send("keydown", { key: "j", code: "KeyJ", ctrlKey: true });
    expect(ran).toEqual([]);
    send("keydown", { key: "k", code: "KeyK", ctrlKey: true });
    expect(ran).toEqual(["palette"]);
  });
  it("takes a second press that is held for no tap", () => {
    tap();
    down();
    wait(3000);
    up();
    expect(ran).toEqual([]);
  });
  it("leaves Alt with Shift and a bracket alone", () => {
    expect(matchesChord(alt("{", "BracketLeft", { shiftKey: true }), ["alt", "["])).toBe(false);
  });
});

describe("on macOS", () => {
  it("Option types letters in a text field, and is a shortcut anywhere else", async () => {
    stop();
    const platform = vi.spyOn(navigator, "platform", "get").mockReturnValue("MacIntel");
    vi.resetModules();
    const mac = await import("./hotkeys");
    const registry = await import("@/actions/registry");
    const got: string[] = [];
    registry.registerActions([{ id: "m.canvas", title: "Canvas", group: "Test", shortcut: ["alt", "1"], also: [["alt", "alt"]], run: () => void got.push("canvas") }]);
    const input = document.body.appendChild(document.createElement("input"));
    window.addEventListener("keydown", mac.handleKeydown);
    input.dispatchEvent(alt("¡", "Digit1"));
    expect(got).toEqual([]);
    document.body.dispatchEvent(alt("¡", "Digit1", { modifierAltGraph: true })); // what Firefox says of Option
    expect(got).toEqual(["canvas"]);
    window.removeEventListener("keydown", mac.handleKeydown);
    const off = mac.startHotkeys();
    on = input;
    tap();
    tap();
    expect(got).toEqual(["canvas", "canvas"]);
    off();
    platform.mockRestore();
    stop = () => {};
  });
});

it("leaves a handled key alone", () => {
  const e = alt("1", "Digit1");
  e.preventDefault();
  handleKeydown(e);
  expect(ran).toEqual([]);
});

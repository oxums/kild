import { describe, expect, it } from "vitest";
import { registerAction } from "@/actions/registry";
import { handleKeydown, isSequence, matchesChord, typingNow } from "./hotkeys";

const ev = (init: KeyboardEventInit) => new KeyboardEvent("keydown", init);

describe("hotkeys", () => {
  it("tells sequences from chords", () => {
    expect(isSequence(["g", "c"])).toBe(true);
    expect(isSequence(["shift", "r"])).toBe(false);
    expect(isSequence(["mod", "k"])).toBe(false);
    expect(isSequence(["?"])).toBe(false);
  });
  it("matches plain and shifted keys", () => {
    expect(matchesChord(ev({ key: "r" }), ["r"])).toBe(true);
    expect(matchesChord(ev({ key: "R", shiftKey: true }), ["r"])).toBe(false);
    expect(matchesChord(ev({ key: "R", shiftKey: true }), ["shift", "r"])).toBe(true);
    expect(matchesChord(ev({ key: "?", shiftKey: true }), ["?"])).toBe(true);
  });
  it("matches mod as ctrl off Mac", () => {
    expect(matchesChord(ev({ key: "k", ctrlKey: true }), ["mod", "k"])).toBe(true);
    expect(matchesChord(ev({ key: "k" }), ["mod", "k"])).toBe(false);
  });
  it("matches mod+shift+z and keeps it apart from mod+z", () => {
    const shiftZ = ev({ key: "Z", code: "KeyZ", ctrlKey: true, shiftKey: true });
    expect(matchesChord(shiftZ, ["mod", "shift", "z"])).toBe(true);
    expect(matchesChord(shiftZ, ["mod", "z"])).toBe(false);
    expect(matchesChord(ev({ key: "z", code: "KeyZ", ctrlKey: true }), ["mod", "shift", "z"])).toBe(false);
    expect(matchesChord(ev({ key: "y", code: "KeyY", ctrlKey: true }), ["ctrl", "y"])).toBe(true);
  });
  it("matches alt+digit by physical key (macOS Option+1 types ¡)", () => {
    expect(matchesChord(ev({ key: "¡", code: "Digit1", altKey: true }), ["alt", "1"])).toBe(true);
    expect(matchesChord(ev({ key: "1", code: "Digit1", altKey: true }), ["alt", "1"])).toBe(true);
    expect(matchesChord(ev({ key: "1", code: "Digit1" }), ["alt", "1"])).toBe(false);
    expect(matchesChord(ev({ key: "™", code: "Digit2", altKey: true }), ["alt", "1"])).toBe(false);
  });
  it("leaves Enter and Space to the button that has focus", () => {
    let ran = 0;
    registerAction({ id: "test.enter", title: "Enter", group: "Test", shortcut: ["enter"], run: () => void ran++ });
    const button = document.createElement("button");
    const card = document.createElement("div");
    document.body.append(button, card);
    document.body.addEventListener("keydown", handleKeydown);
    const press = (el: Element) => el.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    expect(press(button)).toBe(true); // not prevented: the browser clicks it
    expect(ran).toBe(0);
    expect(press(card)).toBe(false);
    expect(ran).toBe(1);
    document.body.removeEventListener("keydown", handleKeydown);
    button.remove();
    card.remove();
  });
  it("tells actions when a shortcut fires from a text field", () => {
    const seen: boolean[] = [];
    registerAction({ id: "test.probe", title: "Probe", group: "Test", shortcut: ["mod", "j"], disabled: () => (seen.push(typingNow()), "no"), run: () => {} });
    const input = document.createElement("input");
    document.body.append(input);
    input.addEventListener("keydown", handleKeydown);
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "j", ctrlKey: true, bubbles: true }));
    document.body.addEventListener("keydown", handleKeydown);
    document.body.dispatchEvent(new KeyboardEvent("keydown", { key: "j", ctrlKey: true }));
    expect(seen).toEqual([true, false]);
    expect(typingNow()).toBe(false);
    input.remove();
    document.body.removeEventListener("keydown", handleKeydown);
  });
});

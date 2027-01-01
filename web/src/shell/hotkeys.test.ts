import { describe, expect, it } from "vitest";
import { registerAction } from "@/actions/registry";
import { handleKeydown, typingNow } from "./hotkeys";

describe("hotkeys", () => {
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

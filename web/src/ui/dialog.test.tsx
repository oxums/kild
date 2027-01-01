// Where the keyboard goes when a dialog closes. A closing dialog gives the keyboard back only once it is gone, and by then
// the next one may be open.
import { act, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it } from "vitest";
import { Dialog } from "./dialog";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root;
let finish: (() => void)[] = [];
const wait = (ms = 40) => act(async () => new Promise((r) => setTimeout(r, ms)));
const button = (name: string) => [...document.querySelectorAll("button")].find((b) => b.textContent === name)!;
const press = async (name: string) => {
  await act(async () => {
    button(name).focus();
    button(name).click();
  });
  await wait();
};
/** The closing animation of whatever closes is through. */
const closed = async () => {
  await act(async () => finish.splice(0).forEach((f) => f()));
  await wait();
};

beforeEach(async () => {
  // jsdom has no animations: a closing dialog stays until closed() here.
  Element.prototype.getAnimations = function () {
    if (!this.hasAttribute("data-ending-style")) return [];
    return [{ finished: new Promise<void>((r) => finish.push(r)), effect: null, playState: "running" } as unknown as Animation];
  };
  function Page() {
    const [first, setFirst] = useState(false);
    const [second, setSecond] = useState(false);
    return (
      <>
        <button type="button" onClick={() => setFirst(true)}>New key</button>
        <Dialog open={first} onOpenChange={setFirst} title="New key">
          <input autoFocus aria-label="Key" />
          <button type="button" onClick={() => setFirst(false)}>Done</button>
          <button type="button" onClick={() => (setFirst(false), setSecond(true))}>Open it to edit</button>
        </Dialog>
        <Dialog open={second} onOpenChange={setSecond} title="Edit">
          <input aria-label="Value" />
        </Dialog>
      </>
    );
  }
  const el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  await act(async () => root.render(<Page />));
});
afterEach(() => {
  act(() => root.unmount());
  finish = [];
  document.body.innerHTML = "";
  delete (Element.prototype as { getAnimations?: unknown }).getAnimations;
});

it("goes back to what opened the dialog, also when a field in it took it at once", async () => {
  await press("New key");
  expect(document.activeElement?.getAttribute("aria-label")).toBe("Key");
  await press("Done");
  await closed();
  expect(document.activeElement).toBe(button("New key"));
});

it("stays in the dialog that the first one led to", async () => {
  await press("New key");
  await press("Open it to edit");
  const edit = document.activeElement?.closest("[role=dialog]");
  expect(edit?.textContent).toContain("Edit");
  await closed();
  expect(document.activeElement?.closest("[role=dialog]")).toBe(edit);
});

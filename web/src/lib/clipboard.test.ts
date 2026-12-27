// A page opened over plain http has no navigator.clipboard: the old way copies.
import { afterEach, expect, it, vi } from "vitest";
import { writeClipboard } from "./clipboard";

const old = document.execCommand;
afterEach(() => {
  document.execCommand = old;
  vi.unstubAllGlobals();
  document.body.replaceChildren();
});

it("copies through a field that is gone afterwards, and gives the focus back", async () => {
  vi.stubGlobal("navigator", {});
  document.body.innerHTML = '<div role="dialog"><button>Copy</button></div>';
  const button = document.querySelector("button")!;
  button.focus();
  let copied = "";
  document.execCommand = () => {
    const f = document.activeElement as HTMLTextAreaElement;
    copied = f.closest("[role=dialog]") ? f.value : "outside the dialog";
    return true;
  };
  await writeClipboard("kild\nmcp");
  expect(copied).toBe("kild\nmcp");
  expect(document.querySelector("textarea")).toBeNull();
  expect(document.activeElement).toBe(button);
});

it("is there for everything that asks navigator.clipboard", async () => {
  document.execCommand = () => true; // jsdom, like a page over plain http, has no clipboard of its own
  await expect(navigator.clipboard.writeText("x")).resolves.toBeUndefined();
  expect(navigator.clipboard.readText).toBeUndefined();
});

it("says so when the browser refuses", async () => {
  vi.stubGlobal("navigator", {});
  document.execCommand = () => false;
  await expect(writeClipboard("x")).rejects.toThrow();
  expect(document.querySelector("textarea")).toBeNull();
});

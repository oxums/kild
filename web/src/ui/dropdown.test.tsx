// Entries given as a function are asked for each time the menu opens: what the
// machine panel's ⋯ menu lists (Start or Stop…) is state React does not see.
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, expect, it, vi } from "vitest";
import { DropdownMenu } from "./dropdown";
import type { MenuEntry } from "./menu-types";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

Element.prototype.scrollIntoView ??= () => {}; // jsdom has none

let root: ReturnType<typeof createRoot> | null = null;
afterEach(() => {
  act(() => root?.unmount());
  document.body.innerHTML = "";
});

it("asks for its entries as it opens", async () => {
  let label = "Stop…";
  const read = (_id: string): MenuEntry[] => [{ kind: "item", label, onSelect: () => {} }];
  function Harness({ id }: { id: string }) {
    const entries = () => read(id);
    return <DropdownMenu entries={entries} trigger={<button type="button">More</button>} />;
  }
  const el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  await act(async () => root!.render(<Harness id="a" />));
  const button = el.querySelector("button")!;
  const rows = () => [...document.querySelectorAll("[role=menuitem]")].map((r) => r.textContent);
  await act(async () => button.click());
  expect(rows()).toEqual(["Stop…"]);
  await act(async () => button.click()); // closes it
  label = "Start";
  await act(async () => button.click());
  expect(rows()).toContain("Start");
});

it("opens a menu that works when its button is pressed again while the last one fades out", async () => {
  const chosen = vi.fn();
  root = createRoot(document.body.appendChild(document.createElement("div")));
  await act(async () => root!.render(<DropdownMenu entries={[{ kind: "item", label: "Stop", onSelect: chosen }]} trigger={<button type="button">More</button>} />));
  const button = document.querySelector("button")!;
  const open = () => document.querySelector("[role=menu]:not([data-closed] *)");
  const choose = () => act(async () => open()!.querySelector<HTMLElement>("[role=menuitem]")!.click());
  const until = async (f: () => boolean) => {
    for (let i = 0; i < 200 && !f(); i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
  };
  await act(async () => button.click());
  await choose();
  await until(() => !open());
  expect(document.querySelector("[data-closed] [role=menu]")).toBeTruthy(); // it still fades out
  await act(async () => button.click());
  await choose();
  await until(() => !open());
  expect(chosen).toHaveBeenCalledTimes(2);
});

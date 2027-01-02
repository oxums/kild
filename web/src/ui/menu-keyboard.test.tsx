// Who has the keyboard once a menu goes: the place it came from, and if that is gone, never what lies behind an open
// dialog and never nobody. A terminal that loads meanwhile takes it from nobody who still uses it.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { takeKeyboard, type TerminalView } from "@/shell-tab/terminal";
import { closeContextMenu, ContextMenuHost, openContextMenu } from "./context-menu";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
Element.prototype.scrollIntoView ??= () => {}; // jsdom has none

let root: Root;
const get = (id: string) => document.getElementById(id)!;
const openMenu = () => act(async () => openContextMenu({ clientX: 5, clientY: 5 }, [{ kind: "item", label: "Open shell", onSelect: () => {} }]));
const menu = () => document.querySelector<HTMLElement>("[role=menu]")!;
const has = () => document.activeElement?.id || document.activeElement?.getAttribute("role") || "nobody";

beforeEach(async () => {
  document.body.innerHTML = '<div id="app"></div><button id="page">Page</button><input id="field"><div id="host"></div>';
  root = createRoot(get("app"));
  await act(async () => root.render(<ContextMenuHost />));
});
afterEach(() => {
  act(closeContextMenu);
  act(() => root.unmount());
  document.body.innerHTML = "";
});

it("is back on the page when the dialog a menu opened over is gone, and in the dialog while one is open", async () => {
  get("page").focus();
  document.body.insertAdjacentHTML("beforeend", '<div id="dialog" data-modal tabindex="-1"><button id="row">Row</button></div>');
  get("row").focus();
  await openMenu();
  expect(has()).toBe("menu");
  get("row").remove(); // somebody else deleted it
  act(closeContextMenu);
  expect(has()).toBe("dialog");

  await openMenu();
  get("dialog").setAttribute("data-ending-style", "");
  act(closeContextMenu);
  expect(has()).toBe("page");
});

it("is back before a shortcut runs that is pressed in the menu", async () => {
  get("page").focus();
  await openMenu();
  const at = vi.fn(has);
  window.addEventListener("keydown", at, { once: true }); // where shell/hotkeys.ts listens: a dialog opens now and looks where the keyboard is
  await act(async () => menu().dispatchEvent(new KeyboardEvent("keydown", { key: "e", ctrlKey: true, shiftKey: true, bubbles: true })));
  expect(at).toHaveReturnedWith("page");
});

it("goes to a terminal that has loaded, unless a menu, a dialog or a field is in use", async () => {
  const focus = vi.fn();
  const takes = () => {
    focus.mockClear();
    takeKeyboard(get("host"), { focus } as unknown as TerminalView);
    return focus.mock.calls.length > 0;
  };
  get("page").focus();
  expect(takes()).toBe(true);
  await openMenu();
  expect(takes()).toBe(false);
  await act(async () => closeContextMenu());
  expect(menu()).not.toBeNull(); // it still fades out: "Open shell" in it led here
  expect(takes()).toBe(true);

  get("field").focus();
  expect(takes()).toBe(false);
  // The dialog that made the sandbox, with Enter in its field: the keyboard is in there until it is gone.
  document.body.insertAdjacentHTML("beforeend", '<div id="dialog" data-modal><input id="name"></div>');
  get("name").focus();
  expect(takes()).toBe(false);
  get("dialog").setAttribute("data-ending-style", "");
  expect(takes()).toBe(true);
});

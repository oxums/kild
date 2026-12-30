// The picker lists the themes of the appearance on screen only. While Kild matches the system the list
// follows it, and one button turns to the other list; a link to the other appearance's setting opens there.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { putResolved } from "@/settings/store";
import { linkedKind, ThemePicker } from "./ThemePicker";
import { startTheme } from "./theme";

const sys = vi.hoisted(() => {
  const fs = new Set<() => void>();
  const dark = { matches: true, addEventListener: (_: string, f: () => void) => fs.add(f), removeEventListener: (_: string, f: () => void) => fs.delete(f) };
  const none = { matches: false, addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, removeListener: () => {} };
  globalThis.matchMedia = ((q: string) => (q.includes("color-scheme") ? dark : none)) as never;
  return { turn: (d: boolean) => ((dark.matches = d), fs.forEach((f) => f())) };
});
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
globalThis.ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
};
Element.prototype.getAnimations ??= () => [];

let el: HTMLElement;
let root: Root;
let stop: () => void;
const put = (key: string, value: unknown) => putResolved({ key, value, source: "override", ref: { scope: "user" } } as never);
/** Waits until exactly these lists are left: the old one fades out first. */
const shows = (...want: string[]) =>
  vi.waitFor(() => expect([...el.querySelectorAll('[role="listbox"]')].map((e) => e.getAttribute("aria-label")).filter((n) => n !== "Theme colour")).toEqual(want));
const render = (focus?: string[]) => act(async () => root.render(<ThemePicker focus={focus && new Set(focus)} />));
const button = (name: string) => [...el.querySelectorAll("button")].find((b) => b.getAttribute("aria-label") === name);
const mode = (name: string) => [...el.querySelectorAll<HTMLElement>('button, [role="radio"]')].find((b) => b.textContent === name)!;
const settle = (f: () => void) => act(async () => (f(), new Promise((r) => setTimeout(r, 20))));

beforeEach(() => {
  setApi(new Proxy({}, { get: (_, k) => async (key: string, value: unknown) => (k === "setSetting" ? { key, value, source: "override", ref: { scope: "user" } } : {}) }) as KildApi);
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
  sys.turn(true);
  put("ui.theme.mode", "dark");
  put("ui.theme.dark", "kild");
  put("ui.theme.light", "kild");
  stop = startTheme();
});
afterEach(() => {
  act(() => root.unmount());
  stop();
  el.remove();
});

it("shows the list of a fixed appearance alone, and none in high contrast", async () => {
  await render();
  await shows("Dark themes");
  expect(button("Show light themes")).toBeUndefined();
  await settle(() => put("ui.theme.mode", "light"));
  await shows("Light themes");
  await settle(() => put("ui.theme.mode", "hc"));
  await shows();
});

it("follows the system, and the button turns to the other list until the system changes", async () => {
  await settle(() => put("ui.theme.mode", "system"));
  await render();
  await shows("Dark themes");
  await settle(() => button("Show light themes")!.click());
  await shows("Light themes");
  expect(el.textContent).toContain("For a light system");
  await settle(() => button("Show dark themes")!.click());
  await shows("Dark themes");
  await settle(() => sys.turn(false));
  await shows("Light themes");
  // Turned by hand, then the system changes: the list of what is on screen, also after changing back.
  await settle(() => button("Show dark themes")!.click());
  await settle(() => sys.turn(true));
  await settle(() => sys.turn(false));
  await shows("Light themes");
});

it("the switch turns a turned list back, once", async () => {
  await settle(() => put("ui.theme.mode", "system"));
  await render();
  await settle(() => button("Show light themes")!.click());
  const seen: string[] = [];
  const mo = new MutationObserver(() => {
    const s = el.querySelector('[data-setting^="ui.theme.dark"], [data-setting^="ui.theme.light"]')?.getAttribute("data-setting") ?? "none";
    if (seen.at(-1) !== s) seen.push(s);
  });
  mo.observe(el, { subtree: true, childList: true, attributes: true });
  await settle(() => mode("High contrast").click());
  await shows();
  expect(seen).not.toContain("ui.theme.dark");
  mo.disconnect();
  await settle(() => put("ui.theme.mode", "system"));
  await settle(() => button("Show light themes")!.click());
  await settle(() => mode("Dark").click());
  await shows("Dark themes");
});

it("opens the list a link asks for, and has the row the link scrolls to", async () => {
  await render(["ui.theme.light"]);
  await shows("Light themes");
  expect(el.querySelector('[data-setting="ui.theme.light"]')).not.toBeNull();
  // The button stays, so the focus does, and it leads back.
  await settle(() => button("Show dark themes")!.click());
  await shows("Dark themes");
  await settle(() => button("Show light themes")!.click());
  await shows("Light themes");
  await render([]);
  await shows("Dark themes");
  await settle(() => put("ui.theme.mode", "hc"));
  await render(["ui.theme.dark"]);
  await shows("Dark themes");
  expect(linkedKind(new Set(["ui.theme.dark", "ui.theme.light"]))).toBeNull();
});

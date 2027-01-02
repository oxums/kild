// The palette over a sheet, and what Enter runs being in view.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { registerAction } from "@/actions/registry";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { setAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { CommandPalette } from "./CommandPalette";
import { setOverlay } from "./overlays";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

it("starts at the best match for every query, and Escape closes nothing but the palette", async () => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Element.prototype.scrollIntoView = vi.fn();
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  registerAction({ id: "test.palette", title: "Water the plants", group: "Test", run: () => {} });
  const el = document.body.appendChild(document.createElement("div"));
  const root = createRoot(el);
  const beside = vi.fn(); // a sheet listens here (Base UI)
  document.addEventListener("keydown", beside);
  setOverlay("palette");
  await act(async () => root.render(<QueryClientProvider client={queryClient}><CommandPalette /></QueryClientProvider>));
  const input = el.querySelector("input")!;
  const list = el.querySelector("[cmdk-list]")!;
  list.scrollTop = 300;
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, "plants");
  await act(async () => input.dispatchEvent(new Event("input", { bubbles: true })));
  expect(el.querySelector('[data-selected="true"]')!.textContent).toContain("Water the plants");
  expect(list.scrollTop).toBe(0);
  await act(async () => input.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true })));
  expect(el.querySelector("[cmdk-list]")).toBeNull();
  expect(beside).not.toHaveBeenCalled();
  document.removeEventListener("keydown", beside);
  act(() => root.unmount());
  el.remove();
});

it("has the keyboard while it is open, and leaves it to the action it runs", async () => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Element.prototype.scrollIntoView = vi.fn();
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  const page = document.body.appendChild(document.createElement("div"));
  page.innerHTML = '<input id="search"><textarea id="message"></textarea><section aria-label="Notifications"><button type="button">Undo</button></section>';
  const message = page.querySelector("textarea")!;
  const toast = page.querySelector("button")!;
  registerAction({ id: "test.write", title: "Write a message", group: "Test", run: () => message.focus() });
  setAppContext({ projectId: "p", envId: "e", view: "canvas", selection: ["pg"] });
  queryClient.setQueryData(qk.env("e"), { resources: [{ id: "pg2", name: "second", kind: "database", icon: { kind: "lucide", value: "database" } }] });
  const el = document.body.appendChild(document.createElement("div"));
  const root = createRoot(el);
  await act(async () => root.render(<QueryClientProvider client={queryClient}><CommandPalette /></QueryClientProvider>));
  const open = () => act(async () => setOverlay("palette"));
  const choose = (name: string) => act(async () => [...el.querySelectorAll<HTMLElement>("[cmdk-item]")].find((i) => i.textContent!.includes(name))!.click());

  await open();
  await act(async () => page.querySelector("input")!.focus()); // a page that arrives under it
  expect(document.activeElement).toBe(el.querySelector("input"));
  await act(async () => toast.focus());
  expect(document.activeElement).toBe(toast);
  await act(async () => toast.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true })));
  expect(el.querySelector("[cmdk-list]")).toBeNull();

  await open();
  await choose("Write a message");
  expect(el.querySelector("[cmdk-list]")).toBeNull();
  expect(document.activeElement).toBe(message);

  // Another resource does not open at the section of the one before.
  await open();
  await choose("second");
  const { search } = vi.mocked(router.navigate).mock.lastCall![0] as unknown as { search(s: object): object };
  expect(JSON.parse(JSON.stringify(search({ sel: "pg", tab: "data", sub: "query" })))).toEqual({ sel: "pg2", tab: "data" });
  act(() => root.unmount());
  el.remove();
  page.remove();
});

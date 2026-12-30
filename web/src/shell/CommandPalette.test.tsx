// The palette over a sheet, and what Enter runs being in view.
import { QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { registerAction } from "@/actions/registry";
import { setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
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

// A page that crashes leaves the rest of the dashboard standing, says what to do
// and leads on; an error of the API says what that said.
import { createMemoryHistory, createRootRoute, createRoute, createRouter, Outlet, RouterProvider } from "@tanstack/react-router";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { PageCrash } from "./PageCrash";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let el: HTMLElement;
let root: Root;
beforeEach(() => {
  vi.spyOn(console, "error").mockImplementation(() => {}); // React reports the crash, which is meant here
  vi.spyOn(console, "warn").mockImplementation(() => {});
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  vi.restoreAllMocks();
});

const crash = async (error: Error) => {
  const top = createRootRoute({
    component: () => (
      <>
        <nav>The bar</nav>
        <Outlet />
      </>
    ),
  });
  const broken = createRoute({
    getParentRoute: () => top,
    path: "/broken",
    component: () => {
      throw error;
    },
  });
  const home = createRoute({ getParentRoute: () => top, path: "/", component: () => <p>Your project</p> });
  const router = createRouter({ routeTree: top.addChildren([broken, home]), history: createMemoryHistory({ initialEntries: ["/broken"] }), defaultErrorComponent: PageCrash });
  await act(async () => root.render(<RouterProvider router={router as never} />));
};

it("stands in for a page that crashed, and leads on", async () => {
  await crash(new TypeError("Cannot read properties of undefined"));
  expect(el.textContent).toContain("The bar");
  expect(el.querySelector("[role=alert]")!.textContent).toMatch(/This page stopped working.*Reload the page.*TypeError: Cannot read properties of undefined/);
  await act(async () => el.querySelector("a")!.click());
  expect(el.textContent).toBe("The barYour project");
});

it("says what the API said", async () => {
  await crash(new ApiError(0, "Can't reach the server", "Check your connection and try again."));
  const text = el.querySelector("[role=alert]")!.textContent;
  expect(text).toContain("Can't reach the serverCheck your connection and try again.");
  expect(text).not.toContain("stopped working");
});

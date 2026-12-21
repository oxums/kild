// The list and the picked request: side by side with room for both, one
// column otherwise, where a request opens over the list and Back or Escape
// returns to its row; and what an empty list says with and without a filter.
import { QueryClientProvider, type InfiniteData, type UseInfiniteQueryResult } from "@tanstack/react-query";
import { act, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "@/app/queryClient";
import { putResolved } from "@/settings/store";
import { Captures, type Filter } from "./Captures";
import type { CapturePage, CaptureSummary } from "./types";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const row = (id: string, path: string): CaptureSummary => ({
  id, path, at: "2026-12-21T10:00:00Z", source: "rule:res_web:/hooks/*", method: "POST", status: 200, durationMs: 12, requestBytes: 10, responseBytes: 2,
  truncated: false, incomplete: false, streamed: false, failed: false, loop: false, replay: false, hops: 0,
});

let el: HTMLDivElement;
let root: Root;
let width = 0;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  vi.stubGlobal("fetch", async () => new Response("{}", { status: 500 }));
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  vi.spyOn(Element.prototype, "clientWidth", "get").mockImplementation(() => width);
  putResolved({ key: "ui.motion.reduce", value: "always", source: "override", ref: { scope: "user" } });
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const settle = async (ms = 0) => act(async () => new Promise((r) => setTimeout(r, ms)));
function Host({ items, start }: { items: CaptureSummary[]; start: Filter }) {
  const [filter, setFilter] = useState(start);
  const data: InfiniteData<CapturePage> = { pages: [{ items, dropped: 0 }], pageParams: [""] };
  const q = { data, isSuccess: true, isPending: false, isError: false, hasNextPage: false, isFetchingNextPage: false } as unknown as UseInfiniteQueryResult<InfiniteData<CapturePage>>;
  return <Captures envId="env" q={q} filter={filter} onFilter={setFilter} canEdit canSend curlBase="https://x" empty={<p>nothing yet</p>} />;
}
const show = async (at: number, items: CaptureSummary[], start: Filter = { status: "", q: "" }) => {
  width = at;
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <Host items={items} start={start} />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
const button = (text: string) => [...el.querySelectorAll("button")].find((b) => b.textContent === text || b.getAttribute("aria-label") === text);
const two = [row("b", "/hooks/new"), row("a", "/hooks/old")];

describe("Captures", () => {
  it("shows the newest request beside the list when there is room", async () => {
    await show(1000, two);
    expect(button("Replay…")).toBeTruthy();
    expect(button("Requests")).toBeUndefined();
    expect(el.querySelector("#capture-b")?.getAttribute("aria-current")).toBe("true");
  });

  it("opens a request over the list in one column, and Escape returns to its row", async () => {
    await show(400, two);
    expect(button("Replay…")).toBeUndefined();
    const old = el.querySelector<HTMLButtonElement>("#capture-a")!;
    await act(async () => old.click());
    expect(button("Replay…")).toBeTruthy();
    expect(old.closest("[inert]")).not.toBeNull();
    const back = button("Requests")!;
    const e = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    await act(async () => back.dispatchEvent(e));
    expect(e.defaultPrevented).toBe(true); // so the panel stays open
    await settle(300);
    expect(button("Replay…")).toBeUndefined();
    expect(document.activeElement?.id).toBe("capture-a");
  });

  it("steps to the newer and older request without going back", async () => {
    await show(400, two);
    await act(async () => el.querySelector<HTMLButtonElement>("#capture-b")!.click());
    expect((button("Newer request") as HTMLButtonElement).disabled).toBe(true);
    await act(async () => button("Older request")!.click());
    expect((button("Older request") as HTMLButtonElement).disabled).toBe(true);
    expect((button("Newer request") as HTMLButtonElement).disabled).toBe(false);
  });

  it("hides the filters while nothing is recorded, and offers to clear a filter that matches nothing", async () => {
    await show(400, []);
    expect(el.textContent).toBe("nothing yet");
    act(() => root.unmount());
    root = createRoot(el);
    await show(400, [], { status: "5xx", q: "" });
    expect(el.textContent).toContain("No requests match");
    await act(async () => button("Clear filter")!.click());
    expect(el.textContent).toBe("nothing yet");
  });
});

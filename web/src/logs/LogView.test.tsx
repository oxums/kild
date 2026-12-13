// Smoke test: the shared log view renders, counts matches, reports a bad
// regex inline, and keeps its filter per view key.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, describe, expect, it } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import type { LogEntry } from "@/live/logs";
import { LogView } from "./LogView";
import { getLogFilter, setLogFilter } from "./store";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
setApi({ shareProviders: async () => [] } as unknown as KildApi);

const lines: LogEntry[] = [
  { seq: 1, timeMs: 1000, stream: "stdout", text: "GET /api 200", deploymentId: "d" },
  { seq: 2, timeMs: 2000, stream: "stderr", text: "Error: boom", deploymentId: "d" },
  { seq: 3, timeMs: 3000, stream: "stdout", text: "GET /health 200", deploymentId: "d" },
];

let root: ReturnType<typeof createRoot> | null = null;
afterEach(() => {
  act(() => root?.unmount());
  document.body.innerHTML = "";
});

async function mount(key: string) {
  const el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  await act(async () => {
    root!.render(
      <QueryClientProvider client={new QueryClient()}>
        <LogView viewKey={key} lines={lines} resourceId="r" name="test" empty="none" />
      </QueryClientProvider>,
    );
  });
  return el;
}

const wait = () => act(() => new Promise((r) => setTimeout(r, 300)));

describe("LogView", () => {
  it("counts matches and shows an invalid regex inline", async () => {
    setLogFilter("a", (f) => ({ ...f, q: "get" }));
    const el = await mount("a");
    await wait();
    expect(el.querySelector('[aria-live="polite"]')?.textContent).toBe("2 / 2");
    await act(async () => setLogFilter("a", (f) => ({ ...f, q: "(", regex: true })));
    expect(el.querySelector('[aria-live="polite"]')?.textContent).toBe("Bad regex");
    expect(el.querySelector('input[aria-label="Search logs"]')?.getAttribute("aria-invalid")).toBe("true");
  });

  it("keeps the filter per view and shows active filters as chips", async () => {
    setLogFilter("b", (f) => ({ ...f, levels: ["error"] }));
    const el = await mount("b");
    expect(getLogFilter("c").levels).toEqual([]);
    expect(el.querySelector('[aria-label="Remove filter Error"]')).not.toBeNull();
  });
});

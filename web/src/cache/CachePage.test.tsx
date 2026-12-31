// The page as it is drawn, on the mock backend: the five tabs and old links,
// a clean-up from preview to done, pins, rules as a draft, and what a person
// without rights, an empty server and an outside BuildKit see.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import type { MockServer } from "@/mock/server";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { CachePage } from "./CachePage";
import { setLayersApi, type LayersApi } from "./layers/api";

const at = vi.hoisted(() => ({ search: {} as Record<string, string | undefined>, hash: "", redraw: (() => {}) as () => void, mock: null as unknown }));
vi.mock("@/app/router", () => ({ router: { navigate: vi.fn() } }));
vi.mock("@tanstack/react-router", async (real) => ({
  ...(await real<object>()),
  useNavigate: () => (o: { search?: Record<string, string | undefined>; hash?: string }) => {
    if (o.search) at.search = o.search;
    if (o.hash !== undefined) at.hash = o.hash;
    at.redraw();
  },
  useSearch: () => at.search,
  useLocation: ({ select }: { select: (l: { hash: string }) => unknown }) => select({ hash: at.hash }),
  Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a>,
}));
vi.mock("@/mock/index", async () => {
  const { MockServer } = await import("@/mock/server");
  return { mockServer: () => (at.mock ??= new MockServer()) };
});
vi.mock("./Overview", () => ({ CacheOverview: () => <p>the overview</p>, PulledImages: () => <p>the pulled images</p> }));
vi.mock("./queries", async (real) => ({ ...(await real<object>()), useCacheUsage: () => ({ data: { instances: [] } }), useToolCaches: () => ({}), useNodeImages: () => ({ data: undefined, isPending: false, isError: true }) }));
vi.mock("@/nodes/queries", async (real) => ({ ...(await real<object>()), useIsAdmin: () => true }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: vi.fn() }));
const live = vi.hoisted(() => new Set<{ topic: string; on: (ev: object) => void }>());
vi.mock("@/live/LiveProvider", async (real) => {
  const { useEffect } = await import("react");
  const useTopic = (topic: string | null, on?: (ev: object) => void) =>
    useEffect(() => {
      if (!topic || !on) return;
      const l = { topic, on };
      live.add(l);
      return () => void live.delete(l);
    });
  return { ...(await real<object>()), useTopic };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

let el: HTMLDivElement;
let root: Root;
let api: LayersApi;

const text = () => document.body.textContent ?? "";
const name = (b: Element) => (b.getAttribute("aria-label") ?? b.textContent ?? "").trim();
const all = (n: string) => [...document.querySelectorAll<HTMLElement>("button,[role=radio],[role=tab]")].filter((b) => name(b).startsWith(n));
const button = (n: string) => all(n)[0];
/** Waits until something is so, and not for a fixed time: a busy machine is slower. */
const until = async (ok: () => unknown, what: string) => {
  for (let i = 0; i < 200; i++) {
    if (ok()) return;
    await act(async () => new Promise((r) => setTimeout(r, 25)));
  }
  throw new Error(`never: ${what}\n${text().slice(0, 600)}`);
};
const click = async (n: string) => {
  await until(() => button(n), `button ${n}`);
  await act(async () => button(n)!.click());
};
const draw = async (search: typeof at.search = {}, mode = "", hash = "") => {
  if (mode) sessionStorage.setItem("kild.mock.layers", mode);
  const { createMockLayers } = await import("@/mock/layers");
  const { mockServer } = await import("@/mock/index");
  const server = mockServer() as MockServer;
  const publish = server.publish.bind(server);
  server.publish = (topic, ...rest) => {
    const ev = publish(topic, ...rest);
    act(() => live.forEach((l) => l.topic === topic && l.on(ev)));
    return ev;
  };
  queryClient.setQueryData(qk.projects, { projects: server.state.projects, environments: server.state.environments } as never);
  api = createMockLayers();
  setLayersApi(api);
  Object.assign(at, { search, hash });
  at.redraw = () =>
    act(() =>
      root.render(
        <QueryClientProvider client={queryClient}>
          <CachePage />
        </QueryClientProvider>,
      ),
    );
  at.redraw();
};

beforeEach(() => {
  // jsdom lays nothing out: every box is as large as a desktop page.
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(private cb: (e: object[]) => void) {}
      observe(target: Element) {
        this.cb([{ target, contentRect: { width: 1200, height: 700 }, contentBoxSize: [{ inlineSize: 1200, blockSize: 700 }], borderBoxSize: [{ inlineSize: 1200, blockSize: 700 }] }]);
      }
      unobserve() {}
      disconnect() {}
    },
  );
  for (const [k, v] of [["clientWidth", 1200], ["offsetWidth", 1200], ["clientHeight", 700], ["offsetHeight", 700]] as const) Object.defineProperty(HTMLElement.prototype, k, { configurable: true, value: v });
  Element.prototype.scrollIntoView = () => {};
  sessionStorage.clear();
  at.mock = null;
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setLayersApi(null);
});

const tile = (n: string) => [...document.querySelectorAll<HTMLElement>("button[data-key]")].find((b) => name(b).startsWith(n));

describe("the tabs", () => {
  it("opens on the map, and each tab has an address", async () => {
    await draw();
    await until(() => tile(".next/cache"), "a tile");
    expect(text()).toContain("example-project");
    await click("Rules");
    expect(at.search.tab).toBe("rules");
    await until(() => text().includes("the first that fits counts"), "the rules");
    await click("Map");
    expect(at.search.tab).toBeUndefined();
  });
  it("has the pulled images in a tab of their own", async () => {
    await draw();
    await until(() => tile(".next/cache"), "a tile");
    await click("Images");
    expect(at.search.tab).toBe("images");
    expect(text()).toContain("the pulled images");
  });
  it("opens old links with a # under Overview", async () => {
    await draw({}, "", "tools");
    await until(() => text().includes("the overview"), "the overview");
  });
  it("moves between tiles with the arrow keys and shows the one it is on", async () => {
    await draw();
    await until(() => tile(".next/cache"), "a tile");
    const first = document.querySelector<HTMLElement>("button[data-key][tabindex='0']")!;
    act(() => first.focus());
    act(() => void first.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft", bubbles: true, cancelable: true })));
    expect(document.activeElement).not.toBe(first);
    expect((document.activeElement as HTMLElement).dataset.key).toBeTruthy();
    expect(document.querySelectorAll("button[data-key][tabindex='0']")).toHaveLength(1);
  });
});

describe("cleaning up", () => {
  it("shows what goes, asks, deletes and says what it freed", async () => {
    await draw({ tab: "cleanup" });
    await until(() => /\d+ of \d+ layers/.test(text()), "the preview");
    const before = (await api.map()).layers;
    await until(() => !(button("Clean up now") as HTMLButtonElement).disabled, "the button");
    await click("Clean up now");
    await until(() => vi.mocked(toast).mock.calls.length, "the toast");
    expect(vi.mocked(confirm).mock.calls[0]![0]).toMatchObject({ danger: true, title: "Delete layers not used for 30 days?" });
    expect(vi.mocked(toast).mock.calls[0]![0]).toMatchObject({ tone: "success" });
    expect((await api.map()).layers).toBeLessThan(before);
  });
  it("has the phrase typed when every layer goes", async () => {
    await draw({ tab: "cleanup" });
    await until(() => document.querySelector("[role=slider][aria-label='Delete layers not used for']"), "the line");
    const line = document.querySelector<HTMLElement>("[role=slider][aria-label='Delete layers not used for']")!;
    act(() => void line.dispatchEvent(new KeyboardEvent("keydown", { key: "Home", bubbles: true, cancelable: true })));
    expect(line.getAttribute("aria-valuetext")).toBe("Everything");
    await until(() => /73 of 73 layers|(\d+) of \1 layers/.test(text()), "all of them");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click("Clean up now");
    await until(() => vi.mocked(confirm).mock.calls.length, "the question");
    expect(vi.mocked(confirm).mock.calls[0]![0].typeToConfirm).toBe("delete everything");
    expect((await api.map()).layers).toBeGreaterThan(0); // no was no
  });
});

describe("keeping", () => {
  it("pins the chosen layer, which then never goes, and takes the pin away again", async () => {
    await draw();
    await until(() => tile(".next/cache"), "a tile");
    await act(async () => tile(".next/cache")!.click());
    await click("Pin");
    await until(() => button("Unpin"), "Unpin");
    expect(name(tile(".next/cache")!)).toContain("kept for good");
    await click("Unpin");
    await until(() => button("Pin"), "Pin");
  });
  it("keeps changed rules as a draft until they are saved", async () => {
    await draw({ tab: "rules" });
    await click("Delete rule");
    await until(() => document.querySelectorAll("li").length === 1, "one rule less");
    expect((await api.rules()).rules).toHaveLength(2);
    await click("Save rules");
    await until(() => vi.mocked(toast).mock.calls.some(([t]) => t.title === "Rules saved"), "saved");
    expect((await api.rules()).rules).toHaveLength(1);
  });
  it("does not lose the draft to a look at another tab, nor to what others save meanwhile", async () => {
    await draw({ tab: "rules" });
    await click("Delete rule");
    await until(() => document.querySelectorAll("li").length === 1, "one rule less");
    await until(() => document.activeElement?.id === "cache-view", "the focus stays on the page: its button is gone");
    await click("Map");
    await until(() => tile(".next/cache"), "a tile");
    const now = await api.rules();
    await api.saveRules({ rules: [{ id: "theirs", kind: "base", never: true }, ...now.rules] });
    await act(async () => void (await queryClient.invalidateQueries({ queryKey: ["layers"] })));
    await click("Rules: changes are not saved");
    await until(() => document.querySelectorAll("li").length === 2, "theirs, and one of the two there were");
    expect(document.querySelector("li")!.getAttribute("aria-label")).toBe("Never delete base images");
    await click("Discard");
    await until(() => document.querySelectorAll("li").length === 3, "as it is saved");
  });
  it("does not offer to delete everything every day", async () => {
    await draw({ tab: "cleanup" });
    await until(() => button("Do this every day") && !(button("Do this every day") as HTMLButtonElement).disabled, "the button");
    act(() => void document.querySelector("[role=slider][aria-label='Delete layers not used for']")!.dispatchEvent(new KeyboardEvent("keydown", { key: "Home", bubbles: true, cancelable: true })));
    expect((button("Do this every day") as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("services", () => {
  it("shows the steps, where the last build stopped reusing, and opens that build", async () => {
    await draw({ tab: "services" });
    await until(() => text().includes("The last build ran again from here."), "the break");
    expect(text()).toContain("src/app/page.tsx");
    const { router } = await import("@/app/router");
    await click("Show the build");
    expect(router.navigate).toHaveBeenCalledWith(expect.objectContaining({ search: expect.objectContaining({ tab: "deployments" }) }));
  });
});

describe("other states", () => {
  it("shows a person without rights their own layers, and nothing to press", async () => {
    await draw({ tab: "rules" }, "member");
    await until(() => text().includes("Only admins of this server change them"), "why not");
    expect((button("Save rules") as HTMLButtonElement).disabled).toBe(true);
    await click("Map");
    await until(() => tile(".next/cache"), "a tile");
    expect(text()).not.toContain("side-quest");
    await act(async () => tile(".next/cache")!.click());
    await until(() => text().includes("Reused"), "the panel");
    expect((button("Delete") as HTMLButtonElement).disabled).toBe(true);
    expect((button("Pin") as HTMLButtonElement).disabled).toBe(true);
  });
  it.each([
    ["empty", "Nothing kept yet"],
    ["outside", "Read only"],
    ["stopped", "Stopped"],
    ["building", "Building"],
    ["error", "Couldn't read the layers"],
  ])("says so when it is %s", async (mode, words) => {
    await draw({}, mode);
    await until(() => text().includes(words), words);
  });
});

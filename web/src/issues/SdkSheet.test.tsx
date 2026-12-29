// Errors from SDKs as they are drawn, on the mock backend: turning them on, the
// test error that arrives by itself, what a stranger sent as text, a missing
// source map, and the source maps of a deployment.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import type { Deployment, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { stage } from "@/panel/ops";
import { putResolved } from "@/settings/store";
import { MockServer } from "@/mock/server";
import { setTeamApi, type TeamApi } from "@/team/api";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setIssuesApi, type IssuesApi } from "./api";
import { ErrorsTab } from "./ErrorsTab";
import { createMockIssues } from "./mock";
import { closeSdk, openSdk } from "./sdk-store";
import { SourceMaps } from "./SourceMaps";

vi.mock("@/app/router", () => ({ router: { navigate: vi.fn(), history: { push: vi.fn() } } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn((p: Promise<unknown>) => p) }) }));
vi.mock("@/panel/ops", async (real) => ({ ...(await real<object>()), stage: vi.fn(async () => null) }));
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
  return { ...(await real<object>()), useTopic, useLiveStatus: () => "open" };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

let el: HTMLDivElement;
let root: Root;
let server: MockServer;
let mock: IssuesApi;

const settle = async () => {
  for (let i = 0; i < 12; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
};
const draw = async (node: React.ReactNode) => {
  act(() => root.render(<QueryClientProvider client={queryClient}>{node}</QueryClientProvider>));
  await settle();
};
const text = () => document.body.textContent ?? "";
const button = (name: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === name || b.getAttribute("aria-label") === name);
const press = async (name: string) => {
  const b = button(name);
  if (!b) throw new Error(`no button ${name} in: ${text().slice(0, 2000)}`);
  act(() => b.click());
  await settle();
};
const resource = (envId: string, id: string) => server.state.resources[envId]!.find((r) => r.id === id) as Resource;
const start = (show = "") => {
  mock = createMockIssues(server, { latency: 0, show });
  setIssuesApi(mock);
};

beforeEach(() => {
  const observer = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
  vi.stubGlobal("ResizeObserver", observer);
  vi.stubGlobal("IntersectionObserver", observer);
  Element.prototype.scrollIntoView = () => {}; // jsdom has neither, and the list and menus use them
  Element.prototype.scrollTo = () => {};
  localStorage.clear();
  sessionStorage.clear();
  server = new MockServer();
  setApi({
    ...({} as KildApi),
    environmentView: async (id: string) => server.view(id),
    settings: async () => ({ defs: [], values: [] }),
    variables: async (id: string) => server.state.variables[id] ?? [],
    projects: async () => ({ projects: server.state.projects, environments: server.state.environments }),
    session: async () => ({ user: server.state.user }),
  } as never);
  setTeamApi({ members: async () => [] } as unknown as TeamApi);
  const publish = server.publish.bind(server);
  server.publish = (topic, kind, key, payload, logged) => {
    for (const l of live) if (l.topic === topic) act(() => l.on({ topic, kind, key, payload }));
    return publish(topic, kind, key, payload, logged);
  };
  start();
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
});
afterEach(() => {
  act(() => {
    closeSdk();
    root.unmount();
  });
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setIssuesApi(null);
});

describe("turning it on", () => {
  it("gives a DSN, sets the variable, and shows the test error as it arrives", async () => {
    await draw(<ErrorsTab envId="env_staging" resource={resource("env_staging", "res_api")} />);
    await press("SDKs");
    expect(text()).toContain("nothing is sent to Sentry");
    expect(text()).not.toContain("SENTRY_DSN");
    act(() => document.querySelector<HTMLElement>("[role=switch]")!.click());
    await settle();
    const { dsn } = await mock.key("res_api");
    expect(text()).toContain(dsn);
    expect(text()).toContain("Nothing since Kild started");
    await press("Set SENTRY_DSN");
    expect(stage).toHaveBeenCalledWith("env_staging", "res_api", { variables: { SENTRY_DSN: dsn } }, "variable");
    await press("Send a test error");
    expect(text()).toContain("It arrived");
    expect(text()).toContain("Last one");
    await press("Show it");
    expect(text()).toContain("KildTestError");
    expect(text()).toContain("Chrome 142 on Windows");
  });
  it("says why there is no DSN, and what to set", async () => {
    start("noaddress");
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    expect(text()).toContain("Set server.public_url");
    expect(button("Send a test error")).toBeUndefined();
  });
  it("says why the browser could not send", async () => {
    start("blocked");
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    await press("Send a test error");
    expect(text()).toContain("Your browser could not send to https://kild.example.com");
    expect(text()).toContain("ad blocker");
  });
  it("asks before it renews or ends a key, and before it replaces a variable", async () => {
    server.state.variables.res_web = [{ name: "SENTRY_DSN", value: "https://x@sentry.example.com/1", sealed: false, scope: "both" }];
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    vi.mocked(confirm).mockResolvedValue(false);
    const was = (await mock.key("res_web")).key;
    await press("Renew…");
    await press("Replace SENTRY_DSN…");
    expect((await mock.key("res_web")).key).toBe(was);
    expect(stage).not.toHaveBeenCalled();
    vi.mocked(confirm).mockResolvedValue(true);
    await press("Renew…");
    expect((await mock.key("res_web")).key).not.toBe(was);
    expect(text()).toContain("The old key works until");
    await press("End it now…");
    expect((await mock.key("res_web")).oldKeyUntil).toBeUndefined();
  });
  it("asks before it replaces a shared SENTRY_DSN", async () => {
    server.state.variables.res_web = [{ name: "SENTRY_DSN", value: "https://x@sentry.example.com/1", sealed: false, scope: "both", shared: true } as never];
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    vi.mocked(confirm).mockResolvedValue(false);
    await press("Replace SENTRY_DSN…");
    expect(confirm).toHaveBeenCalled();
    expect(stage).not.toHaveBeenCalled();
  });
  it("makes a page's address out of what was typed", async () => {
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    const page = document.querySelector<HTMLInputElement>("input[aria-label='Page 1']")!;
    act(() => {
      page.focus();
      page.value = "Pay.example.com/cart?id=1";
      page.blur();
    });
    await settle();
    expect((await mock.key("res_web")).origins).toEqual(["https://pay.example.com"]);
    expect(toast).not.toHaveBeenCalled();
  });
  it("says what to check when the test error does not come", async () => {
    setIssuesApi({ ...mock, sendTest: async () => {} });
    putResolved({ key: "ui.issues.test_wait", value: 40, source: "override", ref: { scope: "user" } });
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    await press("Send a test error");
    await settle();
    expect(text()).toContain("Not here yet");
    expect(text()).toContain("it is not in the list");
    putResolved({ key: "ui.issues.test_wait", value: 15_000, source: "default" });
  });
  it("closes with the page it is on", async () => {
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    expect(text()).toContain("Errors from SDKs");
    await draw(null);
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    expect(document.querySelector("[role=dialog]")).toBeNull();
  });
  it("puts a refused page back and says why", async () => {
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    act(() => openSdk({ envId: "env_prod", serviceId: "res_web" }));
    await settle();
    const page = document.querySelector<HTMLInputElement>("input[aria-label='Page 1']")!;
    act(() => {
      page.focus();
      page.value = "https://*.example.com";
      page.blur();
    });
    await settle();
    expect(toast).toHaveBeenCalledWith(expect.objectContaining({ title: "Couldn't change the allowed pages", description: expect.stringContaining("is not an origin") }));
    expect(document.querySelector<HTMLInputElement>("input[aria-label='Page 1']")!.value).toBe("https://shop.example.com");
  });
});

describe("an error from a browser", () => {
  const open = async (words: string) => {
    await draw(<ErrorsTab envId="env_prod" resource={resource("env_prod", "res_web")} />);
    const row = [...document.querySelectorAll<HTMLElement>("[role=option]")].find((r) => r.textContent!.includes(words))!;
    act(() => row.click());
    await settle();
  };
  it("shows the code, the built place on demand, and strangers' words as text", async () => {
    await open("reading 'amount'");
    expect(text()).toContain("sum += item.price!.amount");
    expect(document.querySelector("[aria-current]")!.textContent).toContain("price!.amount");
    expect(text()).not.toContain("/assets/index-CTMaL58O.js:1:48210");
    await press("Built");
    expect(text()).toContain("/assets/index-CTMaL58O.js:1:48210");
    expect(text()).toContain("GET /api/prices");
    expect(text()).toContain("https://shop.example.com/checkout");
    expect([...document.querySelectorAll("a")].filter((a) => a.href.includes("shop.example.com") || a.href.includes("evil"))).toEqual([]);
    await press("Show all 9");
    await press("6 tags");
    expect(text()).toContain("<img src=x onerror=alert(1)>");
    expect(document.querySelector("img[src=x]")).toBeNull();
  });
  it("says why there is no source map, and leads to them", async () => {
    await open("ChunkLoadError");
    expect(text()).toContain("No source map for 2 scripts.");
    expect(button("Source maps")).toBeDefined();
  });
});

describe("source maps of a deployment", () => {
  const dep = (id: string) => server.state.deployments.find((d) => d.id === id) as Deployment;
  it("lists them with what is missing, and takes more", async () => {
    await draw(<SourceMaps d={dep("dep_web_5")} />);
    expect(text()).toContain("3 files");
    expect(text()).toContain("1 left out, over");
    const input = document.querySelector<HTMLInputElement>("input[type=file]")!;
    Object.defineProperty(input, "files", { configurable: true, value: [new File(["{}"], "new-1.js.map"), new File(["x"], "style.css.map")] });
    act(() => void input.dispatchEvent(new Event("change", { bubbles: true })));
    await settle();
    expect(text()).toContain("4 files");
    expect(text()).toContain("/new-1.js");
    expect(text()).not.toContain("style.css");
  });
  it("goes on after a file that is wrong, and stops at what is wrong for all", async () => {
    const sent: string[] = [];
    const { ApiError } = await import("@/api/api");
    setIssuesApi({
      ...mock,
      uploadSourceMap: async (_, path) => {
        sent.push(path);
        if (path === "/a.js") throw new ApiError(422, "Not a source map", "It is no JSON.", "not_a_source_map");
        if (path === "/c.js") throw new ApiError(413, "Too many source maps", "Raise issues.sourcemaps.max_files.", "source_maps_full");
        return { path, bytes: 1 };
      },
    });
    await draw(<SourceMaps d={dep("dep_web_5")} />);
    const input = document.querySelector<HTMLInputElement>("input[type=file]")!;
    Object.defineProperty(input, "files", { configurable: true, value: ["a", "b", "c", "d"].map((n) => new File(["{}"], `${n}.js.map`)) });
    act(() => void input.dispatchEvent(new Event("change", { bubbles: true })));
    await settle();
    expect(sent).toEqual(["/a.js", "/b.js", "/c.js"]);
    expect(text()).toContain("3 of 4 were not uploaded: Not a source map");
  });
  it("goes on when its tab is closed, and takes what is dropped meanwhile", async () => {
    let go = () => {};
    setIssuesApi({ ...mock, uploadSourceMap: async (d, path, map) => (await new Promise<void>((r) => (go = r)), mock.uploadSourceMap(d, path, map)) });
    const pick = (n: string) => {
      const input = document.querySelector<HTMLInputElement>("input[type=file]")!;
      Object.defineProperty(input, "files", { configurable: true, value: [new File(["{}"], `${n}.js.map`)] });
      act(() => void input.dispatchEvent(new Event("change", { bubbles: true })));
    };
    await draw(<SourceMaps d={dep("dep_web_5")} />);
    pick("a");
    await settle();
    pick("b");
    await settle();
    expect(text()).toContain("0 of 2");
    await draw(null);
    await act(async () => go());
    await settle();
    await draw(<SourceMaps d={dep("dep_web_5")} />);
    expect(text()).toContain("1 of 2");
    await act(async () => go());
    await settle();
    expect(text()).toContain("5 files");
  });
  it("says that they are not in use before the service takes errors", async () => {
    await draw(<SourceMaps d={dep("dep_api_2")} />);
    expect(text()).toContain("Not in use");
  });
});

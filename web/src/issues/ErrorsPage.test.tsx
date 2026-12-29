// The page as it is drawn, on the mock backend: the list, the key e with its
// way back, a new error while someone reads, the empty page, and off.
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { jsonBytes } from "@/live/frames";
import { MockServer } from "@/mock/server";
import { setTeamApi, type TeamApi } from "@/team/api";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setIssuesApi, type IssuesApi } from "./api";
import { ErrorsPage } from "./ErrorsPage";
import type { ErrorsSearch } from "./logic";
import { createMockIssues } from "./mock";
import { HELP } from "./parts";

const at = vi.hoisted(() => ({ search: {} as object, projectId: "", redraw: (() => {}) as () => void }));
vi.mock("@/app/router", () => ({
  errorsRoute: {
    useParams: () => ({ projectId: at.projectId }),
    useSearch: () => at.search,
    useNavigate: () => (o: { search: (s: object) => object }) => {
      at.search = JSON.parse(JSON.stringify(o.search(at.search))) as object;
      at.redraw();
    },
  },
  router: { navigate: vi.fn(), history: { push: vi.fn() } },
}));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: Object.assign(vi.fn(), { promise: vi.fn((p: Promise<unknown>) => p) }) }));
// The mock server's events, straight to whoever listens: no socket in between.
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

// 60 ms in all: more than the frames that a row takes to leave, also on a busy machine.
const settle = async () => {
  for (let i = 0; i < 12; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
};
const draw = async (search: ErrorsSearch = {}, projectId = "prj_example") => {
  at.search = search;
  at.projectId = projectId;
  const show = () =>
    act(() =>
      root.render(
        <QueryClientProvider client={queryClient}>
          {/* A new element, so the changed address is read. */}
          <ErrorsPage key="page" />
        </QueryClientProvider>,
      ),
    );
  at.redraw = show;
  show();
  await settle();
};
const text = () => document.body.textContent ?? "";
const rows = () => [...document.querySelectorAll<HTMLElement>('[role="option"]')];
const button = (name: string) => [...document.querySelectorAll<HTMLElement>("button")].find((b) => (b.getAttribute("aria-label") ?? b.textContent ?? "").trim().startsWith(name));
const key = async (k: string) => {
  await act(async () => void window.dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true })));
  await settle();
};
const lastToast = () => vi.mocked(toast).mock.calls.at(-1)![0];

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
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  server = new MockServer();
  const publish = server.publish.bind(server);
  server.publish = (topic, ...rest) => {
    const ev = publish(topic, ...rest);
    act(() => live.forEach((l) => l.topic === topic && l.on(ev)));
    return ev;
  };
  mock = createMockIssues(server, { latency: 0 });
  setIssuesApi(mock);
  setApi({ settings: async () => ({ defs: [], values: [] }), environmentView: async () => ({ resources: [] }) } as unknown as KildApi);
  setTeamApi({ members: async () => [] } as unknown as TeamApi);
  queryClient.setQueryData(qk.session, { user: server.state.user, setupComplete: true } as never);
  queryClient.setQueryData(qk.projects, { projects: server.state.projects, environments: server.state.environments } as never);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setIssuesApi(null);
});

describe("the errors page", () => {
  it("lists the open ones, last seen first, with counts and what is special", async () => {
    await draw();
    expect(rows()).toHaveLength(9);
    expect(rows()[0]!.textContent).toContain("TypeError Cannot read properties of undefined");
    expect(rows()[0]!.textContent).toContain("128");
    expect(text()).toContain("Came back");
    expect(text()).toContain("128.4K");
    await draw({ status: "resolved" });
    expect(rows()).toHaveLength(2);
    expect(text()).toContain("Still in");
  });

  it("resolves with e, moves on to the next one, and undoes it", async () => {
    await draw();
    const [first, second] = rows().map((r) => r.textContent);
    await key("ArrowDown");
    await key("e");
    expect(rows().map((r) => r.textContent)).not.toContain(first);
    expect(document.activeElement?.textContent).toBe(second);
    expect((await mock.list("prj_example", { status: "resolved" })).items).toHaveLength(3);
    expect(lastToast()).toMatchObject({ title: expect.stringContaining("is resolved"), tone: "success" });
    await act(async () => void (await lastToast().undo!()));
    await settle();
    expect(rows()).toHaveLength(9);
    expect((await mock.list("prj_example", { status: "resolved" })).items).toHaveLength(2);
  });

  it("leaves letters to a filter that has the focus", async () => {
    await draw();
    await key("ArrowDown");
    const filter = document.querySelector<HTMLElement>('[role="combobox"]')!;
    await act(async () => void filter.dispatchEvent(new KeyboardEvent("keydown", { key: "e", bubbles: true, cancelable: true })));
    await settle();
    expect(rows()).toHaveLength(9);
    expect(toast).not.toHaveBeenCalled();
  });

  it("reads the open one again when too many changed to name them", async () => {
    const [i] = (await mock.list("prj_example", {})).items;
    const get = vi.fn(mock.get);
    setIssuesApi({ ...mock, get });
    await draw({ issue: i!.id });
    const before = get.mock.calls.length;
    server.publish("project.prj_example.issues", "issues.changed", "prj_example", { case: "json", value: jsonBytes({ ids: [] }) }, false);
    await settle();
    expect(get.mock.calls.length).toBe(before + 1);
  });

  it("offers to turn it on only to who may", async () => {
    const off = { ...(await mock.list("prj_sidequest", {})), enabled: false, offBy: "issues.project" as const };
    setIssuesApi({ ...mock, list: async () => off });
    const user = { ...server.state.user, role: "user" as const };
    const as = async (project: string | undefined, workspace: string) => {
      const m = (scope: string, role: string | undefined) => (role ? [{ userId: user.id, name: user.name, email: user.email, scope, role }] : []);
      setTeamApi({ members: async (scope: string) => m(scope, scope === "project" ? project : workspace) } as unknown as TeamApi);
      queryClient.removeQueries({ queryKey: ["team"] });
      queryClient.setQueryData(qk.session, { user, setupComplete: true } as never);
      await draw({}, "prj_sidequest");
      return !!button("Turn on for this project");
    };
    expect(await as(undefined, "admin")).toBe(true);
    act(() => root.unmount());
    root = createRoot(el);
    expect(await as("editor", "admin")).toBe(false);
    expect(text()).toContain("Ask an owner of this project");
  });

  it("selects with x, and deletes only after asking", async () => {
    await draw();
    await key("ArrowDown");
    await key("x");
    await key("ArrowDown");
    await key("x");
    expect(text()).toContain("2 selected");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await key("Delete");
    expect(rows()).toHaveLength(9);
    await key("Delete");
    expect(rows()).toHaveLength(7);
    expect(vi.mocked(confirm).mock.calls[0]![0].body).toContain("are lost");
  });

  it("opens one with Enter: the cause, folded library lines, and its chart", async () => {
    await draw({ q: "Hikari" });
    await key("ArrowDown");
    await key("Enter");
    expect(at.search).toMatchObject({ q: "Hikari", issue: expect.stringMatching(/^iss_/) });
    const sheet = document.querySelector('[role="dialog"]')!;
    expect(sheet.textContent).toContain("Cause");
    expect(sheet.textContent).toContain("2 lines in libraries");
    expect(sheet.textContent).toContain("128,431 times");
    expect(sheet.querySelector('[aria-label="Last occurrences"]')!.textContent).toContain("20 of 128,431");
  });

  it("names an opened one before its answer comes, and puts notices where they move no row", async () => {
    const page = await mock.list("prj_example", {});
    setIssuesApi({ ...mock, get: () => new Promise(() => {}), list: async () => ({ ...page, problem: { at: page.items[0]!.lastSeen, reason: "The file is full." } }) });
    await draw({ issue: page.items[0]!.id });
    const sheet = document.querySelector('[role="dialog"]')!;
    expect(sheet.querySelector("[aria-busy]")).toBeTruthy();
    expect(sheet.textContent).toContain("Web app in production, formatAddress");
    expect([...sheet.querySelectorAll("button")].some((b) => b.textContent === "Resolve")).toBe(true);
    const note = document.querySelector('[role="note"]')!;
    expect(note.textContent).toContain("New errors are not counted right now.");
    expect(document.querySelector('[role="listbox"]')!.compareDocumentPosition(note) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("links a notice to its own heading in the guide", () => {
    const guide = readFileSync(join(process.cwd(), "../site/src/content/docs/guides/errors.mdx"), "utf8");
    const headings = guide.match(/^#+ .+$/gm)!.map((h) => h.replace(/^#+ /, "").toLowerCase().replace(/[^\w -]/g, "").replaceAll(" ", "-"));
    for (const href of Object.values(HELP)) expect(headings).toContain(href.split("#")[1]);
  });

  it("filters by who reported them, and finds the noise, which is ignored from the start", async () => {
    await draw({ kind: "sdk" });
    expect(rows()).toHaveLength(2);
    expect(rows().every((r) => r.textContent!.includes("SDK"))).toBe(true);
    await draw({ kind: "log" });
    expect(rows()).toHaveLength(7);
    expect(rows().some((r) => r.textContent!.includes("SDK"))).toBe(false);
    await draw({ kind: "noise", status: "ignored" });
    expect(rows()).toHaveLength(1);
    expect(rows()[0]!.textContent).toContain("Noise");
  });

  it("offers every service that runs code to an SDK, also one without an error", async () => {
    setApi({ settings: async () => ({ defs: [], values: [] }), environmentView: async (id: string) => server.view(id) } as unknown as KildApi);
    await draw();
    await act(async () => button("SDKs")!.click());
    await settle();
    const names = [...document.querySelectorAll('[role="menuitem"]')].map((x) => x.textContent);
    const all = ["env_prod", "env_staging"].flatMap((e) => server.state.resources[e]!.filter((r) => r.kind === "service").map((r) => r.name));
    expect(names).toEqual(expect.arrayContaining(all));
    expect(names).not.toContain("Postgres");
  });

  it("holds new ones back while someone reads further down", async () => {
    await draw({ status: "ignored" });
    const list = document.querySelector<HTMLElement>('[role="listbox"]')!;
    Object.defineProperty(list, "scrollTop", { value: 300, configurable: true });
    await act(async () => void list.dispatchEvent(new Event("scroll", { bubbles: true })));
    const [open] = (await mock.list("prj_example", { status: "open" })).items;
    await act(async () => void (await mock.change("prj_example", [open!.id], { status: "ignored" })));
    await settle();
    expect(rows()).toHaveLength(3);
    await act(async () => button("1 new")!.click());
    await settle();
    expect(rows()).toHaveLength(4);
  });

  it("says when there is none, when nothing matches, and when it is off", async () => {
    await draw({}, "prj_sidequest");
    expect(text()).toContain("No errors so far");
    await draw({ q: "nothing like this" });
    expect(text()).toContain("Nothing matches these filters");
    await act(async () => button("Clear filters")!.click());
    await settle();
    expect(rows()).toHaveLength(9);
    const off = { ...(await mock.list("prj_sidequest", {})), enabled: false, offBy: "issues.project" as const };
    setIssuesApi({ ...mock, list: async () => off });
    await draw({ sort: "count" }, "prj_sidequest");
    expect(text()).toContain("Errors are off for this project");
    expect(button("Turn on for this project")).toBeTruthy();
  });

  it("shows no button that would refuse", async () => {
    const list: IssuesApi["list"] = async (p, q) => ((page) => ({ ...page, items: page.items.map((i) => ({ ...i, canEdit: false })) }))(await mock.list(p, q));
    setIssuesApi({ ...mock, list, get: async (p, id) => ({ ...(await mock.get(p, id)), canEdit: false }) });
    await draw();
    await key("ArrowDown");
    await key("e");
    expect(rows()).toHaveLength(9);
    expect(lastToast().description).toContain("editor role");
    await key("Enter");
    const sheet = document.querySelector('[role="dialog"]')!;
    expect(sheet.textContent).toContain("needs the editor role");
    expect([...sheet.querySelectorAll("button")].some((b) => b.textContent === "Resolve")).toBe(false);
  });
});

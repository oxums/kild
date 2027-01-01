// The page as it is drawn, on the mock backend: the workflows, their runs, a run's steps, what is asked before
// something is done, a run that goes on while someone looks, and the states without anything to show.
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
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setWorkflowsApi } from "./api";
import type { FlowSearch } from "./logic";
import { createMockWorkflows } from "./mock";
import { HELP } from "./parts";
import { WorkflowsPage } from "./WorkflowsPage";

const at = vi.hoisted(() => ({ search: {} as object, redraw: (() => {}) as () => void }));
vi.mock("@/app/router", () => ({
  workflowsRoute: {
    useParams: () => ({ projectId: "prj_example" }),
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
let mock: ReturnType<typeof createMockWorkflows>;

const settle = async () => {
  for (let i = 0; i < 12; i++) await act(async () => new Promise((r) => setTimeout(r, 5)));
};
const draw = async (search: FlowSearch = {}, show = "") => {
  mock = createMockWorkflows(server, { latency: 0, show });
  setWorkflowsApi(mock);
  queryClient.removeQueries({ queryKey: ["workflows"] });
  at.search = search;
  at.redraw = () =>
    act(() =>
      root.render(
        <QueryClientProvider client={queryClient}>
          <WorkflowsPage key="page" />
        </QueryClientProvider>,
      ),
    );
  at.redraw();
  await settle();
};
const text = () => document.body.textContent ?? "";
const rows = () => [...document.querySelectorAll<HTMLElement>('[role="option"]')];
const steps = () => [...document.querySelectorAll<HTMLElement>("[data-step]")];
const button = (name: string, from: ParentNode = document) => [...from.querySelectorAll<HTMLElement>("button")].find((b) => (b.getAttribute("aria-label") ?? b.textContent ?? "").trim().startsWith(name));
const exactly = (name: string) => [...document.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === name);
const click = async (e: HTMLElement | undefined) => {
  await act(async () => e!.click());
  await settle();
};
const key = async (k: string) => {
  await act(async () => void window.dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true })));
  await settle();
};
const lastToast = () => vi.mocked(toast).mock.calls.at(-1)![0];
const lastQuestion = () => vi.mocked(confirm).mock.calls.at(-1)![0];
const first = async (status: "failed" | "waiting" | "paused" | "stopped" | "running", workflow?: string) => (await mock.runs("prj_example", { status: [status], workflow })).items[0]!;

beforeEach(() => {
  const observer = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
  vi.stubGlobal("ResizeObserver", observer);
  vi.stubGlobal("IntersectionObserver", observer);
  Element.prototype.scrollIntoView = () => {};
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
  setApi({ settings: async () => ({ defs: [], values: [] }), environmentView: async () => ({ resources: [] }) } as unknown as KildApi);
  queryClient.setQueryData(qk.session, { user: server.state.user, setupComplete: true } as never);
  queryClient.setQueryData(qk.projects, { projects: server.state.projects, environments: server.state.environments } as never);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setWorkflowsApi(null);
});

describe("the workflows page", () => {
  it("shows each workflow with what starts it, its counts and its last runs", async () => {
    await draw();
    for (const s of ["sign-up", "user.created", "import-orders", "0 * * * *", "nightly-report", "Older versions", "Worker cannot be reached."]) expect(text()).toContain(s);
    expect(rows()).toHaveLength(0);
  });

  it("lists the runs, and asks with their number before it retries all that failed", async () => {
    await draw({ view: "runs" });
    const all = rows().length;
    await draw({ status: "failed" });
    expect(rows().length).toBeLessThan(all);
    expect(rows().every((r) => r.getAttribute("aria-label")!.includes("Failed"))).toBe(true);
    const n = rows().length;
    for (const r of [...rows()]) await act(async () => r.dispatchEvent(new MouseEvent("click", { bubbles: true, ctrlKey: true })));
    await settle();
    expect(text()).toContain(`${n} selected`);
    await key("r");
    expect(lastQuestion().title).toBe(`Retry ${n} runs?`);
    expect(lastToast().title).toBe(`${n} runs tried again`);
  });

  it("keeps the rows in place while someone reads, and says how many are new", async () => {
    await draw({ view: "runs" });
    const before = rows().map((r) => r.getAttribute("aria-label")!.split(",")[0]);
    const list = document.querySelector<HTMLElement>('[role="listbox"]')!;
    Object.defineProperty(list, "scrollTop", { value: 400, configurable: true });
    await act(async () => list.dispatchEvent(new Event("scroll", { bubbles: false })));
    await act(async () => void (await mock.start("env_staging", { workflow: "import-orders" })));
    await act(async () => void (await queryClient.invalidateQueries({ queryKey: ["workflows"] })));
    await settle();
    expect(rows().map((r) => r.getAttribute("aria-label")!.split(",")[0])).toEqual(before);
    expect(text()).toContain("1 new");
  });

  it("and while someone points at it", async () => {
    await draw({ view: "runs" });
    const before = rows().map((r) => r.getAttribute("aria-label")!.split(",")[0]);
    const list = document.querySelector<HTMLElement>('[role="listbox"]')!;
    const come = async () => {
      await act(async () => void (await mock.start("env_staging", { workflow: "import-orders" })));
      await act(async () => void (await queryClient.invalidateQueries({ queryKey: ["workflows"] })));
      await settle();
    };
    await act(async () => list.dispatchEvent(new MouseEvent("pointermove", { bubbles: true })));
    await come();
    expect(rows().map((r) => r.getAttribute("aria-label")!.split(",")[0])).toEqual(before);
    expect(text()).toContain("1 new");
    await act(async () => list.dispatchEvent(new MouseEvent("pointerout", { bubbles: true, relatedTarget: document.body })));
    expect(rows()).toHaveLength(before.length + 1);
  });

  it("goes back from the runs of a card to all workflows", async () => {
    await draw();
    await click([...document.querySelectorAll<HTMLElement>("button")].find((b) => b.textContent === "nightly-report"));
    expect(at.search).toMatchObject({ workflow: "nightly-report", service: "res_worker" });
    await click([...document.querySelectorAll<HTMLElement>('[role="radio"]')].findLast((b) => b.textContent === "Workflows"));
    expect(text()).toContain("sign-up");
  });

  it("does not start with an input that is loading, or with the mask of a secret", async () => {
    await draw({}, "secret");
    const read = mock.step;
    let answer = () => {};
    mock.step = (...a) => new Promise((ok) => void (answer = () => ok(read(...a))));
    await click(exactly("Run"));
    const run = () => [...document.querySelectorAll<HTMLButtonElement>("[role=dialog] button")].find((b) => b.textContent === "Run")!;
    expect(run().disabled).toBe(true);
    await act(async () => answer());
    await settle();
    expect(document.querySelector<HTMLTextAreaElement>("[role=dialog] textarea")!.value).toContain("[REDACTED]");
    expect(run().disabled).toBe(true);
    expect(text()).toContain("[REDACTED] stands for a secret that is not shown.");
  });
});

describe("a run", () => {
  it("opens the step that failed, says its error once, and Retry goes on there", async () => {
    await draw();
    const r = await first("failed", "import-orders");
    await draw({ run: r.id });
    expect(steps().find((s) => s.getAttribute("aria-expanded") === "true")!.getAttribute("aria-label")).toContain("save the orders, failed");
    expect(text()).toContain("Tries 1 to 6");
    expect(text().split("at saveOrder").length - 1).toBe(1);
    await click(button("Retry"));
    expect(vi.mocked(confirm)).not.toHaveBeenCalled(); // no finished step is done twice
    expect((await mock.run("prj_example", r.id)).status).toBe("running");
  });

  it("is never cancelled, repeated or moved without a question that says what it means", async () => {
    await draw();
    const gone = (await mock.runs("prj_example", { status: ["stopped"], workflow: "import-orders" })).items[0]!;
    await draw({ run: gone.id });
    expect(text()).toContain("This run began in a version of the app that does not run any more.");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click(button("Move to the current version"));
    expect(lastQuestion().body).toContain("Already done, and not repeated: fetch the file, check the rows.");
    expect((await mock.run("prj_example", gone.id)).status).toBe("stopped");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click(button("Cancel"));
    expect(lastQuestion()).toMatchObject({ danger: true, title: expect.stringContaining("Cancel import-orders") });
  });

  it("goes on while someone looks: a new step is added below, and the open one stays open", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      await draw();
      const r = await first("running");
      await draw({ run: r.id });
      const before = steps().length;
      await click(steps()[1]);
      vi.setSystemTime(Date.now() + 8_000);
      await act(async () => mock.tick());
      await settle();
      expect(steps().length).toBeGreaterThan(before);
      expect(steps()[1]!.getAttribute("aria-expanded")).toBe("true");
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows what comes although news come faster than answers", async () => {
    await draw();
    const r = await first("running");
    await draw({ run: r.id });
    const read = mock.run;
    let asked = 0;
    mock.run = async (...a) => {
      asked++;
      await new Promise((ok) => setTimeout(ok, 60));
      return read(...a);
    };
    const key = ["workflows", "prj_example", "one", r.id];
    const shown = () => queryClient.getQueryState(key)!.dataUpdateCount;
    const before = shown();
    const news = () => server.publish("project.prj_example.workflows", "workflows.changed", "prj_example", { case: "json", value: jsonBytes({ ids: [r.id] }) }, false);
    for (let i = 0; i < 25; i++) await act(async () => (news(), new Promise((ok) => setTimeout(ok, 10))));
    expect(shown() - before).toBeGreaterThanOrEqual(2);
    const soFar = asked;
    await act(async () => new Promise((ok) => setTimeout(ok, 200)));
    expect(asked).toBeLessThanOrEqual(soFar + 1); // what came during the last request is read once, and then it is quiet
    expect(queryClient.getQueryState(key)!.fetchStatus).toBe("idle");
  });

  it("asks the server what Retry repeats, not an older look at the run", async () => {
    await draw();
    const r = await first("failed", "import-orders");
    await draw({ run: r.id });
    const read = mock.run;
    mock.run = async (...a) => ({ ...(await read(...a)), repeats: ["give the seat back"] });
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click(button("Retry"));
    expect(lastQuestion().body).toContain("give the seat back");
  });

  it("whose code fails between the steps says why while it is tried again", async () => {
    await draw({}, "code");
    const r = (await mock.runs("prj_example", { status: ["running"] })).items.find((x) => x.error)!;
    await draw({ run: r.id }, "code");
    expect(text()).toContain("TypeError: Cannot read properties of undefined (reading 'mail')");
  });

  it("that was deleted says so", async () => {
    await draw({ run: "run_gone" });
    expect(text()).toContain("This run is gone");
  });
});

describe("without anything to show", () => {
  it("says what it is, with the code and one button that starts it", async () => {
    await draw({}, "empty");
    expect(button("Turn on for a service")).toBeTruthy();
    expect(text()).toContain('workflow("signup"');
  });
  it("says why no workflow was found", async () => {
    await draw({}, "none");
    expect(text()).toContain("No workflows found in the running version of API.");
    expect(text()).toContain("status 404: Cannot GET /.kild/workflows");
  });
  it("says that an administrator turned them off", async () => {
    await draw({}, "off");
    expect(text()).toContain("Workflows are off.");
  });
  it("offers nothing to somebody who may only look, and says what they need", async () => {
    await draw();
    const r = await first("failed");
    await draw({ run: r.id }, "norights");
    for (const b of ["Retry", "Cancel", "Run again"]) expect(button(b)).toBeUndefined();
    expect(text()).toContain("That needs the deployer role.");
    await draw({}, "norights");
    expect(exactly("Run")!.disabled).toBe(true);
    await draw({}, "norights,empty");
    expect((button("Turn on for a service") as HTMLButtonElement).disabled).toBe(true);
  });
});

it("links only to headings that the guide has", () => {
  const guide = readFileSync(join(import.meta.dirname, "../../../site/src/content/docs/guides/workflows.mdx"), "utf8");
  const slug = (s: string) => s.toLowerCase().replace(/[^\p{L}\p{N}\s-]/gu, "").trim().replace(/\s+/g, "-");
  const heads = [...guide.matchAll(/^#{2,4} (.+)$/gm)].map((m) => `#${slug(m[1]!)}`);
  for (const h of Object.values(HELP)) expect(heads).toContain(h.slice(h.indexOf("#")));
});

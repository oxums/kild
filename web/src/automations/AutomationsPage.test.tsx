// The page as it is drawn, on the mock backend: the empty page, switching on
// while something is missing, a run, deleting, and an edit in place.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { setCodingApi, type CodingApi, type CodingTaskView } from "@/coding/api";
import { jsonBytes } from "@/live/frames";
import { MockServer } from "@/mock/server";
import { setTeamApi, type TeamApi } from "@/team/api";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { setAutomationsApi, type AutomationsApi } from "./api";
import { AutomationsPage } from "./AutomationsPage";
import { createMockAutomations } from "./mock";
import { resetChanges } from "./ops";

type Search = { automation?: string; run?: string; new?: true | string };
const at = vi.hoisted(() => ({ search: {} as object, projectId: "", go: vi.fn() }));
vi.mock("@/app/router", () => ({ automationsRoute: { useParams: () => ({ projectId: at.projectId }), useSearch: () => at.search, useNavigate: () => at.go }, router: { navigate: vi.fn(), history: { push: vi.fn() } } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({
  toast: Object.assign(vi.fn(), {
    promise: vi.fn(async (p: Promise<unknown>, m: { success: (v: unknown) => unknown; error: (e: unknown) => unknown }) =>
      p.then(
        (v) => (m.success(v), v),
        (e) => {
          m.error(e);
          throw e;
        },
      ),
    ),
  }),
}));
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
let mock: AutomationsApi;
let other: string;

const settle = async () => {
  for (let i = 0; i < 12; i++) await act(async () => new Promise((r) => setTimeout(r, 1)));
};
const draw = async (search: Search = {}, projectId = server.state.projects[0]!.id) => {
  at.search = search;
  at.projectId = projectId;
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <AutomationsPage />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
const text = () => document.body.textContent ?? "";
const button = (name: string, from: ParentNode = document) => [...from.querySelectorAll<HTMLElement>("button")].find((b) => (b.getAttribute("aria-label") ?? b.textContent ?? "").trim().startsWith(name));
const click = async (b: HTMLElement | undefined) => {
  expect(b).toBeTruthy();
  await act(async () => b!.click());
  if (b!.getAttribute("role") === "menuitem") await act(async () => new Promise((r) => setTimeout(r, 250))); // it blinks before it runs (ui/context-menu.tsx)
  await settle();
};
const rows = () => [...document.querySelectorAll<HTMLElement>('ul[aria-label="Automations"] > li')];
const dots = (row: HTMLElement) => row.querySelectorAll('[aria-label^="Run: "]');
const menuItem = (name: string) => [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find((m) => m.textContent?.includes(name));

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Element.prototype.scrollIntoView = () => {}; // jsdom has none, and menus use it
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
  const first = server.state.projects[0]!;
  other = "prj_other";
  const projects = [...server.state.projects, { ...first, id: other, name: "other" }];
  const environments = [...server.state.environments, { ...server.state.environments[0]!, id: "env_other", projectId: other, name: "production" }];
  server.state.projects = projects;
  server.state.environments = environments;
  // No coding backend: a run stays "running" for longer than a test.
  mock = createMockAutomations(server, { latency: 0, step: 60_000 });
  setAutomationsApi(mock);
  setApi({ settings: async () => ({ defs: [], values: [] }), environmentView: async () => ({ resources: [] }) } as unknown as KildApi);
  setTeamApi({ members: async () => [] } as unknown as TeamApi);
  queryClient.setQueryData(qk.session, { user: { id: "you", role: "owner" }, setupComplete: true } as never);
  queryClient.setQueryData(qk.projects, { projects, environments } as never);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
  queryClient.clear();
  resetChanges();
  vi.clearAllMocks();
  setAutomationsApi(null);
});

describe("the automations page", () => {
  it("offers starting points when empty, and says what is missing with its fix", async () => {
    await draw({}, other);
    const starts = [...document.querySelectorAll('ul[aria-label="Starting points"] button')].map((b) => b.textContent);
    expect(starts).toHaveLength(5);
    expect(starts[0]).toContain("Fix a failed deployment");
    expect(text()).toContain("Automations are off for this project");
    expect(button("Turn on for this project")).toBeTruthy();
    await click(button("Fix a failed deployment"));
    expect(at.go).toHaveBeenCalledWith({ search: { new: "fix-deployment" }, replace: false });
  });

  it("opens the editor filled in, and says what it may do", async () => {
    await draw({ new: "fix-deployment" }, other);
    const sheet = document.querySelector<HTMLElement>('[role="dialog"]')!;
    expect(sheet.textContent).toContain("When a deployment fails in any environment, fix a failed deployment in a repository.");
    expect(sheet.textContent).toContain("It cannot merge, deploy or change settings.");
    expect(sheet.querySelector<HTMLTextAreaElement>("textarea")!.value).toContain("A deployment failed.");
    // Something is missing: it can be made, but not tried or turned on.
    expect((button("Try it", sheet) as HTMLButtonElement).disabled).toBe(true);
    await click(button("Create", sheet));
    expect(text()).toContain("Give the repository as owner/name");
    expect(await mock.list(other)).toHaveLength(0);
  });

  it("reads every automation as a sentence, with its runs and its cost", async () => {
    await draw();
    const [fix, deps, ticket] = rows();
    expect(fix!.textContent).toMatch(/^When a deployment fails in \w+, fix a failed deployment in acme\/web/);
    expect(fix!.textContent).toContain("2 skipped while one ran and one waited");
    expect(fix!.textContent).toMatch(/\$\d\.\d\d of \$10\.00/);
    expect(dots(fix!)).toHaveLength(5);
    expect(dots(fix!)[2]!.getAttribute("aria-label")).toBe("Run: Failed, 4d ago");
    expect(deps!.textContent).toContain("Every Monday at 09:00, Europe/Rome, update dependencies");
    expect(deps!.textContent).toMatch(/in \d+[dhm]/);
    expect(ticket!.textContent).toContain("When something calls its address");
    expect(ticket!.textContent).toContain("Paused by Kild: It runs as Ada, who may no longer edit this environment.");
  });

  it("takes the switch back and says why when something is missing", async () => {
    const envId = "env_other";
    await mock.create(other, { name: "Look", environmentId: envId, prompt: "Look.", workspace: { repository: "acme/web" }, triggers: [{ type: "event", events: ["deployment.failed"] }] });
    await draw({}, other);
    const toggle = () => rows()[0]!.querySelector<HTMLElement>('[role="switch"]')!;
    await click(toggle());
    expect(toast).toHaveBeenCalledWith(expect.objectContaining({ title: "Couldn't turn on “Look”", description: expect.stringMatching(/^It cannot be turned on yet\. Automations are off for this project\..*automations\.enabled/) }));
    expect(toggle().getAttribute("aria-checked")).toBe("false");
  });

  it("adds a dot for a run it starts", async () => {
    await draw();
    const row = () => rows()[0]!;
    await click(button("More for Fix a failed deployment", row()));
    await click(menuItem("Run now"));
    expect(dots(row())).toHaveLength(6);
    expect(dots(row())[5]!.getAttribute("aria-label")).toContain("Running");
    expect(row().textContent).toContain("2 skipped");
  });

  it("asks for the name before it deletes", async () => {
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await draw();
    await click(button("More for Update dependencies"));
    await click(menuItem("Delete"));
    expect(vi.mocked(confirm).mock.calls[0]![0]).toMatchObject({ danger: true, typeToConfirm: "Update dependencies", body: expect.stringContaining("Pull requests it opened stay open") });
    expect(rows()).toHaveLength(3);
    await click(button("More for Update dependencies"));
    await click(menuItem("Delete"));
    expect(rows()).toHaveLength(2);
  });

  it("duplicates one, off, with an address of its own", async () => {
    await draw();
    await click(button("More for Look at a support ticket"));
    await click(menuItem("Duplicate"));
    expect(rows()).toHaveLength(4);
    const copy = (await mock.list(at.projectId)).at(-1)!;
    expect(copy).toMatchObject({ name: "Look at a support ticket copy", enabled: false });
    expect(copy.triggers[0]!.id).not.toBe("atr_mock3");
    expect(text()).toContain("whsec_mock");
  });

  it("changes a blue part in place, and leaves it on Cancel", async () => {
    await draw();
    const part = () => button("Where it happens", rows()[0]!);
    const before = rows()[0]!.textContent;
    await click(part());
    const any = () => [...document.querySelectorAll<HTMLElement>("label")].find((l) => l.textContent?.startsWith("Any environment"))!;
    await click(any());
    await click(button("Cancel"));
    expect(rows()[0]!.textContent).toBe(before);
    await click(part());
    await click(any());
    await click(button("Done"));
    expect(rows()[0]!.textContent).toContain("When a deployment fails in any environment");
    expect((await mock.list(at.projectId))[0]!.triggers).toEqual([expect.objectContaining({ id: "atr_mock1", environments: [] })]);
  });

  const toggle = (i = 0) => rows()[i]!.querySelector<HTMLElement>('[role="switch"]')!;
  const isOn = (i = 0) => toggle(i).getAttribute("aria-checked") === "true";
  const failures = () => vi.mocked(toast).mock.calls.map(([t]) => t).filter((t) => t.tone === "danger");
  const type = (field: HTMLInputElement | HTMLTextAreaElement, value: string) =>
    act(async () => {
      Object.getOwnPropertyDescriptor(Object.getPrototypeOf(field), "value")!.set!.call(field, value);
      field.dispatchEvent(new Event("input", { bubbles: true }));
    });
  const anyEnvironment = () => [...document.querySelectorAll<HTMLElement>("label")].find((l) => l.textContent?.startsWith("Any environment"));

  it("sends quick changes one after the other, each on the version before it", async () => {
    await draw();
    const update = vi.fn(mock.update);
    setAutomationsApi({ ...mock, update });
    await act(async () => toggle().click());
    expect(isOn()).toBe(false);
    await act(async () => toggle().click());
    expect(isOn()).toBe(true);
    await settle();
    expect(update.mock.calls.map(([a, p]) => [a.version, p.enabled])).toEqual([[1, false], [2, true]]);
    expect(failures()).toEqual([]);
    expect(isOn()).toBe(true);
    expect((await mock.list(at.projectId))[0]!.enabled).toBe(true);
  });

  it("reads the list again when a change fails, and undoes without another undo", async () => {
    await draw();
    const list = vi.fn(mock.list);
    setAutomationsApi({ ...mock, list, update: async () => Promise.reject(new ApiError(500, "Something broke")) });
    await click(toggle());
    expect(isOn()).toBe(true);
    expect(list).toHaveBeenCalledTimes(1);
    expect(failures()).toHaveLength(1);

    setAutomationsApi(mock);
    await click(toggle());
    const said = vi.mocked(toast).mock.calls.length;
    const { undo, redo } = vi.mocked(toast).mock.calls.at(-1)![0];
    await act(async () => void (await undo!()));
    await settle();
    expect(isOn()).toBe(true);
    await act(async () => void (await redo!()));
    await settle();
    expect(isOn()).toBe(false);
    expect(vi.mocked(toast).mock.calls).toHaveLength(said);
  });

  it("does not write over what someone else changed while a part was open", async () => {
    await draw();
    await click(button("Where it happens", rows()[0]!));
    await act(async () => void (await mock.update({ id: "auto_mockfix", version: 1 }, { budgetUsd: 20 })));
    await settle();
    await click(anyEnvironment());
    await click(button("Done"));
    expect(failures()).toEqual([expect.objectContaining({ description: expect.stringContaining("Someone changed it") })]);
    const [a] = await mock.list(at.projectId);
    expect(a).toMatchObject({ version: 2, budgetUsd: 20 });
    expect(a!.triggers[0]!.environments).toHaveLength(1);
  });

  it("saves a part that was opened before the person's own change was answered", async () => {
    await draw();
    let answer = () => {};
    setAutomationsApi({ ...mock, update: (...x) => new Promise((ok) => (answer = () => ok(mock.update(...x)))) });
    await click(toggle());
    await click(button("Where it happens", rows()[0]!));
    setAutomationsApi(mock);
    await act(async () => answer());
    await settle();
    await click(anyEnvironment());
    await click(button("Done"));
    expect(failures()).toEqual([]);
    const [a] = await mock.list(at.projectId);
    expect(a).toMatchObject({ version: 3, enabled: false });
    expect(a!.triggers[0]!.environments).toEqual([]);
  });

  it("keeps a part open that cannot be saved, says why, and drops it only on Cancel", async () => {
    await draw();
    const popup = () => document.querySelector<HTMLElement>("[data-unsaved-part]");
    const name = () => button("What it does", rows()[0]!);
    await click(name());
    await type(document.querySelector("textarea")!, "A long text somebody typed.");
    await type([...document.querySelectorAll<HTMLInputElement>("input")].find((i) => i.value === "Fix a failed deployment")!, "");
    await click(name());
    expect(popup()!.querySelector('[role="alert"]')!.textContent).toContain("Give it a name");
    expect(popup()!.querySelector("textarea")!.value).toBe("A long text somebody typed.");
    await click(button("Cancel", popup()!));
    expect(popup()).toBeNull();

    await click(button("When it runs", rows()[1]!));
    await type([...document.querySelectorAll<HTMLInputElement>("input")].find((i) => i.value === "0 9 * * 1")!, "0 9 * *");
    await click(button("When it runs", rows()[1]!));
    expect(popup()!.querySelector('[role="alert"]')!.textContent).toBeTruthy();
    expect((await mock.list(at.projectId)).map((a) => a.version)).toEqual([1, 1, 1]);
  });

  it("runs the next one while a change waits, says so, and warns before it is deleted", async () => {
    const coding = { create: async () => ({ id: "task_1" }), get: async () => ({ task: { state: "held", message: "Read it first." } }), cancel: async () => {} } as unknown as CodingApi;
    const m = createMockAutomations(server, { latency: 0, step: 1, coding });
    setAutomationsApi(m);
    const first = await m.run("auto_mockfix");
    await settle();
    expect((await m.getRun(first.id)).state).toBe("held");
    expect((await m.list(at.projectId || server.state.projects[0]!.id))[0]!.activeRun).toBeUndefined();
    await draw();
    expect(rows()[0]!.textContent).toContain("A change waits for you.");
    vi.mocked(confirm).mockResolvedValueOnce(false);
    await click(button("More for Fix a failed deployment"));
    await click(menuItem("Delete"));
    expect(vi.mocked(confirm).mock.calls[0]![0].body).toContain("The change that waits for you is thrown away.");
  });

  it("leads from a run that asks to its question, and the answer there sets it going", async () => {
    const at9 = "2027-01-01T09:00:00Z";
    const view = {
      task: { id: "code_1", environmentId: "env_1", projectId: "prj_1", title: "Update dependencies", prompt: "Do it.", repository: "acme/web", headless: true, state: "asking", message: "Waiting for you: it wants to reach npm.example.com.", createdAt: at9, updatedAt: at9 },
      events: [{ type: "access", access: "acc_1", text: "npm.example.com", at: at9 }],
      queue: [],
      access: { mayAnswer: true, mayAlways: false, items: [{ id: "ask_1", group: "acc_1", host: "npm.example.com", command: "npm ci", state: "waiting", at: at9, until: "2027-01-01T09:30:00Z" }] },
    } as unknown as CodingTaskView;
    const answer = vi.fn<CodingApi["answer"]>(async () => {
      Object.assign(view.task, { state: "working", message: "The agent is working.", updatedAt: "2027-01-01T09:01:00Z" });
      server.publish(`env.${run.environmentId}`, "coding.task.updated", "code_1", { case: "json", value: jsonBytes(view.task) });
      return Object.assign(view.access.items[0]!, { state: "allowed" as const, byName: "Ada" });
    });
    const coding = { create: async () => view.task, get: async () => structuredClone(view), list: async () => [view.task], cancel: async () => {}, answer } as unknown as CodingApi;
    const m = createMockAutomations(server, { latency: 0, step: 1, coding });
    setAutomationsApi(m);
    setCodingApi(coding);
    const run = await m.run("auto_mockdeps");
    await settle();
    await draw();
    expect(rows()[1]!.textContent).toContain("A run needs your OK.");
    expect([...dots(rows()[1]!)].at(-1)!.getAttribute("aria-label")).toContain("Needs your OK");

    await draw({ automation: "auto_mockdeps", run: run.id }); // the link of the notification
    const sheet = document.querySelector<HTMLElement>('[role="dialog"]')!;
    expect(sheet.textContent).toContain("Let this task reach a host?");
    await act(async () => new Promise((r) => setTimeout(r, 520))); // ui.coding.answer_delay
    await click(button("Allow", sheet));
    expect(answer).toHaveBeenCalledExactlyOnceWith("code_1", "ask_1", "allow");
    await settle();
    expect(sheet.textContent).not.toContain("Needs your OK");
    expect(sheet.textContent).not.toContain("Let this task reach");
    setCodingApi(null);
  });

  it("takes the run that waits off the queue when it is turned off", async () => {
    await mock.run("auto_mockfix");
    const waits = await mock.run("auto_mockfix");
    expect(waits.state).toBe("waiting");
    await draw();
    await click(toggle());
    expect(await mock.getRun(waits.id)).toMatchObject({ state: "cancelled", message: "The automation was turned off before this run started." });
  });

  it("shows a new secret only once the editor is gone, above the sheet that follows", async () => {
    await draw({ automation: "auto_mockfix", new: true });
    await click(button("Add another"));
    await click(menuItem("An incoming request"));
    await click(button("Save"));
    expect(at.go).toHaveBeenCalledWith({ search: { automation: "auto_mockfix", run: undefined }, replace: false });
    expect(text()).not.toContain("whsec_mock");
    await draw({ automation: "auto_mockfix" });
    const open = [...document.querySelectorAll('[role="dialog"]')];
    expect(open.at(-1)!.textContent).toContain("whsec_mock");
    expect(open.at(-2)!.textContent).toContain("Run now");
  });

  it("forgets a secret when its dialog closes, and one that comes after the person left", async () => {
    await draw({ automation: "auto_mockissue" });
    await click(button("Show secret"));
    expect(text()).toContain("whsec_mock");
    await click(button("Done"));
    expect(text()).not.toContain("whsec_mock");

    let answer = () => {};
    setAutomationsApi({ ...mock, secret: (...a) => new Promise((ok) => (answer = () => ok(mock.secret(...a)))) });
    await click(button("Show secret"));
    await act(async () => root.render(null));
    await act(async () => answer());
    await draw({ automation: "auto_mockissue" });
    expect(text()).toContain("Show secret");
    expect(text()).not.toContain("whsec_mock");
  });

  it("has one tab stop for the dots, and arrow keys between them", async () => {
    await draw();
    const all = [...dots(rows()[0]!)] as HTMLElement[];
    expect(all.map((d) => d.tabIndex)).toEqual([-1, -1, -1, -1, 0]);
    await act(async () => all[4]!.focus());
    await act(async () => void all[4]!.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft", bubbles: true })));
    expect(document.activeElement).toBe(all[3]);
    expect(all.map((d) => d.tabIndex)).toEqual([-1, -1, -1, 0, -1]);
  });

  it("lists the runs of the open one, and shows a run that has no transcript", async () => {
    await draw({ automation: "auto_mockfix" });
    const list = document.querySelector('[role="dialog"] [aria-label="Runs"]')!;
    expect(list.querySelectorAll("li")).toHaveLength(5);
    expect(list.textContent).toContain("Step 2 of a chain");
    expect(button("Open pull request 404", list)).toBeTruthy();
    await draw({ automation: "auto_mockfix", run: "arun_mockfix2" });
    expect(text()).toContain("the most automations.run.timeout allows");
  });

  it("says when the one a link names is gone", async () => {
    await draw({ automation: "auto_gone" });
    expect(text()).toContain("This automation is gone");
  });
});

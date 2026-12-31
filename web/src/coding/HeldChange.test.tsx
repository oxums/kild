// The waiting change as a person sees it: outside text stays text, the digest
// of what was read goes along, and a change that moved on shows its new files.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast, Toaster } from "@/ui/toast";
import { releaseTask, taskMenu } from "./actions";
import { setCodingApi, type CodingApi, type CodingTask, type CodingTaskView, type TaskHold } from "./api";
import { HeldChange } from "./HeldChange";
import { putTask, qks, useCodingLive } from "./queries";
import { TaskTranscript } from "./TaskTranscript";

const live = vi.hoisted(() => new Set<(ev: object) => void>());
vi.mock("@/app/router", () => ({ router: { navigate: vi.fn(), history: { push: vi.fn() } } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/live/LiveProvider", async (real) => {
  const { useEffect } = await import("react");
  const useTopic = (_: string, on: (ev: object) => void) =>
    useEffect(() => {
      live.add(on);
      return () => void live.delete(on);
    });
  return { ...(await real<object>()), useTopic, useLiveStatus: () => "open" };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const hold = (p: Partial<TaskHold> = {}): TaskHold => ({ reason: "protected", digest: "d1", summary: "Done", files: [{ path: ".github/workflows/ci.yml", protected: true, size: 9, content: "on: push\n" }], ...p });
const task = (p: Partial<CodingTask> = {}): CodingTask => ({
  id: "code_1", state: "held", headless: true, title: "Fix it", prompt: "fix", repository: "acme/web", source: "g/github", baseBranch: "", branch: "kild/fix",
  environmentId: "env_1", projectId: "prj_1", createdBy: "u", createdAt: "", updatedAt: "", hold: hold(), ...p,
});
const view = (t: CodingTask, events: CodingTaskView["events"] = []): CodingTaskView => ({ task: t, events, queue: [], access: { items: [], mayAnswer: true, mayAlways: true } });

const release = vi.fn<CodingApi["release"]>();
const cancel = vi.fn<CodingApi["cancel"]>();
const get = vi.fn<CodingApi["get"]>();
const text = () => document.body.textContent ?? "";
const panel = () => document.querySelector('[aria-label="A change that waits for you"]');
const button = (name: string) => [...document.querySelectorAll("button")].find((b) => b.textContent?.includes(name))!;
const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};

let el: HTMLDivElement;
let root: Root;
const draw = async (ui: ReactNode) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}>{ui}<Toaster /></QueryClientProvider>));
  await settle();
};
beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Element.prototype.scrollTo ??= () => {};
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  release.mockReset();
  cancel.mockReset();
  get.mockReset();
  setCodingApi({ release, cancel, get } as unknown as CodingApi);
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => {
    toast.dismiss();
    root.unmount();
  });
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  setCodingApi(null);
});

describe("HeldChange", () => {
  it("draws nothing for any other state", async () => {
    await draw(<HeldChange task={task({ state: "proposing" })} />);
    expect(panel()).toBeNull();
  });
  it("shows text from outside as text, with what is hidden in it named", async () => {
    const evil = '<img src="https://evil.example/x.png" onerror="alert(1)">![x](https://evil.example/y.png)\u202E';
    await draw(<HeldChange task={task({ hold: hold({ summary: evil, files: [{ path: `<b>${evil}`, protected: true, size: 90, content: evil }] }) })} />);
    expect(panel()!.querySelectorAll("img, b, a")).toHaveLength(0);
    expect(document.querySelector("pre")!.textContent).toContain('<img src="https://evil.example/x.png"');
    expect(document.querySelector("pre mark")!.textContent).toBe("U+202E");
    expect(panel()!.textContent).not.toContain("\u202E");
    expect(text()).toContain("1 hidden character");
  });
  it("opens the protected files at once and says what cannot be shown", async () => {
    await draw(<HeldChange task={task({ hold: hold({ files: [...hold().files, { path: "logo.png", size: 2048, binary: true }, { path: "run.sh", size: 9, content: "echo hi\n", executable: true }, { path: "old.js", size: 0, deleted: true }] }) })} />);
    expect(text()).toContain("on: push");
    expect(text()).toContain("1 of 4 files are not shown in full");
    expect(button("run.sh").textContent).toContain("Executable");
    expect(button("logo.png").getAttribute("aria-expanded")).toBe("false");
    await act(async () => button("logo.png").click());
    expect(text()).toMatch(/it is a binary file \(2\.0kb\)/);
    await act(async () => button("old.js").click());
    expect(text()).toContain("deletes this file");
  });
  it("sends the digest of what is on screen", async () => {
    release.mockResolvedValue(task({ state: "proposing" }));
    await draw(<HeldChange task={task()} />);
    await act(async () => button("Open pull request").click());
    expect(release).toHaveBeenCalledExactlyOnceWith("code_1", "d1");
  });
  it("marks a bounded number of hidden characters and says how many more there are", async () => {
    const content = `a${"\ufe01\ufe02".repeat(5000)}b`;
    await draw(<HeldChange task={task({ hold: hold({ files: [{ path: "ci.yml", protected: true, size: 30_002, content }] }) })} />);
    expect(document.querySelectorAll("pre mark")).toHaveLength(200);
    expect(document.querySelector("pre")!.textContent).toContain("9800 more hidden characters");
    expect(document.querySelector("pre")!.textContent).not.toMatch(/[\ufe01\ufe02]/);
    expect(text()).toContain("10000 hidden characters");
  });
  it("does not call a file empty when its content did not come along", async () => {
    await draw(<HeldChange task={task({ hold: hold({ files: [{ path: "ci.yml", protected: true, size: 9 }] }) })} />);
    expect(text()).toContain("content is not loaded");
  });
  it("drops the change only after asking", async () => {
    vi.mocked(confirm).mockResolvedValueOnce(false);
    cancel.mockResolvedValue(task({ state: "cancelled", hold: undefined }));
    await draw(<HeldChange task={task()} />);
    await act(async () => button("Drop the change").click());
    expect(cancel).not.toHaveBeenCalled();
    await act(async () => button("Drop the change").click());
    expect(vi.mocked(confirm).mock.lastCall![0]).toMatchObject({ danger: true, confirmLabel: "Drop the change", body: expect.stringContaining("no pull request opens") });
    expect(cancel).toHaveBeenCalledExactlyOnceWith("code_1");
  });
});

it("a change that moved on is not opened: its new files are shown, and it says so", async () => {
  get.mockResolvedValueOnce(view(task()));
  release.mockRejectedValueOnce(new ApiError(409, "Conflict", "the change is not the one you read", "conflict"));
  await draw(<TaskTranscript taskId="code_1" environmentId="env_1" />);
  get.mockResolvedValue(view(task({ hold: hold({ reason: "changed", digest: "d2", files: [{ path: "new.yml", protected: true, size: 4, content: "new!" }] }) })));
  await act(async () => button("Open pull request").click());
  await settle();
  expect(document.querySelector("pre")!.textContent).toBe("new!");
  expect(document.querySelector('[role="status"]')!.textContent).toContain("The change moved on");
  expect(text()).toContain("nothing was opened");
  release.mockResolvedValue(task({ state: "proposing" }));
  await act(async () => button("Open pull request").click()); // the second half of a double click
  expect(release).toHaveBeenCalledTimes(1);
  await act(async () => new Promise((r) => setTimeout(r, getSetting("ui.feedback.hold_confirm") + 50)));
  await act(async () => button("Open pull request").click());
  expect(release.mock.calls).toEqual([["code_1", "d1"], ["code_1", "d2"]]);
});

it("a 409 for another reason keeps the server's words", async () => {
  get.mockResolvedValue(view(task({ state: "done", hold: undefined })));
  release.mockRejectedValue(new ApiError(409, "Conflict", "the task is done, so no change waits for you", "conflict"));
  await draw(null);
  await act(async () => expect(releaseTask(task())).rejects.toMatchObject({ detail: expect.stringContaining("the task is done") }));
  expect(text()).toContain("the task is done");
});

it("the menu shows the change and never releases it", async () => {
  const read = () => {
    const m = taskMenu(task()).find((x) => x.kind === "item" && x.label === "Read the waiting change") as Extract<MenuEntry, { kind: "item" }>;
    expect(m.disabled).toBe(false);
    m.onSelect();
  };
  read();
  expect(vi.mocked(router.navigate)).toHaveBeenCalledExactlyOnceWith({ to: "/p/$projectId/e/$envId/coding", params: { projectId: "prj_1", envId: "env_1" }, search: { task: "code_1" } });
  const scroll = vi.fn();
  Element.prototype.scrollIntoView = scroll;
  await draw(<HeldChange task={task()} />);
  read();
  expect(scroll.mock.contexts).toEqual([panel()]);
  expect(router.navigate).toHaveBeenCalledTimes(1);
  expect(release).not.toHaveBeenCalled();
  expect(taskMenu(task()).some((x) => x.kind === "item" && x.label === "Drop the change…" && x.disabled === false)).toBe(true);
});

describe("following a task live", () => {
  const T = (s: number) => `2026-12-22T10:00:0${s}Z`;
  const shown = () => queryClient.getQueryData<CodingTaskView>(qks.task("code_1"));
  const send = async (kind: string, body: unknown) => {
    const ev = { kind, id: "code_1", payload: { case: "json", value: new TextEncoder().encode(JSON.stringify(body)) } };
    act(() => live.forEach((on) => on(ev)));
    await settle();
  };
  const working = (s: number) => task({ state: "working", hold: undefined, updatedAt: T(s) });
  const said = (words: string) => [{ type: "text" as const, text: words, at: "" }];
  it("reads the transcript again when the agent stops, not while it writes", async () => {
    get.mockResolvedValue(view(working(1), said("Loo")));
    await draw(<Page />);
    await send("coding.task.updated", working(2));
    expect(get).toHaveBeenCalledTimes(1);
    get.mockResolvedValue(view(task({ updatedAt: T(3) }), said("Looking at it.")));
    await send("coding.task.updated", task({ updatedAt: T(3) }));
    expect(get).toHaveBeenCalledTimes(2);
    expect(shown()!.events).toEqual(said("Looking at it."));
    expect(panel()).not.toBeNull();
  });
  it("keeps the newer of an answer and an event", async () => {
    get.mockResolvedValue(view(task({ updatedAt: T(5) })));
    queryClient.setQueryData(qks.list("env_1"), [task({ updatedAt: T(5) })]);
    await draw(<Page />);
    act(() => putTask(working(4)));
    expect(shown()!.task.state).toBe("held");
    expect(queryClient.getQueryData<CodingTask[]>(qks.list("env_1"))![0]!.state).toBe("held");
    act(() => putTask(working(6)));
    expect(shown()!.task.state).toBe("working");
    expect(queryClient.getQueryData<CodingTask[]>(qks.list("env_1"))![0]!.state).toBe("working");
  });
  it("asks again when an event overtook the first answer", async () => {
    let answer!: (v: CodingTaskView) => void;
    get.mockReturnValueOnce(new Promise((r) => (answer = r))).mockResolvedValue(view(task({ updatedAt: T(8) })));
    await draw(<Page />);
    await send("coding.task.updated", task({ updatedAt: T(8) }));
    answer(view(working(7)));
    await settle();
    expect(shown()!.task.state).toBe("held");
    expect(panel()).not.toBeNull();
  });
  function Page() {
    useCodingLive("env_1");
    return <TaskTranscript taskId="code_1" environmentId="env_1" />;
  }
  it("adds streamed text once, however many follow, and reads again what nobody followed", async () => {
    get.mockImplementation(async () => view(task({ state: "working", hold: undefined })));
    await draw(<Page />);
    expect(live.size).toBe(2);
    const ev = { kind: "coding.task.event", id: "code_1", payload: { case: "json", value: new TextEncoder().encode(JSON.stringify({ type: "text", text: "hello", at: "" })) } };
    act(() => live.forEach((on) => on(ev)));
    expect(queryClient.getQueryData<CodingTaskView>(qks.task("code_1"))!.events).toEqual([{ type: "text", text: "hello", at: "" }]);
    await draw(null);
    expect(queryClient.getQueryState(qks.task("code_1"))!.isInvalidated).toBe(true);
    await draw(<Page />);
    expect(get).toHaveBeenCalledTimes(2);
  });
});

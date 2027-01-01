// The chat of a coding task as a person uses it: say something, also while the
// agent works, stop it, try again, and read what it did.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act, type ComponentProps, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { confirm } from "@/ui/confirm";
import { toast, Toaster } from "@/ui/toast";
import { proposeTask } from "./actions";
import { setCodingApi, type AccessAsk, type CodingApi, type CodingTask, type CodingTaskView, type LoopEvent, type QueuedMessage } from "./api";
import { CodingPage } from "./CodingPage";
import { setDraft } from "./drafts";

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

const T = (s: number) => new Date(Date.UTC(2026, 11, 28, 10, 0, s)).toISOString();
const task = (p: Partial<CodingTask> = {}): CodingTask => ({
  id: "code_1", state: "idle", headless: false, title: "Fix the login", prompt: "The login is broken", repository: "acme/web", source: "g/github", baseBranch: "", branch: "kild/fix",
  environmentId: "env_1", projectId: "prj_1", createdBy: "u", createdAt: T(0), updatedAt: T(1), agent: "fx 0.0.21", changed: ["login.go", "go.sum"], ...p,
});
const did = (id: string, tool: string, input: object, result: string, from: number, to: number): LoopEvent[] => [
  { type: "tool_call", toolId: id, tool, input, at: T(from) },
  { type: "tool_result", toolId: id, tool, result, at: T(to) },
];
const work: LoopEvent[] = [
  { type: "text", text: "I look first.", at: T(1) },
  ...did("1", "read_file", { path: "login.go" }, "package login", 2, 3),
  ...did("2", "edit_file", { path: "login.go", old_string: "a := 1", new_string: "a := 2" }, "edited", 4, 5),
  ...did("3", "shell", { action: "run", command: "go test ./..." }, "exit 0\nok", 6, 9),
];
const answered: LoopEvent[] = [...work, { type: "text", text: "The **login** works.", at: T(10) }];
const waits: QueuedMessage[] = [{ id: "msg_1", text: "And the tests?", at: T(8) }, { id: "msg_2", text: "And the docs?", at: T(9) }];

const api = { list: vi.fn<CodingApi["list"]>(), get: vi.fn<CodingApi["get"]>(), message: vi.fn<CodingApi["message"]>(), drop: vi.fn<CodingApi["drop"]>(), stop: vi.fn<CodingApi["stop"]>(), propose: vi.fn<CodingApi["propose"]>(), cancel: vi.fn<CodingApi["cancel"]>(), answer: vi.fn<CodingApi["answer"]>() };
let access: CodingTaskView["access"];
const text = () => document.querySelector("section")!.textContent ?? "";
const line = (name = "Not read yet") => [...document.querySelectorAll(`[aria-label="${name}"] li`)].map((li) => li.textContent);
const button = (name: string, n = 0) => [...document.querySelectorAll("section button")].filter((b) => (b.getAttribute("aria-label") ?? b.textContent)?.includes(name))[n] as HTMLButtonElement;
const field = () => document.querySelector<HTMLTextAreaElement>("#coding-message")!;
/** The one button beside the field. */
const beside = () => field().parentElement!.querySelector("button")!.getAttribute("aria-label");
const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
/** For what is only true once something has left the page: a slow machine takes its time for that. */
const soon = async (check: () => void) => {
  for (let i = 0; i < 100; i++) {
    try {
      return check();
    } catch {
      await act(async () => new Promise((r) => setTimeout(r, 20)));
    }
  }
  check();
};
const click = async (b: HTMLElement) => {
  await act(async () => (b.focus(), b.click())); // as a browser does
  await settle();
};
const type = (words: string) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(field(), words);
    field().dispatchEvent(new Event("input", { bubbles: true }));
  });
const key = async (k: string, more: KeyboardEventInit = {}, on: Element = field()) => {
  await act(async () => on.dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true, ...more })));
  await settle();
};
const happens = async (kind: string, body: unknown) => {
  const ev = { kind, id: "code_1", payload: { case: "json", value: new TextEncoder().encode(JSON.stringify(body)) } };
  act(() => live.forEach((on) => on(ev)));
  await settle();
};

let el: HTMLDivElement;
let root: Root;
const open = async (t: CodingTask, events: LoopEvent[] = answered, queue: QueuedMessage[] = [], page: Partial<ComponentProps<typeof CodingPage>> = {}) => {
  const v: CodingTaskView = { task: t, events, queue, access };
  api.list.mockResolvedValue([t]);
  api.get.mockResolvedValue(v);
  await act(async () => root.render(<QueryClientProvider client={queryClient}><CodingPage envId="env_1" selected="code_1" creating={false} onSelect={() => {}} onCreating={() => {}} {...page} /><Toaster /></QueryClientProvider>));
  await settle();
};
beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Element.prototype.scrollTo ??= () => {};
  Element.prototype.scrollIntoView = () => {};
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  for (const f of Object.values(api)) f.mockReset();
  access = { items: [], mayAnswer: true, mayAlways: true };
  setCodingApi(api as unknown as CodingApi);
  setDraft("code_1", "");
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

it("shows the answer, its work as one line, and a changed file at the step that changed it", async () => {
  await open(task());
  expect(text()).toContain("The login works.");
  expect(document.querySelector("section output")!.textContent).toBe("The agent answered. The login works."); // what a screen reader says
  expect(text()).toContain("Worked for 9");
  expect(text()).toContain("Changed 1 file, ran 1 command, read 1 file");
  expect(text()).not.toContain("go test ./...");
  await click(button("2 files changed"));
  const [login, sum] = document.querySelectorAll<HTMLButtonElement>('[aria-label="Changed files"] button');
  expect(sum!.title).toContain("A command changed it");
  await click(login!);
  expect(text()).toContain("go test ./...");
  expect(document.querySelector('[aria-label="Changed lines"]')!.textContent).toContain("+ a := 2");
  expect(document.activeElement!.textContent).toContain("Edited");
});

it("shows at once what was said, and gives the words back when they do not arrive", async () => {
  let refuse!: (e: unknown) => void;
  api.message.mockReturnValue(new Promise((_, no) => (refuse = no)));
  await open(task());
  await type("  And the tests?  ");
  await key("Enter", { shiftKey: true });
  await key("Enter", { isComposing: true });
  expect(api.message).not.toHaveBeenCalled(); // a new line, and the end of a word in an input method
  await key("Enter");
  expect(api.message).toHaveBeenCalledExactlyOnceWith("code_1", "And the tests?", false);
  expect(field().value).toBe("");
  expect(document.querySelector('[role="log"]')!.textContent).toContain("And the tests?");
  await type("One more");
  await key("Enter");
  expect(api.message).toHaveBeenCalledTimes(1); // the first is still on its way
  await act(async () => refuse(new ApiError(409, "Conflict", "conflict: the workspace is done, so it takes no more messages. Start a new task", "conflict")));
  await settle();
  expect(field().value).toBe("And the tests?\nOne more");
  expect(document.querySelector('[role="alert"]')!.textContent).toBe("The workspace is done, so it takes no more messages. Start a new task.");
  expect(document.querySelector('[role="log"]')!.textContent).not.toContain("And the tests?");
  await click(button("Close"));
  expect(document.activeElement).toBe(field());
});

it("steers the agent while it works, or stops it to be read now, and Esc stops only with nothing typed", async () => {
  const t = task({ state: "working", message: "The agent is working." });
  const log = () => document.querySelector('[role="log"]')!.textContent;
  api.message.mockResolvedValue(t);
  api.stop.mockResolvedValue(t);
  await open(t, work);
  expect(beside()).toBe("Stop");
  await key("Enter", { ctrlKey: true });
  expect(api.message).not.toHaveBeenCalled(); // nothing to read
  await type("A");
  expect(beside()).toBe("Send"); // with the first letter
  await type("And the tests?");
  await key("Escape");
  expect(api.stop).not.toHaveBeenCalled();
  await key("Enter");
  expect(api.message).toHaveBeenLastCalledWith("code_1", "And the tests?", false);
  expect(beside()).toBe("Stop");
  expect(log()).not.toContain("And the tests?");
  await happens("coding.task.queue", { queue: waits.slice(0, 1) });
  expect(line()).toEqual(["And the tests?at its next step"]);
  await happens("coding.task.queue", { queue: [] }); // it has read it, and goes on
  await happens("coding.task.event", { type: "user", text: "And the tests?", at: T(10) });
  expect(line()).toEqual([]);
  expect(log()).toMatch(/Ran.*And the tests\?/s);
  expect(text()).not.toContain("Worked for"); // nothing folds while it is at work
  await type("Leave the tests");
  await key("Enter", { ctrlKey: true });
  expect(api.message).toHaveBeenLastCalledWith("code_1", "Leave the tests", true);
  await key("Escape");
  expect(api.stop).toHaveBeenCalledExactlyOnceWith("code_1");
  await click(button("Stop"));
  expect(api.stop).toHaveBeenCalledTimes(2);
  await key("Escape", {}, document.querySelector('[role="log"]')!);
  expect(api.stop).toHaveBeenCalledTimes(3); // from the conversation, too
});

it("shows a message on its way once, also when the same words wait already", async () => {
  const t = task({ state: "working" });
  api.message.mockResolvedValue(t);
  await open(t, work, waits.slice(0, 1));
  await type("And the tests?");
  await key("Enter");
  expect(line()).toEqual(["And the tests?at its next step", "And the tests?"]);
  const row = document.querySelector('[aria-label="Not read yet"] li:last-child');
  await happens("coding.task.queue", { queue: [waits[0], { ...waits[0], id: "msg_9" }] });
  expect(line()).toEqual(["And the tests?at its next step", "And the tests?"]);
  expect(document.querySelector('[aria-label="Not read yet"] li:last-child')).toBe(row); // it stays the row that it came in
  await happens("coding.task.queue", { queue: [{ ...waits[0], id: "msg_9" }] });
  await happens("coding.task.event", { type: "user", text: "And the tests?", at: T(11) });
  expect(line()).toEqual(["And the tests?at its next step"]);
  await happens("coding.task.queue", { queue: [] });
  expect(line()).toEqual([]);
});

it("gives the focus back to the field from a button that goes away", async () => {
  const t = task({ state: "working" });
  api.message.mockResolvedValue(t);
  api.stop.mockResolvedValue(t);
  api.drop.mockResolvedValue();
  await open(t, work, waits);
  for (const name of ["Stop", "Remove", "Send all now", "Edit"]) {
    await click(document.querySelector<HTMLElement>(`section [aria-label="${name}"]`)!); // the whole name: "Edit and send again" stays where it is
    expect(document.activeElement, name).toBe(field());
  }
  await type("Go on, then");
  await click(button("Send"));
  expect(document.activeElement).toBe(field());
});

it("takes a message back that was not read, or has all of them read now", async () => {
  const t = task({ state: "working" });
  api.drop.mockResolvedValue();
  api.message.mockResolvedValue(t);
  await open(t, work, waits);
  expect(line()).toEqual(["And the tests?at its next step", "And the docs?"]);
  await click(button("Send all now"));
  expect(api.message).toHaveBeenLastCalledWith("code_1", "", true);
  await key("Enter", { metaKey: true });
  expect(api.message).toHaveBeenCalledTimes(2); // the same, from the field
  expect(button("Send all now", 1)).toBeUndefined();
  await key("ArrowUp");
  expect(api.drop).toHaveBeenLastCalledWith("code_1", "msg_2");
  expect(field().value).toBe("And the docs?");
  await type("");
  api.drop.mockRejectedValue(new ApiError(404, "Not found", "not found: that message does not wait any more: the agent has it already", "not_found"));
  await click(document.querySelector<HTMLElement>('[aria-label="Not read yet"] [aria-label="Edit"]')!);
  expect(field().value).toBe(""); // it is not said twice
  expect(document.body.textContent).toContain("Couldn't take the message backThat message does not wait any more: the agent has it already.");
});

it("keeps a message that is too long, and says so before the server does", async () => {
  api.message.mockResolvedValue(task());
  await open(task());
  await type(`  ${"👍".repeat(20_001)}`);
  await key("Enter");
  expect(api.message).not.toHaveBeenCalled();
  expect(field().value).toHaveLength(2 + 2 * 20_001);
  expect(document.querySelector('[role="alert"]')!.textContent).toBe("This has 20,001 characters, and a message may have 20,000. Cut it to what matters, or send it in parts.");
  await type("👍".repeat(20_000));
  await key("Enter");
  expect(api.message).toHaveBeenCalledOnce();
  expect(document.querySelector('[role="alert"]')).toBeNull();
});

it("keeps what was not read after a stop, and sends it with the next message", async () => {
  api.message.mockResolvedValue(task());
  await open(task(), [...work, { type: "note", code: "stopped", text: "Stopped.", at: T(10) }], waits.slice(0, 1));
  expect(line()).toEqual(["And the tests?not read yet"]);
  await click(button("Send now"));
  expect(api.message).toHaveBeenLastCalledWith("code_1", "", true);
  await type("Go on, then");
  await key("Enter");
  expect(line()).toEqual(["And the tests?not read yet", "Go on, then"]); // both go together, in this order
});

it("tells that a message waits for the start", async () => {
  await open(task({ state: "cloning" }), [], waits.slice(0, 1));
  expect(line()).toEqual(["And the tests?when it starts"]);
  expect(button("Send now")).toBeUndefined();
});

it("offers to go on after a failed and after a stopped answer", async () => {
  api.message.mockResolvedValue(task());
  const broke: LoopEvent[] = [...work, { type: "error", text: "the key is not valid any more", at: T(10) }];
  await open(task(), broke);
  expect(text()).toContain("the key is not valid any more");
  await click(button("Try again"));
  expect(api.message).toHaveBeenLastCalledWith("code_1", "Try again.", false);
  api.get.mockResolvedValue({ task: task(), events: [...broke, { type: "user", text: "Try again.", at: T(11) }, { type: "note", code: "stopped", text: "Stopped.", at: T(12) }], queue: [], access });
  await act(() => queryClient.invalidateQueries());
  await settle();
  await click(button("Go on"));
  expect(api.message).toHaveBeenLastCalledWith("code_1", "Go on.", false);
  expect(document.activeElement).toBe(field());
  await key("Escape", {}, document.querySelector('[role="log"]')!);
  expect(api.stop).not.toHaveBeenCalled(); // nothing to stop
  expect(button("Try again")).toBeUndefined(); // only where the conversation ends
});

it("has a card in place of the field when nobody can answer", async () => {
  const done = task({ headless: true, state: "done", updatedAt: T(20), pullRequest: { number: 7, url: "https://git.example.org/7", commit: "c" } });
  await open(task({ headless: true, state: "working" }), work);
  expect(field()).toBeNull();
  vi.mocked(confirm).mockResolvedValueOnce(false);
  await click(button("Stop"));
  expect(vi.mocked(confirm).mock.lastCall![0]).toMatchObject({ danger: true, confirmLabel: "Stop task" });
  expect(api.cancel).not.toHaveBeenCalled();
  api.get.mockResolvedValue({ task: done, events: answered, queue: [], access });
  await happens("coding.task.updated", done);
  expect(text()).toContain("Pull request #7 is open");
  expect(button("Start again").disabled).toBe(false);
});

it("keeps what was not said when a task is over, and starts again with it", async () => {
  setDraft("code_1", "And say it in the changelog");
  await open(task({ state: "failed", message: "Its sandbox is gone." }), [...answered, { type: "user", text: "Now the logout", at: T(12) }, { type: "text", text: "I begin with", at: T(13) }], waits, { creating: true, again: "code_1" });
  expect(line("Messages that were not sent")).toEqual(["And the tests?not sent", "And the docs?not sent"]);
  for (const name of ["Send now", "Edit", "Remove"]) expect(button(name)?.closest("li") ?? null, name).toBeNull();
  expect(document.querySelector<HTMLTextAreaElement>("#coding-prompt")!.value).toBe("The login is broken\n\nNow the logout\n\nAnd the tests?\n\nAnd the docs?\n\nAnd say it in the changelog");
});

it("opens a pull request again that did not open, and asks the agent nothing", async () => {
  api.propose.mockResolvedValue(task({ state: "proposing", updatedAt: T(20) }));
  await open(task(), [...answered, { type: "error", code: "pull_request", text: "the forge is away", at: T(59) }]);
  expect(document.querySelector("section output")!.textContent).toBe("the forge is away");
  expect(text()).toContain("Worked for 9"); // and not until now
  await click(button("Try again"));
  expect(api.message).not.toHaveBeenCalled();
  expect(api.propose).toHaveBeenCalledExactlyOnceWith("code_1");
});

it("asks before a pull request that leaves messages unanswered", async () => {
  api.propose.mockResolvedValue(task({ state: "proposing", updatedAt: T(20) }));
  await open(task(), answered, waits);
  vi.mocked(confirm).mockResolvedValueOnce(false);
  await act(() => proposeTask(task()));
  expect(api.propose).not.toHaveBeenCalled();
  expect(vi.mocked(confirm).mock.lastCall![0].body).toContain("has not read 2 messages yet");
  await click(button("Open pull request"));
  expect(api.propose).toHaveBeenCalledExactlyOnceWith("code_1");
});

// ---- a host that the sandbox asks for ----

const ask = (host: string, p: Partial<AccessAsk> = {}): AccessAsk => ({ id: `ask_${host}`, group: "acc_1", host, state: "waiting", command: "npm ci", at: T(9), ...p });
const asked: LoopEvent[] = [...work, ...did("4", "shell", { action: "run", command: "npm ci" }, "exit 1\nrefused", 9, 9), { type: "access", access: "acc_1", text: "a.example.com, b.example.com", at: T(9) }];
const asking = (p: Partial<CodingTask> = {}) => task({ state: "asking", message: "Waiting for you: it wants to reach a.example.com and 1 more.", ...p });
const host = (name: string) => [...document.querySelectorAll<HTMLElement>("[data-asks]")].find((x) => x.textContent!.includes(name))!;
const answers = () => api.answer.mock.calls.map(([, id, how]) => `${id} ${how}`);
/** The question takes no answer at first (ui.coding.answer_delay). */
const rested = () => act(async () => new Promise((r) => setTimeout(r, 520)));

it("asks for each host of a command, and folds into a line when all have an answer", async () => {
  access = { items: [ask("a.example.com"), ask("b.example.com")], mayAnswer: true, mayAlways: true };
  api.answer.mockImplementation(async (_, id, how) => ({ ...access.items.find((a) => a.id === id)!, state: how === "deny" ? "denied" : "allowed", always: how === "always", by: "u", byName: "Ada" }));
  await open(asking(), asked);
  expect(text()).toContain("Let this task reach 2 hosts?");
  expect(text()).not.toContain("$ npm ci"); // it stands right above
  expect(text()).toContain("Needs your OK");
  expect(document.querySelector("section output")!.textContent).toBe("Needs your OK. Waiting for you: it wants to reach a.example.com and 1 more.");
  await click(button("Allow"));
  expect(answers()).toEqual([]); // meant for something else
  await rested();
  await click(button("Allow"));
  expect(answers()).toEqual(["ask_a.example.com allow"]);
  expect(document.activeElement).toBe(host("b.example.com")); // the next one
  await key("Enter", {}, host("b.example.com")); // the second of two quick ones: nobody has read this host yet
  expect(answers()).toHaveLength(1);
  await soon(() => expect(text()).toContain("a.example.comAllowed"));
  await rested();
  await key("Escape", {}, host("b.example.com"));
  expect(answers()).toEqual(["ask_a.example.com allow", "ask_b.example.com deny"]);
  expect(api.stop).not.toHaveBeenCalled();
  expect(document.activeElement).toBe(field());
  await key("Escape"); // and here it would stop the agent
  await rested();
  await key("Escape", { repeat: true });
  expect(api.stop).not.toHaveBeenCalled();
  await soon(() => expect(text()).not.toContain("Let this task reach"));
  expect(text()).toContain("Alloweda.example.comby Ada");
  expect(text()).toContain("Not allowedb.example.comby Ada");
});

it("answers with the keys only where the question has the focus", async () => {
  access = { items: [ask("a.example.com")], mayAnswer: true, mayAlways: false };
  api.answer.mockResolvedValue({ ...ask("a.example.com"), state: "allowed", byName: "Ada" });
  await open(asking(), asked);
  await rested();
  expect(button("For longer")).toBeUndefined(); // only for who may change the setting
  await key("Enter");
  expect(answers()).toEqual([]);
  await key("ArrowUp");
  expect(document.activeElement).toBe(host("a.example.com"));
  await key("Enter", { repeat: true }, host("a.example.com"));
  await key("Enter", { ctrlKey: true }, host("a.example.com"));
  button("Don't allow").focus();
  await key("Escape", {}, button("Don't allow")); // for a menu that is gone: it neither answers nor stops
  expect(document.activeElement).toBe(host("a.example.com"));
  expect(answers()).toEqual([]);
  expect(api.stop).not.toHaveBeenCalled();
  await key("Enter", {}, host("a.example.com"));
  expect(answers()).toEqual(["ask_a.example.com allow"]);
});

it("shows a question and its answer as they happen, also without its place in the conversation", async () => {
  await open(task({ state: "working" }), asked);
  await happens("coding.access.asked", { access: [ask("a.example.com"), ask("late.example.com", { group: "acc_2", command: undefined, reason: "For the docs." })] });
  await happens("coding.task.updated", asking({ updatedAt: T(10) }));
  expect(text()).toContain("Let this task reach a host?");
  expect(host("late.example.com").closest("section")!.textContent).toContain("Agent: For the docs.");
  expect(field().placeholder).toBe("Answer above, or tell it something else…");
  await happens("coding.access.answered", { access: [ask("a.example.com", { state: "allowed", why: "It is on the list now." }), ask("late.example.com", { group: "acc_2", state: "gone" })] });
  expect(text()).toContain("Alloweda.example.com");
  await soon(() => expect(host("late.example.com")).toBeUndefined());
});

it("says who was faster, and who decides when it is not the reader", async () => {
  access = { items: [ask("a.example.com")], mayAnswer: true, mayAlways: true };
  await open(asking(), asked);
  await rested();
  api.answer.mockRejectedValue(new ApiError(409, "Conflict", "conflict: Ada was faster: a.example.com is allowed", "conflict"));
  api.get.mockResolvedValue({ task: asking({ state: "working", updatedAt: T(11) }), events: asked, queue: [], access: { ...access, items: [ask("a.example.com", { state: "allowed", byName: "Ada" })] } });
  await click(button("Don't allow"));
  expect(document.body.textContent).toContain("Already answered");
  expect(document.body.textContent).toContain("Ada was faster");
  expect(text()).toContain("by Ada");

  act(() => root.unmount());
  root = createRoot(el);
  queryClient.clear();
  access = { items: [ask("a.example.com")], mayAnswer: false, mayAlways: false };
  await open(asking(), asked);
  expect(text()).toContain("You may only look");
  expect(field().placeholder).toBe("Tell it something else…");
  expect(button("Allow")).toBeUndefined();
});

it("lets a model decide first, a person faster, and takes back what it allowed", async () => {
  const a = ask("a.example.com", { checking: true });
  access = { items: [a], mayAnswer: true, mayAlways: true };
  await open(task({ state: "working", message: "A model decides whether it may reach a.example.com." }), asked);
  expect(text()).toContain("Checkinga.example.com");
  expect(text()).not.toContain("Let this task reach");
  expect(text()).not.toContain("Needs your OK");
  await click(button("Checking"));
  expect(text()).toContain("Let this task reach a host?");
  await rested();
  // The model is faster all the same, while the card is open.
  await happens("coding.access.answered", { access: [{ ...a, checking: undefined, state: "allowed", byModel: true, model: "small-1", modelSaid: "Its docs are public." }] });
  await soon(() => expect(text()).not.toContain("Let this task reach"));
  expect(text()).toContain("Alloweda.example.comby small-1");
  await click(button("Allowed"));
  expect(text()).toContain("“Its docs are public.”");
  api.answer.mockResolvedValue({ ...a, checking: undefined, state: "denied", takenBack: true, byModel: true, model: "small-1", modelSaid: "Its docs are public.", by: "u", byName: "Ada" });
  await click(button("Take back"));
  expect(answers()).toEqual(["ask_a.example.com revoke"]);
  expect(text()).toContain("Taken backa.example.comby Ada");
  expect(button("Take back")).toBeUndefined();

  // What it leaves to a person is the question of before, with its word in quotes and Kild's own without.
  await happens("coding.access.asked", { access: [ask("b.example.com", { group: "acc_2", model: "small-1", modelSaid: "I do not know it." }), ask("c.example.com", { group: "acc_3", modelSaid: "Anybody can leave something there." })] });
  expect(host("b.example.com").textContent).toContain("small-1: “I do not know it.”");
  expect(host("c.example.com").textContent).toContain("Anybody can leave something there.");
  expect(host("c.example.com").textContent).not.toContain("“");
});

it("keeps the keyboard at the question of who wants to be faster than the model", async () => {
  access = { items: [ask("a.example.com", { checking: true })], mayAnswer: true, mayAlways: true };
  api.answer.mockResolvedValue({ ...ask("a.example.com"), state: "denied", byName: "Ada" });
  await open(task({ state: "working" }), asked);
  await click(button("Checking"));
  await soon(() => expect(button("Checking")).toBeUndefined());
  expect(document.activeElement).toBe(host("a.example.com"));
  await rested();
  await key("Escape", {}, document.activeElement!);
  expect(answers()).toEqual(["ask_a.example.com deny"]);
});

it("offers no reader to take a host back", async () => {
  access = { items: [ask("a.example.com", { state: "allowed", byModel: true, model: "small-1", modelSaid: "Fine." })], mayAnswer: false, mayAlways: false };
  await open(task({ state: "working" }), asked);
  await click(button("Allowed"));
  expect(text()).toContain("“Fine.”");
  expect(button("Take back")).toBeUndefined();
});

it("stops an agent that asks, but not one that has not begun", async () => {
  access = { items: [ask("a.example.com")], mayAnswer: true, mayAlways: true };
  api.stop.mockResolvedValue(task());
  await open(asking(), asked);
  expect(beside()).toBe("Stop");
  await rested(); // since the answer of the test before
  await key("Escape");
  expect(api.stop).toHaveBeenCalledTimes(1);
  act(() => root.unmount());
  root = createRoot(el);
  queryClient.clear();
  await open(asking({ agent: undefined }), [asked[asked.length - 1]!]);
  expect(text()).toContain("$ npm ci");
  expect(beside()).toBe("Send");
  expect(field().placeholder).toBe("Add something while it starts…");
});

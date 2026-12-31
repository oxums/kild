import { describe, expect, it } from "vitest";
import type { CodingTask, LoopEvent } from "./api";
import { answerFrom, answerOf, blocksOf, conversationText, foldable, isLong, lastEdits, quote, stepView, turnsOf, unanswered, waited, workedFor, workText, type Step } from "./turns";

const at = (s: number) => new Date(Date.UTC(2026, 11, 29, 10, 0, s)).toISOString();
const call = (toolId: string, tool: string, input: unknown, s = 0): LoopEvent => ({ type: "tool_call", toolId, tool, input, at: at(s) });
const result = (toolId: string, r: string | undefined, s = 0, isError?: boolean): LoopEvent => ({ type: "tool_result", toolId, result: r, isError, at: at(s) });
const say = (type: "text" | "user" | "note" | "error", text: string, s = 0, code?: string): LoopEvent => ({ type, text, code, at: at(s) });
const step = (name: string, input: unknown, more: Partial<Step> = {}): Step => ({ id: "1", name, input, pending: false, ...more });

it("keeps a question among the work, where it came up", () => {
  const events = [say("text", "Looking."), call("1", "run", { command: "npm ci" }), { type: "access", access: "acc_1", text: "a.example.com", at: at(1) } as LoopEvent];
  const [t] = turnsOf("do it", events);
  expect(t).toMatchObject({ rest: [], over: false });
  expect(t!.work.map((b) => b.kind)).toEqual(["text", "steps", "access"]);
  expect(conversationText({ title: "x", repository: "a/b", branch: "c", prompt: "do it" } as CodingTask, events)).toContain("- Asked for `a.example.com`");
  // Nobody worked while it waited: the longest of its hosts counts.
  const ask = (s: number, group = "acc_1") => ({ id: "ask_1", group, host: "a.example.com", state: "allowed", at: at(1), answeredAt: at(s) }) as const;
  expect(waited(t!.work, [ask(31), ask(61), ask(99, "acc_2")])).toBe(60_000);
  expect(workedFor({ ...t!, tookMs: 70_000 }, 60_000)).toBe("Worked for 10s");
});

describe("blocksOf", () => {
  it("pairs results with their calls and groups calls in a row", () => {
    const b = blocksOf([say("text", "Looking."), call("1", "run", { command: "ls" }), { type: "turn", at: at(1) }, call("2", "read_file", {}, 1), result("1", "a.js", 3), say("text", " "), say("note", "A new session starts.")]);
    expect(b.map((x) => x.kind)).toEqual(["text", "steps", "note"]);
    expect(b[1]).toMatchObject({ steps: [{ name: "run", pending: false, result: "a.js", tookMs: 3000 }, { name: "read_file", pending: true }] });
  });
  it("shows the end of a tool at once, and its result when that comes (fx)", () => {
    const early = [call("1", "shell", { command: "false" }), result("1", undefined, 2, true)];
    expect(blocksOf(early)).toMatchObject([{ steps: [{ pending: false, isError: true, result: undefined, tookMs: 2000 }] }]);
    expect(blocksOf([...early, result("1", "exit 1", 9, true)])).toMatchObject([{ steps: [{ pending: false, isError: true, result: "exit 1", tookMs: 2000 }] }]);
  });
  it("shows a result whose call is missing, as a step of its own", () => {
    expect(blocksOf([{ ...result("9", "exit 1", 0, true), tool: "run" }, call("1", "read_file", {}), result("1", "x")])).toMatchObject([{ steps: [{ id: "9", name: "run", result: "exit 1", isError: true, pending: false }, { id: "1", result: "x" }] }]);
  });
});

it("knows what was said while the agent worked: it goes on with that", () => {
  const turn: LoopEvent = { type: "turn", at: at(0) };
  const ran = (id: string): LoopEvent[] => [call(id, "run", {}), turn, result(id, "ok")];
  const from = (...events: LoopEvent[]) => answerFrom(turnsOf("do it", events));
  expect(from()).toBe(0);
  expect(from(...ran("1"), say("user", "use tabs"))).toBe(0);
  expect(from(...ran("1"), say("user", "use tabs"), say("user", "and blue"), ...ran("2"))).toBe(0); // two at once
  expect(from(...ran("1"), say("text", "Done."), turn, say("user", "more"), ...ran("2"), say("user", "use tabs"), say("text", "Do"))).toBe(1);
  expect(from(...ran("1"), turn, say("user", "more"))).toBe(1); // it ended without a word
  expect(from(...ran("1"), say("note", "Stopped.", 0, "stopped"), say("user", "go on"))).toBe(1);
  expect(from(say("error", "gone"), say("user", "try again"))).toBe(1);
  expect(from(say("text", "Done."), say("user", "more"))).toBe(1); // of a long transcript the ends go first
});

describe("turnsOf", () => {
  const events = [say("text", "Let me look.", 1), call("1", "read_file", { path: "a.js" }, 2), result("1", "x", 3), say("text", "Done.", 9), say("user", "and now?", 20), call("2", "shell", { command: "npm test" }, 21), say("note", "Stopped.", 30, "stopped"), say("user", "go on", 40), say("error", "the model is away", 41)];
  it("splits what was asked, the work and the answer, and says how each ended", () => {
    const t = turnsOf("do it", events);
    expect(t.map((x) => [x.ask, x.work.map((b) => b.kind), x.rest.map((b) => b.kind), x.end])).toEqual([
      ["do it", ["text", "steps"], ["text"], "answered"],
      ["and now?", ["steps"], ["note"], "stopped"],
      ["go on", [], ["error"], "failed"],
    ]);
    expect(t.map((x) => workedFor(x))).toEqual(["Worked for 8s", "Worked for 10s", "Worked for 1s"]);
    expect(t.map(answerOf)).toEqual(["Done.", "", ""]);
  });
  it("gives the same turn while nothing came to it", () => {
    const [a, b, c] = turnsOf("do it", events);
    const next = turnsOf("do it", [...events, say("text", "Here.", 42)]);
    expect([next[0] === a, next[1] === b, next[2] === c]).toEqual([true, true, false]);
  });
  it("does not take a pull request that did not open for the end of the answer", () => {
    const answer: LoopEvent[] = [say("user", "more", 0), say("text", "Done.", 9), { type: "turn", at: at(9) }];
    const [, t] = turnsOf("do it", [...answer, say("error", "the forge is away", 50, "pull_request")]);
    expect(t).toMatchObject({ end: "answered", whole: true, tookMs: 9000, rest: [{ kind: "text" }, { kind: "error", text: "the forge is away", code: "pull_request" }] });
    expect(unanswered({ task: { prompt: "do it" } as CodingTask, events: [...answer, say("error", "the forge is away", 50, "pull_request")], queue: [], access: { items: [], mayAnswer: true, mayAlways: true } })).toEqual(["do it"]);
  });
  it("adds what is on its way, and starts with the prompt alone", () => {
    expect(turnsOf("do it", [], "and this")).toMatchObject([{ ask: "do it", work: [], rest: [] }, { ask: "and this", sending: true }]);
  });
});

it("asks a task that starts again all that nothing answered", () => {
  const v = (events: LoopEvent[], ...queue: string[]) => ({ task: { prompt: "do it" } as CodingTask, events, queue: queue.map((text) => ({ id: text, text, at: at(0) })), access: { items: [], mayAnswer: true, mayAlways: true } });
  const turn: LoopEvent = { type: "turn", at: at(0) };
  expect(unanswered(v([say("error", "gone")]))).toEqual(["do it"]);
  expect(unanswered(v([say("text", "Done."), turn, say("user", "more"), say("text", "Done."), turn, say("user", "and this"), say("error", "gone")], "later"))).toEqual(["do it", "and this", "later"]);
  expect(unanswered(v([say("user", "more"), say("text", "Done."), turn, say("note", "Its sandbox is gone.")]))).toEqual(["do it"]);
  expect(unanswered(v([say("user", "more"), say("text", "I will"), say("note", "Stopped.", 0, "stopped")]))).toEqual(["do it", "more"]); // in the middle of its words
  expect(unanswered(v([say("user", "more"), say("text", "First the tests."), call("1", "run", {}), turn, result("1", "ok"), say("user", "use tabs"), say("note", "Stopped.", 0, "stopped")]))).toEqual(["do it", "more", "use tabs"]);
  expect(unanswered(v([say("user", "more"), call("1", "run", {}), turn, result("1", "ok"), say("user", "use tabs"), say("text", "Done."), turn]))).toEqual(["do it"]); // it read both
});

describe("stepView", () => {
  it("says a command, how it ended and what it printed", () => {
    expect(stepView(step("shell", { action: "run", command: "cd /workspace && npm test" }, { result: "exit 1\n1 failing" }))).toMatchObject({ kind: "run", verb: "Ran", arg: "npm test", exit: 1, output: "1 failing" });
    expect(stepView(step("run", { command: "ls" }, { result: "exit 0\nstdout:\na\n\nstderr:\nb" }))).toMatchObject({ exit: 0, output: "a\n\nstderr:\nb" });
    expect(stepView(step("run", { command: "ls" }, { pending: true }))).toMatchObject({ verb: "Running", output: "" });
    expect(stepView(step("run", { command: "ls" }, { result: "exit 124 (timed out: coding.command.timeout)" }))).toMatchObject({ exit: 124, output: "" });
  });
  it("counts what an edit changes, of both agents", () => {
    for (const input of [{ path: "/workspace/a.js", old_string: "a\nb\nc", new_string: "a\nB\nB2\nc" }, { path: "./a.js", old_text: "a\nb\nc", new_text: "a\nB\nB2\nc" }])
      expect(stepView(step("edit_file", input))).toMatchObject({ kind: "edit", path: "a.js", added: 2, removed: 1 });
    expect(stepView(step("write_file", { path: "b.js", content: "1\n2\n" }))).toMatchObject({ added: 2, removed: 0 });
  });
  it("survives any name and any input", () => {
    for (const name of ["constructor", "toString", "__proto__", "my_tool", ""]) for (const input of [undefined, null, 3, "x", { path: 7, action: {} }]) expect(stepView(step(name, input)).kind).toBe("other");
    expect(stepView(step("read_file", { path: {} }))).toMatchObject({ verb: "Read", arg: "." });
  });
});

it("sums up the work, and folds only what is worth it", () => {
  const work = blocksOf([call("1", "write_file", { path: "a.js", content: "" }), call("2", "edit_file", { path: "/workspace/a.js" }), call("3", "delete_file", { path: "b.js" }), call("4", "shell", { command: "x" }), call("5", "read_file", { path: "c" })]);
  expect(workText(work)).toBe("Changed 2 files, ran 1 command, read 1 file");
  expect(workText(blocksOf([call("1", "grep_files", {}), call("2", "glob_files", {})]))).toBe("2 steps");
  expect([foldable(work), foldable(blocksOf([call("1", "run", {}), call("2", "run", {})]))]).toEqual([true, false]);
});

it("knows the step that last changed a file", () => {
  const t = turnsOf("p", [call("1", "write_file", { path: "a" }), result("1", "ok"), call("2", "edit_file", { path: "a" }), result("2", "no", 0, true), say("user", "more"), call("3", "edit_file", { path: "b" }), say("text", "x")]);
  expect([...lastEdits(t)]).toEqual([["a", "1"], ["b", "3"]]);
});

it("finds long messages, and quotes", () => {
  expect([isLong("a\n".repeat(11), 12), isLong("a\n".repeat(12), 12), isLong("x".repeat(81), 1)]).toEqual([false, true, true]);
  expect(quote(" a\nb \n")).toBe("> a\n> b\n\n");
});

it("writes the conversation as Markdown", () => {
  const t = { title: "Fix it", prompt: "do it", repository: "acme/web", branch: "kild/fix", agent: "fx 0.0.21" } as CodingTask;
  expect(conversationText(t, [call("1", "shell", { command: "echo `x`" }), result("1", "exit 2"), say("text", "Done."), say("note", "Stopped.", 0, "stopped")])).toBe(
    "# Fix it\n\nacme/web, branch `kild/fix`\n\n**You**\n\ndo it\n\n**fx 0.0.21**\n\n- Ran `echo 'x'` (exit 2)\n\nDone.\n\n> Stopped.\n",
  );
});

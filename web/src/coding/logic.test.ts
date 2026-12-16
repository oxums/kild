import { describe, expect, it } from "vitest";
import type { CodingTask } from "./api";
import { appendEvent, blocksOf, can, repoOf, stateTone } from "./logic";

const task = (p: Partial<CodingTask>): CodingTask =>
  ({ id: "code_1", state: "idle", headless: false, changed: ["a.js"], title: "t", prompt: "p", repository: "acme/web", source: "g/github", baseBranch: "", branch: "kild/t", environmentId: "e", projectId: "p", createdBy: "u", createdAt: "", updatedAt: "", ...p }) as CodingTask;

describe("coding logic", () => {
  it("reads repositories from what people paste", () => {
    expect(repoOf("https://github.com/acme/web.git")).toBe("acme/web");
    expect(repoOf("git@github.com:acme/web.git")).toBe("acme/web");
    expect(repoOf(" acme/web/ ")).toBe("acme/web");
  });
  it("says why an action is unavailable", () => {
    expect(can(task({})).propose).toBe(false);
    expect(can(task({ changed: [] })).propose).toMatch(/no files/);
    expect(can(task({ headless: true, state: "working" })).message).toMatch(/Headless/);
    expect(can(task({ state: "done" })).cancel).toMatch(/ended/);
    expect(stateTone("failed")).toBe("crashed");
  });
  it("joins streamed text and keeps the newest events", () => {
    const at = "";
    let l = appendEvent([], { type: "text", text: "a", at }, 2);
    l = appendEvent(l, { type: "text", text: "b", at }, 2);
    expect(l).toEqual([{ type: "text", text: "ab", at }]);
    l = appendEvent(l, { type: "tool_call", tool: "run", at }, 2);
    l = appendEvent(l, { type: "tool_result", tool: "run", at }, 2);
    expect(l.map((e) => e.type)).toEqual(["tool_call", "tool_result"]);
  });
  it("pairs tool results with their calls and groups consecutive calls", () => {
    const b = blocksOf([
      { type: "text", text: "Looking.", at: "" },
      { type: "tool_call", toolId: "1", tool: "run", input: { command: "ls" }, at: "" },
      { type: "tool_call", toolId: "2", tool: "read_file", at: "" },
      { type: "tool_result", toolId: "1", result: "a.js", at: "" },
      { type: "user", text: "thanks", at: "" },
      { type: "text", text: " ", at: "" },
    ]);
    expect(b.map((x) => x.kind)).toEqual(["text", "tools", "user"]);
    const second = b[1];
    const tools = second?.kind === "tools" ? second.tools : [];
    expect(tools.map((t) => [t.name, t.pending, t.result])).toEqual([["run", false, "a.js"], ["read_file", true, undefined]]);
  });
});

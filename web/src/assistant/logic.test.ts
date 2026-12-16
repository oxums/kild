import { describe, expect, it } from "vitest";
import { ndjsonLines, type StreamLine } from "./api";
import { applyLine, changedDraft, insertMention, mentionAt, preview, suggestionsOf, toolLabel, type ItemUI } from "./logic";

const at = "2026-12-16T00:00:00Z";

describe("applyLine", () => {
  it("folds a streamed exchange into one assistant item", () => {
    let items: ItemUI[] = [{ role: "user", text: "add a database", tools: [] }];
    const lines: StreamLine[] = [
      { type: "tool_call", toolId: "t1", tool: "deploy-template", input: { body: { templateId: "postgres" } }, at },
      { type: "tool_result", toolId: "t1", tool: "deploy-template", result: "{}", at },
      { type: "tool_call", toolId: "t2", tool: "apply-changeset", at },
      { type: "tool_result", toolId: "t2", tool: "apply-changeset", result: "You cannot call apply-changeset", isError: true, at },
      { type: "text", text: "Staged ", at },
      { type: "text", text: "Postgres.", at },
    ];
    for (const l of lines) items = applyLine(items, l);
    expect(items).toHaveLength(2);
    expect(items[1]?.text).toBe("Staged Postgres.");
    expect(items[1]?.tools.map((t) => [t.name, t.isError ?? false, t.pending])).toEqual([
      ["deploy-template", false, false],
      ["apply-changeset", true, false],
    ]);
    expect(changedDraft(items)).toBe(true);
  });

  it("marks running tools stopped on an error and keeps the error past done", () => {
    let items: ItemUI[] = [{ role: "user", text: "hi", tools: [] }];
    items = applyLine(items, { type: "tool_call", toolId: "a", tool: "list-projects", at });
    items = applyLine(items, { type: "error", text: "spend limit reached", at });
    expect(items[1]?.tools[0]).toMatchObject({ pending: false, isError: true });
    items = applyLine(items, {
      type: "done",
      conversation: { id: "c", title: "hi", createdAt: at, updatedAt: at, items: [{ role: "user", text: "hi" }, { role: "assistant", text: "" }] },
    });
    expect(items[1]?.error).toBe("spend limit reached");
    expect(changedDraft(items)).toBe(false);
  });

  it("never changes its input", () => {
    const items: ItemUI[] = [{ role: "assistant", text: "a", tools: [] }];
    applyLine(items, { type: "text", text: "b", at });
    expect(items[0]?.text).toBe("a");
  });
});

describe("words", () => {
  it("names tool calls", () => {
    expect(toolLabel("deploy-template", { body: { templateId: "postgres" } })).toBe("Staged template postgres");
    expect(toolLabel("list-environments")).toBe("Listed environments");
    expect(toolLabel("get-environment-view")).toBe("Read environment view");
    expect(toolLabel("resource-logs")).toBe("Read logs");
    expect(toolLabel("frobnicate-things")).toBe("frobnicate things");
    expect(toolLabel("run", { command: "npm   test" })).toBe("Ran npm test");
    expect(toolLabel("write_file", { path: "src/health.js", content: "x" })).toBe("Wrote src/health.js");
  });
  it("splits suggestions and previews", () => {
    expect(suggestionsOf(" a | |b|")).toEqual(["a", "b"]);
    expect(preview("one\n two   three", 8)).toBe("one two…");
  });
  it("parses NDJSON across chunks", () => {
    const r = ndjsonLines('{"type":"text","text":"a","at":""}\n{"type":"te');
    expect(r.lines).toHaveLength(1);
    expect(r.rest).toBe('{"type":"te');
  });
});

describe("mentions", () => {
  it("finds the @token before the caret and replaces it", () => {
    expect(mentionAt("hi @we", 6)).toEqual({ start: 3, query: "we" });
    expect(mentionAt("@", 1)).toEqual({ start: 0, query: "" });
    expect(mentionAt("mail a@b", 8)).toBeNull();
    expect(mentionAt("hi @web now", 11)).toBeNull();
    expect(insertMention("hi @we and", 3, 6, "web")).toEqual({ text: "hi @web  and", caret: 8 });
  });
});

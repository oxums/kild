import { describe, expect, it } from "vitest";
import { appendNote, applyLine, approvalOf, codingTaskOf, noteOf, pageOf, routerTryOf, toolLabel, usageText, webSearchOf, type ItemUI, type ToolUI } from "./logic";

const at = "2026-12-19T00:00:00Z";

describe("assistant actions (D158)", () => {
  it("streams a command's output into its row", () => {
    let items: ItemUI[] = [{ role: "assistant", text: "", tools: [{ id: "t1", name: "exec-resource", pending: true }] }];
    items = applyLine(items, { type: "tool_output", toolId: "t1", tool: "exec-resource", text: "a\n", at });
    items = applyLine(items, { type: "tool_output", toolId: "t1", tool: "exec-resource", text: "b\n", at });
    expect(items[0]!.tools[0]!.output).toBe("a\nb\n");
    expect(toolLabel("exec-resource", { id: "r", command: "df -h" })).toBe("Ran df -h");
  });

  it("finds the approval a call asked for", () => {
    const t: ToolUI = { id: "t", name: "restart-resource", result: JSON.stringify({ status: "awaiting_approval", approvalId: "appr_1", expiresAt: at, reason: "production" }) };
    expect(approvalOf(t)).toEqual({ approvalId: "appr_1", expiresAt: at, reason: "production" });
    expect(approvalOf({ ...t, pending: true })).toBeNull();
    expect(approvalOf({ ...t, result: '{"ok":true}' })).toBeNull();
    expect(approvalOf({ ...t, result: "awaiting_approval but not json" })).toBeNull();
  });

  it("reads the coding task an approval started", () => {
    expect(codingTaskOf('{"id":"code_1","environmentId":"env_1","title":"fix"}')).toEqual({ id: "code_1", environmentId: "env_1", title: "fix" });
    expect(codingTaskOf("Done (HTTP 202).")).toBeNull();
  });
});

describe("memory (D159)", () => {
  it("reads a suggested note and appends it once", () => {
    expect(noteOf({ id: "m", name: "remember", input: { scope: "project", note: " api is the gateway " }, result: "Suggested." })).toEqual({ scope: "project", note: "api is the gateway" });
    expect(noteOf({ id: "m", name: "remember", input: { scope: "team", note: "x" } })).toBeNull();
    expect(noteOf({ id: "m", name: "remember", input: { scope: "project", note: "x" }, isError: true })).toBeNull();
    expect(appendNote("", "a")).toBe("a");
    expect(appendNote("a\n\nb", "c")).toBe("a\nb\nc");
    expect(appendNote("API is the gateway", "api is the gateway")).toBe("API is the gateway");
  });
});

describe("context and usage", () => {
  it("names the page and the tokens", () => {
    expect(pageOf("api · Kild", "/p/1/e/2")).toBe("api (/p/1/e/2)");
    expect(pageOf("", "/settings")).toBe("/settings");
    expect(usageText({ inputTokens: 1204, outputTokens: 310, cacheReadTokens: 18400, cacheWriteTokens: 0 })).toBe("1,204 in · 310 out · 18,400 read from cache");
    expect(usageText(undefined)).toBe("");
  });

  it("lists a web search's sources, links only", () => {
    const t: ToolUI = { id: "w", name: "web_search", input: { query: "kild" }, result: JSON.stringify({ query: "kild", sources: [{ title: "Kild", url: "https://kild.dev" }, { title: "bad", url: "javascript:alert(1)" }] }) };
    expect(webSearchOf(t)).toEqual({ query: "kild", sources: [{ title: "Kild", url: "https://kild.dev" }] });
  });

  it("says which router rule matched", () => {
    const r = { valid: true, result: { outcome: "respond", status: 204, steps: [{ ruleId: "r1", name: "CORS headers", matched: true }, { ruleId: "r2", name: "CORS preflight", matched: true }] } };
    expect(routerTryOf(JSON.stringify(r))).toBe("matched CORS headers, CORS preflight: answers 204");
    expect(routerTryOf(JSON.stringify({ valid: true, result: { outcome: "service", steps: [{ ruleId: "r1", matched: false }] } }))).toBe("no rule matched: goes to the service");
    expect(routerTryOf(JSON.stringify({ valid: false, errors: [{}] }))).toBe("invalid rules (1 problem)");
  });
});

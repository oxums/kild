import { describe, expect, it } from "vitest";
import { ndjsonLines, type StreamLine } from "./api";
import { applyLine, changedDraft, mentionAt, panelAdded, preview, suggestionsOf, toolLabel, toolSpinner, type ItemUI } from "./logic";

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

  it("keeps a follow-up's error when the model never replied (the stored conversation ends with the question)", () => {
    // What store.send starts with: the question and an empty answer that shows Thinking.
    let items: ItemUI[] = [
      { role: "user", text: "deploy mastodon", tools: [] },
      { role: "assistant", text: "Domain?", tools: [] },
      { role: "user", text: "generate one", tools: [] },
      { role: "assistant", text: "", tools: [] },
    ];
    items = applyLine(items, { type: "error", text: "model provider ai: the model sent nothing for 5m0s", at });
    expect(items).toHaveLength(4);
    items = applyLine(items, {
      type: "done",
      conversation: {
        id: "c",
        title: "deploy mastodon",
        createdAt: at,
        updatedAt: at,
        items: [
          { role: "user", text: "deploy mastodon" },
          { role: "assistant", text: "Domain?" },
          { role: "user", text: "generate one" },
        ],
      },
    });
    expect(items).toHaveLength(4);
    expect(items[1]?.error).toBeUndefined();
    expect(items[3]).toMatchObject({ role: "assistant", text: "", error: "model provider ai: the model sent nothing for 5m0s" });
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
    expect(toolLabel("sleep-environment", {}, true)).toBe("Asked to sleep environment");
    expect(toolLabel("delete-issue", {}, true)).toBe("Asked to delete error");
    expect(toolLabel("get-environment-view")).toBe("Read environment view");
    expect(toolLabel("resource-logs")).toBe("Read logs");
    expect(toolLabel("list-port-servers")).toBe("Looked where the port can open");
    expect(toolLabel("switch-port-server", { to: "berlin" }, true)).toBe("Asked to switch to berlin");
    expect(toolLabel("delete-monitor")).toBe("Asked to delete monitor");
    expect(toolLabel("update-saved-query")).toBe("Asked to change saved query");
    expect(toolLabel("frobnicate-things")).toBe("frobnicate things");
    expect(toolLabel("run", { command: "npm   test" })).toBe("Ran npm test");
    expect(toolLabel("write_file", { path: "src/health.js", content: "x" })).toBe("Wrote src/health.js");
    expect(toolLabel("shell", { action: "run", command: "go test ./..." })).toBe("Ran go test ./...");
    expect(toolLabel("shell", { action: "stop", session_id: "shell-1" })).toBe("Stopped shell-1");
    expect(toolLabel("grep_files", { pattern: "healthz" })).toBe("Searched for healthz");
    expect(toolLabel("subagent", { action: "message", message: "Read the diff" })).toBe("Asked a subagent: Read the diff");
    expect(toolLabel("subagent", { action: "status" })).toBe("Looked after a subagent");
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

describe("panelAdded", () => {
  const result = JSON.stringify({ dashboardId: "dash_1", dashboardName: "Latency", shared: false, created: true, panel: { id: "pnl_1", title: "p95" } });
  const t = { id: "1", name: "add-dashboard-panel", input: { id: "prj_1", body: { title: "p95", query: "http rollup count" } }, result };
  it("reads what was added", () => {
    expect(panelAdded(t)).toEqual({ projectId: "prj_1", dashboardId: "dash_1", dashboardName: "Latency", panelId: "pnl_1", title: "p95", created: true });
    expect(toolLabel(t.name, t.input)).toBe("Added panel p95");
  });
  it("ignores other, failed, running and unreadable calls", () => {
    expect(panelAdded({ ...t, name: "get-dashboard" })).toBeNull();
    expect(panelAdded({ ...t, isError: true, result: "HTTP 403: forbidden" })).toBeNull();
    expect(panelAdded({ ...t, pending: true })).toBeNull();
    expect(panelAdded({ ...t, result: "not json" })).toBeNull();
    expect(panelAdded({ ...t, input: {} })).toBeNull();
  });
});

describe("mentions", () => {
  it("finds the @token before the caret", () => {
    expect(mentionAt("hi @we", 6)).toEqual({ start: 3, query: "we" });
    expect(mentionAt("@", 1)).toEqual({ start: 0, query: "" });
    expect(mentionAt("mail a@b", 8)).toBeNull();
    expect(mentionAt("hi @web now", 11)).toBeNull();
  });
});

describe("toolSpinner", () => {
  // Every default assistant tool (assistant.tools, core/assistant/assistant.go) and a few other API operations.
  it("maps tools to their spinner", () => {
    for (const n of ["resource-logs", "search-project-logs", "count-project-logs", "share-resource-logs", "log-share-providers"]) expect(toolSpinner(n).kind).toBe("knot");
    for (const n of ["resource-variables", "variable-catalog", "resolve-resource-variables", "reveal-webhook-secret"]) expect(toolSpinner(n).kind).toBe("vault");
    for (const n of ["stage-change", "discard-change", "discard-changeset", "deploy-template", "stage-function", "stage-import", "propose-coding-task", "delete-project", "update-dashboard", "create-monitor", "take-volume-snapshot", "switch-port-server"]) expect(toolSpinner(n).kind).toBe("beacon");
    for (const n of ["list-projects", "list-environments", "list-templates", "list-environment-deployments", "list-resource-deployments", "list-project-activity", "list-function-invocations", "list-component-catalog", "list-port-servers"]) expect(toolSpinner(n).kind).toBe("lenticular");
    for (const n of ["query-telemetry", "validate-telemetry-query", "get-telemetry-query-schema", "telemetry-status", "resource-metrics", "sandbox-metrics", "query-project-metrics", "list-dashboards", "get-dashboard", "add-dashboard-panel", "get-project-egress-usage", "live-stats"]) expect(toolSpinner(n).kind).toBe("lockstep");
    expect(toolSpinner("search-project-logs").kind).toBe("knot"); // logs still win
    for (const n of ["get-project", "get-environment-view", "get-changeset", "get-template", "render-template", "get-deployment", "get-function", "check-function", "read_attachment", "catalog-login", undefined]) expect(toolSpinner(n).kind).toBe("stencil");
    expect(toolSpinner("search-project-logs").label).toBe("Reading logs");
  });
});

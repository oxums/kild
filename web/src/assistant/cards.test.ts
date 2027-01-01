import { describe, expect, it } from "vitest";
import { webSearchOf, type ToolUI } from "./logic";

describe("context and usage", () => {
  it("lists a web search's sources, links only", () => {
    const t: ToolUI = { id: "w", name: "web_search", input: { query: "kild" }, result: JSON.stringify({ query: "kild", sources: [{ title: "Kild", url: "https://kild.dev" }, { title: "bad", url: "javascript:alert(1)" }] }) };
    expect(webSearchOf(t)).toEqual({ query: "kild", sources: [{ title: "Kild", url: "https://kild.dev" }] });
  });
});

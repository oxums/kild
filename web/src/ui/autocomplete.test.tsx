// The schema `examples` autocomplete: suggestions come from string examples only, filter
// as you type, pick with the keyboard, and free text stays allowed.
import { act, useState } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, describe, expect, it } from "vitest";
import { suggestionsOf } from "@/forms/validate";
import { AutocompleteInput } from "./autocomplete";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const PATHS = ["/health", "/healthz", "/api/health", "/ready", "/readyz", "/livez", "/status", "/ping", "/"];

describe("suggestionsOf", () => {
  it("takes a string field's examples, once each", () => {
    expect(suggestionsOf({ type: "string", examples: ["/a", "/a", 3, "/b"] })).toEqual(["/a", "/b"]);
    expect(suggestionsOf({ type: "integer", examples: [1, 2] })).toEqual([]);
    expect(suggestionsOf({ type: "string" })).toEqual([]);
  });
});

let root: ReturnType<typeof createRoot> | null = null;
afterEach(() => {
  act(() => root?.unmount());
  document.body.innerHTML = "";
});

describe("AutocompleteInput", () => {
  it("filters suggestions as you type and keeps free text", async () => {
    let last = "";
    function Harness() {
      const [v, setV] = useState("");
      last = v;
      return <AutocompleteInput aria-label="Healthcheck path" value={v} onChange={setV} items={PATHS} />;
    }
    const el = document.createElement("div");
    document.body.append(el);
    root = createRoot(el);
    await act(async () => root!.render(<Harness />));
    const input = el.querySelector("input")!;
    const type = async (text: string) => {
      await act(async () => {
        input.focus();
        const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
        set.call(input, text);
        input.dispatchEvent(new Event("input", { bubbles: true }));
        input.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true }));
      });
      await act(() => new Promise((r) => setTimeout(r, 50)));
    };
    await type("read");
    const options = () => [...document.querySelectorAll("[role=option]")].map((o) => o.textContent);
    expect(options()).toEqual(["/ready", "/readyz"]);
    await type("/my-own-check");
    expect(options()).toEqual([]);
    expect(last).toBe("/my-own-check");
  });
});

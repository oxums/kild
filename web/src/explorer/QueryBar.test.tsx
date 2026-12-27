// The query bar in a browser-like DOM: Tab takes a suggestion, Enter runs
// instead of taking one unless the arrows chose it, and the spark button puts
// the model's query into the bar (fake backends, no model) and undoes it.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, useState } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { setAssistantApi, type AssistantApi } from "@/assistant/api";
import { TooltipProvider } from "@/ui/tooltip";
import { setQueryApi, type QueryAnswer, type QueryApi, type QueryWriteInput } from "./api";
import { QueryBar } from "./QueryBar";
import { QueryField } from "./QueryField";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: ReturnType<typeof createRoot> | null = null;
afterEach(() => {
  act(() => root?.unmount());
  document.body.innerHTML = "";
  setQueryApi(null);
  setAssistantApi(null);
});

const tick = (ms = 0) => act(() => new Promise((r) => setTimeout(r, ms)));

async function mount(props: { initial?: string; projectId?: string; history?: string[]; field?: boolean; onRun?: (q?: string) => void; onWritten?: (a: QueryAnswer) => void } = {}) {
  let last = props.initial ?? "";
  function Harness() {
    const [v, setV] = useState(last);
    last = v;
    if (props.field) return <QueryField projectId="prj_1" value={v} onChange={setV} />;
    return <QueryBar value={v} onChange={setV} onRun={props.onRun ?? (() => undefined)} diagnostics={[]} projectId={props.projectId} history={props.history} viz="line" onWritten={props.onWritten} />;
  }
  const el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  await act(async () =>
    root!.render(
      <QueryClientProvider client={qc}>
        <TooltipProvider>
          <Harness />
        </TooltipProvider>
      </QueryClientProvider>,
    ),
  );
  const ta = el.querySelector("textarea")!;
  const type = async (text: string) => {
    await act(async () => {
      ta.focus();
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(ta, text);
      ta.setSelectionRange(text.length, text.length);
      ta.dispatchEvent(new InputEvent("input", { bubbles: true, data: text.slice(-1), inputType: "insertText" }));
    });
  };
  const key = (k: string, init: KeyboardEventInit = {}, target: Element = ta) => act(async () => void target.dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true, ...init })));
  const options = () => [...document.querySelectorAll("[role=option]")].map((o) => o.querySelector("span")!.textContent);
  return { el, ta, type, key, options, value: () => last };
}

describe("QueryBar", () => {
  it("suggests as you type, shows the rest in grey, and Tab takes it", async () => {
    const b = await mount();
    await b.type("ht");
    expect(b.options()).toEqual(["http"]);
    expect(b.el.querySelector("pre")!.textContent).toContain("tpTab"); // the ghost and its key hint
    await b.key("Tab");
    expect(b.value()).toBe("http");
    await tick(300); // the list fades out
    expect(b.options()).toEqual([]);
  });

  it("suggests in an empty bar as soon as it is focused, then narrows as you type", async () => {
    const { ta, type, options } = await mount();
    expect(options()).toEqual([]);
    await act(async () => ta.focus());
    expect(options().length).toBeGreaterThan(1);
    await type("lo");
    expect(options()[0]).toBe("logs");
  });

  it("runs on Enter with suggestions open, and takes one only after the arrows moved to it", async () => {
    const onRun = vi.fn();
    const b = await mount({ onRun });
    await b.type("http ");
    expect(b.options()).toEqual(["{", "rollup", "|"]);
    await b.key("Enter");
    expect(onRun).toHaveBeenCalledTimes(1);
    expect(b.value()).toBe("http ");
    await b.key(" ", { ctrlKey: true });
    await b.key("ArrowDown");
    await b.key("Enter");
    expect(b.value()).toBe("http rollup ");
    expect(onRun).toHaveBeenCalledTimes(1);
  });

  it("closes brackets, and types through the closing one", async () => {
    const b = await mount({ initial: "http" });
    await act(async () => {
      b.ta.focus();
      b.ta.setSelectionRange(4, 4);
    });
    await b.key("{");
    expect(b.value()).toBe("http{}");
    await b.key("}");
    expect(b.value()).toBe("http{}");
    expect(b.ta.selectionStart).toBe(6);
  });

  it("walks the history from the start of the text, and back to what was typed", async () => {
    const b = await mount({ history: ["logs", "http"] });
    await b.type("metric cp");
    await act(async () => b.ta.setSelectionRange(0, 0));
    await b.key("Home"); // React hears of the moved caret with the next key
    await b.key("Escape");
    await b.key("ArrowUp");
    await b.key("ArrowUp");
    expect(b.value()).toBe("http");
    await b.key("ArrowDown");
    expect(b.value()).toBe("logs");
    await b.key("ArrowDown");
    expect(b.value()).toBe("metric cp");
  });

  it("says what is wrong under a form's field, ties it to the field, and drops it with the text", async () => {
    setQueryApi({ schema: async () => ({}), validate: async () => [{ code: "E_SYNTAX", severity: "error", message: "unknown source htp", fix: "Start with http", start: 0, end: 3 }] } as unknown as QueryApi);
    const b = await mount({ field: true, initial: "htp" });
    await tick(50);
    expect(b.ta.getAttribute("aria-invalid")).toBe("true");
    const said = () => document.getElementById(b.ta.getAttribute("aria-describedby") ?? "");
    expect(said()!.textContent).toBe("unknown source htp. Start with http");
    await b.type("");
    expect(said()).toBeNull();
    expect(b.ta.hasAttribute("aria-invalid")).toBe(false);
    expect(b.el.textContent).not.toContain("unknown source");
  });

  it("has no spark button without a project", async () => {
    const b = await mount();
    expect(b.el.querySelector("[data-spark-button]")).toBeNull();
  });

  it("puts the model's query into the bar, tells what changed, and undoes it", async () => {
    const asked: QueryWriteInput[] = [];
    setQueryApi({
      write: async (_p: string, input: QueryWriteInput) => {
        asked.push(input);
        return { query: "http rollup histogram(total_duration)", viz: "heatmap", kind: "histogram", explanation: "Dropped p95 so it draws as a heatmap." };
      },
    } as unknown as QueryApi);
    setAssistantApi({ status: async () => ({ assistant: true, coding: false, provider: "ai/fake", models: [], promptCaching: false, monthlyTokenLimit: 0 }) } as unknown as AssistantApi);
    const onWritten = vi.fn();
    const b = await mount({ initial: "http rollup histogram(total_duration) | p95", projectId: "prj_1", onWritten });
    await act(async () => (b.el.querySelector("[data-spark-button]") as HTMLButtonElement).click());
    await tick();
    const input = document.querySelector<HTMLInputElement>("[role=dialog] input")!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, "make it a heatmap");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await b.key("Enter", {}, input);
    await tick(300); // the answer, then the prompt fades out
    expect(asked).toEqual([{ request: "make it a heatmap", query: "http rollup histogram(total_duration) | p95", environment: undefined, viz: "line" }]);
    expect(b.value()).toBe("http rollup histogram(total_duration)");
    expect(onWritten).toHaveBeenCalledWith(expect.objectContaining({ viz: "heatmap" }));
    expect(document.querySelector("[role=dialog]")).toBeNull(); // no chat, and the prompt is gone
    expect(document.querySelector("output")!.textContent).toContain("Dropped p95");
    await b.key("z", { ctrlKey: true });
    expect(b.value()).toBe("http rollup histogram(total_duration) | p95");
  });

  it("says how to set a provider up when there is none", async () => {
    setAssistantApi({ status: async () => ({ assistant: true, coding: false, provider: "", problem: "invalid: no model provider is set up: add one in Settings", models: [], promptCaching: false, monthlyTokenLimit: 0 }) } as unknown as AssistantApi);
    const b = await mount({ projectId: "prj_1" });
    await b.key("i", { ctrlKey: true });
    await tick();
    const alert = document.querySelector("[role=dialog] [role=alert]")!;
    expect(alert.textContent).toContain("no model provider is set up");
    expect(alert.querySelector("button")!.textContent).toContain("Add provider");
    expect(document.querySelector("[role=dialog] input")).toBeNull();
  });
});

// A secret of several lines keeps its line breaks (a kubeconfig is YAML), and
// Test connection shows every check with its fix and command (D365).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { ApiError } from "@/api/api";
import type { JsonSchema } from "@/api/types";
import { SchemaForm, type TestResult } from "./SchemaForm";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const schema = {
  type: "object",
  properties: {
    kubeconfig: { type: "string", title: "Kubeconfig", "x-secret": true, "x-action": "test", "x-ui": { widget: "textarea" } },
    token: { type: "string", title: "Token", "x-secret": true },
  },
} as JsonSchema;

let el: HTMLDivElement;
let root: Root;
beforeEach(() => {
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => root.unmount());
  el.remove();
});

const show = async (onChange: (v: Record<string, unknown>) => void = () => {}, onTest?: () => Promise<TestResult>, value = {}) =>
  act(async () => root.render(<SchemaForm schema={schema} value={value} onChange={onChange} onTest={onTest} />));

describe("a secret of several lines", () => {
  it("has a field that keeps line breaks, hidden until asked", async () => {
    let got: Record<string, unknown> = {};
    await show((v) => (got = v));
    const ta = el.querySelector("textarea")!;
    expect(ta.className).toContain("text-security:disc");
    const text = "apiVersion: v1\nkind: Config\n";
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(ta, text);
      ta.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(got.kubeconfig).toBe(text);
    await act(async () => el.querySelector<HTMLButtonElement>('button[aria-label="Show"]')!.click());
    expect(el.querySelector("textarea")!.className).not.toContain("text-security:disc");
    expect(el.querySelectorAll('input[type="password"]')).toHaveLength(1); // the token stays a line
  });
});

const press = () => act(async () => [...el.querySelectorAll("button")].find((b) => b.textContent?.includes("Test connection"))!.click());

describe("Test connection", () => {
  it("lists what it found, and the fix with its command", async () => {
    await show(undefined, async () => ({
      ok: false,
      message: "kild may not: create jobs",
      steps: [
        { id: "cluster", state: "ok", what: "Cluster", why: "Kubernetes v1.37.0" },
        { id: "rights", state: "error", what: "Rights", why: "kild may not: create jobs", fix: "Apply Kild's role", command: "kubectl apply -f - <<'YAML'\nkind: ClusterRole\nYAML" },
      ],
    }));
    await press();
    const text = el.querySelector('[aria-label="What the test found"]')!.textContent;
    for (const s of ["Kubernetes v1.37.0", "Apply Kild's role"]) expect(text).toContain(s);
    // A command of several lines is read before it is run: whole, and in reach of the keyboard.
    const command = el.querySelector<HTMLElement>('pre[aria-label="Command"]')!;
    expect([command.textContent, command.tabIndex]).toEqual(["kubectl apply -f - <<'YAML'\nkind: ClusterRole\nYAML", 0]);
    expect(el.querySelector("output")!.textContent).toBe("Failed: Rights"); // the row says the rest
  });

  it("says why it could not be asked", async () => {
    await show(undefined, async () => {
      throw new ApiError(502, "The component did not answer", "c/kubernetes is restarting");
    });
    await press();
    expect(el.querySelector("output")!.textContent).toBe("The component did not answer: c/kubernetes is restarting");
  });

  it("is there only for a component that can be tested", async () => {
    await act(async () => root.render(<SchemaForm schema={{ type: "object", properties: { host: { type: "string" } } }} value={{}} onChange={() => {}} onTest={async () => ({ ok: true, message: "" })} />));
    expect(el.textContent).not.toContain("Test connection");
  });
});

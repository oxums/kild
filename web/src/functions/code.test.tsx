// Who loads a function's code (D455): an open editor, and nobody else. Moving
// through the dashboard asks the server without it, and a file nobody edited
// goes back as its digest.
import { createHash } from "node:crypto";
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { sha256Hex } from "@/lib/sha256";
import { o } from "@/traces/http";
import { functionsApi, wireSpec, type FnFile, type Spec } from "./api";
import { withContents } from "./code";
import { FunctionTab } from "./FunctionTab";
import { digestOf, fileSize, hasRefs, isDirty, keepContents, setContent, specKey } from "./logic";

vi.mock("./CodeEditor", () => ({ default: ({ path, value }: { path: string; value: string }) => <textarea aria-label={path} value={value} readOnly /> }));
vi.mock("./ConnectionsPanel", () => ({ ConnectionsPanel: () => null }));
vi.mock("@/nodes/queries", async (original) => ({ ...(await original<object>()), useIsAdmin: () => true }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const sum = (s: string) => `sha256:${createHash("sha256").update(s).digest("hex")}`;
const ref = (path: string, content: string) => ({ path, content: "", digest: sum(content), bytes: Buffer.byteLength(content) });
const CODE = "export default { fetch: () => new Response('the code') };\n";
const EDITED = `${CODE}// not deployed\n`;

describe("sha256Hex", () => {
  it.each([0, 1, 55, 56, 63, 64, 65, 119, 120, 1000, 70_001])("agrees with Node's on %i bytes", (n) => {
    const b = Uint8Array.from({ length: n }, (_, i) => (i * 31 + 7) & 255);
    expect(sha256Hex(b)).toBe(createHash("sha256").update(b).digest("hex"));
  });
});

describe("files known by their digest", () => {
  const spec = (...files: FnFile[]): Spec => ({ entry: "index.js", files });
  const whole = spec({ path: "index.js", content: CODE }, { path: "a.bin", content: "AAEC", encoding: "base64" });
  const light = spec(ref("index.js", CODE), { path: "a.bin", content: "", encoding: "base64", digest: `sha256:${createHash("sha256").update(Buffer.from([0, 1, 2])).digest("hex")}`, bytes: 3 });

  it("are the same as the files themselves, and not as others", () => {
    expect(specKey(light)).toBe(specKey(whole));
    expect(isDirty(setContent(whole, "index.js", EDITED), light)).toBe(true);
    expect(isDirty(setContent(setContent(whole, "index.js", EDITED), "index.js", CODE), light)).toBe(false); // typed back
    expect(fileSize(light.files![1]!)).toBe(3);
  });
  it("lose the digest when they are edited, and keep it on the way to the server", () => {
    const mine = setContent(light, "index.js", EDITED);
    expect(digestOf(mine.files![0]!)).toBe(sum(EDITED));
    expect(wireSpec(mine).files).toEqual([{ path: "index.js", content: EDITED }, { path: "a.bin", content: "", encoding: "base64", digest: digestOf(light.files![1]!) }]);
  });
  it("take the contents an open editor has already", () => {
    expect(keepContents(light, whole).files).toEqual(whole.files);
    expect(hasRefs(keepContents(light, spec()))).toBe(true);
  });
});

// ---- the Code tab against a server ----

const view = (id: string, o: { preset?: string; workcopy?: boolean; whole: boolean }) => {
  const files = (content: string) => (o.whole ? { files: [{ path: "index.js", content }] } : {});
  const list = (content: string) => (o.whole ? {} : { fileList: [{ path: "index.js", bytes: Buffer.byteLength(content), digest: sum(content) }] });
  const spec = { entry: "index.js", http: {}, limits: {}, permissions: {}, ...(o.preset && { preset: o.preset }) };
  return {
    id, environmentId: "env_1", projectId: "prj_1", name: id, revision: 3, runner: o.preset ? "cmp_wasm" : "cmp_deno", publicPath: `/fn/${id}/`, invokePath: `/v1/functions/${id}/invoke/`, schedules: [],
    spec: { ...spec, ...files(CODE) }, ...list(CODE),
    ...(o.workcopy && !o.whole && { workcopy: { functionId: id, environmentId: "env_1", baseRevision: 3, head: 3, version: 9, dirty: true, stale: false, client: "vscode", updatedAt: "2026-12-29T10:00:00Z", spec, ...list(EDITED) } }),
  };
};
const runners = [
  { id: "cmp_deno", name: "Deno", component: "f/deno", available: true, tier: "isolate", artifacts: false },
  { id: "cmp_wasm", name: "Wasm", component: "f/wasm", available: true, tier: "isolate", artifacts: true, presets: ["javascript"] },
];

interface Asked {
  method: string;
  url: URL;
  body: string;
  answer: string;
}
let asked: Asked[] = [];
let made: Record<string, { preset?: string; workcopy?: boolean }> = {};

async function serve(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const req = new Request(input instanceof Request ? input : new URL(String(input), "http://kild.test"), init);
  const url = new URL(req.url);
  const whole = url.searchParams.get("code") !== "false";
  const [, , , id = "", rest = ""] = url.pathname.split("/");
  const answer = (() => {
    if (url.pathname === "/v1/function-runners") return runners;
    if (url.pathname === "/v1/function-toolchains") return [];
    if (!url.pathname.startsWith("/v1/functions/") || !made[id]) return { items: [] };
    if (rest === "workcopy") {
      const content = made[id].workcopy ? EDITED : CODE;
      return { functionId: id, environmentId: "env_1", baseRevision: 3, head: 3, version: made[id].workcopy ? 9 : 0, dirty: !!made[id].workcopy, stale: false, spec: { entry: "index.js", ...(whole && { files: [{ path: "index.js", content }] }) }, ...(!whole && { fileList: [{ path: "index.js", bytes: content.length, digest: sum(content) }] }) };
    }
    if (rest === "check") return { errors: [], warnings: [] };
    if (rest) return { items: [] };
    if (req.method === "PUT") return { function: view(id, { ...made[id], whole }), revision: 4, warnings: [] };
    return view(id, { ...made[id], whole });
  })();
  const text = JSON.stringify(answer);
  asked.push({ method: req.method, url, body: await req.text(), answer: text });
  return new Response(text, { headers: { "Content-Type": "application/json" } });
}

let host: HTMLElement;
let root: Root;
const settle = () => act(async () => void (await new Promise((r) => setTimeout(r, 60))));
const open = async (id: string) => {
  await act(async () => root.render(<QueryClientProvider client={queryClient}><FunctionTab key="tab" envId="env_1" resource={{ id, kind: "function", name: id } as Resource} /></QueryClientProvider>));
  await settle();
};
const withCode = () => asked.filter((a) => a.answer.includes("the code") || a.body.includes("the code"));

beforeEach(() => {
  asked = [];
  vi.stubGlobal("fetch", serve);
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  o.client.setConfig({ baseUrl: "http://kild.test" });
  queryClient.clear();
  host = document.body.appendChild(document.createElement("div"));
  root = createRoot(host);
});
afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  o.client.setConfig({ baseUrl: undefined });
  vi.unstubAllGlobals();
});

describe("moving through the dashboard", () => {
  it("never loads a function's code, also with changes nobody deployed", async () => {
    made = { fn_a: {}, fn_b: { workcopy: true } };
    await open("fn_a");
    expect(host.textContent).toContain("index.js");
    await open("fn_b");
    await act(async () => void (await new Promise((r) => setTimeout(r, 700)))); // the check of what is not deployed yet
    expect(host.textContent).toContain("No problems found");
    await open("fn_a");
    expect(asked.filter((a) => a.url.pathname.startsWith("/v1/functions/")).length).toBeGreaterThan(2);
    expect(withCode()).toEqual([]);
    expect(asked.map((a) => a.url.pathname)).not.toContain("/v1/functions/fn_b/workcopy"); // it came with the function
  });

  it("deploys what it never loaded", async () => {
    made = { fn_b: { workcopy: true } };
    await open("fn_b");
    const deploy = [...host.querySelectorAll("button")].find((b) => b.textContent === "Deploy")!;
    await act(async () => deploy.click());
    await settle();
    const put = asked.find((a) => a.method === "PUT")!;
    expect(JSON.parse(put.body)).toMatchObject({ spec: { files: [{ path: "index.js", content: "", digest: sum(EDITED) }] }, baseRevision: 3, deploy: true });
    expect(put.url.searchParams.get("code")).toBe("false");
    expect(withCode()).toEqual([]);
  });

  it("loads it once for an open editor", async () => {
    made = { fn_c: { preset: "javascript" } };
    await open("fn_c");
    await settle();
    expect(host.querySelector<HTMLTextAreaElement>("textarea[aria-label='index.js']")?.value).toBe(CODE);
    expect(withCode()).toHaveLength(1);
  });

  it("says so when the file is not there any more", async () => {
    made = { fn_a: {} };
    await expect(withContents("fn_a", [ref("index.js", "older code")])).rejects.toMatchObject({ code: "function_code_gone" });
    expect((await functionsApi.get("fn_a")).spec.files).toEqual([ref("index.js", CODE)]);
  });
});

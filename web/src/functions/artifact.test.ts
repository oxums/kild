import { QueryClientProvider } from "@tanstack/react-query";
import { act, createElement, type ChangeEvent, type ReactElement } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import type { Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { functionsApi, setFunctionsApi, type FunctionsApi, type FunctionView, type Spec } from "./api";
import { componentError, dropUpload, startUpload, uploadLine, useUpload, type Upload } from "./artifact";
import { ConfigPanel } from "./ConfigPanel";
import { FunctionTab } from "./FunctionTab";
import { mockFunctions } from "./mock";
import { putFunction, qkf } from "./queries";
import { FunctionSourceSection } from "./SourceSection";
import { toast } from "@/ui/toast";
import { workcopyApi, type FunctionWorkcopy } from "./workcopy";

vi.mock("@/ui/toast", () => ({ toast: vi.fn() }));
// A native select stands in: the menu of the real one is ui/select's to test.
vi.mock("@/ui/select", () => ({
  Select: (p: { value?: string; onChange(v: string): void; items: { value: string; label: string }[]; "aria-label"?: string }) =>
    createElement("select", { "aria-label": p["aria-label"], value: p.value ?? "", onChange: (e: ChangeEvent<HTMLSelectElement>) => p.onChange(e.target.value) }, p.items.map((i) => createElement("option", { key: i.value, value: i.value }, i.label))),
}));

const COMPONENT = [0x00, 0x61, 0x73, 0x6d, 0x0d, 0x00, 0x01, 0x00];
const bytesOf = (s: string) => [...new TextEncoder().encode(s)];
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
afterEach(() => {
  setFunctionsApi(null);
  vi.restoreAllMocks();
  vi.mocked(toast).mockClear();
});

describe("componentError", () => {
  const err = (head: number[], size = 1000, max?: number) => componentError("app.wasm", new Uint8Array(head), size, max);
  it("takes a component that fits", () => {
    expect(err(COMPONENT)).toBeUndefined();
    expect(err(COMPONENT, 1000, 1000)).toBeUndefined();
    expect(err(COMPONENT, 70 << 20, 64 << 20)).toMatch(/is 70\.0mb.*at most 64\.0mb.*functions\.artifact\.max_bytes/);
  });
  it("says what another file is, and how to get a component", () => {
    expect(err([], 0)).toMatch(/is empty/);
    expect(err([0, 0x61, 0x73, 0x6d, 1, 0, 0, 0])).toMatch(/core WebAssembly module.*wasm32-wasip2.*wasm-tools component new/);
    expect(err([0, 0x61, 0x73, 0x6d, 0x0e, 0, 1, 0])).toMatch(/toolchain/);
    expect(err([0x7f, 0x45, 0x4c, 0x46, 2, 1, 1, 0])).toBeUndefined(); // a .cwasm: the server knows if an admin trusts it
    expect(err([0x1f, 0x8b, 8, 0, 0, 0, 0, 0])).toMatch(/gzip/);
    expect(err([0x50, 0x4b, 3, 4, 0, 0, 0, 0])).toMatch(/zip/);
    expect(err(bytesOf("(module\n"))).toMatch(/is text.*wasm-tools parse/);
    expect(err(bytesOf("hi"), 2)).toMatch(/is text/);
    expect(err([0, 0x61, 0x73, 0x6d], 4)).toMatch(/only 4 bytes/);
    expect(err([0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 0x34])).toMatch(/doesn't start like a WebAssembly file/);
  });
});

it("uploadLine lets the shell fill in the token and quotes the rest", () => {
  expect(uploadLine("res_1", "https://kild.example.com", "it's app.wasm")).toBe(
    `curl --fail-with-body -T 'it'\\''s app.wasm' -H "Authorization: Bearer $KILD_TOKEN" 'https://kild.example.com/v1/functions/res_1/artifact?name=it'\\''s%20app.wasm'`,
  );
});

describe("startUpload", () => {
  const file = new File([new Uint8Array(COMPONENT)], "app.wasm");
  const artifact = { digest: "sha256:new", manifest: "sha256:m", size: 8, name: "app.wasm" };
  const fnOf = (id: string, spec: Partial<Spec>, revision = 3) => ({ id, name: "hello", revision, spec: { http: {}, limits: {}, permissions: {}, ...spec } }) as FunctionView;
  const use = (api: Partial<FunctionsApi>) => setFunctionsApi(api as FunctionsApi);
  /** What the card would see. */
  let shown: Upload | undefined;
  const watch = async (id: string) => {
    const root = createRoot(document.createElement("div"));
    const Probe = () => {
      shown = useUpload(id);
      return null;
    };
    await act(async () => root.render(createElement(Probe)));
  };

  it("replaces an uploaded component in one call", async () => {
    const fn = fnOf("f1", { artifact: { digest: "sha256:old", manifest: "sha256:o" } });
    const put = vi.fn(async () => ({ function: fnOf("f1", { artifact }, 4), revision: 4 }));
    use({ putArtifact: put as unknown as FunctionsApi["putArtifact"] });
    await startUpload(fn, file);
    expect(put).toHaveBeenCalledOnce();
    expect(queryClient.getQueryData<FunctionView>(qkf.fn("f1"))?.revision).toBe(4);
  });

  it("takes a fetched function to Manual: keeps the component, then saves what is there now with it", async () => {
    const fn = fnOf("f2", { source: { kind: "oci", ref: "a/b:1" } });
    queryClient.setQueryData(qkf.fn("f2"), fnOf("f2", { source: { kind: "oci", ref: "a/b:1" }, schedules: [{ cron: "@daily" }] }, 5));
    const save = vi.fn(async () => ({ function: fnOf("f2", { artifact }, 6), revision: 6 }));
    use({ uploadArtifact: (async () => artifact) as FunctionsApi["uploadArtifact"], save: save as unknown as FunctionsApi["save"] });
    await startUpload(fn, file);
    expect(save).toHaveBeenCalledWith("f2", { spec: expect.objectContaining({ artifact, source: { kind: "manual" }, schedules: [{ cron: "@daily" }] }), baseRevision: 5, deploy: true });
  });

  it("keeps one for a runner that is only picked, deploys nothing, and says so when the tab is closed", async () => {
    const upload = vi.fn(async () => artifact);
    use({ uploadArtifact: upload as unknown as FunctionsApi["uploadArtifact"] }); // a save would throw
    await startUpload(fnOf("f5", { files: [{ path: "index.js", content: "" }] }), file, undefined, "cmp_wasm");
    expect(upload).toHaveBeenCalledWith("f5", file, expect.objectContaining({ runner: "cmp_wasm" }));
    expect(toast).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ title: "Uploaded app.wasm", description: expect.stringMatching(/^Nothing is deployed yet/) }));
    await watch("f5");
    expect(shown?.artifact).toEqual(artifact);
    await act(async () => dropUpload("f5"));
    expect(shown).toBeUndefined();
  });

  it("keeps a failed one to try again, says when the file itself is wrong, and never sends that", async () => {
    await watch("f3");
    const put = vi.fn(async () => Promise.reject(new ApiError(0, "Can't reach the server", "Check your connection.")));
    use({ putArtifact: put as unknown as FunctionsApi["putArtifact"] });
    await act(async () => startUpload(fnOf("f3", {}), file));
    expect(shown).toMatchObject({ state: "failed", badFile: false, error: "Can't reach the server: Check your connection." });
    await act(async () => startUpload(fnOf("f3", {}), new File(["(module)"], "app.wat")));
    expect(shown).toMatchObject({ state: "failed", badFile: true });
    expect(put).toHaveBeenCalledOnce();
    await act(async () => shown?.cancel());
    expect(shown).toBeUndefined();
  });

  it("shows progress and forgets a cancelled one", async () => {
    await watch("f4");
    let progress: ((sent: number, total: number) => void) | undefined;
    use({
      putArtifact: ((_id: string, _f: File, o: { signal: AbortSignal; onProgress(sent: number, total: number): void }) => {
        progress = o.onProgress;
        return new Promise((_, no) => o.signal.addEventListener("abort", () => no(new DOMException("", "AbortError"))));
      }) as unknown as FunctionsApi["putArtifact"],
    });
    let done!: Promise<void>;
    await act(async () => {
      done = startUpload(fnOf("f4", {}), file);
      await vi.waitFor(() => expect(progress).toBeDefined());
      progress!(4, 8);
    });
    expect(shown).toMatchObject({ state: "sending", sent: 4 });
    await act(async () => progress!(8, 8));
    expect(shown?.state).toBe("saving");
    await act(async () => {
      shown?.cancel();
      await done;
    });
    expect(shown).toBeUndefined();
  });
});

describe("a component's screens", () => {
  let el: HTMLElement;
  let close: () => Promise<void>;
  const show = async (node: ReactElement) => {
    el = document.body.appendChild(document.createElement("div"));
    const root = createRoot(el);
    close = () => act(async () => root.unmount());
    await act(async () => root.render(createElement(QueryClientProvider, { client: queryClient }, node)));
    for (let i = 0; i < 5; i++) await act(async () => new Promise((r) => setTimeout(r, 0))); // the queries settle
  };
  const button = (label: string) => [...el.querySelectorAll("button")].find((b) => b.textContent?.trim() === label || b.getAttribute("aria-label") === label);
  const click = (label: string) => act(async () => button(label)!.click());
  const pick = (f: File) => {
    const input = [...el.querySelectorAll<HTMLInputElement>("input[type=file]")].find((i) => i.accept.includes(".wasm"))!;
    Object.defineProperty(input, "files", { value: [f] });
    input.dispatchEvent(new Event("change", { bubbles: true }));
  };
  const pickRunner = (id: string) =>
    act(async () => {
      const select = el.querySelector<HTMLSelectElement>("select[aria-label=Runner]")!;
      Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(select, id);
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
  /** A deployed function of the mock on f/wasm. */
  const deployed = async (p: object = {}) => {
    vi.useFakeTimers();
    setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi); // error texts look up the settings they name
    const api = mockFunctions();
    setFunctionsApi(api);
    const { function: fn } = await api.create("env_prod", { name: "hello", runner: "cmp_wasm", ...p });
    vi.advanceTimersByTime(2000);
    vi.useRealTimers();
    return { id: fn.id, kind: "function", name: "hello" } as Resource;
  };
  const tab = (resource: Resource) => show(createElement(FunctionTab, { envId: "env_prod", resource }));

  it("shows the component in place of files, and what is wrong with a picked file", async () => {
    await tab(await deployed());
    expect(el.textContent).toContain("starter.wasm");
    expect(el.textContent).toContain("wasi-http@0.2");
    expect(el.textContent).not.toContain("Open in VS Code");
    await act(async () => {
      pick(new File(["(module)"], "app.wat"));
      await vi.waitFor(() => expect(el.querySelector("[role=alert]")?.textContent).toMatch(/app\.wat is text/));
    });
    expect(button("Try again")).toBeUndefined(); // the same file can't work
  });

  it("shows what the deployed component exports", async () => {
    const resource = await deployed();
    await tab(resource);
    expect([...el.querySelectorAll("[aria-label=Exports] li")].map((x) => x.textContent)).toEqual(["HTTP"]);
  });

  it("explains fuel and warm reuse by their effect, and leaves an unset limit out of the spec", async () => {
    const resource = await deployed();
    const fn = await functionsApi.get(resource.id);
    const runner = (await functionsApi.runners()).find((r) => r.component === "f/wasm")!;
    const setSpec = vi.fn();
    await show(createElement(ConfigPanel, { envId: "env_prod", fn, spec: { ...fn.spec, limits: { reuse: true } }, setSpec, runner }));
    expect(el.textContent).toContain("memory from one request is visible to the next");
    expect(el.textContent).toContain("counting makes the function slower");
    expect(el.textContent).toContain("gets an HTTP POST on it"); // the starter has no scheduled()
    await act(async () => el.querySelector<HTMLElement>("[aria-label='Reuse a warm instance']")!.click());
    expect(setSpec).toHaveBeenLastCalledWith(expect.objectContaining({ limits: { reuse: undefined } }));
    // A runner that can do neither (or an older one) shows neither.
    await show(createElement(ConfigPanel, { envId: "env_prod", fn: { ...fn, exports: ["http", "schedule", "queue"] }, spec: fn.spec, setSpec, runner: { ...runner, fuel: undefined, reuse: undefined } }));
    expect(el.textContent).not.toContain("Reuse a warm instance");
    expect(el.textContent).toContain("scheduled() handler runs on it");
  });

  it("moves a function of files to a picked runner: the upload joins the draft, also when the tab closes meanwhile, and Deploy sends both", async () => {
    const resource = await deployed({ runner: "cmp_deno" });
    // Unsaved edits from the VS Code editor: the first read brings them in, and must not undo the upload later.
    const { spec } = await functionsApi.get(resource.id);
    const wc = { functionId: resource.id, version: 7, spec: { ...spec, schedules: [{ cron: "@daily" }] } } as FunctionWorkcopy;
    vi.spyOn(workcopyApi, "get").mockResolvedValue(wc);
    putFunction(await functionsApi.get(resource.id)); // read before: the tab asks for the working copy by itself
    const put = vi.spyOn(workcopyApi, "put").mockResolvedValue(wc);
    await tab(resource);
    await pickRunner("cmp_wasm");
    expect(el.textContent).toContain("runs one compiled component, not source files");
    expect(button("Deploy")!.disabled).toBe(true);

    await act(async () => pick(new File([new Uint8Array(COMPONENT)], "app.wasm")));
    await act(async () => vi.waitFor(() => expect(el.querySelector("[role=progressbar]")).not.toBeNull()));
    await close();
    await vi.waitFor(() => expect(toast).toHaveBeenCalledWith(expect.objectContaining({ title: "Uploaded app.wasm" })), 5000);
    expect((await functionsApi.get(resource.id)).spec.artifact).toBeUndefined();

    await tab(resource);
    expect(el.textContent).toContain("app.wasm");
    expect(el.textContent).toContain("uploaded, not deployed yet");
    expect(button("Download")!.disabled).toBe(true);
    await click("Deploy");
    const now = await functionsApi.get(resource.id);
    expect(now).toMatchObject({ runner: "cmp_wasm", spec: { artifact: { name: "app.wasm" }, schedules: [{ cron: "@daily" }] } });
    expect(now.spec.files).toBeUndefined();
    expect(put).not.toHaveBeenCalled(); // the working copy keeps the files
  });

  it("forgets an upload for a picked runner when another one is picked", async () => {
    const resource = await deployed({ runner: "cmp_deno" });
    await tab(resource);
    await pickRunner("cmp_wasm");
    await act(async () => pick(new File([new Uint8Array(COMPONENT)], "app.wasm")));
    await click("Back to Deno");
    await act(async () => new Promise((r) => setTimeout(r, 1500))); // longer than the mock's upload
    expect(el.textContent).toContain("Open in VS Code");
    await pickRunner("cmp_wasm");
    expect(el.textContent).toContain("runs one compiled component, not source files");
    expect(toast).not.toHaveBeenCalled();
  });

  it("shows a pulled component read-only, and Upload instead keeps it", async () => {
    await tab(await deployed({ source: { kind: "oci", ref: "ghcr.io/acme/hello:1.0" } }));
    expect(el.textContent).toMatch(/from ghcr\.io\/acme\/hello:1\.0@sha256:[0-9a-f]{12}/);
    expect(el.textContent).toContain("hello.wasm");
    await click("Upload instead");
    expect(el.textContent).toContain("Replace it with a new build");
    expect(el.textContent).toContain("hello.wasm");
    expect(button("Deploy")!.disabled).toBe(false);
  });

  it("offers Registry as a source, and asks for a reference before saving", async () => {
    await show(createElement(FunctionSourceSection, { resource: await deployed() }));
    await click("Registry");
    await click("Save and deploy");
    expect(el.querySelector("[role=alert]")?.textContent).toMatch(/Write the component's reference/);
  });
});

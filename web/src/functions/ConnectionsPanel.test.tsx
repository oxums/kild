// The Connections part of a function's page as a person uses it: the open row,
// the code of the picked language, and each state in which the code would not work.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { canvasHandle, type CanvasApi } from "@/canvas/handle";
import { closeContextMenu, ContextMenuHost } from "@/ui/context-menu";
import { setFunctionsApi, type FunctionConnectionsView, type FunctionConnectionView, type FunctionsApi, type FunctionView } from "./api";
import { ConnectionsPanel } from "./ConnectionsPanel";
import { qkf } from "./queries";

const submenu = vi.hoisted(() => (label: string) => () => ({ kind: "submenu", label, items: [{ kind: "item", label: "one", onSelect: () => {} }] }));
vi.mock("@/templates/actions", () => ({ nodeConnectMenu: submenu("Use a database") }));
vi.mock("@/queues/connect", () => ({ connectQueueMenu: submenu("Connect to queue") }));
vi.mock("@/kv/connect", () => ({ connectKVMenu: submenu("Connect to key-value") }));
vi.mock("./SnippetCode", () => ({ default: ({ code }: { code: string }) => <>{code}</> }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const snippets = (actions: [string, string][]) =>
  actions.flatMap(([action, label]) => ["rust", "python"].map((language) => ({ action, label, language, code: `${language} code to ${action}\n` })));
const kv = (p: Partial<FunctionConnectionView> = {}): FunctionConnectionView => ({
  id: "res_kv", name: "cache", kind: "kv", access: ["read", "write"], variables: ["CACHE_KV_URL", "CACHE_KV_TOKEN"], url: "http://kild.internal/v1/data/kv/cache", state: "ready",
  snippets: snippets([["read", "Read a key"], ["write", "Write a key"]]), ...p,
});
const db = (p: Partial<FunctionConnectionView> = {}): FunctionConnectionView => ({
  id: "res_db", name: "main-db", kind: "service", engine: "postgres", access: ["read", "write"], variables: ["DATABASE_URL"], url: "http://kild.internal/v1/data/sql/main-db", state: "sql_off",
  reason: "SQL over HTTP is off on this server. An admin can turn it on: dataapi.sql.enabled.", snippets: snippets([["query", "Run a query"]]), ...p,
});
const view = (connections: FunctionConnectionView[], token: Partial<FunctionConnectionsView["token"]> = {}): FunctionConnectionsView => ({
  api: "http://kild.internal", token: { state: "ready", ttlMs: 900_000, recheckMs: 10_000, ...token }, languages: [{ id: "rust", label: "Rust" }, { id: "python", label: "Python" }], connections,
});
const fn = { id: "fn_1", name: "hello", spec: {} } as FunctionView;

const connections = vi.fn<FunctionsApi["connections"]>();
const writeText = vi.fn<(s: string) => Promise<void>>(async () => {});
let el: HTMLDivElement;
let root: Root;

const settle = async () => {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const draw = async (v?: FunctionConnectionsView) => {
  if (v) connections.mockResolvedValue(v);
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <ConnectionsPanel envId="env_1" fn={fn} />
        <ContextMenuHost />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
const text = () => el.textContent ?? "";
const row = (name: string) => [...el.querySelectorAll<HTMLButtonElement>("button[aria-expanded]:not([aria-haspopup])")].find((b) => b.textContent!.includes(name))!;
const code = () => [...el.querySelectorAll<HTMLElement>('section[tabindex="0"]')].at(-1);
const labelled = (label: string) => el.querySelector<HTMLElement>(`button[aria-label="${label}"]`)!;
const button = (name: string) => [...el.querySelectorAll("button")].find((b) => b.textContent === name)!;
const click = async (b: HTMLElement) => {
  await act(async () => b.click());
  await settle();
};
const menu = async (on: Element) => {
  await act(async () => void on.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 5, clientY: 5 })));
  await settle();
  return [...document.querySelectorAll<HTMLElement>("[data-k-menu] [role^=menuitem]")];
};

beforeEach(() => {
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  Element.prototype.scrollIntoView ??= () => {}; // jsdom has none, and the menu brings its first row into view
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
  setFunctionsApi({ connections } as unknown as FunctionsApi);
  queryClient.setQueryData(qk.env("env_1"), { resources: [{ id: "fn_1", references: ["res_kv"], volumes: [] }], changeset: null });
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(() => {
  act(() => {
    closeContextMenu();
    root.unmount();
  });
  el.remove();
  queryClient.clear();
  localStorage.clear();
  canvasHandle.set(null);
  setFunctionsApi(null);
  connections.mockReset();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
  Reflect.deleteProperty(navigator, "clipboard");
});

describe("ConnectionsPanel", () => {
  it("opens the only connection and remembers the picked language", async () => {
    await draw(view([kv()]));
    expect(row("cache").getAttribute("aria-expanded")).toBe("true");
    expect(document.getElementById(row("cache").getAttribute("aria-controls")!)).not.toBeNull();
    expect(row("cache").textContent).toContain("Can read and write");
    expect(code()!.getAttribute("aria-label")).toBe("Read a key, Rust");
    expect(code()!.textContent).toBe("rust code to read\n");

    await click(button("Python"));
    await click(button("Write a key"));
    expect(code()!.textContent).toBe("python code to write\n");
    expect(localStorage.getItem("kild.functions.language")).toBe("python");
    await click(labelled("Copy code"));
    expect(writeText).toHaveBeenLastCalledWith("python code to write\n");
    await click(labelled("Copy address"));
    expect(writeText).toHaveBeenLastCalledWith("http://kild.internal/v1/data/kv/cache");
  });

  it("keeps several closed and opens one at a time", async () => {
    await draw(view([kv(), kv({ id: "res_jobs", name: "jobs", kind: "queue", access: ["publish"] })]));
    expect(code()).toBeUndefined();
    await click(row("cache"));
    await click(row("jobs"));
    expect([row("cache"), row("jobs")].map((r) => r.getAttribute("aria-expanded"))).toEqual(["false", "true"]);
    await click(row("jobs"));
    expect(row("jobs").getAttribute("aria-expanded")).toBe("false");
  });

  it("does not close the open row when another connection arrives", async () => {
    await draw(view([kv()]));
    connections.mockResolvedValue(view([kv(), db()]));
    await act(async () => queryClient.invalidateQueries({ queryKey: qkf.connections("fn_1") }));
    await settle();
    expect(row("main-db").getAttribute("aria-expanded")).toBe("false");
    expect(row("cache").getAttribute("aria-expanded")).toBe("true");
  });

  it.each(["unsupported", "fork", "off"] as const)("shows the variables instead of code that would find no token (%s)", async (state) => {
    await draw(view([kv()], { state, reason: "cmp_deno does not hand out function tokens yet." }));
    expect(row("cache").textContent).toContain("Use its variables");
    expect(text()).toContain("cmp_deno does not hand out function tokens yet.");
    expect(code()).toBeUndefined();
    expect(text()).not.toContain("Uses this function's own token");
    await click(labelled("Copy the name CACHE_KV_TOKEN"));
    expect(writeText).toHaveBeenLastCalledWith("CACHE_KV_TOKEN");
    const items = await menu(row("cache"));
    expect(items.find((m) => m.textContent!.includes("Copy code"))!.getAttribute("aria-disabled")).toBe("true");
  });

  it("keeps the code of a database while SQL is off, with the reason above it", async () => {
    await draw(view([db()]));
    expect(row("main-db").textContent).toContain("SQL is off");
    expect(text()).toContain("An admin can turn it on: dataapi.sql.enabled.");
    expect(code()!.textContent).toBe("rust code to query\n");
  });

  it.each(["not_deployed", "no_runner"] as const)("says when the token comes, with the code to prepare for it (%s)", async (state) => {
    await draw(view([kv()], { state, reason: "The function gets its token when it is deployed." }));
    expect(text()).toContain("The function gets its token when it is deployed.");
    expect(code()!.textContent).toBe("rust code to read\n");
  });

  it("offers the canvas's own ways to connect while there is nothing", async () => {
    await draw(view([]));
    expect(text()).toContain("This function reaches nothing yet");
    await click(button("Connect"));
    const labels = [...document.querySelectorAll("[data-k-menu] [role^=menuitem]")].map((m) => m.textContent);
    for (const l of ["Use a database", "Connect to queue", "Connect to key-value", "Edit variables"]) expect(labels.some((x) => x!.includes(l))).toBe(true);
  });

  it("counts what is only staged", async () => {
    queryClient.setQueryData(qk.env("env_1"), { resources: [{ id: "fn_1", references: ["res_db", "res_kv"], volumes: [] }], changeset: { changes: [{ resourceId: "fn_1" }] } });
    await draw(view([kv()]));
    expect(text()).toContain("1 connection is staged. It works once you apply the changes.");
  });

  it("keeps the list when it cannot be refreshed, and loads it again", async () => {
    await draw(view([kv()]));
    connections.mockRejectedValue(new ApiError(403, "Not allowed", "You were removed from the project.", "forbidden"));
    await act(async () => queryClient.invalidateQueries({ queryKey: qkf.connections("fn_1") }));
    await settle();
    expect(text()).toContain("Couldn't refresh the list, so it may be out of date. Not allowed: You were removed from the project.");
    expect(row("cache")).toBeDefined();
    connections.mockResolvedValue(view([kv()]));
    await click(button("Try again"));
    expect(text()).not.toContain("Couldn't refresh");
  });

  it("says why there is no list at all", async () => {
    connections.mockRejectedValue(new ApiError(404, "Function not found", "It was deleted.", "not_found"));
    await draw();
    expect(text()).toContain("Couldn't load the connections");
    expect(text()).toContain("Function not found: It was deleted.");
  });

  it("has every action in the row's menu", async () => {
    const openResource = vi.fn();
    const fit = vi.fn();
    canvasHandle.set({ envId: "env_1", openResource, fit } as unknown as CanvasApi);
    await draw(view([kv()]));
    const labels = (await menu(row("cache"))).map((m) => m.textContent!);
    for (const l of ["Copy code (Read a key, Rust)", "Copy address", "Copy variable name", "Open cache", "Show on canvas", "Edit variables"]) expect(labels.some((x) => x.includes(l))).toBe(true);
    const pick = async (label: string) => {
      await click((await menu(row("cache"))).find((m) => m.textContent!.includes(label))!);
      await act(async () => new Promise((r) => setTimeout(r, 300))); // the chosen row blinks before it runs
    };
    await pick("Open cache");
    expect(openResource).toHaveBeenCalledWith("res_kv");
    await pick("Show on canvas");
    expect(fit).toHaveBeenCalledWith(["res_kv"]);
  });
});

it("colours the code without changing it", async () => {
  const { default: SnippetCode } = await vi.importActual<typeof import("./SnippetCode")>("./SnippetCode");
  const samples = { "app.rs": "// Hi.\nfn main() {}\n", "app.go": "// Hi.\nfunc main() {}\n", "app.js": "// Hi.\nconst a = 1;\n", "app.py": "# Hi.\nimport os\n" };
  for (const [file, source] of Object.entries(samples)) {
    await act(async () => root.render(<SnippetCode code={source} file={file} />));
    expect(el.textContent).toBe(source);
    expect(el.querySelectorAll("span[style]").length).toBeGreaterThan(1);
  }
});

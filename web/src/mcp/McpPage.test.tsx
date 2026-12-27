// The page as it is drawn, on the mock backend: which rows are open as the
// address changes, what an unknown project does, and whose tokens count.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import React, { act, useSyncExternalStore } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { createMockApi } from "@/mock/api";
import { MockServer } from "@/mock/server";
import { setTokensApi, type TokensApi } from "@/tokens/api";
import type { Token } from "@/tokens/types";
import { setMcpApi } from "./api";
import { McpPage } from "./McpPage";

// The address, changed the way the router does it: after the click's own render.
const at = vi.hoisted(() => {
  let search: Record<string, string | undefined> = {};
  const heard = new Set<() => void>();
  const set = (s: typeof search) => ((search = s), heard.forEach((f) => f()));
  const go = ({ search: next }: { search: (s: typeof search) => typeof search }) => void setTimeout(() => set(next(search)), 0);
  return { get: () => search, set, go, listen: (f: () => void) => (heard.add(f), () => void heard.delete(f)) };
});
vi.mock("@/app/router", () => ({ mcpRoute: { useSearch: () => useSyncExternalStore(at.listen, at.get), useNavigate: () => at.go }, router: { navigate: vi.fn() } }));
vi.mock("@tanstack/react-router", async (real) => ({ ...(await real<object>()), useNavigate: () => vi.fn(), Link: ({ children }: { children: React.ReactNode }) => <a href="/">{children}</a> }));
vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {}, useLiveStatus: () => "open" }));

vi.mock("@/ui/confirm", async (real) => ({ ...(await real<object>()), confirm: async () => true }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;
Element.prototype.scrollIntoView = () => {};
globalThis.ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
};

let el: HTMLDivElement;
let root: Root;
let server: MockServer;
let tokens: Partial<Token>[];
const create = vi.fn();
const revoke = vi.fn();

const settle = async () => {
  for (let i = 0; i < 12; i++) await act(async () => new Promise((r) => setTimeout(r, 1)));
};
const draw = async (search: Record<string, string> = {}) => {
  at.set(search);
  await act(async () => root.render(<QueryClientProvider client={queryClient}><McpPage /></QueryClientProvider>));
  await settle();
};
const row = (id: string) => el.querySelector<HTMLElement>(`#mcp-${id}`)!;
const head = (id: string) => row(id).querySelector<HTMLButtonElement>("button[aria-expanded]")!;
const isOpen = (id: string) => head(id).getAttribute("aria-expanded") === "true";
const click = async (b: HTMLElement) => {
  await act(async () => b.click());
  await settle();
};
const button = (id: string, text: string) => [...row(id).querySelectorAll("button")].find((b) => b.textContent?.includes(text))!;

beforeEach(() => {
  localStorage.clear();
  queryClient.clear();
  tokens = [];
  create.mockReset();
  server = new MockServer();
  setApi(createMockApi(server, { latency: () => [0, 0], failureRate: () => 0 }));
  setMcpApi({ info: async () => ({ enabled: true, publicUrl: "", mode: "curated", tools: [{ name: "list-projects", title: "List projects", readOnly: true, destructive: false }], operations: 9 }) });
  setTokensApi({ list: async () => tokens, options: async () => ({ limits: { maxLifetimeSeconds: {} } }), create, revoke } as unknown as TokensApi);
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
});
afterEach(async () => {
  await act(async () => root.unmount());
  el.remove();
});

it("a closed row stays closed when another opens, and opens when it is asked for again", async () => {
  await draw();
  await click(head("codex"));
  await click(head("codex"));
  expect(isOpen("codex")).toBe(false);
  expect(at.get().client).toBeUndefined();
  await click(head("cursor"));
  expect([isOpen("codex"), isOpen("cursor"), isOpen("claude-code")]).toEqual([false, true, true]);
  await act(async () => at.set({ client: "codex" })); // the palette
  await settle();
  expect(isOpen("codex")).toBe(true);
});

it("says so when the address names a project that is gone", async () => {
  await draw({ project: "prj_gone", client: "nonsense" });
  expect(el.textContent).toContain("The project in this address wasn't found");
  expect(isOpen("claude-code")).toBe(true);
});

it("a token used for another project does not count as connected", async () => {
  const project = server.state.projects[0]!.id;
  const used = { id: "tok_1", name: "Claude Code for other", type: "prj", createdAt: "2026-01-01T00:00:00Z", lastUsedAt: new Date().toISOString(), expiresAt: "2999-01-01T00:00:00Z" } as const;
  tokens = [{ ...used, projectId: "prj_other" }];
  await draw({ project });
  expect(row("claude-code").textContent).not.toContain("Connected");
  await act(async () => queryClient.setQueryData(["tokens", "list"], [{ ...used, projectId: project }]));
  await settle();
  expect(row("claude-code").textContent).toContain("Connected");
});

it("names the way out when a project token is refused", async () => {
  const project = server.state.projects[0]!.id;
  create.mockRejectedValue(new ApiError(403, "forbidden", "Not allowed"));
  await draw({ project });
  await click(button("claude-code", "Create token"));
  expect(create).toHaveBeenCalledWith(expect.objectContaining({ type: "prj", projectId: project, scopes: ["read", "stage"] }));
  expect(row("claude-code").textContent).toContain("All your projects");
  expect(row("claude-code").textContent).toContain("deployer");
});

it("revokes the agent's token from its menu, and shows its secret no more", async () => {
  create.mockResolvedValue({ secret: "kild_pat_SECRET", token: { id: "tok_new", name: "Claude Code", type: "pat", hint: "CRET", createdAt: new Date().toISOString(), expiresAt: "2999-01-01T00:00:00Z" } });
  await draw();
  await click(button("claude-code", "Create token"));
  expect(row("claude-code").textContent).toContain("kild_pat_SECRET");
  expect(document.activeElement?.getAttribute("aria-label")).toBe("Copy token"); // the button that had the focus is gone
  await click(row("claude-code").querySelector<HTMLElement>('button[aria-label="More for Claude Code"]')!);
  const item = [...document.querySelectorAll<HTMLElement>("[role=menuitem]")].find((m) => m.textContent?.includes("Revoke its token"))!;
  await act(async () => item.click());
  await act(async () => new Promise((r) => setTimeout(r, 300))); // it blinks before it runs (ui/dropdown.tsx)
  await settle();
  expect(revoke).toHaveBeenCalledWith("tok_new");
  expect(row("claude-code").textContent).not.toContain("kild_pat_SECRET");
  expect(button("claude-code", "Create token")).toBeTruthy();
});

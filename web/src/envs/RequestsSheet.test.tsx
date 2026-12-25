// An approval is for the changes that were looked at: their version goes along,
// and when there are others by now, those are shown instead of applied.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { confirm } from "@/ui/confirm";
import type { ChangeRequest } from "./api";
import { RequestsSheet } from "./RequestsSheet";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/live/LiveProvider", async (real) => ({ ...(await real<object>()), useTopic: () => {}, useLiveStatus: () => "open" }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const row = (name: string) => ({ id: name, name, kind: "service", change: "changed" as const, fields: [] });
const listed: ChangeRequest = {
  id: "crq_1", environmentId: "e1", projectId: "p1", changesetId: "cs_1", authorId: "usr_2", state: "open", changes: 1, deploy: true, createdAt: "2026-12-01T00:00:00Z", updatedAt: "2026-12-01T00:00:00Z",
  author: { id: "usr_2", name: "Ann", initials: "A", color: "#fff" }, canDecide: true,
};
let now: Partial<ChangeRequest>;
let row1: ChangeRequest;
let sent: { version?: string; confirmDestructive: boolean }[];
let answer: () => Response;
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

let el: HTMLDivElement;
let root: Root;
const settle = () => act(async () => void (await new Promise((r) => setTimeout(r, 20))));
const press = async (name: string) => {
  await act(async () => [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === name)!.click());
  await settle();
};

beforeEach(async () => {
  now = { changes: 2, version: "v2", diff: { resources: [row("web"), row("db")] } };
  sent = [];
  row1 = listed;
  answer = () => json(200, { request: { ...listed, state: "approved", revision: 7 }, revision: 7, deployments: [] });
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  vi.stubGlobal("fetch", vi.fn(async (path: string, init: RequestInit) => {
    if (path.endsWith("/approve")) {
      sent.push(JSON.parse(String(init.body)));
      return answer();
    }
    return json(200, path.includes("/environments/") ? [row1] : { ...listed, ...now });
  }));
  setApi({ projects: async () => ({ projects: [], environments: [] }), session: async () => ({ user: { id: "usr_1" } }), environmentView: async () => ({ changeset: null }) } as unknown as KildApi);
  vi.mocked(confirm).mockClear();
  queryClient.clear();
  el = document.createElement("div");
  document.body.append(el);
  root = createRoot(el);
  await act(async () => root.render(<QueryClientProvider client={queryClient}><RequestsSheet envId="e1" open onClose={() => {}} /></QueryClientProvider>));
  await settle();
});
afterEach(async () => {
  await act(async () => root.unmount());
  el.remove();
  vi.unstubAllGlobals();
});

it("asks about what is there now, not when the list was read", async () => {
  await press("Approve");
  expect(vi.mocked(confirm).mock.calls[0]![0].title).toBe("Approve Ann's 2 changes?");
  expect(sent).toEqual([{ version: "v2", confirmDestructive: false }]);
  expect(document.body.textContent).toContain("revision 7");
});

it("approves what was looked at, and shows the others when they came since", async () => {
  await press("Changes");
  now = { changes: 3, version: "v3", diff: { resources: [row("web"), row("db"), row("cache")] } };
  answer = () => json(409, { status: 409, code: "request_changed", title: "The changes are others by now", detail: "Nothing was approved." });
  expect(document.body.textContent).not.toContain("cache");
  await press("Approve");
  expect(sent).toEqual([{ version: "v2", confirmDestructive: false }]);
  expect(document.body.textContent).toContain("cache");
  await press("Approve");
  expect(sent[1]!.version).toBe("v3");
});

it("offers to apply it when approval was switched off meanwhile", async () => {
  row1 = { ...listed, authorId: "usr_1", approvalOff: true };
  await act(async () => void (await queryClient.invalidateQueries()));
  await settle();
  expect(document.body.textContent).toContain("needs no approval any more");
  const names = [...document.querySelectorAll("button")].map((b) => b.textContent?.trim());
  expect(names).toContain("Withdraw");
  expect(names).not.toContain("Reject");
  await press("Apply");
  expect(vi.mocked(confirm).mock.calls[0]![0].title).toBe("Apply Ann's 2 changes?");
  expect(sent).toEqual([{ version: "v2", confirmDestructive: false }]);
});

it("keeps to it when it deletes something", async () => {
  answer = () => (sent.length === 1 ? json(428, { status: 428, code: "confirmation_required", title: "Confirm", detail: "Deletes web." }) : json(200, { request: { ...listed, state: "approved" } }));
  await press("Approve");
  expect(sent).toEqual([{ version: "v2", confirmDestructive: false }, { version: "v2", confirmDestructive: true }]);
});

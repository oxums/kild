// The card as it is drawn (D399): who gets a Run button and for what, what
// stands under a command afterwards, and a suggestion from the press on
// "Suggest fixes" to Undo.
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, setApi, type KildApi } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import type { Changeset, Deployment, EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { redo, undo } from "@/lib/undo";
import { confirm } from "@/ui/confirm";
import { setFixesApi, type FixesApi, type FixSuggestions, type FixSuggestionView } from "./api";
import { DeploymentFix } from "./Suggestions";

vi.mock("@/ui/confirm", () => ({ confirm: vi.fn(async () => true) }));
vi.mock("@/ui/toast", () => ({ toast: vi.fn() }));
// The diff's own renderer is not what is tested here.
vi.mock("@/screens/ReviewSheet", () => ({ ChangeDiff: ({ before, after }: { before: string; after: string }) => <pre>{`- ${before}\n+ ${after}`}</pre> }));
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

let n = 0;
let d: Deployment;
let el: HTMLDivElement;
let root: Root;
const asked = vi.fn<FixesApi["suggest"]>();
const ran = vi.fn<FixesApi["run"]>();
const checks = vi.fn<FixesApi["checks"]>();
const staged = vi.fn<KildApi["stageUpdate"]>();
let kept: FixSuggestions;

const settle = async (rounds = 6) => {
  for (let i = 0; i < rounds; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
};
const text = () => document.body.textContent ?? "";
const button = (name: string | RegExp) =>
  [...document.querySelectorAll("button")].find((b) => {
    const t = (b.getAttribute("aria-label") ?? b.textContent ?? "").trim();
    return typeof name === "string" ? t === name : name.test(t);
  });
const press = async (name: string | RegExp) => {
  const b = button(name);
  if (!b) throw new Error(`no button ${String(name)} in: ${text()}`);
  await act(async () => b.click());
  await settle();
};
const draw = async (role: "owner" | "user" = "owner", more: Partial<Deployment> = {}) => {
  queryClient.setQueryData(sessionQuery.queryKey, { user: { id: "u", email: "a@example.com", name: "Ada", role }, setupComplete: true } as never);
  d = { id: `dep_${++n}`, environmentId: "env_1", resourceId: "res_1", state: "crashed", node: "server-1", message: "Replica 1 exited with code 132", ...more } as Deployment;
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <DeploymentFix d={d} />
      </QueryClientProvider>,
    ),
  );
  await settle();
};
const env = (changeset: Changeset | null = null) =>
  ({ environment: { id: "env_1", headRevision: 3 }, resources: [{ id: "res_1", name: "Pumpkin", kind: "service", config: { memoryLimit: 512, startCommand: "run" }, bindings: {}, volumes: [] }], changeset }) as unknown as EnvironmentView;

beforeEach(() => {
  el = document.body.appendChild(document.createElement("div"));
  root = createRoot(el);
  kept = { suggestions: [], canAsk: true };
  checks.mockResolvedValue({ machine: { node: "server", name: "server-1", canRun: true }, checks: [{ id: "cpu", title: "Processor", commands: ["lscpu"] }, { id: "kernel-disks", title: "Kernel log", root: true, commands: ["dmesg | tail -n 20"] }] });
  ran.mockResolvedValue({ check: "cpu", line: "x86-64-v2, no AVX2", output: "Model name: Xeon", at: "2026-12-27T10:00:00Z", nodeName: "server-1", exitCode: 3 });
  staged.mockResolvedValue({ id: "cs", environmentId: "env_1", baseRevision: 3, state: "draft", changes: [{ id: "x" }] } as unknown as Changeset);
  setFixesApi({ catalog: async () => [], checks, run: ran, read: async (_a, c, t) => ({ check: c.check, line: t, output: t, at: "2026-12-27T10:00:01Z", pasted: true }), suggestions: async () => kept, suggest: asked });
  setApi({ stageUpdate: staged, environmentView: async () => env() } as Partial<KildApi> as KildApi);
  queryClient.setQueryData(qk.env("env_1"), env());
});
afterEach(async () => {
  await act(async () => root.unmount());
  el.remove();
  queryClient.clear();
  vi.clearAllMocks();
  localStorage.clear();
});

it("runs a check, shows its line and code, and opens the rest", async () => {
  await draw();
  await press("Run on server-1");
  expect(ran).toHaveBeenCalledWith({ deployment: d.id }, expect.objectContaining({ command: "lscpu", check: "cpu" }), expect.any(AbortSignal));
  expect(confirm).not.toHaveBeenCalled(); // no root
  expect(text()).toContain("x86-64-v2, no AVX2");
  expect(text()).toContain("exit code 3");
  expect(text()).not.toContain("Model name: Xeon");
  expect(text()).toContain("the settings and the output above"); // what a model would read now
  await press("View");
  expect(document.querySelector("[role=dialog] pre")?.textContent).toBe("Model name: Xeon");
});

it("is copy and paste for everybody who is no admin", async () => {
  await draw("user");
  expect(button(/^Run/)).toBeUndefined();
  expect(checks).not.toHaveBeenCalled();
  expect(button("Paste what it printed")).toBeDefined();
});

it("says why a machine can't be looked at", async () => {
  checks.mockResolvedValue({ machine: { node: "node_1", name: "ampere-1", canRun: false, code: "node_unreachable", why: "ampere-1 has not answered for 4 minutes." }, checks: [] });
  await draw();
  expect(button(/^Run/)).toBeUndefined();
  expect(text()).toContain("ampere-1 is not reachable");
  expect(button("Paste its output")).toBeDefined();
});

it("asks before the first run as root, with the exact command", async () => {
  await draw("owner", { message: "open /var/log/app.log: read-only file system" });
  await press("Run as root on server-1");
  expect(confirm).toHaveBeenCalledTimes(1);
  expect(ran).toHaveBeenCalledTimes(1);
  await press("Run again");
  expect(confirm).toHaveBeenCalledTimes(1); // once per check
  expect(ran).toHaveBeenCalledTimes(2);

  vi.mocked(confirm).mockResolvedValueOnce(false);
  localStorage.clear();
  await press("Run again");
  expect(confirm).toHaveBeenCalledTimes(2);
  expect(ran).toHaveBeenCalledTimes(2);
});

const change: FixSuggestionView = {
  title: "Take the older build",
  why: "No AVX2 here.",
  state: "ready",
  change: { config: { memoryLimit: 1024 }, variables: { SIMD: "off" } },
  changes: [
    { id: "a", resourceId: "res_1", resourceName: "Pumpkin", op: "update", path: "config.memoryLimit", before: 512, after: 1024, summary: "", impact: "deploy" },
    { id: "b", resourceId: "res_1", resourceName: "Pumpkin", op: "update", path: "variables.SIMD", after: "off", summary: "", impact: "deploy" },
  ],
};

it("stages a suggested change on top of the draft, and takes it back", async () => {
  asked.mockImplementation(async () => (kept = { suggestions: [change, { ...change, title: "Another" }], canAsk: true, askedAt: "2026-12-27T10:00:00Z", model: "m" }));
  await draw();
  await press("Run on server-1");
  await press("Suggest fixes");
  expect(asked).toHaveBeenCalledWith(d.id, [{ check: "cpu", command: "lscpu", text: "Model name: Xeon", exitCode: 3, pasted: undefined }]);
  await press("Stage: Take the older build");
  // The rest of the config goes along: the panel shows what it is given.
  expect(staged).toHaveBeenLastCalledWith("env_1", "res_1", { config: { memoryLimit: 1024, startCommand: "run" }, variables: { SIMD: "off" } });
  expect(text()).toContain("Staged in your draft");
  expect(button("Changes")).toBeDefined();

  await act(async () => void (await undo()));
  await settle();
  expect(staged).toHaveBeenLastCalledWith("env_1", "res_1", { config: { memoryLimit: 512, startCommand: "run" }, variables: { SIMD: null } });
  await act(async () => void (await redo()));
  expect(staged).toHaveBeenCalledTimes(3);
});

it("gives a command the model wrote no Run button, and a check it names one", async () => {
  kept = {
    suggestions: [{ title: "Look", why: "Because.", steps: [{ text: "Disks", command: "sudo dmesg | tail -n 20", check: "kernel-disks", root: true }, { text: "Then", command: "lscpu", manual: "the model wrote it" }] }],
    canAsk: true,
    askedAt: "2026-12-27T10:00:00Z",
  };
  await draw("owner", { message: "nobody knows this failure" });
  // One alone is open at once.
  expect(text()).toContain("sudo dmesg | tail -n 20");
  expect(text()).toContain("2 commands, and Kild can run one of them");
  expect([...document.querySelectorAll("button")].filter((b) => /^Run/.test(b.textContent ?? "")).map((b) => b.textContent)).toEqual(["Run as root on server-1"]);
  expect(text()).toContain("Kild never runs a command the model wrote");
  expect(asked).not.toHaveBeenCalled(); // opening it asks nobody

  // Closing the sheet ends what it started, here too, where no known fix has a card.
  let ends: AbortSignal | undefined;
  ran.mockImplementation((_at, _c, signal) => new Promise((_done, fail) => (ends = signal).addEventListener("abort", () => fail(new Error("aborted")))));
  await press("Run as root on server-1");
  expect(ends?.aborted).toBe(false);
  await act(async () => root.render(null));
  expect(ends?.aborted).toBe(true);
});

it("says what stops the model, with the way out", async () => {
  asked.mockRejectedValue(new ApiError(422, "No model provider", "Add one in Settings.", "no_provider"));
  await draw();
  await press("Suggest fixes");
  expect(document.querySelector("[role=alert]")?.textContent).toContain("No model provider");
  expect(button("Add provider")).toBeDefined();
  expect(button("Try again")).toBeDefined();
});

it("tells who may only read why they can't ask", async () => {
  kept = { suggestions: [], canAsk: false };
  await draw("user");
  expect(button("Suggest fixes")?.disabled).toBe(true);
  expect(text()).toContain("You can't change this service");
});

it("has nothing to suggest for one that did not fail", async () => {
  await draw("owner", { state: "sleeping", message: "Replica 1 exited with code 132" });
  expect(text()).toContain("The program needs a newer processor");
  expect(button("Suggest fixes")).toBeUndefined();
});

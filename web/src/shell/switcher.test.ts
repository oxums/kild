import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { qk } from "@/api/queries";
import type { Environment, Project } from "@/api/types";
import { getAppContext, setAppContext } from "@/app/context";
import { rememberLocation } from "@/app/last";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { envOfProject, nextId, noSwitch, samePage, step } from "./switcher";

const env = (id: string, projectId: string) => ({ id, projectId, name: id }) as Environment;
const environments = [env("a1", "a"), env("a2", "a"), env("b1", "b"), env("c1", "c"), env("c2", "c")];
const projects = ["a", "b", "c"].map((id) => ({ id, name: id }) as Project);

describe("nextId", () => {
  it("goes round in the selector's order", () => {
    expect([nextId(["a", "b", "c"], "a", 1), nextId(["a", "b", "c"], "c", 1), nextId(["a", "b", "c"], "a", -1)]).toEqual(["b", "a", "c"]);
    expect(nextId(["a"], "a", 1)).toBe("a");
    expect([nextId(["a", "b"], undefined, 1), nextId(["a", "b"], undefined, -1), nextId([], "a", 1)]).toEqual(["a", "b", undefined]);
  });
});

describe("samePage", () => {
  const to = { projectId: "p2", envId: "e2" };
  it("keeps the page you are on, without what was open in it", () => {
    expect(samePage("/p/$projectId/e/$envId", { sel: "res_1", tab: "code" }, to)).toEqual({ to: "/p/$projectId/e/$envId", params: { projectId: "p2", envId: "e2" }, search: {} });
    expect(samePage("/p/$projectId/e/$envId/metrics", { section: "dashboards", q: "x" }, to)).toEqual({ to: "/p/$projectId/e/$envId/metrics", params: { projectId: "p2", envId: "e2" }, search: { section: "dashboards" } });
    expect(samePage("/p/$projectId/e/$envId/sandboxes", { sb: "sbx_1" }, to)).toMatchObject({ to: "/p/$projectId/e/$envId/sandboxes", search: {} });
    expect(samePage("/p/$projectId/traces/$traceId", {}, to)).toEqual({ to: "/p/$projectId/traces", params: { projectId: "p2" }, search: { env: "e2" } });
    expect(samePage("/p/$projectId/automations", {}, { projectId: "p2" })).toEqual({ to: "/p/$projectId/automations", params: { projectId: "p2" }, search: {} });
  });
  it("stays on a page outside projects, and moves a settings scope along", () => {
    expect(samePage("/settings", {}, to)).toBeUndefined();
    expect(samePage("/settings", { scope: "project:p1", q: "x" }, to)).toEqual({ to: "/settings", search: { scope: "project:p2", q: "x" } });
    expect(samePage("/notifications", {}, to)).toBeUndefined();
  });
});

describe("step", () => {
  let go: ReturnType<typeof vi.spyOn>;
  beforeEach(() => {
    vi.useFakeTimers();
    localStorage.clear();
    queryClient.setQueryData(qk.projects, { projects, environments });
    setAppContext({ projectId: "a", envId: "a1", selection: [], view: "metrics" });
    go = vi.spyOn(router, "navigate").mockResolvedValue(undefined);
    vi.spyOn(router.state, "matches", "get").mockReturnValue([{ fullPath: "/p/$projectId/e/$envId/metrics", search: {} }] as never);
  });
  afterEach(() => {
    vi.runAllTimers();
    vi.restoreAllMocks();
    vi.useRealTimers();
    queryClient.clear();
  });

  it("opens only the project you stop on, on its last environment", () => {
    rememberLocation("c", "c2");
    step("project", 1);
    vi.advanceTimersByTime(100);
    step("project", 1);
    vi.advanceTimersByTime(249);
    expect(go).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(go.mock.calls).toEqual([[{ to: "/p/$projectId/e/$envId/metrics", params: { projectId: "c", envId: "c2" }, search: {} }]]);
    expect(getAppContext()).toMatchObject({ projectId: "c", envId: "c2" });
  });
  it("goes on from the project it is moving to", () => {
    step("project", -1); // c
    step("environment", 1); // its second one
    vi.advanceTimersByTime(250);
    expect(go).toHaveBeenCalledTimes(1);
    expect(getAppContext()).toMatchObject({ projectId: "c", envId: "c2" });
  });
  it("loads nothing when it comes back to where it was, or has only one", () => {
    step("project", 1);
    step("project", -1);
    vi.advanceTimersByTime(1000);
    setAppContext({ projectId: "b", envId: "b1" });
    step("environment", 1);
    vi.advanceTimersByTime(1000);
    expect(go).not.toHaveBeenCalled();
  });
  it("says why there is nothing to switch", () => {
    expect(noSwitch("environment")({ selection: [], targets: [], view: "other" })).toBe("Open a project first");
    queryClient.setQueryData(qk.projects, { projects: [], environments: [] });
    expect(noSwitch("project")({ selection: [], targets: [], view: "other" })).toBe("No projects yet");
    expect(envOfProject(environments, "zz")).toBeUndefined();
  });
});

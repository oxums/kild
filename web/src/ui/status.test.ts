import { describe, expect, it } from "vitest";
import type { DeploymentState } from "@/api/types";
import { serviceStatus, stateTone } from "./status";

describe("stateTone", () => {
  const cases: [DeploymentState, string][] = [
    ["active", "live"], ["sleeping", "sleeping"], ["paused", "paused"],
    ["queued", "queued"], ["waiting", "queued"], ["building", "building"], ["deploying", "building"],
    ["failed", "crashed"], ["crashed", "crashed"],
    ["removed", "old"], ["skipped", "old"], ["cancelled", "old"], ["draining", "old"],
  ];
  it.each(cases)("%s → %s", (s, tone) => expect(stateTone(s)).toBe(tone));
});

describe("serviceStatus", () => {
  const since = "2026-01-01T00:00:00Z";
  it("labels a restart as restarting with the restarting tone, though the state stays active", () => {
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Restarting", since, restarting: true })).toMatchObject({ state: "active", label: "Restarting…", tone: "restarting", restarting: true });
    expect(serviceStatus({ state: "deploying", deploymentId: "d2", since })).toMatchObject({ label: "Deploying…", tone: "building", restarting: false });
  });
  it("is not green while nothing listens on its port", () => {
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Starting: nothing listens on port 25565 yet", since })).toMatchObject({ state: "active", label: "Starting…", tone: "building" });
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Not answering: nothing listens on port 25565, 5m after it started.", since })).toMatchObject({ label: "Not answering", tone: "paused" });
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Restarting", since, restarting: true })).toMatchObject({ label: "Restarting…" });
  });
});

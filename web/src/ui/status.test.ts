import { describe, expect, it } from "vitest";
import type { DeploymentState } from "@/api/types";
import { serviceStatus, stateLabel, stateTone, toneText } from "./status";

describe("stateTone", () => {
  const cases: [DeploymentState, string][] = [
    ["active", "live"], ["sleeping", "sleeping"], ["paused", "paused"],
    ["queued", "queued"], ["waiting", "queued"], ["building", "building"], ["deploying", "building"],
    ["failed", "crashed"], ["crashed", "crashed"],
    ["removed", "old"], ["skipped", "old"], ["cancelled", "old"], ["draining", "old"],
  ];
  it.each(cases)("%s → %s", (s, tone) => expect(stateTone(s)).toBe(tone));
  it("labels in-progress states with an ellipsis", () => {
    expect(stateLabel("building")).toBe("Building…");
    expect(stateLabel("active")).toBe("Running");
  });
});

describe("serviceStatus", () => {
  const since = "2026-01-01T00:00:00Z";
  it("is not deployed without a status", () => {
    expect(serviceStatus(undefined)).toMatchObject({ state: "unknown", label: "Not deployed", lastDeployFailed: false });
  });
  it("keeps showing the serving deployment when the newest one failed", () => {
    const s = serviceStatus({ state: "active", deploymentId: "d1", message: "Latest deployment failed; still serving the previous one", since, lastDeployFailed: true, failedDeploymentId: "d2" });
    expect(s).toMatchObject({ state: "active", label: "Running", tone: "live", lastDeployFailed: true, restarting: false });
  });
  it("crashes only when nothing serves", () => {
    expect(serviceStatus({ state: "crashed", deploymentId: "d1", message: "Latest deployment failed", since })).toMatchObject({ label: "Crashed", lastDeployFailed: false });
  });
  it("labels a restart as restarting with the restarting tone, though the state stays active", () => {
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Restarting", since, restarting: true })).toMatchObject({ state: "active", label: "Restarting…", tone: "restarting", restarting: true });
    expect(serviceStatus({ state: "deploying", deploymentId: "d2", since })).toMatchObject({ label: "Deploying…", tone: "building", restarting: false });
  });
  it("labels paused yellow, and Resuming… while it starts", () => {
    expect(stateLabel("paused")).toBe("Paused");
    expect(serviceStatus({ state: "paused", deploymentId: "d1", message: "Paused by Ada", since })).toMatchObject({ label: "Paused", tone: "paused" });
    expect(serviceStatus({ state: "paused", deploymentId: "d1", message: "Resuming: starting its replicas", since })).toMatchObject({ label: "Resuming…", tone: "building" });
  });
  it("shows a sleeping service yellow, not green or as in progress, until it wakes", () => {
    const s = (message?: string) => serviceStatus({ state: "sleeping", deploymentId: "d1", message, since });
    expect(s("Sleeping: no traffic for 10m. The next request wakes it")).toMatchObject({ label: "Sleeping", tone: "sleeping" });
    expect(toneText[s().tone]).toBe("text-sleeping");
    expect(s("Waking up: starting").tone).toBe("building");
    expect(s("Could not wake up: the disk filled up").tone).toBe("crashed");
  });
  it("is not green while nothing listens on its port", () => {
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Starting: nothing listens on port 25565 yet", since })).toMatchObject({ state: "active", label: "Starting…", tone: "building" });
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Not answering: nothing listens on port 25565, 5m after it started.", since })).toMatchObject({ label: "Not answering", tone: "paused" });
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Restarting", since, restarting: true })).toMatchObject({ label: "Restarting…" });
  });
  it("reads only the flags, never the message text", () => {
    expect(serviceStatus({ state: "active", deploymentId: "d1", message: "Latest deployment failed", since })).toMatchObject({ lastDeployFailed: false });
    expect(serviceStatus({ state: "deploying", deploymentId: "d1", message: "Restarting", since })).toMatchObject({ label: "Deploying…", restarting: false });
  });
});

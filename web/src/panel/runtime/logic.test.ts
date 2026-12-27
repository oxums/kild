import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { cannotPause, cannotResume, cannotRunCron, cannotSleep, cannotWake, isWaking, pauseButtonOf, pausedNote, restOf } from "./logic";

const svc = (o: Partial<Resource> = {}): Resource => ({
  id: "r",
  environmentId: "e",
  kind: "service",
  name: "web",
  hostname: "web",
  icon: { kind: "emoji", value: "" },
  internalHost: "web.internal",
  position: { x: 0, y: 0 },
  volumes: [],
  references: [],
  config: {},
  status: { state: "active", deploymentId: "d", since: "2026-12-13T00:00:00Z" },
  ...o,
});

describe("runtime availability", () => {
  it("runs only scheduled, deployed services", () => {
    expect(cannotRunCron(svc())).toMatch(/Not a cron job/);
    expect(cannotRunCron(svc({ config: { cronSchedule: "0 3 * * *" }, status: undefined }))).toMatch(/Deploy it first/);
    expect(cannotRunCron(svc({ config: { cronSchedule: "0 3 * * *" } }))).toBe(false);
  });

  it("sleeps only running, always-on services", () => {
    expect(cannotSleep(svc())).toBe(false);
    expect(cannotSleep(svc({ config: { cronSchedule: "* * * * *" } }))).toMatch(/cron job/);
    expect(cannotSleep(svc({ status: { state: "building", deploymentId: "d", since: "" } }))).toBe("Only a running service can sleep (this one is building)");
    expect(cannotSleep(svc({ status: { state: "sleeping", deploymentId: "d", since: "" } }))).toBe("Already sleeping");
  });

  it("wakes a sleeping service once", () => {
    const asleep = svc({ status: { state: "sleeping", deploymentId: "d", since: "", message: "Sleeping: no traffic for 10m0s. The next request wakes it" } });
    expect(cannotWake(svc())).toBe("It isn't sleeping");
    expect(cannotWake(asleep)).toBe(false);
    const waking = svc({ status: { ...asleep.status!, message: "Waking up: a request is waiting" } });
    expect(isWaking(waking)).toBe(true);
    expect(cannotWake(waking)).toBe("Already waking up");
  });
});

describe("pause and resume", () => {
  const st = (state: NonNullable<Resource["status"]>["state"], message?: string) => ({ status: { state, deploymentId: "d", since: "", message } });

  it("pauses running or sleeping services and functions only", () => {
    expect(cannotPause(svc())).toBe(false);
    expect(cannotPause(svc(st("sleeping")))).toBe(false);
    expect(cannotPause(svc({ kind: "function" }))).toBe(false);
    expect(cannotPause(svc({ kind: "database" }))).toBe("Only services and functions can be paused");
    expect(cannotPause(svc({ config: { cronSchedule: "* * * * *" } }))).toMatch(/cron job/);
    expect(cannotPause(svc(st("paused")))).toBe("Already paused");
    expect(cannotPause(svc(st("building")))).toBe("Only a running service can be paused (this one is building)");
    expect(cannotPause(svc({ status: undefined }))).toBe("Not deployed yet");
  });

  it("resumes a paused service once", () => {
    expect(cannotResume(svc())).toBe("It isn't paused");
    expect(cannotResume(svc(st("paused", "Paused by Ada")))).toBe(false);
    expect(cannotResume(svc(st("paused", "Resuming: starting its replicas")))).toBe("Already resuming");
  });

  it("picks the sheet button per deployment", () => {
    expect(pauseButtonOf({ state: "active" }, svc())).toEqual({ mode: "pause", disabled: false });
    expect(pauseButtonOf({ state: "removed" }, svc())).toEqual({ mode: "pause", disabled: "Only the live deployment can be paused" });
    // A deploy that landed paused while the newest status is another deployment's: still resumable.
    expect(pauseButtonOf({ state: "paused" }, svc(st("deploying")))).toEqual({ mode: "resume", disabled: false });
    expect(pauseButtonOf({ state: "active" }, svc({ kind: "database" }))).toBeNull();
    expect(pauseButtonOf({ state: "active" }, undefined)).toBeNull();
  });

  it("says new deploys stay paused unless the message already explains it", () => {
    expect(pausedNote("Paused by Ada")).toBe("Paused by Ada. It serves a “Paused” page, and new deploys stay paused until you resume.");
    const landed = "Paused: built but not started, because the service is paused. Resume it to start this deployment.";
    expect(pausedNote(landed)).toBe(landed);
    expect(pausedNote(undefined)).toMatch(/^Paused\. /);
    expect(pausedNote("Stopped by Ada", true)).toBe("Stopped by Ada. It stays off, also after a new deployment, until you start it.");
  });
});

describe("restOf", () => {
  it("keeps the whole reason after the word the strip shows itself", () => {
    expect(restOf("Sleeping: no traffic for 10m. The next request wakes it", "Sleeping")).toBe(": no traffic for 10m. The next request wakes it.");
    expect(restOf("Sleeping on the environment's schedule. The schedule or Wake now wakes it", "Sleeping")).toBe(" on the environment's schedule. The schedule or Wake now wakes it.");
    expect(restOf("the next request wakes it", "Sleeping")).toBe(": the next request wakes it.");
    expect(restOf("Paused by Ada", "Paused")).toBe(" by Ada.");
  });
});

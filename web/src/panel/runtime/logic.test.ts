import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { cannotRunCron, cannotSleep, cannotWake, isWaking } from "./logic";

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

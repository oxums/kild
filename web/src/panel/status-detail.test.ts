import { expect, it } from "vitest";
import type { Deployment } from "@/api/types";
import { statusDetail, statusText } from "./DeploymentsTab";

it("leaves the state word to the status label next to it", () => {
  const now = Date.parse("2026-12-14T16:00:16Z");
  const d = { state: "deploying", createdAt: "2026-12-14T16:00:00Z", updatedAt: "2026-12-14T16:00:00Z" } as Deployment;
  expect(statusDetail(d, now)).toBe("(16s)");
  expect(statusDetail({ ...d, state: "queued" }, now)).toBe("");
  expect(statusDetail({ ...d, state: "sleeping", message: "Sleeping: no traffic for 10m. The next request wakes it" }, now)).toBe("no traffic for 10m");
  const paused = { ...d, state: "sleeping", message: "Asleep, paused: no traffic for 10m. The next request wakes it" } as Deployment;
  expect([statusText(paused, now), statusDetail(paused, now)]).toEqual(["Asleep, paused", "paused, no traffic for 10m"]);
  expect(statusDetail({ ...paused, message: "Asleep, paused. The next request wakes it" }, now)).toBe("paused");
});

it("names the machine that builds, once there is more than one", () => {
  const now = Date.parse("2026-12-14T16:00:12Z");
  const d = (builtOn?: Deployment["builtOn"]) => ({ state: "building", createdAt: "2026-12-14T16:00:00Z", updatedAt: "2026-12-14T16:00:00Z", builtOn }) as Deployment;
  const says = (on?: Deployment["builtOn"]) => [statusText(d(on), now), statusDetail(d(on), now)];
  expect(says()).toEqual(["(12s) Building...", "(12s)"]);
  expect(says({ node: "node_1", name: "forge", architecture: "amd64" })).toEqual(["(12s) Building on forge...", "(12s) on forge"]);
  expect(says({ node: "server", name: "server", architecture: "amd64", emulated: true })).toEqual(["(12s) Building on the server, emulated...", "(12s) on the server, emulated"]);
  expect(says({ wait: "Waiting for forge: 1st in the queue" })).toEqual(["(12s) Waiting for forge: 1st in the queue", "(12s) Waiting for forge: 1st in the queue"]);
});

it("says that an old version is kept for its workflow runs", () => {
  const d = (step?: string) => ({ state: "draining", step }) as Deployment;
  expect(["overlap", "stopping", undefined].map((s) => statusText(d(s), 0))).toEqual(["Draining...", "Draining...", "Draining..."]);
  expect(statusText(d("finishing"), 0)).toBe("Draining, finishing its workflow steps");
  expect(statusText(d("held"), 0)).toBe("Kept, asleep for its workflow runs");
  expect(statusDetail(d("awake"), 0)).toBe("awake for its workflow runs");
});

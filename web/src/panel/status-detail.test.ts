import { expect, it } from "vitest";
import type { Deployment } from "@/api/types";
import { statusDetail, statusText } from "./DeploymentsTab";

it("leaves the state word to the status label next to it", () => {
  const now = Date.parse("2026-12-14T16:00:16Z");
  const d = { state: "deploying", createdAt: "2026-12-14T16:00:00Z", updatedAt: "2026-12-14T16:00:00Z" } as Deployment;
  expect(statusDetail(d, now)).toBe("(16s)");
  expect(statusDetail({ ...d, state: "queued" }, now)).toBe("");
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

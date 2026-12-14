import { expect, it } from "vitest";
import type { Deployment } from "@/api/types";
import { statusDetail } from "./DeploymentsTab";

it("leaves the state word to the status label next to it", () => {
  const now = Date.parse("2026-12-14T16:00:16Z");
  const d = { state: "deploying", createdAt: "2026-12-14T16:00:00Z", updatedAt: "2026-12-14T16:00:00Z" } as Deployment;
  expect(statusDetail(d, now)).toBe("(16s)");
  expect(statusDetail({ ...d, state: "queued" }, now)).toBe("");
});

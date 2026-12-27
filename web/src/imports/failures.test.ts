import { expect, it } from "vitest";
import type { ImportPreview } from "./api";
import { reportOf, withRefusal } from "./failures";

const preview: ImportPreview = {
  result: { from: "railway", project: "shop", source: "", notes: ["a", "b"], unmapped: [{ item: "api: data", why: "no" }] },
  plan: { resources: [{ key: "api", name: "API", kind: "service" }, { key: "db", name: "Postgres", kind: "database" }], notes: ["b", "c"] },
};

it("reports what failed, each note once, and what was left out by name", () => {
  expect(reportOf(preview, ["db"])).toEqual({ from: "railway", project: "shop", failed: preview.result.unmapped, notes: ["a", "b", "c"], leftOut: ["Postgres"] });
});

it("adds a refused staging to the failures", () => {
  const r = reportOf(preview, []);
  expect(withRefusal(r, "")).toBe(r);
  expect(withRefusal(r, "The quota is full").failed.map((f) => f.item)).toEqual(["api: data", "Staging"]);
});

import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { dependentsFirst, dependentsOf } from "./dependents";

const r = (id: string, ...on: string[]) => ({ id, name: id, dependsOn: on.map((service) => ({ service, condition: "healthy" as const })) }) as unknown as Resource;

describe("dependents", () => {
  // web → api → db, worker → db
  const all = [r("db"), r("api", "db"), r("web", "api"), r("worker", "db")];

  it("lists resources outside the set that wait for one in it, by name", () => {
    expect(dependentsOf(all, ["db"]).map((d) => [d.resource.id, d.waitsFor.map((w) => w.resource.id)])).toEqual([
      ["api", ["db"]],
      ["worker", ["db"]],
    ]);
    // api is deleted too: only the outside ones count
    expect(dependentsOf(all, ["db", "api"]).map((d) => d.resource.id)).toEqual(["web", "worker"]);
    expect(dependentsOf(all, ["web"])).toEqual([]);
    expect(dependentsOf(all, ["db"])[0]!.before).toEqual([{ service: "db", condition: "healthy" }]);
  });

  it("deletes dependents first", () => {
    const order = dependentsFirst(all, ["db", "api", "web"]);
    expect(order.indexOf("web")).toBeLessThan(order.indexOf("api"));
    expect(order.indexOf("api")).toBeLessThan(order.indexOf("db"));
    expect(dependentsFirst(all, ["worker", "web"])).toEqual(["worker", "web"]);
  });
});

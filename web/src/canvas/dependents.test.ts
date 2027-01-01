import { describe, expect, it } from "vitest";
import type { Resource } from "@/api/types";
import { dependentsFirst } from "./dependents";

const r = (id: string, ...on: string[]) => ({ id, name: id, dependsOn: on.map((service) => ({ service, condition: "healthy" as const })) }) as unknown as Resource;

describe("dependents", () => {
  // web → api → db, worker → db
  const all = [r("db"), r("api", "db"), r("web", "api"), r("worker", "db")];

  it("deletes dependents first", () => {
    const order = dependentsFirst(all, ["db", "api", "web"]);
    expect(order.indexOf("web")).toBeLessThan(order.indexOf("api"));
    expect(order.indexOf("api")).toBeLessThan(order.indexOf("db"));
    expect(dependentsFirst(all, ["worker", "web"])).toEqual(["worker", "web"]);
  });
});

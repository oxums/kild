import { describe, expect, it } from "vitest";
import { rankGroups, type Rankable } from "./palette-rank";

const r = (value: string, disabled = false, keywords?: string[]): Rankable => ({ value, disabled, keywords });
const id = (x: Rankable) => x;

describe("rankGroups", () => {
  const groups: [string, Rankable[]][] = [
    ["Service", [r("service.duplicate Duplicate", true)]],
    ["Navigate", [r("nav.certificates Certificates and error pages", false, ["upload certificate", "custom error page"])]],
    ["Environment", [r("env.duplicate Duplicate “production”…")]],
  ];

  it("puts the group with the best enabled match first", () => {
    expect(rankGroups(groups, "Duplicate", id).map(([g]) => g)).toEqual(["Environment", "Navigate", "Service"]);
  });

  it("keeps render order without a query", () => {
    expect(rankGroups(groups, " ", id).map(([g]) => g)).toEqual(["Service", "Navigate", "Environment"]);
  });
});

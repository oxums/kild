import { describe, expect, it } from "vitest";
import { rankGroups, topSettings, type Rankable } from "./palette-rank";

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

describe("topSettings", () => {
  const defs = [
    { title: "Theme", key: "ui.theme", description: "Light or dark" },
    { title: "Recent actions", key: "ui.palette.recent" },
    { title: "Accent", key: "ui.accent", description: "The colour of selections and the theme highlight" },
  ];
  it("ranks title/key matches first, then description hits, and caps the list", () => {
    expect(topSettings(defs, "theme", 5).map((d) => d.key)).toEqual(["ui.theme", "ui.accent"]);
    expect(topSettings(defs, "theme", 1).map((d) => d.key)).toEqual(["ui.theme"]);
  });
  it("lists nothing for a one-letter query", () => {
    expect(topSettings(defs, "t", 5)).toEqual([]);
  });
});

import { describe, expect, it } from "vitest";
import { endText, hostLabel, missingLabel, shownRecipe, sortRequirements, splitNdjson, switcherRecipes, type RecipeChoice, type RequirementStatus } from "./requirements";

const recipe = (id: string, applies = true): RecipeChoice => ({ id, label: id, command: `install ${id}`, applies, needsRoot: false, runnable: false });
const st = (name: string, met: boolean, optional = false, extra: Partial<RequirementStatus> = {}): RequirementStatus => ({
  name,
  met,
  optional,
  checked: true,
  binaries: [name],
  recipes: [recipe("apt"), recipe("brew", false), recipe("script")],
  recipe: "apt",
  ...extra,
});

describe("requirements", () => {
  it("lists missing required ones first, then optional, then met, keeping declaration order", () => {
    const out = sortRequirements([st("a", true), st("b", false, true), st("c", false), st("d", false)]);
    expect(out.map((s) => s.name)).toEqual(["c", "d", "b", "a"]);
  });

  it("shows the picked recipe, else the host's choice, else the first", () => {
    const s = st("x", false);
    expect(shownRecipe(s)?.id).toBe("apt");
    expect(shownRecipe(s, "script")?.id).toBe("script");
    expect(shownRecipe(s, "gone")?.id).toBe("apt");
    expect(shownRecipe({ ...s, recipe: undefined })?.id).toBe("apt");
    expect(shownRecipe({ ...s, recipes: [] })).toBeUndefined();
  });

  it("puts recipes for other systems last in the switcher", () => {
    expect(switcherRecipes(st("x", false)).map((r) => r.id)).toEqual(["apt", "script", "brew"]);
  });

  it("labels what is missing", () => {
    const rep = (requirements: RequirementStatus[]) => ({ component: "c/x", host: "server" as const, missing: 0, requirements });
    expect(missingLabel(rep([st("runsc", false)]))).toBe("Needs runsc");
    expect(missingLabel(rep([st("a", false), st("b", false), st("c", false, true)]))).toBe("Needs 2 programs");
    expect(missingLabel(rep([st("nft", false), st("KVM", false, false, { binaries: [] })]))).toBe("Needs 2 things");
    expect(missingLabel(rep([st("a", true), st("b", false, true)]))).toBe("");
    expect(missingLabel(undefined)).toBe("");
    expect(hostLabel({ host: "agent", facts: { goos: "linux", arch: "amd64", osName: "Debian 13", root: true, managers: [] } })).toBe("the kild agent's host (root) · Debian 13");
  });

  it("reads the install stream across chunk boundaries", () => {
    const a = splitNdjson('{"stdout":"one\\n"}\n{"stde');
    expect(a.lines).toEqual([{ stdout: "one\n" }]);
    const b = splitNdjson(a.rest + 'rr":"two"}\n\n{"exitCode":0}\n');
    expect(b.lines).toEqual([{ stderr: "two" }, { exitCode: 0 }]);
    expect(b.rest).toBe("");
  });

  it("says how a run ended and what to do next", () => {
    expect(endText({ exitCode: 0, status: st("x", true, false, { path: "/usr/bin/x" }) }, "x")).toEqual({ ok: true, text: "x is installed at /usr/bin/x." });
    expect(endText({ exitCode: -1, timedOut: true }, "x").text).toContain("install_timeout");
    expect(endText({ exitCode: 2 }, "x").text).toContain("exit code 2");
    expect(endText({ exitCode: 0, status: st("x", false, false, { problem: "not on PATH" }) }, "x")).toMatchObject({ ok: false });
  });
});

import { describe, expect, it } from "vitest";
import type { JsonSchema } from "@/api/types";
import { isVisible, sections, snapTo, stepOf, summarize, validateAll, validateValue } from "./validate";
import { initialOpen } from "./widgets/common";
import { generateDomain, hostError, withTarget } from "./widgets/Domains";
import { mbOrGb, nearestStep, parseSteps } from "./widgets/units";

describe("showIf", () => {
  const s = (showIf: Record<string, unknown>): JsonSchema => ({ type: "string", "x-ui": { showIf } });
  it("tests truthiness, any-of and equality", () => {
    expect(isVisible(s({ on: true }), { on: true })).toBe(true);
    expect(isVisible(s({ on: true }), { on: false })).toBe(false);
    expect(isVisible(s({ on: true }), {})).toBe(false);
    expect(isVisible(s({ list: true }), { list: [] })).toBe(false);
    expect(isVisible(s({ on: false }), {})).toBe(true);
    expect(isVisible(s({ b: "dockerfile" }), { b: "dockerfile" })).toBe(true);
    expect(isVisible(s({ b: "dockerfile" }), { b: "auto" })).toBe(false);
    expect(isVisible(s({ p: ["daily", "weekly"] }), { p: "weekly" })).toBe(true);
    expect(isVisible(s({ p: ["daily", "weekly"] }), { p: "off" })).toBe(false);
    expect(isVisible(s({ a: true, b: "x" }), { a: 1, b: "y" })).toBe(false); // every condition must hold
    expect(isVisible({ type: "string" }, {})).toBe(true);
  });
  it("skips hidden fields in validation but keeps their values", () => {
    const schema: JsonSchema = {
      type: "object",
      properties: {
        on: { type: "boolean", default: false },
        secs: { type: "integer", minimum: 0, maximum: 10, "x-ui": { showIf: { on: true } } },
      },
    };
    const v = { on: false, secs: 99 };
    expect(validateAll(schema, v)).toEqual({});
    expect(validateAll(schema, { ...v, on: true })).toHaveProperty("secs");
    // Defaults count: a field shown while a default-true switch is unset.
    const d: JsonSchema = { type: "object", properties: { auto: { type: "boolean", default: true }, ci: { type: "string", minLength: 3, "x-ui": { showIf: { auto: true } } } } };
    expect(validateAll(d, { ci: "x" })).toHaveProperty("ci");
  });
});

describe("x-ui.hidden", () => {
  it("draws and validates nothing for a hidden property, basic or advanced", () => {
    const schema: JsonSchema = {
      type: "object",
      required: ["capture"],
      properties: {
        name: { type: "string" },
        capture: { type: "array", items: { type: "object" }, "x-ui": { hidden: true } },
        waf: { type: "object", properties: { paranoia: { type: "integer", maximum: 4 } }, "x-ui": { hidden: true, advanced: true, group: "WAF" } },
      },
    };
    expect(sections(schema).map((s) => [s.name, ...s.basic, ...s.advanced].map((f) => (typeof f === "string" ? f : f.key)))).toEqual([["", "name"]]);
    expect(validateAll(schema, { waf: { paranoia: 9 } })).toEqual({});
  });
});

describe("slider snapping", () => {
  it("prefers multipleOf, then x-ui.snap, then the type", () => {
    expect(stepOf({ type: "number", multipleOf: 0.25, minimum: 0.25, maximum: 32, "x-ui": { snap: 1 } })).toBe(0.25);
    expect(stepOf({ type: "number", minimum: 0, maximum: 10, "x-ui": { snap: 2 } })).toBe(2);
    expect(stepOf({ type: "integer", minimum: 1, maximum: 10 })).toBe(1);
    expect(stepOf({ type: "number", minimum: 0, maximum: 50 })).toBe(0.5);
  });
  it("rounds to the step without float noise and clamps", () => {
    expect(snapTo(1.13, 0.25, 0.25, 32)).toBe(1.25);
    expect(snapTo(0.3 + 0.0000001, 0.1, 0, 1)).toBe(0.3);
    expect(snapTo(0.01, 0.25, 0.25, 32)).toBe(0.25);
    expect(snapTo(40, 0.25, 0.25, 32)).toBe(32);
    expect(snapTo(7, 0, 0, 10)).toBe(7);
  });
  it("validates multipleOf", () => {
    const s: JsonSchema = { type: "number", multipleOf: 0.25 };
    expect(validateValue(s, 1.5, false)).toBeNull();
    expect(validateValue(s, 1.3, false)).toBe("Use steps of 0.25");
  });
  it("puts speed limits on log-spaced stops, 0 first", () => {
    const steps = parseSteps("10mb, 1mb, nope, 1gb");
    expect(steps).toEqual([0, 2 ** 20, 10 * 2 ** 20, 2 ** 30]);
    expect(nearestStep(steps, 0)).toBe(0);
    expect(nearestStep(steps, 3e6)).toBe(1);
    expect(nearestStep(steps, 4e6)).toBe(2);
    expect(nearestStep(steps, 5e9)).toBe(3);
  });
});

describe("sections", () => {
  const schema: JsonSchema = {
    type: "object",
    "x-ui": { groups: { Build: { order: 2 }, Source: { order: 1 } } },
    properties: {
      a: { type: "string" },
      b: { type: "string", "x-ui": { group: "Build" } },
      c: { type: "string", "x-ui": { group: "Build", advanced: true } },
      d: { type: "string", "x-ui": { group: "Source" } },
      e: { type: "boolean", "x-ui": { group: "Sim", advanced: true } },
    },
  };
  it("keeps advanced fields inside their own section, ordered by x-ui.groups", () => {
    const s = sections(schema);
    expect(s.map((g) => g.name)).toEqual(["", "Source", "Build", "Sim"]);
    const build = s.find((g) => g.name === "Build")!;
    expect(build.basic.map((f) => f.key)).toEqual(["b"]);
    expect(build.advanced.map((f) => f.key)).toEqual(["c"]);
    expect(s.find((g) => g.name === "Sim")!.advanced.map((f) => f.key)).toEqual(["e"]);
  });
  it("summarizes the main values", () => {
    const res: JsonSchema = {
      type: "object",
      properties: {
        replicas: { type: "integer", title: "Replicas", "x-ui": { widget: "slider" } },
        mem: { type: "integer", "x-ui": { widget: "bytes" } },
        sleep: { type: "boolean", title: "Sleep when idle" },
        builder: { type: "string", enum: ["auto"], "x-ui": { options: [{ value: "auto", label: "Auto-detect" }] } },
      },
    };
    const f = sections(res)[0]!.basic;
    expect(summarize(f, { replicas: 2, mem: 1024 ** 3, sleep: false, builder: "auto" })).toBe("2 replicas · 1gb · Auto-detect");
    expect(summarize(f, { sleep: true })).toBe("Sleep when idle");
  });
  it("opens sections as left, else folds the configured ones", () => {
    expect(initialOpen("Teardown", {}, "Bandwidth, teardown", {}, true)).toBe(false);
    expect(initialOpen("Build", {}, "Bandwidth, teardown", {}, true)).toBe(true);
    expect(initialOpen("Build", { collapsed: true }, "", {}, true)).toBe(false);
    expect(initialOpen("Teardown", {}, "Teardown", { Teardown: true }, true)).toBe(true);
    expect(initialOpen("Teardown", {}, "Teardown", { Teardown: true }, false)).toBe(false);
  });
});

describe("domains", () => {
  it("generates <name>-<random>.<base> within the label limit", () => {
    let i = 0;
    const rand = () => (i++ % 36) / 36;
    expect(generateDomain("Web App", "kild.localhost", 4, rand)).toBe("web-app-abcd.kild.localhost");
    const long = generateDomain("x".repeat(80), "b.dev", 4, rand);
    expect(long.split(".")[0]!.length).toBeLessThanOrEqual(63);
    expect(generateDomain("api", "b.dev", 0)).toBe("api.b.dev");
  });
  it("checks custom domains", () => {
    expect(hostError("api.example.com", [])).toBeNull();
    expect(hostError("*.example.com", [])).toBeNull();
    expect(hostError("localhost", [])).not.toBeNull();
    expect(hostError("Bad_Host.com", [])).not.toBeNull();
    expect(hostError("api.example.com", ["api.example.com"])).toBe("Already added");
  });
  it("sets a web domain's target port, or drops it to follow PORT (D73)", () => {
    const d = { kind: "custom" as const, host: "console.example.com", port: 8080 };
    expect(withTarget(d, 9001)).toEqual({ ...d, targetPort: 9001 });
    expect(withTarget({ ...d, targetPort: 9001 }, undefined)).toEqual(d);
    expect("targetPort" in withTarget({ ...d, targetPort: 9001 }, undefined)).toBe(false);
  });
});

describe("mbOrGb", () => {
  it("shows MB or exact GB, never kb", () => {
    expect(mbOrGb(10 * 1024 ** 2)).toBe("10mb");
    expect(mbOrGb(1024 ** 3)).toBe("1gb");
    expect(mbOrGb(1536 * 1024 ** 2)).toBe("1.5gb");
    expect(mbOrGb(1034 * 1024 ** 2)).toBe("1034mb");
    expect(mbOrGb(5)).toBe("5b");
  });
});

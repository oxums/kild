import { describe, expect, it } from "vitest";
import type { JsonSchema } from "@/api/types";
import { sections, summarize, validateAll } from "./validate";
import { nearestStep, parseSteps } from "./widgets/units";

describe("showIf", () => {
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
});

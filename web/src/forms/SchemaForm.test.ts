import { describe, expect, it } from "vitest";
import type { JsonSchema } from "@/api/types";
import {
  changedKeys,
  rebaseDraft,
  formatBytes,
  formatDuration,
  layout,
  parseBytes,
  parseDuration,
  validateAll,
  validateValue,
  widgetFor,
  withDefaults,
} from "./validate";

const schema: JsonSchema = {
  type: "object",
  required: ["host", "token"],
  "x-test": true,
  properties: {
    host: { type: "string", title: "Host", format: "uri", "x-ui": { order: 1 } },
    port: { type: "integer", minimum: 1, maximum: 65535, default: 5432, "x-ui": { order: 2 } },
    token: { type: "string", "x-secret": true, "x-ui": { group: "Auth" } },
    mode: { type: "string", enum: ["a", "b"], "x-ui": { group: "Auth", order: 0 } },
    region: { type: "string", enum: ["1", "2", "3", "4", "5"], "x-ui": { advanced: true } },
    timeout: { type: "string", "x-ui": { widget: "duration", advanced: true } },
    slug: { type: "string", pattern: "^[a-z-]+$", minLength: 2 },
  },
};

describe("widgetFor", () => {
  it("picks widgets from type, enum size and hints", () => {
    const p = schema.properties!;
    expect(widgetFor(p.host!)).toBe("text");
    expect(widgetFor(p.port!)).toBe("number");
    expect(widgetFor(p.token!)).toBe("secret");
    expect(widgetFor(p.mode!)).toBe("segmented");
    expect(widgetFor(p.region!)).toBe("select");
    expect(widgetFor(p.timeout!)).toBe("duration");
    expect(widgetFor({ type: "boolean" })).toBe("switch");
  });
});

describe("layout", () => {
  it("groups, orders and splits advanced fields", () => {
    const { basic, advanced } = layout(schema);
    expect(basic.map((g) => g.name)).toEqual(["", "Auth"]);
    expect(basic[0]!.fields.map((f) => f.key)).toEqual(["host", "port", "slug"]);
    expect(basic[1]!.fields.map((f) => f.key)).toEqual(["mode", "token"]);
    expect(basic[1]!.fields[1]!.required).toBe(true);
    expect(advanced[0]!.fields.map((f) => f.key)).toEqual(["region", "timeout"]);
  });
});

describe("durations and sizes", () => {
  it("parses and formats durations", () => {
    expect(parseDuration("30s")).toBe(30_000);
    expect(parseDuration("1m 30s")).toBe(90_000);
    expect(parseDuration("500ms")).toBe(500);
    expect(parseDuration("2h")).toBe(7_200_000);
    expect(parseDuration("45")).toBe(45_000);
    expect(parseDuration("5 parsecs")).toBeNull();
    expect(parseDuration("")).toBeNull();
    expect(formatDuration(90_000)).toBe("1m30s");
    expect(formatDuration(250)).toBe("250ms");
  });
  it("parses and formats sizes", () => {
    expect(parseBytes("512mb")).toBe(512 * 2 ** 20);
    expect(parseBytes("1.5 GB")).toBe(1.5 * 2 ** 30);
    expect(parseBytes("1GiB")).toBe(1024 ** 3);
    expect(parseBytes("12")).toBe(12);
    expect(parseBytes("12 bananas")).toBeNull();
    expect(formatBytes(512 * 2 ** 20)).toBe("512mb");
    expect(formatBytes(1.5 * 2 ** 30)).toBe("1.5gb");
    expect(formatBytes(50 * 2 ** 30)).toBe("50gb");
    expect(parseBytes(formatBytes(2 ** 30))).toBe(2 ** 30);
  });
});

describe("validation", () => {
  const p = schema.properties!;
  it("checks required, ranges, patterns and formats", () => {
    expect(validateValue(p.host!, "", true)).toBe("Required");
    expect(validateValue(p.host!, "example.com", true)).toMatch(/full URL/);
    expect(validateValue(p.host!, "https://example.com", true)).toBeNull();
    expect(validateValue(p.port!, 0, false)).toBe("At least 1");
    expect(validateValue(p.port!, 70000, false)).toBe("At most 65535");
    expect(validateValue(p.port!, 1.5, false)).toBe("Must be a whole number");
    expect(validateValue(p.slug!, "a", false)).toMatch(/at least 2/);
    expect(validateValue(p.slug!, "Ab", false)).toMatch(/expected format/);
    expect(validateValue(p.timeout!, "soon", false)).toMatch(/duration/);
    expect(validateValue(p.mode!, "z", false)).toMatch(/options/);
  });
  it("collects all errors, treating a set secret as present", () => {
    expect(validateAll(schema, { host: "https://db", token: "" })).toEqual({ token: "Required" });
    expect(validateAll(schema, { host: "https://db", token: "•set" })).toEqual({});
    expect(validateAll(schema, {})).toEqual({ host: "Required", token: "Required" });
  });
  it("ignores broken patterns instead of throwing", () => {
    expect(validateValue({ type: "string", pattern: "([" }, "x", false)).toBeNull();
  });
});

describe("helpers", () => {
  it("fills defaults and diffs values", () => {
    expect(withDefaults(schema, { host: "h" })).toMatchObject({ host: "h", port: 5432 });
    expect(changedKeys({ a: 1, b: [1] }, { a: 1, b: [2], c: 3 })).toEqual(["b", "c"]);
    // The server moved b and c while the user edited a: a keeps the edit, b and c follow the server.
    expect(rebaseDraft({ a: 1, b: 1, c: 1 }, { a: 2, b: 1, c: 1 }, { a: 1, b: 5, c: undefined })).toEqual({ a: 2, b: 5, c: undefined });
    const saved = { a: 9 };
    expect(rebaseDraft({ a: 1 }, { a: 1 }, saved)).toBe(saved);
  });
});

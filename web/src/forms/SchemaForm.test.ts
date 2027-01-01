import { describe, expect, it } from "vitest";
import type { JsonSchema } from "@/api/types";
import {
  changedKeys,
  rebaseDraft,
  formatBytes,
  parseBytes,
  validateAll,
  withDefaults
} from "./validate";

const schema: JsonSchema = {
  type: "object",
  required: ["host", "token"],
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

describe("durations and sizes", () => {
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
  it("collects all errors, treating a set secret as present", () => {
    expect(validateAll(schema, { host: "https://db", token: "" })).toEqual({ token: "Required" });
    expect(validateAll(schema, { host: "https://db", token: "•set" })).toEqual({});
    expect(validateAll(schema, {})).toEqual({ host: "Required", token: "Required" });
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

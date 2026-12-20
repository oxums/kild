import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { type EnvKind, envNames, envPrefix } from "./envnames";

// The shared vectors every SDK tests against too (vitest runs from web/).
const vectors = JSON.parse(readFileSync(join(process.cwd(), "../sdk/envnames.json"), "utf8")) as {
  cases: { kind: EnvKind; name: string; prefix: string; url: string; token: string }[];
};

describe("env names follow sdk/envnames.json", () => {
  it("has cases for both kinds", () => {
    expect(vectors.cases.some((c) => c.kind === "queue")).toBe(true);
    expect(vectors.cases.some((c) => c.kind === "kv")).toBe(true);
  });
  it.each(vectors.cases)("$kind $name", (c) => {
    expect(envPrefix(c.name, c.kind)).toBe(c.prefix);
    expect(envNames(c.name, c.kind)).toEqual({ url: c.url, token: c.token });
  });
});

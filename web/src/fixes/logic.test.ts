import { describe, expect, it } from "vitest";
import catalog from "./catalog.gen.json";
import samples from "./samples.gen.json";
import type { JsonSchema } from "@/api/types";
import { builtin, changeWords, compile, explain, undoPatch, type FixPattern } from "./logic";

describe("the bundled catalog", () => {
  it("compiles every pattern in JavaScript", () => {
    expect(builtin.length).toBe((catalog as FixPattern[]).length);
  });

  // The same samples core/fixes TestSamples runs in Go: both sides pick the same fix.
  it.each(samples as { text: string; code: string }[])("$code ← $text", ({ text, code }) => {
    expect(explain(text)?.code ?? "").toBe(code);
  });
});

describe("explain", () => {
  it("keeps a check only with a real port, as core/fixes does", () => {
    const at = (port: string) => {
      const list = compile([{ code: "c", match: "port (\\S+)", title: "t", why: "w", steps: [{ text: "s", command: "ss {1}", check: "listeners-port", root: true, port: "{1}" }] }]);
      return explain(`port ${port}`, list)!.steps[0];
    };
    expect(at("8080")).toEqual({ text: "s", command: "ss 8080", check: "listeners-port", root: true, port: "8080" });
    for (const bad of ["0", "65536", "080", "80;id", "$(id)", "+80", "1e3"]) expect(at(bad), bad).toEqual({ text: "s", command: `ss ${bad}` });
  });
});

describe("a suggested change", () => {
  it("is taken back to what the draft had, not to what is live", () => {
    expect(
      undoPatch([
        { path: "source", before: { image: "app:1" } },
        { path: "config.memoryLimit", before: 512 },
        { path: "config.startCommand", before: undefined },
        { path: "variables.LOG.LEVEL", before: "info" },
        { path: "variables.NEW", before: null },
      ]),
    ).toEqual({ source: { image: "app:1" }, config: { memoryLimit: 512, startCommand: null }, variables: { "LOG.LEVEL": "info", NEW: null } });
  });

  it("says what it sets, whatever the model calls it", () => {
    const schema = { properties: { memoryLimit: { type: "integer", title: "Memory limit", "x-ui": { widget: "bytes" } }, restartPolicy: { type: "string", title: "Restart policy" } } } as JsonSchema;
    const of = (path: string, after?: unknown, before?: unknown) => changeWords([{ path, before, after }], schema);
    expect(of("source", { image: "app:2" })).toBe("Image: app:2");
    expect(of("source", { image: "ghcr.io/a/app:2-slim" }, { image: "ghcr.io/a/app:2" })).toBe("Image tag: 2-slim");
    expect(of("source", { image: "localhost:5000/app:2" }, { image: "localhost:5000/app" })).toBe("Image tag: 2");
    expect(of("source", { image: "localhost:5000/app" }, { image: "localhost:5000/app:2" })).toBe("Image: localhost:5000/app");
    expect(of("source", { image: "b/app:2" }, { image: "a/app:2" })).toBe("Image: b/app:2");
    expect(of("config.memoryLimit", 1024 ** 3)).toBe("Memory limit: 1gb");
    expect(of("config.restartPolicy")).toBe("Restart policy: as by default");
    expect(of("config.newer", true)).toBe("newer: true");
    expect(of("variables.LD.PRELOAD", "/tmp/x.so")).toBe("LD.PRELOAD: /tmp/x.so");
    expect(of("variables.OLD", null)).toBe("OLD: removed");
    expect(of("variables.EMPTY", "")).toBe('EMPTY: ""');
    expect(
      changeWords(
        [
          { path: "config.memoryLimit", after: 1024 ** 3 },
          { path: "variables.CONCURRENCY", after: "8" },
        ],
        schema,
      ),
    ).toBe("Memory limit: 1gb, CONCURRENCY: 8");
    expect(changeWords([])).toBe("Changes nothing any more");
  });
});

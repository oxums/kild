import { describe, expect, it } from "vitest";
import catalog from "./catalog.gen.json";
import samples from "./samples.gen.json";
import type { JsonSchema } from "@/api/types";
import { allCommands, builtin, changeWords, compile, explain, hintFor, isLabel, stepGroups, stepWords, undoPatch, type FixPattern } from "./logic";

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
  it("fills {1} from the match", () => {
    const h = explain("listen tcp 0.0.0.0:8080: bind: address already in use")!;
    expect(h.title).toBe("Port 8080 is already in use");
    expect(h.steps[0]!.command).toBe("sudo ss -ltnup 'sport = :8080'");
  });

  it("keeps a check only with a real port, as core/fixes does", () => {
    const at = (port: string) => {
      const list = compile([{ code: "c", match: "port (\\S+)", title: "t", why: "w", steps: [{ text: "s", command: "ss {1}", check: "listeners-port", root: true, port: "{1}" }] }]);
      return explain(`port ${port}`, list)!.steps[0];
    };
    expect(at("8080")).toEqual({ text: "s", command: "ss 8080", check: "listeners-port", root: true, port: "8080" });
    for (const bad of ["0", "65536", "080", "80;id", "$(id)", "+80", "1e3"]) expect(at(bad), bad).toEqual({ text: "s", command: `ss ${bad}` });
  });

  it("skips a pattern this browser can't compile", () => {
    const list = compile([
      { code: "bad", match: "(", title: "t", why: "w", steps: [{ text: "s" }] },
      { code: "ok", match: "boom", title: "t", why: "w", steps: [{ text: "s" }] },
    ]);
    expect(explain("BOOM", list)?.code).toBe("ok");
  });

  it("says nothing for empty text", () => {
    expect(explain("")).toBeNull();
    expect(explain(undefined)).toBeNull();
  });
});

describe("hintFor", () => {
  it("stays quiet when the message quotes its own fix", () => {
    expect(hintFor("no space left on device. Free space: `sudo kild agent images prune`")).toBeNull();
    expect(hintFor("write x: no space left on device")?.code).toBe("disk_full");
  });
});

describe("steps", () => {
  it("joins a command-only step to the item before it", () => {
    expect(stepGroups([{ text: "Do this", command: "a", check: "cpu" }, { command: "b" }, { text: "Then" }])).toEqual([
      { text: "Do this", commands: [{ command: "a", check: "cpu" }, { command: "b" }] },
      { text: "Then", commands: [] },
    ]);
  });

  it("lists every command for Copy all commands", () => {
    expect(allCommands({ code: "c", title: "t", why: "w", steps: [{ text: "x", command: "a" }, { text: "y" }, { command: "b" }] })).toBe("a\nb");
  });

  it("reads short distribution names as labels, sentences as prose", () => {
    expect(isLabel("Debian / Ubuntu")).toBe(true);
    expect(isLabel("Fedora / RHEL")).toBe(true);
    expect(isLabel("Then restart the agent.")).toBe(false);
    expect(isLabel("Check the clock and whether it syncs")).toBe(false);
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

  it("says what a suggestion asks for", () => {
    const [run, hand] = [{ command: "lscpu", check: "cpu" }, { command: "qm set 104 --cpu host" }];
    expect(stepWords([{ text: "Set the password" }])).toBe("Something to do by hand");
    expect(stepWords([hand])).toBe("One command to run yourself");
    expect(stepWords([hand, { text: "then" }, hand])).toBe("2 commands to run yourself");
    expect(stepWords([run])).toBe("A check that Kild can run");
    expect(stepWords([run, run])).toBe("2 checks that Kild can run");
    expect(stepWords([run, hand, hand])).toBe("3 commands, and Kild can run one of them");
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

import { describe, expect, it } from "vitest";
import catalog from "./catalog.gen.json";
import samples from "./samples.gen.json";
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

  it("says what it touches", () => {
    const of = (...paths: string[]) => changeWords(paths.map((path) => ({ path })));
    expect(of("source")).toBe("Changes the image");
    expect(of("config.a", "variables.B")).toBe("Changes a setting and a variable");
    expect(of("source", "config.a", "config.b", "variables.C")).toBe("Changes the image, 2 settings and a variable");
    expect(of()).toBe("Changes nothing any more");
  });
});

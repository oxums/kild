import { describe, expect, it } from "vitest";
import catalog from "./catalog.gen.json";
import samples from "./samples.gen.json";
import { allCommands, builtin, compile, explain, hintFor, isLabel, stepGroups, type FixPattern } from "./logic";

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
    expect(stepGroups([{ text: "Do this", command: "a" }, { command: "b" }, { text: "Then" }])).toEqual([
      { text: "Do this", commands: ["a", "b"] },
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

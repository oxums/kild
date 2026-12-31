import { describe, expect, it } from "vitest";
import type { CodingTask, TaskHold } from "./api";
import { appendEvent, busy, can, heldNote, repoOf, reveal, shownPath, stateLabel, stateTone, terminal, tooLong, whyHeld } from "./logic";

const task = (p: Partial<CodingTask>): CodingTask =>
  ({ id: "code_1", state: "idle", headless: false, changed: ["a.js"], title: "t", prompt: "p", repository: "acme/web", source: "g/github", baseBranch: "", branch: "kild/t", environmentId: "e", projectId: "p", createdBy: "u", createdAt: "", updatedAt: "", ...p }) as CodingTask;

describe("coding logic", () => {
  it("reads repositories from what people paste", () => {
    expect(repoOf("https://github.com/acme/web.git")).toBe("acme/web");
    expect(repoOf("git@github.com:acme/web.git")).toBe("acme/web");
    expect(repoOf(" acme/web/ ")).toBe("acme/web");
  });
  it("says why an action is unavailable", () => {
    expect(can(task({})).propose).toBe(false);
    expect(can(task({ changed: [] })).propose).toMatch(/no files/);
    expect(can(task({ headless: true, state: "working" })).message).toMatch(/Headless/);
    expect(can(task({ state: "done" })).cancel).toMatch(/ended/);
    for (const state of ["queued", "booting", "cloning", "working", "idle"] as const) expect(can(task({ state })).message).toBe(false); // it waits in line
    expect(can(task({ state: "proposing" })).message).toMatch(/being opened/);
    expect(can(task({ state: "failed" })).message).toMatch(/ended/);
    expect([can(task({ state: "working" })).stop, can(task({})).stop, can(task({ state: "working", headless: true })).stop]).toEqual([false, expect.stringMatching(/not at work/), expect.stringMatching(/cancel it/)]);
    expect(stateTone("failed")).toBe("crashed");
  });
  it("says when a task is too long, and what to do", () => {
    expect(tooLong("x".repeat(20_000), "task")).toBeUndefined();
    expect(tooLong("x".repeat(20_001), "task")).toBe("This has 20,001 characters, and a task may have 20,000. Cut it to what matters, or put the rest into a file of the repository.");
  });
  it("joins streamed text and keeps the newest events", () => {
    const at = "";
    let l = appendEvent([], { type: "text", text: "a", at }, 2);
    l = appendEvent(l, { type: "text", text: "b", at }, 2);
    expect(l).toEqual([{ type: "text", text: "ab", at }]);
    l = appendEvent(l, { type: "tool_call", tool: "run", toolId: "1", at }, 2);
    l = appendEvent(l, { type: "tool_result", tool: "run", toolId: "1", at }, 2);
    expect(l.map((e) => e.type)).toEqual(["text", "tool_result"]); // what was said outlives what was done
    l = appendEvent(l, { type: "user", text: "more", at }, 2);
    l = appendEvent(l, { type: "text", text: "yes", at }, 2);
    expect(l.map((e) => e.text)).toEqual(["more", "yes"]);
  });
});

describe("a held change", () => {
  const hold = (p: Partial<TaskHold> = {}): TaskHold => ({ reason: "protected", digest: "d1", files: [{ path: ".github/workflows/ci.yml", protected: true, size: 3 }, { path: "a.js", size: 1 }], ...p });
  it("waits: neither busy nor over, and not called what idle is called", () => {
    expect([busy("held"), terminal("held")]).toEqual([false, false]);
    expect(stateLabel.held).not.toBe(stateLabel.idle);
  });
  it("can be released or dropped, and says why nothing else goes", () => {
    const c = can(task({ state: "held", headless: true, hold: hold() }));
    expect(c).toMatchObject({ release: false, cancel: false });
    expect(c.message).toMatch(/Headless/);
    expect(c.propose).toMatch(/waiting change/);
    expect(can(task({ state: "held", hold: hold() })).message).toMatch(/waits for you/);
    expect(can(task({})).release).toMatch(/No change/);
    expect(can(task({ state: "proposing", hold: hold() })).release).toMatch(/No change/);
  });
  it("says why it waits, naming the files that need a look", () => {
    expect(whyHeld(hold())).toContain(".github/workflows/ci.yml.");
    expect(whyHeld(hold())).not.toContain("a.js");
    expect(whyHeld(hold({ files: ["a", "b", "c", "d", "e"].map((path) => ({ path, protected: true, size: 0 })) }))).toContain("a, b, c and 2 more");
    expect(whyHeld(hold({ reason: "budget" }))).toMatch(/budget ended.*incomplete/);
    expect(whyHeld(hold({ reason: "changed" }))).toMatch(/moved on/);
    for (const reason of ["budget", "changed"] as const) {
      expect(whyHeld(hold({ reason }))).toContain("can run in CI and reach your secrets: .github/workflows/ci.yml.");
      expect(whyHeld(hold({ reason, files: [{ path: "a.js", size: 1 }] }))).not.toMatch(/secrets/);
    }
  });
  it("adds the server's words only when they say something new", () => {
    const note = (message?: string) => heldNote(task({ state: "held", hold: hold(), message }));
    expect(note()).toBeNull();
    expect(note("It changed files that run in CI or configure Kild (coding.protected_paths), so a person opens this pull request: read the change, then open it or drop it.")).toBeNull();
    expect(note("The files changed after you read them (a program was still running in the sandbox).")).toBeNull();
    expect(note("$5 of $5 are used. Its work so far is kept: read it, then open the pull request or drop it.")).toMatchObject({ failed: false });
    expect(note("g/github could not open the pull request: 403")).toMatchObject({ failed: true });
  });
});

describe("reveal", () => {
  it("leaves ordinary text alone: tabs, both line ends, accents, emoji", () => {
    for (const s of ["", "a\tb\r\nc\n", "caf\u00e9 \u6f22\u5b57", "\u26a0\ufe0f careful"]) expect(reveal(s)).toEqual({ parts: [s], hidden: 0, unmarked: 0 });
  });
  it("names what cannot be seen or reorders the line", () => {
    expect(reveal("a\u202Eb")).toEqual({ parts: ["a", "U+202E", "b"], hidden: 1, unmarked: 0 });
    for (const c of ["\u200b", "\u2066", "\u00ad", "\ufe01", "\u3164", "\u00a0", "\u0000", "\u001b", "\u2028", "\u{E0041}", "\u{E0101}", "\r"]) {
      expect(reveal(`x${c}y`).parts).toEqual(["x", `U+${c.codePointAt(0)!.toString(16).toUpperCase().padStart(4, "0")}`, "y"]);
    }
    expect(reveal("x\ufe0f").parts).toEqual(["x", "U+FE0F", ""]); // no emoji before it
  });
  it("groups a run of one character, and counts what is past the limit without showing it raw", () => {
    expect(reveal(`a${"\ufe01".repeat(5000)}b`)).toEqual({ parts: ["a", "U+FE01 × 5000", "b"], hidden: 5000, unmarked: 0 });
    expect(reveal("\u{E0041}\u{E0041}\u{E0042}").parts).toEqual(["", "U+E0041 × 2", "", "U+E0042", ""]);
    expect(reveal("a\ufe01b\ufe02c\u202e\u202ed", 1)).toEqual({ parts: ["a", "U+FE01", "bcd"], hidden: 4, unmarked: 3 });
    const many = reveal("\ufe01\ufe02".repeat(10_000), 200);
    expect([many.parts.length, many.hidden, many.unmarked]).toEqual([401, 20_000, 19_800]);
  });
  it("keeps a path on one line", () => expect(shownPath("a\n\u202Eb ")).toBe("a\\nU+202Eb\u2423"));
});

import { describe, expect, it } from "vitest";
import type { FunctionWorkcopy } from "@/gen/api/types.gen";
import type { Spec } from "./api";
import { specKey } from "./logic";
import { pushBody, syncStep } from "./workcopy-logic";

const spec = (content: string): Spec => ({ entry: "index.ts", files: [{ path: "index.ts", content }] });
const wc = (s: Spec): FunctionWorkcopy => ({ functionId: "f", environmentId: "e", spec: s, baseRevision: 1, head: 1, version: 7, dirty: true, stale: false });

describe("syncStep", () => {
  const head = spec("deployed");
  it("does nothing when both sides agree", () => {
    expect(syncStep(spec("a"), specKey(spec("a")), head)).toBe("none");
  });
  it("pushes local edits", () => {
    expect(syncStep(spec("b"), specKey(spec("a")), head)).toBe("push");
  });
  it("discards the working copy when the draft is back to the deployed code", () => {
    expect(syncStep(head, specKey(spec("a")), head)).toBe("discard");
  });
  it("adopts a newer working copy saved elsewhere when the tab has no unsynced edits", () => {
    expect(syncStep(spec("a"), specKey(spec("a")), head, wc(spec("from vscode")))).toBe("adopt");
  });
  it("pushes (and lets the server refuse) when both sides edited", () => {
    expect(syncStep(spec("mine"), specKey(spec("a")), head, wc(spec("theirs")))).toBe("push");
  });
  it("ignores a remote change that is what we already have", () => {
    expect(syncStep(spec("a"), specKey(spec("a")), head, wc(spec("a")))).toBe("none");
  });
});

describe("pushBody", () => {
  const two = (a: string, b: string): Spec => ({ entry: "index.ts", files: [{ path: "index.ts", content: a }, { path: "lib.ts", content: b }] });
  it("sends only the files this tab changed, so the server can merge edits to other files", () => {
    expect(pushBody(two("a2", "b"), two("a", "b"))).toEqual({ files: [{ path: "index.ts", content: "a2" }], delete: [] });
  });
  it("sends deletions", () => {
    expect(pushBody(spec("a"), two("a", "b"))).toEqual({ files: [], delete: ["lib.ts"] });
  });
  it("sends the whole spec when more than files changed", () => {
    const moved = { ...two("a", "b"), entry: "lib.ts" };
    expect(pushBody(moved, two("a", "b"))).toEqual({ spec: moved });
  });
});

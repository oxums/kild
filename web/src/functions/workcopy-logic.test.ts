import { describe, expect, it } from "vitest";
import type { FunctionWorkcopy } from "@/gen/api/types.gen";
import type { Spec } from "./api";
import { digestOf, specKey } from "./logic";
import { afterPush, pushBody, syncStep } from "./workcopy-logic";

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

describe("afterPush", () => {
  const of = (files: Record<string, string>, more: Partial<Spec> = {}): Spec => ({ entry: "a.ts", files: Object.entries(files).map(([path, content]) => ({ path, content })), ...more });
  const texts = (s: Spec) => Object.fromEntries((s.files ?? []).map((f) => [f.path, f.content]));
  const sent = of({ "a.ts": "a2", "b.ts": "b", "c.ts": "c" });
  // The server merged: b changed and d came in VS Code, c was deleted there.
  const answer = of({ "a.ts": "a2", "b.ts": "b in VS Code", "d.ts": "d" });
  it("takes what others saved in the files this tab did not touch", () => {
    expect(texts(afterPush(sent, sent, answer))).toEqual({ "a.ts": "a2", "b.ts": "b in VS Code", "d.ts": "d" });
  });
  it("keeps what was typed while the push was under way, files made and files deleted then", () => {
    const now = of({ "a.ts": "a3", "b.ts": "b", "new.ts": "n" }); // c deleted
    expect(texts(afterPush(now, sent, of({ "a.ts": "a2", "b.ts": "b in VS Code", "c.ts": "c" })))).toEqual({ "a.ts": "a3", "b.ts": "b in VS Code", "new.ts": "n" });
  });
  it("is the same draft when nobody else saved, with its texts though the answer has digests only", () => {
    const light = { ...sent, files: sent.files!.map((f) => ({ path: f.path, content: "", digest: digestOf(f) })) } as Spec;
    expect(afterPush(sent, sent, light)).toBe(sent);
  });
  it("takes others' limits unless this tab changed them since", () => {
    const theirs = { ...answer, limits: { timeoutMs: 9 } } as Spec;
    expect(afterPush(sent, sent, theirs).limits).toEqual({ timeoutMs: 9 });
    expect(afterPush({ ...sent, limits: { timeoutMs: 5 } } as Spec, sent, theirs).limits).toEqual({ timeoutMs: 5 });
  });
});

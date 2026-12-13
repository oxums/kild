import { describe, expect, it } from "vitest";
import { totals, UploadQueue, type UploadItem } from "./uploads";

// An uploader whose calls finish when the test says so.
function controlled() {
  const pending = new Map<string, { ok: () => void; fail: (e: Error) => void; progress: (n: number) => void }>();
  const up = (item: UploadItem, signal: AbortSignal, onProgress: (n: number) => void) =>
    new Promise<void>((ok, fail) => {
      pending.set(item.key, { ok, fail, progress: onProgress });
      signal.addEventListener("abort", () => fail(new Error("aborted")));
    });
  return { pending, up };
}
const blob = (n: number) => new Blob([new Uint8Array(n)]);
const tick = () => new Promise((r) => setTimeout(r, 0));
const states = (q: UploadQueue) => Object.fromEntries(q.items.map((x) => [x.key, x.state]));

describe("UploadQueue", () => {
  it("runs at most `concurrency` uploads and starts the next when one ends", async () => {
    const c = controlled();
    const q = new UploadQueue(c.up, () => 2);
    q.add([{ file: blob(1), key: "a" }, { file: blob(1), key: "b" }, { file: blob(1), key: "c" }]);
    expect(states(q)).toEqual({ a: "uploading", b: "uploading", c: "queued" });
    c.pending.get("a")!.ok();
    await tick();
    expect(states(q)).toEqual({ a: "done", b: "uploading", c: "uploading" });
  });

  it("cancels, retries only what failed, and weighs totals by bytes", async () => {
    const c = controlled();
    const settled: string[] = [];
    const q = new UploadQueue(c.up, () => 4, (u) => settled.push(`${u.key}:${u.state}`));
    q.add([{ file: blob(100), key: "big" }, { file: blob(10), key: "small" }, { file: blob(10), key: "gone" }]);
    c.pending.get("big")!.progress(50);
    q.cancel(q.items.find((x) => x.key === "gone")!.id);
    c.pending.get("small")!.fail(new Error("disk full"));
    await tick();
    expect(states(q)).toEqual({ big: "uploading", small: "failed", gone: "cancelled" });
    expect(q.items.find((x) => x.key === "small")!.error).toBe("disk full");
    expect(totals(q.items)).toMatchObject({ files: 2, failed: 1, active: 1, bytes: 110, sent: 50 });

    q.retryFailed();
    expect(states(q).small).toBe("uploading");
    expect(states(q).gone).toBe("cancelled");
    c.pending.get("small")!.ok();
    c.pending.get("big")!.ok();
    await tick();
    expect(q.busy).toBe(false);
    q.clearFinished();
    expect(q.items).toEqual([]);
    expect(settled).toEqual(["gone:cancelled", "small:failed", "small:done", "big:done"]);
  });

  it("replaces a key that is still uploading", async () => {
    const c = controlled();
    const q = new UploadQueue(c.up, () => 1);
    q.add([{ file: blob(1), key: "x" }]);
    q.add([{ file: blob(2), key: "x" }]);
    await tick();
    expect(q.items.map((x) => x.state)).toEqual(["cancelled", "uploading"]);
  });
});

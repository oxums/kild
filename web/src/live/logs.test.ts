import { expect, it } from "vitest";
import { logStore, type LogEntry } from "./logs";

const line = (seq: number): LogEntry => ({ seq, timeMs: seq, stream: "build", text: `l${seq}`, deploymentId: "d" });

it("hands out a new snapshot exactly when lines arrive", () => {
  const a = logStore.snapshot("snap");
  expect(logStore.snapshot("snap")).toBe(a); // useSyncExternalStore needs a stable value between changes
  logStore.append("snap", [line(1)]);
  const b = logStore.snapshot("snap");
  expect(b).not.toBe(a);
  expect(b.map((l) => l.seq)).toEqual([1]);
  logStore.append("snap", [line(1)]); // a resent line changes nothing
  expect(logStore.snapshot("snap")).toBe(b);
});

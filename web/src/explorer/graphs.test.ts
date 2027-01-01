import { describe, expect, it } from "vitest";
import { placeDiagnostics } from "./api";

describe("diagnostics", () => {
  it("moves byte offsets onto the text", () => {
    const d = (start: number, end: number) => ({ code: "E", severity: "error" as const, message: "", fix: "", start, end });
    const q = 'metric cpu as "Zürich 🚀" ; nope';
    const at = new TextEncoder().encode(q.slice(0, q.indexOf("nope"))).length;
    const [x] = placeDiagnostics(q, [d(at, at + 4)]);
    expect(q.slice(x!.start, x!.end)).toBe("nope");
  });
});

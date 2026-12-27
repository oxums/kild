import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { setFixesApi, type FixesApi, type FixOutput } from "./api";
import { askedWith, confirmed, paste, printedOf, reportOf, run, stop, stopAll } from "./runs";

const at = (id: string) => ({ deployment: id });
const lscpu = { command: "lscpu", check: "cpu" };
const out = (o: Partial<FixOutput> = {}): FixOutput => ({ line: "x86-64-v2, no AVX2", output: "Model name: Xeon", at: "2026-12-27T10:00:00Z", check: "cpu", ...o });

/** A run that ends when the test says so, or when it is aborted. */
let end: (v: FixOutput | Error) => void;
const calls: AbortSignal[] = [];
const fake = {
  run: (_at, _c, signal) =>
    new Promise<FixOutput>((done, fail) => {
      calls.push(signal);
      end = (v) => (v instanceof Error ? fail(v) : done(v));
      signal.addEventListener("abort", () => fail(new Error("aborted")));
    }),
  read: async (_at, c, text) => out({ output: text, line: text, pasted: true, check: c.check }),
} as Partial<FixesApi> as FixesApi;

beforeEach(() => setFixesApi(fake));
afterEach(() => {
  setFixesApi(null);
  calls.length = 0;
});
const lines = (id: string) => printedOf(at(id)).map((p) => p.out.line);

describe("a check's run", () => {
  it("starts once, and keeps what it printed", async () => {
    const one = run(at("a"), lscpu);
    void run(at("a"), lscpu);
    await vi.waitFor(() => expect(calls).toHaveLength(1));
    end(out());
    await one;
    expect(lines("a")).toEqual(["x86-64-v2, no AVX2"]);
    expect(printedOf(at("b"))).toEqual([]);
  });

  it("keeps the output before when it is stopped or fails", async () => {
    let r = run(at("c"), lscpu);
    await vi.waitFor(() => expect(calls).toHaveLength(1));
    end(out({ line: "first" }));
    await r;
    r = run(at("c"), lscpu);
    await vi.waitFor(() => expect(calls).toHaveLength(2));
    stop(at("c"), lscpu);
    await r;
    expect(calls[1]!.aborted).toBe(true);
    r = run(at("c"), lscpu);
    await vi.waitFor(() => expect(calls).toHaveLength(3));
    end(new ApiError(502, "The machine went away", "Run it again.", "node_went_away"));
    await r;
    expect(lines("c")).toEqual(["first"]);
  });

  it("ends when its card goes away", async () => {
    const r = [run(at("d"), lscpu), run(at("d"), { command: "free -h", check: "memory-top" }), run(at("dd"), lscpu)];
    await vi.waitFor(() => expect(calls).toHaveLength(3));
    stopAll(at("d"));
    await Promise.all(r.slice(0, 2));
    expect(calls.map((s) => s.aborted)).toEqual([true, true, false]);
    end(out());
    await r[2];
    expect(lines("d")).toEqual([]);
  });

  it("gives way to a paste", async () => {
    const r = run(at("e"), lscpu);
    await vi.waitFor(() => expect(calls).toHaveLength(1));
    await paste(at("e"), lscpu, "mine");
    await r;
    expect(calls[0]!.aborted).toBe(true);
    expect(printedOf(at("e")).map((p) => [p.out.line, p.out.pasted])).toEqual([["mine", true]]);
  });
});

describe("what goes to the model", () => {
  it("is the newest eight outputs", async () => {
    for (let i = 0; i < 10; i++) await paste(at("f"), { command: `c${i}` }, `text ${i}`);
    await paste(at("f"), { command: "c4" }, "again");
    expect(askedWith(at("f")).map((x) => x.command)).toEqual(["c4", "c9", "c8", "c7", "c6", "c5", "c3", "c2"]);
    expect(askedWith(at("f"))[0]).toMatchObject({ command: "c4", text: "again", pasted: true });
  });

  it("is a file for the assistant, with who printed what", async () => {
    expect(reportOf(at("g"), null)).toBeUndefined();
    await paste(at("g"), { command: "sudo dmesg" }, "x".repeat(40_000));
    const text = await reportOf(at("g"), { code: "c", title: "A title", why: "Why.", steps: [{ text: "Look", command: "lscpu" }] })!.text();
    expect(text).toMatch(/^Kild's hint: A title\nWhy\.\n- Look: lscpu\n\n\$ sudo dmesg\n\(pasted by a person\)\nx+\n\[\.\.\. 8000 characters left out \.\.\.\]\nx+$/);
  });
});

it("remembers which checks were confirmed as root", () => {
  expect(confirmed.has("kernel-disks")).toBe(false);
  confirmed.add("kernel-disks");
  expect(confirmed.has("kernel-disks")).toBe(true);
  localStorage.setItem("kild.fixes.root", "{broken");
  expect(confirmed.has("kernel-disks")).toBe(false);
  localStorage.clear();
});

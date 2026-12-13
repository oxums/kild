import { describe, expect, it } from "vitest";
import { confirmCopy, confirmPhrase, isDangerous, summarize, type BulkResponse } from "./logic";

const names: Record<string, string> = { a: "web", b: "api", c: "worker", d: "cron", e: "db" };
const nameOf = (id: string) => names[id] ?? id;
const res = (results: BulkResponse["results"]): BulkResponse => ({ action: "x", results, succeeded: results.filter((r) => r.ok).length, failed: results.filter((r) => !r.ok).length });

describe("bulk confirmation", () => {
  it("asks for a typed phrase only for stop and delete", () => {
    expect(["redeploy", "restart", "stop", "delete"].map((a) => isDangerous(a as never))).toEqual([false, false, true, true]);
    expect(confirmPhrase("stop", 3)).toBe("stop 3");
  });
  it("lists the services, shortening long selections", () => {
    expect(confirmCopy("stop", ["web", "api"])).toMatchObject({ title: "Stop 2 services?", label: "Stop 2" });
    expect(confirmCopy("delete", ["1", "2", "3", "4", "5", "6", "7"]).body).toMatch(/^1, 2, 3, 4, 5 and 2 more stop/);
  });
});

describe("bulk results", () => {
  it("reports full success", () => {
    const s = summarize("restart", res([{ resourceId: "a", ok: true }, { resourceId: "b", ok: true }]), nameOf);
    expect(s).toMatchObject({ title: "2 services are restarted", tone: "success", failedIds: [] });
    expect(summarize("delete", res([{ resourceId: "a", ok: true }]), nameOf)).toMatchObject({ title: "web is staged for deletion", description: "Staged. Deploy to apply." });
  });
  it("names each failure with its message, partial vs total", () => {
    const partial = summarize(
      "redeploy",
      res([
        { resourceId: "a", ok: true },
        { resourceId: "b", ok: false, message: "No source to build: connect a repository." },
        { resourceId: "c", name: "worker-2", ok: false, code: "forbidden" },
      ]),
      nameOf,
    );
    expect(partial).toMatchObject({ title: "1 of 3 redeploying, 2 failed", tone: "info", failedIds: ["b", "c"] });
    expect(partial.description).toBe("api: No source to build: connect a repository.\nworker-2: forbidden");

    const total = summarize("stop", res(["a", "b", "c", "d", "e"].map((id) => ({ resourceId: id, ok: false, message: "not running" }))), nameOf);
    expect(total.title).toBe("Couldn't stop any of 5 services");
    expect(total.tone).toBe("danger");
    expect(total.description?.split("\n")).toHaveLength(4);
    expect(total.description).toMatch(/and 2 more$/);
  });
});

import { describe, expect, it } from "vitest";
import { colorize } from "./colorize";

const pick = (t: string, stream = "stdout") => colorize(t, stream).map(([s, e, c]) => [t.slice(s, e), c.split(" ")[0]]);

describe("colorize", () => {
  it("colours the leading verb of cargo and mise build lines", () => {
    expect(pick("   Compiling tokio v1.52.2", "build")[0]).toEqual(["Compiling", "text-accent"]);
    expect(pick("    Finished `release` profile [optimized] target(s) in 27.08s", "build")[0]).toEqual(["Finished", "text-live"]);
    expect(pick("  Downloading crates ...", "build")[0]).toEqual(["Downloading", "text-warning"]);
    expect(pick("  Downloaded serde v1.0.0", "build")[0]).toEqual(["Downloaded", "text-ram"]);
    expect(pick("mise rust@1.84.0 info: syncing", "build")[0]).toEqual(["mise", "text-net-out"]);
    expect(pick("wiring service", "build")[0]).toEqual(["wiring", "text-accent"]);
    expect(pick("   Compiling tokio v1.52.2")).toEqual([]); // build output only
  });

  it("tints a leading INFO in blue and leaves the rest", () => {
    expect(pick("INFO cache hit ratio 0.68")).toEqual([["INFO", "text-accent"]]);
    expect(pick("[INFO] ready")).toEqual([["INFO", "text-accent"]]);
    expect(pick("nothing INFO here")).toEqual([]);
  });
  it("colours HTTP status by class", () => {
    expect(pick('10.0.3.6 - "GET / HTTP/1.1" 301 8291 40ms')).toEqual([
      ["GET", "text-fg"],
      ["301", "text-accent"],
      ["40ms", "text-fg-subtle"],
    ]);
    expect(pick('x "POST /a HTTP/1.1" 503 1 2ms')[1]).toEqual(["503", "text-crashed"]);
  });
  it("parses BuildKit output only on the build stream", () => {
    expect(pick("#4 [4/4] exporting to image", "build")).toEqual([
      ["#4", "text-building"],
      ["[4/4]", "text-building"],
      ["exporting", "text-fg"],
    ]);
    expect(pick("#3 DONE 0.46s", "build")).toEqual([
      ["#3", "text-building"],
      ["DONE", "text-live"],
      ["0.46s", "text-fg-subtle"],
    ]);
    expect(pick("#3 DONE 0.46s", "stdout")).toEqual([["0.46s", "text-fg-subtle"]]);
    expect(pick("#8 3.410 error TS2339: nope", "build").map((x) => x[0])).toContain("error TS2339:");
  });
  it("never returns overlapping spans", () => {
    const sp = colorize("#5 [build 2/3] RUN npm ci CACHED sha256:abcdef123 DONE 1.2s", "build");
    for (let i = 1; i < sp.length; i++) expect(sp[i]![0]).toBeGreaterThanOrEqual(sp[i - 1]![1]);
  });
});

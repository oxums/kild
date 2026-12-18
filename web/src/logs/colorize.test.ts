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
  it("parses function runner request lines", () => {
    expect(pick("HTTP GET / → 200 in 17 ms")).toEqual([
      ["HTTP", "text-fg-subtle"],
      ["GET", "rounded-[3px]"],
      ["/", "text-fg"],
      ["→", "text-fg-subtle"],
      ["200", "text-live"],
      ["in 17 ms", "text-fg-subtle"],
    ]);
    const err = "TEST POST /api?x=1 → 500 in 3 ms: The function answered 500 Internal Server Error; its logs say why";
    expect(pick(err)).toEqual([
      ["TEST", "text-fg-subtle"],
      ["POST", "rounded-[3px]"],
      ["/api", "text-fg"],
      ["?x=1", "text-fg-muted"],
      ["→", "text-fg-subtle"],
      ["500", "text-crashed"],
      ["in 3 ms", "text-fg-subtle"],
    ]);
    expect(colorize("HTTP POST /a → 201 in 1 ms", "stdout")[1]![2]).toContain("text-live");
    expect(colorize("HTTP DELETE /a → 204 in 1 ms", "stdout")[1]![2]).toContain("text-crashed");
    expect(colorize("HTTP PATCH /a → 204 in 1 ms", "stdout")[1]![2]).toContain("text-warning");
    expect(colorize("HTTP OPTIONS /a → 204 in 1 ms", "stdout")[1]![2]).toContain("text-fg-muted");
    expect(pick("HTTP GET /down → 0 in 2 ms: unreachable")[4]).toEqual(["0", "text-crashed"]);
    expect(pick("HTTP GET /moved → 302 in 2 ms")[4]).toEqual(["302", "text-accent"]);
    expect(pick("HTTP GET /x → 404 in 2 ms")[4]).toEqual(["404", "text-warning"]);
  });
  it("parses non-HTTP trigger lines", () => {
    expect(pick("schedule */5 * * * * → 204 in 3 ms")).toEqual([
      ["schedule", "text-fg-subtle"],
      ["*/5 * * * *", "text-fg"],
      ["→", "text-fg-subtle"],
      ["204", "text-live"],
      ["in 3 ms", "text-fg-subtle"],
    ]);
    expect(pick("queue orders (3 messages) → 200 in 4 ms").map((x) => x[0])).toEqual(["queue", "orders (3 messages)", "→", "200", "in 4 ms"]);
  });
  it("parses router access lines", () => {
    expect(pick("GET test-44br.kild.localhost/ 200 67ms 59 B")).toEqual([
      ["GET", "rounded-[3px]"],
      ["test-44br.kild.localhost/", "text-fg"],
      ["200", "text-live"],
      ["67ms", "text-fg-subtle"],
      ["59 B", "text-fg-subtle"],
    ]);
    expect(colorize("HEAD test-44br.kild.localhost/ 200 148ms 0 B", "http")[0]![2]).toContain("text-fg-muted");
    expect(pick("GET a.kild.localhost/app.js?v=2 200 9ms 1.2 kB").map((x) => x[0])).toEqual(["GET", "a.kild.localhost/app.js", "?v=2", "200", "9ms", "1.2 kB"]);
    expect(pick("PUT a.kild.localhost/up 503 1200ms 3.4 MB")[2]).toEqual(["503", "text-crashed"]);
  });
  it("leaves lines that merely mention a method to the generic rules", () => {
    expect(pick("GET /api 200")).toEqual([]);
    expect(pick("sending GET to upstream took 40ms")).toEqual([["40ms", "text-fg-subtle"]]);
  });
  it("never returns overlapping spans", () => {
    const sp = colorize("#5 [build 2/3] RUN npm ci CACHED sha256:abcdef123 DONE 1.2s", "build");
    for (let i = 1; i < sp.length; i++) expect(sp[i]![0]).toBeGreaterThanOrEqual(sp[i - 1]![1]);
  });
});

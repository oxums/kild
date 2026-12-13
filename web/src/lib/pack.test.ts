// @vitest-environment node
import { gunzipSync } from "node:zlib";
import { describe, expect, it } from "vitest";
import { packTarGz, parseIgnore, selectFiles, type PackFile } from "./pack";

const f = (path: string, s = "x"): PackFile => ({ path, file: new Blob([s]) });

/** Names, sizes and bodies of a tar (ustar + PAX path records). */
function untar(buf: Uint8Array) {
  const dec = new TextDecoder();
  const str = (o: number, n: number) => dec.decode(buf.subarray(o, o + n)).replace(/\0.*$/s, "");
  const out: { name: string; type: string; body: string }[] = [];
  let pax: string | undefined;
  for (let o = 0; o + 512 <= buf.length; ) {
    if (buf.subarray(o, o + 512).every((b) => b === 0)) break;
    const size = parseInt(str(o + 124, 12), 8);
    const type = str(o + 156, 1);
    const body = dec.decode(buf.subarray(o + 512, o + 512 + size));
    if (type === "x") pax = /path=(.*)\n/.exec(body)?.[1];
    else {
      out.push({ name: pax ?? str(o, 100), type, body });
      pax = undefined;
    }
    o += 512 + Math.ceil(size / 512) * 512;
  }
  return out;
}

describe("pack", () => {
  it("leaves out what kild up leaves out (cmd/kild TestPack)", async () => {
    const files = [
      f("main.go", "package main"),
      f(".gitignore", "*.log\n"),
      f("app.log"),
      f("node_modules/x/index.js"),
      f(".git/HEAD"),
      f("web/.kildignore", "dist/\n"),
      f("web/dist/big.js"),
      f("web/src/a.ts"),
    ];
    const { kept, skipped } = await selectFiles(files, [".git", "node_modules", ".kild"]);
    expect(kept.map((x) => x.path).sort()).toEqual([".gitignore", "main.go", "web/.kildignore", "web/src/a.ts"]);
    expect(skipped).toBe(4);
  });

  it("handles negation, anchoring and globs", () => {
    const m = (pat: string, p: string) => parseIgnore("", pat)!.re.test(p);
    expect(m("/build", "build")).toBe(true);
    expect(m("/build", "a/build")).toBe(false);
    expect(m("build", "a/build")).toBe(true);
    expect(m("**/cache/*.tmp", "x/y/cache/a.tmp")).toBe(true);
    expect(m("*.env", "a/b.env")).toBe(true);
    expect(parseIgnore("", "!keep.log")!.neg).toBe(true);
    expect(parseIgnore("", "# comment")).toBeNull();
  });

  it("writes a gzipped tar with directories and long paths", async () => {
    const long = "deep/" + "d".repeat(120) + "/file.txt";
    const gz = await packTarGz([f("a.txt", "hello"), f(long, "long")]);
    const entries = untar(gunzipSync(new Uint8Array(await gz.arrayBuffer())));
    expect(entries.map((e) => e.name)).toEqual(["a.txt", "deep/", "deep/" + "d".repeat(120) + "/", long]);
    expect(entries.find((e) => e.name === "a.txt")!.body).toBe("hello");
    expect(entries.at(-1)).toMatchObject({ type: "0", body: "long" });
  });
});

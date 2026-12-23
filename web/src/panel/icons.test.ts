// Round trip of the embedded icon packs (built by web/tools/icons/pack.ts): every
// Lucide icon expands, every SVGL logo sits in the chunk the list names, and every
// logo guessIcon hard-codes exists.
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { gunzipSync } from "node:zlib";
import { describe, expect, it, vi } from "vitest";
import { addTypes, engines, templates } from "@/canvas/add/catalog";
import { guessIcon } from "@/canvas/detect";
import { brands } from "@/canvas/NodeIcon";
import { expandLucide, loadSvglList, parseLucidePack, parseSvglChunk, parseSvglList, svglReady, svglSrc } from "./icons";

const dir = join(process.cwd(), "src/assets/icons"); // vitest runs from web/
const read = (f: string) => new Uint8Array(gunzipSync(readFileSync(join(dir, f))));

describe("icon packs", () => {
  it("expands every Lucide icon", () => {
    const pack = parseLucidePack(read("lucide.bin"));
    expect(pack.names.length).toBeGreaterThan(1000);
    expect(pack.names).toContain("box");
    pack.names.forEach((_, i) => expect(expandLucide(pack, i)).toMatch(/^<(path|circle|ellipse|rect|line|poly)/));
  });

  it("finds every SVGL logo in its chunk", () => {
    const list = parseSvglList(read("svgl.bin"));
    const chunks = readdirSync(dir).filter((f) => /^svgl-\d+\.bin$/.test(f));
    const found = new Map<string, number>();
    for (const f of chunks) for (const [slug, [dark, light]] of parseSvglChunk(read(f), list)) {
      expect(dark).toContain("<svg");
      if (list.bySlug.get(slug.toLowerCase())?.light) expect(light).toContain("<svg");
      found.set(slug, Number(f.match(/\d+/)![0]));
    }
    for (const l of list.logos) expect(found.get(l.slug), l.slug).toBe(l.chunk);
  });

  // A name SVGL lacks draws its monogram from NodeIcon's brands table instead.
  it("resolves every logo the app names, or has a monogram for it", () => {
    const list = parseSvglList(read("svgl.bin"));
    const named = [
      ...engines.map((e) => e.icon),
      ...templates.map((t) => t.icon),
      ...addTypes.flatMap((t) => (t.brand ? [{ kind: "svgl", value: t.brand }] : [])),
      ...Object.keys(brands).map((value) => ({ kind: "svgl", value })),
    ].filter((i) => i.kind === "svgl");
    expect(named.filter((i) => !list.bySlug.has(i.value.toLowerCase()) && !brands[i.value.toLowerCase()]).map((i) => i.value)).toEqual([]);
    for (const a of ["postgres", "node", "go", "kafka", "mssql", "mysql", "rust", "nextjs"]) expect(list.bySlug.has(a), a).toBe(true);
  });

  it("hard-codes only logos the pack has", () => {
    const list = parseSvglList(read("svgl.bin"));
    for (const name of ["redis", "postgres", "mysql", "mariadb", "mongo", "next", "nginx", "node", "python", "go", "rust", "bun", "deno"]) {
      const icon = guessIcon(name);
      expect(icon.kind, name).toBe("svgl");
      expect(list.bySlug.has(icon.value), `${name} → ${icon.value}`).toBe(true);
    }
  });

  it("guesses any SVGL logo by name once the list has loaded", async () => {
    expect(guessIcon("docker.io/library/ubuntu")).toEqual({ kind: "lucide", value: "box" }); // not "bun"
    vi.stubGlobal("fetch", async () => new Response(readFileSync(join(dir, "svgl.bin"))));
    await loadSvglList();
    vi.unstubAllGlobals();
    expect(guessIcon("ghcr.io/supabase/studio")).toEqual({ kind: "svgl", value: "supabase" });
    expect(guessIcon("docker.io/library/ubuntu")).toEqual({ kind: "svgl", value: "ubuntu" });
    expect(guessIcon("oven/bun:1")).toEqual({ kind: "svgl", value: "bun" });
    expect(guessIcon("acme/thing")).toEqual({ kind: "lucide", value: "box" });
  });

  it("has another picture on a light background where a logo has one", async () => {
    vi.stubGlobal("fetch", async (url: string) => new Response(readFileSync(join(dir, url.match(/svgl[-\d]*(?=\.|-)/)![0].replace(/-$/, "") + ".bin"))));
    const [go, python] = [await svglSrc("go"), await svglSrc("python")];
    vi.unstubAllGlobals();
    expect(go).toBeTruthy();
    expect(svglReady("go")).toBe(go); // white
    expect(svglReady("go", true)).not.toBe(go);
    expect(svglReady("python", true)).toBe(python); // one for both
  });
});

// The tool list (D470) and the sharing switch (D471): every tool has a logo that is
// there, the used ones come first, and a project's switch is not the server's.
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { gunzipSync } from "node:zlib";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import { parseSvglList } from "@/panel/icons";
import { putResolved, resolvedSetting } from "@/settings/store";
import { runCommand, splitTools } from "./logic";
import { setSharing, SHARE } from "./ops";
import { LOGO } from "./ToolLogo";

vi.mock("@/ui/toast", () => ({ toast: vi.fn() }));
const icons = join(process.cwd(), "src/assets/icons"); // vitest runs from web/

describe("tool logos", () => {
  it("are all there, and none is left over", () => {
    const svgl = parseSvglList(new Uint8Array(gunzipSync(readFileSync(join(icons, "svgl.bin")))));
    const drawn = new Set(readdirSync(join(icons, "tools")).map((f) => f.replace(/\.svg$/, "")));
    for (const v of Object.values(LOGO)) expect(v.startsWith("svgl:") ? svgl.bySlug.has(v.slice(5)) : drawn.has(v), v).toBe(true);
    expect([...drawn].filter((f) => !Object.values(LOGO).includes(f))).toEqual([]);
  });
  it("cover every tool of the server but ccache, which has no logo", () => {
    const go = readFileSync(join(process.cwd(), "../core/toolcache/toolcache.go"), "utf8");
    const ids = [...go.matchAll(/^\t(?:remote|folder)\("([a-z0-9-]+)"/gm)].map((m) => m[1]!);
    expect(ids.length).toBeGreaterThan(20);
    expect(ids.filter((id) => !(id in LOGO))).toEqual(["ccache"]);
  });
});

it("puts the tools a project uses first and keeps the order", () => {
  const t = (id: string, bytes = 0, misses = 0) => ({ id, bytes, hits: 0, misses, lastUsedMs: 0 });
  const { used, rest } = splitTools([t("a"), t("b", 5), t("c"), t("d", 0, 1)]);
  expect(used.map((x) => x.id)).toEqual(["b", "d"]);
  expect(rest.map((x) => x.id)).toEqual(["a", "c"]);
});

it("names the project in the command, before the tool's own", () => {
  expect(runCommand("kild cache run npm -- npm run x -- --y", "p1")).toBe("kild cache run npm --project p1 -- npm run x -- --y");
});

describe("sharing", () => {
  const setSetting = vi.fn(async (key: string, value: unknown, ref?: object) => ({ key, value, source: "override", ref }));
  const resetSetting = vi.fn(async (key: string) => ({ key, value: true, source: "default" }));
  beforeEach(() => {
    setApi({ setSetting, resetSetting } as unknown as KildApi);
    putResolved({ key: SHARE, value: true, source: "default" });
  });
  it("of one project leaves the server's switch as it is", async () => {
    await setSharing("p1", false);
    expect(setSetting).toHaveBeenLastCalledWith(SHARE, false, { scope: "project", id: "p1" });
    expect(resolvedSetting(SHARE)?.value).toBe(true);
    await setSharing("p1", true);
    expect(resetSetting).toHaveBeenLastCalledWith(SHARE, { scope: "project", id: "p1" });
  });
  it("of the server is written at the server", async () => {
    await setSharing("", false);
    expect(setSetting.mock.lastCall?.[2]).toEqual({ scope: "instance" });
    expect(resolvedSetting(SHARE)?.value).toBe(false);
  });
});

import { File } from "lucide-react";
import { describe, expect, it } from "vitest";
import { childUnder, dirOf, project, spriteOf, symbolOf, within, type TreeItem } from "./model";

const node = (path: string): TreeItem<null> => ({ path, name: path.replace(/\/$/, "").split("/").pop()!, isDir: path.endsWith("/"), data: null });
const byName = (a: TreeItem<null>, b: TreeItem<null>) => (a.isDir !== b.isDir ? (a.isDir ? -1 : 1) : a.name.localeCompare(b.name));

const loaded = new Map<string, TreeItem<null>[]>([
  ["", [node("z.txt"), node("src/"), node(".env"), node("docs/")]],
  ["src/", [node("src/b.ts"), node("src/a.ts"), node("src/.cache/")]],
]);

describe("project", () => {
  it("orders parents before children, marks unloaded folders", () => {
    const p = project(loaded, { compare: byName });
    expect(p.paths).toEqual(["docs/", "src/", "src/.cache/", "src/a.ts", "src/b.ts", ".env", "z.txt"]);
    expect(p.unloaded).toEqual(["docs/", "src/.cache/"]);
  });
  it("hard-filters everything under an excluded item", () => {
    const p = project(loaded, { compare: byName, include: (i) => !i.name.startsWith(".") });
    expect(p.paths).toEqual(["docs/", "src/", "src/a.ts", "src/b.ts", "z.txt"]);
  });
  it("keeps ancestors of matches, and a matching folder's contents", () => {
    expect(project(loaded, { compare: byName, match: (i) => i.name === "a.ts" }).paths).toEqual(["src/", "src/a.ts"]);
    expect(project(loaded, { compare: byName, match: (i) => i.name === "src" }).paths).toEqual(["src/", "src/.cache/", "src/a.ts", "src/b.ts"]);
    expect(project(loaded, { match: () => false }).paths).toEqual([]);
  });
  it("shows a loaded empty folder as loaded", () => {
    const p = project(new Map([["", [node("e/")]], ["e/", []]]));
    expect(p.paths).toEqual(["e/"]);
    expect(p.unloaded).toEqual([]);
  });
});

describe("paths", () => {
  it("finds parents and direct children", () => {
    expect(dirOf("a/b/c.txt")).toBe("a/b/");
    expect(dirOf("a/")).toBe("");
    expect(childUnder("a/b/c/", "a/")).toBe("a/b/");
    expect(childUnder("a/b/", "a/")).toBe("a/b/");
    expect(childUnder("x.txt", "")).toBe("x.txt");
    expect(within("a/b/", "a/")).toBe(true);
    expect(within("ab/", "a/")).toBe(false);
    expect(within("q/", "")).toBe(true);
  });
});

describe("icons", () => {
  it("turns an icon node into an escaped symbol", () => {
    const s = symbolOf("k-1", [["path", { d: 'M1 1"<', key: "x" }]]);
    expect(s).toBe('<symbol id="k-1" viewBox="0 0 24 24"><g fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M1 1&quot;&lt;"/></g></symbol>');
    expect(spriteOf([s])).toContain(s);
  });
  it("can read a lucide-react icon's node (the wrapper's sprite depends on it)", () => {
    const el = (File as unknown as { render(p: object, r: null): { props: { icon?: { node?: unknown[] } } } }).render({}, null);
    expect(el.props.icon?.node?.length).toBeGreaterThan(0);
  });
});

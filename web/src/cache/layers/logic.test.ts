import { describe, expect, test } from "vitest";
import { bubbleText, bubbleUnit, covered, dailyRules, estimate, GIB, goesText, H, hoursText, imageGroup, layoutMap, move, nextTile, niceSize, parseSizes, parseTimes, rebase, ruleText, squarify, swarm, tankLimit, tankScale, ticks, tight, timeX, usersText, xDays } from "./logic";
import type { Kind, Layer, LayerGroup, LayerMap, Rule, RulesDraft } from "./types";

const now = Date.parse("2026-12-28T12:00:00Z");
const layer = (id: string, bytes: number, hours = 1, more: Partial<Layer> = {}): Layer => ({ id, cache: "server:shared", kind: "deps", label: id, step: id, command: id, bytes, createdAt: new Date(now).toISOString(), usedAt: new Date(now - hours * H).toISOString(), users: [], mayDelete: true, mayKeep: true, ...more });
const group = (id: string, top: Layer[], rest: LayerGroup["rest"] = []): LayerGroup => ({ id, name: id, mayDelete: true, top, rest, layers: top.length + rest.reduce((n, r) => n + r.layers, 0), bytes: [...top, ...rest].reduce((n, r) => n + r.bytes, 0) });
const overlap = (a: { x: number; y: number; w: number; h: number }, b: typeof a) => Math.min(a.x + a.w, b.x + b.w) - Math.max(a.x, b.x) > 0.01 && Math.min(a.y + a.h, b.y + b.h) - Math.max(a.y, b.y) > 0.01;

describe("tiles", () => {
  test("areas follow the sizes, fill the box and do not overlap", () => {
    const sizes = [60, 60, 40, 30, 20, 20, 10, 1];
    const rs = squarify(sizes, { x: 5, y: 7, w: 600, h: 400 });
    const total = sizes.reduce((a, b) => a + b, 0);
    rs.forEach((r, i) => expect(r.w * r.h).toBeCloseTo((sizes[i]! / total) * 600 * 400, 3));
    rs.forEach((a, i) => rs.slice(i + 1).forEach((b) => expect(overlap(a, b)).toBe(false)));
    expect(Math.min(...rs.map((r) => r.x))).toBe(5);
    expect(Math.max(...rs.map((r) => r.x + r.w))).toBeCloseTo(605, 5);
  });
  test("no size and no room give no area, and never NaN", () => {
    expect(squarify([], { x: 0, y: 0, w: 10, h: 10 })).toEqual([]);
    expect(squarify([0, 0], { x: 0, y: 0, w: 10, h: 10 }).every((r) => r.w === 0)).toBe(true);
    expect(squarify([3, 2], { x: 0, y: 0, w: 0, h: 10 }).every((r) => r.w === 0)).toBe(true);
  });
  test("small layers are added up, and nothing is lost", () => {
    const g = group("p", [layer("big", 900), ...Array.from({ length: 60 }, (_, i) => layer(`s${i}`, 2))], [{ bytes: 50, layers: 7, usedAt: "" }]);
    const [t] = layoutMap([g], 500, 300, 26);
    expect(t!.tiles.reduce((n, x) => n + x.bytes, 0)).toBe(g.bytes);
    expect(t!.tiles.reduce((n, x) => n + x.layers, 0)).toBe(g.layers);
    expect(t!.tiles.filter((x) => x.layer).every((x) => Math.min(x.w, x.h) > 20)).toBe(true);
    expect(t!.tiles.some((x) => !x.layer && x.layers > 7)).toBe(true);
  });
  test("a tiny project keeps a box that can be clicked, an empty one has none", () => {
    const boxes = layoutMap([group("huge", [layer("a", 1e12)]), group("tiny", [layer("b", 10)]), group("none", [])], 1000, 600, 26);
    expect(boxes.map((b) => b.group.id)).toEqual(["huge", "tiny"]);
    expect(boxes[1]!.w * boxes[1]!.h).toBeGreaterThan(3000);
  });
  test("pulled images are a group of their own, by their short names", () => {
    const image = (ref: string, sizeBytes: number, namespace?: string) => ({ ref, digest: "", sizeBytes, inUse: false, namespace });
    const g = imageGroup({ images: [image("docker.io/library/postgres:17", 90), image("docker.io/grafana/grafana:12", 30), image("ghcr.io/acme/web:main", 20), image("ghcr.io/acme/web:main", 10, "sandboxes")], totalBytes: 150, inUseBytes: 0, unusedBytes: 150, unused: 4 });
    const [t] = layoutMap([g], 900, 600, 26);
    expect(t!.tiles.map((x) => x.layer!.label)).toEqual(["postgres:17", "grafana/grafana:12", "ghcr.io/acme/web:main", "ghcr.io/acme/web:main"]);
    expect(new Set(t!.tiles.map((x) => x.key)).size).toBe(4);
  });
  test("240 large layers are laid out within a frame or two", () => {
    const gs = Array.from({ length: 12 }, (_, g) => group(`p${g}`, Array.from({ length: 20 }, (_, i) => layer(`${g}-${i}`, 1000 - i * 40)), [{ bytes: 5000, layers: 1600, usedAt: "" }]));
    const t = performance.now();
    layoutMap(gs, 1200, 700, 26);
    expect(performance.now() - t).toBeLessThan(100);
  });
  test("arrows go to the tile in that direction, and stay at the edge", () => {
    const r = (key: string, x: number, y: number) => ({ key, x, y, w: 10, h: 10 });
    const all = [r("a", 0, 0), r("b", 12, 0), r("c", 0, 12), r("d", 12, 12)];
    expect(nextTile(all, "a", "ArrowRight")).toBe("b");
    expect(nextTile(all, "a", "ArrowDown")).toBe("c");
    expect(nextTile(all, "d", "ArrowUp")).toBe("b");
    expect(nextTile(all, "a", "ArrowLeft")).toBeUndefined();
    expect(nextTile(all, "gone", "ArrowLeft")).toBe("a");
  });
});

describe("the time line", () => {
  test("days and places are each other's inverse", () => {
    for (const d of [0, 1, 7, 30, 60]) expect(xDays(timeX(d * 24, 60), 60)).toBe(d);
    expect(timeX(1e6, 60)).toBe(1);
    expect(xDays(-1, 60)).toBe(0);
  });
  test("ticks do not touch", () => {
    for (const w of [260, 700, 1400]) {
      const t = ticks(60, w);
      expect(t[0]!.label).toBe("now");
      t.slice(1).forEach((x, i) => expect((x.x - t[i]!.x) * w).toBeGreaterThanOrEqual(62));
    }
  });
  test("bubbles stay inside and apart, and all bytes are in one", () => {
    const g = group("p", Array.from({ length: 70 }, (_, i) => layer(`l${i}`, (i % 9) * 30 + 5, i % 5)), [{ bytes: 40, layers: 9, usedAt: new Date(now - 30 * H).toISOString() }]);
    const bs = swarm(g, now, 60, 600, 70, bubbleUnit({ groups: [g] }, 70));
    expect(bs.reduce((n, b) => n + b.bytes, 0)).toBe(g.bytes);
    expect(bs.reduce((n, b) => n + b.layers, 0)).toBe(g.layers);
    bs.forEach((a, i) => {
      expect(a.x - a.r).toBeGreaterThanOrEqual(-0.01);
      expect(a.y + a.r).toBeLessThanOrEqual(70.01);
      bs.slice(i + 1).forEach((b) => expect(Math.hypot(a.x - b.x, a.y - b.y)).toBeGreaterThanOrEqual(a.r + b.r));
    });
  });
  test("the estimate leaves pinned and busy layers, kinds with their own time, and others' projects", () => {
    const m = { admin: false, groups: [group("p", [layer("old", 10, 800), layer("pinned", 20, 800, { never: true }), layer("busy", 40, 800, { busy: true }), layer("folder", 80, 800, { kind: "folder" }), layer("new", 160, 2)]), group("other", [], [{ bytes: 999, layers: 3, usedAt: new Date(now - 900 * H).toISOString() }])] } as LayerMap;
    expect(estimate(m, 720, { folder: -1 }, now)).toEqual({ bytes: 10, layers: 1 });
    expect(estimate(m, 720, { folder: 24 }, now)).toEqual({ bytes: 90, layers: 2 });
    expect(estimate({ ...m, admin: true }, 720, {}, now).layers).toBe(5);
  });
});

describe("tanks", () => {
  test("a drag lets go at a round size, and at the top at no limit", () => {
    expect(niceSize(3 * GIB)).toBe(5 * GIB);
    expect(tankScale(7 * GIB, 0)).toBe(10 * GIB);
    expect(tankLimit(0.52, 10 * GIB)).toBe(5 * GIB);
    expect(tankLimit(0, 10 * GIB)).toBe(GIB / 2);
    expect(tankLimit(0.99, 10 * GIB)).toBe(0);
  });
});

describe("words", () => {
  const name = (p: string, s?: string) => (s ? "api" : p === "p1" ? "acme" : "a deleted project");
  test.each<[Rule, string]>([
    [{ id: "a", kind: "deps", hours: 1440 }, "Keep dependencies for 60 days after the last use"],
    [{ id: "b", previews: true, hours: 48 }, "Keep every layer of preview branches for 2 days after the last use"],
    [{ id: "c", kind: "folder", maxBytes: 20 * GIB, perProject: true }, "Keep build folders up to 20gb per project"],
    [{ id: "d", never: true, project: "p1", service: "s1", step: "bun install" }, "Never delete “bun install” of api"],
    [{ id: "e", project: "gone", hours: 1, maxBytes: GIB }, "Keep every layer of a deleted project for 1 hour after the last use, up to 1.0gb"],
  ])("a rule reads as a sentence: %j", (r, want) => expect(ruleText(r, name)).toBe(want));
  test("when a layer goes", () => {
    const at = (h: number) => ({ goesAt: new Date(now + h * H).toISOString() });
    expect(goesText({ never: true }, now)).toBe("Never");
    expect(goesText({ busy: true, never: true }, now)).toBe("A build uses it");
    expect(goesText({}, now)).toBe("When space is needed");
    expect(goesText(at(-1), now)).toBe("At the next clean-up");
    expect(goesText(at(0.4), now)).toBe("Within the hour");
    expect(goesText(at(5), now)).toBe("In 5 hours");
    expect(goesText(at(14 * 24 - 3), now)).toBe("In 14 days");
  });
  test("who uses it, with previews counted and hidden projects only hinted at", () => {
    const u = (service: string, preview = false, environmentId = "e") => ({ service, preview, environmentId, project: "p", projectId: "p", serviceId: service, usedAt: "" });
    expect(usersText({ users: [] })).toBe("Not known");
    expect(usersText({ users: [u("web"), u("web"), u("web", true, "a"), u("web", true, "b")] })).toBe("web, 2 previews");
    expect(usersText({ users: [u("a"), u("b"), u("c"), u("d")], others: true })).toBe("a, b, c, 1 more, projects you can't see");
  });
  test("settings with times and sizes forgive what cannot be read", () => {
    expect(parseTimes("7d, 12h,x,1d,,0d,24h")).toEqual([12, 24, 168]);
    expect(parseSizes("5, 1,x,-2")).toEqual([GIB, 5 * GIB]);
    expect([1, 5, 24, 36, 48, 1440].map(hoursText)).toEqual(["1 hour", "5 hours", "1 day", "36 hours", "2 days", "60 days"]);
  });
  test("labels break at words, and bubbles only say what fits", () => {
    expect(tight("apt-get install --yes a/b")).toBe("apt-get install \u2011\u2011yes a/\u200bb");
    expect(bubbleText("bun install --production", 30)).toEqual(["bun", "install"]);
    expect(bubbleText("bun install --production", 18)).toEqual(["bun"]);
    expect(bubbleText(".next/cache", 40)).toEqual([".next/", "cache"]);
    expect(bubbleText("node:24-slim", 20)).toEqual([]);
  });
});

describe("rules", () => {
  test("moving keeps every rule", () => {
    expect(move(["a", "b", "c"], 2, 0)).toEqual(["c", "a", "b"]);
    expect(move(["a", "b"], 5, 0)).toEqual(["a", "b"]);
    expect(move(["a", "b"], 0, 9)).toEqual(["b", "a"]);
  });
  test("a daily clean-up replaces the last one's rules, and stands before what would hide them", () => {
    const kinds: Partial<Record<Kind, number>> = { folder: -1, app: 0 };
    const mine: Rule[] = [{ id: "pin", project: "p", service: "s", step: "x", never: true }, { id: "deps", kind: "deps", hours: 5 }];
    const daily: Rule[] = [{ id: "daily-folder", kind: "folder", never: true }, { id: "daily-app", kind: "app", hours: 1 }];
    const once = dailyRules(mine, kinds);
    expect(once).toEqual([mine[0], ...daily, mine[1]]);
    expect(dailyRules(once, kinds)).toEqual(once);
    expect(dailyRules(once, {})).toEqual(mine); // no kind has a time of its own any more
  });
  test("a rule is never reached when one above it fits as much", () => {
    const rules: Rule[] = [{ id: "pin", project: "p", service: "s", step: "x", never: true }, { id: "a", kind: "deps", hours: 5 }, { id: "b", kind: "deps", project: "p", hours: 9 }, { id: "c", project: "p", hours: 9 }, { id: "d", project: "p", service: "s", step: "x", hours: 1 }];
    expect(rules.map((_, i) => covered(rules, i))).toEqual([false, false, true, false, true]);
    expect(covered([rules[0]!, { id: "e", project: "p", service: "s", step: "x", hours: 1 }], 1)).toBe(false); // the pin holds one layer only
  });
  test("a draft keeps what was changed in it, and takes the rest as others saved it", () => {
    const r = (id: string, hours: number): Rule => ({ id, hours });
    const from: RulesDraft = { rules: [r("a", 1), r("b", 2), r("c", 3)], limits: { deps: 1, app: 1 }, maxAgeMs: 5, maxBytes: 0, imagesMaxBytes: 0 };
    // Here: b changed, c deleted, d new, a limit for deps and none for app.
    const draft: RulesDraft = { rules: [r("d", 4), r("a", 1), r("b", 20)], limits: { deps: 9 }, maxAgeMs: 5, maxBytes: 7, imagesMaxBytes: 0 };
    expect(rebase(from, draft, structuredClone(from))).toEqual(draft);
    // Elsewhere: a pin was added, a and b deleted, a limit for base, another age.
    const now: RulesDraft = { rules: [r("pin", 8), r("c", 3)], limits: { deps: 1, app: 1, base: 3 }, maxAgeMs: 6, maxBytes: 0, imagesMaxBytes: 0 };
    expect(rebase(from, draft, now)).toEqual({ rules: [r("pin", 8), r("d", 4), r("b", 20)], limits: { deps: 9, base: 3 }, maxAgeMs: 6, maxBytes: 7, imagesMaxBytes: 0 });
    // Nothing of the rules changed here: they are as they were saved, in their order.
    expect(rebase(from, { ...from, maxBytes: 7 }, now)).toEqual({ ...now, maxBytes: 7 });
  });
});

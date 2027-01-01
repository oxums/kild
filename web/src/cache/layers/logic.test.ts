import { describe, expect, test } from "vitest";
import { dailyRules, estimate, H, rebase } from "./logic";
import type { Kind, Layer, LayerGroup, LayerMap, Rule, RulesDraft } from "./types";

const now = Date.parse("2026-12-28T12:00:00Z");
const layer = (id: string, bytes: number, hours = 1, more: Partial<Layer> = {}): Layer => ({ id, cache: "server:shared", kind: "deps", label: id, step: id, command: id, bytes, createdAt: new Date(now).toISOString(), usedAt: new Date(now - hours * H).toISOString(), users: [], mayDelete: true, mayKeep: true, ...more });
const group = (id: string, top: Layer[], rest: LayerGroup["rest"] = []): LayerGroup => ({ id, name: id, mayDelete: true, top, rest, layers: top.length + rest.reduce((n, r) => n + r.layers, 0), bytes: [...top, ...rest].reduce((n, r) => n + r.bytes, 0) });

describe("the time line", () => {
  test("the estimate leaves pinned and busy layers, kinds with their own time, and others' projects", () => {
    const m = { admin: false, groups: [group("p", [layer("old", 10, 800), layer("pinned", 20, 800, { never: true }), layer("busy", 40, 800, { busy: true }), layer("folder", 80, 800, { kind: "folder" }), layer("new", 160, 2)]), group("other", [], [{ bytes: 999, layers: 3, usedAt: new Date(now - 900 * H).toISOString() }])] } as LayerMap;
    expect(estimate(m, 720, { folder: -1 }, now)).toEqual({ bytes: 10, layers: 1 });
    expect(estimate(m, 720, { folder: 24 }, now)).toEqual({ bytes: 90, layers: 2 });
    expect(estimate({ ...m, admin: true }, 720, {}, now).layers).toBe(5);
  });
});

describe("rules", () => {
  test("a daily clean-up replaces the last one's rules, and stands before what would hide them", () => {
    const kinds: Partial<Record<Kind, number>> = { folder: -1, app: 0 };
    const mine: Rule[] = [{ id: "pin", project: "p", service: "s", step: "x", never: true }, { id: "deps", kind: "deps", hours: 5 }];
    const daily: Rule[] = [{ id: "daily-folder", kind: "folder", never: true }, { id: "daily-app", kind: "app", hours: 1 }];
    const once = dailyRules(mine, kinds);
    expect(once).toEqual([mine[0], ...daily, mine[1]]);
    expect(dailyRules(once, kinds)).toEqual(once);
    expect(dailyRules(once, {})).toEqual(mine); // no kind has a time of its own any more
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

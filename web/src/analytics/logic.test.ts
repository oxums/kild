import { describe, expect, it } from "vitest";
import { addRule, change, chartData, configKey, excludeRule, expand6, explorerQuery, guess, isPrefix, networkOf, percent, presetIds, removeRule, ruleProblem, togglePreset, updatePresets } from "./logic";

describe("change", () => {
  it("is relative, and null without a before", () => {
    expect(change(150, 100)).toBe(0.5);
    expect(change(50, 100)).toBe(-0.5);
    expect(change(10, 0)).toBeNull();
  });
});

describe("percent", () => {
  it("keeps tiny shares visible", () => {
    expect(percent(0)).toBe("0.0%");
    expect(percent(0.0004)).toBe("<0.1%");
    expect(percent(0.042)).toBe("4.2%");
    expect(percent(0.5)).toBe("50%");
  });
});

describe("chartData", () => {
  const pts = [
    { t: "2026-12-20T10:00:00Z", visitors: 3, requests: 10, filtered: 4 },
    { t: "2026-12-20T11:00:00Z", visitors: 5, requests: 12, filtered: 0 },
  ];
  it("adds the filtered column only when asked", () => {
    expect(chartData(pts, false)).toHaveLength(3);
    const d = chartData(pts, true);
    expect(d).toHaveLength(4);
    expect(d[0]).toEqual([Date.parse(pts[0]!.t), Date.parse(pts[1]!.t)]);
    expect(d[3]).toEqual([4, 0]);
  });
  it("handles no points", () => expect(chartData(null, false)).toEqual([[], [], []]));
});

describe("guess (mirrors core/analytics.Guess)", () => {
  it.each([
    ["203.0.113.9", { kind: "ip", value: "203.0.113.9" }],
    ["2001:db8::1", { kind: "ip", value: "2001:db8::1" }],
    ["10.0.0.0/8", { kind: "cidr", value: "10.0.0.0/8" }],
    ["2001:db8::/32", { kind: "cidr", value: "2001:db8::/32" }],
    ["AS15169", { kind: "asn", value: "15169" }],
    ["/bot\\d+/", { kind: "ua-regex", value: "bot\\d+" }],
    ["  Googlebot ", { kind: "ua", value: "Googlebot" }],
    ["Mozilla/5.0", { kind: "ua", value: "Mozilla/5.0" }],
  ])("%s", (v, want) => expect(guess(v)).toEqual(want));
});

describe("addresses", () => {
  it("expands IPv6", () => {
    expect(expand6("::1")).toEqual([0, 0, 0, 0, 0, 0, 0, 1]);
    expect(expand6("::ffff:192.0.2.1")).toEqual([0, 0, 0, 0, 0, 0xffff, 0xc000, 0x0201]);
    expect(expand6("1:2:3:4:5:6:7:8:9")).toBeNull();
    expect(expand6("fe80::1%eth0")).toBeNull();
    expect(expand6("1::2::3")).toBeNull();
  });
  it("finds the network of an address", () => {
    expect(networkOf("203.0.113.9")).toBe("203.0.113.0/24");
    expect(networkOf("2001:db8:aa:bb:1:2:3:4")).toBe("2001:db8:aa:bb::/64");
    expect(networkOf("nope")).toBeNull();
  });
  it("checks prefixes", () => {
    expect(isPrefix("10.0.0.0/33")).toBe(false);
    expect(isPrefix("10.0.0.0/8/1")).toBe(false);
    expect(isPrefix("::/0")).toBe(true);
  });
});

describe("rules", () => {
  it("adds without duplicates, case-blind", () => {
    const l = addRule(null, { kind: "ua", value: "Googlebot" });
    expect(addRule(l, { kind: "ua", value: "googlebot" })).toBe(l);
    expect(addRule(l, { kind: "ip", value: "1.2.3.4" })).toHaveLength(2);
    expect(removeRule(l, { kind: "ua", value: "GOOGLEBOT" })).toEqual([]);
  });
  it("names what is wrong", () => {
    expect(ruleProblem({ kind: "ip", value: "1.2.3" }, 512)).toMatch(/Not an IP/);
    expect(ruleProblem({ kind: "cidr", value: "1.2.3.4" }, 512)).toMatch(/Not a range/);
    expect(ruleProblem({ kind: "asn", value: "AS1" }, 512)).toMatch(/number only/);
    expect(ruleProblem({ kind: "ua-regex", value: "(" }, 512)).toMatch(/pattern/);
    expect(ruleProblem({ kind: "ua", value: "x".repeat(9) }, 8)).toMatch(/max_rule_bytes/);
    expect(ruleProblem({ kind: "ua", value: " " }, 8)).toMatch(/Empty/);
    expect(ruleProblem({ kind: "ua", value: "bot" }, 8)).toBeNull();
  });
  it("excludes user agents by contains (the table holds cut values)", () => {
    expect(excludeRule("ua", "curl/8.4.0")).toEqual({ kind: "ua", value: "curl/8.4.0" });
    expect(excludeRule("ua", "(none)")).toBeNull();
    expect(excludeRule("path", "/")).toBeNull();
  });
});

describe("presets", () => {
  const versions = { "search-engines": "3", "ai-crawlers": "5", feeds: "1" };
  it("copies the defaults on first edit, pinned at today's versions", () => {
    const c = togglePreset({}, ["search-engines", "ai-crawlers"], versions, "feeds", true);
    expect(c.presets).toEqual([
      { id: "search-engines", version: "3" },
      { id: "ai-crawlers", version: "5" },
      { id: "feeds", version: "1" },
    ]);
    expect(presetIds(togglePreset(c, null, versions, "ai-crawlers", false), null)).toEqual(["search-engines", "feeds"]);
  });
  it("follows the defaults while the service has no list", () => {
    expect(presetIds({}, ["kild"])).toEqual(["kild"]);
    expect(presetIds({ presets: [] }, ["kild"])).toEqual([]);
  });
  it("moves to today's versions", () => {
    expect(updatePresets({ presets: [{ id: "ai-crawlers", version: "4" }] }, versions).presets).toEqual([{ id: "ai-crawlers", version: "5" }]);
  });
  it("compares configs canonically", () => {
    expect(configKey({})).toBe(configKey({ count: "all-except-excluded", exclude: [] }));
    expect(configKey({})).not.toBe(configKey({ presets: [] }));
  });
});

describe("explorerQuery", () => {
  it("builds one filter per dimension, quoted", () => {
    expect(explorerQuery("svc", "path", '/a"b')).toBe('http{service=svc path="/a\\"b"} rollup count | rate');
    expect(explorerQuery("svc", "path", "/files/*")).toContain('path="/files/\\*"}');
    expect(explorerQuery("svc", "status", "503")).toBe("http{service=svc http_status=503} rollup count | rate");
    expect(explorerQuery("svc", "country", "(unknown)")).toBe('http{service=svc country=""} rollup count | rate');
    expect(explorerQuery("svc", "referrer", "(direct)")).toBe('http{service=svc referer=""} rollup count | rate');
    expect(explorerQuery("svc", "referrer", "news.ycombinator.com")).toContain("referer=~");
    expect(explorerQuery("svc", "path", "(other)")).toBeNull();
  });
});

import { describe, expect, it } from "vitest";
import { countHits, effectiveWaf, parseIds, parseWafLine, pathLabel, scopePath } from "./waf";

describe("parseWafLine", () => {
  it("reads blocked and detect-only lines", () => {
    expect(parseWafLine("GET shop.example.com/search?q=1 403 2ms 0 B waf:942100,942190")).toEqual({ method: "GET", host: "shop.example.com", path: "/search", status: 403, detect: false, ids: [942100, 942190] });
    expect(parseWafLine("POST a.example.com/api/x 200 14ms 1.2 kB waf-detect:941100")).toMatchObject({ detect: true, ids: [941100], path: "/api/x", status: 200 });
  });
  it("ignores other lines, engine errors and other gate answers", () => {
    expect(parseWafLine("GET a.example.com/ 200 2ms 0 B")).toBeNull();
    expect(parseWafLine("GET a.example.com/ 503 2ms 0 B waf-error")).toBeNull();
    expect(parseWafLine("app log: waf:942100")).toBeNull();
  });
});

describe("scopePath", () => {
  it("offers the path, its folder and everywhere", () => {
    expect(scopePath("/api/orders/7", "path")).toBe("/api/orders/7");
    expect(scopePath("/api/orders/7", "prefix")).toBe("/api/orders/*");
    expect(scopePath("/api/", "prefix")).toBe("/api/*");
    expect(scopePath("/search", "prefix")).toBe("");
    expect(scopePath("/search", "all")).toBe("");
    expect(pathLabel("")).toBe("every path");
    expect(pathLabel("/a")).toBe("/a");
  });
});

describe("countHits", () => {
  it("counts blocked, would-have-blocked and rules", () => {
    const c = countHits(["GET h/a 403 1ms 0 B waf:942100", "GET h/b 200 1ms 0 B waf-detect:942100,941100", "GET h/c 200 1ms 0 B"]);
    expect(c).toEqual({
      blocked: 1,
      detected: 1,
      rules: [
        { id: 942100, n: 2, path: "/b", detect: true },
        { id: 941100, n: 1, path: "/b", detect: true },
      ],
    });
  });
});

describe("parseIds", () => {
  it("splits ids and names the bad words", () => {
    expect(parseIds("942100, 942100 941100")).toEqual({ ids: [942100, 941100], bad: [] });
    expect(parseIds("942100 sqli 12")).toEqual({ ids: [942100], bad: ["sqli", "12"] });
  });
});

describe("effectiveWaf", () => {
  const inherited = { mode: "detect" as const, paranoia: 1, threshold: 5, inspectBytes: 0, onOversize: "pass", onError: "pass" };
  it("takes the service's own fields, then the settings; the flag wins", () => {
    expect(effectiveWaf({ flag: true, inherited, inheritedOn: true })).toEqual({ on: true, mode: "detect", paranoia: 1, threshold: 5 });
    expect(effectiveWaf({ flag: true, inherited, inheritedOn: true }, { enabled: false, mode: "block", paranoia: 3 })).toEqual({ on: false, mode: "block", paranoia: 3, threshold: 5 });
    expect(effectiveWaf({ flag: true, inherited, inheritedOn: false }, { mode: "", paranoia: 0, enabled: true }).mode).toBe("detect");
    expect(effectiveWaf({ flag: false, inherited, inheritedOn: true }, { enabled: true }).on).toBe(false);
  });
});

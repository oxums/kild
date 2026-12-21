import { describe, expect, it } from "vitest";
import type { StaticDeploy, StaticFile } from "./api";
import { mockPreviewUrl } from "@/mock/static";
import { fileUrl, filesLabel, filterFiles, mergeStates, originLabel, previewBlock, proxyErrors, proxyPathError, rollbackBlock, ruleRows, share, suggestRoot, typeLabel, warningsByLine } from "./logic";

const dep = (o: Partial<StaticDeploy> = {}): StaticDeploy => ({
  deploymentId: "dep_1",
  state: "active",
  title: "Upload",
  createdAt: "2026-12-01T00:00:00Z",
  live: false,
  kept: true,
  canRollback: true,
  files: 3,
  bytes: 100,
  ...o,
});

describe("previewBlock", () => {
  const site = { keep: 20 };
  it("offers a deployment with a preview address, live or not", () => {
    expect(previewBlock(dep({ previewUrl: "https://a--b.kild.localhost" }), site)).toBe(false);
    expect(previewBlock(dep({ previewUrl: "https://a--b.kild.localhost", live: true, kept: false }), site)).toBe(false);
  });
  it("says why not: previews off first, then what the deployment lacks", () => {
    expect(previewBlock(dep(), { keep: 20, previewsOff: "Deployment previews are off (static.previews.enabled)." })).toMatch(/static\.previews\.enabled/);
    expect(previewBlock(dep({ state: "building" }), site)).toMatch(/once its files are stored/);
    expect(previewBlock(dep({ state: "failed" }), site)).toMatch(/no files/);
    expect(previewBlock(dep({ kept: false }), { keep: 7 })).toMatch(/newest 7 deployments/);
    expect(previewBlock(dep(), site)).toMatch(/static\.previews\.max_age/);
  });
});

describe("mockPreviewUrl (mirrors core/static.PreviewHost)", () => {
  it("puts the deployment before the site's generated label, in one DNS label", () => {
    expect(mockPreviewUrl("dep_01jfx3k9w2c8v5n7m4q6r1t0yz", "blog-x7k2.kild.localhost", "Blog")).toBe("https://01jfx3k9w2c8v5n7m4q6r1t0yz--blog-x7k2.kild.localhost");
    expect(mockPreviewUrl("dep_01jfx3k9w2c8v5n7m4q6r1t0yz", undefined, "My Docs!")).toBe("https://01jfx3k9w2c8v5n7m4q6r1t0yz--my-docs.kild.localhost");
    const long = mockPreviewUrl("dep_01jfx3k9w2c8v5n7m4q6r1t0yz", undefined, "x".repeat(80));
    expect(new URL(long).hostname.split(".")[0]!.length).toBeLessThanOrEqual(63);
  });
});

describe("rollbackBlock", () => {
  it("offers a kept deployment that went live once", () => {
    expect(rollbackBlock(dep(), 20)).toBe(false);
  });
  it("says why not, most telling reason first", () => {
    expect(rollbackBlock(dep({ live: true }), 20)).toMatch(/live already/);
    expect(rollbackBlock(dep({ state: "building", canRollback: false }), 20)).toMatch(/on its way/);
    expect(rollbackBlock(dep({ kept: false, canRollback: false }), 7)).toMatch(/newest 7 deployments \(static\.deployments\.keep\)/);
    expect(rollbackBlock(dep({ state: "failed", canRollback: false }), 20)).toMatch(/failed/);
    expect(rollbackBlock(dep({ state: "removed", canRollback: false }), 20)).toBe("It never went live");
  });
});

describe("mergeStates", () => {
  it("takes the fresher state from the live list, and keeps the rows' identity otherwise", () => {
    const rows = [dep(), dep({ deploymentId: "dep_2", state: "building" })];
    const out = mergeStates(rows, [{ id: "dep_2", state: "active" }, { id: "dep_9", state: "failed" }]);
    expect(out[0]).toBe(rows[0]);
    expect(out[1]!.state).toBe("active");
    expect(mergeStates(rows, undefined)).toBe(rows);
  });
});

describe("labels", () => {
  it("names the origin", () => {
    expect(originLabel({ origin: "upload", commit: "abc" })).toBe("Upload");
    expect(originLabel({ origin: "build", branch: "main", commit: "3f2a1b9c0d" })).toBe("main · 3f2a1b9");
    expect(originLabel({ origin: "build" })).toBe("Build");
    expect(originLabel({ origin: "build", branch: "dev" })).toBe("dev");
    expect(originLabel({})).toBe("");
  });
  it("counts files", () => {
    expect([0, 1, 2, 1204].map(filesLabel)).toEqual(["0 files", "1 file", "2 files", "1,204 files"]);
  });
  it("shortens content types", () => {
    expect(typeLabel("text/html; charset=utf-8", "/a.html")).toBe("HTML");
    expect(typeLabel("text/javascript", "/a.js")).toBe("JS");
    expect(typeLabel("image/webp", "/a.webp")).toBe("WEBP");
    expect(typeLabel("font/ttf", "/a.ttf")).toBe("TTF");
    expect(typeLabel("application/octet-stream", "/a.glb")).toBe("GLB");
    expect(typeLabel("", "/LICENSE")).toBe("File");
  });
  it("keeps progress between 0 and 1", () => {
    expect([share(1, 4), share(5, 4), share(-1, 4), share(0, 0)]).toEqual([0.25, 1, 0, 1]);
  });
});

describe("filterFiles", () => {
  const f = (path: string, o: Partial<StaticFile> = {}): StaticFile => ({ path, size: 1, type: "", hash: path, ...o });
  const files = [f("/index.html", { gzip: true }), f("/assets/app-1a2b3c4d.js", { immutable: true, gzip: true, brotli: true }), f("/assets/logo.svg"), f("/docs/js-guide.html")];
  const paths = (q: string) => filterFiles(files, q).map((x) => x.path);
  it("matches every word, case-insensitive", () => {
    expect(paths("")).toHaveLength(4);
    expect(paths("ASSETS")).toEqual(["/assets/app-1a2b3c4d.js", "/assets/logo.svg"]);
    expect(paths("assets logo")).toEqual(["/assets/logo.svg"]);
  });
  it("matches an extension with a leading dot", () => {
    expect(paths(".js")).toEqual(["/assets/app-1a2b3c4d.js"]);
    expect(paths("js")).toEqual(["/assets/app-1a2b3c4d.js", "/docs/js-guide.html"]);
  });
  it("picks by badge", () => {
    expect(paths("is:hashed")).toEqual(["/assets/app-1a2b3c4d.js"]);
    expect(paths("is:gzip")).toEqual(["/index.html", "/assets/app-1a2b3c4d.js"]);
    expect(paths("is:br")).toEqual(["/assets/app-1a2b3c4d.js"]);
  });
});

describe("fileUrl", () => {
  it("joins the site and an escaped path", () => {
    expect(fileUrl("https://a.example/", "/b c/d#.html")).toBe("https://a.example/b%20c/d%23.html");
    expect(fileUrl("https://a.example", "x.html")).toBe("https://a.example/x.html");
    expect(fileUrl(undefined, "/x")).toBeUndefined();
  });
});

describe("rules", () => {
  const warnings = [
    { file: "_redirects", line: 2, text: "bad status" },
    { file: "/_redirects", line: 1, text: "loops" },
    { file: "_headers", line: 4, text: "unknown header" },
    { file: "_headers", text: "dot files left out" },
  ];
  it("groups warnings by file and line", () => {
    const { at, loose } = warningsByLine(warnings);
    expect(at.get("_redirects:1")![0]!.text).toBe("loops");
    expect(loose.map((w) => w.text)).toEqual(["dot files left out"]);
  });
  it("puts rules and dropped lines in line order with their warnings", () => {
    const rows = ruleRows("_redirects", [{ line: 3, from: "/b", to: "/c", status: 301 }, { line: 1, from: "/a", to: "/a", status: 301 }], [], warnings);
    expect(rows.map((r) => [r.kind, r.line, r.warnings.length])).toEqual([
      ["redirect", 1, 1],
      ["bad", 2, 1],
      ["redirect", 3, 0],
    ]);
    const h = ruleRows("_headers", [], [{ line: 1, path: "/*", set: [["X-A", "1"]] }], warnings);
    expect(h.map((r) => [r.kind, r.line])).toEqual([
      ["header", 1],
      ["bad", 4],
    ]);
  });
});

describe("proxy rows", () => {
  it("checks a path like the server", () => {
    expect(proxyPathError("/api/*")).toBe("");
    expect(proxyPathError("/api")).toBe("");
    expect(proxyPathError("")).toMatch(/Write a path/);
    expect(proxyPathError("api/*")).toMatch(/Start the path with \//);
    expect(proxyPathError("/a/*/b")).toMatch(/only at the end/);
    expect(proxyPathError("/a b")).toMatch(/no spaces/);
    expect(proxyPathError("/a?x")).toMatch(/no spaces/);
  });
  it("flags duplicates, missing and unknown services by row", () => {
    const errs = proxyErrors(
      [
        { path: "/api/*", service: "svc_1" },
        { path: " /api/* ", service: "svc_1" },
        { path: "/auth/*", service: "" },
        { path: "/old/*", service: "svc_gone" },
      ],
      new Set(["svc_1"]),
    );
    expect(errs[0]).toBeUndefined();
    expect(errs[1]!.path).toBe("Row 1 already sends /api/*");
    expect(errs[2]!.service).toMatch(/Pick the service/);
    expect(errs[3]!.service).toMatch(/any more/);
    expect(proxyErrors([{ path: "/x", service: "svc_9" }], undefined)).toEqual({});
  });
});

describe("suggestRoot", () => {
  it("points at the usual build folder when the root has no index.html", () => {
    expect(suggestRoot(["index.html", "dist/index.html"])).toBeNull();
    expect(suggestRoot(["package.json", "dist/index.html", "public/index.html"])).toBe("dist");
    expect(suggestRoot(["package.json", "out/index.html"])).toBe("out");
    expect(suggestRoot(["a.css"])).toBeNull();
  });
});

import { afterEach, describe, expect, it, vi } from "vitest";
import type { Resource } from "@/api/types";
import { crumbBefore, crumbKind, crumbText, isMapFile, langOf, mapNotes, mapPath, openFrames, pageOrigin, parseDsn, postTest, SDK_LANGS, sdkSnippet, testEnvelope, visitorOf } from "./sdk";
import type { IssueFrame, IssueTrace } from "./types";

const DSN = "https://4f1c@kild.example.com/1482003915";
const frame = (p: Partial<IssueFrame>): IssueFrame => ({ app: true, text: "at f", ...p });
const trace = (...frames: IssueFrame[][]): IssueTrace => ({ cause: frames.length - 1, language: "javascript", exceptions: frames.map((f) => ({ type: "Error", frames: f })) });

describe("setting up an SDK", () => {
  const res = (p: Partial<Resource>) => ({ kind: "service", icon: { kind: "lucide", value: "Box" }, ...p }) as Resource;
  it("shows the language of the service first", () => {
    expect(langOf(res({ kind: "static" }), "python")).toBe("browser");
    expect(langOf(res({}), "go")).toBe("go");
    expect(langOf(res({ source: { image: "docker.io/library/python:3.13-slim" } }))).toBe("python");
    expect(langOf(res({ source: { image: "ghcr.io/acme/mongo-tools" } }))).toBe("node"); // "go" is not a word in it
    expect(langOf(res({ source: { image: "golang:1.26" } }))).toBe("go");
    expect(langOf(res({ icon: { kind: "svgl", value: "laravel" } as Resource["icon"] }))).toBe("php");
    expect(langOf(res({}), "dotnet")).toBe("node");
    expect(langOf(undefined)).toBe("node");
  });
  it("puts the DSN into the code of pages only", () => {
    for (const { value } of SDK_LANGS) {
      expect(sdkSnippet(value, DSN).includes(DSN), value).toBe(value === "browser");
      expect(/SENTRY_DSN/.test(sdkSnippet(value, DSN)), value).toBe(value !== "browser");
    }
  });
});

describe("the test error", () => {
  afterEach(() => vi.unstubAllGlobals());
  it("goes where an SDK would send it", () => {
    expect(parseDsn(DSN)).toEqual({ url: "https://kild.example.com/api/1482003915/envelope/?sentry_key=4f1c", origin: "https://kild.example.com" });
    expect(parseDsn("http://k@10.0.0.2:3000/kild/7").url).toBe("http://10.0.0.2:3000/kild/api/7/envelope/?sentry_key=k");
  });
  it("is an envelope with one event", () => {
    const [head, item, event] = testEnvelope(DSN, new Date("2026-12-29T10:00:00Z"), "https://kild.example.com", "Firefox/145.0").split("\n").map((l) => (l ? (JSON.parse(l) as Record<string, unknown>) : {}));
    expect(head).toMatchObject({ dsn: DSN, sent_at: "2026-12-29T10:00:00.000Z" });
    expect(item).toEqual({ type: "event" });
    expect(event!.event_id).toBe(head!.event_id);
    expect(event!.event_id).toMatch(/^[0-9a-f]{32}$/);
  });
  it("sends no cookies, and says what is wrong when it cannot send", async () => {
    const fetch = vi.fn(async () => new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetch);
    await postTest(DSN, 5000);
    expect(fetch).toHaveBeenCalledWith(parseDsn(DSN).url, expect.objectContaining({ method: "POST", credentials: "omit" }));
    vi.stubGlobal("fetch", async () => Promise.reject(new TypeError("Failed to fetch")));
    await expect(postTest(DSN, 5000)).rejects.toMatchObject({ message: "Your browser could not send to https://kild.example.com", code: "not_reached" });
    vi.stubGlobal("fetch", async () => Response.json({ title: "Wrong key", detail: "Copy it again.", code: "wrong_key" }, { status: 403 }));
    await expect(postTest(DSN, 5000)).rejects.toMatchObject({ status: 403, message: "Wrong key", detail: "Copy it again.", code: "wrong_key" });
    vi.stubGlobal("fetch", async () => new Response("<html>", { status: 502 }));
    await expect(postTest(DSN, 5000)).rejects.toMatchObject({ status: 502, detail: "It answered 502." });
  });
});

describe("the address of a page", () => {
  it("is what a browser calls its origin", () => {
    for (const [typed, is] of Object.entries({
      "shop.example.com": "https://shop.example.com",
      " HTTPS://Shop.Example.com:443/a?b#c ": "https://shop.example.com",
      "http://localhost:5173/": "http://localhost:5173",
      "bücher.example": "https://xn--bcher-kva.example",
      "https://*.example.com": "https://*.example.com", // the server says why not
      "ftp://example.com": "ftp://example.com",
      "two words": "two words",
    }))
      expect(pageOrigin(typed), typed).toBe(is);
  });
});

describe("a missing source map", () => {
  it("is said once for each reason, what can be fixed first", () => {
    const t = trace([frame({ file: "https://cdn.example.net/x/lib.js?v=3", noMap: "elsewhere" }), frame({ file: "https://shop.example.com/a/index-1.js", noMap: "none" }), frame({ file: "https://shop.example.com/a/index-1.js", noMap: "none" })]);
    expect(mapNotes(t, true).map((n) => n.title)).toEqual(["No source map for index-1.js.", "No source map for lib.js."]);
  });
  it("counts the scripts when there are several", () => {
    expect(mapNotes(trace([frame({ file: "/a.js", noMap: "missing" }), frame({ file: "/b.js", noMap: "missing" })]), true)[0]!.title).toBe("No source map for 2 scripts.");
  });
  it("is nothing to say about a server, whose scripts are the original", () => {
    expect(mapNotes(trace([frame({ file: "/app/server.js", noMap: "none" })]), false)).toEqual([]);
    expect(mapNotes(trace([frame({ file: "/app/dist/server.js", noMap: "broken" })]), false)).toHaveLength(1);
    expect(mapNotes(undefined, true)).toEqual([]);
  });
});

describe("code in a stack trace", () => {
  it("is open for the first lines of the app, the cause's before the others'", () => {
    const code = { code: ["a"], codeLine: 1 };
    const t = trace([frame(code), frame(code)], [frame({ ...code, app: false }), frame({}), frame(code), frame(code)]);
    expect([...openFrames(t, 3)]).toEqual(["1:2", "1:3", "0:0"]);
    expect(openFrames(t, 0).size).toBe(0);
    expect(openFrames(undefined, 3).size).toBe(0);
    expect(openFrames({ ...t, cause: 9 }, 1).size).toBe(1);
  });
});

describe("what happened before", () => {
  const at = "2026-12-29T10:00:00.000Z";
  it("says how long before, unless a clock is wrong", () => {
    expect(crumbBefore({ at: "2026-12-29T09:59:59.760Z" }, at)).toBe("240 ms");
    expect(crumbBefore({ at: "2026-12-29T09:59:56.800Z" }, at)).toBe("3.2 s");
    expect(crumbBefore({ at: "2026-12-29T09:55:00Z" }, at)).toBe("5 min");
    expect(crumbBefore({ at: "2026-12-29T10:00:01Z" }, at)).toBe("");
    expect(crumbBefore({ at: "2031-01-01T00:00:00Z" }, at)).toBe("");
    expect(crumbBefore({}, at)).toBe("");
  });
  it("reads each kind", () => {
    expect(crumbText({ category: "navigation", from: "/cart", to: "/checkout" })).toBe("/cart → /checkout");
    expect(crumbText({ category: "fetch", method: "GET", url: "/api" })).toBe("GET /api");
    expect(crumbText({})).toBe("Something happened");
    expect(["ui.click", "navigation", "xhr", "console", "query", "sentry.event", "custom"].map((category) => crumbKind({ category }))).toEqual(["click", "page", "request", "log", "query", "error", "other"]);
  });
  it("names the visitor", () => {
    expect(visitorOf({ browser: "Chrome 142", os: "Windows" })).toBe("Chrome 142 on Windows");
    expect(visitorOf({ os: "Linux", country: "DE" })).toMatch(/^Linux, /);
    expect(visitorOf({ country: "not a country" })).toBe("not a country");
    expect(visitorOf({})).toBe("");
  });
});

describe("dropped source maps", () => {
  it("get the path a browser asks for", () => {
    expect(mapPath("dist", "assets/index-1.js.map")).toBe("/assets/index-1.js");
    expect(mapPath(".next", "static/chunks/1.js.map")).toBe("/_next/static/chunks/1.js");
    expect(mapPath("static", "chunks/1.js.map")).toBe("/_next/static/chunks/1.js");
    expect(mapPath("", "index-1.js.map")).toBe("/index-1.js");
    expect(["a.js.map", "a.mjs.map", "a.css.map", "a.map", "a.js"].map(isMapFile)).toEqual([true, true, false, false, false]);
  });
});

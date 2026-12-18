import { describe, expect, it } from "vitest";
import { hostUnder, INSTALL, isInternalHost, isPlainHttpHost, osGuess, probeHttps, showTrustHint, type LocalCa } from "./local-ca";

const ca: LocalCa = { available: true, certificateUrl: "/v1/ingress/local-ca.crt", internalSuffixes: [".localhost", ".internal", "test"], allInternal: false, plainHttpSuffixes: [".localhost"] };

describe("local-CA hosts (D125)", () => {
  it("matches the suffixes, ignoring case, a trailing dot and a port; the bare suffix too", () => {
    expect(isInternalHost("app-x1.kild.localhost", ca)).toBe(true);
    expect(isInternalHost("API.Kild.LOCALHOST", ca)).toBe(true);
    expect(isInternalHost("localhost", ca)).toBe(true);
    expect(isInternalHost("db.internal.", ca)).toBe(true);
    expect(isInternalHost("x.test:8443", ca)).toBe(true);
    expect(isInternalHost("notlocalhost", ca)).toBe(false);
    expect(isInternalHost("example.com", ca)).toBe(false);
    expect(isInternalHost("", ca)).toBe(false);
  });
  it("treats every host as internal when the public issuer is internal, and none when there is no CA", () => {
    expect(isInternalHost("example.com", { ...ca, allInternal: true })).toBe(true);
    expect(isInternalHost("app.kild.localhost", { ...ca, available: false })).toBe(false);
    expect(isInternalHost("app.kild.localhost", undefined)).toBe(false);
  });
  it("offers plain HTTP only under plainHttpSuffixes, never for a wildcard", () => {
    expect(isPlainHttpHost("app.kild.localhost", ca)).toBe(true);
    expect(isPlainHttpHost("db.internal", ca)).toBe(false);
    expect(isPlainHttpHost("*.kild.localhost", ca)).toBe(false);
    expect(isPlainHttpHost("app.kild.localhost", { ...ca, plainHttpSuffixes: [] })).toBe(false);
    expect(hostUnder("a.b", null)).toBe(false);
  });
});

describe("the trust probe", () => {
  it("is trusted on any answer, not on a TLS failure or a timeout", async () => {
    expect(await probeHttps("a.localhost", 1000, async () => new Response(null))).toBe(true);
    expect(await probeHttps("a.localhost", 1000, async () => Promise.reject(new TypeError("Failed to fetch")))).toBe(false);
    const hang = (_: RequestInfo | URL, init?: RequestInit) => new Promise<Response>((_r, rej) => init?.signal?.addEventListener("abort", () => rej(new DOMException("aborted", "AbortError"))));
    expect(await probeHttps("a.localhost", 10, hang as typeof fetch)).toBe(false);
  });
  it("probes https://host/ with no-cors HEAD, no cache and no cookies", async () => {
    let seen: { url: string; init?: RequestInit } | null = null;
    await probeHttps("*.App.localhost", 1000, async (url, init) => {
      seen = { url: String(url), init };
      return new Response(null);
    });
    expect(seen!.url).toBe("https://app.localhost/");
    expect(seen!.init).toMatchObject({ mode: "no-cors", method: "HEAD", cache: "no-store", credentials: "omit" });
  });
  it("shows the hint only once a probe said no", () => {
    expect(showTrustHint(true, false)).toBe(true);
    expect(showTrustHint(true, undefined)).toBe(false);
    expect(showTrustHint(true, true)).toBe(false);
    expect(showTrustHint(false, false)).toBe(false);
  });
});

describe("install commands", () => {
  it("guesses the system, Firefox and Chrome on Linux first", () => {
    expect(osGuess({ userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:133.0) Gecko/20100101 Firefox/133.0", platform: "Win32" })).toBe("firefox");
    expect(osGuess({ userAgent: "Mozilla/5.0 (Windows NT 10.0) Chrome/131.0", userAgentData: { platform: "Windows" } })).toBe("windows");
    expect(osGuess({ userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Version/18.1 Safari/605.1.15", platform: "MacIntel" })).toBe("macos");
    expect(osGuess({ userAgent: "Mozilla/5.0 (X11; Linux x86_64) Chrome/131.0", platform: "Linux x86_64" })).toBe("chrome-linux");
    expect(osGuess({ userAgent: "curl", platform: "Linux x86_64" })).toBe("debian");
    expect(osGuess({})).toBe("debian");
  });
  it("has one command per system, each naming the downloaded file or the Firefox setting", () => {
    expect(new Set(INSTALL.map((x) => x.os)).size).toBe(INSTALL.length);
    for (const x of INSTALL) expect(x.os === "firefox" ? x.command : x.command.includes("kild-local-ca.crt")).toBeTruthy();
    expect(INSTALL.find((x) => x.os === "windows")!.command).toBe("certutil -user -addstore Root kild-local-ca.crt");
  });
});

import { describe, expect, it } from "vitest";
import { curlFor, listenHint, openUrl, parseDomain, parsePort, portState, suggestions } from "./ports-logic";
import type { SandboxPort } from "./api";

const port = (n: number, extra: Partial<SandboxPort> = {}) =>
  ({ port: n, host: `${n}-sb.kild.localhost`, url: `https://${n}-sb.kild.localhost`, public: false, state: "ready", router: "n1", createdAt: "", ...extra }) as SandboxPort;

describe("ports logic", () => {
  it("derives a port's state from its sandbox", () => {
    expect(portState("running").state).toBe("ready");
    expect(portState("running", "certificate pending")).toEqual({ state: "error", message: "certificate pending" });
    expect(portState("paused").state).toBe("paused");
    expect(portState("resuming").state).toBe("provisioning");
    expect(portState("failed").state).toBe("error");
  });

  it("puts the token in a private port's links only", () => {
    expect(openUrl(port(3000), "tok")).toBe("https://3000-sb.kild.localhost/?kild_token=tok");
    expect(openUrl(port(3000, { public: true }), "tok")).toBe("https://3000-sb.kild.localhost");
    expect(curlFor(port(3000), "tok")).toBe('curl -H "X-Kild-Access-Token: tok" https://3000-sb.kild.localhost');
    expect(curlFor(port(3000, { public: true }))).toBe("curl https://3000-sb.kild.localhost");
  });

  it("checks the add form", () => {
    expect(parsePort("")).toEqual({});
    expect(parsePort(" 3000 ").port).toBe(3000);
    expect(parsePort("0").error).toBeTruthy();
    expect(parsePort("70000").error).toBeTruthy();
    expect(parsePort("3e3").error).toBeTruthy();
    expect(parseDomain("App.Example.com.").domain).toBe("app.example.com");
    expect(parseDomain("https://app.example.com").error).toMatch(/https/);
    expect(parseDomain("localhost").error).toBeTruthy();
    expect(parseDomain("-a.example.com").error).toBeTruthy();
  });

  it("suggests listening ports not exposed yet, and explains listeners", () => {
    const listening = [
      { port: 3000, loopback: false, exposed: true },
      { port: 5173, loopback: true, exposed: false },
      { port: 8080, loopback: false, exposed: false },
    ];
    expect(suggestions(listening, [port(3000)])).toEqual([
      { port: 5173, loopback: true },
      { port: 8080, loopback: false },
    ]);
    expect(listenHint(3000, listening)).toBeUndefined();
    expect(listenHint(5173, listening)).toMatch(/127\.0\.0\.1/);
    expect(listenHint(9000, listening)).toMatch(/Nothing listens/);
    expect(listenHint(9000, undefined)).toBeUndefined();
  });
});

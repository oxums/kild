import { describe, expect, it } from "vitest";
import { curlFor, openUrl } from "./ports-logic";
import type { SandboxPort } from "./api";

const port = (n: number, extra: Partial<SandboxPort> = {}) =>
  ({ port: n, host: `${n}-sb.kild.localhost`, url: `https://${n}-sb.kild.localhost`, public: false, state: "ready", router: "n1", createdAt: "", ...extra }) as SandboxPort;

describe("ports logic", () => {
  it("puts the token in a private port's links only", () => {
    expect(openUrl(port(3000), "tok")).toBe("https://3000-sb.kild.localhost/?kild_token=tok");
    expect(openUrl(port(3000, { public: true }), "tok")).toBe("https://3000-sb.kild.localhost");
    expect(curlFor(port(3000), "tok")).toBe('curl -H "X-Kild-Access-Token: tok" https://3000-sb.kild.localhost');
    expect(curlFor(port(3000, { public: true }))).toBe("curl https://3000-sb.kild.localhost");
  });
});

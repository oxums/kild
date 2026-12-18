import { expect, test } from "bun:test";
import { digest, resolveWebview, webviewPlan, type PlanInput } from "./boot";

const hex = (b: ArrayBuffer) => Buffer.from(b).toString("hex");

test("digest matches Web Crypto for SHA-256 and SHA-1, across block boundaries", async () => {
  for (const n of [0, 1, 55, 56, 63, 64, 65, 119, 120, 128, 1000]) {
    const data = new Uint8Array(n).map((_, i) => (i * 31 + 7) & 255);
    for (const alg of ["SHA-256", "sha-1", { name: "sha-256" }] as const) {
      expect(hex(await digest(alg, data))).toBe(hex(await crypto.subtle.digest(alg, data)));
    }
  }
  // VS Code hashes a TextEncoder view, which may be a window on a larger buffer.
  const big = new TextEncoder().encode('xx{"parentOrigin":"http://10.0.0.5:7780","salt":"abc"}');
  const view = big.subarray(2);
  expect(hex(await digest("sha-256", view))).toBe(hex(await crypto.subtle.digest("sha-256", view)));
  await expect(digest("SHA-512", view)).rejects.toThrow("SHA-1 and SHA-256");
});

const PRE = "/editor/vscode/k/out/vs/workbench/contrib/webview/browser/pre/";
const at = (url: string, secure: boolean, setting = ""): PlanInput => {
  const u = new URL(url);
  return { location: { protocol: u.protocol, hostname: u.hostname, host: u.host, port: u.port, origin: u.origin }, secure, setting, pre: PRE, same: "/editor/webview/k", cdn: "https://{{uuid}}.vscode-cdn.net/x" };
};

test("webviewPlan", () => {
  const same = (o: string) => ({ mode: "same", endpoint: o + "/editor/webview/k" });
  expect(webviewPlan(at("http://10.0.0.5:7780", false))).toEqual(same("http://10.0.0.5:7780"));
  expect(webviewPlan(at("http://server:7780", false))).toEqual(same("http://server:7780"));
  expect(webviewPlan(at("http://server:7780", false, "cdn"))).toEqual(same("http://server:7780"));
  expect(webviewPlan(at("http://server:7780", false, "https://{{uuid}}.w.example.com"))).toEqual(same("http://server:7780"));
  expect(webviewPlan(at("https://kild.example.com", true, "same"))).toEqual(same("https://kild.example.com"));
  expect(webviewPlan(at("https://203.0.113.9", true))).toEqual(same("https://203.0.113.9"));
  expect(webviewPlan(at("https://kild.example.com", true, "cdn"))).toEqual({ mode: "cdn", endpoint: "https://{{uuid}}.vscode-cdn.net/x" });

  const iso = (input: PlanInput, endpoint: string) => {
    const p = webviewPlan(input);
    expect(p.mode).toBe("isolated");
    expect(p.endpoint).toBe(endpoint);
    expect(p.probe).toBe(endpoint.replace("{{uuid}}", "0".repeat(52)) + "/fake.html");
    expect(p.fallback).toEqual({ ...same(input.location.origin), tried: endpoint } as never);
  };
  const pre = PRE.slice(0, -1);
  iso(at("http://localhost:7780", true), "http://{{uuid}}.localhost:7780" + pre);
  iso(at("http://127.0.0.1:7780", true), "http://{{uuid}}.localhost:7780" + pre);
  iso(at("http://[::1]:7780", true), "http://{{uuid}}.localhost:7780" + pre);
  iso(at("https://kild.example.com", true), "https://{{uuid}}.kild.example.com" + pre);
  iso(at("https://203.0.113.9", true, "https://{{uuid}}.w.example.com/"), "https://{{uuid}}.w.example.com" + pre);
});

test("resolveWebview probes the isolated origin and falls back to Kild's own address", async () => {
  const input = at("https://kild.example.com", true);
  const seen: string[] = [];
  const answer = (status: number | Error) => (async (url: string) => {
    seen.push(url);
    if (status instanceof Error) throw status;
    return new Response("", { status });
  }) as unknown as typeof fetch;
  expect((await resolveWebview(input, 100, answer(200))).mode).toBe("isolated");
  expect(seen[0]).toStartWith("https://" + "0".repeat(52) + ".kild.example.com/");
  const down = await resolveWebview(input, 100, answer(421));
  expect(down.mode).toBe("same");
  expect(down.tried).toContain("{{uuid}}.kild.example.com");
  expect((await resolveWebview(input, 100, answer(new TypeError("Failed to fetch")))).mode).toBe("same");
  const hang = (async (_: string, init: RequestInit) => new Promise((_, no) => init.signal!.addEventListener("abort", () => no(init.signal!.reason)))) as unknown as typeof fetch;
  expect((await resolveWebview(input, 20, hang)).mode).toBe("same");
  seen.length = 0;
  expect((await resolveWebview(at("http://server:7780", false), 100, answer(200))).mode).toBe("same");
  expect(seen).toEqual([]); // no probe on plain HTTP
});

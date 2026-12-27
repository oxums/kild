import { describe, expect, it } from "vitest";
import type { EnvironmentView } from "@/api/types";
import type { TcpAddressView } from "@/gen/api/types.gen";
import { appliedTcpPorts, detectPlatform, guessPlatform, platformLabel, portBlocked, revokeText, usageLine } from "./logic";

const UA = {
  win: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/140.0 Safari/537.36",
  mac: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Version/18.0 Safari/605.1.15",
  linux: "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0",
  arm: "Mozilla/5.0 (X11; Linux aarch64; rv:140.0) Gecko/20100101 Firefox/140.0",
  android: "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 Chrome/140.0 Mobile Safari/537.36",
  iphone: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile Safari/604.1",
};
const hints = (platform: string, architecture: string) => ({ platform, getHighEntropyValues: async () => ({ architecture }) });

describe("the platform pick", () => {
  it.each([
    [UA.win, "windows", "amd64"],
    [UA.mac, "darwin", "arm64"],
    [UA.linux, "linux", "amd64"],
    [UA.arm, "linux", "arm64"],
  ])("reads %s", (userAgent, os, arch) => expect(guessPlatform({ userAgent })).toEqual({ os, arch }));

  it("offers nothing to phones and tablets, an iPad posing as a Mac included", () => {
    expect(guessPlatform({ userAgent: UA.android })).toBeNull();
    expect(guessPlatform({ userAgent: UA.iphone })).toBeNull();
    expect(guessPlatform({ userAgent: UA.mac, maxTouchPoints: 5 })).toBeNull();
    expect(guessPlatform({ userAgent: "" })).toBeNull();
  });

  it("believes the browser's hint about the architecture, and survives a refusal", async () => {
    expect(await detectPlatform({ userAgent: UA.mac, userAgentData: hints("macOS", "x86") })).toEqual({ os: "darwin", arch: "amd64" });
    expect(await detectPlatform({ userAgent: UA.win, userAgentData: hints("Windows", "arm") })).toEqual({ os: "windows", arch: "arm64" });
    expect(await detectPlatform({ userAgent: UA.win, userAgentData: { getHighEntropyValues: () => Promise.reject(new Error("NotAllowedError")) } })).toEqual({ os: "windows", arch: "amd64" });
    expect(await detectPlatform({ userAgent: UA.win })).toEqual({ os: "windows", arch: "amd64" });
  });

  it("names platforms the way people do", () => {
    expect(platformLabel({ os: "darwin", arch: "amd64" })).toBe("macOS (Intel)");
    expect(platformLabel({ os: "linux", arch: "arm64" })).toBe("Linux (ARM64)");
  });
});

describe("which ports can get an address", () => {
  const tcp = (publicPort: number) => ({ kind: "tcp", publicPort });
  const view = (domains: unknown, changes: unknown[] = []) => ({ resources: [{ id: "r", config: { domains } }], changeset: { changes } }) as unknown as EnvironmentView;

  it("takes the applied settings, not the staged ones merged into the view", () => {
    expect(appliedTcpPorts(view([tcp(1), { kind: "udp", publicPort: 2 }]), "r")).toEqual([1]);
    expect(appliedTcpPorts(view([tcp(1), tcp(2)], [{ resourceId: "r", op: "update", path: "config.domains", before: [tcp(1)] }]), "r")).toEqual([1]);
    expect(appliedTcpPorts(view([tcp(1)], [{ resourceId: "r", op: "update", path: "config", before: { domains: [] } }]), "r")).toEqual([]);
    expect(appliedTcpPorts(view([tcp(1)], [{ resourceId: "r", op: "create", path: "" }]), "r")).toEqual([]);
    expect(appliedTcpPorts(view([tcp(1)], [{ resourceId: "other", op: "create", path: "" }]), "r")).toEqual([1]);
    expect(appliedTcpPorts(view([]), "gone")).toBeUndefined();
  });

  it("says why not", () => {
    expect(portBlocked(1, [1], true)).toBe(false);
    expect(portBlocked(1, undefined, true)).toBe(false);
    expect(portBlocked(1, [], true)).toContain("only staged");
    expect(portBlocked(undefined, [], true)).toContain("public port");
    expect(portBlocked(1, [1], false)).toContain("deploy the service first");
  });
});

describe("a row's words", () => {
  const now = Date.parse("2026-01-10T12:00:00Z");
  const a = { url: "https://x.example.com", disabled: false, open: 0, bytesIn: 0, bytesOut: 0 } as TcpAddressView;
  it("say what it does now and who used it last", () => {
    expect(usageLine(a, now)).toBe("Never used");
    expect(usageLine({ ...a, open: 2, lastUsedAt: "2026-01-10T11:00:00Z", lastUsedBy: "ada@example.com", bytesIn: 10 }, now)).toMatch(/^2 connected · 10/);
    expect(usageLine({ ...a, lastUsedAt: "2026-01-10T11:00:00Z", lastUsedBy: "ada@example.com" }, now)).toMatch(/^Used .+ by ada@example\.com$/);
    expect(usageLine({ ...a, disabled: true, open: 0 }, now)).toBe("Off · never used");
  });
  it("count the connections a revoke closes", () => {
    expect(revokeText({ ...a, open: 1 })).toContain("1 open connection closes");
    expect(revokeText({ ...a, open: 3 })).toContain("3 open connections close at once");
    expect(revokeText(a)).toContain("Nobody is connected");
  });
});

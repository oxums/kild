// The name picker of "Also serve Kild through…" (./kild.ts) and its mock
// backend (./kildMock.ts): suffixes, splitting and joining a name, what the
// browser refuses before asking the server, and the confirm, taken-name and
// turn-off rules the mock shares with core/api/ops_publish_kild.go.
import { beforeEach, describe, expect, it } from "vitest";
import { ApiError } from "@/api/api";
import { putResolved } from "@/settings/store";
import { isCurrentHost, joinHost, kildHostError, kildState, normalHost, reachOf, splitHost, suffixesOf } from "./kild";
import { mockKildApi, resetKildMock } from "./kildMock";

const cf = { kind: "cf" as const, suffixes: ["example.com"], wildcard: "*.apps.example.com" };
const ts = { kind: "ts" as const, suffixes: ["tail1234.ts.net"] };

describe("the name picker", () => {
  it("offers the wildcard's base first, then the zone", () => {
    expect(suffixesOf(cf).map((s) => s.suffix)).toEqual(["apps.example.com", "example.com"]);
    expect(suffixesOf(ts).map((s) => s.suffix)).toEqual(["tail1234.ts.net"]);
    expect(suffixesOf({ kind: "cf", suffixes: ["Example.com."], wildcard: "example.com" })).toHaveLength(1);
    expect(suffixesOf({ kind: "cf", suffixes: null })).toEqual([]);
  });

  it("splits a name at the longest suffix that fits", () => {
    const s = suffixesOf(cf);
    expect(splitHost("kild.apps.example.com", s)).toEqual({ label: "kild", suffix: "apps.example.com" });
    expect(splitHost("https://Kild.Example.com/login", s)).toEqual({ label: "kild", suffix: "example.com" });
    expect(splitHost("kild.other.dev", s)).toEqual({ label: "kild.other.dev", suffix: "" });
  });

  it("joins a label and a suffix, leaving a pasted full name alone", () => {
    expect(joinHost("kild", "apps.example.com")).toBe("kild.apps.example.com");
    expect(joinHost("kild.apps.example.com", "apps.example.com")).toBe("kild.apps.example.com");
    expect(joinHost(" Kild. ", "example.com")).toBe("kild.example.com");
    expect(joinHost("", "example.com")).toBe("");
    expect(normalHost("HTTPS://Kild.example.com:443/x")).toBe("kild.example.com:443");
  });

  it("refuses what can't be a name, saying what to type instead", () => {
    expect(kildHostError("kild", "apps.example.com", "cf")).toBeNull();
    expect(kildHostError("kild.example.com", "", "cf")).toBeNull();
    expect(kildHostError("", "example.com", "cf")).toContain("kild.example.com");
    expect(kildHostError("*", "example.com", "cf")).toContain("wildcard");
    expect(kildHostError("kild:8443", "example.com", "cf")).toContain("no port");
    expect(kildHostError("-kild", "example.com", "cf")).toContain("isn't a DNS label");
    expect(kildHostError("a.b", "example.com", "cf")).toContain("a-b.example.com");
    expect(kildHostError("a.b", "tail1234.ts.net", "ts")).toContain("one label");
    expect(kildHostError("kild", "", "ts")).toContain("full name");
    expect(kildHostError("example.com", "example.com", "cf")).toContain("put a label in front");
  });

  it("says who reaches Kild, and marks the internet as public", () => {
    expect(reachOf({ kind: "cf", reach: "internet" }).public).toBe(true);
    expect(reachOf({ kind: "ts", reach: "tailnet" }).public).toBe(false);
    expect(reachOf({ kind: "ts", reach: "internet" }).short).toContain("Funnel");
    expect(kildState({ state: "ready" })).toEqual({ label: "Live", tone: "ok" });
    expect(kildState({ state: "off" }).tone).toBe("off");
    expect(isCurrentHost("Kild.example.com", "kild.example.com")).toBe(true);
    expect(isCurrentHost("", "")).toBe(false);
  });
});

describe("the mock backend", () => {
  beforeEach(() => {
    resetKildMock();
    for (const key of ["ui.mock.latency_min", "ui.mock.latency_max"]) putResolved({ key, value: 0, source: "override", ref: { scope: "user" } });
  });
  const code = (p: Promise<unknown>) => p.then(() => "", (e: unknown) => (e instanceof ApiError ? `${e.status} ${e.code}` : String(e)));

  it("checks, asks for confirm, publishes, and turns off", async () => {
    const api = mockKildApi(0);
    const k = (await api.get()).items!.find((i) => i.kind === "cf")!;
    expect(k.state).toBe("off");
    const zone = k.suffixes![0]!;
    const host = `kild.${zone}`;

    expect(await code(api.set({ via: k.via, host: `web.${zone}`, dryRun: true }))).toBe("409 host_taken");
    expect(await code(api.set({ via: k.via, host: "kild.other.dev", dryRun: true }))).toBe("409 host_zone");
    expect(await code(api.set({ via: "nope", host, dryRun: true }))).toBe("409 publish_via_missing");
    expect(await code(api.set({ via: k.via, host, dryRun: true }))).toBe("");
    expect((await api.get()).items!.find((i) => i.via === k.via)!.host).toBe(""); // a dry run saves nothing
    expect(await code(api.set({ via: k.via, host }))).toBe("428 confirmation_required");

    const on = await api.set({ via: k.via, host, confirm: true, setPublicUrl: true });
    expect(on.publicUrlChange).toBe("set");
    expect(on.serving.items!.find((i) => i.via === k.via)).toMatchObject({ host, url: `https://${host}`, state: "ready", isPublicUrl: true });

    const off = await api.set({ via: k.via, host: "" });
    expect(off.publicUrlChange).toBe("reset");
    expect(off.serving.items!.find((i) => i.via === k.via)!.state).toBe("off");
  });
});

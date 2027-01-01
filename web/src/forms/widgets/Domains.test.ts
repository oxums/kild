import { describe, expect, it } from "vitest";
import { addressOf, noAddress } from "./Domains";
import type { RoutePort } from "@/api/types";

describe("TCP/UDP addresses (D98)", () => {
  it("gives a port on another server that one's address, and none that is not known", () => {
    const d = { kind: "tcp" as const, host: "tcp.example.com", port: 25565, publicPort: 28221 };
    const at = { kind: "tcp", port: 28221, via: "nd_1", address: "[2001:db8::7]:28221" } as RoutePort;
    expect(addressOf({ ...d, via: "nd_1" }, at, "")).toBe("[2001:db8::7]:28221");
    expect(addressOf({ ...d, kind: "udp", via: "nd_1" }, at, "")).toBe("udp://[2001:db8::7]:28221");
    expect(addressOf({ ...d, via: "nd_2" }, at, "")).toBe("…:28221"); // it is only on its way there
    expect(noAddress({ ...d, via: "nd_2" }, at)).toContain("not opened it yet");
    expect(noAddress({ ...d, via: "nd_1" }, { ...at, viaName: "berlin", address: undefined })).toContain("people reach berlin");
    for (const known of [noAddress({ ...d, via: "nd_1" }, at), noAddress(d, undefined), noAddress({ kind: "generated", host: "a.example.com", via: "router" }, undefined)]) expect(known).toBe("");
    expect(addressOf(d, { ...at, via: undefined, address: "198.51.100.5:28221" }, "")).toBe("tcp.example.com:28221");
    expect(addressOf({ kind: "generated", host: "a.example.com", via: "router" }, undefined, "")).toBe("a.example.com");
  });
});

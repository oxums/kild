import { createHash } from "node:crypto";
import { describe, expect, it } from "vitest";
import { authorizedKeysLine, fingerprint, keyFromParam, parseWireKey, type WireKey } from "./sshkey";

// A fixed ed25519 public key (the base64 field of its authorized_keys line); other types are built below.
const ED_B64 = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl";
const toUrl = (b64: string) => b64.replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
const u32 = (n: number) => [(n >>> 24) & 255, (n >>> 16) & 255, (n >>> 8) & 255, n & 255];
const str = (b: number[] | string) => {
  const bytes = typeof b === "string" ? [...new TextEncoder().encode(b)] : b;
  return [...u32(bytes.length), ...bytes];
};
const wireOf = (...fields: (number[] | string)[]) => new Uint8Array(fields.flatMap(str));
const b64 = (w: Uint8Array) => Buffer.from(w).toString("base64");

describe("parseWireKey", () => {
  it("refuses other types, truncation and trailing bytes", () => {
    const ed = Buffer.from(ED_B64, "base64");
    expect(parseWireKey(wireOf("ssh-dss", [1], [2], [3], [4]))).toBe("type");
    expect(parseWireKey(new Uint8Array(ed.subarray(0, ed.length - 1)))).toBe("truncated");
    expect(parseWireKey(new Uint8Array([0, 0, 0]))).toBe("truncated");
    expect(parseWireKey(new Uint8Array([...ed, 0]))).toBe("shape");
    expect(parseWireKey(wireOf("ssh-ed25519", new Array(31).fill(1)))).toBe("shape");
    expect(parseWireKey(wireOf("ecdsa-sha2-nistp256", "nistp384", [4]))).toBe("shape");
  });
});

describe("fingerprint and line", () => {
  it("matches OpenSSH's SHA256 form", async () => {
    const k = keyFromParam(toUrl(ED_B64)) as WireKey;
    const want = "SHA256:" + createHash("sha256").update(Buffer.from(ED_B64, "base64")).digest("base64").replace(/=+$/, "");
    expect(await fingerprint(k.wire)).toBe(want);
  });
  it("builds the authorized_keys line, comment cleaned", () => {
    const k = keyFromParam(toUrl(ED_B64)) as WireKey;
    expect(authorizedKeysLine(k)).toBe(`ssh-ed25519 ${ED_B64}`);
    expect(authorizedKeysLine(k, "  my\nlaptop ")).toBe(`ssh-ed25519 ${ED_B64} my laptop`);
    expect(b64(k.wire)).toBe(ED_B64);
  });
});

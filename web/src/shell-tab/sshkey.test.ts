import { createHash } from "node:crypto";
import { describe, expect, it } from "vitest";
import { authorizedKeysLine, decodeBase64, fingerprint, keyFromParam, keyTypeLabel, parseWireKey, type WireKey } from "./sshkey";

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

describe("decodeBase64", () => {
  it("takes base64url, standard base64, padding and whitespace", () => {
    const want = Buffer.from(ED_B64, "base64");
    for (const s of [toUrl(ED_B64), ED_B64, `${ED_B64}==`, ` ${ED_B64.slice(0, 20)}\n${ED_B64.slice(20)} `]) expect(Buffer.from(decodeBase64(s)!)).toEqual(want);
  });
  it("refuses what isn't base64", () => {
    for (const s of ["", "   ", "abc$", "A", "AAAAA"]) expect(decodeBase64(s)).toBeNull();
  });
});

describe("parseWireKey", () => {
  it("reads an ed25519 key", () => {
    const k = keyFromParam(toUrl(ED_B64)) as WireKey;
    expect(k.type).toBe("ssh-ed25519");
    expect(keyTypeLabel(k)).toBe("ED25519");
  });
  it("reads RSA with its size", () => {
    const n = [0, 0x80, ...new Array(255).fill(7)]; // mpint with sign byte: 2048 bits
    const k = parseWireKey(wireOf("ssh-rsa", [1, 0, 1], n)) as WireKey;
    expect(k.bits).toBe(2048);
    expect(keyTypeLabel(k)).toBe("RSA 2048");
  });
  it("reads ecdsa and security keys", () => {
    const q = new Array(65).fill(4);
    expect((parseWireKey(wireOf("ecdsa-sha2-nistp256", "nistp256", q)) as WireKey).type).toBe("ecdsa-sha2-nistp256");
    expect(keyTypeLabel(parseWireKey(wireOf("sk-ecdsa-sha2-nistp256@openssh.com", "nistp256", q, "ssh:")) as WireKey)).toBe("ECDSA P-256 (security key)");
    expect(keyTypeLabel(parseWireKey(wireOf("sk-ssh-ed25519@openssh.com", new Array(32).fill(1), "ssh:")) as WireKey)).toBe("ED25519 (security key)");
  });
  it("refuses other types, truncation and trailing bytes", () => {
    const ed = Buffer.from(ED_B64, "base64");
    expect(parseWireKey(wireOf("ssh-dss", [1], [2], [3], [4]))).toBe("type");
    expect(parseWireKey(new Uint8Array(ed.subarray(0, ed.length - 1)))).toBe("truncated");
    expect(parseWireKey(new Uint8Array([0, 0, 0]))).toBe("truncated");
    expect(parseWireKey(new Uint8Array([...ed, 0]))).toBe("shape");
    expect(parseWireKey(wireOf("ssh-ed25519", new Array(31).fill(1)))).toBe("shape");
    expect(parseWireKey(wireOf("ecdsa-sha2-nistp256", "nistp384", [4]))).toBe("shape");
  });
  it("says why a param is no key", () => {
    expect(keyFromParam(undefined)).toBe("missing");
    expect(keyFromParam("not base64!")).toBe("encoding");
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

// The key in an /ssh/authorize?pub= link: the SSH wire form of a public key
// (RFC 4253 6.6, what Go's ssh.PublicKey.Marshal returns), base64url without
// padding. Decodes it, checks its shape, and builds what the page shows and
// saves: OpenSSH's SHA256 fingerprint and an authorized_keys line.

/** Key types the gateway accepts, with the fields after the type string. */
const FIELDS: Record<string, number> = {
  "ssh-ed25519": 1, // pk
  "ssh-rsa": 2, // e, n
  "ecdsa-sha2-nistp256": 2, // curve, Q
  "ecdsa-sha2-nistp384": 2,
  "ecdsa-sha2-nistp521": 2,
  "sk-ssh-ed25519@openssh.com": 2, // pk, application
  "sk-ecdsa-sha2-nistp256@openssh.com": 3, // curve, Q, application
};

export interface WireKey {
  type: string;
  wire: Uint8Array;
  /** RSA modulus size; undefined for fixed-size key types. */
  bits?: number;
}

/** Bytes from base64url or standard base64, padding and whitespace tolerated; null when it isn't base64. */
export function decodeBase64(s: string): Uint8Array | null {
  const t = s.replace(/\s+/g, "").replace(/=+$/, "").replace(/-/g, "+").replace(/_/g, "/");
  if (!t || t.length % 4 === 1 || !/^[A-Za-z0-9+/]+$/.test(t)) return null;
  try {
    return Uint8Array.from(atob(t + "=".repeat((4 - (t.length % 4)) % 4)), (c) => c.charCodeAt(0));
  } catch {
    return null;
  }
}

export function encodeBase64(b: Uint8Array): string {
  let s = "";
  for (const x of b) s += String.fromCharCode(x);
  return btoa(s);
}

/** One uint32-length-prefixed string at `off`: [bytes, next offset], or null when it runs past the end. */
function field(b: Uint8Array, off: number): [Uint8Array, number] | null {
  if (off + 4 > b.length) return null;
  const n = ((b[off]! << 24) | (b[off + 1]! << 16) | (b[off + 2]! << 8) | b[off + 3]!) >>> 0;
  const end = off + 4 + n;
  return end > b.length ? null : [b.subarray(off + 4, end), end];
}

export type KeyProblem = "missing" | "encoding" | "truncated" | "type" | "shape";

/** Parses wire bytes; every field must be there and nothing may follow the last one. */
export function parseWireKey(wire: Uint8Array): WireKey | KeyProblem {
  const head = field(wire, 0);
  if (!head) return "truncated";
  const type = new TextDecoder().decode(head[0]);
  const count = FIELDS[type];
  if (count === undefined) return "type";
  const parts: Uint8Array[] = [];
  let off = head[1];
  for (let i = 0; i < count; i++) {
    const f = field(wire, off);
    if (!f) return "truncated";
    parts.push(f[0]);
    off = f[1];
  }
  if (off !== wire.length) return "shape";
  if (type.includes("ed25519") && parts[0]!.length !== 32) return "shape";
  if (type.includes("ecdsa")) {
    const curve = new TextDecoder().decode(parts[0]);
    if (!type.includes(curve)) return "shape";
  }
  let bits: number | undefined;
  if (type === "ssh-rsa") {
    const n = parts[1]!;
    let i = 0;
    while (i < n.length && n[i] === 0) i++; // mpint sign byte
    if (i === n.length) return "shape";
    bits = (n.length - i - 1) * 8 + (32 - Math.clz32(n[i]!));
  }
  return { type, wire, bits };
}

/** The ?pub= value as a key, or why it isn't one. */
export function keyFromParam(pub: string | undefined): WireKey | KeyProblem {
  if (!pub?.trim()) return "missing";
  const wire = decodeBase64(pub);
  return wire ? parseWireKey(wire) : "encoding";
}

/** "SHA256:…" exactly as `ssh-keygen -lf` and the ssh client print it. */
export async function fingerprint(wire: Uint8Array): Promise<string> {
  const sum = new Uint8Array(await crypto.subtle.digest("SHA-256", wire as Uint8Array<ArrayBuffer>));
  return "SHA256:" + encodeBase64(sum).replace(/=+$/, "");
}

/** A label safe for the comment field of one authorized_keys line. */
export const cleanLabel = (s: string) => s.replace(/\s+/g, " ").trim();

export function authorizedKeysLine(k: WireKey, comment = ""): string {
  const c = cleanLabel(comment);
  return `${k.type} ${encodeBase64(k.wire)}${c ? ` ${c}` : ""}`;
}

/** Human name of a key type, with the RSA size: "ED25519", "RSA 4096", "ECDSA P-256 (security key)". */
export function keyTypeLabel(k: Pick<WireKey, "type" | "bits">): string {
  const sk = k.type.startsWith("sk-") ? " (security key)" : "";
  if (k.type.includes("ed25519")) return `ED25519${sk}`;
  if (k.type === "ssh-rsa") return k.bits ? `RSA ${k.bits}` : "RSA";
  const curve = /nistp(\d+)/.exec(k.type)?.[1];
  return `ECDSA${curve ? ` P-${curve}` : ""}${sk}`;
}

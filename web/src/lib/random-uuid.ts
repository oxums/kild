// crypto.randomUUID exists only in secure contexts (HTTPS or localhost), so a
// dashboard opened over plain http://<lan-ip> threw on every POST (Idempotency-Key)
// and showed "Can't reach the server". getRandomValues works everywhere.
// https://developer.mozilla.org/docs/Web/API/Crypto/randomUUID
export function randomUUID(): `${string}-${string}-${string}-${string}-${string}` {
  const b = crypto.getRandomValues(new Uint8Array(16));
  b[6] = (b[6]! & 0x0f) | 0x40; // version 4
  b[8] = (b[8]! & 0x3f) | 0x80; // RFC 9562 variant
  const h = Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

if (typeof crypto !== "undefined" && typeof crypto.randomUUID !== "function") crypto.randomUUID = randomUUID;

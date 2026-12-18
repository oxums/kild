// Runs on the editor page before VS Code (core/fneditor/page.go loads it as
// media/boot.js, globalThis.kildBoot). D144: where webviews load from, and a
// crypto.subtle.digest for pages without a secure context (plain HTTP), where
// VS Code needs SHA-256 to name webview origins and SHA-1 for stored state.

/** Where webviews load from: an origin of their own, Kild's own address, or Microsoft's CDN. */
export type WebviewMode = "isolated" | "same" | "cdn";

export interface WebviewPlan {
  mode: WebviewMode;
  /** VS Code's webviewEndpoint ({{uuid}} is the webview's origin hash). */
  endpoint: string;
  /** isolated: a URL that must answer before it is used. */
  probe?: string;
  /** isolated: what to use when it does not. */
  fallback?: WebviewPlan;
  /** same: the isolated endpoint that was tried and did not answer. */
  tried?: string;
}

export interface PlanInput {
  location: { protocol: string; hostname: string; host: string; port: string; origin: string };
  /** window.isSecureContext */
  secure: boolean;
  /** functions.editor.webview_origin: empty, an origin with {{uuid}}, same or cdn. */
  setting: string;
  /** The build's pre/ folder, as a URL path. */
  pre: string;
  /** The same-origin webview host, as a URL path (/editor/webview/<key>). */
  same: string;
  /** Microsoft's CDN endpoint for this build. */
  cdn: string;
}

const isLocal = (h: string) => h === "localhost" || h.endsWith(".localhost") || h === "127.0.0.1" || h === "[::1]";
const isIP = (h: string) => /^[\d.]+$/.test(h) || h.startsWith("[");

export function webviewPlan(p: PlanInput): WebviewPlan {
  const l = p.location;
  const same: WebviewPlan = { mode: "same", endpoint: l.origin + p.same.replace(/\/+$/, "") };
  const setting = p.setting.trim();
  // Without a secure page no frame in it is secure either (W3C Secure Contexts): an isolated origin can't work.
  if (setting === "same" || !p.secure) return same;
  if (setting === "cdn") return { mode: "cdn", endpoint: p.cdn };
  let origin = setting;
  if (!origin && isLocal(l.hostname)) origin = `${l.protocol}//{{uuid}}.localhost${l.port ? ":" + l.port : ""}`;
  else if (!origin && !isIP(l.hostname)) origin = `${l.protocol}//{{uuid}}.${l.host}`;
  if (!origin) return same; // an IP address has no subdomains
  const endpoint = origin.replace(/\/+$/, "") + p.pre.replace(/\/+$/, "");
  return { mode: "isolated", endpoint, probe: endpoint.replace("{{uuid}}", "0".repeat(52)) + "/fake.html", fallback: { ...same, tried: endpoint } };
}

/** The plan, once its isolated origin answered within ms (else Kild's own address). Never rejects. */
export async function resolveWebview(p: PlanInput, ms: number, get: typeof fetch): Promise<WebviewPlan> {
  let plan: WebviewPlan;
  try {
    plan = webviewPlan(p);
  } catch {
    return { mode: "same", endpoint: p.location.origin + p.same };
  }
  if (!plan.probe) return plan;
  try {
    const r = await get(plan.probe, { mode: "cors", cache: "no-store", credentials: "omit", signal: AbortSignal.timeout(ms) });
    if (r.ok) return plan;
  } catch {
    // unreachable, no certificate, a tunnel's 421 without CORS, or too slow
  }
  return plan.fallback!;
}

// ---- digest: FIPS 180-4 SHA-1 and SHA-256 ----

const K256 = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5, 0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da, 0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85, 0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3, 0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

/** The message padded to 64-byte blocks, as big-endian words. */
function blocks(msg: Uint8Array): DataView {
  const len = Math.ceil((msg.length + 9) / 64) * 64;
  const b = new Uint8Array(len);
  b.set(msg);
  b[msg.length] = 0x80;
  const v = new DataView(b.buffer);
  v.setUint32(len - 8, Math.floor(msg.length / 0x20000000));
  v.setUint32(len - 4, (msg.length * 8) >>> 0);
  return v;
}

const rotr = (x: number, n: number) => (x >>> n) | (x << (32 - n));

export function sha256(msg: Uint8Array): Uint8Array {
  const v = blocks(msg);
  const h = new Uint32Array([0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19]);
  const w = new Uint32Array(64);
  for (let o = 0; o < v.byteLength; o += 64) {
    for (let i = 0; i < 16; i++) w[i] = v.getUint32(o + i * 4);
    for (let i = 16; i < 64; i++) {
      const s0 = rotr(w[i - 15], 7) ^ rotr(w[i - 15], 18) ^ (w[i - 15] >>> 3);
      const s1 = rotr(w[i - 2], 17) ^ rotr(w[i - 2], 19) ^ (w[i - 2] >>> 10);
      w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    let [a, b, c, d, e, f, g, k] = h;
    for (let i = 0; i < 64; i++) {
      const t1 = (k + (rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25)) + ((e & f) ^ (~e & g)) + K256[i] + w[i]) >>> 0;
      const t2 = ((rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22)) + ((a & b) ^ (a & c) ^ (b & c))) >>> 0;
      [k, g, f, e, d, c, b, a] = [g, f, e, (d + t1) >>> 0, c, b, a, (t1 + t2) >>> 0];
    }
    [a, b, c, d, e, f, g, k].forEach((x, i) => (h[i] += x));
  }
  return words(h);
}

export function sha1(msg: Uint8Array): Uint8Array {
  const v = blocks(msg);
  const h = new Uint32Array([0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476, 0xc3d2e1f0]);
  const w = new Uint32Array(80);
  for (let o = 0; o < v.byteLength; o += 64) {
    for (let i = 0; i < 16; i++) w[i] = v.getUint32(o + i * 4);
    for (let i = 16; i < 80; i++) w[i] = rotr(w[i - 3] ^ w[i - 8] ^ w[i - 14] ^ w[i - 16], 31);
    let [a, b, c, d, e] = h;
    for (let i = 0; i < 80; i++) {
      const [f, k] = i < 20 ? [(b & c) | (~b & d), 0x5a827999] : i < 40 ? [b ^ c ^ d, 0x6ed9eba1] : i < 60 ? [(b & c) | (b & d) | (c & d), 0x8f1bbcdc] : [b ^ c ^ d, 0xca62c1d6];
      const t = (rotr(a, 27) + f + e + k + w[i]) >>> 0;
      [e, d, c, b, a] = [d, c, rotr(b, 2) >>> 0, a, t];
    }
    [a, b, c, d, e].forEach((x, i) => (h[i] += x));
  }
  return words(h);
}

function words(h: Uint32Array): Uint8Array {
  const out = new Uint8Array(h.length * 4);
  const v = new DataView(out.buffer);
  h.forEach((x, i) => v.setUint32(i * 4, x));
  return out;
}

function bytesOf(data: BufferSource): Uint8Array {
  return data instanceof ArrayBuffer ? new Uint8Array(data) : new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
}

/** crypto.subtle.digest for SHA-1 and SHA-256; other algorithms reject as Web Crypto does. */
export async function digest(algorithm: AlgorithmIdentifier, data: BufferSource): Promise<ArrayBuffer> {
  const name = (typeof algorithm === "string" ? algorithm : algorithm.name).toUpperCase();
  const fn = name === "SHA-256" ? sha256 : name === "SHA-1" ? sha1 : undefined;
  if (!fn) throw new DOMException(`Kild's crypto.subtle stand-in (plain HTTP) only has SHA-1 and SHA-256, not ${name}. Open the editor over HTTPS for the rest.`, "NotSupportedError");
  return fn(bytesOf(data)).buffer as ArrayBuffer;
}

/** Gives crypto a subtle.digest where the browser has none (an insecure context). */
export function installSubtle() {
  if (globalThis.crypto && !globalThis.crypto.subtle) Object.defineProperty(globalThis.crypto, "subtle", { value: { digest }, configurable: true });
}

(globalThis as { kildBoot?: unknown }).kildBoot = { webviewPlan, resolveWebview, installSubtle, digest };

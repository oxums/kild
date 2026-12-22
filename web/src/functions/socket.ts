// The Test tab's WebSocket mode: the client of Kild's test socket bridge
// (core/api/ops_functions_socket.go). A browser WebSocket can neither send
// headers nor say why a handshake failed (its error event carries nothing),
// so the editor talks JSON to an authenticated bridge and Kild makes the
// handshake with the function itself, through the same runner path as the
// function's domains. No DOM and no React here, so it is unit tested with a
// fake socket (socket.test.ts), and the mock backend stands in an echo socket.
import type { SocketLike } from "@/shell-tab/protocol";
import type { FunctionView, Invocation } from "./api";
import { TOKEN_HEADER } from "./logic";

export type SocketPhase = "idle" | "connecting" | "open" | "closing" | "closed";
export type MessageFormat = "text" | "json" | "base64" | "hex";

/** One transcript row. */
export type SocketEntry = { id: number; at: number } & EntryBody;
type EntryBody =
  | { kind: "out" | "in"; data: string; binary: boolean; size: number }
  | { kind: "open"; protocol?: string; headers: Record<string, string> }
  | { kind: "refused"; status: number; error?: string; body: string; binary: boolean; headers: Record<string, string> }
  | { kind: "closed"; code: number; reason?: string; by: string; invocation?: Invocation }
  | { kind: "error"; title: string; detail?: string };

export interface SocketOpen {
  path: string;
  query?: string;
  headers: Record<string, string>;
  protocols: string[];
}

/** What the bridge sends (core/api testSocketOut). */
interface ServerMsg {
  type: "open" | "refused" | "message" | "closed" | "error";
  protocol?: string;
  status?: number;
  headers?: Record<string, string>;
  body?: string;
  data?: string;
  binary?: boolean;
  at?: number;
  code?: number;
  reason?: string;
  by?: string;
  invocation?: Invocation;
  errorCode?: string;
  title?: string;
  detail?: string;
}

/** The bridge's address for a function, ws: or wss: like the page. */
export function testSocketUrl(base: string, id: string): string {
  const u = new URL(`/v1/functions/${encodeURIComponent(id)}/test-socket`, base);
  u.protocol = u.protocol === "https:" ? "wss:" : "ws:";
  return u.toString();
}

/** "chat, json" → ["chat", "json"]. */
export function parseProtocols(s: string): string[] {
  return s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);
}

const enc = new TextEncoder();

function bytesToBase64(b: Uint8Array): string {
  let s = "";
  for (const x of b) s += String.fromCharCode(x);
  return btoa(s);
}

export function base64ToBytes(s: string): Uint8Array {
  const bin = atob(s);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

/** A message as the bridge carries it: text, or bytes as base64. error says what to fix in the composer. */
export function encodeMessage(text: string, format: MessageFormat): { data: string; binary: boolean; size: number } | { error: string } {
  switch (format) {
    case "text":
      return { data: text, binary: false, size: enc.encode(text).length };
    case "json":
      try {
        JSON.parse(text);
      } catch (e) {
        return { error: `Not valid JSON: ${e instanceof Error ? e.message : String(e)}. Fix it, or send it as Text.` };
      }
      return { data: text, binary: false, size: enc.encode(text).length };
    case "base64": {
      const clean = text.replace(/\s+/g, "");
      if (!/^[A-Za-z0-9+/]*={0,2}$/.test(clean) || clean.length % 4 === 1) return { error: "Not base64: use A–Z, a–z, 0–9, + and /, padded with =." };
      try {
        const b = base64ToBytes(clean);
        return { data: bytesToBase64(b), binary: true, size: b.length };
      } catch {
        return { error: "Not base64: use A–Z, a–z, 0–9, + and /, padded with =." };
      }
    }
    case "hex": {
      const clean = text.replace(/0x/gi, "").replace(/[\s:,-]+/g, "");
      if (!/^[0-9a-f]*$/i.test(clean)) return { error: "Not hex: use 0–9 and a–f (spaces, colons and 0x are ignored)." };
      if (clean.length % 2) return { error: `Hex needs two digits per byte: ${clean.length} digits is an odd count.` };
      const b = new Uint8Array(clean.length / 2);
      for (let i = 0; i < b.length; i++) b[i] = parseInt(clean.slice(i * 2, i * 2 + 2), 16);
      return { data: bytesToBase64(b), binary: true, size: b.length };
    }
  }
}

/** A binary message (base64) as spaced hex, cut at max bytes. */
export function hexPreview(b64: string, max = 64): string {
  const b = base64ToBytes(b64);
  const hex = Array.from(b.subarray(0, max), (x) => x.toString(16).padStart(2, "0")).join(" ");
  return b.length > max ? `${hex} …` : hex;
}

/** Text pretty-printed when it is JSON. */
export function prettyJSON(s: string): string | undefined {
  const t = s.trim();
  if (!t.startsWith("{") && !t.startsWith("[")) return undefined;
  try {
    return JSON.stringify(JSON.parse(t), null, 2);
  } catch {
    return undefined;
  }
}

/** What a close code means and, where there is one, what to do (RFC 6455 §7.4.1 and the IANA registry). */
export function closeText(code: number): string {
  const known: Record<number, string> = {
    1000: "Normal closure: the session ended on purpose.",
    1001: "Going away: a limit ended it (functions.websocket.idle_timeout or max_duration), the server is stopping, or the page left.",
    1002: "Protocol error: a side broke the WebSocket protocol.",
    1003: "Unsupported data: a side got a message type it does not take (text vs binary).",
    1005: "No status: it closed without a code.",
    1006: "Abnormal closure: the connection dropped without a close (the function's process stopped or crashed, or the network went away). Check its logs.",
    1007: "Invalid data: a text message was not UTF-8, or the data did not fit what the function expects.",
    1008: "Policy violation: a side refused a message (an auth or Origin check, for example).",
    1009: "Message too big: send smaller messages, or raise functions.websocket.max_message_bytes.",
    1010: "Missing extension: the client wanted an extension the function didn't agree to.",
    1011: "Internal error: the function hit an error it couldn't handle. Its logs say why.",
    1012: "Service restart: a new version was deployed. Reconnect to reach it.",
    1013: "Try again later: the function is overloaded.",
    1014: "Bad gateway: a proxy got a bad answer upstream.",
    1015: "TLS handshake failed.",
  };
  if (known[code]) return known[code];
  if (code >= 4000 && code <= 4999) return "An application code: the function's own meaning.";
  if (code >= 3000 && code <= 3999) return "A code registered by a library or framework.";
  return "An unknown close code.";
}

/** Where a real client connects: /fn/… when public, else the invoke path (needs a token). */
function publicUrl(fn: Pick<FunctionView, "spec" | "publicPath" | "invokePath">, origin: string, path: string): string {
  const base = (fn.spec.http?.public ? fn.publicPath : fn.invokePath).replace(/\/$/, "");
  const u = new URL(`${base}${path.startsWith("/") ? path : `/${path}`}`, origin);
  u.protocol = u.protocol === "https:" ? "wss:" : "ws:";
  return u.toString();
}

const sq = (s: string) => `'${s.replace(/'/g, `'\\''`)}'`;

/** A websocat line that connects the way an app would (https://github.com/vi/websocat). */
export function websocatOf(fn: Pick<FunctionView, "spec" | "publicPath" | "invokePath">, origin: string, path: string, protocols: string[], headers: Record<string, string> = {}): string {
  const parts = ["websocat"];
  if (!fn.spec.http?.public) parts.push("-H", TOKEN_HEADER);
  for (const [k, v] of Object.entries(headers)) parts.push("-H", sq(`${k}: ${v}`));
  if (protocols.length) parts.push("--protocol", sq(protocols.join(", ")));
  parts.push(sq(publicUrl(fn, origin, path)));
  return parts.join(" ");
}

/** A browser snippet. Browsers can't send headers on a WebSocket, so a private function needs a token-carrying client instead. */
export function jsSnippetOf(fn: Pick<FunctionView, "spec" | "publicPath" | "invokePath">, origin: string, path: string, protocols: string[]): string {
  const lines = [
    ...(fn.spec.http?.public ? [] : ["// Private function: browsers send no Authorization header on a WebSocket. Make it public, or connect from a server with a token."]),
    `const ws = new WebSocket(${JSON.stringify(publicUrl(fn, origin, path))}${protocols.length ? `, ${JSON.stringify(protocols)}` : ""});`,
    `ws.onopen = () => ws.send("hello");`,
    `ws.onmessage = (e) => console.log("←", e.data);`,
    `ws.onclose = (e) => console.log("closed", e.code, e.reason);`,
  ];
  return lines.join("\n");
}

// ---- remembered messages (per function, in this browser) ----

export interface Remembered {
  text: string;
  format: MessageFormat;
}

const key = (fnId: string) => `kild.fn.ws.${fnId}`;

export function loadHistory(fnId: string, store: Pick<Storage, "getItem"> = localStorage): Remembered[] {
  try {
    const v = JSON.parse(store.getItem(key(fnId)) ?? "[]") as unknown;
    return Array.isArray(v) ? (v as Remembered[]).filter((x) => typeof x?.text === "string") : [];
  } catch {
    return [];
  }
}

/** Puts m first (once) and keeps at most max. */
export function remember(list: readonly Remembered[], m: Remembered, max: number): Remembered[] {
  return [m, ...list.filter((x) => x.text !== m.text || x.format !== m.format)].slice(0, Math.max(0, max));
}

export function saveHistory(fnId: string, list: readonly Remembered[], store: Pick<Storage, "setItem"> = localStorage) {
  try {
    store.setItem(key(fnId), JSON.stringify(list));
  } catch {
    // storage full or off: the history just isn't kept
  }
}

// ---- the session ----

export interface TestSocketOptions {
  /** Opens the bridge socket (functionsApi.testSocket: a real WebSocket, or the mock's echo). */
  factory: () => Promise<SocketLike>;
  onEntry(e: SocketEntry): void;
  onPhase(p: SocketPhase): void;
  now?: () => number;
}

const OPEN = 1;

export class TestSocket {
  private o: TestSocketOptions;
  private ws: SocketLike | null = null;
  private seq = 0;
  private waiters: (() => void)[] = [];
  private everOpen = false;
  private ended = false;
  phase: SocketPhase = "idle";

  constructor(o: TestSocketOptions) {
    this.o = o;
  }

  private now() {
    return (this.o.now ?? Date.now)();
  }

  private entry(e: EntryBody & { at?: number }) {
    this.o.onEntry({ ...e, id: ++this.seq, at: e.at ?? this.now() } as SocketEntry);
  }

  private set(p: SocketPhase) {
    if (this.phase === p) return;
    this.phase = p;
    this.o.onPhase(p);
  }

  /** Ends the session on our side: settles everyone waiting. */
  private finish() {
    this.ended = true;
    this.set("closed");
    const w = this.waiters;
    this.waiters = [];
    this.openWaiters = [];
    for (const f of w) f();
    if (this.ws) {
      this.ws.onmessage = this.ws.onclose = this.ws.onerror = this.ws.onopen = null;
      if (this.ws.readyState <= OPEN) this.ws.close();
      this.ws = null;
    }
  }

  private settled(): Promise<void> {
    return this.ended ? Promise.resolve() : new Promise((r) => this.waiters.push(r));
  }

  /** Connects; resolves once the function accepted, refused, or it failed. */
  async connect(open: SocketOpen): Promise<void> {
    this.ended = false;
    this.everOpen = false;
    this.set("connecting");
    let ws: SocketLike;
    try {
      ws = await this.o.factory();
    } catch (e) {
      this.entry({ kind: "error", title: "Couldn't open the test socket", detail: `${e instanceof Error ? e.message : String(e)}. Reload the page; if it keeps failing, check that the browser allows WebSockets to this address.` });
      this.finish();
      return;
    }
    this.ws = ws;
    ws.onopen = () => {
      this.everOpen = true;
      ws.send(JSON.stringify({ type: "open", ...open }));
    };
    ws.onmessage = (ev) => {
      if (typeof ev.data === "string") this.handle(JSON.parse(ev.data) as ServerMsg);
    };
    ws.onerror = () => {};
    ws.onclose = (ev) => {
      if (this.ended) return;
      if (!this.everOpen)
        this.entry({
          kind: "error",
          title: "Couldn't reach Kild's test socket",
          detail:
            "The browser could not open it. Check that you're online and still signed in (reload the page), and that a proxy in front of Kild passes WebSockets (it must forward the Upgrade and Connection headers).",
        });
      else this.entry({ kind: "error", title: "Lost the connection to Kild", detail: `The test socket closed (${ev.code}${ev.reason ? `: ${ev.reason}` : ""}) before the session ended. Connect again.` });
      this.finish();
    };
    if (this.phase === "connecting") return this.settledOrOpen();
  }

  private openWaiters: (() => void)[] = [];
  private settledOrOpen(): Promise<void> {
    return new Promise((r) => {
      this.openWaiters.push(r);
      this.waiters.push(r);
    });
  }

  private handle(m: ServerMsg) {
    switch (m.type) {
      case "open":
        this.entry({ kind: "open", protocol: m.protocol || undefined, headers: m.headers ?? {} });
        this.set("open");
        for (const f of this.openWaiters.splice(0)) f();
        return;
      case "refused":
        this.entry({ kind: "refused", status: m.status ?? 0, error: m.invocation?.error, body: m.body ?? "", binary: !!m.binary, headers: m.headers ?? {} });
        return this.finish();
      case "message": {
        const data = m.data ?? "";
        this.entry({ kind: "in", data, binary: !!m.binary, size: m.binary ? base64ToBytes(data).length : enc.encode(data).length, at: m.at });
        return;
      }
      case "closed":
        this.entry({ kind: "closed", code: m.code ?? 1005, reason: m.reason || undefined, by: m.by ?? "function", invocation: m.invocation });
        return this.finish();
      case "error":
        this.entry({ kind: "error", title: m.title ?? "The test socket failed", detail: m.detail });
        return this.finish();
    }
  }

  /** Sends a message; false when the session isn't open. */
  send(m: { data: string; binary: boolean; size: number }): boolean {
    if (this.phase !== "open" || !this.ws || this.ws.readyState !== OPEN) return false;
    this.ws.send(JSON.stringify({ type: "send", data: m.data, binary: m.binary || undefined }));
    this.entry({ kind: "out", ...m });
    return true;
  }

  /** Closes the session with code; resolves once it is recorded (or the socket is gone). */
  close(code = 1000, reason = ""): Promise<void> {
    if (this.ended || !this.ws) return Promise.resolve();
    if (this.phase === "connecting" || this.ws.readyState !== OPEN) {
      this.entry({ kind: "error", title: "Cancelled", detail: "You disconnected before the function answered the handshake." });
      this.finish();
      return Promise.resolve();
    }
    this.set("closing");
    this.ws.send(JSON.stringify({ type: "close", code, reason }));
    return this.settled();
  }

  /** Drops the socket at once (the tab closed). */
  dispose() {
    if (!this.ended) this.finish();
  }
}

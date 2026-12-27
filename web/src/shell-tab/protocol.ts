// The terminal socket protocol (core/terminal/socket.go): binary frames carry
// terminal bytes both ways, text frames carry JSON control messages. A
// ShellSession owns one socket at a time and survives drops: it reopens with
// ?session=<id>&offset=<bytes received> and the server replays what was missed
// from its ring buffer (the tmux attach / mosh model: the shell outlives the
// connection for terminal.reconnect_grace). Reconnects back off with jitter
// (AWS "Exponential Backoff and Jitter"). No DOM and no React here, so the
// state machine is unit tested with a fake socket (protocol.test.ts).

export type ShellPhase = "connecting" | "open" | "reconnecting" | "ended" | "detached" | "error" | "closed";

export interface ShellProblem {
  code?: string;
  title: string;
  detail?: string;
}

export interface ShellSnapshot {
  phase: ShellPhase;
  sessionId?: string;
  replica?: number;
  shell?: string;
  startedMs?: number;
  resumed: boolean;
  /** Reconnect attempt number while reconnecting (1-based). */
  attempt: number;
  exitCode?: number | null;
  reason?: string;
  problem?: ShellProblem;
  /** A guest's session (termshare, D402) ends then; it is warned `warnMs` before. */
  endsMs?: number;
  warnMs?: number;
}

/** The part of WebSocket the session uses, so tests and the mock backend can stand in. */
export interface SocketLike {
  binaryType: BinaryType;
  readonly readyState: number;
  send(data: string | ArrayBufferView<ArrayBuffer>): void;
  close(code?: number, reason?: string): void;
  onopen: ((ev: Event) => void) | null;
  onmessage: ((ev: MessageEvent) => void) | null;
  onclose: ((ev: CloseEvent) => void) | null;
  onerror: ((ev: Event) => void) | null;
}
export type SocketFactory = (url: string) => SocketLike;

export const liveSocket: SocketFactory = (url) => new WebSocket(url);

export interface ShellOptions {
  resourceId: string;
  factory: SocketFactory;
  cols: number;
  rows: number;
  /** A replica index; undefined lets the server pick. */
  replica?: number;
  /** Resume this session instead of opening a new one (e.g. coming back to the tab). */
  sessionId?: string;
  onOutput(bytes: Uint8Array): void;
  onChange(s: ShellSnapshot): void;
  /** Older output was dropped from the server's replay buffer while we were away. */
  onTruncated?(): void;
  /** Waits between reconnect attempts (ms); the last repeats. */
  delays: number[];
  /** Give up reconnecting after this long (ms). */
  window: number;
  /** Keepalive ping interval (ms); 0 disables. */
  ping: number;
  /** Where the page is served from; defaults to location.href. */
  base?: string;
  /** The socket's path instead of the service shell's (a sandbox: /v1/sandboxes/{id}/terminal). */
  path?: string;
  /**
   * A guest's session token (D402). It is the first message on the socket, never part of its address,
   * and it alone names the session: there is no id, and nothing to restart when it is over.
   */
  auth?: string;
  /** sessionId is what was asked for: when it is gone, say so instead of starting a fresh shell. */
  only?: boolean;
  random?: () => number;
  now?: () => number;
}

const OPEN = 1;
/** Keystrokes typed while reconnecting are kept up to this many bytes and sent on reopen. */
const PENDING_MAX = 4096;

export function shellUrl(base: string, resourceId: string, p: { cols: number; rows: number; replica?: number; session?: string; offset?: number }, path?: string): string {
  const u = new URL(path ?? `/v1/resources/${encodeURIComponent(resourceId)}/shell`, base);
  u.protocol = u.protocol === "https:" ? "wss:" : "ws:";
  u.searchParams.set("cols", String(p.cols));
  u.searchParams.set("rows", String(p.rows));
  u.searchParams.set("source", "web");
  if (p.replica !== undefined) u.searchParams.set("replica", String(p.replica));
  if (p.session) {
    u.searchParams.set("session", p.session);
    u.searchParams.set("offset", String(p.offset ?? 0));
  }
  return u.toString();
}

/** The wait before reconnect attempt n (1-based), with up to 20% jitter so many tabs don't reconnect in lockstep. */
export function backoff(delays: number[], attempt: number, random: () => number = Math.random): number {
  const base = delays[Math.min(attempt - 1, delays.length - 1)] ?? 1000;
  return Math.round(base * (1 + random() * 0.2));
}

const enc = new TextEncoder();
/** Stands in for the id a guest's session does not have. */
const GUEST = "guest";
/** The server's words for a guest (title, detail), when it sent any. */
const words = (m: Record<string, unknown>): ShellProblem | undefined => (typeof m.title === "string" && m.title ? { title: m.title, detail: typeof m.detail === "string" ? m.detail : undefined } : undefined);
const final: ReadonlySet<ShellPhase> = new Set(["ended", "detached", "error", "closed"]);

export class ShellSession {
  private o: ShellOptions;
  private ws: SocketLike | null = null;
  private snap: ShellSnapshot = { phase: "connecting", resumed: false, attempt: 0 };
  private offset = 0;
  private dropAt: number | undefined;
  private retry: ReturnType<typeof setTimeout> | undefined;
  private pinger: ReturnType<typeof setInterval> | undefined;
  private pending: Uint8Array<ArrayBuffer>[] = [];
  private pendingBytes = 0;
  private gotError = false;
  private everOpen = false;

  constructor(o: ShellOptions) {
    this.o = o;
    if (o.auth) this.snap.sessionId = GUEST;
    else if (o.sessionId) this.snap.sessionId = o.sessionId;
  }

  get state(): ShellSnapshot {
    return this.snap;
  }
  /** Output bytes received so far in this session (the resume offset). */
  get received(): number {
    return this.offset;
  }

  /** Opens the socket: resumes the known session, or starts a new one. */
  connect() {
    this.stopTimers();
    this.detachSocket();
    this.gotError = false;
    const { cols, rows, replica } = this.o;
    const session = this.snap.sessionId;
    const base = this.o.base ?? location.href;
    const url = this.o.auth
      ? new URL(this.o.path ?? "/", base).href.replace(/^http/, "ws")
      : shellUrl(base, this.o.resourceId, { cols, rows, replica, session, offset: session ? this.offset : undefined }, this.o.path);
    if (this.snap.phase !== "reconnecting") this.set({ phase: "connecting", problem: undefined, exitCode: undefined, reason: undefined });
    let ws: SocketLike;
    try {
      ws = this.o.factory(url);
    } catch (e) {
      return this.fail({ code: "socket", title: "Couldn't open the terminal socket", detail: `${e instanceof Error ? e.message : String(e)}. Reload the page; if it keeps failing, check that the browser allows WebSockets to this address.` });
    }
    ws.binaryType = "arraybuffer";
    if (this.o.auth) ws.onopen = () => ws.send(JSON.stringify({ type: "auth", token: this.o.auth, offset: this.offset, cols: this.o.cols, rows: this.o.rows }));
    ws.onmessage = (ev) => this.onMessage(ev.data);
    ws.onclose = (ev) => this.onClose(ev);
    ws.onerror = () => {}; // a close always follows; it carries the details
    this.ws = ws;
  }

  /** Sends keystrokes (or pasted text); kept briefly while reconnecting. */
  send(data: string | Uint8Array<ArrayBuffer>) {
    const bytes = typeof data === "string" ? enc.encode(data) : data;
    if (this.snap.phase === "open" && this.ws?.readyState === OPEN) return this.ws.send(bytes);
    if (this.snap.phase === "reconnecting" && this.pendingBytes + bytes.length <= PENDING_MAX) {
      this.pending.push(bytes);
      this.pendingBytes += bytes.length;
    }
  }

  resize(cols: number, rows: number) {
    if (cols === this.o.cols && rows === this.o.rows) return;
    this.o.cols = cols;
    this.o.rows = rows;
    this.control({ type: "resize", cols, rows });
  }

  /** Ends the shell on the server (it answers with an exit message). */
  end() {
    if (this.snap.phase === "open" && this.ws?.readyState === OPEN) return this.control({ type: "close" });
    this.stopTimers();
    this.detachSocket();
    this.set({ phase: "closed" });
  }

  /** Reattaches to the same session: after "detached" (take it back) or a failed reconnect. */
  resume() {
    if (!this.snap.sessionId) return this.restart();
    this.dropAt = undefined;
    this.set({ phase: "connecting", attempt: 0, problem: undefined });
    this.connect();
  }

  /** Forgets the session and opens a fresh shell (optionally on another replica). */
  restart(replica = this.o.replica) {
    this.o.replica = replica;
    this.offset = 0;
    this.dropAt = undefined;
    this.everOpen = false;
    this.snap = { phase: "connecting", resumed: false, attempt: 0 };
    this.emit();
    this.connect();
  }

  /** Closes the socket but leaves the shell running for terminal.reconnect_grace, so coming back resumes it. */
  dispose() {
    this.stopTimers();
    this.detachSocket();
    this.snap = { ...this.snap, phase: "closed" };
  }

  // ---- internals ----

  private control(msg: object) {
    if (this.ws?.readyState === OPEN && this.snap.phase === "open") this.ws.send(JSON.stringify(msg));
  }

  private onMessage(data: unknown) {
    if (typeof data === "string") return this.onControl(data);
    // Duck-typed: an ArrayBuffer from another realm (worker, test env) fails instanceof.
    const bytes = ArrayBuffer.isView(data)
      ? new Uint8Array(data.buffer, data.byteOffset, data.byteLength)
      : data && typeof (data as ArrayBuffer).byteLength === "number"
        ? new Uint8Array(data as ArrayBuffer)
        : null;
    if (!bytes) return;
    this.offset += bytes.length;
    this.o.onOutput(bytes);
  }

  private onControl(text: string) {
    let m: Record<string, unknown>;
    try {
      m = JSON.parse(text) as Record<string, unknown>;
    } catch {
      return; // not ours; newer servers may send things we don't know
    }
    switch (m.type) {
      case "session": {
        // offset: where the output that follows starts (a truncated replay skips ahead).
        this.offset = typeof m.offset === "number" ? m.offset : 0;
        if (m.truncated) this.o.onTruncated?.();
        const wasOpen = this.snap.phase === "open";
        this.dropAt = undefined;
        this.set({
          phase: "open",
          sessionId: String(m.id ?? this.snap.sessionId ?? ""),
          replica: typeof m.replica === "number" ? m.replica : this.snap.replica,
          shell: typeof m.shell === "string" && m.shell ? m.shell : this.snap.shell,
          startedMs: typeof m.startedMs === "number" ? m.startedMs : this.snap.startedMs,
          endsMs: typeof m.endsMs === "number" ? m.endsMs : this.snap.endsMs,
          warnMs: typeof m.warnMs === "number" ? m.warnMs : this.snap.warnMs,
          resumed: !!m.resumed,
          attempt: 0,
          problem: undefined,
        });
        this.everOpen = true;
        if (!wasOpen) this.afterOpen();
        return;
      }
      case "exit":
        this.stopTimers();
        return this.set({ phase: "ended", exitCode: typeof m.code === "number" ? m.code : null, reason: typeof m.reason === "string" ? m.reason : undefined, problem: words(m) });
      case "detached":
        this.stopTimers();
        // Somebody of the team took it over: for the guest it is over, and the server says who. Without words it is their own other tab.
        if (this.o.auth && words(m)) return this.set({ phase: "ended", exitCode: null, reason: typeof m.reason === "string" ? m.reason : undefined, problem: words(m) });
        return this.set({ phase: "detached", reason: typeof m.reason === "string" ? m.reason : undefined });
      case "error":
        this.gotError = true;
        this.stopTimers();
        // A guest came back too late: the server says what became of the session.
        if (this.o.auth && (m.errorCode === "session_over" || m.errorCode === "session_unknown")) return this.set({ phase: "ended", exitCode: null, reason: m.errorCode, problem: words(m) });
        if (m.errorCode === "session_ended" && this.snap.sessionId) {
          this.detachSocket();
          // A remembered session from an earlier visit that is gone: just start a fresh shell.
          if (!this.everOpen && !this.o.only) return this.restart();
          return this.set({ phase: "ended", exitCode: null, reason: typeof m.detail === "string" ? m.detail : "The session ended while you were away." });
        }
        return this.fail({ code: typeof m.errorCode === "string" ? m.errorCode : undefined, title: String(m.title ?? "The shell failed"), detail: typeof m.detail === "string" ? m.detail : undefined });
      default:
        return; // pong and anything newer
    }
  }

  private afterOpen() {
    // Re-send the size in case the window changed while we were away.
    this.control({ type: "resize", cols: this.o.cols, rows: this.o.rows });
    for (const b of this.pending) this.ws?.send(b);
    this.pending = [];
    this.pendingBytes = 0;
    if (this.o.ping > 0) this.pinger = setInterval(() => this.control({ type: "ping" }), this.o.ping);
  }

  private onClose(ev: { code: number; reason: string }) {
    this.ws = null;
    clearInterval(this.pinger);
    if (final.has(this.snap.phase) || this.gotError) return;
    if (!this.snap.sessionId) {
      return this.fail({
        code: "socket_closed",
        title: "Couldn't connect to the shell",
        detail: `The terminal socket closed before a session started (code ${ev.code}${ev.reason ? `: ${ev.reason}` : ""}). Check that the Kild server is running (sudo systemctl status kild); behind a reverse proxy, it must pass WebSocket upgrades for /v1 (the Upgrade and Connection headers).`,
      });
    }
    const now = (this.o.now ?? Date.now)();
    this.dropAt ??= now;
    if (now - this.dropAt >= this.o.window) {
      return this.fail({
        code: "reconnect_timeout",
        title: this.everOpen ? "Lost the connection to the shell" : "Couldn't connect to the shell",
        detail: !this.everOpen ? "The page works, but the terminal's connection never opened. A proxy or network in between probably blocks WebSockets: try another network, or tell whoever runs this Kild to let the Upgrade and Connection headers through." : `Reconnecting failed for ${Math.round(this.o.window / 1000)}s. Check your network, then press Reconnect. The shell keeps running on the server for terminal.reconnect_grace, so nothing is lost until then.`,
      });
    }
    const attempt = this.snap.attempt + 1;
    this.set({ phase: "reconnecting", attempt });
    this.retry = setTimeout(() => this.connect(), backoff(this.o.delays, attempt, this.o.random));
  }

  private fail(p: ShellProblem) {
    this.stopTimers();
    this.set({ phase: "error", problem: p });
  }

  private stopTimers() {
    clearTimeout(this.retry);
    clearInterval(this.pinger);
    this.retry = undefined;
    this.pinger = undefined;
  }

  private detachSocket() {
    const ws = this.ws;
    if (!ws) return;
    this.ws = null;
    ws.onmessage = ws.onclose = ws.onerror = ws.onopen = null;
    try {
      ws.close(1000, "client closed");
    } catch {
      // already closed
    }
  }

  private set(p: Partial<ShellSnapshot>) {
    this.snap = { ...this.snap, ...p };
    this.emit();
  }

  private emit() {
    this.o.onChange(this.snap);
  }
}

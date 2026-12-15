// LiveClient: the one multiplexed connection to GET /v1/live.
//
// - Topics are ref-counted: many components may subscribe to the same topic,
//   the server hears one Subscribe and one Unsubscribe.
// - Logged topics resume after a drop from the last seq seen (like SSE
//   Last-Event-ID). If the gap is too old the server answers Resync and the
//   registered handler refetches over REST before resubscribing from head_seq.
// - Reconnect uses exponential backoff with full jitter
//   (https://aws.amazon.com/blogs/architecture/exponential-backoff-and-jitter/),
//   reset by a successful Hello; `online` and tab focus reconnect at once.
// - Heartbeat: the server's Hello sets the ping interval; if nothing arrives
//   for ui.live.heartbeat_misses intervals the socket is presumed dead.
import type { Event, ServerFrame } from "@/gen/kild/live/v1/live_pb";
import { getSetting } from "@/settings/store";
import { decodeServer, encodeClient, type ClientFrameInit } from "./frames";
import type { LiveSocket } from "./socket";

export type LiveStatus = "connecting" | "open" | "reconnecting" | "offline";
export type { Event as LiveEvent };
export type ResyncHandler = (topics: string[], headSeq: number) => void | Promise<void>;

type Listener = () => void;

export interface LiveClientOptions {
  /** For tests: deterministic jitter. */
  random?: () => number;
}

const OPEN = 1;
/** Sampled topics: never in the event log, so they have no resume point (logs resume by line seq). */
const EPHEMERAL = /\.(metrics|wires|logs)$/;

export class LiveClient {
  status: LiveStatus = "connecting";
  /** Topics the server refused (permissions). */
  readonly denied = new Set<string>();
  serverVersion = "";
  connectionId = "";
  /** Round trip of the last ping, ms. */
  rttMs: number | null = null;

  private socket: LiveSocket | null = null;
  private ready = false; // Hello received on the current socket
  private started = false;
  private everOpened = false;
  private paused = false; // auth expired: wait for retry()
  private attempt = 0;
  private retryAfter = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | undefined;
  private heartbeatTimer: ReturnType<typeof setInterval> | undefined;
  private heartbeatMs = 0;
  private lastFrameAt = 0;
  private nextRef = 1;
  private readonly refs = new Map<string, number>();
  private readonly seqs = new Map<string, number>();
  private readonly pendingAcks = new Map<number, { topics: string[]; live: boolean }>();
  private readonly pendingUnsub = new Set<string>();
  private readonly handlers = new Set<{ prefix: string; f: (ev: Event) => void }>();
  private readonly statusListeners = new Set<Listener>();
  private readonly authListeners = new Set<Listener>();
  private resyncHandler: ResyncHandler | null = null;
  private readonly random: () => number;
  private readonly factory: () => LiveSocket;

  constructor(factory: () => LiveSocket, opts: LiveClientOptions = {}) {
    this.factory = factory;
    this.random = opts.random ?? Math.random;
  }

  // ---- lifecycle ----

  start(): void {
    if (this.started) return;
    this.started = true;
    if (typeof window !== "undefined") {
      window.addEventListener("online", this.onOnline);
      window.addEventListener("offline", this.onOffline);
      document.addEventListener("visibilitychange", this.onVisible);
    }
    this.connect();
  }

  stop(): void {
    if (!this.started) return;
    this.started = false;
    if (typeof window !== "undefined") {
      window.removeEventListener("online", this.onOnline);
      window.removeEventListener("offline", this.onOffline);
      document.removeEventListener("visibilitychange", this.onVisible);
    }
    clearTimeout(this.reconnectTimer);
    this.dropSocket(1000, "client stop");
    this.setStatus("connecting");
  }

  /** Reconnect now (the pill's "Retry now", after sign-in, on focus). */
  retry(): void {
    if (!this.started) return this.start();
    this.paused = false;
    this.attempt = 0;
    if (this.ready) return;
    this.dropSocket(4001, "retry");
    this.connect();
  }

  get connected(): boolean {
    return this.ready;
  }

  // ---- subscriptions ----

  /**
   * Subscribe while the returned function is not called. `fromSeq` resumes a
   * logged topic after that seq (pass the cached snapshot's seq).
   */
  subscribe(topics: string | string[], fromSeq?: number): () => void {
    const list = typeof topics === "string" ? [topics] : [...new Set(topics)];
    const fresh: string[] = [];
    for (const t of list) {
      const n = this.refs.get(t) ?? 0;
      this.refs.set(t, n + 1);
      this.pendingUnsub.delete(t);
      if (fromSeq && fromSeq > (this.seqs.get(t) ?? 0)) this.seqs.set(t, fromSeq);
      if (n === 0) fresh.push(t);
    }
    if (this.ready && fresh.length) this.sendSubscribes(fresh);
    let done = false;
    return () => {
      if (done) return;
      done = true;
      for (const t of list) {
        const n = (this.refs.get(t) ?? 1) - 1;
        if (n > 0) {
          this.refs.set(t, n);
          continue;
        }
        this.refs.delete(t);
        this.pendingUnsub.add(t);
      }
      // Deferred so an unmount + remount in the same tick (StrictMode, route
      // swaps) does not churn the server.
      queueMicrotask(this.flushUnsub);
    };
  }

  /** Listen to events whose topic starts with `prefix` ("" = all). */
  on(prefix: string, f: (ev: Event) => void): () => void {
    const h = { prefix, f };
    this.handlers.add(h);
    return () => this.handlers.delete(h);
  }

  /** Newest seq seen on a logged topic (0 if none). */
  lastSeq(topic: string): number {
    return this.seqs.get(topic) ?? 0;
  }

  /** Topics currently subscribed. */
  topics(): string[] {
    return [...this.refs.keys()];
  }

  setResyncHandler(f: ResyncHandler): () => void {
    this.resyncHandler = f;
    return () => {
      if (this.resyncHandler === f) this.resyncHandler = null;
    };
  }

  /** Fires when the server ends the connection because the session expired. */
  onAuthExpired(f: Listener): () => void {
    this.authListeners.add(f);
    return () => this.authListeners.delete(f);
  }

  subscribeStatus = (f: Listener): (() => void) => {
    this.statusListeners.add(f);
    return () => this.statusListeners.delete(f);
  };

  getStatus = (): LiveStatus => this.status;

  // ---- connection ----

  private connect(): void {
    clearTimeout(this.reconnectTimer);
    if (!this.started) return;
    if (isOffline()) return this.setStatus("offline");
    this.setStatus(this.everOpened ? "reconnecting" : "connecting");
    let s: LiveSocket;
    try {
      s = this.factory();
    } catch (err) {
      console.warn("[live] cannot open socket", err);
      return this.scheduleReconnect();
    }
    s.binaryType = "arraybuffer";
    this.socket = s;
    this.ready = false;
    this.lastFrameAt = Date.now();
    s.onmessage = (ev) => {
      if (this.socket !== s) return;
      this.lastFrameAt = Date.now();
      const bytes = toBytes(ev.data);
      if (!bytes) return;
      let frame: ServerFrame;
      try {
        frame = decodeServer(bytes);
      } catch (err) {
        console.warn("[live] bad frame", err);
        return;
      }
      this.handle(frame);
    };
    s.onclose = () => {
      if (this.socket !== s) return;
      this.socket = null;
      this.onClosed();
    };
    s.onerror = () => {
      // onclose follows; nothing to do here.
    };
  }

  private onClosed(): void {
    this.ready = false;
    clearInterval(this.heartbeatTimer);
    if (!this.started) return;
    if (this.paused) return this.setStatus("connecting");
    this.scheduleReconnect();
  }

  private scheduleReconnect(): void {
    clearTimeout(this.reconnectTimer);
    if (!this.started || this.paused) return;
    if (isOffline()) return this.setStatus("offline");
    this.setStatus(this.everOpened ? "reconnecting" : "connecting");
    const base = getSetting("ui.live.reconnect_min");
    const cap = getSetting("ui.live.reconnect_max");
    const delay = this.retryAfter > 0 ? this.retryAfter : this.random() * Math.min(cap, base * 2 ** this.attempt);
    this.retryAfter = 0;
    this.attempt++;
    this.reconnectTimer = setTimeout(() => this.connect(), delay);
  }

  /** Detach and close the current socket without triggering a reconnect. */
  private dropSocket(code: number, reason: string): void {
    const s = this.socket;
    this.socket = null;
    this.ready = false;
    clearInterval(this.heartbeatTimer);
    if (!s) return;
    s.onmessage = s.onclose = s.onerror = s.onopen = null;
    try {
      s.close(code, reason);
    } catch {
      // already closed
    }
  }

  private send(frame: ClientFrameInit): void {
    const s = this.socket;
    if (!s || s.readyState !== OPEN) return;
    try {
      s.send(encodeClient(frame));
    } catch (err) {
      console.warn("[live] send failed", err);
    }
  }

  private sendSubscribes(topics: string[]): void {
    // One Subscribe per distinct resume point (from_seq is per frame).
    const groups = new Map<number, string[]>();
    for (const t of topics) {
      const seq = this.seqs.get(t) ?? 0;
      const g = groups.get(seq);
      if (g) g.push(t);
      else groups.set(seq, [t]);
    }
    for (const [seq, ts] of groups) {
      const ref = this.nextRef++;
      this.pendingAcks.set(ref, { topics: ts, live: !seq });
      this.send({ ref, msg: { case: "subscribe", value: { topics: ts, fromSeq: BigInt(seq) } } });
    }
  }

  private flushUnsub = (): void => {
    const ts = [...this.pendingUnsub].filter((t) => !this.refs.has(t));
    this.pendingUnsub.clear();
    if (!ts.length) return;
    for (const t of ts) {
      this.denied.delete(t);
      this.seqs.delete(t); // nobody holds its events now; a later subscriber brings its own resume point
    }
    if (this.ready) this.send({ ref: 0, msg: { case: "unsubscribe", value: { topics: ts } } });
  };

  private startHeartbeat(ms: number): void {
    clearInterval(this.heartbeatTimer);
    this.heartbeatMs = ms;
    if (!ms) return;
    this.heartbeatTimer = setInterval(() => {
      const misses = getSetting("ui.live.heartbeat_misses");
      if (Date.now() - this.lastFrameAt > misses * this.heartbeatMs) {
        console.warn("[live] heartbeat timeout, reconnecting");
        this.dropSocket(4000, "heartbeat timeout");
        this.onClosed();
        return;
      }
      this.send({ ref: 0, msg: { case: "ping", value: { clientTimeMs: BigInt(Date.now()) } } });
    }, ms);
  }

  // ---- frames ----

  private handle(frame: ServerFrame): void {
    const m = frame.msg;
    switch (m.case) {
      case "hello":
        this.ready = true;
        this.everOpened = true;
        this.attempt = 0;
        this.serverVersion = m.value.serverVersion;
        this.connectionId = m.value.connectionId;
        this.startHeartbeat(m.value.heartbeatMs);
        this.pendingAcks.clear();
        if (this.refs.size) this.sendSubscribes([...this.refs.keys()]);
        this.setStatus("open");
        return;
      case "ack": {
        const sent = this.pendingAcks.get(m.value.ref);
        const topics = sent?.topics ?? [];
        this.pendingAcks.delete(m.value.ref);
        // A topic subscribed live (nothing seen yet) still needs a resume point, or a drop would lose
        // what happened on it meanwhile: it hears every event after the ack's head_seq.
        const head = Number(m.value.headSeq);
        if (sent?.live && head)
          for (const t of topics) if (!EPHEMERAL.test(t) && !m.value.denied.includes(t) && head > (this.seqs.get(t) ?? 0)) this.seqs.set(t, head);
        if (!m.value.ok) console.warn(`[live] subscribe refused: ${m.value.error}`, topics);
        for (const t of topics) this.denied.delete(t);
        if (m.value.denied.length) {
          console.warn("[live] topics denied", m.value.denied);
          for (const t of m.value.denied) this.denied.add(t);
        }
        if (!m.value.ok || m.value.denied.length || topics.length) this.emitStatus();
        return;
      }
      case "batch":
        for (const ev of m.value.events) this.dispatch(ev);
        return;
      case "pong":
        this.rttMs = Date.now() - Number(m.value.clientTimeMs);
        if (m.value.serverTimeMs > 0n) clockOffset = Number(m.value.serverTimeMs) -(Number(m.value.clientTimeMs) + this.rttMs / 2);
        return;
      case "resync":
        void this.resync(m.value.topics, Number(m.value.headSeq), m.value.reason);
        return;
      case "goodbye":
        this.retryAfter = m.value.retryAfterMs;
        if (m.value.reason === "auth_expired") {
          this.paused = true;
          this.authListeners.forEach((f) => f());
        }
        return;
    }
  }

  private dispatch(ev: Event): void {
    // Only logged events move the resume point: log lines carry their own seqs (microsecond
    // times), which the server would read as a from_seq far past its head and end the
    // subscription with an "ahead" resync. A log resubscribe gets the recent lines again;
    // the log store skips the ones it holds.
    const seq = Number(ev.seq);
    if (seq > (this.seqs.get(ev.topic) ?? 0)) this.seqs.set(ev.topic, seq);
    for (const h of this.handlers) {
      if (!ev.topic.startsWith(h.prefix)) continue;
      try {
        h.f(ev);
      } catch (err) {
        console.error("[live] handler failed", ev.topic, ev.kind, err);
      }
    }
  }

  private async resync(topics: string[], headSeq: number, reason: string): Promise<void> {
    console.warn(`[live] resync ${topics.join(", ")}: ${reason || "gap too old"}`);
    try {
      await this.resyncHandler?.(topics, headSeq);
    } catch (err) {
      console.warn("[live] resync refetch failed", err);
    }
    const still = topics.filter((t) => this.refs.has(t));
    for (const t of still) this.seqs.set(t, headSeq);
    if (this.ready && still.length) this.sendSubscribes(still);
  }

  // ---- status ----

  private setStatus(s: LiveStatus): void {
    if (this.status === s) return;
    this.status = s;
    this.emitStatus();
  }

  private emitStatus(): void {
    this.statusListeners.forEach((f) => f());
  }

  private onOnline = (): void => {
    if (this.ready) this.setStatus("open");
    else this.retry();
  };

  private onOffline = (): void => {
    this.setStatus("offline");
  };

  private onVisible = (): void => {
    if (document.visibilityState === "visible" && !this.ready && !this.paused) this.retry();
  };
}

function isOffline(): boolean {
  return typeof navigator !== "undefined" && navigator.onLine === false;
}

function toBytes(data: unknown): Uint8Array | null {
  if (data instanceof Uint8Array) return data;
  if (data instanceof ArrayBuffer) return new Uint8Array(data);
  if (ArrayBuffer.isView(data)) return new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
  console.warn("[live] ignoring non-binary frame");
  return null;
}

// The app's one client, set by app/boot.ts.
let current: LiveClient | null = null;

// Server clock minus this browser's, from the last pong (NTP-style: half the round trip each way).
let clockOffset = 0;
/** Now on the server's clock: live timers count from server timestamps (log lines) without the browser's drift. */
export function serverNow(): number {
  return Date.now() + clockOffset;
}

export function setLiveClient(c: LiveClient): void {
  current = c;
}

export function liveClient(): LiveClient | null {
  return current;
}

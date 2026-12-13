// An in-browser stand-in for the /v1/live WebSocket. Frames cross it as real
// protobuf bytes (encodeServer / decodeClient), asynchronously and in order,
// so the client's whole decode path runs exactly as in production.
import type { ClientFrame, Event } from "@/gen/kild/live/v1/live_pb";
import { decodeClient, encodeServer, type ServerFrameInit } from "@/live/frames";
import type { LiveSocket } from "@/live/socket";

export interface MockHub {
  attach(s: MockSocket): void;
  detach(s: MockSocket): void;
  receive(s: MockSocket, f: ClientFrame): void;
}

let nextConn = 1;

export class MockSocket implements LiveSocket {
  binaryType = "arraybuffer";
  readyState = 0;
  onopen: ((ev?: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  onerror: ((ev?: unknown) => void) | null = null;

  readonly id = `conn_${nextConn++}`;
  /** Topics this connection receives. */
  readonly subs = new Set<string>();
  /** Metric topics already backfilled on this connection. */
  readonly backfilled = new Set<string>();
  private outbox: Event[] = [];
  private flushQueued = false;
  private readonly hub: MockHub;

  constructor(hub: MockHub, openDelayMs = 40) {
    this.hub = hub;
    setTimeout(() => {
      if (this.readyState !== 0) return;
      this.readyState = 1;
      this.onopen?.();
      this.hub.attach(this);
    }, openDelayMs);
  }

  send(data: Uint8Array): void {
    if (this.readyState !== 1) throw new Error("socket is not open");
    const frame = decodeClient(data);
    setTimeout(() => {
      if (this.readyState === 1) this.hub.receive(this, frame);
    }, 0);
  }

  close(code = 1000, reason = ""): void {
    this.end(code, reason);
  }

  // ---- server side ----

  /** Sends one frame (encoded now, delivered on a later task, in order). */
  frame(init: ServerFrameInit): void {
    if (this.readyState !== 1) return;
    this.flush(); // keep events queued before this frame ahead of it
    const bytes = encodeServer(init);
    setTimeout(() => {
      if (this.readyState === 1) this.onmessage?.({ data: bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) });
    }, 0);
  }

  /** Queues an event; events queued in the same task go out as one Batch. */
  event(ev: Event): void {
    if (this.readyState !== 1) return;
    this.outbox.push(ev);
    if (this.flushQueued) return;
    this.flushQueued = true;
    queueMicrotask(() => this.flush());
  }

  private flush(): void {
    this.flushQueued = false;
    if (!this.outbox.length) return;
    const events = this.outbox;
    this.outbox = [];
    this.frame({ msg: { case: "batch", value: { events } } });
  }

  /** Closes from either side. */
  end(code: number, reason: string): void {
    if (this.readyState >= 2) return;
    this.readyState = 3;
    this.outbox = [];
    this.hub.detach(this);
    setTimeout(() => this.onclose?.({ code, reason }), 0);
  }
}

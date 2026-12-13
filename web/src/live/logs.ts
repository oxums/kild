// Log lines per resource, in ring buffers OUTSIDE the query cache (docs/12-ui-ux.md).
// Capacity is ui.live.log_buffer lines per resource.
import { useSyncExternalStore } from "react";
import { getSetting, subscribeSetting } from "@/settings/store";
import { RingBuffer } from "./ring";

export interface LogEntry {
  seq: number;
  timeMs: number;
  stream: "stdout" | "stderr" | "build" | "system" | (string & {});
  text: string;
  deploymentId: string;
  /** Set when the line belongs to a trace (OTLP logs, or JSON lines with trace_id): links to the trace view. */
  traceId?: string;
  spanId?: string;
}

type Listener = () => void;

class LogStore {
  private rings = new Map<string, RingBuffer<LogEntry>>();
  private listeners = new Map<string, Set<Listener>>();

  constructor() {
    subscribeSetting("ui.live.log_buffer", () => {
      const cap = getSetting("ui.live.log_buffer");
      for (const [id, r] of this.rings) {
        r.resize(cap);
        this.emit(id);
      }
    });
  }

  buffer(resourceId: string): RingBuffer<LogEntry> {
    let r = this.rings.get(resourceId);
    if (!r) this.rings.set(resourceId, (r = new RingBuffer<LogEntry>(getSetting("ui.live.log_buffer"))));
    return r;
  }

  /** Appends lines, skipping any already held (replays after a reconnect resend them). */
  append(resourceId: string, lines: readonly LogEntry[]): void {
    if (!lines.length) return;
    const r = this.buffer(resourceId);
    const last = r.last()?.seq ?? 0;
    const fresh = last ? lines.filter((l) => !l.seq || l.seq > last) : lines;
    if (!fresh.length) return;
    r.pushMany(fresh);
    this.emit(resourceId);
  }

  clear(resourceId: string): void {
    this.rings.get(resourceId)?.clear();
    this.emit(resourceId);
  }

  subscribe(resourceId: string, f: Listener): () => void {
    let set = this.listeners.get(resourceId);
    if (!set) this.listeners.set(resourceId, (set = new Set()));
    set.add(f);
    return () => set.delete(f);
  }

  private emit(resourceId: string): void {
    this.listeners.get(resourceId)?.forEach((f) => f());
  }
}

export const logStore = new LogStore();

/**
 * The resource's log ring and a version that changes on every append. Read
 * lines with `ring.at(k)` / `ring.size` (virtualised lists) or `ring.toArray()`.
 * Subscribe to the topic with `useTopic(\`resource.${id}.logs\`)`.
 */
export function useLogLines(resourceId: string): { ring: RingBuffer<LogEntry>; version: number } {
  const ring = logStore.buffer(resourceId);
  const version = useSyncExternalStore(
    (f) => logStore.subscribe(resourceId, f),
    () => ring.version,
  );
  return { ring, version };
}

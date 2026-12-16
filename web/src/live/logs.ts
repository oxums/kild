// Log lines per resource, in ring buffers OUTSIDE the query cache (docs/12-ui-ux.md).
// Capacity is ui.live.log_buffer lines per resource.
import { useSyncExternalStore } from "react";
import { getSetting, subscribeSetting } from "@/settings/store";
import type { Span } from "@/logs/colorize";
import { withAnsi } from "@/logs/ansi";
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
  /** The line's [kild:…] marker without brackets ("step", "red", "estimated_wait:30"…), taken out of text by the server. */
  marker?: string;
  /** Colours from the line's ANSI escape codes, which are taken out of text on arrival (logs/ansi.ts). */
  ansi?: Span[];
}

type Listener = () => void;

class LogStore {
  private rings = new Map<string, RingBuffer<LogEntry>>();
  private snaps = new Map<string, { version: number; lines: readonly LogEntry[] }>();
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
    r.pushMany(fresh.map(withAnsi));
    this.emit(resourceId);
  }

  clear(resourceId: string): void {
    this.rings.get(resourceId)?.clear();
    this.emit(resourceId);
  }

  /** The ring's lines as an immutable array that is the same object until the ring changes. */
  snapshot(resourceId: string): readonly LogEntry[] {
    const r = this.buffer(resourceId);
    const s = this.snaps.get(resourceId);
    if (s?.version === r.version) return s.lines;
    const lines = r.toArray();
    this.snaps.set(resourceId, { version: r.version, lines });
    return lines;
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
export function useLogLines(resourceId: string): { lines: readonly LogEntry[] } {
  // A new array per change, not a mutable ring plus a version number: the React Compiler
  // memoises on what a callback reads, so a memo over the ring never saw new lines and the
  // log view sat on "Waiting for output" until something else (a tab switch) re-ran it.
  const lines = useSyncExternalStore(
    (f) => logStore.subscribe(resourceId, f),
    () => logStore.snapshot(resourceId),
  );
  return { lines };
}

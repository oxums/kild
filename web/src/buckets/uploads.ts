// The upload queue, modelled on Dropbox's and Google Drive's upload trays:
// files wait in a queue and go up a few at a time (ui.buckets.upload_concurrency),
// each with its own progress, cancel and retry; the total is weighted by bytes,
// not files, so one big file doesn't make the bar lie. One queue per bucket,
// outside React, so uploads keep going when the panel closes.
import { useSyncExternalStore } from "react";

export type UploadState = "queued" | "uploading" | "done" | "failed" | "cancelled";

export interface UploadItem {
  id: string;
  key: string;
  name: string;
  size: number;
  sent: number;
  state: UploadState;
  error?: string;
  file: Blob;
}

export type Uploader = (item: UploadItem, signal: AbortSignal, onProgress: (sent: number) => void) => Promise<void>;

export interface QueueTotals {
  /** Files not cancelled. */
  files: number;
  done: number;
  failed: number;
  active: number;
  bytes: number;
  sent: number;
}

let seq = 0;

export class UploadQueue {
  items: UploadItem[] = [];
  private ctrl = new Map<string, AbortController>();
  private listeners = new Set<() => void>();
  private snapshot: UploadItem[] = [];

  constructor(
    private upload: Uploader,
    private concurrency: () => number,
    private onSettled?: (item: UploadItem) => void,
    private errorText: (e: unknown) => string = (e) => (e instanceof Error ? e.message : String(e)),
  ) {}

  subscribe = (f: () => void) => {
    this.listeners.add(f);
    return () => this.listeners.delete(f);
  };

  /** A new array on every change (for useSyncExternalStore). */
  get = () => this.snapshot;

  private emit() {
    this.snapshot = [...this.items];
    this.listeners.forEach((f) => f());
  }

  private patch(id: string, p: Partial<UploadItem>) {
    this.items = this.items.map((x) => (x.id === id ? { ...x, ...p } : x));
    this.emit();
  }

  add(files: { file: Blob; key: string; name?: string }[]): string[] {
    const added = files.map((f) => ({ id: `up${++seq}`, key: f.key, name: f.name ?? f.key.slice(f.key.lastIndexOf("/") + 1), size: f.file.size, sent: 0, state: "queued" as const, file: f.file }));
    // A key already queued or uploading is replaced: the newest drop wins, like a file copy.
    for (const a of added) {
      const old = this.items.find((x) => x.key === a.key && (x.state === "queued" || x.state === "uploading"));
      if (old) this.cancel(old.id);
    }
    this.items = [...this.items, ...added];
    this.emit();
    this.pump();
    return added.map((a) => a.id);
  }

  private pump() {
    const max = Math.max(1, Math.floor(this.concurrency()));
    let running = this.items.filter((x) => x.state === "uploading").length;
    for (const it of this.items) {
      if (running >= max) break;
      if (it.state !== "queued") continue;
      running++;
      void this.run(it.id);
    }
  }

  private async run(id: string) {
    const c = new AbortController();
    this.ctrl.set(id, c);
    this.patch(id, { state: "uploading", sent: 0, error: undefined });
    const item = this.items.find((x) => x.id === id)!;
    try {
      await this.upload(item, c.signal, (sent) => {
        if (!c.signal.aborted) this.patch(id, { sent: Math.min(sent, item.size) });
      });
      if (!c.signal.aborted) this.patch(id, { state: "done", sent: item.size });
    } catch (e) {
      if (!c.signal.aborted) this.patch(id, { state: "failed", error: this.errorText(e) });
    } finally {
      this.ctrl.delete(id);
      const now = this.items.find((x) => x.id === id);
      if (now && now.state !== "uploading") this.onSettled?.(now);
      this.pump();
    }
  }

  cancel(id: string) {
    const it = this.items.find((x) => x.id === id);
    if (!it || (it.state !== "queued" && it.state !== "uploading")) return;
    this.ctrl.get(id)?.abort();
    this.patch(id, { state: "cancelled" });
  }

  cancelAll() {
    for (const it of this.items) this.cancel(it.id);
  }

  retry(id: string) {
    const it = this.items.find((x) => x.id === id);
    if (!it || (it.state !== "failed" && it.state !== "cancelled")) return;
    this.patch(id, { state: "queued", sent: 0, error: undefined });
    this.pump();
  }

  /** Re-sends only what failed; finished files are never uploaded twice. */
  retryFailed() {
    for (const it of this.items) if (it.state === "failed") this.patch(it.id, { state: "queued", sent: 0, error: undefined });
    this.pump();
  }

  /** Forgets finished and cancelled rows (the tray's Clear). */
  clearFinished() {
    this.items = this.items.filter((x) => x.state === "queued" || x.state === "uploading" || x.state === "failed");
    this.emit();
  }

  get busy() {
    return this.items.some((x) => x.state === "queued" || x.state === "uploading");
  }
}

export function totals(items: UploadItem[]): QueueTotals {
  const live = items.filter((x) => x.state !== "cancelled");
  return {
    files: live.length,
    done: live.filter((x) => x.state === "done").length,
    failed: live.filter((x) => x.state === "failed").length,
    active: live.filter((x) => x.state === "uploading" || x.state === "queued").length,
    bytes: live.reduce((n, x) => n + x.size, 0),
    sent: live.reduce((n, x) => n + (x.state === "done" ? x.size : x.sent), 0),
  };
}

export function useQueue(q: UploadQueue | null): UploadItem[] {
  return useSyncExternalStore(q?.subscribe ?? noop, q?.get ?? none);
}
const noop = () => () => {};
const EMPTY: UploadItem[] = [];
const none = () => EMPTY;

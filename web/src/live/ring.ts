// Fixed-capacity ring buffer for log lines: O(1) push, oldest dropped first.
// `version` increments on every change so React can subscribe cheaply.

export class RingBuffer<T> {
  private buf: (T | undefined)[];
  private head = 0; // next write index
  private len = 0;
  version = 0;

  constructor(capacity: number) {
    this.buf = new Array<T | undefined>(Math.max(1, Math.floor(capacity)));
  }

  get capacity(): number {
    return this.buf.length;
  }

  get size(): number {
    return this.len;
  }

  push(item: T): void {
    this.buf[this.head] = item;
    this.head = (this.head + 1) % this.buf.length;
    if (this.len < this.buf.length) this.len++;
    this.version++;
  }

  pushMany(items: readonly T[]): void {
    if (!items.length) return;
    const cap = this.buf.length;
    // Only the newest `cap` items can survive.
    for (let i = Math.max(0, items.length - cap); i < items.length; i++) {
      this.buf[this.head] = items[i];
      this.head = (this.head + 1) % cap;
      if (this.len < cap) this.len++;
    }
    this.version++;
  }

  /** The k-th oldest item (0 ≤ k < size); negative k counts from the newest. */
  at(k: number): T | undefined {
    if (k < 0) k += this.len;
    if (k < 0 || k >= this.len) return undefined;
    const cap = this.buf.length;
    return this.buf[(this.head - this.len + k + cap) % cap];
  }

  last(): T | undefined {
    return this.at(-1);
  }

  /** Oldest first. */
  toArray(): T[] {
    const out = new Array<T>(this.len);
    for (let k = 0; k < this.len; k++) out[k] = this.at(k) as T;
    return out;
  }

  clear(): void {
    this.buf = new Array<T | undefined>(this.buf.length);
    this.head = 0;
    this.len = 0;
    this.version++;
  }

  /** Change capacity, keeping the newest items. */
  resize(capacity: number): void {
    capacity = Math.max(1, Math.floor(capacity));
    if (capacity === this.buf.length) return;
    const keep = this.toArray().slice(-capacity);
    this.buf = new Array<T | undefined>(capacity);
    this.head = 0;
    this.len = 0;
    this.pushMany(keep);
    this.version++;
  }
}

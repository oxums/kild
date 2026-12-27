// Graphs under each other share one time axis only when their plots start at
// the same x: every member says how wide its y labels are, and all take the
// widest. A width that changes redraws the others before the next paint.
/** Space right of the plot, in px, the same in every graph. */
export const PLOT_PAD = 6;

export class AxisGroup {
  private widths = new Map<object, number>();
  private redraws = new Map<object, () => unknown>();
  private queued = false;

  get width(): number {
    return Math.max(0, ...this.widths.values());
  }

  join(member: object, redraw: () => unknown): () => void {
    this.redraws.set(member, redraw);
    return () => {
      this.redraws.delete(member);
      if (this.widths.delete(member)) this.changed();
    };
  }

  /** What `member` needs; answers what it gets. */
  fit(member: object, need: number): number {
    const before = this.width;
    this.widths.set(member, need);
    if (this.width !== before) this.changed();
    return this.width;
  }

  private changed() {
    if (this.queued) return;
    this.queued = true;
    queueMicrotask(() => {
      this.queued = false;
      for (const redraw of this.redraws.values()) redraw();
    });
  }
}

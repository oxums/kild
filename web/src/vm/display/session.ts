// One look at a machine's screen: opening it, connecting again when the
// connection breaks, giving way when somebody else takes it over, and letting
// go of it in a tab that nobody sees. Without React, so it can be tested
// (session.test.ts); DisplayPage shows its state.
import { ApiError } from "@/api/api";
import { goneOf, noPicture, pause, type Problem } from "./logic";
import type { ScreenViewer, ViewerEnd } from "./viewer";

export type Phase =
  | "idle" // not asked to: the machine is off, or the page just opened
  | "connecting"
  | "open"
  | "reconnecting"
  | "away" // let go of in the background
  | "busy" // somebody has it
  | "moved" // somebody took it
  | "failed";

export interface DisplayState {
  phase: Phase;
  problem?: Problem;
  /** Who took it over; undefined: you, in another window. */
  by?: string;
}

export interface SessionOptions {
  open(how: { takeOver?: boolean; resume?: string }): Promise<string>;
  viewer(session: string, on: { onPicture(): void; onEnd(e: ViewerEnd): void }): Promise<ScreenViewer>;
  change(s: DisplayState): void;
  /** ms before the first try to connect again. */
  retry(): number;
}

/** Tries before what a restart does too ("the machine is off", no picture) is shown as a problem. */
const PATIENCE = 5;

export class DisplaySession {
  state: DisplayState = { phase: "idle" };
  viewer?: ScreenViewer;
  private o: SessionOptions;
  /** Goes up with every start and stop, so that a late answer knows it is one. */
  private run = 0;
  private timer?: ReturnType<typeof setTimeout>;
  private last?: string;
  /** The request on its way: the server knows its session before this page does. */
  private opening: Promise<unknown> = Promise.resolve();
  private seen = false;
  private tries = 0;
  /** Connections that ended since the last picture. */
  private blind = 0;

  constructor(o: SessionOptions) {
    this.o = o;
  }

  private set(s: DisplayState) {
    this.state = s;
    this.o.change(s);
  }
  private drop() {
    this.run++;
    clearTimeout(this.timer);
    this.viewer?.close();
    this.viewer = undefined;
  }

  /** Connects, or connects anew. */
  async connect(takeOver = false) {
    this.drop();
    const run = this.run;
    this.set({ phase: this.seen ? "reconnecting" : "connecting" });
    try {
      await this.opening.catch(() => {});
      if (run !== this.run) return;
      const opening = this.o.open({ takeOver: takeOver || undefined, resume: this.last });
      this.opening = opening;
      const session = await opening;
      this.last = session; // also when nobody wants it any more: the next one takes its place
      if (run !== this.run) return;
      const v = await this.o.viewer(session, {
        onPicture: () => {
          if (run !== this.run) return;
          this.seen = true;
          this.tries = this.blind = 0;
          if (this.state.phase !== "open") this.set({ phase: "open" });
        },
        onEnd: (e) => run === this.run && this.ended(e),
      });
      if (run !== this.run) return v.close();
      this.viewer = v;
    } catch (e) {
      if (run === this.run) this.refused(e);
    }
  }

  private again() {
    this.drop();
    this.set({ phase: this.seen ? "reconnecting" : "connecting" });
    this.timer = setTimeout(() => void this.connect(), pause(this.o.retry(), ++this.tries));
  }

  private ended(e: ViewerEnd) {
    const g = goneOf(e);
    if (g.kind === "again" && ++this.blind <= PATIENCE) return this.again();
    this.drop();
    this.last = undefined;
    this.blind = 0;
    this.set(g.kind === "moved" ? { phase: "moved", by: g.by } : { phase: "failed", problem: g.kind === "again" ? noPicture(e) : g.problem });
  }

  private refused(e: unknown) {
    const known = e instanceof ApiError;
    const problem = known ? { title: e.message, text: e.detail ?? "" } : { title: "The screen could not be opened", text: `${e instanceof Error ? e.message : String(e)}. Reload the page. If Kild was just updated, the old page is missing a part.` };
    if (known && e.code === "display_in_use") return this.set({ phase: "busy", problem });
    // A machine that restarts answers these for a moment.
    const passing = known && (e.code === "vm_off" || e.code === "vm_failed") && this.seen && this.tries < PATIENCE;
    const down = known && e.code !== "vm_failed" && (e.status === 0 || e.status === 429 || e.status >= 500);
    if (passing || down) return this.again();
    this.set({ phase: "failed", problem });
  }

  /** Lets go of the screen; the last picture stays. */
  stop(phase: "idle" | "away" = "idle") {
    this.drop();
    this.tries = this.blind = 0;
    this.set({ phase });
  }
}

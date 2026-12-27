// Our own small terminal interface (D45): the Shell tab only talks to this, so
// wterm (a Vercel Labs experiment) can be swapped for another emulator by
// writing one more implementation. The wterm one is in wterm.ts, loaded lazily
// so the WASM core stays out of the main bundle.

export interface TerminalOptions {
  fontSize: number;
  lineHeight: number;
  scrollback: number;
  cursorBlink: boolean;
  renderer: "dom" | "webgl";
  /** Accessible name of the input. */
  label: string;
  onData(data: string): void;
  /** The grid size changed (fit to the container). */
  onResize(cols: number, rows: number): void;
  onTitle?(title: string): void;
  onSearch?(s: { matches: number; current: number }): void;
  /** Text was selected with the pointer (for copy-on-select). */
  onSelect?(text: string): void;
}

export interface TerminalView {
  readonly cols: number;
  readonly rows: number;
  write(data: string | Uint8Array): void;
  focus(): void;
  /** Re-measures the container and resizes the grid to fill it. */
  fit(): void;
  selection(): string | null;
  selectAll(): Promise<void>;
  /** Clears the screen and the scrollback locally. */
  clear(): void;
  search(query: string, caseSensitive?: boolean): void;
  findNext(): void;
  findPrevious(): void;
  clearSearch(): void;
  /** A full-screen program (less, vim) asked for the other form of the arrow keys. */
  appCursor?(): boolean;
  dispose(): void;
}

export type TerminalFactory = (el: HTMLElement, o: TerminalOptions) => Promise<TerminalView>;

/** The default implementation (wterm), loaded on first use. */
export const openTerminal: TerminalFactory = async (el, o) => (await import("./wterm")).openWterm(el, o);

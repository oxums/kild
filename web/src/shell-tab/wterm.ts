// The wterm implementation of TerminalView (D45). Only this file knows wterm.
import { WTerm } from "@wterm/dom";
import "@wterm/dom/src/terminal.css";
import "./terminal.css";
import type { TerminalOptions, TerminalView } from "./terminal";

export async function openWterm(el: HTMLElement, o: TerminalOptions): Promise<TerminalView> {
  el.style.setProperty("--term-font-size", `${o.fontSize}px`);
  el.style.setProperty("--term-line-height", String(o.lineHeight));
  el.setAttribute("aria-label", o.label);
  el.dataset.keepsKeys = ""; // Alt and its double tap are the shell's (shell/hotkeys.ts)
  const t = new WTerm(el, {
    autoResize: true, // wterm's own ResizeObserver fits the grid to the container
    scrollbackLines: o.scrollback,
    cursorBlink: o.cursorBlink,
    renderer: o.renderer,
    onData: o.onData,
    onResize: o.onResize,
    onTitle: o.onTitle,
    onSearchChange: (s) => o.onSearch?.({ matches: s.count, current: s.activeIndex + 1 }),
  });
  await t.init();
  // The mono web font may arrive after the first measure; re-fit once it has.
  void document.fonts?.ready.then(() => t.fit());
  const onUp = () => {
    const s = t.getSelectionText();
    if (s) o.onSelect?.(s);
  };
  el.addEventListener("mouseup", onUp);
  return {
    get cols() {
      return t.cols;
    },
    get rows() {
      return t.rows;
    },
    write: (d) => t.write(d),
    focus: () => t.focus(),
    fit: () => t.fit(),
    selection: () => t.getSelectionText(),
    selectAll: async () => void (await t.selectAll()),
    clear: () => t.write("\x1b[3J\x1b[2J\x1b[H"),
    search: (q, cs) => (q ? t.search(q, { caseSensitive: cs }) : t.clearSearch()),
    findNext: () => void t.findNext(),
    findPrevious: () => void t.findPrevious(),
    clearSearch: () => t.clearSearch(),
    appCursor: () => !!t.bridge?.cursorKeysApp(),
    dispose: () => {
      el.removeEventListener("mouseup", onUp);
      t.destroy();
    },
  };
}

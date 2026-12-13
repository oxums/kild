// Folds progress output the way a terminal redraws it. Tools that write to a pipe
// (mise, cargo, pip, npm) print a fresh progress line every few seconds, so a
// build log fills with near-copies; each one replaces the earlier line of the
// same shape (digits and bar characters masked) instead.

interface Foldable {
  text: string;
  stream: string;
  deploymentId: string;
}

const BAR = /[█▉▊▋▌▍▎▏▓▒░■□#=>-]{4,}/gu;
// A bar, a rate, a percentage or "3/10" next to an elapsed time: what progress lines carry.
const PROGRESS = /[█▓▒░■]|\d+(?:\.\d+)?\s*(?:[kMG]i?B\/s|%)|\b\d+\/\d+\b.*\b\d+(?:\.\d+)?s\b/u;

const shape = (t: string) => t.replace(BAR, "▮").replace(/\d+/g, "#").replace(/\s+/g, " ").trim();

// shortcut: looks back a fixed 8 lines for the same shape, enough for multi-line progress blocks; make it a setting if a tool draws taller ones.
const WINDOW = 8;

export function foldProgress<T extends Foldable>(lines: readonly T[]): T[] {
  const out: T[] = [];
  const shapes: (string | null)[] = [];
  for (const l of lines) {
    const s = PROGRESS.test(l.text) ? shape(l.text) : null;
    let at = -1;
    if (s !== null)
      for (let i = out.length - 1; i >= Math.max(0, out.length - WINDOW); i--)
        if (shapes[i] === s && out[i]!.stream === l.stream && out[i]!.deploymentId === l.deploymentId) {
          at = i;
          break;
        }
    if (at >= 0) out[at] = l;
    else {
      out.push(l);
      shapes.push(s);
    }
  }
  return out;
}

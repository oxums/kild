// ANSI escape codes in log lines (Spring Boot, mc-image-helper, npm, cargo…):
// SGR colours become tinted spans in theme tokens, every other escape is
// dropped, so search, copy and download see plain text.
import type { LogEntry } from "@/live/logs";
import type { Span } from "./colorize";

// CSI (ESC [ … final), OSC (ESC ] … BEL or ESC \), and two-byte escapes.
// oxlint-disable-next-line no-control-regex -- matching escape codes is the point
const ESC = /\x1b\[([0-9;:?]*)([@-~])|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b[@-Z\\-_]?/g;

// Index = ANSI colour 0–7; bright variants (90–97, 1 + 30–37) reuse them.
const COLOURS = [
  "text-fg-faint",
  "text-crashed",
  "text-live",
  "text-warning",
  "text-accent",
  "text-ram",
  "text-[color-mix(in_oklab,var(--color-accent),var(--color-live))]",
  "text-fg",
];

interface Pen {
  fg?: number;
  bold?: boolean;
  dim?: boolean;
}

function sgr(pen: Pen, args: string): Pen {
  const p = { ...pen };
  const n = args === "" ? [0] : args.split(/[;:]/).map((x) => Number(x) || 0);
  for (let i = 0; i < n.length; i++) {
    const c = n[i]!;
    if (c === 0) {
      p.fg = undefined;
      p.bold = p.dim = false;
    } else if (c === 1) p.bold = true;
    else if (c === 2) p.dim = true;
    else if (c === 22) p.bold = p.dim = false;
    else if (c >= 30 && c <= 37) p.fg = c - 30;
    else if (c >= 90 && c <= 97) p.fg = c - 90;
    else if (c === 39) p.fg = undefined;
    else if (c === 38 || c === 48) {
      // 38;5;n (256 colours: the first 16 map to the palette) or 38;2;r;g;b (dropped).
      if (n[i + 1] === 5) {
        const k = n[i + 2] ?? 0;
        if (c === 38) p.fg = k < 16 ? k % 8 : undefined;
        i += 2;
      } else if (n[i + 1] === 2) {
        if (c === 38) p.fg = undefined; // truecolour: shown in the default colour
        i += 4;
      }
    }
  }
  return p;
}

function classOf(p: Pen): string {
  const cls = [p.fg !== undefined ? COLOURS[p.fg] : "", p.bold ? "font-medium" : "", p.dim ? "opacity-70" : ""].filter(Boolean).join(" ");
  return cls;
}

/** text without escape codes, and the spans its SGR codes coloured. */
export function parseAnsi(raw: string): { text: string; spans: Span[] } {
  if (!raw.includes("\x1b")) return { text: raw, spans: [] };
  let text = "";
  const spans: Span[] = [];
  let pen: Pen = {};
  let last = 0;
  const emit = (piece: string) => {
    if (!piece) return;
    const cls = classOf(pen);
    if (cls) spans.push([text.length, text.length + piece.length, cls]);
    text += piece;
  };
  ESC.lastIndex = 0;
  for (let m = ESC.exec(raw); m; m = ESC.exec(raw)) {
    emit(raw.slice(last, m.index));
    last = m.index + m[0].length;
    if (m[2] === "m") pen = sgr(pen, m[1] ?? "");
  }
  emit(raw.slice(last));
  return { text, spans };
}

/** The entry with escape codes taken out of its text and kept as `ansi` spans; the same object when it has none. */
export function withAnsi(l: LogEntry): LogEntry {
  if (!l.text.includes("\x1b")) return l;
  const { text, spans } = parseAnsi(l.text);
  return { ...l, text, ansi: spans };
}

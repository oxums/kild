// The Markdown a canvas note understands: a small, safe subset (no HTML, links
// only to http(s) and mailto), parsed to blocks that NoteCard renders as React
// elements and the exporter writes as SVG text. Sticky notes are short; the
// subset is what FigJam and tldraw notes offer (headings, lists, checklists,
// emphasis, code, links).

export type Inline = { t: "text" | "b" | "i" | "code" | "s"; text: string } | { t: "a"; text: string; href: string };
export type Block =
  | { type: "h"; level: 1 | 2 | 3; inlines: Inline[] }
  | { type: "li"; ordered: number | null; checked: boolean | null; depth: number; inlines: Inline[]; line: number }
  | { type: "p"; inlines: Inline[] }
  | { type: "code"; text: string }
  | { type: "hr" };

const SAFE_HREF = /^(https?:\/\/|mailto:)/i;

/** Inline spans: **bold**, *italic* or _italic_, ~~strike~~, `code`, [text](url). */
export function parseInline(src: string): Inline[] {
  const out: Inline[] = [];
  const re = /(`+)([^`]+?)\1|\*\*(.+?)\*\*|__(.+?)__|~~(.+?)~~|\*(?!\s)(.+?)\*|(?<![\w])_(?!\s)(.+?)_(?![\w])|\[([^\]]+)\]\(([^)\s]+)\)/g;
  let last = 0;
  for (const m of src.matchAll(re)) {
    if (m.index! > last) out.push({ t: "text", text: src.slice(last, m.index) });
    if (m[2] !== undefined) out.push({ t: "code", text: m[2] });
    else if (m[3] !== undefined || m[4] !== undefined) out.push({ t: "b", text: (m[3] ?? m[4])! });
    else if (m[5] !== undefined) out.push({ t: "s", text: m[5] });
    else if (m[6] !== undefined || m[7] !== undefined) out.push({ t: "i", text: (m[6] ?? m[7])! });
    else if (m[8] !== undefined) out.push(SAFE_HREF.test(m[9]!) ? { t: "a", text: m[8], href: m[9]! } : { t: "text", text: m[0] });
    last = m.index! + m[0].length;
  }
  if (last < src.length) out.push({ t: "text", text: src.slice(last) });
  return out;
}

export function parseNote(src: string): Block[] {
  const lines = src.replace(/\r\n?/g, "\n").split("\n");
  const out: Block[] = [];
  let para: string[] = [];
  const flush = () => {
    if (para.length) out.push({ type: "p", inlines: parseInline(para.join(" ")) });
    para = [];
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]!;
    if (/^\s*```/.test(line)) {
      flush();
      const body: string[] = [];
      while (++i < lines.length && !/^\s*```/.test(lines[i]!)) body.push(lines[i]!);
      out.push({ type: "code", text: body.join("\n") });
      continue;
    }
    if (!line.trim()) {
      flush();
      continue;
    }
    const h = /^(#{1,3})\s+(.*)$/.exec(line);
    if (h) {
      flush();
      out.push({ type: "h", level: h[1]!.length as 1 | 2 | 3, inlines: parseInline(h[2]!) });
      continue;
    }
    if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) {
      flush();
      out.push({ type: "hr" });
      continue;
    }
    const li = /^(\s*)(?:([-*+])|(\d+)[.)])\s+(?:\[( |x|X)\]\s+)?(.*)$/.exec(line);
    if (li) {
      flush();
      out.push({
        type: "li",
        depth: Math.min(3, Math.floor(li[1]!.replace(/\t/g, "  ").length / 2)),
        ordered: li[3] ? Number(li[3]) : null,
        checked: li[4] === undefined ? null : li[4] !== " ",
        inlines: parseInline(li[5]!),
        line: i,
      });
      continue;
    }
    para.push(line.trim());
  }
  flush();
  return out;
}

/** Flips the checkbox on source line `line` ("- [ ] a" ⇄ "- [x] a"); other text is untouched. */
export function toggleCheck(src: string, line: number): string {
  const lines = src.split("\n");
  const l = lines[line];
  if (l === undefined) return src;
  lines[line] = l.replace(/\[( |x|X)\]/, (_, c: string) => (c === " " ? "[x]" : "[ ]"));
  return lines.join("\n");
}

/** Plain text of inline spans (exports, Mermaid, accessibility labels). */
export const plainInline = (xs: Inline[]) => xs.map((x) => x.text).join("");

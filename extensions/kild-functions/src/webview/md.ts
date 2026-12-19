// A small, safe Markdown renderer for the agent's answers: paragraphs,
// headings, lists, fenced code, inline code, bold, italics and http(s) links.
// Everything is escaped first, so the model's text can never inject markup.
// Inline code that names one of the function's files becomes a link that opens
// it. No dependency: the webview bundle stays tiny.

export const esc = (s: string) => s.replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]!);

function inline(s: string, files: ReadonlySet<string>): string {
  const parts = s.split(/(`[^`\n]+`)/g);
  return parts
    .map((p, i) => {
      if (i % 2) {
        const code = p.slice(1, -1);
        const [, path = code, line] = code.match(/^(.*?)(?::(\d+)(?:-\d+)?)?$/) ?? [];
        return files.has(path)
          ? `<button type="button" class="code file-link" data-open="${esc(path)}"${line ? ` data-line="${line}"` : ""} title="Open ${esc(path)}">${esc(code)}</button>`
          : `<code>${esc(code)}</code>`;
      }
      return esc(p)
        .replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>")
        .replace(/(^|[\s(])\*([^*\s][^*\n]*?)\*(?=[\s).,;:!?]|$)/g, "$1<em>$2</em>")
        .replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" title="$2">$1</a>');
    })
    .join("");
}

/** text as HTML; files are the function's paths, so `a.ts` links to the file. */
export function md(text: string, files: ReadonlySet<string> = new Set()): string {
  const out: string[] = [];
  const lines = text.replace(/\r\n?/g, "\n").split("\n");
  let para: string[] = [];
  let list: { tag: "ul" | "ol"; items: string[] } | undefined;
  const flushPara = () => {
    if (para.length) out.push(`<p>${inline(para.join("\n"), files).replace(/\n/g, "<br>")}</p>`);
    para = [];
  };
  const flushList = () => {
    if (list) out.push(`<${list.tag}>${list.items.map((i) => `<li>${inline(i, files)}</li>`).join("")}</${list.tag}>`);
    list = undefined;
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]!;
    const fence = line.match(/^\s*```\s*([\w+#.-]*)\s*$/);
    if (fence) {
      flushPara();
      flushList();
      const body: string[] = [];
      for (i++; i < lines.length && !/^\s*```\s*$/.test(lines[i]!); i++) body.push(lines[i]!);
      const lang = fence[1] ? ` data-lang="${esc(fence[1])}"` : "";
      out.push(`<pre class="code-block"${lang}><code>${esc(body.join("\n"))}</code></pre>`);
      continue;
    }
    const head = line.match(/^(#{1,6})\s+(.*)$/);
    const item = line.match(/^\s*([-*+]|\d+[.)])\s+(.*)$/);
    if (head) {
      flushPara();
      flushList();
      out.push(`<p class="h">${inline(head[2]!, files)}</p>`);
    } else if (item) {
      flushPara();
      const tag = /\d/.test(item[1]!) ? "ol" : "ul";
      if (list && list.tag !== tag) flushList();
      list ??= { tag, items: [] };
      list.items.push(item[2]!);
    } else if (!line.trim()) {
      flushPara();
      flushList();
    } else if (list && /^\s+\S/.test(line)) list.items[list.items.length - 1] += " " + line.trim(); // a wrapped list item
    else {
      flushList();
      para.push(line);
    }
  }
  flushPara();
  flushList();
  return out.join("");
}
